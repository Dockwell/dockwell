-- SPDX-License-Identifier: AGPL-3.0-only
-- Tracks live fleet domain moves between DNS providers across persisted phases
-- (planned, dual_published, delegated, verified, finishing, cancelling, finished, cancelled).
-- See docs/adr/0138-moving-a-live-fleet-domain-between-dns-providers.md.
CREATE TABLE dns_provider_moves (
  domain TEXT PRIMARY KEY,
  route_id TEXT NOT NULL,
  phase TEXT NOT NULL,
  from_provider TEXT NOT NULL,
  from_provider_kind TEXT NOT NULL DEFAULT '',
  from_zone_id TEXT NOT NULL DEFAULT '',
  from_zone TEXT NOT NULL DEFAULT '',
  from_nameservers TEXT NOT NULL DEFAULT '',
  to_provider TEXT NOT NULL,
  to_provider_kind TEXT NOT NULL DEFAULT '',
  to_zone_id TEXT NOT NULL DEFAULT '',
  to_zone TEXT NOT NULL DEFAULT '',
  to_way INTEGER NOT NULL DEFAULT 0,
  expected_nameservers TEXT NOT NULL DEFAULT '',
  observed_nameservers TEXT NOT NULL DEFAULT '',
  delegation_state TEXT NOT NULL DEFAULT '',
  delegation_split INTEGER NOT NULL DEFAULT 0,
  ever_delegated INTEGER NOT NULL DEFAULT 0,
  dnssec_active INTEGER NOT NULL DEFAULT 0,
  from_unreadable INTEGER NOT NULL DEFAULT 0,
  to_unreadable INTEGER NOT NULL DEFAULT 0,
  quiet_seconds INTEGER NOT NULL DEFAULT 0,
  cancel_quiet_seconds INTEGER NOT NULL DEFAULT 0,
  detail TEXT NOT NULL DEFAULT '',
  detail_code TEXT NOT NULL DEFAULT '',
  detail_nameserver TEXT NOT NULL DEFAULT '',
  detail_record_type TEXT NOT NULL DEFAULT '',
  detail_address TEXT NOT NULL DEFAULT '',
  detail_provider TEXT NOT NULL DEFAULT '',
  start_change_id TEXT NOT NULL DEFAULT '',
  end_change_id TEXT NOT NULL DEFAULT '',
  started_at INTEGER NOT NULL DEFAULT 0,
  delegated_at INTEGER,
  last_source_seen_at INTEGER,
  delegation_observed_at INTEGER,
  delegation_confirmed_at INTEGER,
  confirmed_state TEXT NOT NULL DEFAULT '',
  blind_ended_at INTEGER,
  ds_confirmed_at INTEGER,
  ds_cleared_at INTEGER,
  ds_ttl_seconds INTEGER NOT NULL DEFAULT 0,
  ds_quiet_seconds INTEGER NOT NULL DEFAULT 0,
  ds_needs_wait INTEGER NOT NULL DEFAULT 0,
  from_way INTEGER NOT NULL DEFAULT 0,
  from_takeovers TEXT NOT NULL DEFAULT '',
  to_takeovers TEXT NOT NULL DEFAULT '',
  restore_peers TEXT NOT NULL DEFAULT '',
  source_returned_at INTEGER,
  checked_at INTEGER,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX dns_provider_moves_phase ON dns_provider_moves (phase);

-- Address records that remain with the operator after Dockwell releases them.
CREATE TABLE dns_released_records (
  route_id TEXT NOT NULL,
  provider TEXT NOT NULL,
  zone_id TEXT NOT NULL,
  name TEXT NOT NULL,
  type TEXT NOT NULL,
  address TEXT NOT NULL,
  proxied INTEGER NOT NULL,
  server_id TEXT NOT NULL,
  original_ttl INTEGER NOT NULL,
  PRIMARY KEY (route_id, provider, zone_id, name, type, address)
);

ALTER TABLE cloudflare_records ADD COLUMN move_imported_at INTEGER;
ALTER TABLE cloudflare_records ADD COLUMN move_import_ttl INTEGER NOT NULL DEFAULT 0;
