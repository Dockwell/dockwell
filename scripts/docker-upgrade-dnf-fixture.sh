#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Docker's CentOS 9 and Fedora stable x86_64 packages and SHA256s from its primary index.
set -euo pipefail
dir=${1:?usage: docker-upgrade-dnf-fixture.sh DIR [41|43]}
mkdir -p "$dir"
cd "$dir"
repo=centos/9
case ${2:-} in
  41|43) repo=fedora/$2 ;;
  "") ;;
  *) exit 2 ;;
esac
while read -r hash file; do
  case $repo/$file in
    centos/9/*.el9.*|fedora/41/*.fc41.*|fedora/43/*.fc43.*) ;;
    *) continue ;;
  esac
  if ! echo "$hash  $file" | sha256sum --status -c -; then
    curl --retry 3 -fsSL "https://download.docker.com/linux/$repo/x86_64/stable/Packages/$file" -o "$file.tmp"
    echo "$hash  $file.tmp" | sha256sum -c -
    mv "$file.tmp" "$file"
  fi
done <<'PACKAGES'
5a517f00a387fc008b98781f098bb29c741a70c54bfc7a56898aa9ec512c4416 containerd.io-1.7.25-3.1.el9.x86_64.rpm
cb48a0283339abac47bab80c856bc6bb896b16746ac41dbd48566c368337aab5 docker-ce-27.5.0-1.el9.x86_64.rpm
b511857a0287962bffec179058217bdabb274f0e69d11aed78ea1fe8ada51975 docker-ce-27.5.1-1.el9.x86_64.rpm
7f75e270ab38e658a9bff8ab836636ba86cb7d0d06c2aa046c1d39b0aa5c07d4 docker-ce-cli-27.5.0-1.el9.x86_64.rpm
f6fb8913f1741085479bb730f373d90ce316550a3e967d08238384496f56c7c5 docker-ce-cli-27.5.1-1.el9.x86_64.rpm
733305b849fe16d5f50dc383c4d3d02f48c53beb807d1131652421cbef0d39d9 containerd.io-1.7.29-1.fc41.x86_64.rpm
84e6001680422afbef66aaa595c3fcfe83c91b6d63d6a82d6fa312374d37c171 docker-ce-28.5.1-1.fc41.x86_64.rpm
0ae8b1133cf05092f5457ba4777b673fdbc374499d52c7cc0f15f4f6e25a353f docker-ce-28.5.2-1.fc41.x86_64.rpm
ffc808720de9702aac3b6ee4553daeb41acb6917dc0948e2a51d8a2b59874793 docker-ce-cli-28.5.1-1.fc41.x86_64.rpm
8a9cf9c0cd7af61039302da7389391836f2bfb06364e8e262b59c90596db894c docker-ce-cli-28.5.2-1.fc41.x86_64.rpm
2261ec0911d6dab6df08a2d28a3a22e16d5630c38f44a1f513e51c74c042033c containerd.io-1.7.29-1.fc43.x86_64.rpm
9a31534aac5a885855cccae4960c7e94f18ed1502ee2fa35eea661f874dc12ad docker-ce-28.5.1-1.fc43.x86_64.rpm
a9c1e78eeeb5652da0c41d871bc7d6fc47377aa98558c7eccb98dea4e7539ce2 docker-ce-28.5.2-1.fc43.x86_64.rpm
34a57a904d0db0d6445f21503a6f987a36e94af93a0c097f6a733fbf0a02abf7 docker-ce-cli-28.5.1-1.fc43.x86_64.rpm
bd145df56f6ab45e3cdf8dc672180953164b9b284650e5e7d91fc715822693df docker-ce-cli-28.5.2-1.fc43.x86_64.rpm
PACKAGES
createrepo_c .
