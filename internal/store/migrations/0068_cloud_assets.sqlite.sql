-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_cloud_assets_insert AFTER INSERT ON cloud_assets
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_cloud_assets_update AFTER UPDATE ON cloud_assets
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_cloud_assets_delete AFTER DELETE ON cloud_assets
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
