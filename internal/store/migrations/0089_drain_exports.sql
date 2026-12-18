-- SPDX-License-Identifier: AGPL-3.0-only
-- The tail survives pruning. The store serializes writers on both backends.
CREATE TABLE drain_sender (
  singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
  tail INTEGER NOT NULL DEFAULT 0,
  holder TEXT NOT NULL DEFAULT '',
  epoch INTEGER NOT NULL DEFAULT 0,
  expires INTEGER NOT NULL DEFAULT 0
);
INSERT INTO drain_sender (singleton) VALUES (1);

-- The ordinal counts just this source, so a gap never counts another
-- source's records. Bytes is cumulative, for backlog without a table scan.
CREATE TABLE drain_streams (
  source TEXT PRIMARY KEY,
  seq INTEGER NOT NULL DEFAULT 0,
  ordinal INTEGER NOT NULL DEFAULT 0,
  bytes INTEGER NOT NULL DEFAULT 0
);
INSERT INTO drain_streams (source) VALUES ('activity'), ('audit-log');

CREATE TABLE drain_exports (
  seq INTEGER PRIMARY KEY,
  uid TEXT NOT NULL,
  cut INTEGER NOT NULL,
  source TEXT NOT NULL,
  ordinal INTEGER NOT NULL,
  bytes INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  subject TEXT NOT NULL,
  rewrite INTEGER NOT NULL,
  payload TEXT NOT NULL,
  size INTEGER NOT NULL
);
CREATE INDEX drain_exports_source ON drain_exports (source, seq);

-- The start belongs to the revision transaction. The sender alone owns
-- positions. A removed and re-added source never inherits a previous run.
CREATE TABLE drain_runs (
  drain TEXT NOT NULL,
  source TEXT NOT NULL,
  connection_name TEXT NOT NULL,
  held INTEGER NOT NULL DEFAULT 0,
  blocked INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL,
  run INTEGER NOT NULL,
  seq INTEGER NOT NULL,
  ordinal INTEGER NOT NULL,
  bytes INTEGER NOT NULL,
  PRIMARY KEY (drain, source)
);
CREATE TABLE drain_positions (
  drain TEXT NOT NULL,
  source TEXT NOT NULL,
  run INTEGER NOT NULL,
  epoch INTEGER NOT NULL,
  seq INTEGER NOT NULL,
  ordinal INTEGER NOT NULL,
  bytes INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  losing INTEGER NOT NULL DEFAULT 0,
  status BLOB NOT NULL,
  PRIMARY KEY (drain, source)
);

-- Step updates coalesce until the sender samples the latest progress or a
-- transition includes it. No mutable entry ever reaches drain_exports.
CREATE TABLE drain_progress (
  change_id TEXT PRIMARY KEY REFERENCES changes(id) ON DELETE CASCADE,
  marked_at INTEGER NOT NULL
);
CREATE INDEX drain_progress_pending ON drain_progress (marked_at, change_id);

-- A later drain edit or removal must never make its old health events public.
CREATE TABLE drain_owner_events (
  event_id TEXT PRIMARY KEY REFERENCES audit_events(id) ON DELETE CASCADE
);
