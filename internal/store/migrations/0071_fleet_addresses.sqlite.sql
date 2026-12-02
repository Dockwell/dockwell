-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_fleet_addresses_insert AFTER INSERT ON fleet_addresses
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_fleet_addresses_update AFTER UPDATE ON fleet_addresses
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_fleet_addresses_delete AFTER DELETE ON fleet_addresses
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
