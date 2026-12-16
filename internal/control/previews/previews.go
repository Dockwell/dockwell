// SPDX-License-Identifier: AGPL-3.0-only

// Package previews serves dockwell.v1.PreviewService: branch previews opened
// by hand, pull request previews from GitHub, durable and periodic
// reconciliation, commit-bound approvals with fork passkey step-up, capability
// generations, preview rules, concurrency limits, collision checks, tombstones,
// and automatic TTL expiry (ADR 0139, slices 1 & 2).
package previews

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/github"
	"github.com/dockwell/dockwell/internal/control/gitproviders"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// Actions written to the audit log (EventKind EVENT_KIND_PREVIEW).
const (
	ActionSlept                = "preview.slept"
	ActionWoke                 = "preview.woke"
	ActionOpened               = "preview.opened"
	ActionRedeployed           = "preview.redeployed"
	ActionClosed               = "preview.closed"
	ActionExpired              = "preview.expired"
	ActionPolicyPlanned        = "preview.policy_planned"
	ActionApproved             = "preview.approved"
	ActionRevoked              = "preview.authorization_revoked"
	ActionValueShared          = "preview.value_shared"
	ActionValueUnshared        = "preview.value_unshared"
	ActionGitHubLinked         = "preview.github_linked"
	ActionGitHubUnlinked       = "preview.github_unlinked"
	ActionSharedValuesStripped = "preview.shared_values_stripped"
)

// Actions lists every preview audit action for Activity filtering.
var Actions = []string{
	ActionSlept, ActionWoke, ActionOpened, ActionRedeployed, ActionClosed, ActionExpired,
	ActionPolicyPlanned, ActionApproved, ActionRevoked,
	ActionValueShared, ActionValueUnshared, ActionGitHubLinked, ActionGitHubUnlinked,
	ActionSharedValuesStripped,
}

// Told is the JSON audit detail recorded for preview events.
type Told struct {
	PreviewID           string `json:"preview_id,omitempty"`
	EnvironmentID       string `json:"environment_id,omitempty"`
	EnvironmentName     string `json:"environment_name,omitempty"`
	SourceEnvironmentID string `json:"source_environment_id,omitempty"`
	PullRequest         uint32 `json:"pull_request,omitempty"`
	Branch              string `json:"branch,omitempty"`
	Commit              string `json:"commit,omitempty"`
	Generation          uint32 `json:"generation,omitempty"`
	Capabilities        string `json:"capabilities,omitempty"`
	Reason              string `json:"reason,omitempty"`
	ChangeID            string `json:"change_id,omitempty"`
}

// GitHubResolver resolves verified GitHub App installations for pull request
// previews (implemented by gitproviders.Handler).
type GitHubResolver interface {
	ResolvePreviewRepo(ctx context.Context, projectID string, repoID, preferredInstallationID int64) (*gitproviders.PreviewRepoTarget, bool, error)
	ResolvePreviewRepoByName(ctx context.Context, projectID, raw string) (*gitproviders.PreviewRepoTarget, bool, error)
}

// BuildCanceller cancels in-flight builds for a replaced or closed preview commit.
type BuildCanceller interface {
	CancelBuild(context.Context, *connect.Request[dockwellv1.CancelBuildRequest]) (*connect.Response[dockwellv1.CancelBuildResponse], error)
}

// StatusWaker nudges the ci_status_outbox worker after enqueuing a preview check run.
type StatusWaker interface {
	Wake()
}

// Handler implements dockwell.v1.PreviewService and runs preview expiry and
// durable pull request reconciliation.
type Handler struct {
	sleep     previewSync
	changes   *changes.Handler
	engine    *revision.Engine
	db        *store.DB
	auth      *auth.Service
	gh        GitHubResolver
	ghAuth    GitHubUserAuthResolver
	builds    BuildCanceller
	ciStatus  StatusWaker
	panelURL  func() string
	logger    *slog.Logger
	Now       func() time.Time
	SlotGrace time.Duration

	wakeReconcile chan struct{}
	laneMu        sync.Mutex
	lanes         map[string]*sync.Mutex
	oauthMu       sync.Mutex
	oauthStates   map[string]pendingGitHubLink
	revokeMu      sync.Mutex
	revokeBackoff map[string]revokeRetryState
}

var _ dockwellv1connect.PreviewServiceHandler = (*Handler)(nil)

// New returns a PreviewService handler.
func New(ch *changes.Handler, engine *revision.Engine, db *store.DB, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		changes:       ch,
		engine:        engine,
		db:            db,
		logger:        logger,
		wakeReconcile: make(chan struct{}, 1),
		sleep:         newPreviewSync(),
		lanes:         map[string]*sync.Mutex{},
		revokeBackoff: map[string]revokeRetryState{},
	}
}

// SetAuth configures passkey step-up verification for fork PR approvals.
func (h *Handler) SetAuth(a *auth.Service) { h.auth = a }

// SetGitHub configures GitHub App installation lookup for PR previews.
func (h *Handler) SetGitHub(g GitHubResolver) { h.gh = g }

// SetGitHubUserAuth configures GitHub App user-authorization lookup for linking GitHub accounts.
func (h *Handler) SetGitHubUserAuth(r GitHubUserAuthResolver) { h.ghAuth = r }

// SetBuilds configures build cancellation when a newer commit replaces an in-flight build.
func (h *Handler) SetBuilds(b BuildCanceller) { h.builds = b }

// SetCIStatus configures the outbox waker for preview check runs.
func (h *Handler) SetCIStatus(w StatusWaker) { h.ciStatus = w }

// SetPanelURL configures the panel base URL for check run details links.
func (h *Handler) SetPanelURL(fn func() string) { h.panelURL = fn }

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Handler) lockLane(key string) func() {
	h.laneMu.Lock()
	m, ok := h.lanes[key]
	if !ok {
		m = &sync.Mutex{}
		h.lanes[key] = m
	}
	h.laneMu.Unlock()
	m.Lock()
	return m.Unlock
}

// ListPreviews returns previews for a project or source environment, newest first.
func (h *Handler) ListPreviews(ctx context.Context, req *connect.Request[dockwellv1.ListPreviewsRequest]) (*connect.Response[dockwellv1.ListPreviewsResponse], error) {
	m := req.Msg
	var filter store.PreviewFilter
	filter.IncludeClosed = m.GetIncludeClosed()
	var tree scope.Tree
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		tree, err = scope.Load(ctx, tx)
		return err
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if m.GetProject() != "" || m.GetEnvironment() != "" {
		if m.GetEnvironment() != "" {
			p, e, err := tree.Resolve(m.GetProject(), m.GetEnvironment())
			if err != nil {
				return nil, mapScopeErr(err)
			}
			filter.ProjectID = p.ID
			filter.SourceEnvironmentID = e.ID
		} else {
			p, err := tree.Project(m.GetProject())
			if err != nil {
				return nil, mapScopeErr(err)
			}
			filter.ProjectID = p.ID
		}
	}
	var rows []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		rows, err = tx.ListPreviews(ctx, filter)
		return err
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	caller, hasCaller := place.CallerFrom(ctx)
	out := make([]*dockwellv1.Preview, 0, len(rows))
	for i := range rows {
		p := rows[i]
		if hasCaller && place.Holds(caller.Grants, place.Place{Project: p.ProjectID}) == "" {
			continue
		}
		p = h.syncState(ctx, p)
		out = append(out, h.enrichedPreviewProto(ctx, p, tree))
	}
	resp := &dockwellv1.ListPreviewsResponse{Previews: out}
	// Populate the active policy, slot count, editor health, and GitHub App
	// permission status when scoped to a project or environment (ADR 0139).
	if filter.ProjectID != "" {
		var (
			srcEnvID     string
			srcEnvName   string
			srcProtected bool
			policy       *resourcev1.PreviewPolicy
			editorWarn   string
			activeCount  int
			certUnconf   bool
		)
		_ = h.db.View(ctx, func(tx *store.Tx) error {
			activeCount, _ = tx.CountActivePreviews(ctx, filter.ProjectID)
			_, srcEnv, srcSpec, err := resolveSourceEnv(ctx, tx, tree, filter.ProjectID, filter.SourceEnvironmentID)
			if err != nil {
				return err
			}
			srcEnvID = srcEnv.ID
			srcEnvName = srcEnv.Name
			srcProtected = srcEnv.Protected
			if pol := srcSpec.GetPreviews(); pol != nil {
				policy = proto.CloneOf(pol)
				if pol.GetEnabled() {
					if gerr := revision.CheckPreviewEditorGrants(ctx, tx, filter.ProjectID, srcProtected, pol); gerr != nil {
						editorWarn = gerr.Error()
					}
				}
			}
			return nil
		})
		if policy != nil && policy.GetEnabled() && h.engine != nil {
			certUnconf = h.engine.PreviewWildcardCertUnconfirmed(ctx, filter.ProjectID, policy)
		}
		resp.SourceEnvironmentId = srcEnvID
		resp.SourceEnvironmentName = srcEnvName
		resp.Policy = policy
		resp.EditorWarning = editorWarn
		resp.WildcardCertUnconfirmed = certUnconf
		// L6: do not reveal shared_value_count to callers who cannot read source values.
		if srcEnvID != "" && h.engine != nil && (!hasCaller || callerCanReadSourceValues(caller, filter.ProjectID, srcProtected)) {
			if n := h.engine.CountActivePreviewSharedValues(ctx, srcEnvID); n > 0 {
				resp.SharedValueCount = uint32(n) //nolint:gosec // bounded by policy shared_value_ids length
			}
		}
		if activeCount > 0 {
			resp.ActiveCount = uint32(activeCount)
		}
		if policy != nil && policy.GetEnabled() && policy.GetRepositoryId() > 0 && h.gh != nil {
			if resolved, hasPRPerm, err := h.gh.ResolvePreviewRepo(ctx, filter.ProjectID, policy.GetRepositoryId(), 0); err == nil && resolved != nil {
				if !hasPRPerm {
					resp.PullRequestsPermissionMissing = true
					resp.PermissionsUrl = resolved.PermissionsURL
				}
				if !github.HasPullRequestsWrite(resolved.Permissions) {
					resp.PullRequestsWriteMissing = true
					if resp.PermissionsUrl == "" {
						resp.PermissionsUrl = resolved.PermissionsURL
					}
				}
			}
		}
	}
	return connect.NewResponse(resp), nil
}

// GetPreview returns one preview by ID, environment ID, or environment name.
func (h *Handler) GetPreview(ctx context.Context, req *connect.Request[dockwellv1.GetPreviewRequest]) (*connect.Response[dockwellv1.GetPreviewResponse], error) {
	p, tree, err := h.findPreview(ctx, req.Msg.GetId(), req.Msg.GetProject(), "")
	if err != nil {
		return nil, err
	}
	p = h.syncState(ctx, p)
	return connect.NewResponse(&dockwellv1.GetPreviewResponse{Preview: h.enrichedPreviewProto(ctx, p, tree)}), nil
}

// OpenPreview plans a new branch preview from a source environment, or opens a
// fresh generation for a pull request by hand (ADR 0139).
func (h *Handler) OpenPreview(ctx context.Context, req *connect.Request[dockwellv1.OpenPreviewRequest]) (*connect.Response[dockwellv1.OpenPreviewResponse], error) {
	m := req.Msg
	if m.GetPullRequest() > 0 {
		return h.openPullRequestPreview(ctx, m)
	}
	branch := strings.TrimSpace(m.GetBranch())
	if branch == "" {
		return nil, authapi.Invalid(errors.New("name the Git branch to preview, such as feature/login"))
	}
	who := actorFrom(ctx)
	var tree scope.Tree
	var proj scope.Project
	var srcEnv scope.Environment
	var srcSpec *resourcev1.Environment
	var nextGen uint32
	var activeCount int
	var openInProj []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		tree, err = scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		proj, srcEnv, srcSpec, err = resolveSourceEnv(ctx, tx, tree, m.GetProject(), m.GetEnvironment())
		if err != nil {
			return err
		}
		if srcSpec.GetPreviews() == nil || !srcSpec.GetPreviews().GetEnabled() {
			return authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("previews are not enabled on %s. Configure preview rules on %s first with previews rules", srcEnv.Name, srcEnv.Name),
				"previews_disabled")
		}
		openInProj, err = tx.ListPreviews(ctx, store.PreviewFilter{ProjectID: proj.ID, IncludeClosed: false})
		if err != nil {
			return err
		}
		latest, err := tx.LatestPreviewGeneration(ctx, srcEnv.ID, branch, 0)
		if err != nil {
			return err
		}
		nextGen = latest + 1
		return nil
	}); err != nil {
		return nil, mapScopeErr(err)
	}
	// Sync any open previews in this project first so a preview whose close
	// change already applied frees its slot immediately before enforcing limits.
	for i := range openInProj {
		_ = h.syncState(ctx, openInProj[i])
	}
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		activeCount, err = tx.CountActivePreviews(ctx, proj.ID)
		return err
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	policy := srcSpec.GetPreviews()
	maxPreviews := int(policy.GetMaxPreviews())
	if maxPreviews <= 0 {
		maxPreviews = revision.DefaultPreviewMaxCount
	}
	ttlDays := int(policy.GetTtlDays())
	if ttlDays <= 0 {
		ttlDays = revision.DefaultPreviewTTLDays
	}
	now := h.now()

	// Fast pre-check before Git resolution; re-checked atomically inside the
	// write transaction below so concurrent opens cannot bypass the limit.
	if activeCount >= maxPreviews {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("project %s already has %d active previews (limit %d), so a new preview cannot open. Close an existing preview or raise max_previews to free a slot", proj.Name, activeCount, maxPreviews),
			"preview_limit_reached")
	}

	plan, res, err := h.engine.PlanPreviewOpen(ctx, revision.PreviewOpenRequest{
		ProjectID:           proj.ID,
		SourceEnvironmentID: srcEnv.ID,
		Branch:              branch,
		Generation:          nextGen,
		Summary:             m.GetSummary(),
		By:                  who,
	})
	if err != nil {
		return nil, mapEngineErr(err)
	}

	expires := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
	rec := store.Preview{
		ID:                  id.New(id.Preview),
		ProjectID:           proj.ID,
		SourceEnvironmentID: srcEnv.ID,
		EnvironmentID:       res.EnvironmentID,
		EnvironmentName:     res.EnvironmentName,
		RepositoryID:        res.RepositoryID,
		Branch:              res.Branch,
		Commit:              res.Commit,
		HeadCommit:          res.Commit,
		Generation:          nextGen,
		State:               store.PreviewWaiting,
		Capabilities:        "deploy",
		URLs:                res.URLs,
		ChangeID:            plan.Change,
		CreatedAt:           now,
		ExpiresAt:           &expires,
	}
	var countAtInsert int
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var cerr error
		countAtInsert, cerr = tx.CreatePreviewWithLimit(ctx, rec, maxPreviews)
		if cerr != nil {
			return cerr
		}
		return h.recordEvent(ctx, tx, ActionOpened, rec, "", who)
	}); err != nil {
		// Discard the planned open change so a failed insert never leaves an orphan.
		_ = h.engine.Discard(ctx, plan.Change, who)
		if errors.Is(err, store.ErrPreviewLimitReached) {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("project %s already has %d active previews (limit %d), so a new preview cannot open. Close an existing preview or raise max_previews to free a slot", proj.Name, countAtInsert, maxPreviews),
				"preview_limit_reached")
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	chProto, err := h.changeProto(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.OpenPreviewResponse{
		Preview: h.enrichedPreviewProto(ctx, rec, tree),
		Change:  chProto,
	}), nil
}

// RedeployPreview resolves the preview's branch again and plans updating it to
// the newly pinned commit.
func (h *Handler) RedeployPreview(ctx context.Context, req *connect.Request[dockwellv1.RedeployPreviewRequest]) (*connect.Response[dockwellv1.RedeployPreviewResponse], error) {
	who := actorFrom(ctx)
	rec, tree, err := h.findPreview(ctx, req.Msg.GetId(), req.Msg.GetProject(), "")
	if err != nil {
		return nil, err
	}
	unlock := h.lockLane(previewLaneKey(rec.SourceEnvironmentID, rec.PullRequest, rec.ID))
	defer unlock()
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
			fmt.Errorf("preview %s is %s and cannot be redeployed. Open a new preview generation instead", rec.EnvironmentName, rec.State),
			"preview_closed")
	}
	if rec.State == store.PreviewClosing || rec.State == store.PreviewTeardownBlocked {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("preview %s is being torn down, so it can't be redeployed: a redeploy would replace its teardown and leave it running. Apply or discard the teardown first, then open the branch again", rec.EnvironmentName),
			"preview_closing")
	}
	// Pull request previews always deploy through ApprovePreview bound to one
	// exact commit and capability set (ADR 0139, section 7).
	if rec.PullRequest > 0 {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("pull request preview %s deploys only commits authorized with previews approve. Approve the commit to deploy it", rec.EnvironmentName),
			revision.PreviewReasonNeedsApproval)
	}
	plan, res, err := h.engine.PlanPreviewRedeploy(ctx, revision.PreviewRedeployRequest{
		PreviewEnvID: rec.EnvironmentID,
		Summary:      req.Msg.GetSummary(),
		By:           who,
	})
	if err != nil {
		return nil, mapEngineErr(err)
	}
	origState, origChangeID := rec.State, rec.ChangeID
	now := h.now()
	ttlDays := h.policyTTLDays(ctx, rec.SourceEnvironmentID)
	expires := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
	rec.Commit = res.Commit
	rec.HeadCommit = res.Commit
	rec.URLs = res.URLs
	rec.ChangeID = plan.Change
	rec.WaitingReason = ""
	rec.WaitingReasonCode = ""
	rec.ExpiresAt = &expires
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, rec, origState, origChangeID)
		if uerr != nil || !updated {
			return uerr
		}
		return h.recordEvent(ctx, tx, ActionRedeployed, rec, "", who)
	}); err != nil {
		_ = h.engine.Discard(ctx, plan.Change, who)
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if !updated {
		_ = h.engine.Discard(ctx, plan.Change, who)
		return nil, authapi.ReasonError(connect.CodeAborted,
			fmt.Errorf("preview %s changed state while planning the redeploy, so the redeploy was discarded. Refresh the preview and try again", rec.EnvironmentName),
			"preview_state_changed")
	}
	chProto, err := h.changeProto(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.RedeployPreviewResponse{
		Preview: h.enrichedPreviewProto(ctx, rec, tree),
		Change:  chProto,
	}), nil
}

// ClosePreview plans tearing down a preview environment and everything its
// provenance created. Closing a preview that is already closing returns its
// existing teardown plan instead of planning a duplicate.
func (h *Handler) ClosePreview(ctx context.Context, req *connect.Request[dockwellv1.ClosePreviewRequest]) (*connect.Response[dockwellv1.ClosePreviewResponse], error) {
	who := actorFrom(ctx)
	rec, tree, err := h.findPreview(ctx, req.Msg.GetId(), req.Msg.GetProject(), "")
	if err != nil {
		return nil, err
	}
	unlock := h.lockLane(previewLaneKey(rec.SourceEnvironmentID, rec.PullRequest, rec.ID))
	defer unlock()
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
			fmt.Errorf("preview %s is already %s", rec.EnvironmentName, rec.State),
			"preview_closed")
	}
	// Idempotent double-close: return the existing teardown change instead of
	// planning another teardown and leaving the first pending.
	if (rec.State == store.PreviewClosing || rec.State == store.PreviewTeardownBlocked) && rec.ChangeID != "" {
		chProto, err := h.changeProto(ctx, rec.ChangeID)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&dockwellv1.ClosePreviewResponse{
			Preview: h.enrichedPreviewProto(ctx, rec, tree),
			Change:  chProto,
		}), nil
	}

	origState, origChangeID := rec.State, rec.ChangeID
	// If the preview never created an environment (its open change was never applied
	// or it was waiting for initial approval), discard any pending change and write
	// the closed tombstone immediately.
	var envLive bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, rec.EnvironmentID)
		envLive = err == nil && r.Spec != nil
		return nil
	})
	now := h.now()
	if !envLive {
		h.cancelPreviewBuilds(ctx, rec)
		if rec.ChangeID != "" {
			if derr := h.engine.Discard(ctx, rec.ChangeID, who); derr != nil {
				h.logger.DebugContext(ctx, "discarding pending preview open change on close",
					slog.String("preview", rec.ID), slog.String("change", rec.ChangeID), slog.String("error", derr.Error()))
			}
		}
		rec.State = store.PreviewClosed
		rec.CloseReason = "closed"
		rec.ClosedAt = &now
		rec.WaitingReason = ""
		rec.WaitingReasonCode = ""
		var updated bool
		if err := h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, rec, origState, origChangeID)
			if uerr != nil || !updated {
				return uerr
			}
			return h.recordEvent(ctx, tx, ActionClosed, rec, "closed", who)
		}); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if !updated {
			return nil, authapi.ReasonError(connect.CodeAborted,
				fmt.Errorf("preview %s changed state while closing. Refresh the preview and try again", rec.EnvironmentName),
				"preview_state_changed")
		}
		h.enqueuePreviewCheckRun(ctx, rec, store.CIStatusDiscarded, "Preview closed.")
		h.syncPreviewComment(ctx, rec)
		go h.promoteWaitingForSlot(context.WithoutCancel(ctx), rec.ProjectID)
		return connect.NewResponse(&dockwellv1.ClosePreviewResponse{Preview: h.enrichedPreviewProto(ctx, rec, tree)}), nil
	}

	h.cancelPreviewBuilds(ctx, rec)
	plan, err := h.engine.PlanPreviewTeardown(ctx, revision.PreviewTeardownRequest{
		PreviewEnvID: rec.EnvironmentID,
		Generation:   rec.Generation,
		Reason:       "closed",
		Summary:      req.Msg.GetSummary(),
		By:           who,
	})
	if err != nil {
		return nil, mapEngineErr(err)
	}
	rec.State = store.PreviewClosing
	rec.CloseReason = "closed"
	rec.ChangeID = plan.Change
	if !plan.PreviewTeardown && plan.PreviewTeardownInfo != nil && plan.PreviewTeardownInfo.BlockedReason != "" {
		rec.State = store.PreviewTeardownBlocked
		rec.WaitingReason = plan.PreviewTeardownInfo.BlockedReason
		rec.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
	} else {
		rec.WaitingReason = ""
		rec.WaitingReasonCode = ""
	}
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, rec, origState, origChangeID)
		if uerr != nil || !updated {
			return uerr
		}
		return h.recordEvent(ctx, tx, ActionClosed, rec, "closed", who)
	}); err != nil {
		_ = h.engine.Discard(ctx, plan.Change, who)
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if !updated {
		_ = h.engine.Discard(ctx, plan.Change, who)
		return nil, authapi.ReasonError(connect.CodeAborted,
			fmt.Errorf("preview %s changed state while planning the close, so the close plan was discarded. Refresh the preview and try again", rec.EnvironmentName),
			"preview_state_changed")
	}
	chProto, err := h.changeProto(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	go h.watchChangeCompletion(context.WithoutCancel(ctx), rec.ID, plan.Change)
	return connect.NewResponse(&dockwellv1.ClosePreviewResponse{
		Preview: h.enrichedPreviewProto(ctx, rec, tree),
		Change:  chProto,
	}), nil
}

// PlanPreviewPolicy plans enabling, updating, or disabling preview rules on a
// source environment, creating the zone's shared wildcard certificate in the
// same plan when needed (ADR 0139, section 4).
func (h *Handler) PlanPreviewPolicy(ctx context.Context, req *connect.Request[dockwellv1.PlanPreviewPolicyRequest]) (*connect.Response[dockwellv1.PlanPreviewPolicyResponse], error) {
	who := actorFrom(ctx)
	m := req.Msg
	var (
		proj         scope.Project
		srcEnv       scope.Environment
		srcRec       store.Resource
		srcSpec      *resourcev1.Environment
		orgID        string
		serverID     string
		providerName string
		certEdit     *revision.Edit
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		orgID = tree.Organization.ID
		proj, srcEnv, srcSpec, err = resolveSourceEnv(ctx, tx, tree, m.GetProject(), m.GetId())
		if err != nil {
			return err
		}
		if srcSpec.GetPreview() != nil {
			return authapi.Invalid(fmt.Errorf("environment %s is a preview environment and cannot hold preview rules. Choose a regular source environment", srcEnv.Name))
		}
		srcRec, err = tx.GetResourceByID(ctx, srcEnv.ID)
		if err != nil {
			return err
		}
		if !m.GetEnabled() {
			return nil
		}
		// Resolve server by ID or name (default to the only server if one exists).
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		wantSrv := strings.TrimSpace(m.GetServer())
		switch {
		case wantSrv == "" && len(servers) == 1:
			serverID = servers[0].ID
		case wantSrv == "":
			return authapi.Invalid(errors.New("choose which server runs previews"))
		default:
			for i := range servers {
				if servers[i].ID == wantSrv || servers[i].Name == wantSrv {
					serverID = servers[i].ID
					break
				}
			}
			if serverID == "" {
				return authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("server %s was not found", wantSrv), "not_found")
			}
		}
		zone := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(m.GetZone())), ".")
		if err := revision.CheckPreviewZoneName(zone); err != nil {
			return authapi.Invalid(err)
		}
		// Resolve DNS provider: required for previews (ADR 0139, section 4).
		providers, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		wantProv := strings.TrimSpace(m.GetDnsProvider())
		var matchedProv []store.Resource
		for _, p := range providers {
			if p.Spec == nil {
				continue
			}
			if wantProv != "" {
				if p.Name == wantProv || p.ID == wantProv {
					matchedProv = append(matchedProv, p)
				}
			} else {
				matchedProv = append(matchedProv, p)
			}
		}
		if len(matchedProv) == 0 {
			return authapi.ReasonError(connect.CodeFailedPrecondition,
				errors.New("previews require a connected DNS provider for the preview zone and wildcard certificate. Connect a DNS provider first"),
				"dns_provider_required")
		}
		if len(matchedProv) > 1 && wantProv == "" {
			return authapi.Invalid(errors.New("multiple DNS providers exist; pass dns_provider to choose which one serves the preview zone"))
		}
		providerName = matchedProv[0].Name

		// Ensure a shared wildcard certificate for *.<zone> covers this project in the same plan.
		wildcard := "*." + zone
		certs, err := tx.ListKind(ctx, string(certificate.Kind))
		if err != nil {
			return err
		}
		var covered bool
		for _, c := range certs {
			if c.Spec == nil {
				continue
			}
			var cs resourcev1.DnsCertificate
			if proto.Unmarshal(c.Spec, &cs) != nil {
				continue
			}
			domains := cs.GetDomains()
			exactWildcard := len(domains) == 1 && strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(domains[0]), "."), wildcard)
			if exactWildcard && cs.GetDnsProvider() == providerName {
				if slices.Contains(cs.GetProjects(), proj.ID) {
					covered = true
					break
				}
				updated := proto.CloneOf(&cs)
				updated.Projects = append(slices.Clone(updated.Projects), proj.ID)
				certEdit = &revision.Edit{
					Ref:  resource.Ref{Kind: certificate.Kind, Scope: orgID, Name: c.Name},
					Spec: updated,
					Base: c.Revision,
				}
				covered = true
				break
			}
		}
		if !covered {
			certName := previewCertName(zone)
			certEdit = &revision.Edit{
				Ref: resource.Ref{Kind: certificate.Kind, Scope: orgID, Name: certName},
				Spec: &resourcev1.DnsCertificate{
					Domains:     []string{wildcard},
					DnsProvider: providerName,
					Projects:    []string{proj.ID},
				},
			}
		}
		return nil
	}); err != nil {
		return nil, mapScopeErr(err)
	}

	// Resolve GitHub repository ID / name when configuring PR previews.
	repoID := m.GetRepositoryId()
	repoName := strings.TrimSpace(m.GetRepository())
	if m.GetEnabled() && (repoID > 0 || repoName != "") && h.gh != nil {
		var (
			resolved *gitproviders.PreviewRepoTarget
			err      error
		)
		if repoID > 0 {
			resolved, _, err = h.gh.ResolvePreviewRepo(ctx, proj.ID, repoID, 0)
		} else {
			resolved, _, err = h.gh.ResolvePreviewRepoByName(ctx, proj.ID, repoName)
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if resolved == nil {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
				errors.New("no connected GitHub App installation reaching this project lists that repository. Install the GitHub App on the repository first"),
				"github_repo_not_reached")
		}
		repoID = resolved.RepositoryID
		repoName = resolved.FullName
	}

	selection := m.GetSelection()
	label := strings.TrimSpace(m.GetLabel())
	if selection == resourcev1.PreviewSelection_PREVIEW_SELECTION_UNSPECIFIED && repoID > 0 {
		if label != "" {
			selection = resourcev1.PreviewSelection_PREVIEW_SELECTION_LABEL
		} else {
			selection = resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL
		}
	}
	if selection == resourcev1.PreviewSelection_PREVIEW_SELECTION_LABEL && label == "" {
		return nil, authapi.Invalid(errors.New("name the label required to open pull request previews"))
	}

	ttlDays := m.GetTtlDays()
	if ttlDays == 0 {
		ttlDays = revision.DefaultPreviewTTLDays
	}
	maxPreviews := m.GetMaxPreviews()
	if maxPreviews == 0 {
		maxPreviews = revision.DefaultPreviewMaxCount
	}
	// EditorUserId and EditorGrants are left empty here so internal/revision
	// stamps the authenticated caller as the effective editor with their grants.
	policy := &resourcev1.PreviewPolicy{
		Enabled:        m.GetEnabled(),
		Server:         serverID,
		Zone:           strings.TrimSuffix(strings.ToLower(strings.TrimSpace(m.GetZone())), "."),
		TtlDays:        ttlDays,
		MaxPreviews:    maxPreviews,
		SleepAfter:     cmp.Or(m.GetSleepAfter(), "30m"),
		MemoryGib:      cmp.Or(m.GetMemoryGib(), 4),
		DnsProvider:    providerName,
		RepositoryId:   repoID,
		RepositoryName: repoName,
		Selection:      selection,
		Label:          label,
		IncludeDrafts:  m.GetIncludeDrafts(),
		Seed:           m.GetSeed(),
		SeedLimitGib:   m.GetSeedLimitGib(),
	}
	nextEnv := proto.CloneOf(srcSpec)
	nextEnv.Previews = policy

	edits := []revision.Edit{{
		Ref:  resource.Ref{Kind: scope.EnvironmentKind, Scope: proj.ID, Name: srcEnv.Name},
		Spec: nextEnv,
		Base: srcRec.Revision,
	}}
	if certEdit != nil {
		edits = append(edits, *certEdit)
	}
	summary := strings.TrimSpace(m.GetSummary())
	if summary == "" {
		if m.GetEnabled() {
			summary = fmt.Sprintf("Configure preview rules on %s (%s)", srcEnv.Name, policy.Zone)
		} else {
			summary = "Disable previews on " + srcEnv.Name
		}
	}
	var notes []revision.Note
	if policy.GetEnabled() {
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var err error
			notes, err = h.engine.PreviewPolicyNotes(ctx, tx, edits[0].Ref, srcEnv.ID, policy)
			return err
		}); err != nil {
			return nil, mapEngineErr(err)
		}
	}
	plan, err := h.engine.Propose(ctx, revision.Proposal{
		Summary: summary,
		Actor:   who.Actor,
		Via:     who.Via,
		Notes:   notes,
		Edits:   edits,
	})
	if err != nil {
		return nil, mapEngineErr(err)
	}
	chProto, err := h.changeProto(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanPreviewPolicyResponse{
		Change: chProto,
		Policy: policy,
	}), nil
}

func (h *Handler) findPreview(ctx context.Context, rawID, project, envRef string) (store.Preview, scope.Tree, error) {
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return store.Preview{}, scope.Tree{}, authapi.Invalid(errors.New("name the preview by ID, environment name, or pull request number"))
	}
	var rec store.Preview
	var tree scope.Tree
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		tree, err = scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rawID, id.Preview+"_") {
			rec, err = tx.GetPreview(ctx, rawID)
			return err
		}
		if strings.HasPrefix(rawID, id.Environment+"_") {
			rec, err = tx.GetPreviewByEnvironment(ctx, rawID)
			return err
		}
		var projID, srcEnvID string
		if envRef != "" {
			p, e, err := tree.Resolve(project, envRef)
			if err != nil {
				return err
			}
			projID, srcEnvID = p.ID, e.ID
		} else if project != "" {
			p, err := tree.Project(project)
			if err != nil {
				return err
			}
			projID = p.ID
		}
		// Allow addressing a PR preview by its pull request number ("482" or "#482").
		prNumStr := strings.TrimPrefix(rawID, "#")
		prNum, prErr := strconv.ParseUint(prNumStr, 10, 32)
		list, err := tx.ListPreviews(ctx, store.PreviewFilter{ProjectID: projID, SourceEnvironmentID: srcEnvID, IncludeClosed: true})
		if err != nil {
			return err
		}
		caller, hasCaller := place.CallerFrom(ctx)
		for i := range list {
			p := &list[i]
			if hasCaller && place.Holds(caller.Grants, place.Place{Project: p.ProjectID}) == "" {
				continue
			}
			if p.EnvironmentName == rawID || (prErr == nil && prNum > 0 && uint64(p.PullRequest) == prNum) {
				rec = *p
				return nil
			}
		}
		return store.ErrNotFound
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Preview{}, scope.Tree{}, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("preview %s was not found", rawID), "not_found")
		}
		return store.Preview{}, scope.Tree{}, mapScopeErr(err)
	}
	if caller, ok := place.CallerFrom(ctx); ok && place.Holds(caller.Grants, place.Place{Project: rec.ProjectID}) == "" {
		return store.Preview{}, scope.Tree{}, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("preview %s was not found", rawID), "not_found")
	}
	return rec, tree, nil
}

// syncState reconciles a preview row's state against its latest revision change.
func (h *Handler) syncState(ctx context.Context, p store.Preview) store.Preview {
	if p.ChangeID == "" || store.PreviewIsClosed(p.State) {
		return p
	}
	var c store.Change
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		c, err = tx.GetChange(ctx, p.ChangeID)
		return err
	}); err != nil {
		return p
	}
	origState, origChangeID := p.State, p.ChangeID
	changed := false
	isTeardown := p.State == store.PreviewClosing || p.State == store.PreviewTeardownBlocked || p.CloseReason != ""
	var checkState, checkSummary string
	if isTeardown {
		if c.State == store.ChangeApplied {
			if p.CloseReason == "expired" {
				p.State = store.PreviewExpired
			} else {
				p.State = store.PreviewClosed
			}
			at := h.now()
			if !c.AppliedAt.IsZero() {
				at = c.AppliedAt
			}
			p.ClosedAt = &at
			p.SharedStripOwed = false
			p.StripChangeID = ""
			// Preserve credential_revoke_failed waiting reason written by teardown (L3).
			if p.WaitingReasonCode != "credential_revoke_failed" {
				p.WaitingReason = ""
				p.WaitingReasonCode = ""
			}
			changed = true
			checkState = store.CIStatusDiscarded
			checkSummary = "Preview closed."
		}
	} else {
		var strippedSharedValues bool
		switch p.State {
		case store.PreviewWaiting, store.PreviewDeploying, store.PreviewActive:
			switch c.State {
			case store.ChangeApplying:
				if p.State != store.PreviewDeploying {
					p.State = store.PreviewDeploying
					changed = true
				}
			case store.ChangeApplied:
				isStrip := p.StripChangeID != "" && c.ID == p.StripChangeID
				if p.State != store.PreviewActive || (!isStrip && p.DeployedAt == nil) {
					p.State = store.PreviewActive
					if !isStrip {
						at := c.CreatedAt
						if !c.AppliedAt.IsZero() {
							at = c.AppliedAt
						}
						p.DeployedAt = &at
						ttl := h.policyTTLDays(ctx, p.SourceEnvironmentID)
						exp := at.Add(time.Duration(ttl) * 24 * time.Hour)
						p.ExpiresAt = &exp
						checkState = store.CIStatusHealthy
					}
					if p.HeadCommit == "" || p.HeadCommit == p.Commit {
						p.WaitingReason = ""
						p.WaitingReasonCode = ""
					}
					changed = true
				}
				// H1 (decision 2): clear SharedStripOwed ONLY when the recorded
				// StripChangeID itself is observed applied, never when another
				// change applies or while a strip is still applying.
				if isStrip {
					clearStripPlanWarning(&p)
					p.Capabilities = dropSharedValuesCap(p.Capabilities)
					p.SharedStripOwed = false
					p.StripChangeID = ""
					strippedSharedValues = true
					changed = true
				}
			case store.ChangeFailed:
				if p.State == store.PreviewDeploying {
					if p.StripChangeID != "" && c.ID == p.StripChangeID {
						// H1: leave StripChangeID and SharedStripOwed set so
						// stripOnePreviewSharedValues tears down the preview instead
						// of restoring shared values.
						p.State = store.PreviewWaiting
						p.WaitingReasonCode = "shared_values_strip_failed"
						p.WaitingReason = "Shared values could not be removed from this preview. Dockwell is closing the preview."
						changed = true
					} else {
						p.State = store.PreviewWaiting
						p.WaitingReasonCode = "deploy_failed"
						p.WaitingReason = "The preview deploy failed. Review the change log and try again."
						changed = true
						checkState = store.CIStatusFailed
						checkSummary = "Preview deploy failed."
					}
				}
			}
		}
		if strippedSharedValues {
			sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				return h.recordEvent(ctx, tx, ActionSharedValuesStripped, p, "source_protected", sys)
			})
		}
	}
	if changed {
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var err error
			updated, err = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			if err != nil {
				return err
			}
			if updated && store.PreviewIsClosed(p.State) {
				return tx.DeleteSetting(ctx, sleepKey(p.EnvironmentID))
			}
			if !updated {
				if fresh, ferr := tx.GetPreview(ctx, p.ID); ferr == nil {
					p = fresh
				}
			}
			return nil
		})
		if updated {
			h.sleep.refresh()
		}
		if updated && checkState != "" && p.PullRequest > 0 {
			h.enqueuePreviewCheckRun(ctx, p, checkState, checkSummary)
		}
		if updated && p.PullRequest > 0 {
			h.syncPreviewComment(ctx, p)
		}
		if updated && isTeardown && store.PreviewIsClosed(p.State) {
			go h.promoteWaitingForSlot(context.WithoutCancel(ctx), p.ProjectID)
		}
	}
	return p
}

func (h *Handler) policyTTLDays(ctx context.Context, sourceEnvID string) int {
	ttl := revision.DefaultPreviewTTLDays
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, sourceEnvID)
		if err == nil && r.Spec != nil {
			var env resourcev1.Environment
			if proto.Unmarshal(r.Spec, &env) == nil && env.GetPreviews().GetTtlDays() > 0 {
				ttl = int(env.GetPreviews().GetTtlDays())
			}
		}
		return nil
	})
	return ttl
}

func (h *Handler) recordEvent(ctx context.Context, tx *store.Tx, action string, p store.Preview, reason string, who revision.By) error {
	detail, _ := json.Marshal(Told{
		PreviewID:           p.ID,
		EnvironmentID:       p.EnvironmentID,
		EnvironmentName:     p.EnvironmentName,
		SourceEnvironmentID: p.SourceEnvironmentID,
		PullRequest:         p.PullRequest,
		Branch:              p.Branch,
		Commit:              p.Commit,
		Generation:          p.Generation,
		Capabilities:        p.Capabilities,
		Reason:              reason,
		ChangeID:            p.ChangeID,
	})
	return tx.RecordEvent(ctx, store.Event{
		ID:      id.New(id.Event),
		At:      h.now(),
		Actor:   cmp.Or(who.Actor, revision.SystemActor),
		Action:  action,
		Surface: cmp.Or(who.Via, revision.ViaAPI),
		Detail:  string(detail),
	})
}

func (h *Handler) changeProto(ctx context.Context, changeID string) (*dockwellv1.Change, error) {
	if h.changes == nil {
		return &dockwellv1.Change{Id: changeID}, nil
	}
	res, err := h.changes.GetChange(ctx, connect.NewRequest(&dockwellv1.GetChangeRequest{Id: changeID}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetChange(), nil
}

func resolveSourceEnv(ctx context.Context, tx *store.Tx, tree scope.Tree, project, envRef string) (scope.Project, scope.Environment, *resourcev1.Environment, error) {
	if envRef != "" {
		p, e, err := tree.Resolve(project, envRef)
		if err != nil {
			return scope.Project{}, scope.Environment{}, nil, err
		}
		r, err := tx.GetResourceByID(ctx, e.ID)
		if err != nil {
			return scope.Project{}, scope.Environment{}, nil, err
		}
		spec := &resourcev1.Environment{}
		if err := proto.Unmarshal(r.Spec, spec); err != nil {
			return scope.Project{}, scope.Environment{}, nil, err
		}
		return p, e, spec, nil
	}
	p, err := tree.Project(project)
	if err != nil {
		return scope.Project{}, scope.Environment{}, nil, err
	}
	// Prefer an environment with previews enabled, then "staging", then the only open environment.
	var staging *scope.Environment
	var openEnvs []scope.Environment
	for i := range p.Environments {
		e := p.Environments[i]
		r, err := tx.GetResourceByID(ctx, e.ID)
		if err != nil || r.Spec == nil {
			continue
		}
		spec := &resourcev1.Environment{}
		if proto.Unmarshal(r.Spec, spec) != nil || spec.GetPreview() != nil {
			continue
		}
		if spec.GetPreviews().GetEnabled() {
			return p, e, spec, nil
		}
		if e.Name == "staging" {
			ec := e
			staging = &ec
		}
		if !e.Protected {
			openEnvs = append(openEnvs, e)
		}
	}
	var chosen *scope.Environment
	switch {
	case staging != nil:
		chosen = staging
	case len(openEnvs) == 1:
		chosen = &openEnvs[0]
	case len(p.Environments) == 1:
		chosen = &p.Environments[0]
	default:
		return scope.Project{}, scope.Environment{}, nil, &scope.ChoiceError{Level: scope.EnvironmentKind, Project: p.Name}
	}
	r, err := tx.GetResourceByID(ctx, chosen.ID)
	if err != nil {
		return scope.Project{}, scope.Environment{}, nil, err
	}
	spec := &resourcev1.Environment{}
	if err := proto.Unmarshal(r.Spec, spec); err != nil {
		return scope.Project{}, scope.Environment{}, nil, err
	}
	return p, *chosen, spec, nil
}

func previewCertName(zone string) string {
	var b strings.Builder
	b.WriteString("preview-")
	for _, r := range strings.ToLower(zone) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.TrimRight(b.String(), "-")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}

func actorFrom(ctx context.Context) revision.By {
	if p, ok := authapi.PrincipalFrom(ctx); ok {
		via := revision.ViaPanel
		if p.Token != nil {
			via = revision.ViaAPI
		}
		return revision.By{Actor: p.Actor(), Via: via}
	}
	return revision.By{Actor: revision.SystemActor, Via: revision.ViaAPI}
}

func mapScopeErr(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	if errors.Is(err, scope.ErrNotFound) {
		return authapi.ReasonError(connect.CodeNotFound, err, "not_found")
	}
	var choice *scope.ChoiceError
	if errors.As(err, &choice) {
		return authapi.Invalid(err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func mapEngineErr(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	var block *revision.PreviewBlockError
	if errors.As(err, &block) {
		return authapi.ReasonError(connect.CodeFailedPrecondition, block, block.Code)
	}
	switch {
	case errors.Is(err, revision.ErrOffline):
		return authapi.ReasonError(connect.CodeUnavailable, err, "server_offline")
	case errors.Is(err, revision.ErrPreviewAgentOutdated):
		return authapi.ReasonError(connect.CodeFailedPrecondition, err, "agent_outdated")
	case errors.Is(err, revision.ErrPreviewCollision):
		return authapi.ReasonError(connect.CodeFailedPrecondition, err, "preview_collision")
	case errors.Is(err, revision.ErrPreviewTeardownBlocked):
		return authapi.ReasonError(connect.CodeFailedPrecondition, err, "preview_teardown_blocked")
	case errors.Is(err, revision.ErrNotFound):
		return authapi.ReasonError(connect.CodeNotFound, err, "not_found")
	case errors.Is(err, revision.ErrInvalid):
		return authapi.Invalid(err)
	case errors.Is(err, revision.ErrAlreadyExists):
		return authapi.ReasonError(connect.CodeAlreadyExists, err, "already_exists")
	case errors.Is(err, revision.ErrNeedsRole), errors.Is(err, revision.ErrOutOfReach):
		return authapi.ReasonError(connect.CodePermissionDenied, err, authapi.ReasonNeedsRole)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func (h *Handler) enrichedPreviewProto(ctx context.Context, p store.Preview, tree scope.Tree) *dockwellv1.Preview {
	out := previewProto(p, tree)
	if h.db == nil || p.ID == "" {
		return out
	}
	targetCommit := cmp.Or(p.HeadCommit, p.Commit)
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		seeds, err := tx.PreviewSeeds(ctx, p.EnvironmentID)
		if err != nil {
			return err
		}
		for _, s := range seeds {
			result := &dockwellv1.PreviewSeed{Service: s.Service}
			if s.Result == "external_database" {
				result.Service = strings.TrimPrefix(s.Service, "link/")
			}
			switch s.Result {
			case "verified":
				result.BackupId = s.BackupID
				result.TakenAt = timestamppb.New(s.TakenAt)
			case "":
				result.Pending = true
			default:
				result.EmptyReason = s.Result
			}
			out.Seed = append(out.Seed, result)
		}
		if !store.PreviewIsClosed(p.State) {
			if state, err := readSleep(ctx, tx, p.EnvironmentID); err == nil {
				out.Asleep = state.GetAsleep()
				out.LastRequest = state.GetLastRequest()
				out.SleepsAt = state.GetSleepsAt()
				out.SleepReason = state.GetSleepReason()
				out.SleepExitCode = state.GetSleepExitCode()
				out.SleepRequiredBytes = state.GetSleepRequiredBytes()
				out.SleepAllocationGib = state.GetSleepAllocationGib()
			}
		}
		a, err := tx.LatestPreviewAuthorization(ctx, p.ID, p.Generation, targetCommit)
		if err == nil {
			out.AuthorizedCommit = a.Commit
			out.AuthorizedBy = a.AuthorizerActor
			out.AuthorizedById = a.AuthorizerUserID
			out.AuthorizationRevoked = a.RevokedAt != nil
		}
		return nil
	})
	return out
}

func previewProto(p store.Preview, tree scope.Tree) *dockwellv1.Preview {
	out := &dockwellv1.Preview{
		Id:                  p.ID,
		ProjectId:           p.ProjectID,
		SourceEnvironmentId: p.SourceEnvironmentID,
		EnvironmentId:       p.EnvironmentID,
		EnvironmentName:     p.EnvironmentName,
		RepositoryId:        p.RepositoryID,
		PullRequest:         p.PullRequest,
		PullRequestTitle:    p.PullRequestTitle,
		PullRequestAuthor:   p.PullRequestAuthor,
		PullRequestUrl:      p.PullRequestURL,
		Fork:                p.IsFork(),
		BaseRepositoryId:    p.BaseRepositoryID,
		HeadRepositoryId:    p.HeadRepositoryID,
		Branch:              p.Branch,
		Commit:              p.Commit,
		HeadCommit:          cmp.Or(p.HeadCommit, p.Commit),
		HeadPushedBy:        p.HeadPushedBy,
		Generation:          p.Generation,
		State:               stateProto(p.State),
		Capabilities:        store.SplitPreviewCapabilities(p.Capabilities),
		Urls:                slices.Clone(p.URLs),
		WaitingReason:       p.WaitingReason,
		WaitingReasonCode:   p.WaitingReasonCode,
		CloseReason:         p.CloseReason,
		ChangeId:            p.ChangeID,
		CheckRunUrl:         p.CheckRunURL,
		CommentId:           p.CommentID,
		CommentUrl:          p.CommentURL,
		ChangedFiles:        slices.Clone(p.ChangedFiles),
		CreatedAt:           timestamppb.New(p.CreatedAt),
	}
	if p.DeployedAt != nil {
		out.DeployedAt = timestamppb.New(*p.DeployedAt)
	}
	if p.ExpiresAt != nil {
		out.ExpiresAt = timestamppb.New(*p.ExpiresAt)
	}
	if p.ClosedAt != nil {
		out.ClosedAt = timestamppb.New(*p.ClosedAt)
	}
	for _, proj := range tree.Projects {
		if proj.ID == p.ProjectID {
			out.ProjectName = proj.Name
			for _, e := range proj.Environments {
				if e.ID == p.SourceEnvironmentID {
					out.SourceEnvironmentName = e.Name
				}
			}
			break
		}
	}
	return out
}

func stateProto(s string) dockwellv1.PreviewState {
	switch s {
	case store.PreviewWaiting, store.PreviewTeardownBlocked:
		return dockwellv1.PreviewState_PREVIEW_STATE_WAITING
	case store.PreviewDeploying:
		return dockwellv1.PreviewState_PREVIEW_STATE_DEPLOYING
	case store.PreviewActive:
		return dockwellv1.PreviewState_PREVIEW_STATE_ACTIVE
	case store.PreviewClosing:
		return dockwellv1.PreviewState_PREVIEW_STATE_CLOSING
	case store.PreviewClosed:
		return dockwellv1.PreviewState_PREVIEW_STATE_CLOSED
	case store.PreviewExpired:
		return dockwellv1.PreviewState_PREVIEW_STATE_EXPIRED
	default:
		return dockwellv1.PreviewState_PREVIEW_STATE_UNSPECIFIED
	}
}
