#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# A private, two-release apt repository for the Debian 12 systemd fixture.
# SHA256 values from Docker's bookworm/stable/binary-amd64 Packages index.
set -euo pipefail
dir=${1:?usage: docker-upgrade-fixture.sh DIR}
mkdir -p "$dir/pool" "$dir/dists/bookworm/stable/binary-amd64"
cd "$dir"
while read -r hash file; do
  if ! echo "$hash  pool/$file" | sha256sum --status -c -; then
    curl --retry 3 -fsSL "https://download.docker.com/linux/debian/dists/bookworm/pool/stable/amd64/$file" -o "pool/$file.tmp"
    echo "$hash  pool/$file.tmp" | sha256sum -c -
    mv "pool/$file.tmp" "pool/$file"
  fi
done <<'PACKAGES'
a3ace89c1a4c23fd160ee205fc26513487666b225f42904d137cd1f2f488fa28 containerd.io_1.7.25-1_amd64.deb
a2f30c25604def092bde60d7f6b3ab04d3bb446be2e7215552cc7737e1dd4c9c docker-ce-cli_27.5.0-1~debian.12~bookworm_amd64.deb
4ddc7a54df16f80edb14e422ac875cff7ad505acca733564b8363d668bf691e0 docker-ce-cli_27.5.1-1~debian.12~bookworm_amd64.deb
91196a52252df8412e4dafb2234446ba337020b48a2cea1d4a04cb0b4c405021 docker-ce_27.5.0-1~debian.12~bookworm_amd64.deb
0593feaaa4755fd8fb1888a37fc0398699962c25c79e72001aeca948210f0bce docker-ce_27.5.1-1~debian.12~bookworm_amd64.deb
PACKAGES
dpkg-scanpackages --multiversion pool /dev/null >dists/bookworm/stable/binary-amd64/Packages
