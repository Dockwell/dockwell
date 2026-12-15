-- SPDX-License-Identifier: AGPL-3.0-only
-- Preview environments, tombstones, engine-written provenance, and backup
-- capture eligibility records (ADR 0139, slice 1).

CREATE TABLE previews (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  source_environment_id TEXT NOT NULL,
  environment_id TEXT NOT NULL UNIQUE,
  environment_name TEXT NOT NULL,
  repository_id TEXT NOT NULL DEFAULT '',
  pull_request BIGINT NOT NULL DEFAULT 0,
  branch TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL DEFAULT '',
  generation BIGINT NOT NULL DEFAULT 1,
  state TEXT NOT NULL,
  capabilities TEXT NOT NULL DEFAULT 'deploy',
  urls TEXT NOT NULL DEFAULT '',
  waiting_reason TEXT NOT NULL DEFAULT '',
  close_reason TEXT NOT NULL DEFAULT '',
  change_id TEXT NOT NULL DEFAULT '',
  created_at BIGINT NOT NULL,
  deployed_at BIGINT,
  expires_at BIGINT,
  closed_at BIGINT
);

CREATE INDEX previews_project ON previews (project_id, created_at DESC);
CREATE INDEX previews_source ON previews (source_environment_id, branch, pull_request, generation DESC);
CREATE INDEX previews_expires ON previews (state, expires_at);

CREATE TABLE preview_resources (
  resource_id TEXT PRIMARY KEY,
  environment_id TEXT NOT NULL,
  generation BIGINT NOT NULL,
  change_id TEXT NOT NULL,
  storage_identity TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT '',
  name TEXT NOT NULL DEFAULT ''
);

CREATE INDEX preview_resources_env ON preview_resources (environment_id, generation);

ALTER TABLE backups ADD COLUMN environment_protected INTEGER;
ALTER TABLE backups ADD COLUMN exclusive_owner INTEGER;
