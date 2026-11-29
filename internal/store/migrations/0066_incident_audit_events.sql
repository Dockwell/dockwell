-- SPDX-License-Identifier: AGPL-3.0-only

CREATE INDEX audit_events_subject_action_time ON audit_events (subject, action, at, id);
CREATE INDEX audit_events_subject_action_target_time ON audit_events (subject, action, target, at, id);
