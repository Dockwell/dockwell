-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TABLE database_retired_copies (
  volume_id TEXT PRIMARY KEY,
  database_id TEXT NOT NULL,
  server_id TEXT NOT NULL,
  server_name TEXT NOT NULL,
  slot TEXT NOT NULL,
  database_name TEXT NOT NULL,
  image TEXT NOT NULL,
  volume_created TEXT NOT NULL,
  destroyed INTEGER NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX database_retired_copies_placement ON database_retired_copies (database_id, slot);
CREATE INDEX database_retired_copies_server ON database_retired_copies (server_id);

ALTER TABLE backups ADD COLUMN old_primary_copy BOOLEAN NOT NULL DEFAULT FALSE;
