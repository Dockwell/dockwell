# SPDX-License-Identifier: AGPL-3.0-only
# shellcheck shell=bash
# shellcheck disable=SC2034,SC2154 # Dockwell's scripts/catalog-e2e.sh sets what this reads and reads what this sets
#
# Valkey's check, which Dockwell's scripts/catalog-e2e.sh sources to prove an install
# and an upgrade of it (Dockwell's ADR 0100): check_valkey first, once it's installed,
# and check_valkey upgraded, once it's upgraded from an earlier release. It answers,
# signs in with what Dockwell generated, and after an upgrade finds what it wrote.

# The release before, by its version and each image by digest, which an upgrade
# is proven from where the catalog's history holds none of another version.
before[valkey]="9.2.0 valkey/valkey:9.2.0@sha256:1c2b25b09f354c66fe994733acdf12fcfd4bdf6f3bd92b88a93a70378d884056"

check_valkey() {
  local valkey port password said bound
  valkey=$(container valkey)
  port=$(value PORT)
  password=$(generated valkey REDISCLI_AUTH)
  bound=$(docker inspect --format '{{json .HostConfig.PortBindings}}' "$valkey") || fail "docker inspect $valkey failed"
  jq -e '[.[][] | .HostIp] == ["127.0.0.1"]' <<<"$bound" >/dev/null || fail "Valkey is published past this server: $bound"
  # On its port, as an app on this server reaches it, in Valkey's own protocol.
  said=$(exec 3<>"/dev/tcp/127.0.0.1/$port" && printf 'AUTH %s\r\nPING\r\n' "$password" >&3 && timeout 5 head -c 12 <&3) || fail "Valkey doesn't answer on port $port"
  [[ "$said" == *"+OK"*"+PONG"* ]] || fail "Valkey answered '${said//$'\r'/}' to its password"
  # valkey-cli exits 0 or not as it likes on a refusal, so what it says decides.
  said=$(docker exec -e REDISCLI_AUTH=not-the-password "$valkey" valkey-cli ping 2>&1) || true
  [[ ( "$said" == *WRONGPASS* || "$said" == *NOAUTH* ) && "$said" != *PONG* ]] || fail "Valkey didn't refuse a wrong password: ${said:0:200}"
  if [[ "$1" == first ]]; then
    [[ "$(docker exec "$valkey" valkey-cli set e2e kept)" == OK ]] || fail "Valkey doesn't keep a value"
  else
    [[ "$(docker exec "$valkey" valkey-cli get e2e)" == kept ]] || fail "what Valkey kept didn't stay through the upgrade"
  fi
}
