-- SPDX-License-Identifier: AGPL-3.0-only
ALTER TABLE alert_deliveries ADD COLUMN outcome BLOB;
ALTER TABLE alert_sends ADD COLUMN outcome BLOB;
