-- SPDX-License-Identifier: AGPL-3.0-only
-- A release remembers which exact record it gave back. Pre-upgrade rows
-- have no proof of identity, so reconnecting can only take them on by review.
ALTER TABLE dns_released_records ADD COLUMN record_id TEXT NOT NULL DEFAULT '';
ALTER TABLE dns_released_records ADD COLUMN comment TEXT NOT NULL DEFAULT '';
ALTER TABLE dns_released_records ADD COLUMN taken_on INTEGER NOT NULL DEFAULT 0;
