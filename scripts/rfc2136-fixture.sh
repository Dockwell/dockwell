#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Launch only on loopback. The test key is valid for this disposable zone only.
set -euo pipefail
dir=$1
mkdir -p "$dir"
cd "$dir"
key='ZHVtbXktdGVzdC1vbmx5LWRvY2t3ZWxsLWtleQ=='
cat >zone <<'ZONE'
$ORIGIN guarded.example.org.
$TTL 60
@ IN SOA ns hostmaster 1 600 60 86400 60
@ IN NS ns
ns IN A 192.0.2.53
*.wild IN A 192.0.2.99
* IN TXT "fallback"
*.alias IN CNAME target.example.net.
owned.alias IN CNAME target.example.net.
ZONE
cat >knot.conf <<EOF
server:
  listen: 127.0.0.1@15543
  rundir: $dir
  udp-workers: 1
  tcp-workers: 1
database:
  storage: $dir
key:
  - id: dockwell.
    algorithm: hmac-sha256
    secret: $key
acl:
  - id: dockwell
    key: dockwell.
    action: update
    update-type: [A, AAAA, TXT]
zone:
  - domain: guarded.example.org
    file: $dir/zone
    acl: dockwell
EOF
cat >pdns.conf <<EOF
launch=gsqlite3
gsqlite3-database=$dir/zone.db
local-address=127.0.0.1
local-port=15544
socket-dir=$dir
dnsupdate=yes
allow-dnsupdate-from=127.0.0.1
cache-ttl=0
query-cache-ttl=0
negquery-cache-ttl=0
EOF
cat >seed.sql <<EOF
INSERT INTO domains (id, name, type) VALUES (1,'guarded.example.org','NATIVE');
INSERT INTO records(domain_id,name,type,content,ttl) VALUES
 (1,'guarded.example.org','SOA','ns.guarded.example.org hostmaster.guarded.example.org 1 600 60 86400 60',60),
 (1,'guarded.example.org','NS','ns.guarded.example.org',60),
 (1,'ns.guarded.example.org','A','192.0.2.53',60),
 (1,'*.wild.guarded.example.org','A','192.0.2.99',60),
 (1,'*.guarded.example.org','TXT','"fallback"',60),
 (1,'*.alias.guarded.example.org','CNAME','target.example.net',60),
 (1,'owned.alias.guarded.example.org','CNAME','target.example.net',60);
INSERT INTO tsigkeys(name,algorithm,secret) VALUES ('dockwell','hmac-sha256','$key');
INSERT INTO domainmetadata(domain_id,kind,content) VALUES (1,'TSIG-ALLOW-DNSUPDATE','dockwell');
EOF
if [[ -n ${DNS_TEST_ROOT:-} ]]; then
  export LD_LIBRARY_PATH="$DNS_TEST_ROOT/usr/lib/x86_64-linux-gnu"
  sqlite3 zone.db < "$DNS_TEST_ROOT/usr/share/pdns-backend-sqlite3/schema/schema.sqlite3.sql"
  sqlite3 zone.db <seed.sql
  "$DNS_TEST_ROOT/usr/sbin/knotd" -c "$dir/knot.conf" >knot.log 2>&1 &
  knot=$!
  "$DNS_TEST_ROOT/usr/sbin/pdns_server" --module-dir="$LD_LIBRARY_PATH/pdns" --config-dir="$dir" >pdns.log 2>&1 &
  pdns=$!
  trap 'kill "$knot" "$pdns" 2>/dev/null || true' EXIT
  wait -n
else
  knot=cznic/knot:3.4@sha256:87c31a79960b8401eda340e121c8110e02176496693e1ca2eae2a97bf6978f92
  pdns=powerdns/pdns-auth-49@sha256:f109e995c39df2632583a88214173967523ce3e6fe1fd36d02e0b400e4c03472
  args=(--network host --user "$(id -u):$(id -g)" -v "$dir:$dir" -w "$dir")
  docker run --rm "${args[@]}" --entrypoint cat "$pdns" /usr/local/share/doc/pdns/schema.sqlite3.sql >schema.sql
  sqlite3 zone.db <schema.sql
  sqlite3 zone.db <seed.sql
  docker run -d --rm "${args[@]}" --entrypoint knotd "$knot" -c "$dir/knot.conf"
  docker run -d --rm "${args[@]}" --entrypoint pdns_server "$pdns" --config-dir="$dir"
fi
