-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_cloud_assets AFTER INSERT OR UPDATE OR DELETE ON cloud_assets
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
