-- SPDX-License-Identifier: AGPL-3.0-only
-- Retain the action handle across keeper ticks and control-plane restarts.
ALTER TABLE cloudflare_records ADD COLUMN withdrawal_action_id INTEGER NOT NULL DEFAULT 0;
