-- SPDX-License-Identifier: AGPL-3.0-only

-- Moves of the control plane to another machine (ADR 0126). The row travels
-- with the store: the old control server keeps it as the move that fenced it,
-- and the new one as the move that brought the control plane there.
CREATE TABLE control_moves (
  id             TEXT PRIMARY KEY,
  state          TEXT NOT NULL,
  address        TEXT NOT NULL,
  panel          TEXT NOT NULL DEFAULT '',
  panel_domain   TEXT NOT NULL DEFAULT '',
  plan_digest    TEXT NOT NULL,
  secret_hash    BLOB NOT NULL,
  expires_at     INTEGER NOT NULL,
  actor          TEXT NOT NULL,
  created_at     INTEGER NOT NULL,
  from_server    TEXT NOT NULL DEFAULT '',
  receiver       TEXT NOT NULL DEFAULT '',
  receiver_key   BLOB,
  prepared_at    INTEGER NOT NULL DEFAULT 0,
  moved_at       INTEGER NOT NULL DEFAULT 0,
  received_at    INTEGER NOT NULL DEFAULT 0,
  confirmed_at   INTEGER NOT NULL DEFAULT 0,
  generation     INTEGER NOT NULL DEFAULT 0,
  generation_id  TEXT NOT NULL DEFAULT '',
  bundle_digest  BLOB,
  way_back_until INTEGER NOT NULL DEFAULT 0,
  way_back_ended INTEGER NOT NULL DEFAULT 0,
  problem        TEXT NOT NULL DEFAULT ''
);

CREATE INDEX control_moves_created ON control_moves (created_at);
