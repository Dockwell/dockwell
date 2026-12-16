-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_preview_shared_values AFTER INSERT OR UPDATE OR DELETE ON preview_shared_values
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();

CREATE TRIGGER control_backup_github_identities AFTER INSERT OR UPDATE OR DELETE ON github_identities
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
