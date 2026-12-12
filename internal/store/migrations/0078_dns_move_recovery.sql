-- SPDX-License-Identifier: AGPL-3.0-only
ALTER TABLE dns_provider_moves ADD COLUMN delegation_confirmed_at INTEGER;
ALTER TABLE dns_provider_moves ADD COLUMN blind_ended_at INTEGER;

UPDATE dns_provider_moves
SET delegation_confirmed_at = COALESCE(delegation_observed_at, checked_at)
WHERE delegation_state IN ('source', 'destination');

UPDATE dns_provider_moves SET phase = 'finishing'
WHERE phase = 'finished' AND EXISTS (
  SELECT 1 FROM cloudflare_records
  WHERE cloudflare_records.route_id = dns_provider_moves.route_id
    AND cloudflare_records.name = dns_provider_moves.domain
    AND cloudflare_records.provider = dns_provider_moves.from_provider
    AND cloudflare_records.type <> 'pending'
);

ALTER TABLE cloudflare_records ADD COLUMN move_imported_at INTEGER;
ALTER TABLE cloudflare_records ADD COLUMN move_import_ttl INTEGER NOT NULL DEFAULT 0;
