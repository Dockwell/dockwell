-- SPDX-License-Identifier: AGPL-3.0-only

CREATE UNIQUE INDEX cloud_assets_entry_claim ON cloud_assets (provider, provider_claim)
  WHERE kind = 'fleet.entry' AND provider_claim <> '';
