// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/github"
	"github.com/dockwell/dockwell/internal/control/gitproviders"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	reconcilePollEvery   = 15 * time.Second
	reconcileBaseBackoff = 5 * time.Second
	reconcileMaxBackoff  = 5 * time.Minute
	defaultSlotGrace     = 2 * time.Minute
)

// WakeReconcile nudges the durable preview reconciliation worker immediately
// after a pull_request webhook delivery or periodic check enqueues work.
func (h *Handler) WakeReconcile() {
	if h == nil || h.wakeReconcile == nil {
		return
	}
	select {
	case h.wakeReconcile <- struct{}{}:
	default:
	}
}

// RunReconciler drains preview_reconcile with exponential backoff until ctx ends.
func (h *Handler) RunReconciler(ctx context.Context) {
	for {
		if err := h.ReconcileOnce(ctx); err != nil && ctx.Err() == nil {
			h.logger.WarnContext(ctx, "preview reconciliation pass failed", slog.String("error", err.Error()))
		}
		wait := h.nextReconcileWait(ctx)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-h.wakeReconcile:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (h *Handler) nextReconcileWait(ctx context.Context) time.Duration {
	wait := reconcilePollEvery
	var (
		next time.Time
		ok   bool
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		next, ok, err = tx.NextPreviewReconcileDue(ctx)
		return err
	}); err == nil && ok {
		d := next.Sub(h.now())
		if d <= 0 {
			return 50 * time.Millisecond
		}
		if d < wait {
			wait = d
		}
	}
	return wait
}

// ReconcileOnce processes every due row in preview_reconcile. A failed GitHub
// read leaves the row in place with backoff so no close or push is ever lost
// (ADR 0139, section 1).
func (h *Handler) ReconcileOnce(ctx context.Context) error {
	if h.db == nil {
		return nil
	}
	if err := h.db.Update(ctx, func(tx *store.Tx) error { return tx.ReleaseStalePreviewSeeds(ctx) }); err != nil {
		return err
	}
	h.releaseStaleSlots(ctx)
	h.reconcileSharedValueStrips(ctx)
	h.retryPendingCredentialRevocations(ctx)
	if h.gh == nil {
		return nil
	}
	var due []store.PreviewReconcile
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		due, err = tx.ListDuePreviewReconciles(ctx, h.now(), 32)
		return err
	}); err != nil {
		return err
	}
	for i := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h.reconcileRow(ctx, due[i])
	}
	return nil
}

// SyncOpenPullRequests handles one repository's complete open PR listing from
// periodic reconciliation (ADR 0139, section 1). A preview whose PR is missing
// from openPRs is NEVER closed from the list alone: it enqueues a per-PR
// confirmation row so reconcileRow reads that PR individually before acting.
func (h *Handler) SyncOpenPullRequests(ctx context.Context, appID string, installationID, repoID int64, fullName string, openPRs []github.PullRequest) error {
	now := h.now()
	openByNum := make(map[uint32]github.PullRequest, len(openPRs))
	for i := range openPRs {
		openByNum[openPRs[i].Number] = openPRs[i]
	}

	var toQueue []store.PreviewReconcile
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		// 1. Every active PR preview on this repository whose PR is missing from
		// the open listing gets a per-PR confirmation row (never closed directly).
		active, err := tx.ListPreviews(ctx, store.PreviewFilter{IncludeClosed: false})
		if err != nil {
			return err
		}
		queuedPR := map[uint32]bool{}
		for i := range active {
			p := &active[i]
			if p.PullRequest == 0 || p.BaseRepositoryID != repoID {
				continue
			}
			if _, stillOpen := openByNum[p.PullRequest]; !stillOpen {
				if !queuedPR[p.PullRequest] {
					queuedPR[p.PullRequest] = true
					toQueue = append(toQueue, store.PreviewReconcile{
						ID:                 id.New(id.PreviewReconcile),
						AppID:              appID,
						InstallationID:     installationID,
						RepositoryID:       repoID,
						RepositoryFullName: fullName,
						PullRequest:        p.PullRequest,
						Why:                "periodic_missing",
						NextAttemptAt:      now,
						CreatedAt:          now,
						UpdatedAt:          now,
					})
				}
			}
		}

		// 2. Check open PRs against enabled policies for this repository so any
		// missed opened/synchronize/reopen event is reconciled.
		envs, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
		if err != nil {
			return err
		}
		for i := range envs {
			if envs[i].Spec == nil {
				continue
			}
			var spec resourcev1.Environment
			if proto.Unmarshal(envs[i].Spec, &spec) != nil {
				continue
			}
			pol := spec.GetPreviews()
			if pol == nil || !pol.GetEnabled() || pol.GetRepositoryId() != repoID {
				continue
			}
			for j := range openPRs {
				pr := &openPRs[j]
				if queuedPR[pr.Number] {
					continue
				}
				latest, lerr := tx.LatestPreviewForPR(ctx, envs[i].ID, pr.Number)
				needs := false
				switch {
				case errors.Is(lerr, store.ErrNotFound):
					needs = prMatchesPolicy(pol, pr)
				case lerr == nil:
					if store.PreviewIsClosed(latest.State) {
						// Only queue if head moved past tombstone or PR was reopened on GitHub.
						if pr.Head.SHA != "" && pr.Head.SHA != latest.HeadCommit && pr.Head.SHA != latest.Commit && prMatchesPolicy(pol, pr) {
							needs = true
						}
					} else {
						if pr.Head.SHA != latest.HeadCommit ||
							pr.Title != latest.PullRequestTitle ||
							(pr.ClosedAt != nil && pr.ClosedAt.After(latest.CreatedAt)) ||
							!prMatchesPolicy(pol, pr) {
							needs = true
						}
					}
				}
				if needs {
					queuedPR[pr.Number] = true
					toQueue = append(toQueue, store.PreviewReconcile{
						ID:                 id.New(id.PreviewReconcile),
						AppID:              appID,
						InstallationID:     installationID,
						RepositoryID:       repoID,
						RepositoryFullName: fullName,
						PullRequest:        pr.Number,
						Why:                "periodic",
						NextAttemptAt:      now,
						CreatedAt:          now,
						UpdatedAt:          now,
					})
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if len(toQueue) > 0 {
		if err := h.db.Update(ctx, func(tx *store.Tx) error {
			for i := range toQueue {
				if err := tx.UpsertPreviewReconcile(ctx, toQueue[i]); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		h.WakeReconcile()
	}
	return nil
}

type policyTarget struct {
	projectID   string
	sourceEnvID string
	sourceName  string
	policy      *resourcev1.PreviewPolicy
}

func (h *Handler) reconcileRow(ctx context.Context, row store.PreviewReconcile) {
	// Find every source environment with a policy for row.RepositoryID or an
	// active preview for (row.RepositoryID, row.PullRequest).
	var targets []policyTarget
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		seenEnv := map[string]bool{}
		envs, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
		if err != nil {
			return err
		}
		for i := range envs {
			if envs[i].Spec == nil {
				continue
			}
			var spec resourcev1.Environment
			if proto.Unmarshal(envs[i].Spec, &spec) != nil {
				continue
			}
			pol := spec.GetPreviews()
			if pol != nil && pol.GetEnabled() && pol.GetRepositoryId() == row.RepositoryID {
				seenEnv[envs[i].ID] = true
				targets = append(targets, policyTarget{
					projectID:   envs[i].Scope,
					sourceEnvID: envs[i].ID,
					sourceName:  envs[i].Name,
					policy:      pol,
				})
			}
		}
		// Also include any active preview for this PR even if rules were disabled
		// so a PR close still tears down existing previews.
		active, err := tx.ListPreviews(ctx, store.PreviewFilter{IncludeClosed: false})
		if err != nil {
			return err
		}
		for i := range active {
			p := &active[i]
			if p.PullRequest == row.PullRequest && p.BaseRepositoryID == row.RepositoryID && !seenEnv[p.SourceEnvironmentID] {
				seenEnv[p.SourceEnvironmentID] = true
				targets = append(targets, policyTarget{
					projectID:   p.ProjectID,
					sourceEnvID: p.SourceEnvironmentID,
					sourceName:  p.EnvironmentName,
				})
			}
		}
		return nil
	}); err != nil {
		h.retryReconcile(ctx, row, err)
		return
	}

	if len(targets) == 0 {
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.DeletePreviewReconcileIfUnchanged(ctx, row.RepositoryID, row.PullRequest, row.UpdatedAt)
		})
		return
	}

	var transientErr error
	for _, tgt := range targets {
		resolved, hasPRPerm, err := h.gh.ResolvePreviewRepo(ctx, tgt.projectID, row.RepositoryID, row.InstallationID)
		if err != nil {
			transientErr = err
			continue
		}
		if resolved == nil || !hasPRPerm {
			// Installation removed, doesn't list repo by numeric ID, doesn't reach
			// the policy's project, or lacks pull_requests: read -> change nothing.
			continue
		}
		if err := h.reconcileTarget(ctx, row, tgt, resolved); err != nil {
			transientErr = err
		}
	}

	if transientErr != nil {
		h.retryReconcile(ctx, row, transientErr)
		return
	}
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		return tx.DeletePreviewReconcileIfUnchanged(ctx, row.RepositoryID, row.PullRequest, row.UpdatedAt)
	})
}

func (h *Handler) retryReconcile(ctx context.Context, row store.PreviewReconcile, cause error) {
	now := h.now()
	shift := min(row.Attempts, 10)
	delay := reconcileBaseBackoff << shift
	if delay > reconcileMaxBackoff {
		delay = reconcileMaxBackoff
	}
	nextAt := now.Add(delay)
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		return tx.RetryPreviewReconcile(ctx, row.RepositoryID, row.PullRequest, cause.Error(), nextAt, now)
	})
}

func (h *Handler) reconcileTarget(ctx context.Context, row store.PreviewReconcile, tgt policyTarget, resolved *gitproviders.PreviewRepoTarget) error {
	// Perform GitHub network reads outside the lane lock so a slow GitHub call
	// never blocks a person closing a preview; acquire the lane lock before
	// inspecting or mutating local preview state (ADR 0139, section 1).
	pr, _, err := resolved.App.GetPullRequest(ctx, resolved.InstallationID, resolved.RepositoryID, resolved.FullName, row.PullRequest)
	if err != nil {
		var ge *github.Error
		if errors.As(err, &ge) && ge.NotFound() {
			// ADR 0139 section 1: only a 404 while the SAME installation still reads
			// the repository closes an active preview.
			readable, _, rerr := resolved.App.CheckRepositoryReadable(ctx, resolved.InstallationID, resolved.RepositoryID, resolved.FullName)
			if rerr != nil {
				return rerr // transient: retry later, change nothing
			}
			if !readable {
				return nil // installation lost access: change nothing
			}
			unlock := h.lockLane(previewLaneKey(tgt.sourceEnvID, row.PullRequest, ""))
			defer unlock()
			h.closeActivePRPreview(ctx, tgt.sourceEnvID, row.PullRequest, "closed", nil)
			return nil
		}
		if errors.As(err, &ge) && (ge.Status == 403 || ge.Status == 401) {
			// Permission error changes nothing; drop without closing previews.
			return nil
		}
		// Transient error (5xx, 429, network/timeout): keep row for retry with backoff.
		return err
	}

	// Sanity check base repository numeric ID matches the policy's repository ID.
	if pr.Base.Repo.ID != 0 && pr.Base.Repo.ID != resolved.RepositoryID {
		return nil
	}

	if pr.State == "closed" {
		reason := "closed"
		if pr.Merged {
			reason = "merged"
		}
		unlock := h.lockLane(previewLaneKey(tgt.sourceEnvID, pr.Number, ""))
		defer unlock()
		h.closeActivePRPreview(ctx, tgt.sourceEnvID, pr.Number, reason, pr.ClosedAt)
		return nil
	}

	// Pull request is open on GitHub.
	if tgt.policy == nil || !tgt.policy.GetEnabled() {
		return nil
	}

	selected := prMatchesPolicy(tgt.policy, pr)
	var files []string
	if selected {
		files, _, _ = resolved.App.ListPullRequestFiles(ctx, resolved.InstallationID, resolved.RepositoryID, resolved.FullName, pr.Number)
	}

	unlock := h.lockLane(previewLaneKey(tgt.sourceEnvID, pr.Number, ""))
	defer unlock()

	var (
		latest    store.Preview
		hasLatest bool
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var lerr error
		latest, lerr = tx.LatestPreviewForPR(ctx, tgt.sourceEnvID, pr.Number)
		if errors.Is(lerr, store.ErrNotFound) {
			return nil
		}
		if lerr != nil {
			return lerr
		}
		hasLatest = true
		return nil
	}); err != nil {
		return err
	}

	if hasLatest {
		latest = h.syncState(ctx, latest)
	}

	if !selected {
		// If the rules ask for a label and an active preview lost the label, close it.
		if hasLatest && !store.PreviewIsClosed(latest.State) && tgt.policy.GetSelection() == resourcev1.PreviewSelection_PREVIEW_SELECTION_LABEL {
			h.closeActivePRPreview(ctx, tgt.sourceEnvID, pr.Number, "unlabeled", nil)
		}
		return nil
	}

	pusher := cmp.Or(row.SenderLogin, pr.User.Login)
	headSHA := strings.ToLower(strings.TrimSpace(pr.Head.SHA))
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}

	if hasLatest && !store.PreviewIsClosed(latest.State) {
		// If a close/teardown is already underway or blocked on a person, never
		// overwrite it back to waiting or deploying.
		if latest.State == store.PreviewClosing || latest.State == store.PreviewTeardownBlocked {
			return nil
		}
		// Check for a seen reopen (reopened webhook arriving while old generation is
		// still active) or an unseen close-and-reopen (GitHub's closed_at is later
		// than the GitHub timestamps recorded at generation start/authorization)
		// (ADR 0139, sections 1 & 7).
		if row.Why == "reopened" || h.wasClosedAndReopened(ctx, latest, pr) {
			if !h.teardownAutomatic(ctx, latest, "reopened") {
				return fmt.Errorf("could not start teardown of preview %s before opening reopened generation", latest.EnvironmentName)
			}
			_, err := h.createWaitingPRGeneration(ctx, tgt.projectID, tgt.sourceEnvID, tgt.policy, resolved, pr, files, pusher, sys)
			return err
		}
		// Same generation still open: update PR metadata and check if head moved.
		origState, origChangeID := latest.State, latest.ChangeID
		latest.PullRequestTitle = pr.Title
		latest.PullRequestAuthor = pr.User.Login
		latest.PullRequestURL = pr.HTMLURL
		latest.Branch = pr.Head.Ref
		latest.BaseRepositoryID = resolved.RepositoryID
		latest.HeadRepositoryID = pr.HeadRepositoryID()
		if !pr.UpdatedAt.IsZero() {
			u := pr.UpdatedAt
			latest.GithubUpdatedAt = &u
		}
		if len(files) > 0 {
			latest.ChangedFiles = files
		}
		headChanged := headSHA != "" && !strings.EqualFold(headSHA, latest.HeadCommit)
		if headChanged {
			// Cancel any queued or running build of the commit this head replaces.
			h.cancelPreviewBuilds(ctx, latest)
			latest.HeadCommit = headSHA
			latest.HeadPushedBy = pusher
			code, msg := waitingApprovalWords(pr, headSHA)
			latest.WaitingReasonCode = code
			latest.WaitingReason = msg
		}
		var updated bool
		if err := h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, latest, origState, origChangeID)
			return uerr
		}); err != nil {
			return err
		}
		if updated && headChanged {
			if !h.tryAuthorAuthorize(ctx, row, latest, pr) {
				h.enqueuePreviewCheckRun(ctx, latest, store.CIStatusQueued, latest.WaitingReason)
				h.syncPreviewComment(ctx, latest)
			}
		}
		return nil
	}

	// Latest is a tombstone (closed/expired), or no preview existed yet.
	if hasLatest && store.PreviewIsClosed(latest.State) {
		// Tombstone rule (ADR 0139, section 1): reconciliation NEVER starts a new
		// generation from a tombstone at the same head; only a reopen seen on
		// GitHub, a new head commit, or a person (OpenPreview) does.
		sameHead := strings.EqualFold(headSHA, latest.HeadCommit) || strings.EqualFold(headSHA, latest.Commit)
		reopenedOnGitHub := row.Why == "reopened" ||
			(latest.GithubClosedAt != nil && (pr.ClosedAt == nil || pr.ClosedAt.After(*latest.GithubClosedAt)))
		if sameHead && !reopenedOnGitHub {
			return nil
		}
	}

	created, err := h.createWaitingPRGeneration(ctx, tgt.projectID, tgt.sourceEnvID, tgt.policy, resolved, pr, files, pusher, sys)
	if err != nil {
		return err
	}
	if !h.tryAuthorAuthorize(ctx, row, created, pr) {
		h.syncPreviewComment(ctx, created)
	}
	return nil
}

func (h *Handler) wasClosedAndReopened(ctx context.Context, p store.Preview, pr *github.PullRequest) bool {
	if pr.ClosedAt == nil {
		return false
	}
	// Compare GitHub's closed_at strictly against GitHub timestamps recorded
	// when this generation started or was authorized (never against the control
	// server's local clock) (ADR 0139, section 7).
	if revision.GithubClosedAfter(pr.ClosedAt, p.GithubClosedAt, p.GithubUpdatedAt) {
		return true
	}
	var authAfter bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		a, err := tx.LatestPreviewAuthorization(ctx, p.ID, p.Generation, "")
		if err == nil && revision.GithubClosedAfter(pr.ClosedAt, a.GithubClosedAt, a.GithubUpdatedAt) {
			authAfter = true
		}
		return nil
	})
	return authAfter
}

func (h *Handler) createWaitingPRGeneration(
	ctx context.Context,
	projectID, sourceEnvID string,
	pol *resourcev1.PreviewPolicy,
	resolved *gitproviders.PreviewRepoTarget,
	pr *github.PullRequest,
	files []string,
	pusher string,
	who revision.By,
) (store.Preview, error) {
	nextGen, err := h.nextPRGeneration(ctx, sourceEnvID, pr.Number)
	if err != nil {
		return store.Preview{}, err
	}
	envID := id.New(id.Environment)
	envName := h.computePREnvName(ctx, projectID, resolved.WebURL, pr.Head.Ref, pr.Number, nextGen)
	now := h.now()
	ttlDays := int(pol.GetTtlDays())
	if ttlDays <= 0 {
		ttlDays = revision.DefaultPreviewTTLDays
	}
	expires := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
	headSHA := strings.ToLower(strings.TrimSpace(pr.Head.SHA))
	code, msg := waitingApprovalWords(pr, headSHA)
	var ghUpdated *time.Time
	if !pr.UpdatedAt.IsZero() {
		u := pr.UpdatedAt
		ghUpdated = &u
	}
	var prevCommentID int64
	var prevCommentURL string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		if prev, err := tx.LatestPreviewForPR(ctx, sourceEnvID, pr.Number); err == nil && prev.CommentID > 0 {
			prevCommentID, prevCommentURL = prev.CommentID, prev.CommentURL
		}
		return nil
	})
	rec := store.Preview{
		ID:                  id.New(id.Preview),
		ProjectID:           projectID,
		SourceEnvironmentID: sourceEnvID,
		EnvironmentID:       envID,
		EnvironmentName:     envName,
		RepositoryID:        resolved.WebURL,
		BaseRepositoryID:    resolved.RepositoryID,
		HeadRepositoryID:    pr.HeadRepositoryID(),
		PullRequest:         pr.Number,
		PullRequestTitle:    pr.Title,
		PullRequestAuthor:   pr.User.Login,
		PullRequestURL:      pr.HTMLURL,
		Branch:              pr.Head.Ref,
		Commit:              "",
		HeadCommit:          headSHA,
		HeadPushedBy:        cmp.Or(pusher, pr.User.Login),
		Generation:          nextGen,
		State:               store.PreviewWaiting,
		Capabilities:        "deploy",
		WaitingReason:       msg,
		WaitingReasonCode:   code,
		ChangedFiles:        files,
		CommentID:           prevCommentID,
		CommentURL:          prevCommentURL,
		CreatedAt:           now,
		ExpiresAt:           &expires,
		GithubClosedAt:      pr.ClosedAt,
		GithubUpdatedAt:     ghUpdated,
	}
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreatePreview(ctx, rec); err != nil {
			return err
		}
		return h.recordEvent(ctx, tx, ActionOpened, rec, "pull_request", who)
	}); err != nil {
		return store.Preview{}, err
	}
	h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, msg)
	return rec, nil
}

func (h *Handler) closeActivePRPreview(ctx context.Context, sourceEnvID string, prNumber uint32, reason string, ghClosedAt *time.Time) {
	var open []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		open, err = tx.ListOpenPreviewsForPR(ctx, sourceEnvID, prNumber)
		return err
	}); err != nil {
		return
	}
	for i := range open {
		p := h.syncState(ctx, open[i])
		if store.PreviewIsClosed(p.State) {
			continue
		}
		if ghClosedAt != nil {
			p.GithubClosedAt = ghClosedAt
		}
		h.teardownAutomatic(ctx, p, reason)
	}
}

// teardownAutomatic tears down a preview generation as the system (after close,
// merge, reopen, label removal, or capability change), applying automatically
// only when provenance verification passes with no remaining destructive or
// person-gated steps (ADR 0139, section 2). Returns true only when the
// generation is now closing, closed, expired, or teardown_blocked.
func (h *Handler) teardownAutomatic(ctx context.Context, p store.Preview, reason string) bool {
	if store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing || p.State == store.PreviewTeardownBlocked {
		return true
	}
	origState, origChangeID := p.State, p.ChangeID
	h.cancelPreviewBuilds(ctx, p)
	var envLive bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, p.EnvironmentID)
		envLive = err == nil && r.Spec != nil
		return nil
	})
	now := h.now()
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	if !envLive {
		if p.ChangeID != "" {
			_ = h.engine.Discard(ctx, p.ChangeID, sys)
		}
		p.State = store.PreviewClosed
		if reason == "expired" {
			p.State = store.PreviewExpired
		}
		p.CloseReason = reason
		p.ClosedAt = &now
		p.WaitingReason = ""
		p.WaitingReasonCode = ""
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			if uerr != nil || !updated {
				return uerr
			}
			return h.recordEvent(ctx, tx, ActionClosed, p, reason, sys)
		})
		if !updated {
			var fresh store.Preview
			if err := h.db.View(ctx, func(tx *store.Tx) error {
				var ferr error
				fresh, ferr = tx.GetPreview(ctx, p.ID)
				return ferr
			}); err == nil {
				return store.PreviewIsClosed(fresh.State) || fresh.State == store.PreviewClosing || fresh.State == store.PreviewTeardownBlocked
			}
			return false
		}
		h.enqueuePreviewCheckRun(ctx, p, store.CIStatusDiscarded, fmt.Sprintf("Preview closed (%s).", reason))
		h.syncPreviewComment(ctx, p)
		go h.promoteWaitingForSlot(context.WithoutCancel(ctx), p.ProjectID)
		return true
	}

	plan, err := h.engine.PlanPreviewTeardown(ctx, revision.PreviewTeardownRequest{
		PreviewEnvID: p.EnvironmentID,
		Generation:   p.Generation,
		Reason:       reason,
		By:           sys,
	})
	if err != nil {
		h.logger.WarnContext(ctx, "could not plan automatic teardown for preview",
			slog.String("preview", p.ID), slog.String("reason", reason), slog.String("error", err.Error()))
		return false
	}
	if !plan.PreviewTeardown || plan.Destructive() || plan.HostAccess() || h.engine.TouchesAccess(plan) {
		p.State = store.PreviewTeardownBlocked
		p.ChangeID = plan.Change
		p.CloseReason = reason
		p.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
		if plan.PreviewTeardownInfo != nil && plan.PreviewTeardownInfo.BlockedReason != "" {
			p.WaitingReason = plan.PreviewTeardownInfo.BlockedReason
		} else {
			p.WaitingReason = "Automatic teardown paused because the plan needs a person. Review and apply the teardown change to finish closing this preview."
		}
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			return uerr
		})
		if !updated {
			_ = h.engine.Discard(ctx, plan.Change, sys)
			return false
		}
		return true
	}

	p.State = store.PreviewClosing
	p.CloseReason = reason
	p.ChangeID = plan.Change
	p.WaitingReason = ""
	p.WaitingReasonCode = ""
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
		return uerr
	}); err != nil || !updated {
		_ = h.engine.Discard(ctx, plan.Change, sys)
		return false
	}

	if err := h.engine.ApplyBy(ctx, plan.Change, sys); err != nil {
		if errors.Is(err, revision.ErrPreviewTeardownBlocked) {
			p.State = store.PreviewTeardownBlocked
			p.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
			p.WaitingReason = err.Error()
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, uerr := tx.UpdatePreviewIf(ctx, p, store.PreviewClosing, plan.Change)
				return uerr
			})
		}
		h.logger.WarnContext(ctx, "automatic preview teardown did not finish",
			slog.String("preview", p.ID), slog.String("change", plan.Change), slog.String("error", err.Error()))
		return true
	}

	doneAt := h.now()
	p.State = store.PreviewClosed
	if reason == "expired" {
		p.State = store.PreviewExpired
	}
	p.CloseReason = reason
	p.ClosedAt = &doneAt
	p.WaitingReason = ""
	p.WaitingReasonCode = ""
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		ok, err := tx.UpdatePreviewIf(ctx, p, store.PreviewClosing, plan.Change)
		if err != nil || !ok {
			return err
		}
		return h.recordEvent(ctx, tx, ActionClosed, p, reason, sys)
	})
	h.enqueuePreviewCheckRun(ctx, p, store.CIStatusDiscarded, fmt.Sprintf("Preview closed (%s).", reason))
	h.syncPreviewComment(ctx, p)
	go h.promoteWaitingForSlot(context.WithoutCancel(ctx), p.ProjectID)
	return true
}

// tryAuthorAuthorize automatically authorizes and deploys a same-repository
// pull request commit when ALL three conditions hold (ADR 0139, section 7):
//  1. A signed webhook delivery (opened or synchronize) named the sender by
//     numeric GitHub user ID bound to this exact head commit;
//  2. That numeric GitHub user ID is linked to a Dockwell user who may deploy
//     in the source environment (and read source values if reusing a live
//     shared-values generation);
//  3. The pull request head is in the same repository as its base (never a fork).
//
// Polling ("periodic") and forks NEVER auto-authorize and always return false.
func (h *Handler) tryAuthorAuthorize(ctx context.Context, row store.PreviewReconcile, rec store.Preview, pr *github.PullRequest) bool {
	if row.Why != "opened" && row.Why != "synchronize" {
		return false
	}
	headSHA := strings.ToLower(strings.TrimSpace(pr.Head.SHA))
	if row.SenderID <= 0 || row.SenderCommit == "" || headSHA == "" || !strings.EqualFold(row.SenderCommit, headSHA) {
		return false
	}
	if pr.IsFork() || pr.Base.Repo.ID <= 0 || pr.HeadRepositoryID() != pr.Base.Repo.ID {
		return false
	}

	var (
		authorized   bool
		limitReached bool
		reservedSlot bool
		envLive      bool
		srcRec       store.Resource
		srcSpec      resourcev1.Environment
		srcProtected bool
		authRec      store.PreviewAuthorization
		authorBy     revision.By
	)
	now := h.now()
	err := h.db.Update(ctx, func(tx *store.Tx) error {
		ident, err := tx.GetGitHubIdentityByGitHubID(ctx, row.SenderID)
		if err != nil {
			return nil //nolint:nilerr // sender is not linked to a Dockwell user; wait for approval
		}
		user, err := tx.GetUser(ctx, ident.UserID)
		if err != nil {
			return nil //nolint:nilerr // linked user no longer exists; wait for approval
		}
		if err := tx.LockPreviewProject(ctx, rec.ProjectID); err != nil {
			return err
		}
		fresh, err := tx.GetPreview(ctx, rec.ID)
		if err != nil {
			return err
		}
		if store.PreviewIsClosed(fresh.State) || fresh.State == store.PreviewClosing || fresh.State == store.PreviewTeardownBlocked {
			return nil
		}
		if fresh.IsFork() || fresh.BaseRepositoryID <= 0 || fresh.HeadRepositoryID != fresh.BaseRepositoryID {
			return nil
		}
		src, serr := tx.GetResourceByID(ctx, fresh.SourceEnvironmentID)
		if serr != nil || src.Spec == nil {
			return nil //nolint:nilerr // source environment gone; wait
		}
		if uerr := proto.Unmarshal(src.Spec, &srcSpec); uerr != nil {
			return nil //nolint:nilerr // unreadable spec; wait
		}
		pol := srcSpec.GetPreviews()
		if pol == nil || !pol.GetEnabled() {
			return nil
		}
		srcProtected = scope.ProtectedSpec(src.Name, src.Spec)
		if gerr := revision.CheckPreviewEditorGrants(ctx, tx, fresh.ProjectID, srcProtected, pol); gerr != nil {
			return nil //nolint:nilerr // effective editor lost rights; wait
		}
		if envRec, eerr := tx.GetResourceByID(ctx, fresh.EnvironmentID); eerr == nil && envRec.Spec != nil {
			envLive = true
		}
		// M2: author authorization grants deploy only (ADR 0139, section 7:
		// shared-values is chosen on the approval sheet). A push to a live
		// generation holding shared values or seeded data waits for approval
		// so an automatic deploy cannot silently carry either grant forward.
		if envLive && store.NormalizePreviewCapabilities(store.SplitPreviewCapabilities(fresh.Capabilities)) != "deploy" {
			return nil
		}
		capsList := []string{"deploy"}
		normCaps := store.NormalizePreviewCapabilities(capsList)
		if gerr := revision.CheckPreviewAuthorizerGrants(ctx, tx, fresh.ProjectID, srcProtected, user.ID, capsList); gerr != nil {
			return nil //nolint:nilerr // linked author lacks deploy rights; wait for approval
		}

		authorActor := cmp.Or(user.Name, user.Email, ident.GitHubLogin)
		authorBy = revision.By{Actor: cmp.Or(user.Email, user.ID), Via: revision.ViaAutomatic}
		authRec = store.PreviewAuthorization{
			ID:                  id.New(id.PreviewAuth),
			PreviewID:           fresh.ID,
			ProjectID:           fresh.ProjectID,
			SourceEnvironmentID: fresh.SourceEnvironmentID,
			BaseRepositoryID:    fresh.BaseRepositoryID,
			HeadRepositoryID:    fresh.HeadRepositoryID,
			PullRequest:         fresh.PullRequest,
			Generation:          fresh.Generation,
			Commit:              headSHA,
			PolicyRevision:      src.Revision,
			Capabilities:        normCaps,
			AuthorizerUserID:    user.ID,
			AuthorizerActor:     authorActor,
			ForkPasskeyVerified: false,
			GithubClosedAt:      fresh.GithubClosedAt,
			GithubUpdatedAt:     fresh.GithubUpdatedAt,
			CreatedAt:           now,
		}
		if err := tx.CreatePreviewAuthorization(ctx, authRec); err != nil {
			return err
		}

		origState, origChangeID := fresh.State, fresh.ChangeID
		fresh.Capabilities = normCaps
		fresh.HeadCommit = headSHA
		alreadyHoldsSlot := envLive || fresh.Commit != "" || fresh.ChangeID != ""
		maxPreviews := int(pol.GetMaxPreviews())
		if maxPreviews <= 0 {
			maxPreviews = revision.DefaultPreviewMaxCount
		}
		if !alreadyHoldsSlot {
			activeCount, cerr := tx.CountActivePreviews(ctx, fresh.ProjectID)
			if cerr != nil {
				return cerr
			}
			if activeCount >= maxPreviews {
				limitReached = true
				fresh.State = store.PreviewWaiting
				fresh.WaitingReasonCode = revision.PreviewReasonLimitReached
				fresh.WaitingReason = fmt.Sprintf("Waiting for a preview slot (%d of %d in use). Close an existing preview or raise the limit.", activeCount, maxPreviews)
			} else {
				reservedSlot = true
				fresh.State = store.PreviewDeploying
				fresh.Commit = headSHA
				reservedAt := now
				fresh.SlotReservedAt = &reservedAt
				fresh.WaitingReason = ""
				fresh.WaitingReasonCode = ""
			}
		}
		ok, uerr := tx.UpdatePreviewIf(ctx, fresh, origState, origChangeID)
		if uerr != nil || !ok {
			return uerr
		}
		if err := h.recordEvent(ctx, tx, ActionApproved, fresh, "author_authorized", authorBy); err != nil {
			return err
		}
		rec = fresh
		srcRec = src
		authorized = true
		return nil
	})
	if err != nil || !authorized {
		return false
	}
	if limitReached {
		h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, rec.WaitingReason)
		h.syncPreviewComment(ctx, rec)
		return true
	}
	h.cancelPreviewBuilds(ctx, rec)
	_, _, _ = h.deployAuthorized(ctx, rec, authRec, srcRec, srcSpec.GetPreviews(), srcProtected, envLive, reservedSlot, authorBy)
	return true
}

// releaseStaleSlots recovers preview slots left in deploying with an empty
// change_id past the grace period (for example after a process crash between
// slot reservation and change creation) (ADR 0139, deferred item 3).
func (h *Handler) releaseStaleSlots(ctx context.Context) {
	if h == nil || h.db == nil {
		return
	}
	grace := h.SlotGrace
	if grace <= 0 {
		grace = defaultSlotGrace
	}
	cutoff := h.now().Add(-grace)
	var stale []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		stale, err = tx.ListStaleReservedPreviews(ctx, cutoff)
		return err
	}); err != nil || len(stale) == 0 {
		return
	}
	promoted := map[string]bool{}
	for i := range stale {
		cand := stale[i]
		unlock := h.lockLane(previewLaneKey(cand.SourceEnvironmentID, cand.PullRequest, cand.ID))
		var released bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			fresh, err := tx.GetPreview(ctx, cand.ID)
			if err != nil {
				return err
			}
			if fresh.State != store.PreviewDeploying || fresh.ChangeID != "" || fresh.SlotReservedAt == nil || fresh.SlotReservedAt.After(cutoff) {
				return nil
			}
			if r, rerr := tx.GetResourceByID(ctx, fresh.EnvironmentID); rerr == nil && r.Spec != nil {
				return nil
			}
			fresh.State = store.PreviewWaiting
			fresh.Commit = ""
			fresh.SlotReservedAt = nil
			fresh.WaitingReasonCode = revision.PreviewReasonNeedsApproval
			fresh.WaitingReason = "The previous deploy attempt stopped before starting and its preview slot was released. Approve the commit again to deploy."
			var uerr error
			released, uerr = tx.UpdatePreviewIf(ctx, fresh, store.PreviewDeploying, "")
			return uerr
		})
		unlock()
		if released && !promoted[cand.ProjectID] {
			promoted[cand.ProjectID] = true
			go h.promoteWaitingForSlot(context.WithoutCancel(ctx), cand.ProjectID)
		}
	}
}

func (h *Handler) nextPRGeneration(ctx context.Context, sourceEnvID string, prNumber uint32) (uint32, error) {
	var latest uint32
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		latest, err = tx.LatestPreviewGeneration(ctx, sourceEnvID, "", prNumber)
		return err
	}); err != nil {
		return 0, err
	}
	return latest + 1, nil
}

func (h *Handler) computePREnvName(ctx context.Context, projectID, repoURL, branch string, prNumber, gen uint32) string {
	var multiRepo bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		envs, err := tx.ListResources(ctx, projectID, string(scope.EnvironmentKind))
		if err != nil {
			return err
		}
		enabled := 0
		for _, r := range envs {
			var es resourcev1.Environment
			if proto.Unmarshal(r.Spec, &es) == nil && es.GetPreviews().GetEnabled() {
				enabled++
			}
		}
		multiRepo = enabled > 1
		return nil
	})
	repoName := strings.TrimSuffix(strings.TrimSpace(repoURL), ".git")
	if i := strings.LastIndex(repoName, "/"); i >= 0 && i+1 < len(repoName) {
		repoName = repoName[i+1:]
	}
	return revision.PreviewEnvironmentName(repoName, multiRepo, branch, prNumber, gen)
}

func prMatchesPolicy(pol *resourcev1.PreviewPolicy, pr *github.PullRequest) bool {
	if pol == nil || !pol.GetEnabled() {
		return false
	}
	if pr.Draft && !pol.GetIncludeDrafts() {
		return false
	}
	if pol.GetSelection() == resourcev1.PreviewSelection_PREVIEW_SELECTION_LABEL {
		want := strings.TrimSpace(pol.GetLabel())
		if want == "" {
			return false
		}
		for _, l := range pr.Labels {
			if strings.EqualFold(strings.TrimSpace(l.Name), want) {
				return true
			}
		}
		return false
	}
	return true
}

func waitingApprovalWords(pr *github.PullRequest, headSHA string) (code, msg string) {
	if pr.IsFork() {
		return revision.PreviewReasonForkNeedsPasskey,
			fmt.Sprintf("Commit %s comes from a fork repository and waits for passkey approval before deploying.", shortSHA(headSHA))
	}
	return revision.PreviewReasonNeedsApproval,
		fmt.Sprintf("Commit %s waits for a Dockwell member to approve it before deploying.", shortSHA(headSHA))
}
