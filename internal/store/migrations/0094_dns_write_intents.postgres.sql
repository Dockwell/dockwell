-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TRIGGER control_backup_dns_write_intents AFTER INSERT OR UPDATE OR DELETE ON dns_write_intents
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
