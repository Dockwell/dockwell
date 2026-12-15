-- SPDX-License-Identifier: AGPL-3.0-only
-- SQLite cannot drop the foreign key constraint on ci_status_outbox.change_id
-- in place; rebuild the table without REFERENCES changes(id) so preview check
-- run entries keyed by preview:<envID>:<gen>:<commit> can live alongside CI
-- deploy entries (ADR 0139, section 6).

PRAGMA defer_foreign_keys = ON;

CREATE TABLE ci_status_outbox_before AS SELECT * FROM ci_status_outbox;
DROP TABLE ci_status_outbox;

CREATE TABLE ci_status_outbox (
  id TEXT PRIMARY KEY,
  change_id TEXT NOT NULL,
  transition INTEGER NOT NULL,
  state TEXT NOT NULL,
  service_id TEXT NOT NULL,
  service_name TEXT NOT NULL DEFAULT '',
  environment_name TEXT NOT NULL DEFAULT '',
  provider INTEGER NOT NULL,
  repository TEXT NOT NULL,
  token_id TEXT NOT NULL DEFAULT '',
  allowed_repository TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL,
  ref TEXT NOT NULL,
  run_url TEXT NOT NULL,
  digest TEXT NOT NULL,
  change_url TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  idempotency_key TEXT NOT NULL UNIQUE,
  delivery_state TEXT NOT NULL,
  remote_id TEXT NOT NULL DEFAULT '',
  remote_url TEXT NOT NULL DEFAULT '',
  credential_ref TEXT NOT NULL DEFAULT '',
  reason_code TEXT NOT NULL DEFAULT '',
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  retry_since INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  delivered_at INTEGER,
  preview_id TEXT NOT NULL DEFAULT '',
  preview_environment_id TEXT NOT NULL DEFAULT '',
  preview_generation BIGINT NOT NULL DEFAULT 0,
  preview_project_id TEXT NOT NULL DEFAULT '',
  preview_source_env_id TEXT NOT NULL DEFAULT '',
  preview_repository_id BIGINT NOT NULL DEFAULT 0,
  preview_installation_id BIGINT NOT NULL DEFAULT 0,
  preview_url TEXT NOT NULL DEFAULT '',
  CHECK ((preview_id = '' AND change_id NOT LIKE 'preview:%') OR (preview_id != '' AND change_id LIKE 'preview:%')),
  UNIQUE (change_id, transition)
);

INSERT INTO ci_status_outbox (
  id, change_id, transition, state, service_id, service_name, environment_name,
  provider, repository, token_id, allowed_repository, commit_sha, ref, run_url,
  digest, change_url, summary, idempotency_key, delivery_state, remote_id,
  remote_url, credential_ref, reason_code, attempts, next_attempt_at, last_error,
  created_at, retry_since, updated_at, delivered_at,
  preview_id, preview_environment_id, preview_generation, preview_project_id,
  preview_source_env_id, preview_repository_id, preview_installation_id, preview_url
)
SELECT
  id, change_id, transition, state, service_id, service_name, environment_name,
  provider, repository, token_id, allowed_repository, commit_sha, ref, run_url,
  digest, change_url, summary, idempotency_key, delivery_state, remote_id,
  remote_url, credential_ref, reason_code, attempts, next_attempt_at, last_error,
  created_at, retry_since, updated_at, delivered_at,
  preview_id, preview_environment_id, preview_generation, preview_project_id,
  preview_source_env_id, preview_repository_id, preview_installation_id, preview_url
FROM ci_status_outbox_before;

DROP TABLE ci_status_outbox_before;

CREATE INDEX ci_status_outbox_due ON ci_status_outbox (delivery_state, next_attempt_at, change_id, transition);
CREATE INDEX ci_status_outbox_change ON ci_status_outbox (change_id, transition DESC);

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
