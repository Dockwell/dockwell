-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TABLE cloud_assets (
  resource_id TEXT PRIMARY KEY,
  change_id TEXT NOT NULL,
  marker TEXT NOT NULL,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  location TEXT NOT NULL,
  provider_id BIGINT NOT NULL DEFAULT 0,
  action_id BIGINT NOT NULL DEFAULT 0,
  token_id TEXT NOT NULL DEFAULT '',
  server_id TEXT NOT NULL DEFAULT '',
  ipv4 TEXT NOT NULL DEFAULT '',
  ipv6 TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT '',
  configured TEXT NOT NULL DEFAULT '',
  expires_at BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX cloud_assets_kind_name ON cloud_assets (kind, name);
CREATE UNIQUE INDEX cloud_assets_server ON cloud_assets (server_id) WHERE server_id <> '';
CREATE UNIQUE INDEX cloud_assets_ticket ON cloud_assets (token_id) WHERE token_id <> '';
