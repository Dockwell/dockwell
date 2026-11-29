-- SPDX-License-Identifier: AGPL-3.0-only
-- A fleet route has an A or AAAA record of each server it runs on at its name, one
-- for each address, marked fleet and kept with its server, so the record keeper
-- follows the server as its health and its address change. A route on one server
-- keeps one record per name and type, as before. See docs/adr/0120-fleet-ingress.md.
ALTER TABLE cloudflare_records ADD COLUMN fleet INTEGER NOT NULL DEFAULT 0;
ALTER TABLE cloudflare_records ADD COLUMN server_id TEXT NOT NULL DEFAULT '';
DROP INDEX cloudflare_records_name;
CREATE UNIQUE INDEX cloudflare_records_name ON cloudflare_records (zone_id, name, type) WHERE type <> 'pending' AND fleet = 0;
CREATE UNIQUE INDEX cloudflare_records_fleet ON cloudflare_records (zone_id, name, type, content) WHERE type <> 'pending' AND fleet = 1;
