-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_change_step_progress_insert AFTER INSERT ON change_step_progress
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_change_step_progress_update AFTER UPDATE ON change_step_progress
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_change_step_progress_delete AFTER DELETE ON change_step_progress
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
