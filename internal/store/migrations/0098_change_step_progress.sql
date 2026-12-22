-- SPDX-License-Identifier: AGPL-3.0-only

-- Steps recorded since the last full changes.progress checkpoint. Position
-- indexes that checkpoint's steps, not the items of the immutable plan.
CREATE TABLE change_step_progress (
  change_id TEXT NOT NULL REFERENCES changes (id) ON DELETE CASCADE,
  position INTEGER NOT NULL CHECK (position >= 0),
  progress BLOB NOT NULL,
  PRIMARY KEY (change_id, position)
);
