-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_preview_reconcile AFTER INSERT OR UPDATE OR DELETE ON preview_reconcile
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();

CREATE TRIGGER control_backup_preview_authorizations AFTER INSERT OR UPDATE OR DELETE ON preview_authorizations
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
