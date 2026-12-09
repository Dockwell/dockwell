-- SPDX-License-Identifier: AGPL-3.0-only
CREATE TABLE git_hook_registrations (
  hook_id TEXT PRIMARY KEY,
  service_id TEXT NOT NULL,
  connection_id TEXT NOT NULL,
  connection_revision BIGINT NOT NULL,
  instance_url TEXT NOT NULL,
  project_path TEXT NOT NULL,
  hook_url TEXT NOT NULL,
  remote_id BIGINT NOT NULL DEFAULT 0,
  generation BIGINT NOT NULL DEFAULT 1,
  synced_generation BIGINT NOT NULL DEFAULT 0,
  removing BIGINT NOT NULL DEFAULT 0,
  reason TEXT NOT NULL DEFAULT '',
  attempted_at BIGINT NOT NULL DEFAULT 0,
  attempts BIGINT NOT NULL DEFAULT 0,
  held BIGINT NOT NULL DEFAULT 0,
  pending_secret BLOB,
  overlap_until BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX git_hook_registrations_removing ON git_hook_registrations (service_id, hook_id) WHERE removing <> 0;

CREATE TABLE git_hook_revisions (
  change_id TEXT NOT NULL,
  hook_id TEXT NOT NULL,
  service_id TEXT NOT NULL,
  action TEXT NOT NULL,
  PRIMARY KEY (change_id, hook_id)
);
