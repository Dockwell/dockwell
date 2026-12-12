-- SPDX-License-Identifier: AGPL-3.0-only

ALTER TABLE database_failover_state ADD COLUMN last_loss_bound_seconds INTEGER;
