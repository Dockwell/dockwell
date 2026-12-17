#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail
stand=$(mktemp -d)
trap 'rm -rf "$stand"' EXIT
scripts/drain-stand.sh "$stand"
SSL_CERT_FILE="$stand/ca.pem" node web/e2e/logs.ts "$stand/dockwell" --drains "$@"
