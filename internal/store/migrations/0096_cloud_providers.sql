-- SPDX-License-Identifier: AGPL-3.0-only
-- Each cloud receipt says its provider, and keeps the provider's ID as text
-- for display and operations, apart from the one claim to it (ADR 0146).
ALTER TABLE cloud_assets ADD COLUMN provider TEXT NOT NULL DEFAULT 'hetzner';
ALTER TABLE cloud_assets ADD COLUMN provider_key TEXT NOT NULL DEFAULT '';
ALTER TABLE cloud_assets ADD COLUMN provider_claim TEXT NOT NULL DEFAULT '';
ALTER TABLE cloud_assets ADD COLUMN attempted_at BIGINT NOT NULL DEFAULT 0;
-- When a delete at the provider last failed, the account a receipt was made
-- under, and the servers a reviewed resolution deletes until the provider
-- confirms each gone.
ALTER TABLE cloud_assets ADD COLUMN failed_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE cloud_assets ADD COLUMN account TEXT NOT NULL DEFAULT '';
ALTER TABLE cloud_assets ADD COLUMN pending_delete TEXT NOT NULL DEFAULT '';
-- Every write of a receipt advances its version, so a plan made against one
-- can tell it changed since.
ALTER TABLE cloud_assets ADD COLUMN version BIGINT NOT NULL DEFAULT 0;
-- Every Hetzner server with a known ID shows and works by it, duplicates included.
UPDATE cloud_assets SET provider_key = provider_id || ''
  WHERE kind = 'cloud.server' AND provider_id > 0;
-- Where two server rows share an ID, the one with the lowest resource_id holds
-- the claim; rows with 0, and every entry, hold none.
UPDATE cloud_assets SET provider_claim = provider_key
  WHERE kind = 'cloud.server' AND provider_id > 0 AND resource_id = (
    SELECT MIN(c.resource_id) FROM cloud_assets c
    WHERE c.kind = 'cloud.server' AND c.provider_id = cloud_assets.provider_id
  );
CREATE UNIQUE INDEX cloud_assets_claim ON cloud_assets (provider, provider_claim)
  WHERE kind = 'cloud.server' AND provider_claim <> '';
