-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_dns_released_records AFTER INSERT OR UPDATE OR DELETE ON dns_released_records
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
