-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_dns_write_intents_insert AFTER INSERT ON dns_write_intents
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_dns_write_intents_update AFTER UPDATE ON dns_write_intents
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
CREATE TRIGGER control_backup_dns_write_intents_delete AFTER DELETE ON dns_write_intents
  BEGIN INSERT INTO control_backup_tick VALUES (1); END;
