-- SPDX-License-Identifier: AGPL-3.0-only
-- A generation has a unique environment ID. Results outlive their reservations.
CREATE TABLE preview_seeds (
  environment_id TEXT NOT NULL,
  service TEXT NOT NULL,
  change_id TEXT NOT NULL,
  backup_id TEXT NOT NULL,
  taken_at BIGINT NOT NULL,
  result TEXT NOT NULL,
  PRIMARY KEY (environment_id, service)
);

CREATE TABLE preview_seed_reservations (
  change_id TEXT NOT NULL,
  environment_id TEXT NOT NULL,
  service TEXT NOT NULL,
  server_id TEXT NOT NULL,
  reserved_bytes BIGINT NOT NULL,
  PRIMARY KEY (change_id, service)
);
CREATE INDEX preview_seed_reservations_server ON preview_seed_reservations (server_id);
