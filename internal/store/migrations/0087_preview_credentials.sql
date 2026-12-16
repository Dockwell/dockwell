-- SPDX-License-Identifier: AGPL-3.0-only
-- Only the creation of a generated password proves ownership. Older rows
-- have no such proof. A failed strip must survive later preview state changes.
ALTER TABLE preview_resources ADD COLUMN generated_password INTEGER NOT NULL DEFAULT 0;
ALTER TABLE preview_resources ADD COLUMN connection_name TEXT NOT NULL DEFAULT '';
ALTER TABLE preview_resources ADD COLUMN revoke_pending INTEGER NOT NULL DEFAULT 0;
CREATE INDEX preview_resources_pending ON preview_resources (environment_id, generation) WHERE revoke_pending = 1;
