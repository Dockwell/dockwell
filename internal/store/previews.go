// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

// ErrPreviewLimitReached reports that the project already holds maxPreviews active previews.
var ErrPreviewLimitReached = errors.New("project preview limit reached")

// PreviewIsClosed reports whether state is a terminal tombstone state.
func PreviewIsClosed(state string) bool {
	return state == PreviewClosed || state == PreviewExpired
}

// NormalizePreviewCapabilities canonicalizes a list of capability names into a
// sorted, deduplicated comma-separated string (defaulting to "deploy").
func NormalizePreviewCapabilities(caps []string) string {
	seen := map[string]bool{}
	var out []string
	for _, c := range caps {
		c = strings.TrimSpace(strings.ToLower(c))
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	if len(out) == 0 {
		return "deploy"
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// SplitPreviewCapabilities turns a stored capability CSV string into a sorted slice.
func SplitPreviewCapabilities(s string) []string {
	if strings.TrimSpace(s) == "" {
		return []string{"deploy"}
	}
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{"deploy"}
	}
	slices.Sort(out)
	return out
}

// Preview is one preview generation, active or kept as a tombstone after close/expiry (ADR 0139).
type Preview struct {
	ID                  string
	ProjectID           string
	SourceEnvironmentID string
	EnvironmentID       string
	EnvironmentName     string
	RepositoryID        string
	BaseRepositoryID    int64
	HeadRepositoryID    int64
	PullRequest         uint32
	PullRequestTitle    string
	PullRequestAuthor   string
	PullRequestURL      string
	Branch              string
	Commit              string
	HeadCommit          string
	HeadPushedBy        string
	Generation          uint32
	State               string
	Capabilities        string
	URLs                []string
	WaitingReason       string
	WaitingReasonCode   string
	CloseReason         string
	ChangeID            string
	CheckRunID          int64
	CheckRunURL         string
	CommentID           int64
	CommentURL          string
	ChangedFiles        []string
	CreatedAt           time.Time
	DeployedAt          *time.Time
	ExpiresAt           *time.Time
	ClosedAt            *time.Time
	GithubClosedAt      *time.Time
	GithubUpdatedAt     *time.Time
	SlotReservedAt      *time.Time
	SharedStripOwed     bool
	StripChangeID       string
}

// IsFork reports whether this pull request preview comes from a fork repository.
func (p Preview) IsFork() bool {
	return p.PullRequest > 0 && p.BaseRepositoryID != 0 && p.HeadRepositoryID != p.BaseRepositoryID
}

// PreviewResource is one engine-written provenance row for a resource created by the preview planner.
// Written once in the commit transaction and never mutated from requests.
type PreviewResource struct {
	ResourceID        string
	EnvironmentID     string
	Generation        uint32
	ChangeID          string
	StorageIdentity   string
	CredentialRef     string
	ConnectionName    string
	GeneratedPassword bool
	RevokePending     bool
	Kind              string
	Name              string
}

// PreviewReconcile is one durable pending pull-request reconciliation item (ADR 0139, section 1).
type PreviewReconcile struct {
	ID                 string
	AppID              string
	InstallationID     int64
	RepositoryID       int64
	RepositoryFullName string
	PullRequest        uint32
	Why                string
	SenderID           int64
	SenderLogin        string
	SenderCommit       string
	Attempts           int
	NextAttemptAt      time.Time
	LastError          string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// PreviewAuthorization records one commit-bound approval for a preview generation (ADR 0139, section 7).
type PreviewAuthorization struct {
	ID                  string
	PreviewID           string
	ProjectID           string
	SourceEnvironmentID string
	BaseRepositoryID    int64
	HeadRepositoryID    int64
	PullRequest         uint32
	Generation          uint32
	Commit              string
	PolicyRevision      int
	Capabilities        string
	AuthorizerUserID    string
	AuthorizerActor     string
	ForkPasskeyVerified bool
	GithubClosedAt      *time.Time
	GithubUpdatedAt     *time.Time
	CreatedAt           time.Time
	RevokedAt           *time.Time
	RevokedBy           string
}

const previewColumns = `id, project_id, source_environment_id, environment_id, environment_name, repository_id, base_repository_id, head_repository_id, pull_request, pull_request_title, pull_request_author, pull_request_url, branch, commit_sha, head_commit, head_pushed_by, generation, state, capabilities, urls, waiting_reason, waiting_reason_code, close_reason, change_id, check_run_id, check_run_url, comment_id, comment_url, changed_files, created_at, deployed_at, expires_at, closed_at, github_closed_at, github_updated_at, slot_reserved_at, shared_strip_owed, strip_change_id`

func scanPreview(row interface{ Scan(...any) error }) (Preview, error) {
	var p Preview
	var urlsJSON, filesJSON string
	var created int64
	var deployed, expires, closed, ghClosed, ghUpdated, slotReserved sql.NullInt64
	var pr, gen, stripOwed int64
	err := row.Scan(
		&p.ID, &p.ProjectID, &p.SourceEnvironmentID, &p.EnvironmentID, &p.EnvironmentName,
		&p.RepositoryID, &p.BaseRepositoryID, &p.HeadRepositoryID,
		&pr, &p.PullRequestTitle, &p.PullRequestAuthor, &p.PullRequestURL,
		&p.Branch, &p.Commit, &p.HeadCommit, &p.HeadPushedBy,
		&gen, &p.State, &p.Capabilities,
		&urlsJSON, &p.WaitingReason, &p.WaitingReasonCode, &p.CloseReason, &p.ChangeID,
		&p.CheckRunID, &p.CheckRunURL, &p.CommentID, &p.CommentURL, &filesJSON,
		&created, &deployed, &expires, &closed, &ghClosed, &ghUpdated, &slotReserved, &stripOwed, &p.StripChangeID,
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
	if filesJSON != "" {
		_ = json.Unmarshal([]byte(filesJSON), &p.ChangedFiles)
	}
	p.CreatedAt = fromMillis(created)
	p.DeployedAt = timePtr(deployed)
	p.ExpiresAt = timePtr(expires)
	p.ClosedAt = timePtr(closed)
	p.GithubClosedAt = timePtr(ghClosed)
	p.GithubUpdatedAt = timePtr(ghUpdated)
	p.SlotReservedAt = timePtr(slotReserved)
	p.SharedStripOwed = stripOwed != 0
	return p, nil
}

func encodeStringSlice(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	b, _ := json.Marshal(vals)
	return string(b)
}

// CreatePreview inserts a new preview generation row.
func (t *Tx) CreatePreview(ctx context.Context, p Preview) error {
	if p.Capabilities == "" {
		p.Capabilities = "deploy"
	} else {
		p.Capabilities = NormalizePreviewCapabilities(SplitPreviewCapabilities(p.Capabilities))
	}
	_, err := t.exec(ctx, `INSERT INTO previews (`+previewColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.ProjectID, p.SourceEnvironmentID, p.EnvironmentID, p.EnvironmentName,
		p.RepositoryID, p.BaseRepositoryID, p.HeadRepositoryID,
		int64(p.PullRequest), p.PullRequestTitle, p.PullRequestAuthor, p.PullRequestURL,
		p.Branch, p.Commit, p.HeadCommit, p.HeadPushedBy,
		int64(p.Generation), p.State, p.Capabilities, encodeStringSlice(p.URLs),
		p.WaitingReason, p.WaitingReasonCode, p.CloseReason, p.ChangeID,
		p.CheckRunID, p.CheckRunURL, p.CommentID, p.CommentURL, encodeStringSlice(p.ChangedFiles),
		millis(p.CreatedAt), nullMillis(p.DeployedAt), nullMillis(p.ExpiresAt), nullMillis(p.ClosedAt), nullMillis(p.GithubClosedAt), nullMillis(p.GithubUpdatedAt), nullMillis(p.SlotReservedAt), boolInt(p.SharedStripOwed), p.StripChangeID,
	)
	if err != nil {
		return fmt.Errorf("can't record preview %s: %w", p.ID, err)
	}
	return nil
}

// LockPreviewProject serializes preview slot reservation per project across
// concurrent transactions (no-op on SQLite, which already serializes writers;
// transaction-scoped advisory lock on Postgres).
func (t *Tx) LockPreviewProject(ctx context.Context, projectID string) error {
	if t.dialect.backend != Postgres {
		return nil
	}
	_, err := t.exec(ctx, `SELECT pg_advisory_xact_lock(hashtext(CAST(? AS text)))`, "preview_limit:"+projectID)
	if err != nil {
		return fmt.Errorf("can't lock preview slots for project %s: %w", projectID, err)
	}
	return nil
}

// CreatePreviewWithLimit atomically checks the project's active preview count
// against maxPreviews inside the write transaction before inserting p (ADR 0139).
// Returns ErrPreviewLimitReached (and inserts nothing) when count >= maxPreviews.
func (t *Tx) CreatePreviewWithLimit(ctx context.Context, p Preview, maxPreviews int) (int, error) {
	if err := t.LockPreviewProject(ctx, p.ProjectID); err != nil {
		return 0, err
	}
	active, err := t.CountActivePreviews(ctx, p.ProjectID)
	if err != nil {
		return 0, err
	}
	if maxPreviews > 0 && active >= maxPreviews {
		return active, ErrPreviewLimitReached
	}
	if err := t.CreatePreview(ctx, p); err != nil {
		return active, err
	}
	return active + 1, nil
}

// UpdatePreview updates mutable lifecycle fields of a preview generation row.
func (t *Tx) UpdatePreview(ctx context.Context, p Preview) error {
	_, err := t.exec(ctx, `UPDATE previews SET
		base_repository_id = ?, head_repository_id = ?, pull_request_title = ?, pull_request_author = ?, pull_request_url = ?,
		branch = ?, commit_sha = ?, head_commit = ?, head_pushed_by = ?, state = ?, capabilities = ?, urls = ?,
		waiting_reason = ?, waiting_reason_code = ?, close_reason = ?, change_id = ?,
		check_run_id = ?, check_run_url = ?, comment_id = ?, comment_url = ?, changed_files = ?,
		deployed_at = ?, expires_at = ?, closed_at = ?, github_closed_at = ?, github_updated_at = ?, slot_reserved_at = ?, shared_strip_owed = ?, strip_change_id = ?
		WHERE id = ?`,
		p.BaseRepositoryID, p.HeadRepositoryID, p.PullRequestTitle, p.PullRequestAuthor, p.PullRequestURL,
		p.Branch, p.Commit, p.HeadCommit, p.HeadPushedBy, p.State, p.Capabilities, encodeStringSlice(p.URLs),
		p.WaitingReason, p.WaitingReasonCode, p.CloseReason, p.ChangeID,
		p.CheckRunID, p.CheckRunURL, p.CommentID, p.CommentURL, encodeStringSlice(p.ChangedFiles),
		nullMillis(p.DeployedAt), nullMillis(p.ExpiresAt), nullMillis(p.ClosedAt), nullMillis(p.GithubClosedAt), nullMillis(p.GithubUpdatedAt), nullMillis(p.SlotReservedAt), boolInt(p.SharedStripOwed), p.StripChangeID,
		p.ID,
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
	res, err := t.exec(ctx, `UPDATE previews SET
		base_repository_id = ?, head_repository_id = ?, pull_request_title = ?, pull_request_author = ?, pull_request_url = ?,
		branch = ?, commit_sha = ?, head_commit = ?, head_pushed_by = ?, state = ?, capabilities = ?, urls = ?,
		waiting_reason = ?, waiting_reason_code = ?, close_reason = ?, change_id = ?,
		check_run_id = ?, check_run_url = ?, comment_id = ?, comment_url = ?, changed_files = ?,
		deployed_at = ?, expires_at = ?, closed_at = ?, github_closed_at = ?, github_updated_at = ?, slot_reserved_at = ?, shared_strip_owed = ?, strip_change_id = ?
		WHERE id = ? AND state = ? AND change_id = ?`,
		p.BaseRepositoryID, p.HeadRepositoryID, p.PullRequestTitle, p.PullRequestAuthor, p.PullRequestURL,
		p.Branch, p.Commit, p.HeadCommit, p.HeadPushedBy, p.State, p.Capabilities, encodeStringSlice(p.URLs),
		p.WaitingReason, p.WaitingReasonCode, p.CloseReason, p.ChangeID,
		p.CheckRunID, p.CheckRunURL, p.CommentID, p.CommentURL, encodeStringSlice(p.ChangedFiles),
		nullMillis(p.DeployedAt), nullMillis(p.ExpiresAt), nullMillis(p.ClosedAt), nullMillis(p.GithubClosedAt), nullMillis(p.GithubUpdatedAt), nullMillis(p.SlotReservedAt), boolInt(p.SharedStripOwed), p.StripChangeID,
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

// UpdatePreviewCheckRun updates the GitHub check run ID and URL on a preview row.
func (t *Tx) UpdatePreviewCheckRun(ctx context.Context, previewID string, checkRunID int64, checkRunURL string) error {
	_, err := t.exec(ctx, `UPDATE previews SET check_run_id = ?, check_run_url = ? WHERE id = ?`, checkRunID, checkRunURL, previewID)
	if err != nil {
		return fmt.Errorf("can't update check run on preview %s: %w", previewID, err)
	}
	return nil
}

// UpdatePreviewComment updates the GitHub pull request comment ID and URL on a preview row.
func (t *Tx) UpdatePreviewComment(ctx context.Context, previewID string, commentID int64, commentURL string) error {
	_, err := t.exec(ctx, `UPDATE previews SET comment_id = ?, comment_url = ? WHERE id = ?`, commentID, commentURL, previewID)
	if err != nil {
		return fmt.Errorf("can't update comment on preview %s: %w", previewID, err)
	}
	return nil
}

// ListStaleReservedPreviews returns previews stuck in deploying with a reserved
// slot (commit_sha != ”) and no change_id whose reservation predates cutoff
// (deferred item 3: slot leak recovery).
func (t *Tx) ListStaleReservedPreviews(ctx context.Context, cutoff time.Time) ([]Preview, error) {
	rows, err := t.query(ctx, `SELECT `+previewColumns+` FROM previews WHERE state = 'deploying' AND change_id = '' AND commit_sha != '' AND COALESCE(slot_reserved_at, created_at) <= ? ORDER BY created_at ASC, id ASC`, millis(cutoff))
	if err != nil {
		return nil, fmt.Errorf("can't list stale reserved previews: %w", err)
	}
	defer rows.Close()
	var out []Preview
	for rows.Next() {
		p, err := scanPreview(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read stale reserved preview: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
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

// LatestPreviewForPR returns the highest-generation preview row (active or
// tombstone) for (sourceEnvironmentID, pullRequest), or ErrNotFound.
func (t *Tx) LatestPreviewForPR(ctx context.Context, sourceEnvironmentID string, pullRequest uint32) (Preview, error) {
	p, err := scanPreview(t.queryRow(ctx, `SELECT `+previewColumns+` FROM previews WHERE source_environment_id = ? AND pull_request = ? ORDER BY generation DESC, created_at DESC LIMIT 1`, sourceEnvironmentID, int64(pullRequest)))
	if errors.Is(err, sql.ErrNoRows) {
		return Preview{}, fmt.Errorf("preview for PR #%d: %w", pullRequest, ErrNotFound)
	}
	if err != nil {
		return Preview{}, fmt.Errorf("can't read latest preview for PR #%d: %w", pullRequest, err)
	}
	return p, nil
}

// ListOpenPreviewsForPR returns every non-closed preview generation for
// (sourceEnvironmentID, pullRequest), newest generation first.
func (t *Tx) ListOpenPreviewsForPR(ctx context.Context, sourceEnvironmentID string, pullRequest uint32) ([]Preview, error) {
	rows, err := t.query(ctx, `SELECT `+previewColumns+` FROM previews WHERE source_environment_id = ? AND pull_request = ? AND state NOT IN ('closed', 'expired') ORDER BY generation DESC, created_at DESC`, sourceEnvironmentID, int64(pullRequest))
	if err != nil {
		return nil, fmt.Errorf("can't list open previews for PR #%d: %w", pullRequest, err)
	}
	defer rows.Close()
	var out []Preview
	for rows.Next() {
		p, err := scanPreview(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read open preview: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListWaitingPreviewsByReason returns non-closed waiting previews in projectID
// matching reasonCode, oldest first, for slot promotion (ADR 0139, section 5).
func (t *Tx) ListWaitingPreviewsByReason(ctx context.Context, projectID, reasonCode string) ([]Preview, error) {
	rows, err := t.query(ctx, `SELECT `+previewColumns+` FROM previews WHERE project_id = ? AND state = 'waiting' AND waiting_reason_code = ? ORDER BY created_at ASC, id ASC`, projectID, reasonCode)
	if err != nil {
		return nil, fmt.Errorf("can't list waiting previews for %s: %w", projectID, err)
	}
	defer rows.Close()
	var out []Preview
	for rows.Next() {
		p, err := scanPreview(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read waiting preview: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPreviewsPendingRevocation includes legacy teardown failures and
// individual credentials left over after a strip, even on a live preview.
func (t *Tx) ListPreviewsPendingRevocation(ctx context.Context) ([]Preview, error) {
	rows, err := t.query(ctx, `SELECT `+previewColumns+` FROM previews
		WHERE waiting_reason_code = 'credential_revoke_failed' OR EXISTS (
			SELECT 1 FROM preview_resources r WHERE r.environment_id = previews.environment_id
			AND r.generation = previews.generation AND r.revoke_pending = 1
		) ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("can't list previews awaiting credential revocation: %w", err)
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
// Previews waiting for initial approval before any environment/change is planned
// (commit_sha == ” and change_id == ”) do not occupy a running preview slot.
func (t *Tx) CountActivePreviews(ctx context.Context, projectID string) (int, error) {
	var n int
	if err := t.queryRow(ctx, `SELECT COUNT(*) FROM previews WHERE project_id = ? AND state NOT IN ('closed', 'expired') AND (commit_sha != '' OR change_id != '')`, projectID).Scan(&n); err != nil {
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
	q := `INSERT INTO preview_resources (resource_id, environment_id, generation, change_id, storage_identity, credential_ref, kind, name, connection_name, generated_password, revoke_pending) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (resource_id) DO NOTHING`
	if _, err := t.exec(ctx, q, r.ResourceID, r.EnvironmentID, int64(r.Generation), r.ChangeID, r.StorageIdentity, r.CredentialRef, r.Kind, r.Name, r.ConnectionName, boolInt(r.GeneratedPassword), boolInt(r.RevokePending)); err != nil {
		return fmt.Errorf("can't record preview resource provenance for %s: %w", r.ResourceID, err)
	}
	return nil
}

// ListPreviewResources returns every engine-written provenance row for an environment and generation.
func (t *Tx) ListPreviewResources(ctx context.Context, environmentID string, generation uint32) ([]PreviewResource, error) {
	rows, err := t.query(ctx, `SELECT resource_id, environment_id, generation, change_id, storage_identity, credential_ref, kind, name, connection_name, generated_password, revoke_pending FROM preview_resources WHERE environment_id = ? AND generation = ? ORDER BY resource_id`, environmentID, int64(generation))
	if err != nil {
		return nil, fmt.Errorf("can't list preview resources for %s generation %d: %w", environmentID, generation, err)
	}
	defer rows.Close()
	var out []PreviewResource
	for rows.Next() {
		var r PreviewResource
		var gen int64
		if err := rows.Scan(&r.ResourceID, &r.EnvironmentID, &gen, &r.ChangeID, &r.StorageIdentity, &r.CredentialRef, &r.Kind, &r.Name, &r.ConnectionName, &r.GeneratedPassword, &r.RevokePending); err != nil {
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
	err := t.queryRow(ctx, `SELECT resource_id, environment_id, generation, change_id, storage_identity, credential_ref, kind, name, connection_name, generated_password, revoke_pending FROM preview_resources WHERE resource_id = ?`, resourceID).
		Scan(&r.ResourceID, &r.EnvironmentID, &gen, &r.ChangeID, &r.StorageIdentity, &r.CredentialRef, &r.Kind, &r.Name, &r.ConnectionName, &r.GeneratedPassword, &r.RevokePending)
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

// --- Durable PR reconciliation queue (preview_reconcile) ---

const previewReconcileColumns = `id, app_id, installation_id, repository_id, repository_full_name, pull_request, why, sender_id, sender_login, sender_commit, attempts, next_attempt_at, last_error, created_at, updated_at`

func scanPreviewReconcile(row interface{ Scan(...any) error }) (PreviewReconcile, error) {
	var r PreviewReconcile
	var pr, nextAt, createdAt, updatedAt int64
	err := row.Scan(
		&r.ID, &r.AppID, &r.InstallationID, &r.RepositoryID, &r.RepositoryFullName,
		&pr, &r.Why, &r.SenderID, &r.SenderLogin, &r.SenderCommit, &r.Attempts,
		&nextAt, &r.LastError, &createdAt, &updatedAt,
	)
	if err != nil {
		return PreviewReconcile{}, err
	}
	if pr > 0 {
		r.PullRequest = uint32(pr)
	}
	r.NextAttemptAt = fromMillis(nextAt)
	r.CreatedAt = fromMillis(createdAt)
	r.UpdatedAt = fromMillis(updatedAt)
	return r, nil
}

// UpsertPreviewReconcile records or updates a durable pending PR reconciliation
// hint in the same transaction as the delivery (ADR 0139, section 1).
// Signed commit-introducing deliveries (sender_id > 0 and sender_commit != ”)
// bind sender_id to that exact commit; polling or non-commit events never
// fabricate or widen sender_id.
func (t *Tx) UpsertPreviewReconcile(ctx context.Context, r PreviewReconcile) error {
	nowMs := millis(r.UpdatedAt)
	if r.UpdatedAt.IsZero() {
		nowMs = millis(r.CreatedAt)
	}
	nextMs := millis(r.NextAttemptAt)
	if r.NextAttemptAt.IsZero() {
		nextMs = nowMs
	}
	_, err := t.exec(ctx, `INSERT INTO preview_reconcile (`+previewReconcileColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repository_id, pull_request) DO UPDATE SET
			app_id = CASE WHEN excluded.app_id != '' THEN excluded.app_id ELSE preview_reconcile.app_id END,
			installation_id = CASE WHEN excluded.installation_id > 0 THEN excluded.installation_id ELSE preview_reconcile.installation_id END,
			repository_full_name = CASE WHEN excluded.repository_full_name != '' THEN excluded.repository_full_name ELSE preview_reconcile.repository_full_name END,
			why = CASE
				WHEN excluded.sender_id > 0 AND excluded.sender_commit != '' THEN excluded.why
				WHEN excluded.why IN ('opened', 'synchronize', 'reopened') THEN excluded.why
				WHEN preview_reconcile.sender_id > 0 AND preview_reconcile.sender_commit != '' AND preview_reconcile.why IN ('opened', 'synchronize') THEN preview_reconcile.why
				ELSE excluded.why
			END,
			sender_id = CASE
				WHEN excluded.sender_id > 0 AND excluded.sender_commit != '' THEN excluded.sender_id
				WHEN excluded.why IN ('opened', 'synchronize', 'reopened') THEN 0
				ELSE preview_reconcile.sender_id
			END,
			sender_login = CASE WHEN excluded.sender_login != '' THEN excluded.sender_login ELSE preview_reconcile.sender_login END,
			sender_commit = CASE
				WHEN excluded.sender_id > 0 AND excluded.sender_commit != '' THEN excluded.sender_commit
				WHEN excluded.why IN ('opened', 'synchronize', 'reopened') THEN ''
				ELSE preview_reconcile.sender_commit
			END,
			next_attempt_at = excluded.next_attempt_at,
			updated_at = excluded.updated_at`,
		r.ID, r.AppID, r.InstallationID, r.RepositoryID, r.RepositoryFullName,
		int64(r.PullRequest), r.Why, r.SenderID, r.SenderLogin, r.SenderCommit, r.Attempts,
		nextMs, r.LastError, millis(r.CreatedAt), nowMs,
	)
	if err != nil {
		return fmt.Errorf("can't record preview reconcile for repo %d PR #%d: %w", r.RepositoryID, r.PullRequest, err)
	}
	return nil
}

// ListDuePreviewReconciles returns up to limit due reconciliation rows ordered by next_attempt_at.
func (t *Tx) ListDuePreviewReconciles(ctx context.Context, now time.Time, limit int) ([]PreviewReconcile, error) {
	if limit <= 0 {
		limit = 32
	}
	rows, err := t.query(ctx, `SELECT `+previewReconcileColumns+` FROM preview_reconcile WHERE next_attempt_at <= ? ORDER BY next_attempt_at ASC, id ASC LIMIT ?`, millis(now), limit)
	if err != nil {
		return nil, fmt.Errorf("can't list due preview reconciles: %w", err)
	}
	defer rows.Close()
	var out []PreviewReconcile
	for rows.Next() {
		r, err := scanPreviewReconcile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// NextPreviewReconcileDue returns the earliest next_attempt_at among pending rows.
func (t *Tx) NextPreviewReconcileDue(ctx context.Context) (time.Time, bool, error) {
	var next sql.NullInt64
	if err := t.queryRow(ctx, `SELECT MIN(next_attempt_at) FROM preview_reconcile`).Scan(&next); err != nil {
		return time.Time{}, false, fmt.Errorf("can't read next preview reconcile time: %w", err)
	}
	if !next.Valid {
		return time.Time{}, false, nil
	}
	return fromMillis(next.Int64), true, nil
}

// DeletePreviewReconcileIfUnchanged deletes a reconcile row only if updated_at
// still matches wantUpdatedAt so a newer hint arriving mid-reconciliation is kept.
func (t *Tx) DeletePreviewReconcileIfUnchanged(ctx context.Context, repoID int64, pr uint32, wantUpdatedAt time.Time) error {
	_, err := t.exec(ctx, `DELETE FROM preview_reconcile WHERE repository_id = ? AND pull_request = ? AND updated_at = ?`, repoID, int64(pr), millis(wantUpdatedAt))
	if err != nil {
		return fmt.Errorf("can't delete preview reconcile for repo %d PR #%d: %w", repoID, pr, err)
	}
	return nil
}

// RetryPreviewReconcile bumps attempts and schedules the next retry with backoff.
func (t *Tx) RetryPreviewReconcile(ctx context.Context, repoID int64, pr uint32, lastErr string, nextAt, now time.Time) error {
	_, err := t.exec(ctx, `UPDATE preview_reconcile SET attempts = attempts + 1, last_error = ?, next_attempt_at = ?, updated_at = ? WHERE repository_id = ? AND pull_request = ?`,
		lastErr, millis(nextAt), millis(now), repoID, int64(pr))
	if err != nil {
		return fmt.Errorf("can't schedule retry for preview reconcile repo %d PR #%d: %w", repoID, pr, err)
	}
	return nil
}

// --- Commit-bound preview authorizations (preview_authorizations) ---

const previewAuthColumns = `id, preview_id, project_id, source_environment_id, base_repository_id, head_repository_id, pull_request, generation, commit_sha, policy_revision, capabilities, authorizer_user_id, authorizer_actor, fork_passkey_verified, github_closed_at, github_updated_at, created_at, revoked_at, revoked_by`

func scanPreviewAuth(row interface{ Scan(...any) error }) (PreviewAuthorization, error) {
	var a PreviewAuthorization
	var pr, gen, polRev, forkVerified, createdAt int64
	var ghClosed, ghUpdated, revokedAt sql.NullInt64
	err := row.Scan(
		&a.ID, &a.PreviewID, &a.ProjectID, &a.SourceEnvironmentID,
		&a.BaseRepositoryID, &a.HeadRepositoryID, &pr, &gen,
		&a.Commit, &polRev, &a.Capabilities,
		&a.AuthorizerUserID, &a.AuthorizerActor, &forkVerified,
		&ghClosed, &ghUpdated, &createdAt, &revokedAt, &a.RevokedBy,
	)
	if err != nil {
		return PreviewAuthorization{}, err
	}
	if pr > 0 {
		a.PullRequest = uint32(pr)
	}
	if gen > 0 {
		a.Generation = uint32(gen)
	}
	a.PolicyRevision = int(polRev)
	a.ForkPasskeyVerified = forkVerified != 0
	a.GithubClosedAt = timePtr(ghClosed)
	a.GithubUpdatedAt = timePtr(ghUpdated)
	a.CreatedAt = fromMillis(createdAt)
	a.RevokedAt = timePtr(revokedAt)
	return a, nil
}

// CreatePreviewAuthorization persists a commit-bound preview authorization.
func (t *Tx) CreatePreviewAuthorization(ctx context.Context, a PreviewAuthorization) error {
	a.Capabilities = NormalizePreviewCapabilities(SplitPreviewCapabilities(a.Capabilities))
	forkInt := 0
	if a.ForkPasskeyVerified {
		forkInt = 1
	}
	_, err := t.exec(ctx, `INSERT INTO preview_authorizations (`+previewAuthColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.PreviewID, a.ProjectID, a.SourceEnvironmentID,
		a.BaseRepositoryID, a.HeadRepositoryID, int64(a.PullRequest), int64(a.Generation),
		a.Commit, int64(a.PolicyRevision), a.Capabilities,
		a.AuthorizerUserID, a.AuthorizerActor, forkInt,
		nullMillis(a.GithubClosedAt), nullMillis(a.GithubUpdatedAt),
		millis(a.CreatedAt), nullMillis(a.RevokedAt), a.RevokedBy,
	)
	if err != nil {
		return fmt.Errorf("can't record preview authorization %s: %w", a.ID, err)
	}
	return nil
}

// GetPreviewAuthorization returns one authorization by ID, or ErrNotFound.
func (t *Tx) GetPreviewAuthorization(ctx context.Context, id string) (PreviewAuthorization, error) {
	a, err := scanPreviewAuth(t.queryRow(ctx, `SELECT `+previewAuthColumns+` FROM preview_authorizations WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PreviewAuthorization{}, fmt.Errorf("preview authorization %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return PreviewAuthorization{}, fmt.Errorf("can't read preview authorization %s: %w", id, err)
	}
	return a, nil
}

// LatestPreviewAuthorization returns the newest authorization (active or revoked)
// for (previewID, generation, commit), or ErrNotFound. If commit is empty, returns
// the newest authorization for (previewID, generation).
func (t *Tx) LatestPreviewAuthorization(ctx context.Context, previewID string, generation uint32, commit string) (PreviewAuthorization, error) {
	var row interface{ Scan(...any) error }
	if commit != "" {
		row = t.queryRow(ctx, `SELECT `+previewAuthColumns+` FROM preview_authorizations WHERE preview_id = ? AND generation = ? AND commit_sha = ? ORDER BY created_at DESC, id DESC LIMIT 1`, previewID, int64(generation), commit)
	} else {
		row = t.queryRow(ctx, `SELECT `+previewAuthColumns+` FROM preview_authorizations WHERE preview_id = ? AND generation = ? ORDER BY created_at DESC, id DESC LIMIT 1`, previewID, int64(generation))
	}
	a, err := scanPreviewAuth(row)
	if errors.Is(err, sql.ErrNoRows) {
		return PreviewAuthorization{}, ErrNotFound
	}
	if err != nil {
		return PreviewAuthorization{}, fmt.Errorf("can't read preview authorization: %w", err)
	}
	return a, nil
}

// RevokePreviewAuthorizations marks all active authorizations for (previewID,
// generation, commit) revoked. When commit is empty, revokes all active
// authorizations for that generation. Returns how many rows were revoked.
func (t *Tx) RevokePreviewAuthorizations(ctx context.Context, previewID string, generation uint32, commit, revokedBy string, at time.Time) (int64, error) {
	var (
		res sql.Result
		err error
	)
	if commit != "" {
		res, err = t.exec(ctx, `UPDATE preview_authorizations SET revoked_at = ?, revoked_by = ? WHERE preview_id = ? AND generation = ? AND commit_sha = ? AND revoked_at IS NULL`,
			millis(at), revokedBy, previewID, int64(generation), commit)
	} else {
		res, err = t.exec(ctx, `UPDATE preview_authorizations SET revoked_at = ?, revoked_by = ? WHERE preview_id = ? AND generation = ? AND revoked_at IS NULL`,
			millis(at), revokedBy, previewID, int64(generation))
	}
	if err != nil {
		return 0, fmt.Errorf("can't revoke preview authorization: %w", err)
	}
	return res.RowsAffected()
}

// PreviewPlacement ties a generation to the server actually running it. A
// policy can move to another server before its old previews close.
type PreviewPlacement struct {
	Server, Project, Environment, Source string
}

// PreviewPlacements includes every open generation with placed services.
// Keep the preceding live revision while its replacement is pending or failed.
func (t *Tx) PreviewPlacements(ctx context.Context) ([]PreviewPlacement, error) {
	rows, err := t.query(ctx, `SELECT DISTINCT d.server_id,p.project_id,p.environment_id,p.source_environment_id
 FROM previews p JOIN resources r ON r.scope=p.environment_id AND r.kind='service'
 JOIN deployments d ON d.resource_id=r.id
 JOIN revisions v ON v.resource_id=r.id AND v.number=d.revision AND v.spec IS NOT NULL
 WHERE p.state NOT IN (?,?) AND (d.state IN (?,?) OR (d.state=? AND d.revision=r.revision))
 ORDER BY d.server_id,p.project_id,p.environment_id`, PreviewClosed, PreviewExpired, DeploymentLive, DeploymentPending, DeploymentFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PreviewPlacement
	for rows.Next() {
		var p PreviewPlacement
		if err := rows.Scan(&p.Server, &p.Project, &p.Environment, &p.Source); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
