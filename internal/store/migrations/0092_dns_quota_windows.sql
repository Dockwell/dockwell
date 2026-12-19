-- SPDX-License-Identifier: AGPL-3.0-only
-- ADR 0143. Request counts kept across restarts and restores, by the scope a
-- provider limits by and one period of each limit. A count is spent before its
-- request is sent, so a window never reads lower than what may have been spent.
CREATE TABLE dns_quota_windows (
  scope TEXT NOT NULL, period TEXT NOT NULL, start INTEGER NOT NULL, count INTEGER NOT NULL,
  PRIMARY KEY (scope, period, start)
);
-- DigitalOcean's record ID, which every guarded write compares.
ALTER TABLE cloudflare_records ADD COLUMN provider_record_id TEXT NOT NULL DEFAULT '';
-- Concurrent wildcard and apex authorizations share a TXT set at every guarded kind.
DROP INDEX cloudflare_records_name;
CREATE UNIQUE INDEX cloudflare_records_name ON cloudflare_records (provider, zone_id, name, type)
  WHERE type <> 'pending' AND fleet = 0 AND NOT (provider_kind IN ('rfc2136', 'desec', 'digitalocean') AND type = 'TXT');
