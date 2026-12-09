#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Downloads the modules of go.mod and tools/go.mod, trying again when the
# module proxy breaks a download off (#1139).
#
#   scripts/go-mod-download.sh
#
# Go falls back from GOPROXY's first entry only on a 404 or 410, not on a
# stream the proxy cut short, and a build that meets one fails before any test
# runs. Downloading first, with a few tries, leaves the build nothing to fetch.
# A cache that setup-go restored makes this quick.
set -euo pipefail

cd "$(dirname "$0")/.."

tries=3
for try in $(seq 1 "$tries"); do
	if go mod download && go -C tools mod download; then
		exit 0
	fi
	if [ "$try" -lt "$tries" ]; then
		wait=$((try * 15))
		echo "Downloading Go modules failed on try $try of $tries. Trying again in ${wait}s." >&2
		sleep "$wait"
	fi
done
echo "::error::Go modules didn't download after $tries tries. The module proxy may be down: run the job again later." >&2
exit 1
