// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// ErrPreviewAgentOutdated means the server chosen for previews runs an agent
// without Hello.preview_storage support (ADR 0139).
var ErrPreviewAgentOutdated = errors.New("the preview server's agent does not support preview storage isolation")

// SetPreviewStorage tells the engine which connected servers advertise
// Hello.preview_storage (ADR 0139). Nil assumes every server supports it (for
// local engine tests that don't configure a separate agent table).
func (e *Engine) SetPreviewStorage(fn func(server string) bool) { e.previewStorage = fn }

// PreviewOpenRequest describes opening a new preview generation from a source environment.
type PreviewOpenRequest struct {
	ProjectID           string
	SourceEnvironmentID string
	PreviewEnvID        string // optional pre-allocated environment ID (used for PR previews)
	PreviewEnvName      string
	Branch              string
	PullRequest         uint32
	Generation          uint32
	BaseRepositoryID    int64
	HeadRepositoryID    int64
	PinnedCommit        string   // exact authorized commit SHA (skips branch resolution when set)
	Capabilities        []string // fixed capability set for this generation
	DeployGuard         *PreviewDeployGuard
	Summary             string
	By                  By
}

// PreviewRedeployRequest describes updating an existing preview generation to a
// newly resolved pinned commit on its branch, or to an exact authorized PR commit.
type PreviewRedeployRequest struct {
	PreviewEnvID     string
	Branch           string // updated head branch for PR redeploy (optional)
	BaseRepositoryID int64
	HeadRepositoryID int64
	PinnedCommit     string // exact authorized commit SHA (skips branch resolution when set)
	Capabilities     []string
	DeployGuard      *PreviewDeployGuard
	Summary          string
	By               By
}

// PreviewTeardownRequest describes tearing down a preview generation.
type PreviewTeardownRequest struct {
	PreviewEnvID string
	Generation   uint32
	Reason       string
	Summary      string
	By           By
}

// PreviewPlanResult returns the planner's outputs alongside the revision Plan.
type PreviewPlanResult struct {
	Seeds              []store.PreviewSeed
	EnvironmentID      string
	EnvironmentName    string
	RepositoryID       string
	Branch             string
	FullRef            string
	Commit             string
	URLs               []string
	OmittedServices    []string
	PendingCredentials map[string]string
	generatedPasswords []string
}

// previewProvenanceMeta is persisted on a preview open/redeploy Plan so
// commitOwned issues any scoped integration credentials at apply time (never at
// plan time) and writes preview_resources provenance atomically inside e.db.Revise.
type previewProvenanceMeta struct {
	GeneratedPasswords []string            `json:"generated_passwords,omitempty"`
	Seeds              []store.PreviewSeed `json:"seeds,omitempty"`
	EnvironmentID      string              `json:"environment_id"`
	Generation         uint32              `json:"generation"`
	Credentials        map[string]string   `json:"credentials,omitempty"`
	PendingCredentials map[string]string   `json:"pending_credentials,omitempty"`
}

// isPreviewScope reports whether envID is a preview environment (either already
// stored or being created in items), or previewOwned is true.
func isPreviewScope(ctx context.Context, tx *store.Tx, items []item, envID string, previewOwned bool) bool {
	if previewOwned {
		return true
	}
	if envID == "" {
		return false
	}
	for i := range items {
		if items[i].id == envID && items[i].ref.Kind == scope.EnvironmentKind {
			if es, ok := items[i].spec.(*resourcev1.Environment); ok && es.GetPreview() != nil {
				return true
			}
		}
	}
	_, ok := isPreviewEnvID(ctx, tx, envID)
	return ok
}

// checkEnginePreviewFields refuses any external edit that tries to forge
// engine-written preview fields or directly mutate a preview environment's
// resources (ADR 0139, section 2).
func (e *Engine) checkEnginePreviewFields(ctx context.Context, tx *store.Tx, ed *Edit, it *item) error {
	if ed.previewOwned || ed.Reverses {
		return nil
	}
	// Check engine-written fields on specs before Keep/Validate alter them.
	if ed.Spec != nil {
		switch s := ed.Spec.(type) {
		case *resourcev1.Environment:
			cur, _ := it.current.(*resourcev1.Environment)
			if s.GetPreview() != nil {
				if cur == nil || !proto.Equal(s.GetPreview(), cur.GetPreview()) {
					return fault.New(ErrInvalid, "Environment.preview is written by Dockwell when opening a preview and cannot be set or changed directly. Open a preview with previews open instead")
				}
			}
			if cur != nil && cur.GetPreview() != nil && s.GetProtection() == resourcev1.Protection_PROTECTION_PROTECTED {
				return fault.New(ErrInvalid, "a preview environment is always open and cannot be protected")
			}
			// Effective editor and shared_value_ids fields on Environment.previews are engine-written (ADR 0139, section 7).
			if pol := s.GetPreviews(); pol != nil {
				curPol := cur.GetPreviews()
				if pol.GetSeedLimitGib() > 20 {
					return fault.New(ErrInvalid, "preview backups cannot exceed 20 GiB")
				}
				if cmp.Or(pol.GetSeedLimitGib(), 2) != cmp.Or(curPol.GetSeedLimitGib(), 2) {
					caller, ok := place.CallerFrom(ctx)
					if !ok || store.RoleRank(place.Holds(caller.Grants, place.Place{Project: it.ref.Scope})) < store.RoleRank(store.RoleAdmin) {
						return fault.New(ErrInvalid, "only an admin can change the preview backup size limit")
					}
				}
				if len(pol.GetSharedValueIds()) > 0 {
					if curPol == nil || !slices.Equal(pol.GetSharedValueIds(), curPol.GetSharedValueIds()) {
						return fault.New(ErrInvalid, "PreviewPolicy.shared_value_ids is written by Dockwell via SharePreviewValue and cannot be set directly")
					}
				}
				if pol.GetEditorUserId() != "" || len(pol.GetEditorGrants()) > 0 {
					if curPol == nil || pol.GetEditorUserId() != curPol.GetEditorUserId() || !previewGrantsEqual(pol.GetEditorGrants(), curPol.GetEditorGrants()) {
						return fault.New(ErrInvalid, "PreviewPolicy.editor_user_id and editor_grants are written by Dockwell when saving preview rules and cannot be set directly")
					}
				}
				if pol.GetSelection() == resourcev1.PreviewSelection_PREVIEW_SELECTION_LABEL && strings.TrimSpace(pol.GetLabel()) == "" {
					return fault.New(ErrInvalid, "preview selection by label requires a non-empty label name")
				}
				// Preserve existing shared_value_ids when a policy edit leaves them out
				// (unless this edit transitions the environment from open to protected,
				// in which case open-made marks stop applying).
				cloned := proto.CloneOf(s)
				needsClone := false
				if len(cloned.Previews.GetSharedValueIds()) == 0 && curPol != nil && len(curPol.GetSharedValueIds()) > 0 {
					cloned.Previews.SharedValueIds = slices.Clone(curPol.GetSharedValueIds())
					needsClone = true
				}
				if cur != nil && !scope.Protected(it.ref.Name, cur) && scope.Protected(it.ref.Name, s) && len(cloned.Previews.GetSharedValueIds()) > 0 {
					var kept []string
					for _, mid := range cloned.Previews.GetSharedValueIds() {
						row, merr := tx.GetPreviewSharedValue(ctx, mid)
						if merr == nil && row.RevokedAt == nil && row.SourceProtected {
							kept = append(kept, mid)
						}
					}
					cloned.Previews.SharedValueIds = kept
					needsClone = true
				}
				configChanged := curPol == nil || previewPolicyConfigChanged(curPol, cloned.Previews)
				explicitSave := pol.GetEditorUserId() == "" && len(pol.GetEditorGrants()) == 0
				if configChanged || explicitSave {
					if caller, ok := place.CallerFrom(ctx); ok && caller.UserID != "" {
						cloned.Previews.EditorUserId = caller.UserID
						cloned.Previews.EditorGrants = SnapshotPreviewGrants(caller.Grants)
						needsClone = true
					} else if !configChanged && curPol != nil {
						cloned.Previews.EditorUserId = curPol.GetEditorUserId()
						cloned.Previews.EditorGrants = curPol.GetEditorGrants()
						needsClone = true
					}
				}
				if needsClone {
					ed.Spec = cloned
				}
			}
		case *resourcev1.Volume:
			cur, _ := it.current.(*resourcev1.Volume)
			if s.GetStorageIdentity() != "" {
				if cur == nil || s.GetStorageIdentity() != cur.GetStorageIdentity() {
					return fault.New(ErrInvalid, "Volume.storage_identity is written by Dockwell for preview volumes and cannot be set or changed directly")
				}
			}
		case *resourcev1.Service:
			cur, _ := it.current.(*resourcev1.Service)
			if s.GetSleepAfter() != "" && s.GetSleepAfter() != cur.GetSleepAfter() {
				return fault.New(ErrInvalid, "Service.sleep_after is written by Dockwell for preview services and cannot be changed directly")
			}
			if s.GetPreview() {
				if cur == nil || !cur.GetPreview() {
					return fault.New(ErrInvalid, "Service.preview is written by Dockwell for preview services and cannot be set directly")
				}
			}
		case *resourcev1.Route:
			cur, _ := it.current.(*resourcev1.Route)
			if s.GetPreview() {
				if cur == nil || !cur.GetPreview() {
					return fault.New(ErrInvalid, "Route.preview is written by Dockwell for preview routes and cannot be set directly")
				}
			}
		}
	}
	// Direct deletion of a preview environment outside the preview planner is refused.
	if ed.Ref.Kind == scope.EnvironmentKind && ed.Spec == nil {
		if cur, ok := it.current.(*resourcev1.Environment); ok && cur.GetPreview() != nil {
			return fault.New(ErrInvalid, "preview environment %s is managed by the preview planner and cannot be deleted directly. Close the preview instead", ed.Ref.Name)
		}
	}
	// Direct edits (create/update/delete) to any resource inside a preview environment are refused.
	if it.level == resource.LevelEnvironment {
		if envName, isPreview := isPreviewEnvID(ctx, tx, ed.Ref.Scope); isPreview {
			return fault.New(ErrInvalid, "resources in preview environment %s are managed by the preview planner, so direct edits are refused. Redeploy or Close the preview instead", envName)
		}
	}
	return nil
}

// PlanPreviewOpen builds and proposes a new preview generation from a source
// environment's allowlisted resources, pinning the branch's commit once (ADR 0139).
func (e *Engine) PlanPreviewOpen(ctx context.Context, req PreviewOpenRequest) (*Plan, *PreviewPlanResult, error) {
	if req.SourceEnvironmentID == "" || req.ProjectID == "" {
		return nil, nil, fault.New(ErrInvalid, "preview open requires a project and source environment")
	}
	if req.PullRequest == 0 && req.PinnedCommit == "" {
		branch, err := checkPreviewBranchName(req.Branch)
		if err != nil {
			return nil, nil, err
		}
		req.Branch = branch
	}
	if req.Generation == 0 {
		req.Generation = 1
	}

	if err := checkSeedGuard(req.DeployGuard, req.SourceEnvironmentID, req.PullRequest, req.Generation, req.BaseRepositoryID, req.HeadRepositoryID, req.PinnedCommit, req.Capabilities); err != nil {
		return nil, nil, err
	}
	var srcEnv store.Resource
	var srcSpec resourcev1.Environment
	var serverName string
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		if req.DeployGuard != nil {
			if err := VerifyPreviewDeployGuard(ctx, tx, req.DeployGuard); err != nil {
				return err
			}
		}
		var err error
		srcEnv, err = tx.GetResourceByID(ctx, req.SourceEnvironmentID)
		if err != nil {
			return fault.New(ErrInvalid, "source environment %s was not found", req.SourceEnvironmentID)
		}
		if srcEnv.Kind != string(scope.EnvironmentKind) || srcEnv.Spec == nil {
			return fault.New(ErrInvalid, "%s is not a live environment", req.SourceEnvironmentID)
		}
		if err := proto.Unmarshal(srcEnv.Spec, &srcSpec); err != nil {
			return fmt.Errorf("can't read source environment %s: %w", srcEnv.Name, err)
		}
		if srcSpec.GetPreview() != nil {
			return fault.New(ErrInvalid, "cannot open a preview from another preview environment %s. Choose a regular source environment", srcEnv.Name)
		}
		pol := srcSpec.GetPreviews()
		if pol == nil || !pol.GetEnabled() {
			return fault.New(ErrInvalid, "previews are not enabled on environment %s. Configure preview rules on %s first", srcEnv.Name, srcEnv.Name)
		}
		if srv, err := tx.GetServer(ctx, pol.GetServer()); err == nil {
			serverName = srv.Name
		} else {
			serverName = pol.GetServer()
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	policy := srcSpec.GetPreviews()
	if err := e.checkPreviewAgent(policy.GetServer(), serverName); err != nil {
		return nil, nil, err
	}

	previewEnvID := req.PreviewEnvID
	if previewEnvID == "" {
		previewEnvID = id.New(id.Environment)
	}
	edits, notes, res, err := e.buildPreviewAllowlist(ctx, buildPreviewInput{
		ProjectID:             req.ProjectID,
		SourceEnvID:           req.SourceEnvironmentID,
		SourceEnvName:         srcEnv.Name,
		SourceProtected:       scope.ProtectedSpec(srcEnv.Name, srcEnv.Spec),
		Policy:                policy,
		PreviewEnvID:          previewEnvID,
		PreviewEnvName:        req.PreviewEnvName,
		Branch:                strings.TrimSpace(req.Branch),
		PullRequest:           req.PullRequest,
		Generation:            req.Generation,
		BaseRepositoryID:      req.BaseRepositoryID,
		HeadRepositoryID:      req.HeadRepositoryID,
		PinnedCommit:          strings.TrimSpace(req.PinnedCommit),
		Capabilities:          req.Capabilities,
		CreateNewEnv:          true,
		ExcludeCollisionEnvID: "",
	})
	if err != nil {
		return nil, nil, err
	}

	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Open preview %s for %s at %s", res.EnvironmentName, res.Branch, shortCommit(res.Commit))
	}
	prop := Proposal{
		Summary: summary,
		SummaryMessage: changesummary.New(changesummary.OpenPreview, map[string]string{
			"preview": res.EnvironmentName,
			"branch":  res.Branch,
			"commit":  shortCommit(res.Commit),
		}),
		Actor:              req.By.Actor,
		Via:                req.By.Via,
		Edits:              edits,
		Notes:              notes,
		previewProvenance:  &previewProvenanceMeta{EnvironmentID: previewEnvID, Generation: req.Generation, PendingCredentials: res.PendingCredentials, Seeds: res.Seeds, GeneratedPasswords: res.generatedPasswords},
		previewDeployGuard: req.DeployGuard,
	}
	plan, err := e.propose(ctx, prop, "", true)
	if err != nil {
		return nil, nil, err
	}
	return plan, res, nil
}

// PlanPreviewRedeploy resolves the preview's branch again and plans updating
// the existing preview generation to the newly pinned commit (ADR 0139).
func (e *Engine) PlanPreviewRedeploy(ctx context.Context, req PreviewRedeployRequest) (*Plan, *PreviewPlanResult, error) {
	if req.PreviewEnvID == "" {
		return nil, nil, fault.New(ErrInvalid, "choose the preview to redeploy")
	}
	if err := e.backfillPreviewCredentials(ctx, req.PreviewEnvID); err != nil {
		return nil, nil, err
	}
	var previewEnv, srcEnv store.Resource
	var previewSpec, srcSpec resourcev1.Environment
	var serverName string
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		if req.DeployGuard != nil {
			if err := VerifyPreviewDeployGuard(ctx, tx, req.DeployGuard); err != nil {
				return err
			}
		}
		var err error
		previewEnv, err = tx.GetResourceByID(ctx, req.PreviewEnvID)
		if err != nil {
			return fault.New(ErrNotFound, "preview environment %s was not found", req.PreviewEnvID)
		}
		if previewEnv.Kind != string(scope.EnvironmentKind) || previewEnv.Spec == nil {
			return fault.New(ErrInvalid, "%s is not a live preview environment", req.PreviewEnvID)
		}
		if err := proto.Unmarshal(previewEnv.Spec, &previewSpec); err != nil {
			return err
		}
		if previewSpec.GetPreview() == nil {
			return fault.New(ErrInvalid, "environment %s is not a preview environment", previewEnv.Name)
		}
		srcEnv, err = tx.GetResourceByID(ctx, previewSpec.GetPreview().GetSourceEnvironmentId())
		if err != nil {
			return fault.New(ErrInvalid, "the source environment for preview %s no longer exists", previewEnv.Name)
		}
		if err := proto.Unmarshal(srcEnv.Spec, &srcSpec); err != nil {
			return err
		}
		pol := srcSpec.GetPreviews()
		if pol == nil || !pol.GetEnabled() {
			return fault.New(ErrInvalid, "previews are disabled on source environment %s. Enable preview rules before redeploying", srcEnv.Name)
		}
		if srv, err := tx.GetServer(ctx, pol.GetServer()); err == nil {
			serverName = srv.Name
		} else {
			serverName = pol.GetServer()
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	policy := srcSpec.GetPreviews()
	if err := e.checkPreviewAgent(policy.GetServer(), serverName); err != nil {
		return nil, nil, err
	}
	ps := previewSpec.GetPreview()
	branch := cmp.Or(strings.TrimSpace(req.Branch), ps.GetBranch())
	caps := req.Capabilities
	if len(caps) == 0 {
		caps = ps.GetCapabilities()
	}
	baseRepoID := req.BaseRepositoryID
	if baseRepoID == 0 && ps.GetBaseRepositoryId() != "" {
		baseRepoID, _ = strconv.ParseInt(ps.GetBaseRepositoryId(), 10, 64)
	}
	headRepoID := req.HeadRepositoryID
	if headRepoID == 0 && ps.GetHeadRepositoryId() != "" {
		headRepoID, _ = strconv.ParseInt(ps.GetHeadRepositoryId(), 10, 64)
	}
	caps = store.SplitPreviewCapabilities(store.NormalizePreviewCapabilities(caps))
	if slices.Contains(caps, "seed") || slices.Contains(ps.GetCapabilities(), "seed") {
		if store.NormalizePreviewCapabilities(caps) != store.NormalizePreviewCapabilities(ps.GetCapabilities()) {
			return nil, nil, fault.New(ErrInvalid, "changing preview capabilities requires a new generation")
		}
		if err := checkSeedGuard(req.DeployGuard, srcEnv.ID, ps.GetPullRequest(), ps.GetGeneration(), baseRepoID, headRepoID, req.PinnedCommit, caps); err != nil {
			return nil, nil, err
		}
	}
	edits, notes, res, err := e.buildPreviewAllowlist(ctx, buildPreviewInput{
		ProjectID:             previewEnv.Scope,
		SourceEnvID:           srcEnv.ID,
		SourceEnvName:         srcEnv.Name,
		SourceProtected:       scope.ProtectedSpec(srcEnv.Name, srcEnv.Spec),
		Policy:                policy,
		PreviewEnvID:          previewEnv.ID,
		PreviewEnvName:        previewEnv.Name,
		Branch:                branch,
		PullRequest:           ps.GetPullRequest(),
		Generation:            ps.GetGeneration(),
		BaseRepositoryID:      baseRepoID,
		HeadRepositoryID:      headRepoID,
		PinnedCommit:          strings.TrimSpace(req.PinnedCommit),
		Capabilities:          caps,
		CreateNewEnv:          false,
		ExcludeCollisionEnvID: previewEnv.ID,
	})
	if err != nil {
		return nil, nil, err
	}
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Redeploy preview %s for %s at %s", res.EnvironmentName, res.Branch, shortCommit(res.Commit))
	}
	prop := Proposal{
		Summary: summary,
		SummaryMessage: changesummary.New(changesummary.RedeployPreview, map[string]string{
			"preview": res.EnvironmentName,
			"branch":  res.Branch,
			"commit":  shortCommit(res.Commit),
		}),
		Actor:              req.By.Actor,
		Via:                req.By.Via,
		Edits:              edits,
		Notes:              notes,
		previewProvenance:  &previewProvenanceMeta{EnvironmentID: previewEnv.ID, Generation: ps.GetGeneration(), PendingCredentials: res.PendingCredentials, Seeds: res.Seeds, GeneratedPasswords: res.generatedPasswords},
		previewDeployGuard: req.DeployGuard,
	}
	plan, err := e.propose(ctx, prop, "", true)
	if err != nil {
		return nil, nil, err
	}
	return plan, res, nil
}

// PlanPreviewTeardown plans tearing down a preview environment and everything
// in it, verified against engine-written provenance (ADR 0139, section 2).
func (e *Engine) PlanPreviewTeardown(ctx context.Context, req PreviewTeardownRequest) (*Plan, error) {
	if req.PreviewEnvID == "" {
		return nil, fault.New(ErrInvalid, "choose the preview to close")
	}
	if err := e.backfillPreviewCredentials(ctx, req.PreviewEnvID); err != nil {
		return nil, err
	}
	var envRec store.Resource
	var envSpec resourcev1.Environment
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		envRec, err = tx.GetResourceByID(ctx, req.PreviewEnvID)
		if err != nil {
			return fault.New(ErrNotFound, "preview environment %s was not found", req.PreviewEnvID)
		}
		if envRec.Kind != string(scope.EnvironmentKind) || envRec.Spec == nil {
			return fault.New(ErrInvalid, "%s is not a live environment", req.PreviewEnvID)
		}
		if err := proto.Unmarshal(envRec.Spec, &envSpec); err != nil {
			return err
		}
		if envSpec.GetPreview() == nil {
			return fault.New(ErrInvalid, "environment %s is not a preview environment", envRec.Name)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	gen := req.Generation
	if gen == 0 {
		gen = envSpec.GetPreview().GetGeneration()
	}
	reason := cmp.Or(req.Reason, "closed")
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		if reason == "expired" {
			summary = "Expire preview " + envRec.Name
		} else {
			summary = "Close preview " + envRec.Name
		}
	}
	ed := Edit{
		Ref:          resource.Ref{Kind: scope.EnvironmentKind, Scope: envRec.Scope, Name: envRec.Name},
		WithContents: true,
		previewOwned: true,
	}
	prop := Proposal{
		Summary: summary,
		SummaryMessage: changesummary.New(changesummary.ClosePreview, map[string]string{
			"preview": envRec.Name,
			"reason":  reason,
		}),
		Actor:           req.By.Actor,
		Via:             req.By.Via,
		Edits:           []Edit{ed},
		previewTeardown: &previewTeardownPlan{EnvironmentID: envRec.ID, Generation: gen},
	}
	return e.propose(ctx, prop, "", true)
}

func (e *Engine) checkPreviewAgent(serverID, serverName string) error {
	if e.agents != nil {
		if _, online := e.agents.Agent(serverID); !online {
			name := cmp.Or(serverName, serverID)
			return fault.New(ErrOffline, "the preview server %s is offline, so previews cannot be planned there right now. Bring %s back online and try again", name, name)
		}
	}
	if e.previewStorage == nil {
		return nil
	}
	if !e.previewStorage(serverID) {
		name := cmp.Or(serverName, serverID)
		return fault.New(ErrPreviewAgentOutdated, "the agent on %s does not support preview storage isolation, so previews cannot run there. Update the agent on %s and try again", name, name)
	}
	return nil
}

type buildPreviewInput struct {
	ProjectID             string
	SourceEnvID           string
	SourceEnvName         string
	SourceProtected       bool
	Policy                *resourcev1.PreviewPolicy
	PreviewEnvID          string
	PreviewEnvName        string
	Branch                string
	PullRequest           uint32
	Generation            uint32
	BaseRepositoryID      int64
	HeadRepositoryID      int64
	PinnedCommit          string
	Capabilities          []string
	CreateNewEnv          bool
	ExcludeCollisionEnvID string
}

type loadedSource struct {
	services      []loadedRes[*resourcev1.Service]
	volumes       map[string]loadedRes[*resourcev1.Volume]
	variables     map[string]loadedRes[*resourcev1.Variable]
	secrets       map[string]loadedRes[*resourcev1.Secret]
	connections   map[string]loadedRes[*resourcev1.ConnectionSpec]
	networks      map[string]loadedRes[*resourcev1.Network]
	links         []loadedRes[*resourcev1.Link]
	dbUsers       []loadedRes[*resourcev1.DatabaseUser]
	routes        []loadedRes[*resourcev1.Route]
	digests       map[string]string // service ID -> live image digest
	servers       map[string][]string
	priorServices map[string]*resourcev1.Service
	priorSeeds    []store.PreviewSeed
	passwords     map[string]string               // secret ID to generating change
	existing      map[resource.Ref]store.Resource // existing resources in PreviewEnvID on redeploy
	shared        loadedSharedValues
	orgID         string
}

type loadedRes[T proto.Message] struct {
	rec  store.Resource
	spec T
}

func (e *Engine) buildPreviewAllowlist(ctx context.Context, in buildPreviewInput) ([]Edit, []Note, *PreviewPlanResult, error) {
	caps := in.Capabilities
	if len(caps) == 0 {
		caps = []string{"deploy"}
	} else {
		caps = store.SplitPreviewCapabilities(store.NormalizePreviewCapabilities(caps))
	}
	in.Capabilities = caps
	wantsShared := slices.Contains(caps, "shared-values")
	// Shared values reach ONLY a same-repository generation authorized with
	// shared-values. A fork NEVER gets them (ADR 0139, section 7).
	if wantsShared && (in.BaseRepositoryID == 0 || in.HeadRepositoryID != in.BaseRepositoryID) {
		return nil, nil, nil, fault.New(ErrInvalid, "fork pull request previews cannot receive shared values")
	}
	allowSharedValues := wantsShared && in.BaseRepositoryID > 0 && in.HeadRepositoryID == in.BaseRepositoryID

	src := loadedSource{
		volumes:     map[string]loadedRes[*resourcev1.Volume]{},
		variables:   map[string]loadedRes[*resourcev1.Variable]{},
		secrets:     map[string]loadedRes[*resourcev1.Secret]{},
		connections: map[string]loadedRes[*resourcev1.ConnectionSpec]{},
		networks:    map[string]loadedRes[*resourcev1.Network]{},
		digests:     map[string]string{},
		servers:     map[string][]string{},
		existing:    map[resource.Ref]store.Resource{},
	}
	var existingEnvRec store.Resource
	var multiRepo bool
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		if org, oerr := tx.Organization(ctx); oerr == nil {
			src.orgID = org.ID
		}
		if allowSharedValues {
			var serr error
			src.shared, serr = e.loadEligibleSharedValues(ctx, tx, in.ProjectID, in.SourceEnvID, in.SourceProtected, in.Policy)
			if serr != nil {
				return serr
			}
			for connName := range src.shared.connections {
				if src.orgID == "" {
					continue
				}
				cr, cerr := tx.GetResource(ctx, string(variable.ConnectionKind), src.orgID, connName)
				if cerr != nil || cr.Spec == nil {
					continue
				}
				dec, derr := e.decode(ctx, tx, store.InRevision(cr.ID, cr.Kind, cr.Revision), cr.Spec)
				if derr != nil {
					continue
				}
				cs, ok := dec.(*resourcev1.ConnectionSpec)
				if !ok || !cs.GetSharedWithPreviews() || !connection.Reaches(cs, in.ProjectID) {
					continue
				}
				if e.checkConnectionEligibleForPreviews(ctx, tx, connName) != nil {
					continue
				}
				src.connections[connName] = loadedRes[*resourcev1.ConnectionSpec]{rec: cr, spec: cs}
			}
		}
		allInSource, err := tx.ListResources(ctx, in.SourceEnvID, "")
		if err != nil {
			return err
		}
		var svcIDs []string
		for i := range allInSource {
			r := allInSource[i]
			if r.Spec == nil {
				continue
			}
			// Backup schedules, scheduled tasks, uptime checks and alert rules are never copied.
			switch resource.Kind(r.Kind) {
			case service.Kind:
				decoded, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				src.services = append(src.services, loadedRes[*resourcev1.Service]{rec: r, spec: decoded.(*resourcev1.Service)})
				svcIDs = append(svcIDs, r.ID)
				if pl, err := tx.Placement(ctx, r.ID, r.Revision); err == nil {
					src.servers[r.ID] = pl
				}
			case volume.Kind:
				decoded, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				src.volumes[r.Name] = loadedRes[*resourcev1.Volume]{rec: r, spec: decoded.(*resourcev1.Volume)}
			case variable.VariableKind:
				decoded, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				src.variables[r.Name] = loadedRes[*resourcev1.Variable]{rec: r, spec: decoded.(*resourcev1.Variable)}
			case variable.SecretKind:
				if !allowSharedValues {
					continue
				}
				// Decode secrets ONLY when this same-repo generation has shared-values.
				decoded, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				src.secrets[r.Name] = loadedRes[*resourcev1.Secret]{rec: r, spec: decoded.(*resourcev1.Secret)}
			case network.Kind:
				decoded, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				src.networks[r.Name] = loadedRes[*resourcev1.Network]{rec: r, spec: decoded.(*resourcev1.Network)}
			case "link":
				var l resourcev1.Link
				if proto.Unmarshal(r.Spec, &l) == nil {
					src.links = append(src.links, loadedRes[*resourcev1.Link]{rec: r, spec: &l})
				}
			case "database.user":
				var u resourcev1.DatabaseUser
				if proto.Unmarshal(r.Spec, &u) == nil {
					src.dbUsers = append(src.dbUsers, loadedRes[*resourcev1.DatabaseUser]{rec: r, spec: &u})
				}
			case routeKind:
				decoded, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				src.routes = append(src.routes, loadedRes[*resourcev1.Route]{rec: r, spec: decoded.(*resourcev1.Route)})
			}
		}
		if len(svcIDs) > 0 {
			if deps, err := tx.LatestDeployments(ctx, svcIDs); err == nil {
				for sid, list := range deps {
					for i := range list {
						if list[i].State == store.DeploymentLive && list[i].Digest != "" {
							src.digests[sid] = list[i].Digest
							break
						}
					}
				}
			}
		}
		if !in.CreateNewEnv {
			if existingEnvRec, err = tx.GetResourceByID(ctx, in.PreviewEnvID); err != nil {
				return err
			}
			inPrev, err := tx.ListResources(ctx, in.PreviewEnvID, "")
			if err != nil {
				return err
			}
			if slices.Contains(caps, "seed") {
				src.priorSeeds, err = tx.PreviewSeeds(ctx, in.PreviewEnvID)
				if err != nil {
					return err
				}
			}
			src.passwords, err = previewGeneratedPasswords(ctx, tx, in.PreviewEnvID, in.Generation)
			if err != nil {
				return err
			}
			src.priorServices = make(map[string]*resourcev1.Service)
			for _, r := range inPrev {
				if r.Kind == string(service.Kind) && r.Spec != nil && slices.Contains(caps, "seed") {
					spec, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
					if err != nil {
						return err
					}
					src.priorServices[r.Name] = spec.(*resourcev1.Service)
				}
				src.existing[resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}] = r
			}
		}
		// Check if project has multiple preview policies for env naming.
		projEnvs, err := tx.ListResources(ctx, in.ProjectID, string(scope.EnvironmentKind))
		if err == nil {
			enabledCount := 0
			for _, r := range projEnvs {
				var es resourcev1.Environment
				if proto.Unmarshal(r.Spec, &es) == nil && es.GetPreviews().GetEnabled() {
					enabledCount++
				}
			}
			multiRepo = enabledCount > 1
		}
		return nil
	}); err != nil {
		return nil, nil, nil, err
	}

	// Determine repository URL and resolve the requested branch ONCE to a pinned commit SHA.
	var repoURL, gitLogin string
	for _, s := range src.services {
		if b := s.spec.GetBuild(); b != nil && b.GetGit().GetUrl() != "" {
			u := b.GetGit().GetUrl()
			if isAllowedPreviewGitURL(u) && !service.UsesGitPack(b.GetGitLogin()) {
				repoURL = u
				gitLogin = b.GetGitLogin()
				break
			}
		}
	}
	var pinnedCommit, fullRefStr string
	if in.PinnedCommit != "" {
		if !isPreviewHexSHA(in.PinnedCommit) {
			return nil, nil, nil, fault.New(ErrInvalid, "commit %s is not a full Git commit SHA", in.PinnedCommit)
		}
		// PR previews pin the exact authorized commit SHA directly; every fetch
		// names that commit, never a branch (ADR 0139, sections 2 & 7).
		pinnedCommit = strings.ToLower(in.PinnedCommit)
		fullRefStr = pinnedCommit
	} else if repoURL != "" {
		branch, err := checkPreviewBranchName(in.Branch)
		if err != nil {
			return nil, nil, nil, err
		}
		in.Branch = branch
		if e.sources == nil {
			return nil, nil, nil, fault.New(ErrInvalid, "this control plane cannot resolve Git branches, so it cannot open a preview for %s", in.Branch)
		}
		resolveCtx := WithGitScope(WithGitLogin(ctx, gitLogin), in.SourceEnvID)
		wantRef := "refs/heads/" + branch
		commit, full, err := e.sources.Resolve(resolveCtx, repoURL, wantRef)
		if err != nil {
			return nil, nil, nil, fault.New(ErrInvalid, "could not resolve branch %s in %s: %w. Check the branch name and repository access", in.Branch, shownRepository(repoURL), err)
		}
		if full != "" && !strings.HasPrefix(full, "refs/heads/") {
			return nil, nil, nil, fault.New(ErrInvalid, "ref %s resolved to %s instead of a branch under refs/heads/, so the preview was refused. Name a Git branch on the repository instead", in.Branch, full)
		}
		pinnedCommit = commit
		fullRefStr = cmp.Or(full, wantRef)
	}

	envName := in.PreviewEnvName
	if envName == "" {
		repoName := repoShortName(repoURL)
		if repoName == "" && in.Policy.GetRepositoryName() != "" {
			repoName = repoShortName(in.Policy.GetRepositoryName())
		}
		envName = PreviewEnvironmentName(repoName, multiRepo, in.Branch, in.PullRequest, in.Generation)
	}

	previewServer := []string{in.Policy.GetServer()}
	var edits []Edit
	var notes []Note
	res := &PreviewPlanResult{
		EnvironmentID:   in.PreviewEnvID,
		EnvironmentName: envName,
		RepositoryID:    repoURL,
		Branch:          in.Branch,
		FullRef:         fullRefStr,
		Commit:          pinnedCommit,
	}

	// 1. Environment edit (engine-written PreviewSource).
	var baseRepoStr, headRepoStr string
	if in.BaseRepositoryID > 0 {
		baseRepoStr = strconv.FormatInt(in.BaseRepositoryID, 10)
	}
	if in.HeadRepositoryID > 0 {
		headRepoStr = strconv.FormatInt(in.HeadRepositoryID, 10)
	}
	envSpec := &resourcev1.Environment{
		DisplayName: previewDisplayName(in.Branch, in.PullRequest),
		Protection:  resourcev1.Protection_PROTECTION_OPEN,
		Preview: &resourcev1.PreviewSource{
			SourceEnvironmentId: in.SourceEnvID,
			RepositoryId:        repoURL,
			PullRequest:         in.PullRequest,
			Generation:          in.Generation,
			BaseRepositoryId:    baseRepoStr,
			HeadRepositoryId:    headRepoStr,
			Branch:              in.Branch,
			Commit:              pinnedCommit,
			Capabilities:        caps,
		},
	}
	envEdit := Edit{
		Ref:          resource.Ref{Kind: scope.EnvironmentKind, Scope: in.ProjectID, Name: envName},
		Spec:         envSpec,
		ID:           in.PreviewEnvID,
		MustCreate:   in.CreateNewEnv,
		previewOwned: true,
	}
	if !in.CreateNewEnv && existingEnvRec.ID != "" {
		envEdit.Base = existingEnvRec.Revision
	}
	edits = append(edits, envEdit)

	// Track which source services are included so volumes, networks, links, and routes
	// reference only included preview services.
	includedServices := map[string]bool{}
	neededNetworks := map[string]bool{}
	passwordSecrets, passwordVars := previewPasswordRefs(&src)
	neededVars := map[string]bool{}
	neededSecrets := map[string]bool{}
	keptLinks := map[string]bool{}
	createdVolumes := map[string]string{} // vol name -> vol ID
	var volumeEdits []Edit
	var serviceEdits []Edit

	ensureVolume := func(volName string) {
		if _, ok := createdVolumes[volName]; ok {
			return
		}
		ref := resource.Ref{Kind: volume.Kind, Scope: in.PreviewEnvID, Name: volName}
		vid := ""
		if ex, ok := src.existing[ref]; ok {
			vid = ex.ID
		} else {
			vid = id.New("vol")
		}
		createdVolumes[volName] = vid
		volSpec := &resourcev1.Volume{
			Driver:          "local",
			StorageIdentity: docker.PreviewStorageIdentity(in.PreviewEnvID, in.Generation, vid),
		}
		// On redeploy, if volume already exists with the same spec, keep it without replacing.
		if _, exists := src.existing[ref]; !exists {
			volumeEdits = append(volumeEdits, Edit{
				Ref:          ref,
				Spec:         volSpec,
				ID:           vid,
				Servers:      previewServer,
				previewOwned: true,
			})
		}
	}

	// 2. Build allowlisted service specs from scratch (NEVER cloning source specs).
	for _, entry := range src.services {
		svcName := entry.rec.Name
		srcSvc := entry.spec
		srcApp := srcSvc.GetApp()
		if srcApp == nil {
			continue
		}

		// Check hard exclusions that prevent a service from running safely in a preview.
		if reason := previewServiceExclusionReason(svcName, srcSvc, src.volumes); reason != "" {
			res.OmittedServices = append(res.OmittedServices, svcName)
			notes = append(notes, Note{
				Reason:  "preview_service_omitted",
				Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
				Names:   []string{svcName},
				Message: reason,
			})
			continue
		}

		// Construct brand-new allowlisted Container and Service from scratch.
		dstApp := &resourcev1.Container{
			Command:         slices.Clone(srcApp.GetCommand()),
			Entrypoint:      slices.Clone(srcApp.GetEntrypoint()),
			NoEntrypoint:    srcApp.GetNoEntrypoint(),
			WorkingDir:      srcApp.GetWorkingDir(),
			User:            srcApp.GetUser(),
			Restart:         srcApp.GetRestart(),
			RestartRetries:  srcApp.GetRestartRetries(),
			StopGracePeriod: srcApp.GetStopGracePeriod(),
			StopSignal:      srcApp.GetStopSignal(),
			Init:            srcApp.GetInit(),
			Tty:             srcApp.GetTty(),
			StdinOpen:       srcApp.GetStdinOpen(),
			ReadOnly:        srcApp.GetReadOnly(),
			NoNewPrivileges: srcApp.GetNoNewPrivileges(),
			PidsLimit:       srcApp.GetPidsLimit(),
			ShmSize:         srcApp.GetShmSize(),
			Networks:        slices.Clone(srcApp.GetNetworks()),
		}
		if hc := srcApp.GetHealthcheck(); hc != nil {
			dstApp.Healthcheck = proto.CloneOf(hc)
		}
		// Memory limit: copy allowlisted resource limits, defaulting memory to 512M when unset.
		if r := srcApp.GetResources(); r != nil {
			dstApp.Resources = &resourcev1.Resources{
				Cpus:              r.GetCpus(),
				Memory:            cmp.Or(r.GetMemory(), "512M"),
				MemoryReservation: r.GetMemoryReservation(),
			}
		} else {
			dstApp.Resources = &resourcev1.Resources{Memory: "512M"}
		}
		// Internal listening ports only (Expose + container ports from Ports, NEVER host published ports).
		exposeSet := map[string]bool{}
		for _, ex := range srcApp.GetExpose() {
			if !exposeSet[ex] {
				exposeSet[ex] = true
				dstApp.Expose = append(dstApp.Expose, ex)
			}
		}
		for _, p := range srcApp.GetPorts() {
			if p.GetContainerPort() > 0 {
				protoStr := "tcp"
				if p.GetProtocol() == resourcev1.Protocol_PROTOCOL_UDP {
					protoStr = "udp"
				}
				ex := fmt.Sprintf("%d/%s", p.GetContainerPort(), protoStr)
				if !exposeSet[ex] {
					exposeSet[ex] = true
					dstApp.Expose = append(dstApp.Expose, ex)
				}
			}
		}
		if len(srcApp.GetPorts()) > 0 {
			notes = append(notes, Note{
				Reason:  "preview_stripped",
				Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
				Names:   []string{svcName},
				Message: fmt.Sprintf("Published host ports on %s were not copied to the preview because previews do not bind server ports. Reach %s through its preview route or internal network instead.", svcName, svcName),
			})
		}

		// Pre-check image VOLUMEs for registry-image services BEFORE mutating
		// shared volume/variable/network state so unknown image volumes omit
		// the service cleanly instead of silently risking anonymous volumes (M6).
		var precheckedImageVolumes []string
		var pinnedImage string
		if srcSvc.GetBuild() == nil {
			pinnedImage = srcApp.GetImage()
			if digest := src.digests[entry.rec.ID]; digest != "" {
				pinnedImage = resource.PinnedImage(pinnedImage, digest)
			}
			if pinnedImage != "" && e.imageVolumes != nil {
				checkServers := src.servers[entry.rec.ID]
				if len(checkServers) == 0 {
					checkServers = previewServer
				}
				imgPaths, known := e.imageVolumes(ctx, resource.Ref{Kind: service.Kind, Scope: in.SourceEnvID, Name: svcName}, checkServers, pinnedImage)
				if !known {
					res.OmittedServices = append(res.OmittedServices, svcName)
					notes = append(notes, Note{
						Reason:  "preview_service_omitted",
						Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
						Names:   []string{svcName},
						Message: fmt.Sprintf("Service %s uses image %s whose VOLUME declarations could not be inspected before planning, so it was omitted from this preview to prevent anonymous volumes. Ensure the preview server is online and can inspect %s, or deploy it once before opening a preview.", svcName, pinnedImage, pinnedImage),
					})
					continue
				}
				precheckedImageVolumes = imgPaths
			}
		}

		// Plain inline env vars (listed in srcSvc.ShownEnv), plus hidden inline
		// vars ONLY when allowSharedValues is true and explicitly marked shared.
		shownSet := map[string]bool{}
		for _, k := range srcSvc.GetShownEnv() {
			shownSet[k] = true
		}
		var hiddenDropped []string
		var shownCopied []string
		for _, k := range slices.Sorted(maps.Keys(srcApp.GetEnv())) {
			switch {
			case shownSet[k]:
				if dstApp.Env == nil {
					dstApp.Env = map[string]string{}
				}
				dstApp.Env[k] = srcApp.GetEnv()[k]
				shownCopied = append(shownCopied, k)
			case allowSharedValues && src.shared.variables[svcName+"/"+k]:
				// Shared hidden inline var scoped to this service: included on the preview service, kept hidden (NOT in ShownEnv).
				if dstApp.Env == nil {
					dstApp.Env = map[string]string{}
				}
				dstApp.Env[k] = srcApp.GetEnv()[k]
			default:
				hiddenDropped = append(hiddenDropped, k)
			}
		}
		dstSvc := &resourcev1.Service{
			Runs:       &resourcev1.Service_App{App: dstApp},
			SleepAfter: cmp.Or(in.Policy.GetSleepAfter(), "30m"),
			Preview:    true,
		}
		if len(shownCopied) > 0 {
			dstSvc.ShownEnv = shownCopied
		}
		if len(hiddenDropped) > 0 {
			notes = append(notes, Note{
				Reason:  "preview_stripped",
				Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
				Names:   hiddenDropped,
				Message: fmt.Sprintf("Hidden inline values on %s were not copied to the preview, so the service starts without them. Use plain variables or mark values shared with previews.", svcName),
			})
		}
		var droppedSecrets []string
		for _, as := range slices.Sorted(maps.Keys(srcSvc.GetSecrets())) {
			secName := srcSvc.GetSecrets()[as]
			actual := cmp.Or(secName, as)
			if allowSharedValues && src.shared.secrets[actual] && !passwordSecrets[actual] {
				if _, exists := src.secrets[actual]; exists {
					if dstSvc.Secrets == nil {
						dstSvc.Secrets = map[string]string{}
					}
					dstSvc.Secrets[as] = secName
					neededSecrets[actual] = true
					continue
				}
			}
			droppedSecrets = append(droppedSecrets, as)
		}
		if len(droppedSecrets) > 0 {
			notes = append(notes, Note{
				Reason:  "preview_stripped",
				Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
				Names:   droppedSecrets,
				Message: fmt.Sprintf("Secret references on %s were not copied to the preview, so source secrets stay isolated from unreviewed code. Previews generate their own credentials for preview databases.", svcName),
			})
		}

		// Plain environment variable references ONLY (never connection-backed vars unless shared).
		for as, varName := range srcSvc.GetVariables() {
			actualName := cmp.Or(varName, as)
			if v, ok := src.variables[actualName]; ok && !passwordVars[actualName] {
				if v.spec.GetFrom().GetConnection() != nil {
					continue // handled by shared connection links below
				}
				if dstSvc.Variables == nil {
					dstSvc.Variables = map[string]string{}
				}
				dstSvc.Variables[as] = varName
				neededVars[actualName] = true
			}
		}
		// Copy References only if present.
		if len(srcApp.GetReferences()) > 0 {
			dstApp.References = slices.Clone(srcApp.GetReferences())
		}

		// Image or allowlisted Build at the pinned commit.
		if b := srcSvc.GetBuild(); b != nil {
			if len(b.GetSecrets()) > 0 {
				notes = append(notes, Note{
					Reason:  "preview_stripped",
					Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
					Names:   slices.Sorted(maps.Keys(b.GetSecrets())),
					Message: fmt.Sprintf("BuildKit secrets on %s were not copied to the preview build, so build secrets stay isolated from unreviewed code. Avoid build secrets in preview builds or provide public defaults.", svcName),
				})
			}
			if len(b.GetRegistryLogins()) > 0 {
				notes = append(notes, Note{
					Reason:  "preview_stripped",
					Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
					Names:   slices.Clone(b.GetRegistryLogins()),
					Message: fmt.Sprintf("Registry logins for %s's build were not copied to the preview, so private base images are not pulled with stored credentials. Use public base images or move private base images into the repository to build them in previews.", svcName),
				})
			}
			buildCommit := pinnedCommit
			buildRef := fullRefStr
			if b.GetGit().GetUrl() != repoURL {
				// Secondary repo in the same stack: resolve its configured ref once.
				if e.sources == nil {
					return nil, nil, nil, fault.New(ErrInvalid, "this control plane cannot resolve Git refs for %s", svcName)
				}
				c, f, err := e.sources.Resolve(WithGitScope(WithGitLogin(ctx, b.GetGitLogin()), in.SourceEnvID), b.GetGit().GetUrl(), b.GetGit().GetRef())
				if err != nil {
					return nil, nil, nil, fault.New(ErrInvalid, "could not resolve repository for %s: %w", svcName, err)
				}
				buildCommit, buildRef = c, cmp.Or(f, b.GetGit().GetRef())
			}
			dstSvc.Build = &resourcev1.ImageBuild{
				Source: &resourcev1.ImageBuild_Git{
					Git: &resourcev1.GitSource{
						Url:    b.GetGit().GetUrl(),
						Ref:    buildRef,
						Commit: buildCommit,
					},
				},
				Context:      b.GetContext(),
				Dockerfile:   b.GetDockerfile(),
				Target:       b.GetTarget(),
				Args:         maps.Clone(b.GetArgs()),
				Builder:      b.GetBuilder(),
				BuildCommand: b.GetBuildCommand(),
				StartCommand: b.GetStartCommand(),
				GitLogin:     b.GetGitLogin(), // GitHub App installation only (private repo); empty for anonymous HTTPS.
			}
			// App.Image stays empty so pinBuilds tags it with the pinned commit SHA.
		} else {
			dstApp.Image = pinnedImage
		}

		// Named volumes (fresh per preview generation with storage_identity).
		mountedTargets := map[string]bool{}
		for _, m := range srcApp.GetMounts() {
			switch m.GetSource().(type) {
			case *resourcev1.Mount_Volume:
				if volName := m.GetVolume(); volName != "" && !m.GetExternal() {
					ensureVolume(volName)
					dstApp.Mounts = append(dstApp.Mounts, &resourcev1.Mount{
						Source:    &resourcev1.Mount_Volume{Volume: volName},
						Target:    m.GetTarget(),
						ReadOnly:  m.GetReadOnly(),
						MakeOwner: m.GetMakeOwner(),
					})
					mountedTargets[m.GetTarget()] = true
				}
			case *resourcev1.Mount_File:
				notes = append(notes, Note{
					Reason:  "preview_stripped",
					Ref:     resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName},
					Names:   []string{m.GetTarget()},
					Message: fmt.Sprintf("Inline file mount %s on %s was not copied to the preview, so %s starts without that mounted file. Move non-secret config into the repository or a plain variable to include it in previews.", m.GetTarget(), svcName, svcName),
				})
			}
		}

		// Image VOLUMEs -> named preview volumes with storage identity so preview containers
		// never get anonymous volumes (ADR 0139, section 2).
		if len(precheckedImageVolumes) > 0 {
			slices.Sort(precheckedImageVolumes)
			for idx, p := range precheckedImageVolumes {
				if mountedTargets[p] {
					continue
				}
				vname := previewImageVolumeName(svcName, idx+1)
				ensureVolume(vname)
				dstApp.Mounts = append(dstApp.Mounts, &resourcev1.Mount{
					Source: &resourcev1.Mount_Volume{Volume: vname},
					Target: p,
				})
				mountedTargets[p] = true
			}
		}

		for _, n := range dstApp.GetNetworks() {
			neededNetworks[n] = true
		}

		includedServices[svcName] = true
		svcRef := resource.Ref{Kind: service.Kind, Scope: in.PreviewEnvID, Name: svcName}
		svcID := ""
		var svcBase int
		if ex, ok := src.existing[svcRef]; ok {
			svcID = ex.ID
			svcBase = ex.Revision
		} else {
			svcID = id.New(id.Service)
		}
		serviceEdits = append(serviceEdits, Edit{
			Ref:          svcRef,
			Spec:         dstSvc,
			ID:           svcID,
			Base:         svcBase,
			Servers:      previewServer,
			Run:          true,
			previewOwned: true,
		})
	}

	if len(includedServices) == 0 {
		for i := range notes {
			if notes[i].Reason == "preview_service_omitted" && notes[i].Message != "" {
				return nil, nil, nil, fault.New(ErrInvalid, "no services in %s can run in a preview after applying the allowlist: %s", in.SourceEnvName, notes[i].Message)
			}
		}
		return nil, nil, nil, fault.New(ErrInvalid, "no services in %s can run in a preview after applying the allowlist. Review omitted service reasons and adjust the source environment", in.SourceEnvName)
	}

	// 3. Copy preview networks (fresh inside the preview environment, never external).
	for _, netName := range slices.Sorted(maps.Keys(neededNetworks)) {
		if _, ok := src.networks[netName]; !ok {
			continue
		}
		ref := resource.Ref{Kind: network.Kind, Scope: in.PreviewEnvID, Name: netName}
		if _, exists := src.existing[ref]; !exists {
			edits = append(edits, Edit{
				Ref:          ref,
				Spec:         &resourcev1.Network{},
				ID:           id.New("net"),
				Servers:      previewServer,
				previewOwned: true,
			})
		}
	}

	// 4. Rebuild intra-environment database links against the preview's own resources
	// with freshly generated passwords (never pointing at source, never copying source passwords).
	// Built before plain variables so variables produced by a link's Sets (e.g. DB_HOST)
	// are emitted once by the rebuilt link rather than duplicated.
	var linkEdits []Edit
	generatedLinkSecrets := map[string]bool{}
	generatedLinkVars := map[string]bool{}
	for _, entry := range src.links {
		l := entry.spec
		if l.GetConnection() != "" {
			connName := l.GetConnection()
			connEntry, eligible := src.connections[connName]
			if !allowSharedValues || !eligible {
				notes = append(notes, Note{
					Reason:  "preview_link_omitted",
					Ref:     resource.Ref{Kind: "link", Scope: in.PreviewEnvID, Name: entry.rec.Name},
					Names:   []string{entry.rec.Name},
					Message: fmt.Sprintf("Connection link %s was not copied to the preview because connection credentials are not shared by default. Mark connection %s shared with previews and approve with shared-values to include it.", entry.rec.Name, connName),
				})
				continue
			}
			// Include the shared connection link in this same-repo shared-values generation.
			// Scoped integration credentials (when a provider is registered) are issued at
			// apply time via previewProvenanceMeta.PendingCredentials; when no provider is
			// registered, the preview reuses the source connection's own credentials.
			keptLinks[entry.rec.Name] = true
			linkRef := resource.Ref{Kind: "link", Scope: in.PreviewEnvID, Name: entry.rec.Name}
			if _, exists := src.existing[linkRef]; !exists {
				if e.previewCreds != nil {
					if res.PendingCredentials == nil {
						res.PendingCredentials = map[string]string{}
					}
					res.PendingCredentials[linkRef.Name] = connName
				}
				newConnLink := proto.CloneOf(l)
				if newConnLink.GetKind() == resourcev1.LinkKind_LINK_KIND_S3 && newConnLink.GetPrefix() != "" {
					// Isolate preview writes under a disjoint sibling prefix so previews
					// never overlap the source environment's prefix (ADR 0099, ADR 0139).
					newConnLink.Prefix = strings.TrimRight(newConnLink.GetPrefix(), "/") + "-previews/" + envName + "/"
				}
				linkEdits = append(linkEdits, Edit{
					Ref:          linkRef,
					Spec:         newConnLink,
					ID:           id.New(id.Link),
					previewOwned: true,
				})
			}
			// Emit connection-backed variables and secrets reading through this link.
			for _, v := range src.variables {
				if fc := v.spec.GetFrom().GetConnection(); fc != nil && fc.GetLink() == entry.rec.Name && fc.GetName() == connEntry.rec.Name {
					generatedLinkVars[v.rec.Name] = true
					vRef := resource.Ref{Kind: variable.VariableKind, Scope: in.PreviewEnvID, Name: v.rec.Name}
					if _, exists := src.existing[vRef]; !exists {
						linkEdits = append(linkEdits, Edit{
							Ref:          vRef,
							Spec:         proto.CloneOf(v.spec),
							ID:           id.New(id.Variable),
							previewOwned: true,
						})
					}
				}
			}
			for _, s := range src.secrets {
				if fc := s.spec.GetFrom().GetConnection(); fc != nil && fc.GetLink() == entry.rec.Name && fc.GetName() == connEntry.rec.Name {
					generatedLinkSecrets[s.rec.Name] = true
					secRef := resource.Ref{Kind: variable.SecretKind, Scope: in.PreviewEnvID, Name: s.rec.Name}
					if _, exists := src.existing[secRef]; !exists {
						linkEdits = append(linkEdits, Edit{
							Ref:          secRef,
							Spec:         proto.CloneOf(s.spec),
							ID:           id.New(id.Secret),
							previewOwned: true,
						})
					}
				}
			}
			continue
		}
		if l.GetMeetsEnvironment() != "" && l.GetMeetsEnvironment() != in.SourceEnvID {
			notes = append(notes, Note{
				Reason:  "preview_link_omitted",
				Ref:     resource.Ref{Kind: "link", Scope: in.PreviewEnvID, Name: entry.rec.Name},
				Names:   []string{entry.rec.Name},
				Message: fmt.Sprintf("Link %s points to another environment outside %s, so it was not copied to the preview. Run a dedicated database in %s or provide preview-safe configuration instead.", entry.rec.Name, in.SourceEnvName, in.SourceEnvName),
			})
			continue
		}
		if !includedServices[l.GetService()] {
			continue
		}
		keptLinks[entry.rec.Name] = true
		linkRef := resource.Ref{Kind: "link", Scope: in.PreviewEnvID, Name: entry.rec.Name}
		if _, exists := src.existing[linkRef]; exists {
			for _, s := range l.GetSets() {
				if s.GetName() == "" {
					continue
				}
				switch s.GetPart() {
				case resourcev1.LinkPart_LINK_PART_PASSWORD:
					secret := src.existing[resource.Ref{Kind: variable.SecretKind, Scope: in.PreviewEnvID, Name: s.GetName()}]
					if change, generated := src.passwords[secret.ID]; generated && change == secret.ChangeID {
						generatedLinkSecrets[s.GetName()] = true
					}
				case resourcev1.LinkPart_LINK_PART_HOST, resourcev1.LinkPart_LINK_PART_DATABASE, resourcev1.LinkPart_LINK_PART_USER:
					generatedLinkVars[s.GetName()] = true
				default:
				}
			}
			continue
		}
		newLink := &resourcev1.Link{
			Label:         l.GetLabel(),
			Service:       l.GetService(),
			Engine:        l.GetEngine(),
			Version:       l.GetVersion(),
			Accepts:       slices.Clone(l.GetAccepts()),
			DatabaseName:  l.GetDatabaseName(),
			User:          l.GetUser(),
			Sets:          slices.Clone(l.GetSets()),
			DedicatedUser: l.GetDedicatedUser(),
			// MeetsEnvironment, PrivateName, and ReplicaServer deliberately empty:
			// points ONLY at the preview's own service.
		}
		pw, err := generatePreviewPassword(24)
		if err != nil {
			return nil, nil, nil, err
		}
		var pwSecretName string
		for _, s := range l.GetSets() {
			if s.GetName() == "" {
				continue
			}
			switch s.GetPart() {
			case resourcev1.LinkPart_LINK_PART_PASSWORD:
				pwSecretName = s.GetName()
				secRef := resource.Ref{Kind: variable.SecretKind, Scope: in.PreviewEnvID, Name: s.GetName()}
				if secret, exists := src.existing[secRef]; exists {
					if change, generated := src.passwords[secret.ID]; generated && change == secret.ChangeID {
						generatedLinkSecrets[s.GetName()] = true
					}
				} else if !generatedLinkSecrets[s.GetName()] {
					generatedLinkSecrets[s.GetName()] = true
					linkEdits = append(linkEdits, Edit{
						Ref:          secRef,
						Spec:         &resourcev1.Secret{Value: pw},
						ID:           id.New(id.Secret),
						previewOwned: true,
					})
				}
			case resourcev1.LinkPart_LINK_PART_HOST:
				vRef := resource.Ref{Kind: variable.VariableKind, Scope: in.PreviewEnvID, Name: s.GetName()}
				if _, exists := src.existing[vRef]; !exists && !generatedLinkVars[s.GetName()] {
					generatedLinkVars[s.GetName()] = true
					linkEdits = append(linkEdits, Edit{
						Ref:          vRef,
						Spec:         &resourcev1.Variable{Value: l.GetService()},
						ID:           id.New(id.Variable),
						previewOwned: true,
					})
				}
			case resourcev1.LinkPart_LINK_PART_DATABASE:
				vRef := resource.Ref{Kind: variable.VariableKind, Scope: in.PreviewEnvID, Name: s.GetName()}
				if _, exists := src.existing[vRef]; !exists && !generatedLinkVars[s.GetName()] {
					generatedLinkVars[s.GetName()] = true
					linkEdits = append(linkEdits, Edit{
						Ref:          vRef,
						Spec:         &resourcev1.Variable{Value: l.GetDatabaseName()},
						ID:           id.New(id.Variable),
						previewOwned: true,
					})
				}
			case resourcev1.LinkPart_LINK_PART_USER:
				vRef := resource.Ref{Kind: variable.VariableKind, Scope: in.PreviewEnvID, Name: s.GetName()}
				if _, exists := src.existing[vRef]; !exists && !generatedLinkVars[s.GetName()] {
					generatedLinkVars[s.GetName()] = true
					linkEdits = append(linkEdits, Edit{
						Ref:          vRef,
						Spec:         &resourcev1.Variable{Value: l.GetUser()},
						ID:           id.New(id.Variable),
						previewOwned: true,
					})
				}
			default:
			}
		}
		if pwSecretName != "" {
			for _, dbu := range src.dbUsers {
				if dbu.spec.GetService() == l.GetService() && dbu.spec.GetPassword() == pwSecretName {
					uRef := resource.Ref{Kind: "database.user", Scope: in.PreviewEnvID, Name: dbu.rec.Name}
					if _, exists := src.existing[uRef]; !exists {
						linkEdits = append(linkEdits, Edit{
							Ref: uRef,
							Spec: &resourcev1.DatabaseUser{
								Service:      dbu.spec.GetService(),
								DatabaseName: dbu.spec.GetDatabaseName(),
								Password:     pwSecretName,
							},
							ID:           id.New("dbu"),
							Servers:      previewServer,
							previewOwned: true,
						})
					}
				}
			}
		}
		linkEdits = append(linkEdits, Edit{
			Ref:          linkRef,
			Spec:         newLink,
			ID:           id.New(id.Link),
			previewOwned: true,
		})
	}
	if err := e.previewSeeds(ctx, in, &src, serviceEdits, createdVolumes, res); err != nil {
		return nil, nil, nil, err
	}
	wirePreviewLinks(&src, serviceEdits, generatedLinkSecrets, generatedLinkVars, passwordSecrets)
	if err := previewDatabaseCredentials(in, &src, serviceEdits, generatedLinkSecrets, &linkEdits); err != nil {
		return nil, nil, nil, err
	}
	// Only literal passwords created here (including seed bootstrap
	// passwords) are local. Connection references and shared copies are not.
	for i := range linkEdits {
		edit := &linkEdits[i]
		if secret, ok := edit.Spec.(*resourcev1.Secret); ok && secret.GetFrom() == nil && secret.GetValue() != "" {
			res.generatedPasswords = append(res.generatedPasswords, edit.ID)
		}
	}
	// 5. Copy plain variables referenced by included services (skipping any set by a rebuilt link).
	keptVars := map[string]bool{}
	for k := range generatedLinkVars {
		keptVars[k] = true
	}
	for _, varName := range slices.Sorted(maps.Keys(neededVars)) {
		if generatedLinkVars[varName] {
			continue
		}
		keptVars[varName] = true
		v := src.variables[varName]
		ref := resource.Ref{Kind: variable.VariableKind, Scope: in.PreviewEnvID, Name: varName}
		varID := ""
		var varBase int
		if ex, ok := src.existing[ref]; ok {
			varID = ex.ID
			varBase = ex.Revision
		} else {
			varID = id.New(id.Variable)
		}
		edits = append(edits, Edit{
			Ref:          ref,
			Spec:         &resourcev1.Variable{Value: v.spec.GetValue()},
			ID:           varID,
			Base:         varBase,
			previewOwned: true,
		})
	}
	// 5b. Copy explicitly shared source secrets into the preview environment
	// (ONLY when allowSharedValues is true; never for forks).
	keptSecrets := map[string]bool{}
	for k := range generatedLinkSecrets {
		keptSecrets[k] = true
	}
	if allowSharedValues {
		for _, secName := range slices.Sorted(maps.Keys(neededSecrets)) {
			if generatedLinkSecrets[secName] {
				continue
			}
			s, ok := src.secrets[secName]
			if !ok || s.spec.GetFrom().GetConnection() != nil {
				continue
			}
			keptSecrets[secName] = true
			ref := resource.Ref{Kind: variable.SecretKind, Scope: in.PreviewEnvID, Name: secName}
			secID := ""
			var secBase int
			if ex, exists := src.existing[ref]; exists {
				secID = ex.ID
				secBase = ex.Revision
			} else {
				secID = id.New(id.Secret)
			}
			edits = append(edits, Edit{
				Ref:          ref,
				Spec:         &resourcev1.Secret{Value: s.spec.GetValue()},
				ID:           secID,
				Base:         secBase,
				previewOwned: true,
			})
		}
	}
	// 6. Concrete preview routes under the policy's zone, checking collisions before publishing.
	slices.SortFunc(src.routes, func(a, b loadedRes[*resourcev1.Route]) int {
		return cmp.Compare(a.rec.Name, b.rec.Name)
	})
	var routeEdits []Edit
	keptRoutes := map[string]bool{}
	usedTargets := map[string]bool{} // host + "\x00" + path
	for _, entry := range src.routes {
		rt := entry.spec
		if rt.GetHostPort() != 0 {
			notes = append(notes, Note{
				Reason:  "preview_route_omitted",
				Ref:     resource.Ref{Kind: routeKind, Scope: in.PreviewEnvID, Name: entry.rec.Name},
				Names:   []string{entry.rec.Name},
				Message: fmt.Sprintf("Route %s binds host port %d, so it was omitted from this preview because previews never bind server ports. Replace host_port with a domain route to expose it in previews.", entry.rec.Name, rt.GetHostPort()),
			})
			continue
		}
		if rt.GetRedirect() != nil {
			notes = append(notes, Note{
				Reason:  "preview_route_omitted",
				Ref:     resource.Ref{Kind: routeKind, Scope: in.PreviewEnvID, Name: entry.rec.Name},
				Names:   []string{entry.rec.Name},
				Message: fmt.Sprintf("Redirect route %s was omitted from this preview because previews serve concrete service routes only. Reach the target service through its preview URL instead.", entry.rec.Name),
			})
			continue
		}
		if !includedServices[rt.GetService()] {
			continue
		}
		if rt.GetPort() == 0 {
			notes = append(notes, Note{
				Reason:  "preview_route_omitted",
				Ref:     resource.Ref{Kind: routeKind, Scope: in.PreviewEnvID, Name: entry.rec.Name},
				Names:   []string{entry.rec.Name},
				Message: fmt.Sprintf("Route %s has no service port configured, so it was omitted from this preview. Set a service port on %s to expose it in previews.", entry.rec.Name, entry.rec.Name),
			})
			continue
		}
		host, err := PreviewHostname(in.Policy.GetZone(), in.ProjectID, repoURL, in.Branch, in.PullRequest, in.Generation, rt.GetService())
		if err != nil {
			return nil, nil, nil, fault.New(ErrInvalid, "%w", err)
		}
		targetKey := host + "\x00" + rt.GetPath()
		if usedTargets[targetKey] {
			// A second route on the same service and path targeting a different port
			// gets its own distinct hostname including the port; an exact duplicate
			// is omitted with a plan note instead of dropped silently (L7).
			altHost, altErr := PreviewHostname(in.Policy.GetZone(), in.ProjectID, repoURL, in.Branch, in.PullRequest, in.Generation, fmt.Sprintf("%s-%d", rt.GetService(), rt.GetPort()))
			if altErr != nil || usedTargets[altHost+"\x00"+rt.GetPath()] {
				notes = append(notes, Note{
					Reason:  "preview_route_omitted",
					Ref:     resource.Ref{Kind: routeKind, Scope: in.PreviewEnvID, Name: entry.rec.Name},
					Names:   []string{entry.rec.Name},
					Message: fmt.Sprintf("Route %s duplicates preview target %s%s for service %s, so it was omitted from this preview. Give each route on %s a distinct path or port if both are needed.", entry.rec.Name, host, rt.GetPath(), rt.GetService(), rt.GetService()),
				})
				continue
			}
			host = altHost
			targetKey = host + "\x00" + rt.GetPath()
		}
		usedTargets[targetKey] = true

		// Check collision against every route and published name on the install.
		var conflict string
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			var cerr error
			conflict, cerr = CheckPreviewHostnameCollision(ctx, tx, host, in.ExcludeCollisionEnvID)
			return cerr
		}); err != nil {
			return nil, nil, nil, err
		}
		if conflict != "" {
			return nil, nil, nil, fault.New(ErrPreviewCollision, "preview hostname %s collides with an existing name (%s), so the preview cannot be published. Remove the conflicting name or choose another preview zone", host, conflict)
		}

		routeRef := resource.Ref{Kind: routeKind, Scope: in.PreviewEnvID, Name: entry.rec.Name}
		routeID := ""
		var routeBase int
		if ex, ok := src.existing[routeRef]; ok {
			routeID = ex.ID
			routeBase = ex.Revision
		} else {
			routeID = id.New(id.Route)
		}
		dstRoute := &resourcev1.Route{
			Domain:    host,
			Path:      rt.GetPath(),
			Service:   rt.GetService(),
			Port:      rt.GetPort(),
			Unwatched: true,
			Preview:   true,
		}
		if prov := in.Policy.GetDnsProvider(); prov != "" {
			dstRoute.Proof = "dns"
			if e.publisher != nil {
				dstRoute.Publish = &resourcev1.RoutePublish{
					Provider: prov,
					Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
				}
			}
		}
		routeEdits = append(routeEdits, Edit{
			Ref:          routeRef,
			Spec:         dstRoute,
			ID:           routeID,
			Base:         routeBase,
			Servers:      previewServer,
			previewOwned: true,
		})
		keptRoutes[entry.rec.Name] = true
		res.URLs = append(res.URLs, "https://"+host+rt.GetPath())
	}
	slices.Sort(res.URLs)

	// On redeploy or when stripping shared values, remove any preview routes,
	// services, secrets, links, or variables that are no longer emitted.
	var dropEdits []Edit
	if !in.CreateNewEnv {
		for ref, ex := range src.existing {
			if ex.Spec == nil {
				continue
			}
			switch ref.Kind {
			case routeKind:
				if !keptRoutes[ref.Name] {
					dropEdits = append(dropEdits, Edit{
						Ref:          ref,
						Spec:         nil,
						ID:           ex.ID,
						Base:         ex.Revision,
						previewOwned: true,
					})
				}
			case service.Kind:
				if !includedServices[ref.Name] {
					dropEdits = append(dropEdits, Edit{
						Ref:          ref,
						Spec:         nil,
						ID:           ex.ID,
						Base:         ex.Revision,
						previewOwned: true,
					})
				}
			case variable.SecretKind:
				if !keptSecrets[ref.Name] {
					dropEdits = append(dropEdits, Edit{
						Ref:          ref,
						Spec:         nil,
						ID:           ex.ID,
						Base:         ex.Revision,
						previewOwned: true,
					})
				}
			case variable.VariableKind:
				if !keptVars[ref.Name] {
					dropEdits = append(dropEdits, Edit{
						Ref:          ref,
						Spec:         nil,
						ID:           ex.ID,
						Base:         ex.Revision,
						previewOwned: true,
					})
				}
			case "link":
				if !keptLinks[ref.Name] {
					dropEdits = append(dropEdits, Edit{
						Ref:          ref,
						Spec:         nil,
						ID:           ex.ID,
						Base:         ex.Revision,
						previewOwned: true,
					})
				}
			}
		}
		slices.SortFunc(dropEdits, func(a, b Edit) int {
			if c := cmp.Compare(a.Ref.Kind, b.Ref.Kind); c != 0 {
				return c
			}
			return cmp.Compare(a.Ref.Name, b.Ref.Name)
		})
	}

	edits = append(edits, volumeEdits...)
	edits = append(edits, linkEdits...)
	var required int64
	for i := range serviceEdits {
		required += previewMemory(serviceEdits[i].Spec.(*resourcev1.Service))
	}
	notes = append(notes, previewMemoryNotes(envEdit.Ref, in.Policy, required)...)
	edits = append(edits, serviceEdits...)
	edits = append(edits, routeEdits...)
	edits = append(edits, dropEdits...)
	return edits, notes, res, nil
}

// wirePreviewLinks restores link bindings on included preview services
// that referenced those names in the source environment.
func wirePreviewLinks(src *loadedSource, serviceEdits []Edit, generatedLinkSecrets, generatedLinkVars, passwordSecrets map[string]bool) {
	if len(generatedLinkSecrets) == 0 && len(generatedLinkVars) == 0 {
		return
	}
	srcByName := make(map[string]*resourcev1.Service, len(src.services))
	for _, entry := range src.services {
		srcByName[entry.rec.Name] = entry.spec
	}
	for i := range serviceEdits {
		dstSvc := serviceEdits[i].Spec.(*resourcev1.Service)
		orig := srcByName[serviceEdits[i].Ref.Name]
		if orig == nil {
			continue
		}
		seeded := src.previewSeeded(&serviceEdits[i])
		for as, secName := range orig.GetSecrets() {
			actual := cmp.Or(secName, as)
			if generatedLinkSecrets[actual] && dstSvc.GetSecrets()[as] == "" && (!seeded || !passwordSecrets[actual]) {
				if dstSvc.Secrets == nil {
					dstSvc.Secrets = map[string]string{}
				}
				dstSvc.Secrets[as] = secName
			}
		}
		for as, varName := range orig.GetVariables() {
			actual := cmp.Or(varName, as)
			if generatedLinkVars[actual] {
				if dstSvc.Variables == nil {
					dstSvc.Variables = map[string]string{}
				}
				dstSvc.Variables[as] = varName
			}
		}
	}
}

func previewMemory(s *resourcev1.Service) int64 {
	// Invalid limits are reported by service validation.
	n, _ := container.ParseMemory(cmp.Or(s.GetApp().GetResources().GetMemory(), "512M"))
	return n
}

func previewMemoryNotes(ref resource.Ref, policy *resourcev1.PreviewPolicy, required int64) []Note {
	limit := cmp.Or(policy.GetMemoryGib(), 4)
	if required <= int64(limit)<<30 {
		return nil
	}
	return []Note{{
		Reason: "preview_over_budget", Ref: ref,
		Message: fmt.Sprintf("This preview needs %.4g GiB and the allocation is %d GiB. It will stay awake because it cannot wake within that allocation. Raise the allocation in preview rules or lower the service memory limits.", float64(required)/(1<<30), limit),
	}}
}

// PreviewPolicyNotes estimates the next preview from eligible source services.
// Also check deployed generations, which may still use older memory limits.
func (e *Engine) PreviewPolicyNotes(ctx context.Context, tx *store.Tx, ref resource.Ref, source string, policy *resourcev1.PreviewPolicy) ([]Note, error) {
	volumes := map[string]loadedRes[*resourcev1.Volume]{}
	vols, err := tx.ListResources(ctx, source, string(volume.Kind))
	if err != nil {
		return nil, err
	}
	for _, r := range vols {
		spec, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, err
		}
		volumes[r.Name] = loadedRes[*resourcev1.Volume]{rec: r, spec: spec.(*resourcev1.Volume)}
	}
	open, err := tx.ListPreviews(ctx, store.PreviewFilter{SourceEnvironmentID: source})
	if err != nil {
		return nil, err
	}
	envs := []string{source}
	for i := range open {
		if env := open[i].EnvironmentID; env != "" {
			envs = append(envs, env)
		}
	}
	var largest int64
	for _, env := range envs {
		services, err := tx.ListResources(ctx, env, string(service.Kind))
		if err != nil {
			return nil, err
		}
		var required int64
		for _, r := range services {
			spec, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return nil, err
			}
			svc := spec.(*resourcev1.Service)
			if env == source && previewServiceExclusionReason(r.Name, svc, volumes) != "" {
				continue
			}
			required += previewMemory(svc)
		}
		largest = max(largest, required)
	}
	return previewMemoryNotes(ref, policy, largest), nil
}

// previewServiceExclusionReason returns a fact-consequence-fix note explaining
// why a source service cannot run in a preview under the allowlist, or "" if allowed.
func previewServiceExclusionReason(name string, svc *resourcev1.Service, volumes map[string]loadedRes[*resourcev1.Volume]) string {
	app := svc.GetApp()
	if app == nil {
		return fmt.Sprintf("Service %s has no container spec, so it was omitted from this preview. Configure an image or build for %s in the source environment to include it in previews.", name, name)
	}
	if app.GetPrivileged() {
		return fmt.Sprintf("Service %s runs privileged, so it was omitted from this preview because previews never grant host privileges. Remove privileged mode to include it in previews.", name)
	}
	if app.GetHostNetwork() {
		return fmt.Sprintf("Service %s uses host networking, so it was omitted from this preview because previews stay isolated on their own networks. Use a project network to include it in previews.", name)
	}
	if app.GetHostPid() {
		return fmt.Sprintf("Service %s uses the host PID namespace, so it was omitted from this preview because previews never grant host access. Remove host_pid to include it in previews.", name)
	}
	if len(app.GetCapAdd()) > 0 {
		return fmt.Sprintf("Service %s adds Linux capabilities (%s), so it was omitted from this preview because previews never grant extra capabilities. Drop cap_add to include it in previews.", name, strings.Join(app.GetCapAdd(), ", "))
	}
	if len(app.GetGroupAdd()) > 0 {
		return fmt.Sprintf("Service %s joins host groups (%s), so it was omitted from this preview because previews never grant host group access. Remove group_add to include it in previews.", name, strings.Join(app.GetGroupAdd(), ", "))
	}
	if len(app.GetDevices()) > 0 || app.GetGpus() != nil {
		return fmt.Sprintf("Service %s attaches host devices or GPUs, so it was omitted from this preview because previews never grant device access. Remove devices and GPUs to include it in previews.", name)
	}
	if len(app.GetSecurityOpt()) > 0 {
		return fmt.Sprintf("Service %s sets custom security_opt (%s), so it was omitted from this preview because previews never loosen container confinement. Remove security_opt to include it in previews.", name, strings.Join(app.GetSecurityOpt(), ", "))
	}
	if len(app.GetExternalNetworks()) > 0 {
		return fmt.Sprintf("Service %s joins external networks (%s), so it was omitted from this preview because previews never connect to outside networks. Use an environment network to include it in previews.", name, strings.Join(app.GetExternalNetworks(), ", "))
	}
	if app.GetRegistryLogin() != "" && svc.GetBuild() == nil {
		return fmt.Sprintf("Service %s pulls a private image using registry login %s, so it was omitted from this preview because registry logins are never copied to previews. Use a public image or build from the repository to include it in previews.", name, app.GetRegistryLogin())
	}
	if b := svc.GetBuild(); b != nil && b.GetGit().GetUrl() != "" {
		if !isAllowedPreviewGitURL(b.GetGit().GetUrl()) {
			return fmt.Sprintf("Service %s builds from %s instead of an https:// URL, so it was omitted from this preview because previews allow only HTTPS repositories. Switch the repository URL to https:// to include it in previews.", name, b.GetGit().GetUrl())
		}
		if service.UsesGitPack(b.GetGitLogin()) {
			return fmt.Sprintf("Service %s builds from %s using a deploy key or stored Git credential, so it was omitted from this preview because deploy keys and stored Git credentials are never used by previews. Switch the repository to anonymous HTTPS or connect the GitHub App to include it in previews.", name, b.GetGit().GetUrl())
		}
	}
	for _, m := range app.GetMounts() {
		switch src := m.GetSource().(type) {
		case *resourcev1.Mount_HostPath:
			if resource.ControlsDocker(src.HostPath) {
				return fmt.Sprintf("Service %s mounts the Docker socket (%s), so it was omitted from this preview because previews never grant host or Docker access. Remove the Docker socket mount to include it in previews.", name, src.HostPath)
			}
			return fmt.Sprintf("Service %s mounts server path %s, so it was omitted from this preview because bind mounts are never copied to previews. Replace the bind mount with a named volume to include it in previews.", name, src.HostPath)
		case *resourcev1.Mount_SecretFile:
			return fmt.Sprintf("Service %s mounts secret file %s, so it was omitted from this preview because source secrets are never copied to previews. Remove the secret file mount or use preview-safe config.", name, m.GetTarget())
		case *resourcev1.Mount_Volume:
			if m.GetExternal() {
				return fmt.Sprintf("Service %s mounts external or taken-on volume %s, so it was omitted from this preview because previews never mount external storage. Use a managed named volume to include it in previews.", name, src.Volume)
			}
			if vr, ok := volumes[src.Volume]; ok {
				if len(vr.spec.GetOptions()) > 0 || (vr.spec.GetDriver() != "" && vr.spec.GetDriver() != "local") {
					return fmt.Sprintf("Service %s mounts volume %s with custom driver or options, so it was omitted from this preview because volume driver options are never copied to previews. Use a plain local volume to include it in previews.", name, src.Volume)
				}
			}
		}
	}
	return ""
}

// isAllowedPreviewGitURL allows only HTTPS URLs (anonymous HTTPS for public
// repos, or HTTPS with GitHub App token for private repos), never HTTP or SSH.
func isAllowedPreviewGitURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(u, "https://")
}

// checkPreviewBranchName accepts plain Git branch names only and refuses
// arbitrary refs (such as refs/pull/* or refs/tags/*), HEAD, full commit SHAs,
// and malformed ref syntax so fork PR heads cannot deploy without slice 2's
// passkey approval (ADR 0139).
func checkPreviewBranchName(raw string) (string, error) {
	b := strings.TrimSpace(raw)
	if b == "" {
		return "", fault.New(ErrInvalid, "name the Git branch to preview, such as feature/login")
	}
	if strings.HasPrefix(strings.ToLower(b), "refs/") {
		return "", fault.New(ErrInvalid, "%s is a full Git ref, not a branch name, so it cannot open a branch preview. Name a repository branch such as feature/login instead", b)
	}
	if strings.EqualFold(b, "HEAD") {
		return "", fault.New(ErrInvalid, "HEAD is not a branch name, so it cannot open a branch preview. Name a repository branch such as main or feature/login instead")
	}
	if isPreviewHexSHA(b) {
		return "", fault.New(ErrInvalid, "%s looks like a commit SHA rather than a branch name, so it cannot open a branch preview. Name a repository branch such as feature/login instead", b)
	}
	if strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") || strings.HasPrefix(b, ".") ||
		strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".") || strings.HasSuffix(b, ".lock") ||
		strings.Contains(b, "..") || strings.Contains(b, "@{") || strings.Contains(b, "//") ||
		strings.ContainsAny(b, " \t\r\n\\~^:?*[") {
		return "", fault.New(ErrInvalid, "%s is not a valid Git branch name, so it cannot open a preview. Name a repository branch such as feature/login instead", b)
	}
	for i := range len(b) {
		if b[i] < 0x20 || b[i] == 0x7f {
			return "", fault.New(ErrInvalid, "branch name contains control characters, so it cannot open a preview. Name a repository branch such as feature/login instead")
		}
	}
	return b, nil
}

func isPreviewHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func repoShortName(rawURL string) string {
	s := strings.TrimSuffix(strings.TrimSpace(rawURL), ".git")
	if i := strings.LastIndex(s, "/"); i >= 0 && i+1 < len(s) {
		return s[i+1:]
	}
	return ""
}

func previewDisplayName(branch string, pr uint32) string {
	if pr > 0 {
		return fmt.Sprintf("PR #%d", pr)
	}
	return branch
}

func previewImageVolumeName(svcName string, idx int) string {
	suffix := "-" + strconv.Itoa(idx)
	prefix := "img-"
	svc := sanitizeLabel(svcName)
	if svc == "" {
		svc = "svc"
	}
	maxSvc := 63 - len(prefix) - len(suffix)
	if len(svc) > maxSvc {
		svc = strings.TrimRight(svc[:maxSvc], "-")
	}
	return prefix + svc + suffix
}

const previewPasswordAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func generatePreviewPassword(n int) (string, error) {
	out := make([]byte, n)
	maxIdx := big.NewInt(int64(len(previewPasswordAlphabet)))
	for i := range out {
		v, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", err
		}
		out[i] = previewPasswordAlphabet[v.Int64()]
	}
	return string(out), nil
}
