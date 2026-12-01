#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Prints the go test flag that runs one shard of a package's top-level tests, so
# a package too slow for one runner runs on several, each with a share of its
# tests (#998):
#
#   go test $(scripts/go-shard.sh internal/control 1 2) ./internal/control
#
# The package's top-level tests, sorted by name, are dealt to the shards in turn,
# so each has as many as the others to within one. Every shard but the last runs
# its own with -run; the last skips all of theirs with -skip, so a test the list
# here misses, such as one a build tag adds, still runs in the last shard, and the
# shards together run every test once.
set -euo pipefail

pkg=${1:?usage: scripts/go-shard.sh <package directory> <shard> <of>}
shard=${2:?usage: scripts/go-shard.sh <package directory> <shard> <of>}
of=${3:?usage: scripts/go-shard.sh <package directory> <shard> <of>}
if ! [[ $shard =~ ^[1-9][0-9]*$ && $of =~ ^[1-9][0-9]*$ ]] || ((shard > of)); then
  echo "go-shard: the shard is a number from 1 to how many there are, such as 1 2. Got $shard $of" >&2
  exit 2
fi
if ! compgen -G "$pkg/*_test.go" >/dev/null; then
  echo "go-shard: $pkg has no tests. Name a package directory, such as internal/control" >&2
  exit 2
fi

# The tests each shard but the last runs: from the first, every of-th name.
mapfile -t names < <(sed -n 's/^func \(Test[A-Z0-9_][A-Za-z0-9_]*\)(t \*testing\.T) {.*$/\1/p' "$pkg"/*_test.go | LC_ALL=C sort -u)
pattern() {
  local s=$1 i out=()
  for ((i = s - 1; i < ${#names[@]}; i += of)); do out+=("${names[i]}"); done
  local IFS='|'
  printf '^(%s)$' "${out[*]}"
}

if ((of == 1)); then
  # One shard runs every test: a flag go test reads as running them all.
  printf -- '-run=.\n'
  exit 0
fi
if ((shard < of)); then
  printf -- '-run=%s\n' "$(pattern "$shard")"
  exit 0
fi
others=()
for ((s = 1; s < of; s++)); do others+=("$(pattern "$s")"); done
(IFS='|' && printf -- '-skip=%s\n' "${others[*]}")
