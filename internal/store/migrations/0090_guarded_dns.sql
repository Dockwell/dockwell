-- SPDX-License-Identifier: AGPL-3.0-only
-- ADR 0143. A writing receipt is not evidence of ownership. Only a
-- successful response or the nonce in the same update promotes it.
ALTER TABLE cloudflare_records ADD COLUMN create_nonce TEXT NOT NULL DEFAULT '';
ALTER TABLE cloudflare_records ADD COLUMN attempt_until INTEGER;
ALTER TABLE cloudflare_records ADD COLUMN foreign_value INTEGER NOT NULL DEFAULT 0;
-- Concurrent wildcard and apex authorizations share the same TXT set.
DROP INDEX cloudflare_records_name;
CREATE UNIQUE INDEX cloudflare_records_name ON cloudflare_records (provider, zone_id, name, type)
  WHERE type <> 'pending' AND fleet = 0 AND NOT (provider_kind = 'rfc2136' AND type = 'TXT');
CREATE TABLE dns_rrset_leases (
  provider TEXT NOT NULL, zone_id TEXT NOT NULL, name TEXT NOT NULL, type TEXT NOT NULL,
  holder TEXT NOT NULL, generation INTEGER NOT NULL, expires_at INTEGER NOT NULL,
  PRIMARY KEY (provider, zone_id, name, type)
);
CREATE TABLE dns_scope_checks (
  connection TEXT NOT NULL, fingerprint TEXT NOT NULL, zone TEXT NOT NULL,
  type TEXT NOT NULL, operation TEXT NOT NULL, name_scope TEXT NOT NULL,
  state INTEGER NOT NULL, checked_at INTEGER NOT NULL,
  PRIMARY KEY (connection, fingerprint, zone, type, operation, name_scope)
);
-- A missing marker is checked again on drift even after the receipt goes.
CREATE TABLE dns_create_markers (
  nonce TEXT PRIMARY KEY, provider TEXT NOT NULL, zone_id TEXT NOT NULL,
  zone TEXT NOT NULL, receipt TEXT NOT NULL, expires_at INTEGER NOT NULL
);
