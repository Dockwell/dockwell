#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Moves a control plane between full builds on this machine, each with a fake
# Docker Engine of its own, and checks what ADR 0126 promises: a handover that
# doesn't finish leaves the old control server leading, and the ticket working
# again; a move that finishes leaves the old control server running as a server
# of the new one, with the same identity, its app still placed there and its
# container never restarted; the old control server is fenced for good, a server
# that joined follows the move on its own, and the old control server says where
# the panel went on its old address. An undo from it first stops the new control
# server leading, which sends its servers back on their own, and the certificates
# they renewed there meanwhile still work. A crash right after a move's commit
# leaves the move standing, and the new machine leads only once the old control
# server's own agent shows it. An undo while the new control server is out of
# reach goes on only when the person says so, and stops it once it's back.
#
#   scripts/control-move.sh bin/dockwell bin/dockwell-agent bin/fakedocker
set -euo pipefail
# Anything this starts asks nothing beyond this machine (DOCKWELL_TEST, ADR 0034).
export DOCKWELL_TEST=1
# A handover that doesn't finish is given back in 4 s, the old control server
# starts again as an agent 1 s after a move finishes, the new machine asks for a
# lost answer for 3 s, and an undo that went on without the new control server
# asks it to stop each second.
export DOCKWELL_TEST_MOVE=prepare=4s,restart=1s,finish=3s,undo=1s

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
"$fake" "$work/fake-d" >"$work/fake-d.log" 2>&1 &
pids+=($!)
a_sock=$work/fake-a/docker.sock
b_sock=$work/fake-b/docker.sock
d_sock=$work/fake-d/docker.sock
wait_for 100 test -S "$a_sock" || fail "the old control server's fake Docker didn't start"
wait_for 100 test -S "$b_sock" || fail "the new machine's fake Docker didn't start"
wait_for 100 test -S "$d_sock" || fail "the third machine's fake Docker didn't start"

a_api=$(free_port)
a_agents=$(free_port)
b_api=$(free_port)
b_agents=$(free_port)
d_api=$(free_port)
d_agents=$(free_port)

# start_a starts the old control server, or the agent it becomes, on its own
# Docker, with its own name.
start_a() {
  env "$@" DOCKER_HOST="unix://$a_sock" DOCKWELL_TEST_HOSTNAME=old-control \
    "$full" run --listen "127.0.0.1:$a_api" --agent-listen "127.0.0.1:$a_agents" --data-dir "$work/a" --log-format json >>"$work/a.log" 2>&1 &
  a_pid=$!
  pids+=("$a_pid")
}
stop_a() {
  kill "$a_pid" 2>/dev/null || true
  wait "$a_pid" 2>/dev/null || true
}
start_b() {
  DOCKER_HOST="unix://$b_sock" DOCKWELL_TEST_HOSTNAME=new-control \
    "$full" run --listen "127.0.0.1:$b_api" --agent-listen "127.0.0.1:$b_agents" --data-dir "$work/b" --log-format json >>"$work/b.log" 2>&1 &
  b_pid=$!
  pids+=("$b_pid")
}
start_d() {
  DOCKER_HOST="unix://$d_sock" DOCKWELL_TEST_HOSTNAME=third-control \
    "$full" run --listen "127.0.0.1:$d_api" --agent-listen "127.0.0.1:$d_agents" --data-dir "$work/d" --log-format json >>"$work/d.log" 2>&1 &
  d_pid=$!
  pids+=("$d_pid")
}
stop_d() {
  kill "$d_pid" 2>/dev/null || true
  wait "$d_pid" 2>/dev/null || true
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
d_dw() { DOCKWELL_DATA_DIR="$work/d" DOCKWELL_LOG_FORMAT=text "$full" "$@"; }
# receive takes the control plane over on a machine with the ticket on standard
# input, as a person pastes it, never on the command line.
receive() {
  local who=$1
  shift
  printf '%s\n' "$move_ticket" | "${who}_dw" control receive "$@"
}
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
link=$(grep -o 'http://localhost:[0-9]*/claim#[A-Za-z0-9_-]*' <<<"$claim" | sed -n '1p') || true
[[ -n "$link" ]] || fail "dockwell claim printed no claim link: $claim"
renew=$work/renewagent
(cd "$(dirname "$0")/.." && go run ./scripts/claim "$link" "$cookie" "$passkey" && go build -o "$stepup" ./scripts/stepup && go build -o "$renew" ./scripts/renewagent) ||
  fail "can't claim the install"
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
jq -e '.receiveCommand == "sudo dockwell control receive"' <<<"$started" >/dev/null || fail "StartControlMove gave no command for the new machine, or one with the ticket on it: $started"

# A handover that doesn't finish: the old control server leads again once it
# times out, and the ticket works again.
code=0
DOCKWELL_TEST_MOVE_STOP=before-finish receive b >"$work/receive-stopped.log" 2>&1 || code=$?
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
receive b >"$work/receive.log" 2>&1 || fail "dockwell control receive failed: $(cat "$work/receive.log")"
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

# Days pass: the joined server and the old control server's own agent renew
# their certificates with the new control server.
c_before=$(connections b joined)
kill "$c_pid" 2>/dev/null || true
wait "$c_pid" 2>/dev/null || true
"$renew" "$work/c/agent" >"$work/renew-c.log" 2>&1 || fail "the joined server didn't renew with the new control server: $(cat "$work/renew-c.log")"
start_c
wait_for 300 sh -c "test \$(grep -c '\"msg\":\"server connected\".*\"name\":\"joined\"' '$work/b.log') -gt $c_before" ||
  fail "the joined server didn't connect to the new control server with its renewed certificate"
stop_a
"$renew" "$work/a/agent" >"$work/renew-a.log" 2>&1 || fail "the old control server's agent didn't renew with the new control server: $(cat "$work/renew-a.log")"
say "both servers renewed their certificates with the new control server"

# Undo from the old control server, before the move is confirmed: it first
# stops the new control server leading, which sends the joined server back on
# its own, then leads again, under a newer generation, taking the certificates
# renewed meanwhile.
a_own_before=$(connections a old-control)
c_before=$(connections a joined)
a_dw control move undo >"$work/undo.log" 2>&1 || fail "dockwell control move undo failed: $(cat "$work/undo.log")"
grep -q "stopped leading for good, and sent 1 of its servers back here" "$work/undo.log" || fail "the undo didn't stop the new control server first: $(cat "$work/undo.log")"
wait_for 100 grep -q 'the old control server took the control plane back, so this one stopped leading' "$work/b.log" || fail "the new control server didn't say it stopped leading"
if b_dw services create late --on old-control --app-image nginx:1.27-alpine --yes >"$work/late.log" 2>&1; then fail "the new control server took a change after the undo"; fi
start_a
wait_for 300 healthy "$a_api" || fail "the old control server didn't lead again after the undo"
wait_for 300 sh -c "test \$(grep -c '\"msg\":\"server connected\".*\"name\":\"old-control\"' '$work/a.log') -gt $a_own_before" ||
  fail "the old control server's own agent, renewed on the new control server, didn't connect after the undo"
wait_for 300 sh -c "test \$(grep -c '\"msg\":\"server connected\".*\"name\":\"joined\"' '$work/a.log') -gt $c_before" ||
  fail "the joined server didn't come back to the old control server on its own"
grep -q "took a server's certificate from the receiving control server's signed return record" "$work/a.log" || fail "the old control server didn't say it took the joined server's renewed certificate"
undo_gen=$(jq -r .number "$work/c/agent/control-generation.json")
((undo_gen > gen)) || fail "the joined server keeps generation $undo_gen after the undo, want above $gen"
[[ "$(jq -r .number "$work/a/agent/control-generation.json")" == "$undo_gen" ]] || fail "the old control server's own agent doesn't keep the undo's generation"
[[ "$(started_at "$web_id")" == "$web_started" ]] || fail "the app's container restarted through the undo"
say "an undo stops the new control server first, sends its servers back on their own, and takes their renewed certificates"

# A crash right after a move's commit: the old control server stops at once, as
# a power cut would stop it, before it answers. It starts again as an agent of
# the new machine all the same, and the new machine, which lost the answer,
# leads only once the old control server's own agent shows it the move.
a_dw control move --address "127.0.0.1:$d_agents" --yes >"$work/plan-d.log" 2>&1 || fail "dockwell control move to the third machine failed: $(cat "$work/plan-d.log")"
move_ticket=$(grep -o 'dwm1\.[A-Za-z0-9_-]*' "$work/plan-d.log" | sed -n '1p')
[[ -n "$move_ticket" ]] || fail "dockwell control move printed no ticket: $(cat "$work/plan-d.log")"
grep -q "sudo dockwell control receive$" "$work/plan-d.log" || fail "dockwell control move printed a command with the ticket on it: $(cat "$work/plan-d.log")"
stop_a
start_a DOCKWELL_TEST_MOVE_CRASH=after-commit
wait_for 300 healthy "$a_api" || fail "the old control server didn't start again before the move to the third machine"
code=0
receive d >"$work/receive-crash.log" 2>&1 || code=$?
((code != 0)) || fail "the receive finished though the old control server stopped before it answered"
grep -q -- "--old-server-moved" "$work/receive-crash.log" || fail "the receive didn't say how to finish once the old control server moved: $(cat "$work/receive-crash.log")"
code=0
wait "$a_pid" 2>/dev/null || code=$?
((code == 3)) || fail "the old control server exited $code, want 3 as it stopped right after the commit"
start_a
wait_for 300 sh -c "! test -e '$work/a/control'" || fail "the old control server led again after a crash right after the commit"
role=$(a_dw role)
[[ "$role" == "agent https://127.0.0.1:$d_agents" ]] || fail "after the crash the old control server's role is \"$role\", want agent of the third machine"
receive d --old-server-moved >"$work/receive-unproven.log" 2>&1 || fail "receive --old-server-moved failed: $(cat "$work/receive-unproven.log")"
grep -q "takes no changes until the old control server's own agent reaches it" "$work/receive-unproven.log" || fail "the receive didn't say it waits for proof: $(cat "$work/receive-unproven.log")"
if d_dw token create >"$work/unproven-token.log" 2>&1; then fail "the third machine made a join ticket before the old control server showed the move"; fi
start_d
wait_for 300 healthy "$d_api" || fail "the third machine didn't answer"
wait_for 300 grep -q 'a server showed that the old control server finished the move, so this control server leads' "$work/d.log" ||
  fail "the third machine didn't lead once the old control server's own agent reached it"
wait_for 300 grep -q '"msg":"server connected".*"name":"old-control"' "$work/d.log" || fail "the old control server didn't connect to the third machine"
d_dw token create >"$work/proven-token.log" 2>&1 || fail "the third machine doesn't take changes once proven: $(cat "$work/proven-token.log")"
[[ "$(started_at "$web_id")" == "$web_started" ]] || fail "the app's container restarted through the crash"
say "a crash right after the commit leaves the move standing, and the new machine leads once shown it"

# An unreachable receiver leaves A staged. Only a durable answer from D
# publishes A's store, even when the caller queues retries.
stop_d
stop_a
code=0
a_dw control move undo >"$work/undo-away.log" 2>&1 || code=$?
((code != 0)) || fail "an undo went on though the third machine couldn't be reached"
grep -q -- "--new-server-stopped" "$work/undo-away.log" || fail "the refused undo didn't say how to go on: $(cat "$work/undo-away.log")"
a_dw control move undo --new-server-stopped >"$work/undo-stopped.log" 2>&1 || fail "the undo with --new-server-stopped failed: $(cat "$work/undo-stopped.log")"
grep -q "The undo is staged" "$work/undo-stopped.log" || fail "the undo didn't say it was staged: $(cat "$work/undo-stopped.log")"
[[ -e "$work/a/undo-pending.json" && ! -e "$work/a/control" ]] || fail "the old control server published its store before the answer"
start_a
wait_for 100 sh -c "curl -sS http://127.0.0.1:$a_api/ | grep -q 'The undo is staged'" || fail "the old panel didn't say it was waiting for the durable answer"
if a_dw token create >"$work/staged-token.log" 2>&1; then fail "the old control server made a join ticket while staged"; fi
start_d
wait_for 300 grep -q 'the old control server took the control plane back, so this one stopped leading' "$work/d.log" || fail "the third machine didn't stop leading once it was back"
wait_for 300 healthy "$a_api" || fail "the old control server didn't start leading after the durable receipt"
wait_for 100 sh -c "! test -e '$work/a/undo-pending.json'" || fail "the old control server still keeps the pending undo once the third machine answered"
[[ -e "$work/d/control/superseded.json" ]] || fail "the third machine would lead again as it starts"
stop_d
start_d
wait_for 100 sh -c "curl -sS http://127.0.0.1:$d_api/ | grep -q 'This control server committed the undo'" || fail "the third machine didn't return in undo recovery mode"
if d_dw token create >"$work/stopped-token.log" 2>&1; then fail "the third machine made a join ticket after the undo"; fi
a_dw token create >"$work/back-token.log" 2>&1 || fail "the old control server doesn't take changes after the undo: $(cat "$work/back-token.log")"
[[ "$(started_at "$web_id")" == "$web_started" ]] || fail "the app's container restarted through the undo without the third machine"
say "an unreachable receiver leaves the old control server staged until it verifies the durable undo"

# Move to a fresh receiver, have the original agent renew on it, then lose
# the receiver and its only copy of the live store. The old control plane
# stays staged until the owner confirms recovery in its panel.
stop_d
rm -rf "$work/d"
a_dw control move --address "127.0.0.1:$d_agents" --yes >"$work/plan-lost.log" 2>&1 || fail "can't plan the move to the receiver that will be lost"
move_ticket=$(grep -o 'dwm1\.[A-Za-z0-9_-]*' "$work/plan-lost.log" | sed -n '1p')
receive d >"$work/receive-lost.log" 2>&1 || fail "the receiver that will be lost couldn't take over"
wait_for 300 sh -c "! test -e '$work/a/control' && test -e '$work/a/agent/control-moved'" || fail "the original server didn't give up the control plane"
start_d
wait_for 300 healthy "$d_api" || fail "the receiver that will be lost didn't start"
stop_a
"$renew" "$work/a/agent" >"$work/renew-lost.log" 2>&1 || fail "the original server didn't renew before the receiver was lost"
start_a
stop_d
a_dw control move undo --new-server-stopped >"$work/stage-lost.log" 2>&1 || fail "the undo against the lost receiver wasn't staged"
rm -rf "$work/d"
DOCKWELL_DATA_DIR="$work/a" DOCKWELL_LOG_FORMAT=text "$full" control move undo --abandon-new-server >"$work/review-lost.log" 2>&1 &
review_pid=$!
pids+=("$review_pid")
origin="http://localhost:$a_api"
review="$origin/control-move-recovery"
wait_for 100 curl -fsS "$review" || fail "the original panel didn't offer the recovery review"
receiver="https://127.0.0.1:$d_agents"
wrong=$(curl -sS -o /dev/null -w '%{http_code}' -H "Origin: $origin" -H 'Content-Type: application/json' -d '{"destroyed":"wrong"}' "$review/begin")
[[ "$wrong" == 400 ]] || fail "the recovery review accepted the wrong receiver address"
unsigned=$(curl -sS -o /dev/null -w '%{http_code}' -H "Origin: $origin" -H 'Content-Type: application/json' -d "{\"destroyed\":\"$receiver\"}" "$review/finish")
[[ "$unsigned" == 403 ]] || fail "the recovery review accepted an unsigned answer"
[[ -e "$work/a/undo-pending.json" && ! -e "$work/a/control" ]] || fail "the original server published before the owner's review"
"$stepup" "$origin" "$cookie" "$passkey" recover-control-move "$receiver" || fail "the owner couldn't approve recovery with the saved passkey"
wait "$review_pid" || fail "the approved recovery failed"
grep -q "Recovered the control plane after you confirmed" "$work/review-lost.log" || fail "the command didn't say it recovered the control plane"
stop_a
a_own_before=$(connections a old-control)
start_a
wait_for 300 healthy "$a_api" || fail "the original server didn't lead after recovery"
wait_for 300 sh -c "test \$(grep -c '\"msg\":\"server connected\".*\"name\":\"old-control\"' '$work/a.log') -gt $a_own_before" ||
  fail "the original agent didn't return with its recovered identity"
[[ "$(jq -r .server_id "$work/a/agent/agent.json")" == "$a_server" ]] || fail "recovery changed the original server's ID"
[[ ! -e "$work/a/undo-pending.json" ]] || fail "the original server still keeps the pending undo after recovery"
a_dw token create >"$work/recovered-token.log" 2>&1 || fail "the original server doesn't take changes after recovery"
[[ "$(started_at "$web_id")" == "$web_started" ]] || fail "the app's container restarted during recovery"
say "the original panel required the owner's passkey before recovering from a permanently lost receiver"

echo "control-move: passed handover, undo, crash recovery, staged retry, and passkey-approved recovery after losing the receiver"
