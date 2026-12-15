-- SPDX-License-Identifier: AGPL-3.0-only
-- Drop the foreign key constraint on ci_status_outbox.change_id so preview check
-- run entries keyed by preview:<envID>:<gen>:<commit> can live alongside CI
-- deploy entries (ADR 0139, section 6).

ALTER TABLE ci_status_outbox DROP CONSTRAINT IF EXISTS ci_status_outbox_change_id_fkey;
ALTER TABLE ci_status_outbox
  ADD CONSTRAINT ci_status_outbox_preview_change_check
  CHECK ((preview_id = '' AND change_id NOT LIKE 'preview:%') OR (preview_id != '' AND change_id LIKE 'preview:%'));

CREATE TRIGGER control_backup_preview_reconcile AFTER INSERT OR UPDATE OR DELETE ON preview_reconcile
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();

CREATE TRIGGER control_backup_preview_authorizations AFTER INSERT OR UPDATE OR DELETE ON preview_authorizations
  FOR EACH ROW EXECUTE FUNCTION control_backup_changed();
