// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// GitHookRegistration is the durable intent for a GitLab project's hook.
// It contains addresses and IDs. Credentials live in their existing stores.
type GitHookRegistration struct {
	HookID, ServiceID, ConnectionID, InstanceURL, ProjectPath, URL string
	ConnectionRevision                                             int
	RemoteID, Generation, SyncedGeneration                         int64
	Removing, Held                                                 bool
	HasPendingSecret                                               bool
	Attempts                                                       int
	AttemptedAt, OverlapUntil                                      time.Time
	Reason                                                         string
}

// MaxGitHookAttempts bounds provider calls before a person reviews another try.
const MaxGitHookAttempts = 3

const (
	gitHookFirstRetry  = time.Minute
	gitHookSecondRetry = 10 * time.Minute
)

const registrationColumns = `hook_id, service_id, connection_id, connection_revision, instance_url, project_path, hook_url,
	remote_id, generation, synced_generation, removing, reason, attempts, held, attempted_at, overlap_until,
	CASE WHEN pending_secret IS NULL THEN 0 ELSE 1 END`

func scanGitHookRegistration(row interface{ Scan(...any) error }) (GitHookRegistration, error) {
	var r GitHookRegistration
	var removing, held, staged int
	var attempted, until int64
	err := row.Scan(&r.HookID, &r.ServiceID, &r.ConnectionID, &r.ConnectionRevision, &r.InstanceURL, &r.ProjectPath, &r.URL, &r.RemoteID,
		&r.Generation, &r.SyncedGeneration, &removing, &r.Reason, &r.Attempts, &held, &attempted, &until, &staged)
	r.Removing, r.Held, r.OverlapUntil = removing != 0, held != 0, fromMillis(until)
	r.AttemptedAt = fromMillis(attempted)
	r.HasPendingSecret = staged != 0
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// Ready rechecks the worker's eligibility after it has acquired the GitLab gate.
func (r GitHookRegistration) Ready(now time.Time) bool {
	if r.Held || r.Attempts >= MaxGitHookAttempts || !r.Removing && r.SyncedGeneration == r.Generation {
		return false
	}
	if r.OverlapUntil.UnixMilli() > 0 && !now.Before(r.OverlapUntil) {
		return true // close an expired rotation even if its next retry is later
	}
	switch r.Attempts {
	case 0:
		return true
	case 1:
		return !now.Before(r.AttemptedAt.Add(gitHookFirstRetry))
	default:
		return !now.Before(r.AttemptedAt.Add(gitHookSecondRetry))
	}
}

// RetryUntil estimates when the last automatic retry becomes due.
func (r GitHookRegistration) RetryUntil() time.Time {
	if r.Held || r.Attempts == 0 || r.Attempts >= MaxGitHookAttempts {
		return time.Time{}
	}
	until := r.AttemptedAt.Add(gitHookSecondRetry)
	if r.Attempts == 1 {
		until = until.Add(gitHookFirstRetry)
	}
	if r.OverlapUntil.UnixMilli() > 0 && r.OverlapUntil.Before(until) {
		return r.OverlapUntil
	}
	return until
}

// InSync says GitLab confirmed the active credential and there is no work to send.
func (r GitHookRegistration) InSync() bool {
	return !r.Removing && !r.HasPendingSecret && r.SyncedGeneration == r.Generation && r.RemoteID > 0
}

// AddGitHookRegistration records a GitLab hook before calling the provider.
func (t *Tx) AddGitHookRegistration(ctx context.Context, r GitHookRegistration) error {
	_, err := t.exec(ctx, `INSERT INTO git_hook_registrations (hook_id, service_id, connection_id, connection_revision, instance_url, project_path, hook_url)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, r.HookID, r.ServiceID, r.ConnectionID, r.ConnectionRevision, r.InstanceURL, r.ProjectPath, r.URL)
	return err
}

// GitHookRegistration reads a hook's GitLab registration, including one waiting for deletion.
func (t *Tx) GitHookRegistration(ctx context.Context, id string) (GitHookRegistration, error) {
	return scanGitHookRegistration(t.queryRow(ctx, `SELECT `+registrationColumns+` FROM git_hook_registrations WHERE hook_id = ?`, id))
}

// PendingGitHookRegistrations returns work ready for a first attempt or retry.
func (t *Tx) PendingGitHookRegistrations(ctx context.Context, now time.Time) ([]GitHookRegistration, error) {
	return t.hookRegistrations(ctx, `WHERE held = 0 AND attempts < ? AND (removing <> 0 OR synced_generation <> generation)
		AND (attempts = 0 OR (overlap_until > 0 AND overlap_until <= ?)
			OR (attempts = 1 AND attempted_at <= ?) OR attempted_at <= ?)
		ORDER BY attempted_at, hook_id LIMIT 50`, MaxGitHookAttempts, millis(now),
		millis(now.Add(-gitHookFirstRetry)), millis(now.Add(-gitHookSecondRetry)))
}

// GitHookRegistrations returns registrations, including those whose connection was removed.
func (t *Tx) GitHookRegistrations(ctx context.Context) ([]GitHookRegistration, error) {
	return t.hookRegistrations(ctx, `ORDER BY hook_id`)
}

// HeldGitHookRegistrations returns the work waiting for review after recovery or a move.
func (t *Tx) HeldGitHookRegistrations(ctx context.Context) ([]GitHookRegistration, error) {
	return t.hookRegistrations(ctx, `WHERE held <> 0 ORDER BY instance_url, project_path, hook_id`)
}

func (t *Tx) hookRegistrations(ctx context.Context, where string, args ...any) ([]GitHookRegistration, error) {
	rows, err := t.query(ctx, `SELECT `+registrationColumns+` FROM git_hook_registrations `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitHookRegistration
	for rows.Next() {
		r, err := scanGitHookRegistration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RenewGitHookRegistration asks GitLab to use the next secret generation.
func (t *Tx) RenewGitHookRegistration(ctx context.Context, id string, secret []byte, until time.Time) error {
	_, err := t.exec(ctx, `UPDATE git_hook_registrations SET generation = generation + 1, attempted_at = 0, attempts = 0, reason = '', pending_secret = ?, overlap_until = ? WHERE hook_id = ?`, secret, millis(until), id)
	return err
}

func (t *Tx) removeGitHookRegistration(ctx context.Context, id string) error {
	_, err := t.exec(ctx, `UPDATE git_hook_registrations SET removing = 1, generation = generation + 1, attempted_at = 0, attempts = 0, reason = '', pending_secret = NULL, overlap_until = 0 WHERE hook_id = ?`, id)
	return err
}

// FinishGitHookRegistration updates only the generation actually attempted.
// If the intent changed in flight, the new generation will find the same URL.
func (t *Tx) FinishGitHookRegistration(ctx context.Context, r GitHookRegistration, remoteID int64, reason string, now time.Time) error {
	if r.Removing && reason == "" {
		_, err := t.exec(ctx, `DELETE FROM git_hook_registrations WHERE hook_id = ? AND generation = ? AND held = 0`, r.HookID, r.Generation)
		return err
	}
	if reason == "" {
		// The same transaction promotes the credential and marks the matching
		// generation as confirmed. After a lost response both keys still work
		// during the bounded overlap and the next attempt finds the remote URL.
		_, err := t.exec(ctx, `UPDATE git_hooks SET secret = COALESCE((SELECT pending_secret FROM git_hook_registrations
			WHERE hook_id = ? AND generation = ? AND held = 0), secret) WHERE id = ?`, r.HookID, r.Generation, r.HookID)
		if err != nil {
			return err
		}
		_, err = t.exec(ctx, `UPDATE git_hook_registrations SET remote_id = ?, synced_generation = generation, reason = '',
			pending_secret = NULL, overlap_until = 0, attempts = 0, attempted_at = ? WHERE hook_id = ? AND generation = ? AND held = 0`,
			remoteID, millis(now), r.HookID, r.Generation)
		return err
	}
	_, err := t.exec(ctx, `UPDATE git_hook_registrations SET remote_id = ?, reason = ?, attempted_at = ?, attempts = ?
		WHERE hook_id = ? AND generation = ? AND held = 0`, remoteID, reason, millis(now), r.Attempts+1, r.HookID, r.Generation)
	return err
}

// GitHookPendingSecret reads the sealed credential and the end of its overlap.
func (t *Tx) GitHookPendingSecret(ctx context.Context, hookID string) ([]byte, time.Time, error) {
	var secret []byte
	var until int64
	err := t.queryRow(ctx, `SELECT pending_secret, overlap_until FROM git_hook_registrations WHERE hook_id = ? AND removing = 0 AND held = 0`, hookID).Scan(&secret, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	return secret, fromMillis(until), err
}

// HoldGitHookRegistrations marks every GitLab registration held so no provider
// work runs until a person reviews and resumes it.
func (t *Tx) HoldGitHookRegistrations(ctx context.Context) error {
	_, err := t.exec(ctx, `UPDATE git_hook_registrations SET held = 1, overlap_until = 0`)
	return err
}

// ResumeGitHookRegistration releases restored work or explicitly retries a failure.
func (t *Tx) ResumeGitHookRegistration(ctx context.Context, hookID string, until time.Time) error {
	// Releasing a synchronized hook changes only its local hold. In particular,
	// a recovered copy must not re-send its secret to GitLab for this hook.
	_, err := t.exec(ctx, `UPDATE git_hook_registrations SET held = 0, generation = generation + CASE
		WHEN held <> 0 AND removing = 0 AND pending_secret IS NULL AND synced_generation = generation AND remote_id > 0 THEN 0 ELSE 1 END,
		attempts = 0, attempted_at = 0, reason = '', overlap_until = CASE WHEN pending_secret IS NULL THEN 0 ELSE CAST(? AS BIGINT) END
		WHERE hook_id = ?`, millis(until), hookID)
	return err
}

// ForgetGitHookRegistration drops a failed remote cleanup after review.
func (t *Tx) ForgetGitHookRegistration(ctx context.Context, hookID string) error {
	_, err := t.exec(ctx, `DELETE FROM git_hook_registrations WHERE hook_id = ? AND removing <> 0`, hookID)
	return err
}

// GitHookRegistrationOf returns the latest outstanding removal for a service.
func (t *Tx) GitHookRegistrationOf(ctx context.Context, serviceID string) (GitHookRegistration, error) {
	return scanGitHookRegistration(t.queryRow(ctx, `SELECT `+registrationColumns+` FROM git_hook_registrations
		WHERE service_id = ? AND removing <> 0 ORDER BY hook_id DESC LIMIT 1`, serviceID))
}

// RecordGitHookRevision links a hook lifecycle edit to the change that made it.
func (t *RevisionTx) RecordGitHookRevision(ctx context.Context, changeID, hookID, serviceID, action string) error {
	_, err := t.exec(ctx, `INSERT INTO git_hook_revisions (change_id, hook_id, service_id, action) VALUES (?, ?, ?, ?)`, changeID, hookID, serviceID, action)
	return err
}

// RecordGitHookRefusal keeps the latest bad proof apart from delivery IDs that
// the sender has authenticated. One row per hook bounds the write's footprint.
func (t *Tx) RecordGitHookRefusal(ctx context.Context, hookID, provider string, at time.Time) error {
	_, err := t.exec(ctx, `INSERT INTO git_hook_deliveries (hook_id, delivery_id, at, provider, outcome, detail)
		SELECT id, ':refused', ?, ?, ?, ? FROM git_hooks WHERE id = ?
		ON CONFLICT (hook_id, delivery_id) DO UPDATE SET at = excluded.at, provider = excluded.provider
		WHERE git_hook_deliveries.at < excluded.at`, millis(at), provider, HookRefused,
		"The proof did not match. Dockwell ignored the push. Check the secret on the repository webhook.", hookID)
	return err
}
