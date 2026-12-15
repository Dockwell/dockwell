-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_preview_reconcile_insert AFTER INSERT ON preview_reconcile
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_reconcile_update AFTER UPDATE ON preview_reconcile
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_reconcile_delete AFTER DELETE ON preview_reconcile
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;

CREATE TRIGGER control_backup_preview_authorizations_insert AFTER INSERT ON preview_authorizations
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_authorizations_update AFTER UPDATE ON preview_authorizations
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_authorizations_delete AFTER DELETE ON preview_authorizations
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
