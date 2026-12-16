// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// PreviewSharedValue is one sealed sharing mark outside the environment spec,
// referenced only by its opaque ID on PreviewPolicy.shared_value_ids (ADR 0139, section 7).
type PreviewSharedValue struct {
	ID                  string
	ProjectID           string
	SourceEnvironmentID string
	SourceProtected     bool
	SealedRecord        []byte
	CreatedBy           string
	CreatedAt           time.Time
	RevokedAt           *time.Time
	RevokedBy           string
}

const previewSharedValueColumns = `id, project_id, source_environment_id, source_protected, sealed_record, created_by, created_at, revoked_at, revoked_by`

func scanPreviewSharedValue(row interface{ Scan(...any) error }) (PreviewSharedValue, error) {
	var v PreviewSharedValue
	var protInt, created int64
	var revoked sql.NullInt64
	if err := row.Scan(
		&v.ID, &v.ProjectID, &v.SourceEnvironmentID, &protInt,
		&v.SealedRecord, &v.CreatedBy, &created, &revoked, &v.RevokedBy,
	); err != nil {
		return PreviewSharedValue{}, err
	}
	v.SourceProtected = protInt != 0
	v.CreatedAt = fromMillis(created)
	v.RevokedAt = timePtr(revoked)
	return v, nil
}

// CreatePreviewSharedValue inserts a sealed sharing mark outside the environment spec.
func (t *Tx) CreatePreviewSharedValue(ctx context.Context, v PreviewSharedValue) error {
	protInt := 0
	if v.SourceProtected {
		protInt = 1
	}
	_, err := t.exec(ctx, `INSERT INTO preview_shared_values (`+previewSharedValueColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, v.ProjectID, v.SourceEnvironmentID, protInt, v.SealedRecord, v.CreatedBy, millis(v.CreatedAt), nullMillis(v.RevokedAt), v.RevokedBy)
	if err != nil {
		return fmt.Errorf("can't record preview shared value %s: %w", v.ID, err)
	}
	return nil
}

// GetPreviewSharedValue returns one sealed sharing mark by opaque ID, or ErrNotFound.
func (t *Tx) GetPreviewSharedValue(ctx context.Context, id string) (PreviewSharedValue, error) {
	v, err := scanPreviewSharedValue(t.queryRow(ctx, `SELECT `+previewSharedValueColumns+` FROM preview_shared_values WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PreviewSharedValue{}, fmt.Errorf("preview shared value %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return PreviewSharedValue{}, fmt.Errorf("can't read preview shared value %s: %w", id, err)
	}
	return v, nil
}

// ListPreviewSharedValues returns sharing marks for sourceEnvironmentID, oldest first.
func (t *Tx) ListPreviewSharedValues(ctx context.Context, sourceEnvironmentID string, includeRevoked bool) ([]PreviewSharedValue, error) {
	q := `SELECT ` + previewSharedValueColumns + ` FROM preview_shared_values WHERE source_environment_id = ?`
	if !includeRevoked {
		q += ` AND revoked_at IS NULL`
	}
	q += ` ORDER BY created_at ASC, id ASC`
	rows, err := t.query(ctx, q, sourceEnvironmentID)
	if err != nil {
		return nil, fmt.Errorf("can't list preview shared values for %s: %w", sourceEnvironmentID, err)
	}
	defer rows.Close()
	var out []PreviewSharedValue
	for rows.Next() {
		v, err := scanPreviewSharedValue(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read preview shared value: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// RevokePreviewSharedValue marks one sharing mark revoked.
func (t *Tx) RevokePreviewSharedValue(ctx context.Context, id, revokedBy string, at time.Time) (bool, error) {
	res, err := t.exec(ctx, `UPDATE preview_shared_values SET revoked_at = ?, revoked_by = ? WHERE id = ? AND revoked_at IS NULL`,
		millis(at), revokedBy, id)
	if err != nil {
		return false, fmt.Errorf("can't revoke preview shared value %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RevokeOpenPreviewSharedValues revokes every active sharing mark made while
// sourceEnvironmentID was open (source_protected = 0) when it becomes protected
// (ADR 0139, section 7).
func (t *Tx) RevokeOpenPreviewSharedValues(ctx context.Context, sourceEnvironmentID, revokedBy string, at time.Time) (int64, error) {
	res, err := t.exec(ctx, `UPDATE preview_shared_values SET revoked_at = ?, revoked_by = ? WHERE source_environment_id = ? AND source_protected = 0 AND revoked_at IS NULL`,
		millis(at), revokedBy, sourceEnvironmentID)
	if err != nil {
		return 0, fmt.Errorf("can't revoke open preview shared values for %s: %w", sourceEnvironmentID, err)
	}
	return res.RowsAffected()
}

// --- Verified GitHub user identities (github_identities) ---

// GitHubIdentity maps one Dockwell user to at most one verified numeric GitHub user ID (ADR 0139, section 8).
type GitHubIdentity struct {
	UserID       string
	GitHubUserID int64
	GitHubLogin  string
	AppID        string
	LinkedAt     time.Time
	UpdatedAt    time.Time
}

const githubIdentityColumns = `user_id, github_user_id, github_login, app_id, linked_at, updated_at`

func scanGitHubIdentity(row interface{ Scan(...any) error }) (GitHubIdentity, error) {
	var g GitHubIdentity
	var linkedAt, updatedAt int64
	if err := row.Scan(&g.UserID, &g.GitHubUserID, &g.GitHubLogin, &g.AppID, &linkedAt, &updatedAt); err != nil {
		return GitHubIdentity{}, err
	}
	g.LinkedAt = fromMillis(linkedAt)
	g.UpdatedAt = fromMillis(updatedAt)
	return g, nil
}

// SetGitHubIdentity links g.GitHubUserID to g.UserID, enforcing that each
// numeric GitHub user ID links to at most one Dockwell user (returns ErrConflict
// if already linked to a different user).
func (t *Tx) SetGitHubIdentity(ctx context.Context, g GitHubIdentity) error {
	if g.UserID == "" || g.GitHubUserID <= 0 {
		return errors.New("GitHub identity requires a Dockwell user ID and a positive numeric GitHub user ID")
	}
	// Check if another Dockwell user already holds this GitHub user ID.
	var existingUser string
	err := t.queryRow(ctx, `SELECT user_id FROM github_identities WHERE github_user_id = ?`, g.GitHubUserID).Scan(&existingUser)
	if err == nil && existingUser != g.UserID {
		return fmt.Errorf("GitHub account %d is already linked to another Dockwell user: %w", g.GitHubUserID, ErrConflict)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("can't check existing GitHub identity: %w", err)
	}
	now := g.UpdatedAt
	if now.IsZero() {
		now = g.LinkedAt
	}
	_, err = t.exec(ctx, `INSERT INTO github_identities (`+githubIdentityColumns+`)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET
			github_user_id = excluded.github_user_id,
			github_login = excluded.github_login,
			app_id = excluded.app_id,
			linked_at = excluded.linked_at,
			updated_at = excluded.updated_at`,
		g.UserID, g.GitHubUserID, g.GitHubLogin, g.AppID, millis(g.LinkedAt), millis(now))
	if err != nil {
		if t.unique(err) {
			return fmt.Errorf("GitHub account %d is already linked to another Dockwell user: %w", g.GitHubUserID, ErrConflict)
		}
		return fmt.Errorf("can't save GitHub identity for user %s: %w", g.UserID, err)
	}
	return nil
}

// GetGitHubIdentityByUser returns the linked GitHub identity for userID, or ErrNotFound.
func (t *Tx) GetGitHubIdentityByUser(ctx context.Context, userID string) (GitHubIdentity, error) {
	g, err := scanGitHubIdentity(t.queryRow(ctx, `SELECT `+githubIdentityColumns+` FROM github_identities WHERE user_id = ?`, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return GitHubIdentity{}, fmt.Errorf("GitHub identity for user %s: %w", userID, ErrNotFound)
	}
	if err != nil {
		return GitHubIdentity{}, fmt.Errorf("can't read GitHub identity for user %s: %w", userID, err)
	}
	return g, nil
}

// GetGitHubIdentityByGitHubID returns the Dockwell user linked to numeric githubUserID, or ErrNotFound.
func (t *Tx) GetGitHubIdentityByGitHubID(ctx context.Context, githubUserID int64) (GitHubIdentity, error) {
	g, err := scanGitHubIdentity(t.queryRow(ctx, `SELECT `+githubIdentityColumns+` FROM github_identities WHERE github_user_id = ?`, githubUserID))
	if errors.Is(err, sql.ErrNoRows) {
		return GitHubIdentity{}, fmt.Errorf("GitHub identity %d: %w", githubUserID, ErrNotFound)
	}
	if err != nil {
		return GitHubIdentity{}, fmt.Errorf("can't read GitHub identity %d: %w", githubUserID, err)
	}
	return g, nil
}

// DeleteGitHubIdentity removes any linked GitHub identity for userID.
func (t *Tx) DeleteGitHubIdentity(ctx context.Context, userID string) (bool, error) {
	res, err := t.exec(ctx, `DELETE FROM github_identities WHERE user_id = ?`, userID)
	if err != nil {
		return false, fmt.Errorf("can't unlink GitHub identity for user %s: %w", userID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// MarkPreviewSharedStripOwed durably marks every non-closed preview of
// sourceEnvironmentID that holds shared-values as owing a shared-values strip
// inside the same transaction that commits source protection (ADR 0139, section 7).
func (t *Tx) MarkPreviewSharedStripOwed(ctx context.Context, sourceEnvironmentID string) (int64, error) {
	res, err := t.exec(ctx, `UPDATE previews SET shared_strip_owed = 1
		WHERE source_environment_id = ?
		  AND state NOT IN ('closed', 'expired')
		  AND capabilities LIKE '%shared-values%'`, sourceEnvironmentID)
	if err != nil {
		return 0, fmt.Errorf("can't mark shared-values strip owed for %s: %w", sourceEnvironmentID, err)
	}
	return res.RowsAffected()
}

// SetPreviewWaitingReason updates waiting_reason and waiting_reason_code on a
// preview row without altering its state or change_id (e.g., surfacing a
// teardown credential revocation error or a protected-source warning on a
// teardown-blocked preview).
func (t *Tx) SetPreviewWaitingReason(ctx context.Context, previewID, code, reason string) error {
	_, err := t.exec(ctx, `UPDATE previews SET waiting_reason_code = ?, waiting_reason = ? WHERE id = ?`, code, reason, previewID)
	if err != nil {
		return fmt.Errorf("can't update waiting reason on preview %s: %w", previewID, err)
	}
	return nil
}

// ClearPreviewResourceCredential clears credential_ref on one provenance row
// once its per-preview integration credential has been revoked.
func (t *Tx) ClearPreviewResourceCredential(ctx context.Context, resourceID string) error {
	_, err := t.exec(ctx, `UPDATE preview_resources SET credential_ref = '', revoke_pending = 0 WHERE resource_id = ?`, resourceID)
	if err != nil {
		return fmt.Errorf("can't clear revoked credential on preview resource %s: %w", resourceID, err)
	}
	return nil
}

// MarkPreviewCredentialPending keeps a failed revocation on the credential
// itself so it cannot be lost or displace a teardown or approval warning.
func (t *RevisionTx) MarkPreviewCredentialPending(ctx context.Context, resourceID string) error {
	_, err := t.exec(ctx, `UPDATE preview_resources SET revoke_pending = 1 WHERE resource_id = ? AND credential_ref <> ''`, resourceID)
	if err != nil {
		return fmt.Errorf("can't schedule retry for preview resource %s: %w", resourceID, err)
	}
	return nil
}

// ClearPreviewRevokeWarning leaves any newer waiting reason untouched.
func (t *Tx) ClearPreviewRevokeWarning(ctx context.Context, previewID string) error {
	_, err := t.exec(ctx, `UPDATE previews SET waiting_reason_code = '', waiting_reason = '' WHERE id = ? AND waiting_reason_code = 'credential_revoke_failed'`, previewID)
	if err != nil {
		return fmt.Errorf("can't clear credential warning on preview %s: %w", previewID, err)
	}
	return nil
}

// UncheckedPreviewCredentials returns the generation whose provenance still
// needs checking, or zero if it has already been checked.
func (t *Tx) UncheckedPreviewCredentials(ctx context.Context, env string) (uint32, error) {
	var gen uint32
	err := t.queryRow(ctx, `SELECT generation FROM preview_resources
		WHERE resource_id = ? AND environment_id = ? AND credentials_checked = 0`, env, env).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return gen, err
}

// BackfillPreviewCredential records the result proven from the creating change.
func (t *RevisionTx) BackfillPreviewCredential(ctx context.Context, id, connection string, generated bool) error {
	_, err := t.exec(ctx, `UPDATE preview_resources SET connection_name = ?, generated_password = ? WHERE resource_id = ?`, connection, boolInt(generated), id)
	return err
}

// MarkPreviewCredentialsChecked finishes the one-time check on the environment row.
func (t *RevisionTx) MarkPreviewCredentialsChecked(ctx context.Context, env string) error {
	_, err := t.exec(ctx, `UPDATE preview_resources SET credentials_checked = 1 WHERE resource_id = ? AND environment_id = ?`, env, env)
	return err
}
