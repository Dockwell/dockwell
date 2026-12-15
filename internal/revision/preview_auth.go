// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// ErrPreviewDeployBlocked means a transactional boundary check refused a
// preview deploy because the policy, source environment, effective editor,
// authorizer, or commit authorization became stale or invalid (ADR 0139, section 7).
var ErrPreviewDeployBlocked = errors.New("preview deploy blocked by authorization or policy boundary check")

// Structured waiting reason codes returned on PreviewBlockError and persisted on previews.
const (
	PreviewReasonNeedsApproval        = "needs_approval"
	PreviewReasonForkNeedsPasskey     = "fork_needs_passkey"
	PreviewReasonEditorGrantsLost     = "editor_grants_lost"
	PreviewReasonAuthorizerGrantsLost = "authorizer_grants_lost"
	PreviewReasonPolicyChanged        = "policy_changed"
	PreviewReasonSourceProtected      = "source_protected"
	PreviewReasonAuthorizationRevoked = "authorization_revoked"
	PreviewReasonPRReopened           = "pr_reopened"
	PreviewReasonLimitReached         = "limit_reached"
	PreviewReasonCollision            = "collision"
	PreviewReasonPermissionMissing    = "permission_missing"
	PreviewReasonTeardownBlocked      = "teardown_blocked"
)

// PreviewBlockError wraps ErrPreviewDeployBlocked with a machine-readable
// waiting reason code and an operator-facing fact-consequence-fix message.
type PreviewBlockError struct {
	Code    string
	Message string
}

func (e *PreviewBlockError) Error() string { return e.Message }

// Is reports whether target matches ErrPreviewDeployBlocked.
func (e *PreviewBlockError) Is(target error) bool {
	return target == ErrPreviewDeployBlocked
}

// PreviewDeployGuard carries the exact policy, source, editor, and commit
// authorization contract that the engine verifies atomically inside every
// planning, commit (e.db.Revise), and resume/retry boundary (ADR 0139, section 7).
type PreviewDeployGuard struct {
	PreviewID           string   `json:"preview_id"`
	ProjectID           string   `json:"project_id"`
	SourceEnvironmentID string   `json:"source_environment_id"`
	SourceRevision      int      `json:"source_revision"`
	SourceProtected     bool     `json:"source_protected"`
	PolicyRevision      int      `json:"policy_revision"`
	PullRequest         uint32   `json:"pull_request"`
	Generation          uint32   `json:"generation"`
	BaseRepositoryID    int64    `json:"base_repository_id"`
	HeadRepositoryID    int64    `json:"head_repository_id"`
	Commit              string   `json:"commit"`
	Capabilities        []string `json:"capabilities"`
	AuthorizationID     string   `json:"authorization_id"`
	AuthorizerUserID    string   `json:"authorizer_user_id"`
	EditorUserID        string   `json:"editor_user_id"`
}

// ScopedPreviewCaller returns a principal scoped strictly to projectID at
// developer rights (never install-admin, never another project) for running
// preview planning, applying, and retries (ADR 0139, section 7).
func ScopedPreviewCaller(projectID, userID string) place.Caller {
	return place.Caller{
		UserID:          userID,
		Grants:          []store.Grant{{UserID: userID, ProjectID: projectID, Role: store.RoleDeveloper}},
		TokenID:         "preview:" + projectID,
		TokenRole:       store.RoleDeveloper,
		TokenInProjects: true,
	}
}

// SnapshotPreviewGrants copies a caller's grants into deterministic protobuf
// form for recording the effective editor on PreviewPolicy.
func SnapshotPreviewGrants(grants []store.Grant) []*resourcev1.PreviewGrant {
	if len(grants) == 0 {
		return nil
	}
	out := make([]*resourcev1.PreviewGrant, 0, len(grants))
	for _, g := range grants {
		out = append(out, &resourcev1.PreviewGrant{
			ProjectId: g.ProjectID,
			Role:      g.Role,
		})
	}
	slices.SortFunc(out, func(a, b *resourcev1.PreviewGrant) int {
		if c := cmp.Compare(a.GetProjectId(), b.GetProjectId()); c != 0 {
			return c
		}
		return cmp.Compare(a.GetRole(), b.GetRole())
	})
	return out
}

func previewPolicyConfigChanged(a, b *resourcev1.PreviewPolicy) bool {
	if a == nil && b == nil {
		return false
	}
	if a == nil || b == nil {
		return true
	}
	return a.GetEnabled() != b.GetEnabled() ||
		a.GetServer() != b.GetServer() ||
		a.GetZone() != b.GetZone() ||
		a.GetTtlDays() != b.GetTtlDays() ||
		a.GetMaxPreviews() != b.GetMaxPreviews() ||
		a.GetDnsProvider() != b.GetDnsProvider() ||
		a.GetRepositoryId() != b.GetRepositoryId() ||
		a.GetRepositoryName() != b.GetRepositoryName() ||
		a.GetSelection() != b.GetSelection() ||
		a.GetLabel() != b.GetLabel() ||
		a.GetIncludeDrafts() != b.GetIncludeDrafts()
}

func previewGrantsEqual(a, b []*resourcev1.PreviewGrant) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].GetProjectId() != b[i].GetProjectId() || a[i].GetRole() != b[i].GetRole() {
			return false
		}
	}
	return true
}

// requiredSourceDeployRole returns the minimum role required to deploy in the
// source environment: admin/owner when protected, developer when open.
func requiredSourceDeployRole(sourceProtected bool) string {
	if sourceProtected {
		return store.RoleAdmin
	}
	return store.RoleDeveloper
}

// CheckPreviewEditorGrants verifies that the policy's effective editor still
// exists, still holds deploy rights in the source environment, and has not had
// any of the grants recorded when they saved the policy narrowed (ADR 0139, section 7).
func CheckPreviewEditorGrants(ctx context.Context, tx *store.Tx, projectID string, sourceProtected bool, policy *resourcev1.PreviewPolicy) error {
	if policy == nil {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: "preview rules are not configured on this environment, so previews stopped deploying. Save preview rules to resume.",
		}
	}
	editorID := policy.GetEditorUserId()
	if editorID == "" {
		// Policy saved without an authenticated user (e.g., local engine tests without roles).
		return nil
	}
	u, err := tx.GetUser(ctx, editorID)
	if err != nil || u.RemovedAt != nil {
		return &PreviewBlockError{
			Code:    PreviewReasonEditorGrantsLost,
			Message: "the person who last saved these preview rules no longer has an account, so previews stopped deploying. Save the preview rules as an active admin to take them over.",
		}
	}
	curGrants, err := tx.Grants(ctx, editorID)
	if err != nil {
		return err
	}
	need := requiredSourceDeployRole(sourceProtected)
	held := place.Holds(curGrants, place.Place{Project: projectID, Protected: sourceProtected})
	if store.RoleRank(held) < store.RoleRank(need) {
		return &PreviewBlockError{
			Code:    PreviewReasonEditorGrantsLost,
			Message: "the person who last saved these preview rules can no longer deploy to the source environment, so previews stopped deploying. Have another admin save the preview rules to take them over.",
		}
	}
	for _, saved := range policy.GetEditorGrants() {
		var p place.Place
		if saved.GetProjectId() != store.Install {
			p = place.Place{Project: saved.GetProjectId()}
		} else {
			p = place.Install
		}
		if store.RoleRank(place.Holds(curGrants, p)) < store.RoleRank(saved.GetRole()) {
			return &PreviewBlockError{
				Code:    PreviewReasonEditorGrantsLost,
				Message: "the grants of the person who last saved these preview rules narrowed, so previews stopped deploying. Have another admin save the preview rules to take them over.",
			}
		}
	}
	return nil
}

// CheckPreviewAuthorizerGrants verifies that authorizerUserID still exists and
// still holds deploy rights in the source environment (ADR 0139, section 7).
func CheckPreviewAuthorizerGrants(ctx context.Context, tx *store.Tx, projectID string, sourceProtected bool, authorizerUserID string, _ []string) error {
	if authorizerUserID == "" {
		return &PreviewBlockError{
			Code:    PreviewReasonAuthorizerGrantsLost,
			Message: "this preview deploy has no authorizer recorded, so it waits for approval. Approve the commit to deploy.",
		}
	}
	u, err := tx.GetUser(ctx, authorizerUserID)
	if err != nil || u.RemovedAt != nil {
		return &PreviewBlockError{
			Code:    PreviewReasonAuthorizerGrantsLost,
			Message: "the person who approved this preview commit no longer has an account, so it cannot deploy. Have an authorized member approve this commit again.",
		}
	}
	curGrants, err := tx.Grants(ctx, authorizerUserID)
	if err != nil {
		return err
	}
	need := requiredSourceDeployRole(sourceProtected)
	held := place.Holds(curGrants, place.Place{Project: projectID, Protected: sourceProtected})
	if store.RoleRank(held) < store.RoleRank(need) {
		return &PreviewBlockError{
			Code:    PreviewReasonAuthorizerGrantsLost,
			Message: "the person who approved this preview commit can no longer deploy to the source environment, so it cannot deploy. Have an authorized member approve this commit again.",
		}
	}
	return nil
}

// VerifyPreviewDeployGuard rechecks the policy revision, source environment
// revision and protection, effective editor grants, authorizer grants, and the
// commit-bound authorization inside the transaction (ADR 0139, section 7).
func VerifyPreviewDeployGuard(ctx context.Context, tx *store.Tx, g *PreviewDeployGuard) error {
	if g == nil {
		return nil
	}
	srcRec, err := tx.GetResourceByID(ctx, g.SourceEnvironmentID)
	if err != nil || srcRec.Kind != string(scope.EnvironmentKind) || srcRec.Spec == nil {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: "the source environment for this preview no longer exists, so the preview cannot deploy. Close this preview or configure rules on a live environment.",
		}
	}
	var srcSpec resourcev1.Environment
	if err := proto.Unmarshal(srcRec.Spec, &srcSpec); err != nil {
		return fmt.Errorf("can't read source environment %s: %w", srcRec.Name, err)
	}
	pol := srcSpec.GetPreviews()
	if pol == nil || !pol.GetEnabled() {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: fmt.Sprintf("previews are disabled on %s, so this preview cannot deploy. Enable preview rules on %s to resume.", srcRec.Name, srcRec.Name),
		}
	}
	curProtected := scope.ProtectedSpec(srcRec.Name, srcRec.Spec)
	if curProtected != g.SourceProtected {
		if curProtected {
			return &PreviewBlockError{
				Code:    PreviewReasonSourceProtected,
				Message: fmt.Sprintf("source environment %s became protected after this commit was approved, so the preview waits for fresh approval from an admin.", srcRec.Name),
			}
		}
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: fmt.Sprintf("source environment %s changed protection after this commit was approved, so the preview waits for fresh approval.", srcRec.Name),
		}
	}
	if srcRec.Revision != g.SourceRevision || srcRec.Revision != g.PolicyRevision {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: fmt.Sprintf("preview rules or source environment %s changed after this commit was approved, so the preview waits for fresh approval.", srcRec.Name),
		}
	}
	if err := CheckPreviewEditorGrants(ctx, tx, g.ProjectID, curProtected, pol); err != nil {
		return err
	}

	prev, err := tx.GetPreview(ctx, g.PreviewID)
	if err != nil {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: "the preview record was not found, so the deploy stopped. Refresh the preview list.",
		}
	}
	if store.PreviewIsClosed(prev.State) || prev.State == store.PreviewClosing || prev.State == store.PreviewTeardownBlocked {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: fmt.Sprintf("preview %s is %s, so this deploy stopped.", prev.EnvironmentName, prev.State),
		}
	}
	if prev.Generation != g.Generation {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: fmt.Sprintf("preview %s moved to generation %d, so this generation %d deploy stopped.", prev.EnvironmentName, prev.Generation, g.Generation),
		}
	}
	wantCaps := store.NormalizePreviewCapabilities(g.Capabilities)
	if store.NormalizePreviewCapabilities(store.SplitPreviewCapabilities(prev.Capabilities)) != wantCaps {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: fmt.Sprintf("preview %s capabilities changed, so this deploy stopped and needs a new generation.", prev.EnvironmentName),
		}
	}

	authRec, err := tx.GetPreviewAuthorization(ctx, g.AuthorizationID)
	if err != nil {
		return &PreviewBlockError{
			Code:    PreviewReasonNeedsApproval,
			Message: "no matching commit authorization was found, so the preview waits for approval. Approve this commit to deploy.",
		}
	}
	if authRec.RevokedAt != nil {
		return &PreviewBlockError{
			Code:    PreviewReasonAuthorizationRevoked,
			Message: "the authorization for this commit was revoked, so it will not deploy. Approve the commit again to deploy.",
		}
	}
	if authRec.PreviewID != g.PreviewID ||
		authRec.BaseRepositoryID != g.BaseRepositoryID ||
		authRec.HeadRepositoryID != g.HeadRepositoryID ||
		authRec.PullRequest != g.PullRequest ||
		authRec.Generation != g.Generation ||
		authRec.Commit != g.Commit ||
		authRec.PolicyRevision != g.PolicyRevision ||
		store.NormalizePreviewCapabilities(store.SplitPreviewCapabilities(authRec.Capabilities)) != wantCaps {
		return &PreviewBlockError{
			Code:    PreviewReasonNeedsApproval,
			Message: "the authorization no longer matches this pull request commit, generation, policy revision, or capability set, so the preview waits for fresh approval.",
		}
	}
	if g.BaseRepositoryID != g.HeadRepositoryID && !authRec.ForkPasskeyVerified {
		return &PreviewBlockError{
			Code:    PreviewReasonForkNeedsPasskey,
			Message: "fork pull request commits require passkey approval before deploying. Approve this commit with a passkey.",
		}
	}
	if prev.GithubClosedAt != nil && prev.GithubClosedAt.After(authRec.CreatedAt) {
		return &PreviewBlockError{
			Code:    PreviewReasonPRReopened,
			Message: "this pull request was closed and reopened after approval, so the preview waits for fresh approval.",
		}
	}
	return CheckPreviewAuthorizerGrants(ctx, tx, g.ProjectID, curProtected, authRec.AuthorizerUserID, g.Capabilities)
}

// confirmPreviewZoneKeys confirms the preview zone's shared wildcard certificate
// key on the chosen preview server when an admin commits an enabled PreviewPolicy,
// so the certificate manager can deliver the wildcard TLS key and scoped developer
// preview deploys can serve routes in that zone without needing admin rights
// (ADR 0088, ADR 0139).
func confirmPreviewZoneKeys(ctx context.Context, tx *store.Tx, items []item) error {
	var policies []*resourcev1.PreviewPolicy
	for i := range items {
		env, ok := items[i].spec.(*resourcev1.Environment)
		if !ok || env == nil {
			continue
		}
		pol := env.GetPreviews()
		if pol != nil && pol.GetEnabled() && pol.GetServer() != "" && pol.GetZone() != "" {
			policies = append(policies, pol)
		}
	}
	if len(policies) == 0 {
		return nil
	}
	certs, err := tx.ListKind(ctx, string(certificate.Kind))
	if err != nil {
		return err
	}
	pairs := map[string][]string{}
	for _, pol := range policies {
		wildcard := "*." + strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pol.GetZone()), "."))
		for i := range certs {
			var spec resourcev1.DnsCertificate
			if proto.Unmarshal(certs[i].Spec, &spec) != nil {
				continue
			}
			for _, d := range spec.GetDomains() {
				if strings.EqualFold(strings.TrimSuffix(d, "."), wildcard) {
					if !slices.Contains(pairs[pol.GetServer()], certs[i].ID) {
						pairs[pol.GetServer()] = append(pairs[pol.GetServer()], certs[i].ID)
					}
				}
			}
		}
	}
	return ConfirmKeys(ctx, tx, pairs)
}
