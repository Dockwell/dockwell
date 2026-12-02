-- SPDX-License-Identifier: AGPL-3.0-only

-- The receiving control server's durable vote and frozen certificate list.
CREATE TABLE control_undo (
  singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
  move_id TEXT NOT NULL REFERENCES control_moves(id),
  proof BLOB NOT NULL,
  mac BLOB NOT NULL
);
