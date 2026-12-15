// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Preview states as stored.
const (
	PreviewWaiting         = "waiting"
	PreviewDeploying       = "deploying"
	PreviewActive          = "active"
	PreviewClosing         = "closing"
	PreviewTeardownBlocked = "teardown_blocked"
	PreviewClosed          = "closed"
	PreviewExpired         = "expired"
)

// PreviewIsClosed reports whether state is a terminal tombstone state.
func PreviewIsClosed(state string) bool {
	return state == PreviewClosed || state == PreviewExpired
}

// Preview is one preview generation, active or kept as a tombstone after close/expiry (ADR 0139).
type Preview struct {
	ID                  string
	ProjectID           string
	SourceEnvironmentID string
	EnvironmentID       string
	EnvironmentName     string
	RepositoryID        string
	PullRequest         uint32
	Branch              string
	Commit              string
	Generation          uint32
	State               string
	Capabilities        string
	URLs                []string
	WaitingReason       string
	CloseReason         string
	ChangeID            string
	CreatedAt           time.Time
	DeployedAt          *time.Time
	ExpiresAt           *time.Time
	ClosedAt            *time.Time
}

// PreviewResource is one engine-written provenance row for a resource created by the preview planner.
// Written once in the commit transaction and never mutated from requests.
type PreviewResource struct {
	ResourceID      string
	EnvironmentID   string
	Generation      uint32
	ChangeID        string
	StorageIdentity string
	Kind            string
	Name            string
}

const previewColumns = `id, project_id, source_environment_id, environment_id, environment_name, repository_id, pull_request, branch, commit_sha, generation, state, capabilities, urls, waiting_reason, close_reason, change_id, created_at, deployed_at, expires_at, closed_at`

func scanPreview(row interface{ Scan(...any) error }) (Preview, error) {
	var p Preview
	var urlsJSON string
	var created int64
	var deployed, expires, closed sql.NullInt64
	var pr, gen int64
	err := row.Scan(
		&p.ID, &p.ProjectID, &p.SourceEnvironmentID, &p.EnvironmentID, &p.EnvironmentName,
		&p.RepositoryID, &pr, &p.Branch, &p.Commit, &gen, &p.State, &p.Capabilities,
		&urlsJSON, &p.WaitingReason, &p.CloseReason, &p.ChangeID,
		&created, &deployed, &expires, &closed,
	)
	if err != nil {
		return Preview{}, err
	}
	if pr > 0 {
		p.PullRequest = uint32(pr)
	}
	if gen > 0 {
		p.Generation = uint32(gen)
	}
	if urlsJSON != "" {
		_ = json.Unmarshal([]byte(urlsJSON), &p.URLs)
	}
	p.CreatedAt = fromMillis(created)
	p.DeployedAt = timePtr(deployed)
	p.ExpiresAt = timePtr(expires)
	p.ClosedAt = timePtr(closed)
	return p, nil
}

func encodePreviewURLs(urls []string) string {
	if len(urls) == 0 {
		return ""
	}
	b, _ := json.Marshal(urls)
	return string(b)
}

// CreatePreview inserts a new preview generation row.
func (t *Tx) CreatePreview(ctx context.Context, p Preview) error {
	if p.Capabilities == "" {
		p.Capabilities = "deploy"
	}
	_, err := t.exec(ctx, `INSERT INTO previews (`+previewColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.ProjectID, p.SourceEnvironmentID, p.EnvironmentID, p.EnvironmentName,
		p.RepositoryID, int64(p.PullRequest), p.Branch, p.Commit, int64(p.Generation),
		p.State, p.Capabilities, encodePreviewURLs(p.URLs), p.WaitingReason, p.CloseReason,
		p.ChangeID, millis(p.CreatedAt), nullMillis(p.DeployedAt), nullMillis(p.ExpiresAt), nullMillis(p.ClosedAt),
	)
	if err != nil {
		return fmt.Errorf("can't record preview %s: %w", p.ID, err)
	}
	return nil
}

// UpdatePreview updates mutable lifecycle fields of a preview generation row.
func (t *Tx) UpdatePreview(ctx context.Context, p Preview) error {
	_, err := t.exec(ctx, `UPDATE previews SET commit_sha = ?, state = ?, urls = ?, waiting_reason = ?, close_reason = ?, change_id = ?, deployed_at = ?, expires_at = ?, closed_at = ? WHERE id = ?`,
		p.Commit, p.State, encodePreviewURLs(p.URLs), p.WaitingReason, p.CloseReason,
		p.ChangeID, nullMillis(p.DeployedAt), nullMillis(p.ExpiresAt), nullMillis(p.ClosedAt), p.ID,
	)
	if err != nil {
		return fmt.Errorf("can't update preview %s: %w", p.ID, err)
	}
	return nil
}

// UpdatePreviewIf updates a preview row only when its stored state and change_id
// still match wantState and wantChangeID, preventing stale read-modify-write
// overwrites. It reports whether the row matched and was updated.
func (t *Tx) UpdatePreviewIf(ctx context.Context, p Preview, wantState, wantChangeID string) (bool, error) {
	res, err := t.exec(ctx, `UPDATE previews SET commit_sha = ?, state = ?, urls = ?, waiting_reason = ?, close_reason = ?, change_id = ?, deployed_at = ?, expires_at = ?, closed_at = ? WHERE id = ? AND state = ? AND change_id = ?`,
		p.Commit, p.State, encodePreviewURLs(p.URLs), p.WaitingReason, p.CloseReason,
		p.ChangeID, nullMillis(p.DeployedAt), nullMillis(p.ExpiresAt), nullMillis(p.ClosedAt),
		p.ID, wantState, wantChangeID,
	)
	if err != nil {
		return false, fmt.Errorf("can't update preview %s: %w", p.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("can't read preview update count for %s: %w", p.ID, err)
	}
	return n > 0, nil
}

// GetPreview returns one preview by ID, or ErrNotFound.
func (t *Tx) GetPreview(ctx context.Context, id string) (Preview, error) {
	p, err := scanPreview(t.queryRow(ctx, `SELECT `+previewColumns+` FROM previews WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Preview{}, fmt.Errorf("preview %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Preview{}, fmt.Errorf("can't read preview %s: %w", id, err)
	}
	return p, nil
}

// GetPreviewByEnvironment returns the preview for environmentID, or ErrNotFound.
func (t *Tx) GetPreviewByEnvironment(ctx context.Context, environmentID string) (Preview, error) {
	p, err := scanPreview(t.queryRow(ctx, `SELECT `+previewColumns+` FROM previews WHERE environment_id = ?`, environmentID))
	if errors.Is(err, sql.ErrNoRows) {
		return Preview{}, fmt.Errorf("preview for environment %s: %w", environmentID, ErrNotFound)
	}
	if err != nil {
		return Preview{}, fmt.Errorf("can't read preview for environment %s: %w", environmentID, err)
	}
	return p, nil
}

// PreviewFilter narrows ListPreviews.
type PreviewFilter struct {
	ProjectID           string
	SourceEnvironmentID string
	IncludeClosed       bool
}

// ListPreviews returns previews newest first.
func (t *Tx) ListPreviews(ctx context.Context, f PreviewFilter) ([]Preview, error) {
	var where []string
	var args []any
	if f.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.SourceEnvironmentID != "" {
		where, args = append(where, "source_environment_id = ?"), append(args, f.SourceEnvironmentID)
	}
	if !f.IncludeClosed {
		where = append(where, "state NOT IN ('closed', 'expired')")
	}
	q := `SELECT ` + previewColumns + ` FROM previews`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY created_at DESC, id DESC`
	rows, err := t.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("can't list previews: %w", err)
	}
	defer rows.Close()
	var out []Preview
	for rows.Next() {
		p, err := scanPreview(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read preview: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// LatestPreviewGeneration returns the highest generation number recorded for a
// (sourceEnvironmentID, branch, pullRequest) tuple, including tombstones, or 0 if none.
func (t *Tx) LatestPreviewGeneration(ctx context.Context, sourceEnvironmentID, branch string, pullRequest uint32) (uint32, error) {
	var gen sql.NullInt64
	var err error
	if pullRequest > 0 {
		err = t.queryRow(ctx, `SELECT MAX(generation) FROM previews WHERE source_environment_id = ? AND pull_request = ?`, sourceEnvironmentID, int64(pullRequest)).Scan(&gen)
	} else {
		err = t.queryRow(ctx, `SELECT MAX(generation) FROM previews WHERE source_environment_id = ? AND pull_request = 0 AND branch = ?`, sourceEnvironmentID, branch).Scan(&gen)
	}
	if err != nil {
		return 0, fmt.Errorf("can't read preview generation: %w", err)
	}
	if !gen.Valid || gen.Int64 < 0 {
		return 0, nil
	}
	return uint32(gen.Int64), nil //nolint:gosec // bounded generation number
}

// CountActivePreviews returns how many non-closed previews exist in projectID.
func (t *Tx) CountActivePreviews(ctx context.Context, projectID string) (int, error) {
	var n int
	if err := t.queryRow(ctx, `SELECT COUNT(*) FROM previews WHERE project_id = ? AND state NOT IN ('closed', 'expired')`, projectID).Scan(&n); err != nil {
		return 0, fmt.Errorf("can't count active previews: %w", err)
	}
	return n, nil
}

// ListExpiredPreviews returns active/waiting/deploying previews whose expires_at <= now.
func (t *Tx) ListExpiredPreviews(ctx context.Context, now time.Time) ([]Preview, error) {
	rows, err := t.query(ctx, `SELECT `+previewColumns+` FROM previews WHERE state IN ('active', 'waiting', 'deploying') AND expires_at IS NOT NULL AND expires_at <= ? ORDER BY expires_at ASC, id ASC`, millis(now))
	if err != nil {
		return nil, fmt.Errorf("can't list expired previews: %w", err)
	}
	defer rows.Close()
	var out []Preview
	for rows.Next() {
		p, err := scanPreview(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read expired preview: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RecordPreviewResource writes an engine-owned provenance row inside a revision transaction.
// Uses INSERT OR IGNORE / ON CONFLICT DO NOTHING so an existing row is never overwritten.
func (t *RevisionTx) RecordPreviewResource(ctx context.Context, r PreviewResource) error {
	q := `INSERT INTO preview_resources (resource_id, environment_id, generation, change_id, storage_identity, kind, name) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (resource_id) DO NOTHING`
	if _, err := t.exec(ctx, q, r.ResourceID, r.EnvironmentID, int64(r.Generation), r.ChangeID, r.StorageIdentity, r.Kind, r.Name); err != nil {
		return fmt.Errorf("can't record preview resource provenance for %s: %w", r.ResourceID, err)
	}
	return nil
}

// ListPreviewResources returns every engine-written provenance row for an environment and generation.
func (t *Tx) ListPreviewResources(ctx context.Context, environmentID string, generation uint32) ([]PreviewResource, error) {
	rows, err := t.query(ctx, `SELECT resource_id, environment_id, generation, change_id, storage_identity, kind, name FROM preview_resources WHERE environment_id = ? AND generation = ? ORDER BY resource_id`, environmentID, int64(generation))
	if err != nil {
		return nil, fmt.Errorf("can't list preview resources for %s generation %d: %w", environmentID, generation, err)
	}
	defer rows.Close()
	var out []PreviewResource
	for rows.Next() {
		var r PreviewResource
		var gen int64
		if err := rows.Scan(&r.ResourceID, &r.EnvironmentID, &gen, &r.ChangeID, &r.StorageIdentity, &r.Kind, &r.Name); err != nil {
			return nil, fmt.Errorf("can't read preview resource provenance: %w", err)
		}
		if gen > 0 {
			r.Generation = uint32(gen)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetPreviewResource returns one provenance row by resource ID, or ErrNotFound.
func (t *Tx) GetPreviewResource(ctx context.Context, resourceID string) (PreviewResource, error) {
	var r PreviewResource
	var gen int64
	err := t.queryRow(ctx, `SELECT resource_id, environment_id, generation, change_id, storage_identity, kind, name FROM preview_resources WHERE resource_id = ?`, resourceID).
		Scan(&r.ResourceID, &r.EnvironmentID, &gen, &r.ChangeID, &r.StorageIdentity, &r.Kind, &r.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return PreviewResource{}, fmt.Errorf("preview resource %s: %w", resourceID, ErrNotFound)
	}
	if err != nil {
		return PreviewResource{}, fmt.Errorf("can't read preview resource %s: %w", resourceID, err)
	}
	if gen > 0 {
		r.Generation = uint32(gen)
	}
	return r, nil
}
