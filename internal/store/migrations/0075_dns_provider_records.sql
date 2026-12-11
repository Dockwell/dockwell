-- SPDX-License-Identifier: AGPL-3.0-only
-- Record each managed DNS receipt's provider kind directly on the row (so a
-- receipt's kind never depends on looking up a mutable/removable connection
-- name, and drift never queries provider rows per record) and scope uniqueness
-- by provider as well as zone_id so two connected DNS providers whose zone IDs
-- overlap never collide in cloudflare_records, while keeping all existing
-- Cloudflare rows unchanged (empty provider_kind reads as cloudflare).
-- See docs/adr/0136-provider-neutral-dns-and-hetzner-dns.md.
ALTER TABLE cloudflare_records ADD COLUMN provider_kind TEXT NOT NULL DEFAULT '';
DROP INDEX cloudflare_records_name;
DROP INDEX cloudflare_records_fleet;
CREATE UNIQUE INDEX cloudflare_records_name ON cloudflare_records (provider, zone_id, name, type) WHERE type <> 'pending' AND fleet = 0;
CREATE UNIQUE INDEX cloudflare_records_fleet ON cloudflare_records (provider, zone_id, name, type, content) WHERE type <> 'pending' AND fleet = 1;
