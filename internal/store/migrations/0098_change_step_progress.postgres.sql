-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_change_step_progress AFTER INSERT OR UPDATE OR DELETE ON change_step_progress
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
