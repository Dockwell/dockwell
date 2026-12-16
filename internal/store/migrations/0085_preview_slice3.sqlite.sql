-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_preview_shared_values_insert AFTER INSERT ON preview_shared_values
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_shared_values_update AFTER UPDATE ON preview_shared_values
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_preview_shared_values_delete AFTER DELETE ON preview_shared_values
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;

CREATE TRIGGER control_backup_github_identities_insert AFTER INSERT ON github_identities
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_github_identities_update AFTER UPDATE ON github_identities
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_github_identities_delete AFTER DELETE ON github_identities
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
