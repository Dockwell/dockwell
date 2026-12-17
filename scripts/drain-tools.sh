#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Pinned Linux/amd64 releases for the receiver tests, never installed on PATH.
set -euo pipefail
out=${1:?usage: scripts/drain-tools.sh directory}
mkdir -p "$out"
cd "$out"
fetch() {
  local url=$1 hash=$2 archive=$3
  if ! echo "$hash  $archive" | sha256sum --check --status 2>/dev/null; then
    curl --retry 2 -fsSL "$url" -o "$archive"
  fi
  echo "$hash  $archive" | sha256sum --check >&2
}
fetch https://github.com/grafana/loki/releases/download/v3.5.5/loki-linux-amd64.zip \
  eefea8fd3701f2aae77ee7130be10973d51a33d9fa942075b8cefbf7f930868b loki.zip
unzip -oq loki.zip loki-linux-amd64
mv -f loki-linux-amd64 loki
fetch https://github.com/open-telemetry/opentelemetry-collector-releases/releases/download/v0.136.0/otelcol_0.136.0_linux_amd64.tar.gz \
  04daaf7518fb47509ace9d0e5fc30b4eac90527af74de588146a2081770a5ee8 otelcol.tar.gz
tar -xzf otelcol.tar.gz otelcol
chmod +x loki otelcol
pwd
