-- SPDX-License-Identifier: AGPL-3.0-only
-- Pull request previews from GitHub: durable reconciliation queue, commit-bound
-- authorizations, PR metadata on previews, and preview origin on ci_status_outbox
-- (ADR 0139, slice 2).

ALTER TABLE previews ADD COLUMN base_repository_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE previews ADD COLUMN head_repository_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE previews ADD COLUMN pull_request_title TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN pull_request_author TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN pull_request_url TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN head_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN head_pushed_by TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN waiting_reason_code TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN check_run_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE previews ADD COLUMN check_run_url TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN changed_files TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN github_closed_at BIGINT;
ALTER TABLE previews ADD COLUMN github_updated_at BIGINT;

CREATE TABLE preview_reconcile (
  id TEXT PRIMARY KEY,
  app_id TEXT NOT NULL DEFAULT '',
  installation_id BIGINT NOT NULL DEFAULT 0,
  repository_id BIGINT NOT NULL,
  repository_full_name TEXT NOT NULL DEFAULT '',
  pull_request BIGINT NOT NULL,
  why TEXT NOT NULL DEFAULT '',
  sender_id BIGINT NOT NULL DEFAULT 0,
  sender_login TEXT NOT NULL DEFAULT '',
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt_at BIGINT NOT NULL,
  last_error TEXT NOT NULL DEFAULT '',
  created_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL,
  UNIQUE (repository_id, pull_request)
);

CREATE INDEX preview_reconcile_due ON preview_reconcile (next_attempt_at ASC);

CREATE TABLE preview_authorizations (
  id TEXT PRIMARY KEY,
  preview_id TEXT NOT NULL,
  project_id TEXT NOT NULL,
  source_environment_id TEXT NOT NULL,
  base_repository_id BIGINT NOT NULL,
  head_repository_id BIGINT NOT NULL,
  pull_request BIGINT NOT NULL,
  generation BIGINT NOT NULL,
  commit_sha TEXT NOT NULL,
  policy_revision BIGINT NOT NULL,
  capabilities TEXT NOT NULL DEFAULT 'deploy',
  authorizer_user_id TEXT NOT NULL,
  authorizer_actor TEXT NOT NULL DEFAULT '',
  fork_passkey_verified INTEGER NOT NULL DEFAULT 0,
  github_closed_at BIGINT,
  github_updated_at BIGINT,
  created_at BIGINT NOT NULL,
  revoked_at BIGINT,
  revoked_by TEXT NOT NULL DEFAULT ''
);

CREATE INDEX preview_authorizations_lookup ON preview_authorizations (preview_id, generation, commit_sha, created_at DESC);
CREATE INDEX preview_authorizations_pr ON preview_authorizations (source_environment_id, pull_request, generation, commit_sha);

ALTER TABLE ci_status_outbox ADD COLUMN preview_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ci_status_outbox ADD COLUMN preview_environment_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ci_status_outbox ADD COLUMN preview_generation BIGINT NOT NULL DEFAULT 0;
ALTER TABLE ci_status_outbox ADD COLUMN preview_project_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ci_status_outbox ADD COLUMN preview_source_env_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ci_status_outbox ADD COLUMN preview_repository_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE ci_status_outbox ADD COLUMN preview_installation_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE ci_status_outbox ADD COLUMN preview_url TEXT NOT NULL DEFAULT '';
