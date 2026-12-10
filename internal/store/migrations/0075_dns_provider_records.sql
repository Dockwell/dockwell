-- SPDX-License-Identifier: AGPL-3.0-only
-- Scope managed DNS record uniqueness by provider as well as zone_id so two
-- connected DNS providers whose zone IDs overlap never collide in
-- cloudflare_records, while keeping all existing Cloudflare rows unchanged.
-- See docs/adr/0136-provider-neutral-dns-and-hetzner-dns.md.
DROP INDEX cloudflare_records_name;
DROP INDEX cloudflare_records_fleet;
CREATE UNIQUE INDEX cloudflare_records_name ON cloudflare_records (provider, zone_id, name, type) WHERE type <> 'pending' AND fleet = 0;
CREATE UNIQUE INDEX cloudflare_records_fleet ON cloudflare_records (provider, zone_id, name, type, content) WHERE type <> 'pending' AND fleet = 1;
