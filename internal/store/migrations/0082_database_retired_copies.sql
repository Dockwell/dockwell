-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TABLE database_retired_copies (
  volume_id TEXT PRIMARY KEY,
  database_id TEXT NOT NULL,
  server_id TEXT NOT NULL,
  server_name TEXT NOT NULL,
  slot TEXT NOT NULL
);

CREATE UNIQUE INDEX database_retired_copies_placement ON database_retired_copies (database_id, slot);
