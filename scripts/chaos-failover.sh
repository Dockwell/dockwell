#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

if [[ ${CHAOS_HOST_FAULTS:-} != 1 || ${CHAOS_FAILOVER:-} != @(pr|nightly) ]]; then
  echo 'Database failover chaos needs CHAOS_HOST_FAULTS=1 and CHAOS_FAILOVER=pr or nightly on the disposable Docker runner.' >&2
  exit 2
fi

build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT
evidence=$(mktemp -d "${TMPDIR:-/tmp}/failover-evidence-XXXXXX")
trap 'sudo -n chown -R "$(id -u):$(id -g)" "$evidence"; find "$evidence" -mindepth 1 -maxdepth 1 -type d -name "chaos-failover-*" -exec mv -t "${TMPDIR:-/tmp}" {} +; rmdir "$evidence"; rm -rf "$build"' EXIT
go test -c -o "$build/databases.test" ./internal/control/databases
# Run as root only for the real nftables lease guard and scoped packet drops.
sudo -n env DOCKWELL_TEST=1 DOCKWELL_TEST_DOCKER=1 CHAOS_HOST_FAULTS=1 \
  CHAOS_FAILOVER="$CHAOS_FAILOVER" CHAOS_FAILOVER_ONLY="${CHAOS_FAILOVER_ONLY:-}" TMPDIR="$evidence" \
  "$build/databases.test" -test.v -test.run '^TestDatabaseFailoverChaos$' -test.timeout 52m
