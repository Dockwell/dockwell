#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Route only the stand's TEST-NET-1 address to the local TLS receiver. Go's
# overlay keeps the fixture out of released binaries, including agent builds.
set -euo pipefail
out=${1:?directory}
mkdir -p "$out"
out=$(realpath "$out")
src=$(realpath internal/netguard/drain.go)
sed 's@return Dialer(o)(ctx, network, address)@host, port, err := net.SplitHostPort(address); if err != nil || host != "192.0.2.1" {return nil, ErrForbidden}; return (\&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1",port))@' "$src" >"$out/drain.go"
grep -q '192.0.2.1' "$out/drain.go"
printf '{"Replace":{"%s":"%s"}}\n' "$src" "$out/drain.go" >"$out/overlay.json"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
  -subj '/CN=drain-stand' -addext 'subjectAltName=IP:192.0.2.1' -keyout "$out/key.pem" -out "$out/ca.pem" 2>/dev/null
if [[ ${2:-} == agent ]]; then
  if [[ ${DRAIN_LOAD:-0} == 1 ]]; then
    # The stand's fake containers are ready immediately. Skip the seven
    # seconds per deploy before the measurement of 128 writers starts.
    rollout=$(realpath internal/resource/container/rollout.go)
    sed -E 's/(Default(Settle|Soak) = )[25] \* time.Second/\11 * time.Millisecond/' "$rollout" >"$out/rollout.go"
    printf '{"Replace":{"%s":"%s","%s":"%s"}}\n' "$src" "$out/drain.go" "$rollout" "$out/rollout.go" >"$out/overlay.json"
  fi
  CGO_ENABLED=0 go build -trimpath -tags agent -overlay "$out/overlay.json" -o "$out/dockwell-agent" ./cmd/dockwell
else
  CGO_ENABLED=0 go build -trimpath -overlay "$out/overlay.json" -o "$out/dockwell" ./cmd/dockwell
fi
