-- SPDX-License-Identifier: AGPL-3.0-only
-- Zone-wide DNS provider move batches: moves every Dockwell domain in a zone
-- under one registrar switch, with each domain keeping its own move row linked
-- by batch_id (ADR 0138, section 8, part c).
CREATE TABLE dns_move_batches (
  id TEXT PRIMARY KEY,
  zone TEXT NOT NULL,
  from_provider TEXT NOT NULL,
  from_provider_kind TEXT NOT NULL DEFAULT '',
  from_zone_id TEXT NOT NULL DEFAULT '',
  to_provider TEXT NOT NULL,
  to_provider_kind TEXT NOT NULL DEFAULT '',
  to_zone_id TEXT NOT NULL DEFAULT '',
  to_zone TEXT NOT NULL DEFAULT '',
  phase TEXT NOT NULL,
  start_change_id TEXT NOT NULL DEFAULT '',
  end_change_id TEXT NOT NULL DEFAULT '',
  started_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX dns_move_batches_phase ON dns_move_batches (phase);

ALTER TABLE dns_provider_moves ADD COLUMN batch_id TEXT NOT NULL DEFAULT '';
CREATE INDEX dns_provider_moves_batch ON dns_provider_moves (batch_id);
