-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_previews AFTER INSERT OR UPDATE OR DELETE ON previews
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();

CREATE TRIGGER control_backup_preview_resources AFTER INSERT OR UPDATE OR DELETE ON preview_resources
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
