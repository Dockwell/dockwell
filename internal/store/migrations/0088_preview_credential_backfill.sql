-- SPDX-License-Identifier: AGPL-3.0-only
-- The planner checks legacy provenance once per environment using the
-- original link revisions, including previews already upgraded to 0087.
ALTER TABLE preview_resources ADD COLUMN credentials_checked INTEGER NOT NULL DEFAULT 0;
