-- SPDX-License-Identifier: AGPL-3.0-only
-- Preview slice 3: sealed shared value marks, verified GitHub user identities,
-- PR comment tracking, signed-delivery commit binding, per-preview integration
-- credential provenance, and slot reservation timestamps (ADR 0139, slice 3).

ALTER TABLE previews ADD COLUMN comment_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE previews ADD COLUMN comment_url TEXT NOT NULL DEFAULT '';
ALTER TABLE previews ADD COLUMN slot_reserved_at BIGINT;
ALTER TABLE previews ADD COLUMN shared_strip_owed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE previews ADD COLUMN strip_change_id TEXT NOT NULL DEFAULT '';

ALTER TABLE preview_reconcile ADD COLUMN sender_commit TEXT NOT NULL DEFAULT '';

ALTER TABLE preview_resources ADD COLUMN credential_ref TEXT NOT NULL DEFAULT '';

CREATE TABLE preview_shared_values (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  source_environment_id TEXT NOT NULL,
  source_protected INTEGER NOT NULL DEFAULT 0,
  sealed_record BLOB NOT NULL,
  created_by TEXT NOT NULL DEFAULT '',
  created_at BIGINT NOT NULL,
  revoked_at BIGINT,
  revoked_by TEXT NOT NULL DEFAULT ''
);

CREATE INDEX preview_shared_values_env ON preview_shared_values (source_environment_id, revoked_at);

CREATE TABLE github_identities (
  user_id TEXT PRIMARY KEY,
  github_user_id BIGINT NOT NULL UNIQUE,
  github_login TEXT NOT NULL DEFAULT '',
  app_id TEXT NOT NULL DEFAULT '',
  linked_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL
);
