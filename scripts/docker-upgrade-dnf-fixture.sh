#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Docker's CentOS 9 stable x86_64 packages and SHA256s from its primary index.
set -euo pipefail
dir=${1:?usage: docker-upgrade-dnf-fixture.sh DIR}
mkdir -p "$dir"
cd "$dir"
while read -r hash file; do
  if ! echo "$hash  $file" | sha256sum --status -c -; then
    curl --retry 3 -fsSL "https://download.docker.com/linux/centos/9/x86_64/stable/Packages/$file" -o "$file.tmp"
    echo "$hash  $file.tmp" | sha256sum -c -
    mv "$file.tmp" "$file"
  fi
done <<'PACKAGES'
5a517f00a387fc008b98781f098bb29c741a70c54bfc7a56898aa9ec512c4416 containerd.io-1.7.25-3.1.el9.x86_64.rpm
cb48a0283339abac47bab80c856bc6bb896b16746ac41dbd48566c368337aab5 docker-ce-27.5.0-1.el9.x86_64.rpm
b511857a0287962bffec179058217bdabb274f0e69d11aed78ea1fe8ada51975 docker-ce-27.5.1-1.el9.x86_64.rpm
7f75e270ab38e658a9bff8ab836636ba86cb7d0d06c2aa046c1d39b0aa5c07d4 docker-ce-cli-27.5.0-1.el9.x86_64.rpm
f6fb8913f1741085479bb730f373d90ce316550a3e967d08238384496f56c7c5 docker-ce-cli-27.5.1-1.el9.x86_64.rpm
PACKAGES
createrepo_c .
