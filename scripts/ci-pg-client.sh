#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Puts a pg_dump and a psql on PATH that run inside the PostgreSQL service
# container, so a test's client is the server's own version (#1310). The runner
# image's pg_dump is older than the service container's server and can't dump it.
#
#   scripts/ci-pg-client.sh <dir>    writes the two shims into <dir>, and adds <dir> to GITHUB_PATH
#
# The container is the one that publishes port 5432. A shim finds it when it runs,
# and passes its arguments and standard input through. The connection URL's host
# is 127.0.0.1, which is the server itself from inside its container.
set -euo pipefail

dir=${1:?usage: scripts/ci-pg-client.sh <dir>}
mkdir -p "$dir"

for tool in pg_dump psql; do
  cat > "$dir/$tool" <<EOF
#!/usr/bin/env bash
set -euo pipefail
container=\$(docker ps --quiet --filter publish=5432 | head -n 1)
if [[ -z \$container ]]; then
  echo "$tool: no running container publishes port 5432, so there is no PostgreSQL client to run. Start the postgres service first." >&2
  exit 1
fi
exec docker exec -i "\$container" $tool "\$@"
EOF
  chmod +x "$dir/$tool"
done

if [[ -n ${GITHUB_PATH:-} ]]; then
  (cd "$dir" && pwd) >> "$GITHUB_PATH"
fi

# Fail now, not in a test, when the client can't reach the server.
PATH="$dir:$PATH" pg_dump --version
PATH="$dir:$PATH" psql --version
