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

// errApprovalRaced rolls back an approval whose preview changed between the
// read and the write in the same transaction.
var errApprovalRaced = errors.New("preview changed while approving")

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
		case "deploy", "shared-values":
		case "seed":
			return nil, authapi.Invalid(errors.New("database seeding is not available yet; only deploy and shared-values can be granted in this release"))
		default:
			return nil, authapi.Invalid(fmt.Errorf("unknown preview capability %q; only deploy and shared-values are supported", c))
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
			fmt.Errorf("preview %s is closing and cannot be approved. Wait for teardown to finish, then open a new preview generation if needed", rec.EnvironmentName),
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
		if !h.teardownAutomatic(ctx, rec, "capabilities_changed") {
			giveBack()
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("could not start teardown of existing preview generation %s before changing capabilities. Close %s first and approve again", rec.EnvironmentName, rec.EnvironmentName),
				"teardown_failed")
		}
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
			CommentID:           rec.CommentID,
			CommentURL:          rec.CommentURL,
			CreatedAt:           now,
			ExpiresAt:           &exp,
			GithubClosedAt:      rec.GithubClosedAt,
			GithubUpdatedAt:     rec.GithubUpdatedAt,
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
		GithubClosedAt:      rec.GithubClosedAt,
		GithubUpdatedAt:     rec.GithubUpdatedAt,
		CreatedAt:           now,
	}

	maxPreviews := int(srcSpec.GetPreviews().GetMaxPreviews())
	if maxPreviews <= 0 {
		maxPreviews = revision.DefaultPreviewMaxCount
	}
	var (
		limitReached bool
		reservedSlot bool
		staleClosed  bool
	)
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.LockPreviewProject(ctx, rec.ProjectID); err != nil {
			return err
		}
		fresh, gerr := tx.GetPreview(ctx, rec.ID)
		if gerr != nil {
			return gerr
		}
		if store.PreviewIsClosed(fresh.State) || fresh.State == store.PreviewClosing || fresh.State == store.PreviewTeardownBlocked {
			staleClosed = true
			rec = fresh
			return nil
		}
		origState, origChangeID := fresh.State, fresh.ChangeID
		rec = fresh
		rec.Capabilities = normCaps
		rec.HeadCommit = commit

		if err := tx.CreatePreviewAuthorization(ctx, authRec); err != nil {
			return err
		}

		// Atomically reserve a preview slot in the same write transaction that
		// records the authorization when this preview doesn't already hold one
		// (ADR 0139, section 5).
		alreadyHoldsSlot := envLive || rec.Commit != "" || rec.ChangeID != ""
		if !alreadyHoldsSlot {
			activeCount, cerr := tx.CountActivePreviews(ctx, rec.ProjectID)
			if cerr != nil {
				return cerr
			}
			if activeCount >= maxPreviews {
				limitReached = true
				rec.State = store.PreviewWaiting
				rec.WaitingReasonCode = revision.PreviewReasonLimitReached
				rec.WaitingReason = fmt.Sprintf("Waiting for a preview slot (%d of %d in use). Close an existing preview or raise the limit.", activeCount, maxPreviews)
			} else {
				reservedSlot = true
				rec.State = store.PreviewDeploying
				rec.Commit = commit
				reservedAt := now
				rec.SlotReservedAt = &reservedAt
				rec.WaitingReason = ""
				rec.WaitingReasonCode = ""
			}
		}

		ok, uerr := tx.UpdatePreviewIf(ctx, rec, origState, origChangeID)
		if uerr != nil {
			return uerr
		}
		if !ok {
			// Roll back so the authorization recorded above doesn't outlive
			// an approval the caller is told to retry.
			return errApprovalRaced
		}
		return h.recordEvent(ctx, tx, ActionApproved, rec, "approved", who)
	}); errors.Is(err, errApprovalRaced) {
		staleClosed = true
	} else if err != nil {
		giveBack()
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if staleClosed {
		giveBack()
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("preview %s changed state or was closed while approving. Refresh the preview list and try again", rec.EnvironmentName),
			"preview_closed")
	}
	if limitReached {
		h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, rec.WaitingReason)
		h.syncPreviewComment(ctx, rec)
		return connect.NewResponse(&dockwellv1.ApprovePreviewResponse{
			Preview: h.enrichedPreviewProto(ctx, rec, tree),
		}), nil
	}

	// Cancel any in-flight build of an earlier commit in this preview lane.
	h.cancelPreviewBuilds(ctx, rec)

	// Deploy the exact authorized commit through the policy-scoped principal
	// with transactional boundary rechecks (ADR 0139, section 7).
	updatedRec, changeID, err := h.deployAuthorized(ctx, rec, authRec, srcRec, srcSpec.GetPreviews(), srcProtected, envLive, reservedSlot, who)
	if err != nil {
		var block *revision.PreviewBlockError
		if errors.As(err, &block) {
			return connect.NewResponse(&dockwellv1.ApprovePreviewResponse{
				Preview: h.enrichedPreviewProto(ctx, updatedRec, tree),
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

	// Re-read inside the lane lock before modifying state.
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		fresh, gerr := tx.GetPreview(ctx, rec.ID)
		if gerr == nil {
			rec = fresh
		}
		return gerr
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	origState, origChangeID := rec.State, rec.ChangeID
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
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, rec, origState, origChangeID)
			return uerr
		})
		if updated {
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, rec.WaitingReason)
		}
	}
	return connect.NewResponse(&dockwellv1.RevokePreviewAuthorizationResponse{
		Preview: h.enrichedPreviewProto(ctx, rec, tree),
	}), nil
}

// deployAuthorized plans and starts deploying an authorized PR commit using
// the policy-scoped principal and transactional PreviewDeployGuard recheck.
// When reservedSlot is true, the caller already atomically reserved a preview
// slot in the database (State=PreviewDeploying, Commit=authRec.Commit), and
// deployAuthorized releases that slot if planning or Start fails.
func (h *Handler) deployAuthorized(
	ctx context.Context,
	rec store.Preview,
	authRec store.PreviewAuthorization,
	srcRec store.Resource,
	policy *resourcev1.PreviewPolicy,
	srcProtected bool,
	envLive bool,
	reservedSlot bool,
	who revision.By,
) (store.Preview, string, error) {
	origState, origChangeID := rec.State, rec.ChangeID

	releaseSlot := func(wantState, wantChangeID, code, msg string) {
		rec.State = store.PreviewWaiting
		rec.WaitingReasonCode = code
		rec.WaitingReason = msg
		if reservedSlot && !envLive {
			rec.Commit = ""
			rec.ChangeID = ""
		}
		rec.SlotReservedAt = nil
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, rec, wantState, wantChangeID)
			return uerr
		})
		if updated && reservedSlot && !envLive {
			go h.promoteWaitingForSlot(context.WithoutCancel(ctx), rec.ProjectID)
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
			releaseSlot(origState, origChangeID, revision.PreviewReasonCollision, err.Error())
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, rec.WaitingReason)
			h.syncPreviewComment(ctx, rec)
			return rec, "", nil
		}
		var block *revision.PreviewBlockError
		if errors.As(err, &block) {
			releaseSlot(origState, origChangeID, block.Code, block.Message)
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, block.Message)
			h.syncPreviewComment(ctx, rec)
			return rec, "", block
		}
		releaseSlot(origState, origChangeID, "deploy_failed", err.Error())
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
	rec.SlotReservedAt = nil
	rec.WaitingReason = ""
	rec.WaitingReasonCode = ""
	rec.ExpiresAt = &expires
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, rec, origState, origChangeID)
		return uerr
	}); err != nil || !updated {
		_ = h.engine.Discard(scopedCtx, plan.Change, who)
		if reservedSlot && !envLive && updated {
			go h.promoteWaitingForSlot(context.WithoutCancel(ctx), rec.ProjectID)
		}
		if err != nil {
			return rec, "", err
		}
		return rec, "", authapi.ReasonError(connect.CodeAborted,
			fmt.Errorf("preview %s changed state while planning the deploy. Refresh the preview list and try again", rec.EnvironmentName),
			"preview_state_changed")
	}

	// Start runs commitOwned (including transactional VerifyPreviewDeployGuard
	// inside e.db.Revise) synchronously before dispatching agent steps.
	if err := h.engine.Start(scopedCtx, plan.Change, who); err != nil {
		_ = h.engine.Discard(scopedCtx, plan.Change, who)
		var block *revision.PreviewBlockError
		if errors.As(err, &block) {
			releaseSlot(store.PreviewDeploying, plan.Change, block.Code, block.Message)
			h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusQueued, block.Message)
			return rec, plan.Change, block
		}
		releaseSlot(store.PreviewDeploying, plan.Change, "deploy_failed", err.Error())
		return rec, plan.Change, err
	}

	h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusApplying, fmt.Sprintf("Deploying commit %s.", shortSHA(rec.Commit)))
	h.syncPreviewComment(ctx, rec)
	// Watch for the change to finish so preview state and check run transition
	// promptly without waiting for the next expiry pass or panel poll.
	go h.watchChangeCompletion(context.WithoutCancel(ctx), rec.ID, plan.Change)
	return rec, plan.Change, nil
}

// promoteWaitingForSlot deploys the oldest authorized preview waiting for a
// slot (limit_reached) in projectID once a slot becomes free (ADR 0139, section 5).
func (h *Handler) promoteWaitingForSlot(ctx context.Context, projectID string) {
	if projectID == "" {
		return
	}
	var waiting []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		waiting, err = tx.ListWaitingPreviewsByReason(ctx, projectID, revision.PreviewReasonLimitReached)
		return err
	}); err != nil || len(waiting) == 0 {
		return
	}
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	for i := range waiting {
		if ctx.Err() != nil {
			return
		}
		cand := waiting[i]
		unlock := h.lockLane(previewLaneKey(cand.SourceEnvironmentID, cand.PullRequest, cand.ID))
		stop := h.tryPromoteOneWaiting(ctx, cand.ID, sys)
		unlock()
		if stop {
			return
		}
	}
}

// tryPromoteOneWaiting attempts to atomically reserve a slot and deploy one
// oldest waiting limit_reached preview. Returns stop=true when the project's
// preview limit is full again.
func (h *Handler) tryPromoteOneWaiting(ctx context.Context, previewID string, sys revision.By) (stop bool) {
	var (
		rec          store.Preview
		authRec      store.PreviewAuthorization
		srcRec       store.Resource
		srcSpec      resourcev1.Environment
		srcProtected bool
		envLive      bool
		reserved     bool
	)
	err := h.db.Update(ctx, func(tx *store.Tx) error {
		fresh, err := tx.GetPreview(ctx, previewID)
		if err != nil {
			return err
		}
		if err := tx.LockPreviewProject(ctx, fresh.ProjectID); err != nil {
			return err
		}
		fresh, err = tx.GetPreview(ctx, previewID)
		if err != nil {
			return err
		}
		if fresh.State != store.PreviewWaiting || fresh.WaitingReasonCode != revision.PreviewReasonLimitReached {
			return nil
		}
		src, serr := tx.GetResourceByID(ctx, fresh.SourceEnvironmentID)
		if serr != nil || src.Spec == nil {
			return nil //nolint:nilerr // source environment gone or unconfigured; skip promotion
		}
		if uerr := proto.Unmarshal(src.Spec, &srcSpec); uerr != nil {
			return nil //nolint:nilerr // unreadable policy spec; skip promotion
		}
		pol := srcSpec.GetPreviews()
		if pol == nil || !pol.GetEnabled() {
			return nil
		}
		srcProtected = scope.ProtectedSpec(src.Name, src.Spec)
		if gerr := revision.CheckPreviewEditorGrants(ctx, tx, fresh.ProjectID, srcProtected, pol); gerr != nil {
			return nil //nolint:nilerr // editor grant no longer holds; skip promotion
		}
		targetCommit := cmp.Or(fresh.HeadCommit, fresh.Commit)
		if targetCommit == "" {
			return nil
		}
		a, aerr := tx.LatestPreviewAuthorization(ctx, fresh.ID, fresh.Generation, targetCommit)
		if aerr != nil || a.RevokedAt != nil || a.PolicyRevision != src.Revision {
			return nil //nolint:nilerr // no valid authorization for current policy revision; skip promotion
		}
		if fresh.IsFork() && !a.ForkPasskeyVerified {
			return nil
		}
		if revision.GithubClosedAfter(fresh.GithubClosedAt, a.GithubClosedAt, a.GithubUpdatedAt) {
			return nil
		}
		caps := store.SplitPreviewCapabilities(a.Capabilities)
		if gerr := revision.CheckPreviewAuthorizerGrants(ctx, tx, fresh.ProjectID, srcProtected, a.AuthorizerUserID, caps); gerr != nil {
			return nil //nolint:nilerr // authorizer grant no longer holds; skip promotion
		}
		if envRec, eerr := tx.GetResourceByID(ctx, fresh.EnvironmentID); eerr == nil && envRec.Spec != nil {
			envLive = true
		}
		maxPreviews := int(pol.GetMaxPreviews())
		if maxPreviews <= 0 {
			maxPreviews = revision.DefaultPreviewMaxCount
		}
		activeCount, err := tx.CountActivePreviews(ctx, fresh.ProjectID)
		if err != nil {
			return err
		}
		if !envLive && fresh.Commit == "" && fresh.ChangeID == "" && activeCount >= maxPreviews {
			stop = true
			return nil
		}
		origState, origChangeID := fresh.State, fresh.ChangeID
		fresh.State = store.PreviewDeploying
		fresh.Commit = a.Commit
		reservedAt := h.now()
		fresh.SlotReservedAt = &reservedAt
		fresh.WaitingReason = ""
		fresh.WaitingReasonCode = ""
		ok, err := tx.UpdatePreviewIf(ctx, fresh, origState, origChangeID)
		if err != nil || !ok {
			return err
		}
		rec = fresh
		authRec = a
		srcRec = src
		reserved = true
		return nil
	})
	if err != nil || !reserved {
		return stop
	}
	_, _, _ = h.deployAuthorized(ctx, rec, authRec, srcRec, srcSpec.GetPreviews(), srcProtected, envLive, !envLive, sys)
	return false
}

func (h *Handler) watchChangeCompletion(parent context.Context, previewID, changeID string) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	// Subscribe before reading the store so a completion between Start and
	// Watch is never missed.
	updates := h.engine.Watch(ctx, changeID)
	check := func() bool {
		var ch store.Change
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var cerr error
			ch, cerr = tx.GetChange(ctx, changeID)
			return cerr
		}); err != nil {
			return true
		}
		if ch.State != store.ChangeApplying && ch.State != store.ChangePlanned {
			var p store.Preview
			if err := h.db.View(ctx, func(tx *store.Tx) error {
				var perr error
				p, perr = tx.GetPreview(ctx, previewID)
				return perr
			}); err == nil {
				p = h.syncState(ctx, p)
				// H1: if source became protected while this deploy was applying, or if a
				// recorded strip change just failed, drive strip/teardown immediately.
				if (p.SharedStripOwed || p.StripChangeID != "") && !store.PreviewIsClosed(p.State) && p.State != store.PreviewClosing {
					go func() {
						unlock := h.lockLane(previewLaneKey(p.SourceEnvironmentID, p.PullRequest, p.ID))
						defer unlock()
						h.stripOnePreviewSharedValues(context.WithoutCancel(parent), p.ID, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic})
					}()
				}
			}
			return true
		}
		return false
	}
	if check() {
		return
	}
	safety := time.NewTicker(15 * time.Second)
	defer safety.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-updates:
			if !ok {
				if ctx.Err() != nil {
					return
				}
				updates = h.engine.Watch(ctx, changeID)
			}
			if check() {
				return
			}
		case <-safety.C:
			if check() {
				return
			}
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
			errors.New("GitHub App integration is not available on this server. Connect a GitHub App in Settings, Integrations first"),
			"no_github_app")
	}
	resolved, hasPRPerm, err := h.gh.ResolvePreviewRepo(ctx, proj.ID, pol.GetRepositoryId(), 0)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if resolved == nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("no connected GitHub App installation reaches this repository. Install the GitHub App on the repository and grant it access to this project"),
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
			fmt.Errorf("could not read pull request #%d from GitHub: %w. Check that the pull request exists and the GitHub App can reach GitHub, then try again", m.GetPullRequest(), err),
			"github_not_reached")
	}
	if pr.State != "open" {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("pull request #%d is %s on GitHub, so a preview cannot open for it. Reopen the pull request first", m.GetPullRequest(), pr.State),
			"pr_closed")
	}
	files, _, _ := resolved.App.ListPullRequestFiles(ctx, resolved.InstallationID, resolved.RepositoryID, resolved.FullName, pr.Number)

	unlock := h.lockLane(previewLaneKey(srcEnv.ID, m.GetPullRequest(), ""))
	defer unlock()

	// Refuse starting a new generation while an earlier generation for this PR
	// is still live, so merge/close never leaves an orphaned generation running.
	var (
		existing    store.Preview
		hasExisting bool
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var lerr error
		existing, lerr = tx.LatestPreviewForPR(ctx, srcEnv.ID, m.GetPullRequest())
		if errors.Is(lerr, store.ErrNotFound) {
			return nil
		}
		if lerr != nil {
			return lerr
		}
		hasExisting = true
		return nil
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if hasExisting {
		existing = h.syncState(ctx, existing)
		if !store.PreviewIsClosed(existing.State) {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("pull request #%d already has an open preview (%s). Close #%d first before opening a new generation", m.GetPullRequest(), existing.EnvironmentName, m.GetPullRequest()),
				"preview_already_open")
		}
	}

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
