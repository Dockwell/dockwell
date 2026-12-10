#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Exercises scripts/docker-e2e.sh's start-up port guard and loopback-alias
# helpers without Docker, including a host where 127.0.0.2:443 is already held
# at start-up (C1, M3).
set -euo pipefail

repo_root=$(cd "$(dirname "$0")/.." && pwd)
script="$repo_root/scripts/docker-e2e.sh"

# 1. Verify stop_dockwell and wait_for_dockwell are defined before the start-up guard invokes them (C1).
stop_line=$(grep -n '^stop_dockwell()' "$script" | head -n 1 | cut -d: -f1)
wait_line=$(grep -n '^wait_for_dockwell()' "$script" | head -n 1 | cut -d: -f1)
guard_line=$(grep -n '^configure_ingress_listen_override "start-up"' "$script" | head -n 1 | cut -d: -f1)
if [[ -z "$stop_line" || -z "$wait_line" || -z "$guard_line" ]]; then
  echo "docker-e2e-guard-test: could not locate stop_dockwell/wait_for_dockwell/start-up guard in $script" >&2
  exit 1
fi
if ((stop_line >= guard_line || wait_line >= guard_line)); then
  echo "docker-e2e-guard-test: stop_dockwell ($stop_line) and wait_for_dockwell ($wait_line) must be defined before start-up guard ($guard_line)" >&2
  exit 1
fi

# 2. Extract the real start_dockwell, stop_dockwell, wait_for_dockwell, and guard functions from scripts/docker-e2e.sh.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

awk '/^start_dockwell\(\)/,/^}/' "$script" >"$tmp/funcs.sh"
awk '/^stop_dockwell\(\)/,/^wait_for_dockwell\(\)/ { print } /^wait_for_dockwell\(\)/,/^}/ { if (!/^wait_for_dockwell\(\)/) print }' "$script" >>"$tmp/funcs.sh"
awk '/^is_loopback_alias_addr\(\)/,/^# The ingress'\''s part needs ports/' "$script" | sed '$d' >>"$tmp/funcs.sh"

run_case() {
  local name="$1" tcp_ss="$2" udp_ss="$3" ss_exit="$4" want_exit="$5" want_http="$6" want_https="$7" want_restarted="$8"
  local case_dir="$tmp/$name"
  mkdir -p "$case_dir/bin"

  cat >"$case_dir/bin/ss" <<EOF
#!/usr/bin/env bash
if [[ "$ss_exit" != 0 ]]; then
  exit "$ss_exit"
fi
for arg in "\$@"; do
  if [[ "\$arg" == *aun* || "\$arg" == *lun* ]]; then
    printf '%s' "$udp_ss"
    exit 0
  fi
done
printf '%s' "$tcp_ss"
EOF
  cat >"$case_dir/bin/ip" <<'EOF'
#!/usr/bin/env bash
if [[ "$1" == "-6" ]]; then
  echo "1: lo    inet6 ::1/128 scope host"
  exit 0
fi
echo "1: lo    inet 127.0.0.1/8 scope host lo"
echo "2: docker0 inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0"
echo "3: br-deadbeef inet 172.18.0.1/16 brd 172.18.255.255 scope global br-deadbeef"
echo "4: eth0  inet 192.0.2.10/24 brd 192.0.2.255 scope global eth0"
EOF
  cat >"$case_dir/bin/curl" <<'EOF'
#!/usr/bin/env bash
if [[ -f "${FAKE_RUNNING_FILE:?}" ]]; then
  echo "ok"
  exit 0
fi
exit 7
EOF
  cat >"$case_dir/dockwell-stub" <<'EOF'
#!/usr/bin/env bash
printf 'HTTP=%s HTTPS=%s TEST=%s\n' "${DOCKWELL_TEST_HTTP_LISTEN:-}" "${DOCKWELL_TEST_HTTPS_LISTEN:-}" "${DOCKWELL_TEST:-}" >>"${FAKE_STARTS:?}"
touch "${FAKE_RUNNING_FILE:?}"
echo "connected to the control plane"
trap 'rm -f "${FAKE_RUNNING_FILE:?}"; exit 0' TERM INT
while true; do sleep 0.05; done
EOF
  chmod +x "$case_dir/bin/ss" "$case_dir/bin/ip" "$case_dir/bin/curl" "$case_dir/dockwell-stub"

  local out status=0
  set +e
  out=$(
    PATH="$case_dir/bin:$PATH" \
      FAKE_RUNNING_FILE="$case_dir/running" \
      FAKE_STARTS="$case_dir/starts.log" \
      bash -euo pipefail -c '
        as_dockwell=()
        priv() { "$@"; }
        fail() { echo "FAIL: $*" >&2; exit 1; }
        bin="$1"
        addr="127.0.0.1:7697"
        data="$2/data"
        catalog_dir="$2/catalog"
        DOCKWELL_ACME_DIRECTORY_URL="https://localhost:14000/dir"
        DOCKWELL_ACME_ROOTS="$2/cert.pem"
        log="$2/dockwell.log"
        test_http_listen=""
        test_https_listen=""
        mkdir -p "$data" "$catalog_dir"
        source "$3"
        start_dockwell
        trap "kill \$pid 2>/dev/null || true" EXIT
        for _ in $(seq 50); do grep -q "connected to the control plane" "$log" 2>/dev/null && break; sleep 0.02; done
        configure_ingress_listen_override "start-up"
        printf "RESULT http=%s https=%s starts=%s\n" "$test_http_listen" "$test_https_listen" "$(wc -l <"$FAKE_STARTS")"
      ' _ "$case_dir/dockwell-stub" "$case_dir" "$tmp/funcs.sh" 2>&1
  )
  status=$?
  set -e

  if [[ "$status" != "$want_exit" ]]; then
    echo "FAIL [$name]: exit=$status want=$want_exit" >&2
    echo "$out" >&2
    exit 1
  fi
  if [[ "$want_exit" == 0 ]]; then
    local want_starts=1
    [[ "$want_restarted" == 1 ]] && want_starts=2
    local want_line="RESULT http=$want_http https=$want_https starts=$want_starts"
    if ! grep -Fq "$want_line" <<<"$out"; then
      echo "FAIL [$name]: got:" >&2
      echo "$out" >&2
      echo "want: $want_line" >&2
      exit 1
    fi
    if [[ "$want_restarted" == 1 ]]; then
      local last_start
      last_start=$(tail -n 1 "$case_dir/starts.log")
      if [[ "$last_start" != "HTTP=$want_http HTTPS=$want_https TEST=1" ]]; then
        echo "FAIL [$name]: restarted env = $last_start" >&2
        exit 1
      fi
    fi
  fi
}

https_hosts="127.0.0.1,::"
http_hosts="127.0.0.1,::,192.0.2.10"
run_case "clean-host" "" "" 0 0 "" "" 0
run_case "runner-native-alias-443" $'LISTEN 0 128 127.0.0.2:443 0.0.0.0:* users:(("outbound-proxy",pid=99,fd=3))\n' "" 0 0 "" "$https_hosts" 1
run_case "runner-mapped-alias-443" $'LISTEN 0 128 [::ffff:127.0.0.2]:443 [::]:*\n' "" 0 0 "" "$https_hosts" 1
run_case "runner-hex-alias-80" $'LISTEN 0 128 [::ffff:7f00:0002]:80 [::]:*\n' "" 0 0 "$http_hosts" "" 1
run_case "blocking-primary-loopback" $'LISTEN 0 128 127.0.0.1:443 0.0.0.0:*\n' "" 0 1 "" "" 0
run_case "blocking-ipv6-loopback" $'LISTEN 0 128 [::1]:443 [::]:*\n' "" 0 1 "" "" 0
run_case "blocking-connected-udp-443" "" $'ESTAB 0 0 127.0.0.1:443 127.0.0.1:9\n' 0 1 "" "" 0
run_case "ss-failure" "" "" 2 1 "" "" 0

echo "docker-e2e-guard-test: all start-up guard cases passed."
