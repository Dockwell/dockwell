-- SPDX-License-Identifier: AGPL-3.0-only
-- Observations, not desired state. The certificate's proof lives with its
-- generation in certificates.state (existing generations default to DNS).
CREATE TABLE owner_dns_readings (
  domain TEXT PRIMARY KEY,
  checked_at INTEGER NOT NULL, conclusive_at INTEGER NOT NULL,
  blind_since INTEGER NOT NULL, ever_seen INTEGER NOT NULL,
  state INTEGER NOT NULL, state_since INTEGER NOT NULL
);
CREATE TABLE owner_dns_addresses (
  domain TEXT NOT NULL REFERENCES owner_dns_readings(domain) ON DELETE CASCADE,
  address TEXT NOT NULL, family INTEGER NOT NULL, server_id TEXT NOT NULL DEFAULT '',
  first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL,
  in_reading INTEGER NOT NULL, max_ttl INTEGER NOT NULL, absent_since INTEGER NOT NULL,
  PRIMARY KEY (domain, address)
);

-- An agent that reported before HTTP-01 support did not advertise it.
ALTER TABLE servers ADD COLUMN answers_challenges INTEGER NOT NULL DEFAULT 0;
