#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Measures an agent under what log readers can ask of it, on the fake Docker
# Engine, so it needs no Docker: a container that writes as fast as it can be read,
# with a reader following, one following with a filter, many following, one that
# has stopped reading; then searches of a million short lines at once; then a
# system journal that floods, with a follow of it and one with a search nothing
# matches. Its memory and CPU have limits below, and it fails past them. Each log
# stream's lines are limited and dropped on the agent, so this should read about
# the same whatever the flood's length. See docs/adr/0025-logs-per-deploy.md and
# docs/adr/0067-a-servers-system-services-and-its-system-log.md.
#
#   scripts/logs-load.sh bin/dockwell bin/dockwell-agent [seconds]
set -euo pipefail
# Anything this starts asks nothing beyond this machine (DOCKWELL_TEST, ADR 0034).
export DOCKWELL_TEST=1

usage="usage: scripts/logs-load.sh path/to/dockwell path/to/dockwell-agent [seconds]"
full=$(realpath "${1:?$usage}")
agent=$(realpath "${2:?$usage}")
seconds=${3:-30}
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
pids=()
cleanup() {
  for pid in "${pids[@]}"; do
    kill -CONT "$pid" 2>/dev/null || true
    kill "$pid" 2>/dev/null || true
  done
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "logs-load: $*" >&2
  for log in "$work"/*.log; do
    [[ -s "$log" ]] || continue
    echo "--- $(basename "$log")" >&2
    tail -20 "$log" >&2
  done
  exit 1
}

rss() { awk '/^VmRSS:/ { printf "%.1f", $2 / 1024 }' "/proc/$1/status"; }
cpu_ticks() { awk '{ print $14 + $15 }' "/proc/$1/stat"; }

# What one stage may take of the agent, past which this fails: MB of memory it can
# hold, and how much of a CPU. The figures in the ADR are what these are set from,
# with room for a slower machine than the one that measured them.
max_flood_mb=${LOAD_MAX_FLOOD_MB:-40}
max_search_mb=${LOAD_MAX_SEARCH_MB:-80}
max_follow_cpu=${LOAD_MAX_FOLLOW_CPU:-100}
max_many_cpu=${LOAD_MAX_MANY_CPU:-150}

# under fails unless a figure is within its limit.
under() {
  local what=$1 value=$2 limit=$3
  awk -v v="$value" -v l="$limit" 'BEGIN { exit !(v <= l) }' || fail "$what came to $value, past its limit of $limit"
}

# sample runs for n seconds, and sets the median and largest RSS of pid, and the
# share of one CPU it took.
median=0 largest=0 cpu=0
sample() {
  local pid=$1 n=$2 file="$work/samples" start end
  : >"$file"
  start=$(cpu_ticks "$pid")
  for _ in $(seq "$n"); do
    rss "$pid" >>"$file"
    echo >>"$file"
    sleep 1
  done
  end=$(cpu_ticks "$pid")
  read -r median largest cpu < <(sort -n "$file" | awk -v ticks="$((end - start))" -v n="$n" -v hz="$(getconf CLK_TCK)" '
    { v[NR] = $1 } END { printf "%.1f %.1f %.0f\n", v[int((NR + 1) / 2)], v[NR], 100 * ticks / hz / n }')
}

said() { echo "median $median MB, largest $largest MB, $cpu% of a CPU"; }

(cd "$root" && go build -o "$work/logload" ./scripts/logload && go build -o "$work/claim" ./scripts/claim &&
  go build -o "$work/syslogfollow" ./scripts/syslogfollow)

if [[ ${DRAIN_LOAD:-0} == 1 ]]; then
  scripts/drain-stand.sh "$work/receiver" agent
  agent="$work/receiver/dockwell-agent"
  export SSL_CERT_FILE="$work/receiver/ca.pem"
fi

# The agent's journal: a stand-in journalctl whose follow writes as fast as it's
# read, as a journal flooding would, and whose reads give a line.
tools=$work/tools
mkdir -p "$tools/run/systemd/journal" "$tools/usr/bin"
entry='{"__CURSOR":"s=1;i=1","__REALTIME_TIMESTAMP":"1762963200000000","_SYSTEMD_UNIT":"flood.service","_PID":"4242","PRIORITY":"6","MESSAGE":"GET /api/v1/items?page=3 200 1532 bytes in 4 ms from 192.0.2.10 with a user agent that runs on and on"}'
printf '#!/bin/sh\ncase " $* " in\n*" --follow "*) exec yes %s ;;\n*) echo %s ;;\nesac\n' "'$entry'" "'$entry'" >"$tools/usr/bin/journalctl"
chmod +x "$tools/usr/bin/journalctl"
# Ports that are free, as on one someone else holds, this would measure their server,
# and read its own log for what that server did.
"$work/logload" "$work/docker" 127.0.0.1:0 >"$work/logload.log" 2>&1 &
pids+=($!)
load=
for _ in $(seq 100); do
  load=$(sed -n 's/^logload: listening on //p' "$work/logload.log")
  [[ -S "$work/docker/docker.sock" && -n "$load" ]] && break
  sleep 0.1
done
[[ -S "$work/docker/docker.sock" && -n "$load" ]] || fail "the fake engine didn't start"

# The control plane's own agent has no Docker, so the service goes on the agent build.
export DOCKWELL_LOG_FORMAT=text DOCKWELL_DATA_DIR=$work/control
DOCKER_HOST=unix://$work/none.sock "$full" run --listen 127.0.0.1:0 --agent-listen 127.0.0.1:0 --log-format json >"$work/control.log" 2>&1 &
control=$!
pids+=("$control")
addr=
for _ in $(seq 100); do
  addr=$(sed -n 's/.*"listener":"control plane","addr":"\([^"]*\)".*/\1/p' "$work/control.log")
  [[ -n "$addr" ]] && curl -fsS "http://$addr/healthz" >/dev/null 2>&1 && break
  sleep 0.1
done
if [[ -z "$addr" ]] || ! curl -fsS "http://$addr/healthz" >/dev/null 2>&1; then
  fail "the control plane didn't start"
fi
# dockwell run prints a claim link only to a terminal.
claim=$("$full" claim 2>>"$work/control.log") || fail "dockwell claim failed"
link=$(grep -o 'http://localhost:[0-9]*/claim#[A-Za-z0-9_-]*' <<<"$claim" | sed -n '1p') || true
[[ -n "$link" ]] || fail "dockwell claim printed no claim link"
"$work/claim" "$link" "$work/cookie" >/dev/null || fail "can't claim the install"
panel=${link%%/claim*}
"$full" login --local >/dev/null 2>&1 || fail "can't sign in on the control server"
ticket=$("$full" token create 2>>"$work/control.log" | awk '$1 == "dockwell" && $2 == "join" { print $3 }')
[[ -n "$ticket" ]] || fail "dockwell token create printed no ticket"
"$agent" join --data-dir "$work/agent.d" --name load-agent "$ticket" >"$work/join.log" 2>&1 || fail "the agent build didn't join"
# A limit a real server's process wouldn't reach, which holding a search to its bound
# has to stay well within: without one, Go's collector lets a heap grow to twice
# what it holds.
GOMEMLIMIT=200MiB DOCKWELL_TEST_TOOLS=$tools DOCKER_HOST=unix://$work/docker/docker.sock "$agent" run --data-dir "$work/agent.d" --log-format json >"$work/agent.log" 2>&1 &
agent_pid=$!
pids+=("$agent_pid")
for _ in $(seq 150); do
  grep -q 'connected to the control plane' "$work/agent.log" && break
  sleep 0.1
done
grep -q 'connected to the control plane' "$work/agent.log" || fail "the agent build didn't connect"
sleep 2
server=$("$full" servers list --json | jq -r '.servers[] | select(.name == "load-agent") | .id')
"$full" services create web --on "$server" --app-image demo/app:1 --yes >"$work/deploy.log" 2>&1 || fail "can't run a service"

last_seen() { "$full" servers list --json | jq -r '.servers[] | select(.name == "load-agent") | .lastSeenTime'; }

flood() { curl -fsS -X POST "http://$load/flood?size=$1" >/dev/null; }

# ADR 0141. Use the same fake Docker socket, sampler, follower and stats
# probes, in a fresh run so the search and flood figures remain comparable.
if [[ ${DRAIN_LOAD:-0} == 1 ]]; then
  "$full" environments create telemetry --yes >"$work/scope.log" 2>&1 || fail "creating the fixture environment"
  for start in 0 32 64 96; do
    flags=()
    for n in $(seq "$start" "$((start+31))"); do
      flags+=(--edits "{\"resource\":{\"kind\":\"service\",\"scope\":\"telemetry\",\"name\":\"worker-$n\"},\"servers\":[\"$server\"],\"spec\":{\"service\":{\"app\":{\"image\":\"demo/app:1\"}}}}")
    done
    "$full" changes propose --summary "Start 32 log writers" "${flags[@]}" --yes >>"$work/scope.log" 2>&1 || fail "starting the 128 writers"
  done
  mapfile -t ids < <(curl -fsS --unix-socket "$work/docker/docker.sock" 'http://localhost/v1.43/containers/json?all=1' |
    jq -r '.[] | select(.Labels["com.docker.compose.service"] | startswith("worker-")) | .Id')
  [[ ${#ids[@]} == 128 ]] || fail "expected 128 Docker sources, have ${#ids[@]}"
  python3 scripts/drain-files.py "$work/docker" "${ids[@]}" >"$work/writers.log" 2>&1 &
  pids+=($!)
  python3 scripts/drain-sink.py "$work/receiver" >"$work/sink.log" 2>&1 &
  pids+=($!)
  for _ in $(seq 100); do [[ -s "$work/sink.log" ]] && break; sleep 0.1; done
  receiver=$(head -1 "$work/sink.log")
  # Both drains send logs to OTLP over HTTP. Metrics for 128 services are
  # past what a drain sends on a server, and the plan says so; the last run
  # sends metrics for fewer (ADR 0141 slice 2).
  for key in first second; do
    "$full" connections create "$key" --kind otlp --otlp-url "$receiver/$key/v1/logs" --reach every --yes >>"$work/scope.log" 2>&1 || fail "creating $key"
    "$full" drains create "$key" --connection "$key" --send container-logs --environment telemetry --yes >>"$work/scope.log" 2>&1 || fail "starting $key"
  done
  if "$full" drains update first --send container-logs --send container-metrics --yes >"$work/room.log" 2>&1 || ! grep -q 'first sends metrics for 128 services on .*, and a drain sends them for at most 64' "$work/room.log"; then
    fail "metrics for 128 services must be refused at the plan, naming the limit: $(cat "$work/room.log")"
  fi
  echo "metrics for 128 services refused at the plan: $(grep -o 'sends metrics for 128 services on .*, and a drain sends them for at most 64' "$work/room.log")"
  if "$full" drains create third --connection first --environment telemetry --yes >"$work/third.log" 2>&1 || ! grep -q 'room for 2 drains' "$work/third.log"; then
    fail "a third drain must be refused by name"
  fi
  echo "third drain refused at admission"
  errors=0
  measure_drains() {
    local name=$1 wanted=$2 admitted=$3 limit=$4 seen pid
    local -a readers=()
    if ((wanted)); then
      flood 200
      for _ in $(seq "$wanted"); do
        "$full" logs follow web --environment production --tail -1 --json >/dev/null 2>"$work/viewer.log" &
        readers+=($!)
      done
      pids+=("${readers[@]}")
    fi
    sleep 3
    seen=$(last_seen)
    sample "$agent_pid" "$seconds"
    followers=$(curl -fsS "http://$load/followers")
    echo "$name, followers $wanted requested / $followers admitted: agent $(said)"
    if ! awk -v mem="$largest" -v cpu="$cpu" -v limit="$limit" 'BEGIN { exit !(mem<=40 && cpu<=limit) }'; then errors=1; fi
    if ((seconds>=30)) && [[ "$seen" == "$(last_seen)" ]]; then fail "stats stopped during $name"; fi
    [[ "$followers" == "$admitted" ]] || fail "$name admitted $followers readers"
    for pid in "${readers[@]}"; do kill "$pid" 2>/dev/null || true; done
    if ((wanted)); then wait "${readers[@]}" || true; flood 0; fi
  }
  measure_drains "two drains on files, 256 sources" 1 1 125
  measure_drains "two drains on files, 256 sources" 20 8 175
  touch "$work/receiver/second.stall"
  sleep 2
  # Each drain's state on the agent, should the check below fail.
  "$full" drains list --json >"$work/drains.json" 2>&1 || true
  before=$(wc -l 2>/dev/null <"$work/receiver/first.sent" || echo 0)
  held=$(wc -l 2>/dev/null <"$work/receiver/second.sent" || echo 0)
  measure_drains "one stalled drain on files, 256 sources" 1 1 125
  after_held=$(wc -l 2>/dev/null <"$work/receiver/second.sent" || echo 0)
  after=$(wc -l 2>/dev/null <"$work/receiver/first.sent" || echo 0)
  [[ $after_held == "$held" && $after -gt "$before" ]] ||
    fail "a stalled receiver did not isolate its batch: the stalled one went from $held to $after_held batches, the other from $before to $after. The drains said: $(jq -c '[.drains[] | {name, servers: [.servers[] | {code, metrics}]}]' "$work/drains.json" 2>/dev/null)"
  "$full" drains pause second --yes >>"$work/scope.log" 2>&1 || fail "pausing the second drain"
  measure_drains "above pace on files, 128 sources" 0 0 100
  touch "$work/docker/pause"
  measure_drains "catching up, 128 sources" 0 0 100
  mv "$work/docker/containers" "$work/docker/hidden"
  rm "$work/receiver/second.stall"
  "$full" drains resume second --yes >>"$work/scope.log" 2>&1 || fail "resuming the second drain"
  measure_drains "API fallback, 256 requested, at most 8 admitted" 20 8 175
  # Both drains send logs and metrics for 8 services each, which fits; each
  # receiver must get its minutes.
  mapfile -t picked < <("$full" services list --environment telemetry --json | jq -c '.services[:16][] | {service: .id, environment: .resource.scope}')
  ((${#picked[@]} == 16)) || fail "expected 16 services to narrow to, have ${#picked[@]}"
  for key in first second; do
    allow=()
    if [[ $key == first ]]; then range=("${picked[@]:0:8}"); else range=("${picked[@]:8:8}"); fi
    for a in "${range[@]}"; do allow+=(--allow "$a"); done
    "$full" drains update "$key" "${allow[@]}" --send container-logs --send container-metrics --yes >>"$work/scope.log" 2>&1 || fail "narrowing $key to send metrics: $(tail -3 "$work/scope.log")"
  done
  for _ in $(seq 180); do
    [[ -s "$work/receiver/first.metrics" && -s "$work/receiver/second.metrics" ]] && break
    sleep 1
  done
  sample "$agent_pid" 10
  echo "two drains of logs and metrics for 8 services each: agent $(said)"
  awk -v mem="$largest" 'BEGIN { exit !(mem<=40) }' || fail "the agent passed 40 MB sending metrics"
  for key in first second; do
    [[ -s "$work/receiver/$key.metrics" ]] || fail "no minute of metrics reached the $key receiver. The drains said: $("$full" drains list --json 2>/dev/null | jq -c '[.drains[] | {name, metrics: [.servers[].metrics]}]')"
  done
  ((errors==0)) || fail "a drain run exceeded its CPU or memory gate"
  echo "metrics: $(wc -l <"$work/receiver/first.metrics") requests to the first receiver, $(wc -l <"$work/receiver/second.metrics") to the second; the drains said $("$full" drains list --json 2>/dev/null | jq -c '[.drains[] | {name, metrics: [.servers[].metrics]}]')"
  exit 0
fi

echo "agent build, before any reader: $(rss "$agent_pid") MB"
"$full" logs follow web --tail -1 --json >/dev/null 2>"$work/follow.log" &
follower=$!
pids+=("$follower")
sleep 1
flood 200
sleep 2
wrote_before=$(curl -fsS "http://$load/written")
sample "$agent_pid" "$seconds"
echo "a reader following a flood, for $seconds s: agent $(said)"
under "the agent's memory with a reader following a flood" "$largest" "$max_flood_mb"
under "the agent's CPU with a reader following a flood" "$cpu" "$max_follow_cpu"
echo "  control plane: $(rss "$control") MB"
wrote=$(curl -fsS "http://$load/written")
echo "  the container wrote $wrote lines, $(((wrote - wrote_before) / seconds)) a second"

seen=$(last_seen)
kill -STOP "$follower"
sample "$agent_pid" "$seconds"
echo "a reader that stopped reading, for $seconds s: agent $(said)"
under "the agent's memory with a reader stuck" "$largest" "$max_flood_mb"
under "the agent's CPU with a reader stuck" "$cpu" "$max_follow_cpu"
echo "  control plane: $(rss "$control") MB"
now=$(last_seen)
[[ "$now" != "$seen" ]] || fail "the agent's stats stopped coming while its reader was stuck"
if grep -q 'closing a silent stream' "$work/control.log"; then
  fail "the control plane closed the agent's stream as silent during a flood"
fi
echo "  the agent's stats kept coming: last seen moved from $seen to $now"
kill -CONT "$follower"
kill "$follower" 2>/dev/null || true
wait "$follower" 2>/dev/null || true

"$full" logs follow web --tail -1 --query never-printed --json >/dev/null 2>"$work/filtered.log" &
follower=$!
pids+=("$follower")
sleep 2
sample "$agent_pid" "$seconds"
echo "a reader following with a filter nothing matches: agent $(said)"
under "the agent's memory with a filtered follow" "$largest" "$max_flood_mb"
under "the agent's CPU with a filtered follow" "$cpu" "$max_follow_cpu"
kill "$follower" 2>/dev/null || true
wait "$follower" 2>/dev/null || true

many=()
for _ in $(seq 20); do
  "$full" logs follow web --tail -1 --json >/dev/null 2>"$work/many.log" &
  many+=($!)
done
pids+=("${many[@]}")
sleep 3
sample "$agent_pid" "$seconds"
followers=$(curl -fsS "http://$load/followers")
echo "20 followers of a flood, from one reader: agent $(said); $followers on Docker; control plane $(rss "$control") MB"
# One reader holds at most 8 of a server's 16 places, and a test holds 16 to the
# same pace (TestFollowsAreHeldToThePace).
[[ "$followers" == 8 ]] || fail "$followers followers reached Docker, want 8, the most one reader can have"
under "the agent's memory with 20 followers" "$largest" "$max_flood_mb"
under "the agent's CPU with 20 followers" "$cpu" "$max_many_cpu"
for pid in "${many[@]}"; do kill "$pid" 2>/dev/null || true; done
wait "${many[@]}" 2>/dev/null || true

flood 0

# The journal floods: one journalctl for every follow, read at its pace, each follow
# held to its share and dropping past it, and nothing running once nobody follows.
"$work/syslogfollow" "$panel" "$work/cookie" load-agent >"$work/syslog.out" 2>"$work/syslog.log" &
syslog=$!
pids+=("$syslog")
"$work/syslogfollow" "$panel" "$work/cookie" load-agent never-printed >"$work/syslog-filtered.out" 2>"$work/syslog-filtered.log" &
syslog_filtered=$!
pids+=("$syslog_filtered")
sleep 3
journals=$(pgrep -c -f "^yes .*flood.service" || true)
sample "$agent_pid" "$seconds"
echo "two follows of a flooding journal, one with a search nothing matches: agent $(said)"
under "the agent's memory with its journal flooding" "$largest" "$max_flood_mb"
under "the agent's CPU with its journal flooding" "$cpu" "$max_follow_cpu"
[[ "$journals" == 1 ]] || fail "two follows ran $journals journalctl processes, want the one they share"
kill "$syslog" "$syslog_filtered" 2>/dev/null || true
wait "$syslog" "$syslog_filtered" 2>/dev/null || true
echo "  the follow: $(cat "$work/syslog.out"); the filtered one: $(cat "$work/syslog-filtered.out")"
dropped=$(awk '{ print $4 }' "$work/syslog.out")
[[ "${dropped:-0}" -gt 0 ]] || fail "a flooding journal's follow dropped nothing, so nothing held it to its share"
sleep 3
if pgrep -f "^yes .*flood.service" >/dev/null; then
  fail "journalctl still runs with nobody following"
fi
echo "  one journalctl while followed, none once nobody follows"

echo "after the flood, readers gone:"
sleep 5
echo "  agent $(rss "$agent_pid") MB, control plane $(rss "$control") MB; readers left on Docker: $(curl -fsS "http://$load/followers")"

awk 'BEGIN { for (i = 0; i < 1000000; i++) print "x" }' >"$work/lines"
curl -fsS -X POST --data-binary @"$work/lines" "http://$load/print" >/dev/null || fail "can't write the lines to search"
watcher() {
  while kill -0 "$agent_pid" 2>/dev/null; do
    rss "$agent_pid" >>"$work/search-rss"
    echo >>"$work/search-rss"
    sleep 0.1
  done
}
watcher &
watching=$!
pids+=("$watching")
search() { "$full" logs follow web --once --tail 100000 --query x --json >/dev/null; }
: >"$work/search-rss"
search 2>"$work/search.log" || fail "a search failed: $(cat "$work/search.log")"
sleep 1
largest=$(sort -n "$work/search-rss" | tail -1)
echo "a search of 1,000,000 lines of one letter: agent's largest $largest MB, with GOMEMLIMIT=200MiB"
under "the agent's memory with one search" "$largest" "$max_search_mb"
: >"$work/search-rss"
searches=()
for _ in $(seq 8); do
  search 2>>"$work/search.log" &
  searches+=($!)
done
wait "${searches[@]}" || true
sleep 1
largest=$(sort -n "$work/search-rss" | tail -1)
echo "8 at once, the most one reader can: agent's largest $largest MB; control plane $(rss "$control") MB"
under "the agent's memory with 8 searches" "$largest" "$max_search_mb"
kill "$watching" 2>/dev/null || true
kill -0 "$agent_pid" 2>/dev/null || fail "the agent stopped during the searches"
DRAIN_LOAD=1 "$root/scripts/logs-load.sh" "$full" "$agent" "$seconds"
echo "logs-load: ok"
