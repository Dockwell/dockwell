-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TABLE database_failover_evidence (
  database_id TEXT PRIMARY KEY,
  evidence TEXT NOT NULL
);
