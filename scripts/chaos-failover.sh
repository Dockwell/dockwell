#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

if [[ ${CHAOS_HOST_FAULTS:-} != 1 || ${CHAOS_FAILOVER:-} != @(pr|nightly) ]]; then
  echo 'Database failover chaos needs CHAOS_HOST_FAULTS=1 and CHAOS_FAILOVER=pr or nightly on the disposable Docker runner.' >&2
  exit 2
fi

build=$(mktemp -d)
state="$build/state"
evidence=
cleanup() {
  local status=$?
  set +e
  if [[ -d $state ]]; then
    # Scope cleanup to the manifests written by this invocation, including
    # stopped containers whose endpoints are no longer on the bridge.
    sudo -n timeout 90s bash -s -- "$state" <<'CLEANUP' || true
shopt -s nullglob
for manifest in "$1"/chaos-failover-*/cleanup-scope; do
  read -r scope <"$manifest" || continue
  [[ $scope =~ ^env_[0-9A-Z]{26}$ ]] || continue
  project=${scope,,}
  table="chaos_${project: -12}"
  bridge="${project}_failover-chaos"
  for family in inet bridge; do
    for name in "$table" "${table}_srv_primary_lease" "${table}_srv_standby_lease"; do
      nft delete table "$family" "$name" 2>/dev/null || true
    done
  done
  for filter in "label=com.docker.compose.project=$project" "label=dev.dockwell.postgres.replica=$scope/svc_database" "network=$bridge"; do
    docker ps -aq --filter "$filter" | xargs -r docker rm -fv >/dev/null 2>&1 || true
  done
  docker volume ls -q --filter "label=com.docker.compose.project=$project" | xargs -r docker volume rm >/dev/null 2>&1 || true
  docker network rm "$bridge" >/dev/null 2>&1 || true
done
rm -rf -- "$1"
CLEANUP
  fi
  if [[ -n $evidence ]]; then
    sudo -n chown -R "$(id -u):$(id -g)" "$evidence" || true
  fi
  rm -rf -- "$build" || true
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

mkdir "$state"
evidence=$(mktemp -d "${TMPDIR:-/tmp}/failover-evidence-XXXXXX")
chmod 755 "$evidence"
test_timeout=16m
if [[ $CHAOS_FAILOVER == nightly || -n ${CHAOS_FAILOVER_ONLY:-} ]]; then
  test_timeout=43m
fi

go test -c -o "$build/databases.test" ./internal/control/databases
# Run as root for the real nftables lease guard and scoped packet drops.
sudo -n env DOCKWELL_TEST=1 DOCKWELL_TEST_DOCKER=1 CHAOS_HOST_FAULTS=1 \
  CHAOS_FAILOVER="$CHAOS_FAILOVER" CHAOS_FAILOVER_ONLY="${CHAOS_FAILOVER_ONLY:-}" \
  CHAOS_FAILOVER_EVIDENCE="$evidence" TMPDIR="$state" \
  "$build/databases.test" -test.v -test.run '^TestDatabaseFailoverChaos$' -test.timeout "$test_timeout"
