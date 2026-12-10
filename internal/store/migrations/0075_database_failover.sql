-- SPDX-License-Identifier: AGPL-3.0-only
CREATE TABLE database_failover_state (
  database_id TEXT PRIMARY KEY,
  generation INTEGER NOT NULL DEFAULT 0,
  last_failover_at INTEGER NOT NULL DEFAULT 0,
  last_change_id TEXT NOT NULL DEFAULT '',
  last_from_server TEXT NOT NULL DEFAULT '',
  last_from_name TEXT NOT NULL DEFAULT '',
  last_to_server TEXT NOT NULL DEFAULT '',
  last_to_name TEXT NOT NULL DEFAULT '',
  last_lag_seconds INTEGER NOT NULL DEFAULT -1,
  last_lag_bytes INTEGER NOT NULL DEFAULT -1,
  last_sync_mode INTEGER NOT NULL DEFAULT 0,
  last_outcome TEXT NOT NULL DEFAULT '',
  last_reason TEXT NOT NULL DEFAULT '',
  cancelled_outage_at INTEGER NOT NULL DEFAULT 0,
  cancelled_primary_server TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0
);
