#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Filter go list ./... to the packages for one Go test shard (#1204).
# The revision suite gets a runner to itself. Assign the other slow packages
# by measured CI time, then hash all other import paths, including new ones.
set -euo pipefail

shard=${1:-}
case $shard in
  1 | 2 | 3) ;;
  *) echo "usage: go list ./... | scripts/go-package-shard.sh <1|2|3>" >&2; exit 2 ;;
esac

while IFS= read -r pkg; do
  case ${pkg#github.com/dockwell/dockwell/} in
    internal/control) continue ;; # Go control plane runs this package.
    internal/revision) assigned=1 ;;
    internal/catalog/convert | internal/control/agentapi | internal/store) assigned=2 ;;
    internal/agent/logs | internal/auth | internal/cli | internal/control/fleet) assigned=3 ;;
    *)
      checksum=$(printf '%s' "$pkg" | cksum)
      assigned=$((2 + ${checksum%% *} % 2))
      ;;
  esac
  if [[ $assigned == "$shard" ]]; then printf '%s\n' "$pkg"; fi
done
