-- SPDX-License-Identifier: AGPL-3.0-only

-- Short-lived evidence for replaying one reviewed provider operation. This
-- is separate from pending backups, which are visible and restorable.
CREATE TABLE dns_write_intents (
  route_id TEXT NOT NULL,
  operation TEXT NOT NULL,
  identity_json TEXT NOT NULL,
  change_id TEXT NOT NULL,
  PRIMARY KEY (route_id, operation, identity_json)
);
