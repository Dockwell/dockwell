#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Measures the two builds of dockwell at idle, each as the servers that run
# it do, and fails when either is over the PRD's footprint budgets
# (docs/product/prd.md#non-functional-requirements,
# docs/adr/0023-a-full-build-and-an-agent-build.md):
#
#   an agent on its own: the agent build          under 40 MB RSS
#   a control plane with its own agent, in one    under 250 MB RSS
#   process: the full build
#
# It warns when an agent passes 30 MB, well before it fails.
#
#   scripts/budgets.sh bin/dockwell bin/dockwell-agent [results.json]
#   BASELINE=main/dockwell BASELINE_AGENT=main/dockwell-agent \
#     scripts/budgets.sh bin/dockwell bin/dockwell-agent [results.json]
#
# A run starts a control plane with the full build, lets it settle and
# measures it. Then it joins a second data directory to it with the agent
# build, as a server that joins runs it, lets that settle and measures the
# agent. Each figure is the median of RUNS runs (5 by default). With
# BASELINE, the full build of another commit, and BASELINE_AGENT, its agent
# build, as many runs of those go alongside, on the same machine, so the two
# compare without the difference between machines or moments in it. A
# commit from before there were two builds has no agent build: without
# BASELINE_AGENT, the baseline's agent runs BASELINE, the full build, as a
# server that joined ran then, and the comparison says so. footprint-comment.yml
# posts the comparison on pull requests, with the sentence that says which
# build each figure came from, from the JSON. Only this build's runs can fail the
# check: when a run of the baseline fails, its logs are shown and there's no
# comparison.
#
# When both commits support drains, a second set of runs measures one
# idle log drain. Those runs alone use the loopback TLS stand and fake
# Docker. CI builds dockwell-agent-drains beside the baseline agent from
# that commit. Locally, BASELINE_SOURCE can name its source directory.
# Only the two plain idle figures are subject to budgets.
#
# Runs start STAGGER seconds apart (3 by default), alternating between the
# two binaries, so that no two start at once and contend for the CPU.
#
# Each process runs from its own copy of the binary, as on a server of its
# own, so it shares no pages and its PSS is what it costs that server. Runs
# use throwaway data directories and loopback ports, as scripts/smoke.sh
# does, and the GOMEMLIMIT the installed service sets.
#
# A process's figures are the highest of 5 samples, 1 s apart, taken after
# SETTLE seconds (180 by default). An idle process's memory climbs for its
# first 2 to 2.5 minutes, until the collector's first forced cycle, and only
# slowly after that, so a sample at 30 s read an agent about 2 MB low
# (docs/adr/0018-keep-the-budgets-in-rss.md):
#
#   RSS        resident memory, as top shows it; the budgets are stated in it
#   PSS        resident memory, with each page shared with other processes
#              split among them
#   anonymous  memory the process allocated, which only swap can take back.
#              The rest of RSS is pages of the binary, which the kernel can
#              drop and read again.
#
# MB here is 10^6 bytes. The results go to $GITHUB_STEP_SUMMARY when it is
# set, and as JSON to the third argument.
set -euo pipefail
# Anything this starts asks nothing beyond this machine (DOCKWELL_TEST, ADR 0034).
export DOCKWELL_TEST=1

usage="usage: [RUNS=5] [SETTLE=180] [STAGGER=3] [BASELINE=other/dockwell [BASELINE_AGENT=other/dockwell-agent]] scripts/budgets.sh path/to/dockwell path/to/dockwell-agent [results.json]"
bin=$(realpath "${1:?$usage}")
agent_bin=$(realpath "${2:?$usage}")
out=${3:-}
baseline=
baseline_agent=
# The build the baseline's agent figure comes from: its agent build, or its
# full build when it has no agent build.
baseline_agent_build=agent
if [[ -n ${BASELINE:-} ]]; then
  baseline=$(realpath "$BASELINE")
  if [[ -n ${BASELINE_AGENT:-} ]]; then
    baseline_agent=$(realpath "$BASELINE_AGENT")
  else
    baseline_agent=$baseline
    baseline_agent_build=full
  fi
elif [[ -n ${BASELINE_AGENT:-} ]]; then
  echo "budgets: BASELINE_AGENT needs BASELINE, the full build of the same commit" >&2
  exit 2
fi
baseline_name=${BASELINE_NAME:-the baseline}
settle=${SETTLE:-180}
runs=${RUNS:-5}
stagger=${STAGGER:-3}
# Each run's API takes any free port, so this can run beside make check.
whole() { [[ $2 =~ ^[0-9]+$ ]] || { echo "budgets: $1 must be a whole number, not \"$2\"" >&2; exit 2; }; }
whole RUNS "$runs"
whole SETTLE "$settle"
whole STAGGER "$stagger"
((runs > 0)) || { echo "budgets: RUNS must be 1 or more, not $runs" >&2; exit 2; }

# The budgets, and where an agent gets a warning, in bytes.
agent_budget=40000000
agent_warn=30000000
control_budget=250000000

# The limit the installed service sets, read from scripts/install.sh so the
# two can't drift.
GOMEMLIMIT=$(sed -n 's/^MEMORY_LIMIT=//p' "$(dirname "$0")/install.sh")
[[ -n $GOMEMLIMIT ]] || { echo "budgets: can't read MEMORY_LIMIT from scripts/install.sh" >&2; exit 1; }
export GOMEMLIMIT

connected_awk="$(dirname "$(realpath "$0")")/connected.awk"
work=$(mktemp -d)
# shellcheck disable=SC2317,SC2329 # the EXIT trap runs it
cleanup() {
  local pid
  local -a pids=()
  # Runs still going see this within a second and end quietly.
  touch "$work/stop"
  if [[ -s "$work/pids" ]]; then mapfile -t pids <"$work/pids"; fi
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
  # The runs started them, so the shell can't wait for them; give each 10 s.
  for pid in "${pids[@]}"; do
    for _ in $(seq 100); do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.1
    done
  done
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

# fail ends run $1 with a message and the logs of that run, unless the
# check is already over and is stopping its processes.
fail() {
  local dir="$work/$1" log
  shift
  [[ -e $work/stop ]] && exit 1
  echo "budgets: $(<"$dir/name"), run $(basename "$dir"): $*" >&2
  for log in "$dir"/*.log; do
    [[ -s "$log" ]] || continue
    echo "--- run $(basename "$dir"), $(basename "$log")" >&2
    cat "$log" >&2
  done
  exit 1
}

# pause sleeps $1 seconds in a run, a second at a time, and ends the run
# quietly once the check is over.
pause() {
  local i
  for ((i = 0; i < $1; i++)); do
    [[ -e $work/stop ]] && exit 1
    sleep 1
  done
}

# sample prints the highest RSS, PSS and anonymous memory of pid $2 over 5
# samples, in bytes, for run $1.
sample() {
  local k=$1 pid=$2 rss=0 pss=0 anon=0 r p a
  for _ in 1 2 3 4 5; do
    r=$(awk '/^VmRSS:/ { print $2 }' "/proc/$pid/status" 2>/dev/null) || fail "$k" "process $pid exited while being measured"
    a=$(awk '/^RssAnon:/ { print $2 }' "/proc/$pid/status" 2>/dev/null) || fail "$k" "process $pid exited while being measured"
    p=$(awk '/^Pss:/ { print $2 }' "/proc/$pid/smaps_rollup" 2>/dev/null) || fail "$k" "process $pid exited while being measured"
    [[ -n $r && -n $a && -n $p ]] || fail "$k" "process $pid has no VmRSS, RssAnon or Pss"
    ((r * 1024 > rss)) && rss=$((r * 1024))
    ((p * 1024 > pss)) && pss=$((p * 1024))
    ((a * 1024 > anon)) && anon=$((a * 1024))
    sleep 1
  done
  echo "$rss $pss $anon"
}

# tasks_json prints the scheduled tasks a joined agent is measured with, as the agent
# keeps them (ADR 0053): ten shell commands and ten requests to the control plane at
# $1, each every minute, so the agent runs twenty in each minute it's measured. An
# agent from before tasks has nothing that reads them.
tasks_json() {
  local api=$1 now sep="" i
  now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  printf '['
  for i in $(seq 10); do
    printf '%s{"ref":{"Kind":"task","Scope":"env_budgets","Name":"shell-%d"},"spec":{"shell":{"command":"echo %d"},"schedule":"* * * * *","timeZone":"UTC"},"last_due":"%s"}' "$sep" "$i" "$i" "$now"
    sep=,
    printf ',{"ref":{"Kind":"task","Scope":"env_budgets","Name":"ping-%d"},"spec":{"request":{"url":"http://%s/healthz"},"schedule":"* * * * *","timeZone":"UTC"},"last_due":"%s"}' "$i" "$api" "$now"
  done
  printf ']\n'
}

# connections saves $connection_count connections on the control plane of run
# $1, half of them to S3 storage and half to a mail server, so it's measured
# keeping them and checking each on its schedule, as an install that has some
# does (#799): the checker's next look, within a minute, checks them all, well
# within the settle. Each is on a loopback port nothing answers, which a check
# is refused before it dials, where the server can run a check at all, so
# nothing leaves this machine. A build from before connections were checked
# keeps them all the same.
connection_count=${CONNECTIONS:-20}
claim_bin="$work/claim"
(cd "$(dirname "$0")/.." && go build -o "$claim_bin" ./scripts/claim) || { echo "budgets: can't build scripts/claim" >&2; exit 1; }
connections() {
  local dir="$work/$1" i keys claim link
  "$dir/control" connections --help >/dev/null 2>&1 || {
    echo "this build has no connections, so it keeps none" >>"$dir/connections.log"
    return 0
  }
  # Saving one takes an owner, and local access that may make changes.
  claim=$("$dir/control" claim --data-dir "$dir/control.d" 2>>"$dir/connections.log") || fail "$1" "dockwell claim failed"
  link=$(grep -o 'http://localhost:[0-9]*/claim#[A-Za-z0-9_-]*' <<<"$claim" | sed -n '1p') || true
  [[ -n "$link" ]] || fail "$1" "dockwell claim printed no claim link"
  "$claim_bin" "$link" >>"$dir/connections.log" 2>&1 || fail "$1" "can't claim the install"
  DOCKWELL_DATA_DIR="$dir/control.d" "$dir/control" login --local >>"$dir/connections.log" 2>&1 ||
    fail "$1" "dockwell login --local failed"
  keys="$dir/keys"
  printf 'AKIDEXAMPLE\n' >"$keys.id"
  printf 'budgets-secret\n' >"$keys.secret"
  printf 'notes@example.com\n' >"$keys.user"
  for ((i = 1; i <= connection_count; i++)); do
    if ((i % 2)); then
      DOCKWELL_DATA_DIR="$dir/control.d" "$dir/control" connections create "bucket-$i" --yes --kind s3 --reach every \
        --s3-endpoint https://127.0.0.1:9 --s3-bucket "bucket-$i" --s3-path-style \
        --s3-access-key-id-file "$keys.id" --s3-secret-key-file "$keys.secret" >>"$dir/connections.log" 2>&1 ||
        fail "$1" "saving the connection bucket-$i failed"
    else
      DOCKWELL_DATA_DIR="$dir/control.d" "$dir/control" connections create "mail-$i" --yes --kind smtp --reach every \
        --smtp-host 127.0.0.1 --smtp-port 9 --smtp-security none --smtp-sender notes@example.com \
        --smtp-user-file "$keys.user" --smtp-password-file "$keys.secret" >>"$dir/connections.log" 2>&1 ||
        fail "$1" "saving the connection mail-$i failed"
    fi
  done
}

# run measures a control plane of the full build $2 and an agent of the
# agent build $3, called $4, as run $1, and writes their figures to
# $work/$1/figures.
run() {
  local k=$1 dir="$work/$1" api="" control agent ticket connected figures mode=${5:-plain}
  mkdir -p "$dir"
  echo "$4" >"$dir/name"
  cp "$2" "$dir/control"
  cp "$3" "$dir/agent"

  # The control plane, with its own agent, in one process.
  "$dir/control" run --listen 127.0.0.1:0 --agent-listen 127.0.0.1:0 --data-dir "$dir/control.d" --log-format json \
    >"$dir/control.log" 2>&1 &
  control=$!
  echo "$control" >>"$work/pids"
  for _ in $(seq 300); do
    api=$(sed -n 's/.*"listener":"control plane","addr":"\([^"]*\)".*/\1/p' "$dir/control.log")
    [[ -n "$api" ]] && curl -fsS "http://$api/healthz" >/dev/null 2>&1 && break
    sleep 0.1
  done
  [[ -n "$api" ]] || fail "$k" "the control plane didn't say where it listens within 30 s"
  curl -fsS "http://$api/healthz" >/dev/null 2>&1 || fail "$k" "the control plane didn't answer /healthz on $api within 30 s"
  connections "$k"
  figures=
  if [[ $mode == plain ]]; then
    pause "$settle"
    kill -0 "$control" 2>/dev/null || fail "$k" "the control plane exited before it was measured"
    figures=$(sample "$k" "$control")
  else
    "$work/logload" "$dir/docker" 127.0.0.1:0 >"$dir/logload.log" 2>&1 &
    echo "$!" >>"$work/pids"
    for _ in $(seq 100); do [[ -S $dir/docker/docker.sock ]] && break; sleep 0.1; done
    [[ -S $dir/docker/docker.sock ]] || fail "$k" "the fake Docker engine didn't start"
    export DOCKER_HOST="unix://$dir/docker/docker.sock" SSL_CERT_FILE="$work/receiver/ca.pem"
  fi

  # A server that joins it with a ticket, running the agent build.
  ticket=$("$dir/control" token create --data-dir "$dir/control.d" 2>>"$dir/control.log" |
    awk '$1 == "dockwell" && $2 == "join" { print $3 }')
  [[ -n "$ticket" ]] || fail "$k" "dockwell token create printed no ticket"
  "$dir/agent" join --data-dir "$dir/agent.d" --name "budgets-agent-$k" "$ticket" >"$dir/join.log" 2>&1 ||
    fail "$k" "dockwell join failed"
  # It runs with tasks scheduled, as a server that has some does.
  mkdir -p "$dir/agent.d/agent/tasks"
  tasks_json "$api" >"$dir/agent.d/agent/tasks/tasks.json"
  "$dir/agent" run --data-dir "$dir/agent.d" --log-format json >"$dir/agent.log" 2>&1 &
  agent=$!
  echo "$agent" >>"$work/pids"
  connected=0
  for _ in $(seq 300); do
    connected=$(awk -f "$connected_awk" "$dir/control.log")
    ((connected >= 2)) && break
    sleep 0.1
  done
  ((connected >= 2)) || fail "$k" "the joined agent didn't connect within 30 s"
  if [[ $mode == drain ]]; then
    export DOCKWELL_DATA_DIR="$dir/control.d"
    {
      "$dir/control" environments create telemetry --yes &&
      "$dir/control" services create exporter --on "budgets-agent-$k" --environment telemetry --app-image fixture/app:1 --yes &&
      "$dir/control" connections create receiver --kind loki --loki-url "$sink/loki/api/v1/push" --reach every --yes &&
      "$dir/control" drains create idle --connection receiver --environment telemetry --yes
    } >>"$dir/connections.log" 2>&1 || fail "$k" "could not start the idle drain"
  elif [[ $mode == metrics ]]; then
    # The same idle drain, to OTLP over HTTP, sending its app's logs and
    # metrics (ADR 0141 slice 2). The settle covers several minutes sent.
    export DOCKWELL_DATA_DIR="$dir/control.d"
    {
      "$dir/control" environments create telemetry --yes &&
      "$dir/control" services create exporter --on "budgets-agent-$k" --environment telemetry --app-image fixture/app:1 --yes &&
      "$dir/control" connections create receiver --kind otlp --otlp-url "$sink/v1/logs" --reach every --yes &&
      "$dir/control" drains create idle --connection receiver --send container-logs --send container-metrics --environment telemetry --yes
    } >>"$dir/connections.log" 2>&1 || fail "$k" "could not start the idle drain of logs and metrics"
  fi
  pause "$settle"
  kill -0 "$agent" 2>/dev/null || fail "$k" "the agent exited before it was measured"
  figures="${figures:+$figures }$(sample "$k" "$agent")"
  echo "$figures" >"$dir/figures"
}

# median prints the median of its arguments.
median() {
  local -a s
  mapfile -t s < <(printf '%s\n' "$@" | sort -n)
  local n=${#s[@]}
  if ((n % 2)); then echo "${s[n / 2]}"; else echo $(((s[n / 2 - 1] + s[n / 2]) / 2)); fi
}

mb() { awk -v b="$1" 'BEGIN { printf "%.1f MB", b / 1e6 }'; }
budget() { awk -v b="$1" 'BEGIN { printf "%d MB", b / 1e6 }'; }
delta() { awk -v d="$1" 'BEGIN { printf "%+.1f MB", d / 1e6 }'; }
status() { if (($1 < $2)); then echo "Within budget"; else echo "Over budget"; fi; }

# Each plain run records control RSS, PSS and anonymous, then the
# agent's. A drain run records just its agent's three measurements.
column() {
  local i=$1 first=$2 k
  local -a f
  for ((k = first; k < first + runs; k++)); do
    read -ra f <"$work/$k/figures"
    echo "${f[i]}"
  done
}

if [[ -n $baseline ]]; then
  echo "budgets: measuring $runs runs each of $bin with $agent_bin, and of $baseline with $baseline_agent, $stagger s apart, after $settle s each"
else
  echo "budgets: measuring $runs runs of $bin with $agent_bin, $stagger s apart, after $settle s each"
fi
# Older builds may print the root help with a successful exit code.
supports_drains() {
  "$1" drains create --help 2>/dev/null | grep -F 'dockwell drains create ' >/dev/null
}
supports_metrics() {
  "$1" connections create --help 2>/dev/null | grep -F -- '--otlp-protocol' >/dev/null
}
drain_note="Skipped the idle log drain comparison because it needs two builds with drain support."
drain_base=
if [[ -n $baseline ]] && supports_drains "$bin" && supports_drains "$baseline"; then
  # Each overlay is compiled from its own commit. Never substitute the
  # current agent for a different baseline, or use an overlay for plain RSS.
  scripts/drain-stand.sh "$work/receiver" agent
  companion="$(dirname "$baseline_agent")/dockwell-agent-drains"
  source_dir=${BASELINE_SOURCE:-}
  if [[ -z $source_dir && $baseline_agent == */bin/dockwell-agent ]]; then
    source_dir=${baseline_agent%/bin/dockwell-agent}
  fi
  if [[ -x $companion ]]; then
    drain_base=$companion
  elif cmp -s "$agent_bin" "$baseline_agent"; then
    drain_base="$work/receiver/dockwell-agent"
  elif [[ -n $source_dir && -x $source_dir/scripts/drain-stand.sh ]]; then
    (cd "$source_dir" && scripts/drain-stand.sh "$work/base-receiver" agent)
    drain_base="$work/base-receiver/dockwell-agent"
  else
    drain_note="Skipped the idle log drain comparison because the baseline test agent was unavailable."
  fi
fi
if [[ -n $drain_base ]]; then
  go build -o "$work/logload" ./scripts/logload
  python3 scripts/drain-sink.py "$work/receiver" >"$work/sink" &
  echo "$!" >>"$work/pids"
  for _ in $(seq 100); do [[ -s "$work/sink" ]] && break; sleep 0.1; done
  sink=$(cat "$work/sink")
  [[ -n $sink ]] || { echo "budgets: the local receiver didn't start" >&2; exit 1; }
  drain_note="Only the idle log drain row uses a local TLS receiver and a test build of each agent."
fi
# Runs 0 to runs - 1 are this build's, and the next as many the baseline's.
this_jobs=()
base_jobs=()
drain_jobs=()
metrics_jobs=()
for ((k = 0; k < runs; k++)); do
  ((k == 0)) || sleep "$stagger"
  run "$k" "$bin" "$agent_bin" "this build" &
  this_jobs+=($!)
  if [[ -n $baseline ]]; then
    sleep "$stagger"
    run "$((runs + k))" "$baseline" "$baseline_agent" "$baseline_name" &
    base_jobs+=($!)
  fi
  if [[ -n $drain_base ]]; then
    sleep "$stagger"
    run "$((2*runs + k))" "$bin" "$work/receiver/dockwell-agent" "this build with one drain" drain &
    drain_jobs+=($!)
    sleep "$stagger"
    run "$((3*runs + k))" "$baseline" "$drain_base" "$baseline_name with one drain" drain &
    drain_jobs+=($!)
    if supports_metrics "$bin"; then
      sleep "$stagger"
      run "$((4*runs + k))" "$bin" "$work/receiver/dockwell-agent" "this build with one drain of logs and metrics" metrics &
      metrics_jobs+=($!)
    fi
  fi
done
failed=0
for job in "${this_jobs[@]}"; do wait "$job" || failed=1; done
((failed == 0)) || exit 1
# A baseline that fails takes the comparison with it, not the check.
baseline_failed=
for job in "${base_jobs[@]}"; do wait "$job" || baseline_failed=1; done
if [[ -n $baseline_failed ]]; then
  note="Runs of $baseline_name failed, so there's no comparison with it. Their logs are in this check's output. Every run of this build finished, and only this build's figures can fail the check."
  if [[ ${GITHUB_ACTIONS:-} == true ]]; then
    echo "::warning title=No comparison::$note"
  else
    echo "budgets: $note" >&2
  fi
  baseline=
fi

metrics_runs=${#metrics_jobs[@]}
for job in "${metrics_jobs[@]}"; do wait "$job" || metrics_runs=0; done
for job in "${drain_jobs[@]}"; do
  if ! wait "$job"; then
    drain_base=
    drain_note="Skipped the idle log drain comparison because a test run failed. See the job log."
  fi
done
if [[ -n $baseline_failed ]]; then
  drain_base=
  drain_note="Skipped the idle log drain comparison because the baseline runs failed."
fi

# medians fills the associative array named $2 with the medians of one
# binary's runs, starting at run $1: control_rss and so on, and for RSS each
# run's figure (control_rss_runs) and their range (control_rss_range).
# shellcheck disable=SC2034 # into names the caller's array
medians() {
  local first=$1 i name
  local -n into=$2
  local -a names=(control_rss control_pss control_anon agent_rss agent_pss agent_anon) col
  if [[ ${3:-} == drain ]]; then names=(drain_agent_rss drain_agent_pss drain_agent_anon); fi
  if [[ ${3:-} == metrics ]]; then names=(metrics_agent_rss metrics_agent_pss metrics_agent_anon); fi
  for i in "${!names[@]}"; do
    name=${names[i]}
    mapfile -t col < <(column "$i" "$first")
    into["$name"]=$(median "${col[@]}")
    if [[ $name == *_rss ]]; then
      into["${name}_runs"]=$(IFS=,; echo "${col[*]}")
      into["${name}_range"]=$(printf '%s\n' "${col[@]}" | sort -n |
        awk 'NR == 1 { lo = $1 } { hi = $1 } END { printf "%.1f to %.1f MB", lo / 1e6, hi / 1e6 }')
    fi
  done
}
declare -A this=([agent_build]=agent) base=([agent_build]="$baseline_agent_build")
medians 0 this
this[version]=$("$bin" version | awk '$1 == "dockwell" { print $2 }')
this[commit]=$("$bin" version | awk '$1 == "commit" { print $2 }')
if [[ -n $baseline ]]; then
  medians "$runs" base
  base[version]=$("$baseline" version 2>/dev/null | awk '$1 == "dockwell" { print $2 }' || true)
  base[commit]=$("$baseline" version 2>/dev/null | awk '$1 == "commit" { print $2 }' || true)
fi
if [[ -n $drain_base ]]; then
  medians "$((2*runs))" this drain
  medians "$((3*runs))" base drain
  ((metrics_runs == 0)) || medians "$((4*runs))" this metrics
fi
agent_rss=${this[agent_rss]}
control_rss=${this[control_rss]}

table=$(
  cat <<EOF
| Idle, after $settle s | RSS | PSS | Anonymous | Budget | Result |
| --- | ---: | ---: | ---: | ---: | --- |
| An agent on its own, the agent build | $(mb "$agent_rss") | $(mb "${this[agent_pss]}") | $(mb "${this[agent_anon]}") | $(budget "$agent_budget") | $(status "$agent_rss" "$agent_budget") |
| A control plane with its own agent, the full build | $(mb "$control_rss") | $(mb "${this[control_pss]}") | $(mb "${this[control_anon]}") | $(budget "$control_budget") | $(status "$control_rss" "$control_budget") |
EOF
)
if [[ -n $drain_base ]]; then
  table+=$'\n'"| An agent sending to one idle log drain | $(mb "${this[drain_agent_rss]}") | $(mb "${this[drain_agent_pss]}") | $(mb "${this[drain_agent_anon]}") | None | Informational |"
  if [[ -n ${this[metrics_agent_rss]:-} ]]; then
    table+=$'\n'"| An agent sending logs and metrics to one idle OTLP drain | $(mb "${this[metrics_agent_rss]}") | $(mb "${this[metrics_agent_pss]}") | $(mb "${this[metrics_agent_anon]}") | None | Informational |"
  fi
fi
echo "$table"
echo "$drain_note"
warning=
if ((agent_rss >= agent_warn && agent_rss < agent_budget)); then
  warning="An agent on its own idles at $(mb "$agent_rss") RSS, over the $(budget "$agent_warn") warning line. This check fails at $(budget "$agent_budget"). Compare with main's figures to find what grew it, and trim it while the change is small."
  if [[ ${GITHUB_ACTIONS:-} == true ]]; then
    echo "::warning title=Agent memory::$warning"
  else
    echo "budgets: $warning" >&2
  fi
fi
comparison=
# builds says which build each figure came from, for the job summary, and in
# budgets.json for footprint-comment.yml, which posts it as it is. A baseline
# without an agent build compares its full build, as an agent.
builds="The agent ran the agent build, and the control plane the full build."
if [[ -n $baseline && $baseline_agent_build == full ]]; then
  builds="Each control plane ran its commit's full build. $baseline_name has no agent build, so its agent figure is its full build running as an agent, as a server that joined ran it then, against this commit's agent build."
elif [[ -n $baseline ]]; then
  builds="Each agent ran its commit's agent build, and each control plane its full build."
fi
if [[ -n $baseline ]]; then
  # Plain variables: shellcheck 0.9, as CI runs it, can't parse an
  # associative array's index inside $(( )).
  base_agent_rss=${base[agent_rss]}
  base_control_rss=${base[control_rss]}
  agent_change=$((agent_rss - base_agent_rss))
  control_change=$((control_rss - base_control_rss))
  comparison=$(
    cat <<EOF
| Idle, after $settle s, RSS | This build | $baseline_name | Change | Runs of this build | Runs of $baseline_name |
| --- | ---: | ---: | ---: | ---: | ---: |
| An agent on its own | $(mb "$agent_rss") | $(mb "${base[agent_rss]}") | $(delta "$agent_change") | ${this[agent_rss_range]} | ${base[agent_rss_range]} |
| A control plane with its own agent | $(mb "$control_rss") | $(mb "${base[control_rss]}") | $(delta "$control_change") | ${this[control_rss_range]} | ${base[control_rss_range]} |
EOF
  )
  if [[ -n $drain_base ]]; then
    drain_rss=${this[drain_agent_rss]}
    base_drain_rss=${base[drain_agent_rss]}
    comparison+=$'\n'"| An agent sending to one idle log drain | $(mb "$drain_rss") | $(mb "$base_drain_rss") | $(delta "$((drain_rss - base_drain_rss))") | ${this[drain_agent_rss_range]} | ${base[drain_agent_rss_range]} |"
  fi
  echo
  echo "$comparison"
  echo "$builds"
fi
if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### Memory at idle"
    echo
    echo "$table"
    echo
    echo "$drain_note"
    echo
    if [[ -n $warning ]]; then
      echo "**$warning**"
      echo
    fi
    echo "dockwell ${this[version]}${this[commit]:+ at ${this[commit]}}, with GOMEMLIMIT=$GOMEMLIMIT." \
      "Each figure is the median of $runs runs, and a run's is the highest of 5 samples, 1 s apart." \
      "Anonymous memory is what dockwell allocated. The rest of RSS is pages of the binary, which the kernel can drop and read again."
    if [[ -n $comparison ]]; then
      echo
      echo "#### Against $baseline_name"
      echo
      echo "$comparison"
      echo
      echo "Both were measured on this runner, $runs runs each, alternating and started $stagger s apart." \
        "$baseline_name is dockwell ${base[version]:-of an unknown version}${base[commit]:+ at ${base[commit]}}." \
        "$builds"
    elif [[ -n $baseline_failed ]]; then
      echo
      echo "**$note**"
    fi
  } >>"$GITHUB_STEP_SUMMARY"
fi

# figures prints the figures in the associative array named $1 as JSON
# members, indented by $2. agent_build is the build the agent figure comes
# from: agent, or full for a baseline from before there were two builds.
figures() {
  local -n of=$1
  local in=$2 v
  printf '%s"version": "%s",\n%s"commit": "%s",\n' "$in" "${of[version]}" "$in" "${of[commit]}"
  printf '%s"agent_build": "%s",\n' "$in" "${of[agent_build]}"
  if [[ -n $drain_base ]]; then
    for v in drain_agent_rss drain_agent_pss drain_agent_anon; do
      printf '%s"%s_bytes": %s,\n' "$in" "$v" "${of[$v]}"
    done
    printf '%s"drain_agent_rss_runs_bytes": [%s],\n' "$in" "${of[drain_agent_rss_runs]}"
  fi
  if [[ -n ${of[metrics_agent_rss]:-} ]]; then
    for v in metrics_agent_rss metrics_agent_pss metrics_agent_anon; do
      printf '%s"%s_bytes": %s,\n' "$in" "$v" "${of[$v]}"
    done
  fi
  for v in agent_rss agent_pss agent_anon control_rss control_pss control_anon; do
    printf '%s"%s_bytes": %s,\n' "$in" "$v" "${of[$v]}"
  done
  printf '%s"agent_rss_runs_bytes": [%s],\n%s"control_rss_runs_bytes": [%s]' \
    "$in" "${of[agent_rss_runs]}" "$in" "${of[control_rss_runs]}"
}
# json_string prints $1 as a JSON string.
json_string() {
  local text=$1
  text=${text//\\/\\\\}
  text=${text//\"/\\\"}
  text=${text//$'\t'/\\t}
  text=${text//$'\n'/\\n}
  printf '"%s"' "$text"
}
if [[ -n "$out" ]]; then
  {
    echo "{"
    figures this "  "
    echo ","
    if [[ -n $baseline ]]; then
      echo '  "baseline": {'
      figures base "    "
      echo
      echo "  },"
    fi
    printf '  "builds": %s,\n' "$(json_string "$builds $drain_note")"
    printf '  "settle_seconds": %s,\n  "stagger_seconds": %s,\n  "runs": %s,\n' "$settle" "$stagger" "$runs"
    printf '  "agent_budget_bytes": %s,\n  "agent_warn_bytes": %s,\n  "control_budget_bytes": %s\n' \
      "$agent_budget" "$agent_warn" "$control_budget"
    echo "}"
  } >"$out"
fi

over=0
if ((agent_rss >= agent_budget)); then
  echo "budgets: an agent on its own idles at $(mb "$agent_rss") RSS, over its $(budget "$agent_budget") budget." \
    "Compare with main's figures to find the change that grew it, then trim it or argue for a new budget in the PRD." >&2
  over=1
fi
if ((control_rss >= control_budget)); then
  echo "budgets: a control plane with its own agent idles at $(mb "$control_rss") RSS, over its $(budget "$control_budget") budget." \
    "Compare with main's figures to find the change that grew it, then trim it or argue for a new budget in the PRD." >&2
  over=1
fi
exit "$over"
