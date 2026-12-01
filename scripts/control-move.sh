#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Moves a control plane between two full builds on this machine, each with a
# fake Docker Engine of its own, and checks what ADR 0126 promises: a handover
# that doesn't finish leaves the old control server leading, and the ticket
# working again; a move that finishes leaves the old control server running as
# a server of the new one, with the same identity, its app still placed there
# and its container never restarted; the old control server is fenced for good,
# a server that joined follows the move on its own, the old control server says
# where the panel went on its old address, and an undo from it leads there
# again while the superseded control server stops leading.
#
#   scripts/control-move.sh bin/dockwell bin/dockwell-agent bin/fakedocker
set -euo pipefail
# Anything this starts asks nothing beyond this machine (DOCKWELL_TEST, ADR 0034).
export DOCKWELL_TEST=1
# A handover that doesn't finish is given back in 4 s, and the old control
# server starts again as an agent 1 s after a move finishes.
export DOCKWELL_TEST_MOVE=prepare=4s,restart=1s

usage="usage: scripts/control-move.sh path/to/dockwell path/to/dockwell-agent path/to/fakedocker"
full=$(realpath "${1:?$usage}")
agent=$(realpath "${2:?$usage}")
fake=$(realpath "${3:?$usage}")
work=$(mktemp -d)
pids=()
cleanup() {
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  [[ -n "${KEEP:-}" ]] || rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "control-move: $*" >&2
  for log in "$work"/*.log; do
    [[ -s "$log" ]] || continue
    echo "--- $(basename "$log")" >&2
    tail -n 60 "$log" >&2
  done
  exit 1
}

say() { echo "control-move: $*"; }

# free_port asks the kernel for a port nothing holds now.
free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'; }

# wait_for runs its command until it succeeds, for up to $1 tenths of a second.
wait_for() {
  local tries=$1
  shift
  for _ in $(seq "$tries"); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 0.1
  done
  return 1
}

# Two fake Docker Engines: the old control server's, and the new machine's.
# Each serves on docker.sock in the folder it's given.
"$fake" "$work/fake-a" >"$work/fake-a.log" 2>&1 &
pids+=($!)
"$fake" "$work/fake-b" >"$work/fake-b.log" 2>&1 &
pids+=($!)
a_sock=$work/fake-a/docker.sock
b_sock=$work/fake-b/docker.sock
wait_for 100 test -S "$a_sock" || fail "the old control server's fake Docker didn't start"
wait_for 100 test -S "$b_sock" || fail "the new machine's fake Docker didn't start"

a_api=$(free_port)
a_agents=$(free_port)
b_api=$(free_port)
b_agents=$(free_port)

# start_a starts the old control server, or the agent it becomes, on its own
# Docker, with its own name.
start_a() {
  DOCKER_HOST="unix://$a_sock" DOCKWELL_TEST_HOSTNAME=old-control \
    "$full" run --listen "127.0.0.1:$a_api" --agent-listen "127.0.0.1:$a_agents" --data-dir "$work/a" --log-format json >>"$work/a.log" 2>&1 &
  a_pid=$!
  pids+=("$a_pid")
}
start_b() {
  DOCKER_HOST="unix://$b_sock" DOCKWELL_TEST_HOSTNAME=new-control \
    "$full" run --listen "127.0.0.1:$b_api" --agent-listen "127.0.0.1:$b_agents" --data-dir "$work/b" --log-format json >>"$work/b.log" 2>&1 &
  b_pid=$!
  pids+=("$b_pid")
}
# start_c starts the server that joined, which has no Docker.
start_c() {
  DOCKER_HOST="unix://$work/none.sock" "$agent" run --data-dir "$work/c" --log-format json >>"$work/c.log" 2>&1 &
  c_pid=$!
  pids+=("$c_pid")
}
restart_c() {
  kill "$c_pid" 2>/dev/null || true
  wait "$c_pid" 2>/dev/null || true
  start_c
}
a_dw() { DOCKWELL_DATA_DIR="$work/a" DOCKWELL_LOG_FORMAT=text "$full" "$@"; }
b_dw() { DOCKWELL_DATA_DIR="$work/b" DOCKWELL_LOG_FORMAT=text "$full" "$@"; }
healthy() { curl -fsS "http://127.0.0.1:$1/healthz"; }
started_at() { curl -fsS --unix-socket "$a_sock" "http://d/containers/$1/json" | jq -r '.State.StartedAt'; }
connections() { grep -c "\"msg\":\"server connected\".*\"name\":\"$2\"" "$work/$1.log" || true; }

start_a
wait_for 300 healthy "$a_api" || fail "the old control server didn't answer on 127.0.0.1:$a_api"
# The owner claims the install with a software passkey, as the panel would, and
# moves the control plane through the public API with it.
cookie=$work/cookie
passkey=$work/passkey
stepup=$work/stepup
claim=$(a_dw claim) || fail "dockwell claim failed"
link=$(grep -o 'http://localhost:[0-9]*/claim#[A-Za-z0-9_-]*' <<<"$claim" | head -1) || true
[[ -n "$link" ]] || fail "dockwell claim printed no claim link: $claim"
(cd "$(dirname "$0")/.." && go run ./scripts/claim "$link" "$cookie" "$passkey" && go build -o "$stepup" ./scripts/stepup) || fail "can't claim the install"
a_dw login --local >/dev/null || fail "dockwell login --local failed on the old control server"
# person_call calls the API as the owner does in the panel at port $1.
person_call() {
  curl -sS --max-time 30 --resolve "localhost:$1:127.0.0.1" -H "Origin: http://localhost:$1" -H 'Content-Type: application/json' \
    -H "Cookie: $(cat "$cookie")" -d "$3" "http://localhost:$1/dockwell.v1.$2"
}

# A server that joined the old control server, with no Docker, which follows the
# move on its own.
ticket=$(a_dw token create 2>>"$work/a.log" | awk '$1 == "dockwell" && $2 == "join" { print $3 }')
[[ -n "$ticket" ]] || fail "dockwell token create printed no ticket"
"$agent" join --data-dir "$work/c" --name joined "$ticket" >"$work/join.log" 2>&1 || fail "the joined server didn't join"
start_c
wait_for 200 grep -q '"msg":"server connected".*"name":"joined"' "$work/a.log" || fail "the joined server didn't connect to the old control server"

# An app on the old control server.
a_dw services create web --on old-control --app-image nginx:1.27-alpine --yes >"$work/create.log" 2>&1 || fail "services create web failed: $(cat "$work/create.log")"
wait_for 300 sh -c "curl -fsS --unix-socket '$a_sock' 'http://d/containers/json' | jq -e '.[] | select(.State == \"running\")'" ||
  fail "the app didn't start on the old control server"
web_id=$(curl -fsS --unix-socket "$a_sock" "http://d/containers/json" | jq -r '[.[] | select(.State == "running")][0].Id')
web_started=$(started_at "$web_id")
a_server=$(jq -r .server_id "$work/a/agent/agent.json")
say "the old control server runs the app as ${web_id:0:12}, started $web_started, on server $a_server"

# The move's plan at the command line says what it does; the owner then starts
# it through the API, with a passkey bound to the plan.
a_dw control move --address "127.0.0.1:$b_agents" </dev/null >"$work/plan.log" 2>&1 && fail "dockwell control move started without --yes or a terminal"
grep -q "Moving the control plane to https://127.0.0.1:$b_agents" "$work/plan.log" || fail "the plan didn't say where the control plane moves: $(cat "$work/plan.log")"
grep -q "joined: is told the new address" "$work/plan.log" || fail "the plan didn't say how the joined server follows: $(cat "$work/plan.log")"
plan=$(person_call "$a_api" ControlMoveService/PlanControlMove "{\"address\":\"127.0.0.1:$b_agents\"}")
digest=$(jq -r '.plan.digest // empty' <<<"$plan")
[[ -n "$digest" ]] || fail "PlanControlMove gave no plan: $plan"
refused=$(person_call "$a_api" ControlMoveService/StartControlMove "{\"address\":\"127.0.0.1:$b_agents\",\"digest\":\"$digest\"}")
grep -q '"code"' <<<"$refused" || fail "StartControlMove started a move without a passkey: $refused"
proof=$("$stepup" "http://localhost:$a_api" "$cookie" "$passkey" STEP_UP_ACTION_START_CONTROL_MOVE "$digest") || fail "can't confirm the move with the passkey"
started=$(person_call "$a_api" ControlMoveService/StartControlMove "{\"address\":\"127.0.0.1:$b_agents\",\"digest\":\"$digest\",\"proof\":\"$proof\"}")
move_ticket=$(jq -r '.ticket // empty' <<<"$started")
[[ "$move_ticket" == dwm1.* ]] || fail "StartControlMove gave no ticket: $started"
jq -e '.receiveCommand | startswith("sudo dockwell control receive dwm1.")' <<<"$started" >/dev/null || fail "StartControlMove gave no command for the new machine: $started"

# A handover that doesn't finish: the old control server leads again once it
# times out, and the ticket works again.
code=0
DOCKWELL_TEST_MOVE_STOP=before-finish b_dw control receive "$move_ticket" >"$work/receive-stopped.log" 2>&1 || code=$?
((code == 1)) || fail "a receive told to stop before finishing exited $code: $(cat "$work/receive-stopped.log")"
grep -q 'stopped taking changes' "$work/receive-stopped.log" || fail "the stopped receive didn't get as far as the handover: $(cat "$work/receive-stopped.log")"
if a_dw services create fenced --on old-control --app-image nginx:1.27-alpine --yes >"$work/fenced.log" 2>&1; then
  fail "the old control server took a change while it handed over"
fi
wait_for 100 grep -q "a handover didn't finish, so the control plane leads again" "$work/a.log" || fail "the old control server didn't give the handover back"
a_dw services create after --on old-control --app-image nginx:1.27-alpine --yes >"$work/after.log" 2>&1 || fail "the old control server doesn't lead again after a handover that didn't finish: $(cat "$work/after.log")"
[[ ! -e "$work/b/control" ]] || fail "the receive that stopped left a control plane on the new machine"
say "a handover that didn't finish left the old control server leading"

# The move, finished.
b_dw control receive "$move_ticket" >"$work/receive.log" 2>&1 || fail "dockwell control receive failed: $(cat "$work/receive.log")"
grep -q 'This machine is the control server now' "$work/receive.log" || fail "the receive didn't say this machine leads: $(cat "$work/receive.log")"
start_b
wait_for 300 healthy "$b_api" || fail "the new control server didn't answer on 127.0.0.1:$b_api"

# The old control server starts again as an agent of the new one.
wait_for 300 sh -c "! test -e '$work/a/control'" || fail "the old control server still has its control plane's folder"
role=$(a_dw role)
[[ "$role" == "agent https://127.0.0.1:$b_agents" ]] || fail "the old control server's role is \"$role\", want agent of the new one"
[[ "$(jq -r .server_id "$work/a/agent/agent.json")" == "$a_server" ]] || fail "the old control server's identity changed"
ls "$work/a/agent/control-moved/"*.bundle >/dev/null 2>&1 || fail "the old control server kept no sealed copy"
wait_for 300 grep -q '"msg":"server connected".*"name":"old-control"' "$work/b.log" || fail "the old control server didn't connect to the new one"
wait_for 300 grep -q '"msg":"server connected".*"name":"joined"' "$work/b.log" || fail "the joined server didn't follow the move"
wait_for 300 grep -q '"msg":"server connected".*"name":"new-control"' "$work/b.log" || fail "the new machine's own agent didn't join as a server"

# Nothing restarted, and the app stays placed on the old control server.
[[ "$(started_at "$web_id")" == "$web_started" ]] || fail "the app's container restarted"
b_dw login --local >/dev/null || fail "dockwell login --local failed on the new control server"
b_dw services list --json >"$work/services.json" 2>>"$work/b.log" || fail "services list failed on the new control server"
grep -q '"web"' "$work/services.json" || fail "the new control server doesn't have the app: $(cat "$work/services.json")"
b_dw servers list --json >"$work/servers.json" 2>>"$work/b.log" || fail "servers list failed on the new control server"
grep -q "$a_server" "$work/servers.json" || fail "the new control server doesn't list the old control server as a server"
sleep 3
[[ "$(started_at "$web_id")" == "$web_started" ]] || fail "the app's container restarted once the new control server reached it"
running=$(curl -fsS --unix-socket "$b_sock" "http://d/containers/json" | jq 'length')
((running == 0)) || fail "the new machine runs $running containers, though nothing is placed on it"
say "the old control server runs the same app, unrestarted, as a server of the new control plane"

# The owner's session moved with the control plane, and the new control server
# says the move brought it there.
moved=$(person_call "$b_api" ControlMoveService/GetControlMove '{}')
jq -e '.move.here and .move.state == "CONTROL_MOVE_STATE_MOVED"' <<<"$moved" >/dev/null || fail "the new control server doesn't say the move brought it there: $moved"
jq -e --arg s "$a_server" '.move.fromServer == $s' <<<"$moved" >/dev/null || fail "the move doesn't name the old control server: $moved"

# The old control server is fenced: it can't take a change from beside it, and
# its panel's address says where the panel went.
if a_dw token create >"$work/fenced-token.log" 2>&1; then fail "the old control server made a join ticket after it moved"; fi
headers=$(curl -sS -D - -o /dev/null "http://127.0.0.1:$a_api/") || fail "the old panel address didn't answer"
grep -qi "dockwell-moved-to: https://127.0.0.1:$b_agents" <<<"$headers" || fail "the old panel address didn't say where the panel went: $headers"
gen=$(jq -r .number "$work/a/agent/control-generation.json")
cgen=$(jq -r .number "$work/c/agent/control-generation.json")
[[ "$gen" == "$cgen" && "$gen" -gt 1 ]] || fail "the servers don't keep the move's generation: old control server $gen, joined server $cgen"
say "the old control server is fenced at generation $gen and says where the panel went"

# Undo from the old control server, before the move is confirmed: it leads
# again under a newer generation, and the new control server stops leading once
# a server that saw it reaches it.
kill "$a_pid"
wait "$a_pid" 2>/dev/null || true
a_dw control move undo >"$work/undo.log" 2>&1 || fail "dockwell control move undo failed: $(cat "$work/undo.log")"
start_a
wait_for 300 healthy "$a_api" || fail "the old control server didn't lead again after the undo"
before=$(connections a joined)
"$agent" agent repoint --data-dir "$work/c" "https://127.0.0.1:$a_agents" >"$work/repoint.log" 2>&1 || fail "dockwell agent repoint failed: $(cat "$work/repoint.log")"
restart_c
wait_for 300 sh -c "test \$(grep -c '\"msg\":\"server connected\".*\"name\":\"joined\"' '$work/a.log') -gt $before" || fail "the joined server didn't come back to the old control server"
undo_gen=$(jq -r .number "$work/c/agent/control-generation.json")
((undo_gen > gen)) || fail "the joined server keeps generation $undo_gen after the undo, want above $gen"
"$agent" agent repoint --data-dir "$work/c" "https://127.0.0.1:$b_agents" >"$work/repoint-b.log" 2>&1 || fail "dockwell agent repoint to the new control server failed"
restart_c
wait_for 300 grep -q 'a server showed that a newer control plane leads' "$work/b.log" || fail "the new control server didn't stop leading once a server showed a newer generation"
if b_dw services create late --on old-control --app-image nginx:1.27-alpine --yes >"$work/late.log" 2>&1; then fail "the superseded control server took a change"; fi
say "an undo leads again from the old control server, and the superseded one stops leading"

echo "control-move: a handover that doesn't finish leaves one leader; a move keeps the old control server's apps placed and running, fences it, and is undone"
