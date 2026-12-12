-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_dns_released_records_insert AFTER INSERT ON dns_released_records
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_dns_released_records_update AFTER UPDATE ON dns_released_records
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_dns_released_records_delete AFTER DELETE ON dns_released_records
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
