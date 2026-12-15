-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_previews_insert AFTER INSERT ON previews
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_previews_update AFTER UPDATE ON previews
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_previews_delete AFTER DELETE ON previews
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;

CREATE TRIGGER control_backup_preview_resources_insert AFTER INSERT ON preview_resources
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_resources_update AFTER UPDATE ON preview_resources
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_resources_delete AFTER DELETE ON preview_resources
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
