// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// ApprovePreview authorizes one exact commit and capability set for a pull
// request preview and deploys it. Every fork commit requires a fresh passkey
// assertion bound to the preview and exact commit (ADR 0139, section 7).
func (h *Handler) ApprovePreview(ctx context.Context, req *connect.Request[dockwellv1.ApprovePreviewRequest]) (*connect.Response[dockwellv1.ApprovePreviewResponse], error) {
	m := req.Msg
	caps := m.GetCapabilities()
	if len(caps) == 0 {
		caps = []string{"deploy"}
	}
	for _, c := range caps {
		n := strings.TrimSpace(strings.ToLower(c))
		switch n {
		case "deploy":
		case "shared-values":
			return nil, authapi.Invalid(errors.New("shared-values is not available yet; only the deploy capability can be granted in this release"))
		case "seed":
			return nil, authapi.Invalid(errors.New("database seeding is not available yet; only the deploy capability can be granted in this release"))
		default:
			return nil, authapi.Invalid(fmt.Errorf("unknown preview capability %q; only deploy is supported", c))
		}
	}
	return h.approveWithCapabilities(ctx, m.GetId(), m.GetProject(), m.GetEnvironment(), m.GetCommit(), caps, m.GetProof())
}

// approveWithCapabilities implements commit-bound approval and capability-set
// generation transitions. Separated from the slice-2 RPC restriction so engine
// tests can exercise capability changes ("deploy" <-> "deploy,shared-values",
// "deploy,seed") starting fresh generations with empty storage (ADR 0139).
func (h *Handler) approveWithCapabilities(ctx context.Context, rawID, project, envRef, rawCommit string, rawCaps []string, proof string) (*connect.Response[dockwellv1.ApprovePreviewResponse], error) {
	commit := strings.ToLower(strings.TrimSpace(rawCommit))
	if !isHexCommit(commit) {
		return nil, authapi.Invalid(errors.New("provide the full Git commit SHA to approve"))
	}
	normCaps := store.NormalizePreviewCapabilities(rawCaps)
	capsList := store.SplitPreviewCapabilities(normCaps)
	if !slices.Contains(capsList, "deploy") {
		return nil, authapi.Invalid(errors.New("preview approval must include the deploy capability"))
	}

	rec, tree, err := h.findPreview(ctx, rawID, project, envRef)
	if err != nil {
		return nil, err
	}
	unlock := h.lockLane(previewLaneKey(rec.SourceEnvironmentID, rec.PullRequest, rec.ID))
	defer unlock()

	// Re-read inside the lane lock to avoid racing with reconciliation or another approval.
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		fresh, gerr := tx.GetPreview(ctx, rec.ID)
		if gerr == nil {
			rec = fresh
		}
		return gerr
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	rec = h.syncState(ctx, rec)
	if store.PreviewIsClosed(rec.State) {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("preview %s is %s and cannot be approved. Open a new preview generation instead", rec.EnvironmentName, rec.State),
			"preview_closed")
	}
	if rec.State == store.PreviewClosing || rec.State == store.PreviewTeardownBlocked {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("preview %s is closing and cannot be approved", rec.EnvironmentName),
			"preview_closing")
	}
	expectedCommit := cmp.Or(rec.HeadCommit, rec.Commit)
	if expectedCommit != "" && !strings.EqualFold(expectedCommit, commit) {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("pull request head is now %s, not %s. Refresh and review the latest commit before approving", shortSHA(expectedCommit), shortSHA(commit)),
			"commit_mismatch")
	}
	// Forks can never be granted shared-values or seed (ADR 0139, sections 3 & 7).
	if rec.IsFork() && normCaps != "deploy" {
		return nil, authapi.Invalid(errors.New("fork pull requests can only be granted the deploy capability"))
	}

	who := actorFrom(ctx)
	caller, hasCaller := place.CallerFrom(ctx)
	principal, hasPrincipal := authapi.PrincipalFrom(ctx)
	authorizerUserID := caller.UserID
	if authorizerUserID == "" && hasPrincipal && principal.User.ID != "" {
		authorizerUserID = principal.User.ID
	}

	// Verify source environment, policy, effective editor grants, and authorizer deploy rights.
	var (
		srcRec       store.Resource
		srcSpec      resourcev1.Environment
		srcProtected bool
		envLive      bool
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var verr error
		srcRec, verr = tx.GetResourceByID(ctx, rec.SourceEnvironmentID)
		if verr != nil || srcRec.Spec == nil {
			return authapi.ReasonError(connect.CodeFailedPrecondition,
				errors.New("the source environment for this preview no longer exists"),
				revision.PreviewReasonPolicyChanged)
		}
		if verr := proto.Unmarshal(srcRec.Spec, &srcSpec); verr != nil {
			return verr
		}
		if !srcSpec.GetPreviews().GetEnabled() {
			return authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("previews are disabled on %s. Enable preview rules before approving", srcRec.Name),
				revision.PreviewReasonPolicyChanged)
		}
		srcProtected = scope.ProtectedSpec(srcRec.Name, srcRec.Spec)
		if err := revision.CheckPreviewEditorGrants(ctx, tx, rec.ProjectID, srcProtected, srcSpec.GetPreviews()); err != nil {
			return err
		}
		if hasCaller || authorizerUserID != "" {
			if err := revision.CheckPreviewAuthorizerGrants(ctx, tx, rec.ProjectID, srcProtected, authorizerUserID, capsList); err != nil {
				return err
			}
		}
		if envRec, eerr := tx.GetResourceByID(ctx, rec.EnvironmentID); eerr == nil && envRec.Spec != nil {
			envLive = true
		}
		return nil
	}); err != nil {
		return nil, mapEngineErr(err)
	}

	// Fork pull request commits ALWAYS require a fresh passkey assertion from a
	// signed-in person, never an API token and never covered by a session (ADR 0139, section 7).
	forkVerified := false
	giveBack := func() {}
	if rec.IsFork() {
		if !hasPrincipal || principal.User.ID == "" || principal.Token != nil {
			return nil, authapi.ReasonError(connect.CodePermissionDenied,
				errors.New("approving a fork pull request commit requires signing in and confirming with a passkey; API tokens cannot approve fork previews"),
				authapi.ReasonNeedsSession)
		}
		if h.auth == nil {
			return nil, authapi.ReasonError(connect.CodePermissionDenied,
				errors.New("passkey verification is not configured on this server, so fork pull request commits cannot be approved"),
				authapi.ReasonNeedsStepUp)
		}
		target := forkStepUpTarget(rec.ID, commit)
		client, _ := authapi.ClientFrom(ctx)
		if proof == "" {
			h.auth.AskedForStepUp(principal, auth.StepUpApproveForkPreview, target, nil)
			return nil, forkStepUpNeeded(auth.ErrNeedsStepUp, target)
		}
		back, serr := h.auth.HoldStepUp(ctx, client, principal, proof, auth.StepUpApproveForkPreview, target)
		if serr != nil {
			return nil, forkStepUpNeeded(serr, target)
		}
		giveBack = back
		forkVerified = true
	}

	now := h.now()
	// Capability-set transition (ADR 0139, sections 1 & 7): a generation is fixed
	// to its first authorization's capability set. If this generation already
	// deployed with a different set, tear it down and start a fresh generation
	// with empty storage and fresh credentials.
	curCaps := store.NormalizePreviewCapabilities(store.SplitPreviewCapabilities(rec.Capabilities))
	if envLive && curCaps != normCaps {
		h.teardownAutomatic(ctx, rec, "capabilities_changed")
		nextGen, gerr := h.nextPRGeneration(ctx, rec.SourceEnvironmentID, rec.PullRequest)
		if gerr != nil {
			giveBack()
			return nil, connect.NewError(connect.CodeInternal, gerr)
		}
		newEnvID := id.New(id.Environment)
		newEnvName := h.computePREnvName(ctx, rec.ProjectID, rec.RepositoryID, rec.Branch, rec.PullRequest, nextGen)
		ttlDays := int(srcSpec.GetPreviews().GetTtlDays())
		if ttlDays <= 0 {
			ttlDays = revision.DefaultPreviewTTLDays
		}
		exp := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
		rec = store.Preview{
			ID:                  id.New(id.Preview),
			ProjectID:           rec.ProjectID,
			SourceEnvironmentID: rec.SourceEnvironmentID,
			EnvironmentID:       newEnvID,
			EnvironmentName:     newEnvName,
			RepositoryID:        rec.RepositoryID,
			BaseRepositoryID:    rec.BaseRepositoryID,
			HeadRepositoryID:    rec.HeadRepositoryID,
			PullRequest:         rec.PullRequest,
			PullRequestTitle:    rec.PullRequestTitle,
			PullRequestAuthor:   rec.PullRequestAuthor,
			PullRequestURL:      rec.PullRequestURL,
			Branch:              rec.Branch,
			Commit:              "",
			HeadCommit:          commit,
			HeadPushedBy:        rec.HeadPushedBy,
			Generation:          nextGen,
			State:               store.PreviewWaiting,
			Capabilities:        normCaps,
			ChangedFiles:        rec.ChangedFiles,
			CreatedAt:           now,
			ExpiresAt:           &exp,
			GithubClosedAt:      rec.GithubClosedAt,
		}
		if err := h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.CreatePreview(ctx, rec)
		}); err != nil {
			giveBack()
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		envLive = false
	} else if !envLive && curCaps != normCaps {
		// First authorization of this generation fixes its capability set.
		rec.Capabilities = normCaps
	}

	authorizerLabel := who.Actor
	if hasPrincipal {
		authorizerLabel = cmp.Or(principal.User.Name, principal.User.Email, who.Actor)
	}
	authRec := store.PreviewAuthorization{
		ID:                  id.New(id.PreviewAuth),
		PreviewID:           rec.ID,
		ProjectID:           rec.ProjectID,
		SourceEnvironmentID: rec.SourceEnvironmentID,
		BaseRepositoryID:    rec.BaseRepositoryID,
		HeadRepositoryID:    rec.HeadRepositoryID,
		PullRequest:         rec.PullRequest,
		Generation:          rec.Generation,
		Commit:              commit,
		PolicyRevision:      srcRec.Revision,
		Capabilities:        normCaps,
		AuthorizerUserID:    authorizerUserID,
		AuthorizerActor:     authorizerLabel,
		ForkPasskeyVerified: forkVerified,
		CreatedAt:           now,
	}

	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreatePreviewAuthorization(ctx, authRec); err != nil {
			return err
		}
		rec.Capabilities = normCaps
		rec.HeadCommit = commit
		if err := tx.UpdatePreview(ctx, rec); err != nil {
			return err
		}
		return h.recordEvent(ctx, tx, ActionApproved, rec, "approved", who)
	}); err != nil {
		giveBack()
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	// Cancel any in-flight build of an earlier commit in this preview lane.
	h.cancelPreviewBuilds(ctx, rec)

	// Deploy the exact authorized commit through the policy-scoped principal
	// with transactional boundary rechecks (ADR 0139, section 7).
	updatedRec, changeID, err := h.deployAuthorized(ctx, rec, authRec, srcRec, srcSpec.GetPreviews(), srcProtected, envLive, who)
	if err != nil {
		var block *revision.PreviewBlockError
		if errors.As(err, &block) {
			rec.State = store.PreviewWaiting
			rec.WaitingReason = block.Message
			rec.WaitingReasonCode = block.Code
			_ = h.db.Update(ctx, func(tx *store.Tx) error { return tx.UpdatePreview(ctx, rec) })
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, block.Message)
			return connect.NewResponse(&dockwellv1.ApprovePreviewResponse{
				Preview: h.enrichedPreviewProto(ctx, rec, tree),
			}), nil
		}
		return nil, mapEngineErr(err)
	}
	var chProto *dockwellv1.Change
	if changeID != "" {
		chProto, err = h.changeProto(ctx, changeID)
		if err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(&dockwellv1.ApprovePreviewResponse{
		Preview: h.enrichedPreviewProto(ctx, updatedRec, tree),
		Change:  chProto,
	}), nil
}

// RevokePreviewAuthorization revokes an active commit authorization. Further
// deploys of that commit stop, while any running generation keeps serving until
// close, expiry, or a new authorized commit (ADR 0139, section 7).
func (h *Handler) RevokePreviewAuthorization(ctx context.Context, req *connect.Request[dockwellv1.RevokePreviewAuthorizationRequest]) (*connect.Response[dockwellv1.RevokePreviewAuthorizationResponse], error) {
	m := req.Msg
	rec, tree, err := h.findPreview(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	unlock := h.lockLane(previewLaneKey(rec.SourceEnvironmentID, rec.PullRequest, rec.ID))
	defer unlock()

	who := actorFrom(ctx)
	caller, hasCaller := place.CallerFrom(ctx)
	targetCommit := strings.ToLower(strings.TrimSpace(m.GetCommit()))
	if targetCommit == "" {
		targetCommit = cmp.Or(rec.HeadCommit, rec.Commit)
	}

	// Verify the caller is either the original authorizer or an admin/owner.
	var latestAuth store.PreviewAuthorization
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var aerr error
		latestAuth, aerr = tx.LatestPreviewAuthorization(ctx, rec.ID, rec.Generation, targetCommit)
		return aerr
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, authapi.ReasonError(connect.CodeNotFound, errors.New("no authorization found to revoke for this preview commit"), "not_found")
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if hasCaller && latestAuth.AuthorizerUserID != "" && caller.UserID != latestAuth.AuthorizerUserID {
		role := place.Holds(caller.Grants, place.Place{Project: rec.ProjectID})
		if store.RoleRank(role) < store.RoleRank(store.RoleAdmin) {
			return nil, authapi.ReasonError(connect.CodePermissionDenied,
				errors.New("only the person who approved this commit or an admin can revoke its authorization"),
				authapi.ReasonNeedsRole)
		}
	}

	now := h.now()
	var revokedCount int64
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var rerr error
		revokedCount, rerr = tx.RevokePreviewAuthorizations(ctx, rec.ID, rec.Generation, targetCommit, who.Actor, now)
		if rerr != nil {
			return rerr
		}
		return h.recordEvent(ctx, tx, ActionRevoked, rec, "authorization_revoked", who)
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if revokedCount == 0 {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("that commit authorization is already revoked"),
			"already_revoked")
	}

	// If there is a still-planned (not yet applied) change for this commit, discard it.
	if rec.ChangeID != "" {
		var ch store.Change
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var cerr error
			ch, cerr = tx.GetChange(ctx, rec.ChangeID)
			return cerr
		}); err == nil && ch.State == store.ChangePlanned {
			_ = h.engine.Discard(ctx, rec.ChangeID, who)
			rec.ChangeID = ""
		}
	}
	// If the preview is not actively serving, update its waiting reason.
	// An active generation keeps serving what it runs (ADR 0139, section 7).
	if rec.State == store.PreviewWaiting {
		rec.WaitingReasonCode = revision.PreviewReasonAuthorizationRevoked
		rec.WaitingReason = "Authorization for this commit was revoked. Approve the commit again to deploy."
		_ = h.db.Update(ctx, func(tx *store.Tx) error { return tx.UpdatePreview(ctx, rec) })
		h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, rec.WaitingReason)
	}
	return connect.NewResponse(&dockwellv1.RevokePreviewAuthorizationResponse{
		Preview: h.enrichedPreviewProto(ctx, rec, tree),
	}), nil
}

// deployAuthorized plans and starts deploying an authorized PR commit using
// the policy-scoped principal and transactional PreviewDeployGuard recheck.
func (h *Handler) deployAuthorized(
	ctx context.Context,
	rec store.Preview,
	authRec store.PreviewAuthorization,
	srcRec store.Resource,
	policy *resourcev1.PreviewPolicy,
	srcProtected bool,
	envLive bool,
	who revision.By,
) (store.Preview, string, error) {
	// Enforce concurrent preview count limit when opening a brand-new environment.
	if !envLive {
		maxPreviews := int(policy.GetMaxPreviews())
		if maxPreviews <= 0 {
			maxPreviews = revision.DefaultPreviewMaxCount
		}
		var activeCount int
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var cerr error
			activeCount, cerr = tx.CountActivePreviews(ctx, rec.ProjectID)
			return cerr
		}); err != nil {
			return rec, "", err
		}
		// CountActivePreviews excludes previews with commit_sha == '' and change_id == ''.
		// If this preview wasn't already counted and activeCount >= maxPreviews, wait for a slot.
		alreadyCounted := rec.Commit != "" || rec.ChangeID != ""
		if !alreadyCounted && activeCount >= maxPreviews {
			rec.State = store.PreviewWaiting
			rec.WaitingReasonCode = revision.PreviewReasonLimitReached
			rec.WaitingReason = fmt.Sprintf("Waiting for a preview slot (%d of %d in use). Close an existing preview or raise the limit.", activeCount, maxPreviews)
			_ = h.db.Update(ctx, func(tx *store.Tx) error { return tx.UpdatePreview(ctx, rec) })
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, rec.WaitingReason)
			return rec, "", nil
		}
	}

	guard := &revision.PreviewDeployGuard{
		PreviewID:           rec.ID,
		ProjectID:           rec.ProjectID,
		SourceEnvironmentID: rec.SourceEnvironmentID,
		SourceRevision:      srcRec.Revision,
		SourceProtected:     srcProtected,
		PolicyRevision:      srcRec.Revision,
		PullRequest:         rec.PullRequest,
		Generation:          rec.Generation,
		BaseRepositoryID:    rec.BaseRepositoryID,
		HeadRepositoryID:    rec.HeadRepositoryID,
		Commit:              authRec.Commit,
		Capabilities:        store.SplitPreviewCapabilities(authRec.Capabilities),
		AuthorizationID:     authRec.ID,
		AuthorizerUserID:    authRec.AuthorizerUserID,
		EditorUserID:        policy.GetEditorUserId(),
	}

	// Run planning and apply under a principal scoped strictly to the policy's
	// project (never install-admin, never cross-project) (ADR 0139, section 7).
	scopedCtx := place.WithCaller(ctx, revision.ScopedPreviewCaller(rec.ProjectID, authRec.AuthorizerUserID))
	var (
		plan *revision.Plan
		res  *revision.PreviewPlanResult
		err  error
	)
	if !envLive {
		plan, res, err = h.engine.PlanPreviewOpen(scopedCtx, revision.PreviewOpenRequest{
			ProjectID:           rec.ProjectID,
			SourceEnvironmentID: rec.SourceEnvironmentID,
			PreviewEnvID:        rec.EnvironmentID,
			PreviewEnvName:      rec.EnvironmentName,
			Branch:              rec.Branch,
			PullRequest:         rec.PullRequest,
			Generation:          rec.Generation,
			BaseRepositoryID:    rec.BaseRepositoryID,
			HeadRepositoryID:    rec.HeadRepositoryID,
			PinnedCommit:        authRec.Commit,
			Capabilities:        guard.Capabilities,
			DeployGuard:         guard,
			Summary:             fmt.Sprintf("Open preview %s for %s at %s", rec.EnvironmentName, rec.Branch, shortSHA(authRec.Commit)),
			By:                  who,
		})
	} else {
		plan, res, err = h.engine.PlanPreviewRedeploy(scopedCtx, revision.PreviewRedeployRequest{
			PreviewEnvID:     rec.EnvironmentID,
			Branch:           rec.Branch,
			BaseRepositoryID: rec.BaseRepositoryID,
			HeadRepositoryID: rec.HeadRepositoryID,
			PinnedCommit:     authRec.Commit,
			Capabilities:     guard.Capabilities,
			DeployGuard:      guard,
			Summary:          fmt.Sprintf("Redeploy preview %s for %s at %s", rec.EnvironmentName, rec.Branch, shortSHA(authRec.Commit)),
			By:               who,
		})
	}
	if err != nil {
		if errors.Is(err, revision.ErrPreviewCollision) {
			rec.State = store.PreviewWaiting
			rec.WaitingReasonCode = revision.PreviewReasonCollision
			rec.WaitingReason = err.Error()
			_ = h.db.Update(ctx, func(tx *store.Tx) error { return tx.UpdatePreview(ctx, rec) })
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, rec.WaitingReason)
			return rec, "", nil
		}
		return rec, "", err
	}

	now := h.now()
	ttlDays := int(policy.GetTtlDays())
	if ttlDays <= 0 {
		ttlDays = revision.DefaultPreviewTTLDays
	}
	expires := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
	rec.Commit = res.Commit
	rec.URLs = res.URLs
	rec.ChangeID = plan.Change
	rec.State = store.PreviewDeploying
	rec.WaitingReason = ""
	rec.WaitingReasonCode = ""
	rec.ExpiresAt = &expires
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpdatePreview(ctx, rec)
	}); err != nil {
		_ = h.engine.Discard(scopedCtx, plan.Change, who)
		return rec, "", err
	}

	// Start runs commitOwned (including transactional VerifyPreviewDeployGuard
	// inside e.db.Revise) synchronously before dispatching agent steps.
	if err := h.engine.Start(scopedCtx, plan.Change, who); err != nil {
		var block *revision.PreviewBlockError
		if errors.As(err, &block) {
			rec.State = store.PreviewWaiting
			rec.WaitingReasonCode = block.Code
			rec.WaitingReason = block.Message
			_ = h.db.Update(ctx, func(tx *store.Tx) error { return tx.UpdatePreview(ctx, rec) })
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, block.Message)
			return rec, plan.Change, block
		}
		rec.State = store.PreviewWaiting
		rec.WaitingReason = err.Error()
		_ = h.db.Update(ctx, func(tx *store.Tx) error { return tx.UpdatePreview(ctx, rec) })
		return rec, plan.Change, err
	}

	h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusApplying, fmt.Sprintf("Deploying commit %s.", shortSHA(rec.Commit)))
	// Watch for the change to finish so preview state and check run transition
	// promptly without waiting for the next expiry pass or panel poll.
	go h.watchChangeCompletion(context.WithoutCancel(ctx), rec.ID, plan.Change)
	return rec, plan.Change, nil
}

func (h *Handler) watchChangeCompletion(parent context.Context, previewID, changeID string) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		var ch store.Change
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var cerr error
			ch, cerr = tx.GetChange(ctx, changeID)
			return cerr
		}); err != nil {
			return
		}
		if ch.State != store.ChangeApplying && ch.State != store.ChangePlanned {
			var p store.Preview
			if err := h.db.View(ctx, func(tx *store.Tx) error {
				var perr error
				p, perr = tx.GetPreview(ctx, previewID)
				return perr
			}); err == nil {
				_ = h.syncState(ctx, p)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// openPullRequestPreview lets a person manually start a fresh preview
// generation for an open pull request (e.g. after closing a tombstone at the
// same head) (ADR 0139, sections 1 & 8).
func (h *Handler) openPullRequestPreview(ctx context.Context, m *dockwellv1.OpenPreviewRequest) (*connect.Response[dockwellv1.OpenPreviewResponse], error) {
	who := actorFrom(ctx)
	var (
		tree    scope.Tree
		proj    scope.Project
		srcEnv  scope.Environment
		srcSpec *resourcev1.Environment
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		tree, err = scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		proj, srcEnv, srcSpec, err = resolveSourceEnv(ctx, tx, tree, m.GetProject(), m.GetEnvironment())
		return err
	}); err != nil {
		return nil, mapScopeErr(err)
	}
	pol := srcSpec.GetPreviews()
	if pol == nil || !pol.GetEnabled() || pol.GetRepositoryId() == 0 {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("pull request previews are not enabled on %s. Configure preview rules with a GitHub repository first", srcEnv.Name),
			"previews_disabled")
	}
	if h.gh == nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("GitHub App integration is not available on this server"),
			"no_github_app")
	}
	resolved, hasPRPerm, err := h.gh.ResolvePreviewRepo(ctx, proj.ID, pol.GetRepositoryId(), 0)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if resolved == nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("no connected GitHub App installation reaches this repository"),
			"github_repo_not_reached")
	}
	if !hasPRPerm {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("the GitHub App installation lacks pull_requests: read permission. Grant the permission on GitHub to open pull request previews"),
			revision.PreviewReasonPermissionMissing)
	}
	pr, _, err := resolved.App.GetPullRequest(ctx, resolved.InstallationID, resolved.RepositoryID, resolved.FullName, m.GetPullRequest())
	if err != nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("could not read pull request #%d from GitHub: %w", m.GetPullRequest(), err),
			"github_not_reached")
	}
	if pr.State != "open" {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("pull request #%d is %s on GitHub, so a preview cannot open for it", m.GetPullRequest(), pr.State),
			"pr_closed")
	}
	files, _, _ := resolved.App.ListPullRequestFiles(ctx, resolved.InstallationID, resolved.RepositoryID, resolved.FullName, pr.Number)
	rec, err := h.createWaitingPRGeneration(ctx, proj.ID, srcEnv.ID, pol, resolved, pr, files, pr.User.Login, who)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&dockwellv1.OpenPreviewResponse{
		Preview: h.enrichedPreviewProto(ctx, rec, tree),
	}), nil
}

// cancelPreviewBuilds cancels any queued or running builds in the preview
// environment so a newer head commit or close replaces an in-flight build
// promptly (ADR 0139, section 1).
func (h *Handler) cancelPreviewBuilds(ctx context.Context, p store.Preview) {
	if h.builds == nil || p.EnvironmentID == "" {
		return
	}
	var buildIDs []string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		seen := map[string]bool{}
		addBuilds := func(list []store.Build) {
			for i := range list {
				if (list[i].State == store.BuildQueued || list[i].State == store.BuildBuilding) && !seen[list[i].ID] {
					seen[list[i].ID] = true
					buildIDs = append(buildIDs, list[i].ID)
				}
			}
		}
		if p.ChangeID != "" {
			if list, err := tx.ListBuilds(ctx, store.BuildFilter{ChangeIDs: []string{p.ChangeID}, Limit: 20}); err == nil {
				addBuilds(list)
			}
		}
		if svcs, err := tx.ListResources(ctx, p.EnvironmentID, "service"); err == nil {
			for i := range svcs {
				if list, err := tx.ListBuilds(ctx, store.BuildFilter{ResourceID: svcs[i].ID, Limit: 5}); err == nil {
					addBuilds(list)
				}
			}
		}
		return nil
	})
	for _, bid := range buildIDs {
		if _, err := h.builds.CancelBuild(ctx, connect.NewRequest(&dockwellv1.CancelBuildRequest{Id: bid})); err != nil {
			h.logger.DebugContext(ctx, "could not cancel superseded preview build",
				slog.String("preview", p.ID), slog.String("build", bid), slog.String("error", err.Error()))
		}
	}
}

// enqueuePreviewCheckRun writes a durable preview check run transition to
// ci_status_outbox and wakes the cistatus worker (ADR 0139, section 6).
func (h *Handler) enqueuePreviewCheckRun(ctx context.Context, p store.Preview, state, summary string) {
	if p.PullRequest == 0 || p.BaseRepositoryID == 0 {
		return
	}
	commit := cmp.Or(p.HeadCommit, p.Commit)
	if state == store.CIStatusHealthy || state == store.CIStatusApplying || state == store.CIStatusFailed {
		commit = cmp.Or(p.Commit, p.HeadCommit)
	}
	if commit == "" || p.EnvironmentID == "" || p.Generation == 0 {
		return
	}
	var srcEnvName string
	var repoName string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		if r, err := tx.GetResourceByID(ctx, p.SourceEnvironmentID); err == nil && r.Spec != nil {
			srcEnvName = r.Name
			var env resourcev1.Environment
			if proto.Unmarshal(r.Spec, &env) == nil {
				repoName = env.GetPreviews().GetRepositoryName()
			}
		}
		return nil
	})
	var instID int64
	if h.gh != nil {
		if resolved, _, err := h.gh.ResolvePreviewRepo(ctx, p.ProjectID, p.BaseRepositoryID, 0); err == nil && resolved != nil {
			instID = resolved.InstallationID
			if repoName == "" {
				repoName = resolved.FullName
			}
		}
	}
	previewURL := ""
	if len(p.URLs) > 0 {
		previewURL = p.URLs[0]
	}
	detailsURL := ""
	if h.panelURL != nil {
		base := strings.TrimRight(strings.TrimSpace(h.panelURL()), "/")
		if base != "" {
			detailsURL = base + "/projects/" + p.ProjectID
		}
	}
	var enqueued bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		enqueued, err = tx.EnqueuePreviewCIStatus(ctx, store.PreviewCIStatusOrigin{
			PreviewID:      p.ID,
			EnvironmentID:  p.EnvironmentID,
			Environment:    p.EnvironmentName,
			SourceEnvID:    p.SourceEnvironmentID,
			SourceEnvName:  srcEnvName,
			ProjectID:      p.ProjectID,
			RepositoryID:   p.BaseRepositoryID,
			Repository:     cmp.Or(p.RepositoryID, repoName),
			InstallationID: instID,
			Generation:     p.Generation,
			Commit:         commit,
			State:          state,
			PreviewURL:     previewURL,
			DetailsURL:     detailsURL,
			Summary:        summary,
		}, int32(dockwellv1.DeployProvider_DEPLOY_PROVIDER_GITHUB_ACTIONS), h.now())
		return err
	}); err != nil {
		h.logger.WarnContext(ctx, "could not enqueue preview check run",
			slog.String("preview", p.ID), slog.String("state", state), slog.String("error", err.Error()))
	}
	if enqueued && h.ciStatus != nil {
		h.ciStatus.Wake()
	}
}

func forkStepUpTarget(previewID, commit string) string {
	return previewID + ":" + commit
}

func forkStepUpNeeded(err error, target string) error {
	cerr := authapi.ReasonError(connect.CodePermissionDenied, err, authapi.ReasonNeedsStepUp)
	if d, derr := connect.NewErrorDetail(&dockwellv1.StepUpNeeded{
		Action: dockwellv1.StepUpAction_STEP_UP_ACTION_APPROVE_FORK_PREVIEW,
		Target: target,
	}); derr == nil {
		cerr.AddDetail(d)
	}
	return cerr
}

func previewLaneKey(sourceEnvID string, pr uint32, fallbackID string) string {
	if pr > 0 {
		return fmt.Sprintf("pr:%s:%d", sourceEnvID, pr)
	}
	return "prv:" + fallbackID
}

func isHexCommit(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}
