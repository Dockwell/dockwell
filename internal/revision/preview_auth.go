// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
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
		a.GetSleepAfter() != b.GetSleepAfter() || a.GetMemoryGib() != b.GetMemoryGib() ||
		a.GetDnsProvider() != b.GetDnsProvider() ||
		a.GetRepositoryId() != b.GetRepositoryId() ||
		a.GetRepositoryName() != b.GetRepositoryName() ||
		a.GetSelection() != b.GetSelection() ||
		a.GetLabel() != b.GetLabel() ||
		a.GetIncludeDrafts() != b.GetIncludeDrafts() ||
		a.GetSeed() != b.GetSeed() ||
		a.GetSeedLimitGib() != b.GetSeedLimitGib() ||
		!slices.Equal(a.GetSharedValueIds(), b.GetSharedValueIds())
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

// CheckPreviewAuthorizerGrants verifies that authorizerUserID still exists,
// still holds deploy rights in the source environment, and — when capabilities
// includes "shared-values" — still holds permission to read the source
// environment's secrets/values (developer in open, admin in protected)
// (ADR 0139, section 7).
func CheckPreviewAuthorizerGrants(ctx context.Context, tx *store.Tx, projectID string, sourceProtected bool, authorizerUserID string, capabilities []string) error {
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
	if slices.Contains(capabilities, "shared-values") {
		// Reading shared values requires at least RevealSecret rights in the source
		// environment: developer when open, admin when protected (ADR 0139, section 7).
		readNeed := store.RoleDeveloper
		if sourceProtected {
			readNeed = store.RoleAdmin
		}
		if store.RoleRank(held) < store.RoleRank(readNeed) {
			return &PreviewBlockError{
				Code:    PreviewReasonAuthorizerGrantsLost,
				Message: "the person who approved shared values for this preview can no longer read values in the source environment, so it cannot deploy. Have an authorized member approve this commit again.",
			}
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
	if slices.Contains(store.SplitPreviewCapabilities(wantCaps), "seed") &&
		(srcRec.Scope != g.ProjectID || prev.ProjectID != g.ProjectID || prev.SourceEnvironmentID != g.SourceEnvironmentID ||
			prev.PullRequest != g.PullRequest || g.PullRequest == 0 || pol.GetRepositoryId() != g.BaseRepositoryID ||
			g.BaseRepositoryID <= 0 || g.BaseRepositoryID != g.HeadRepositoryID || prev.BaseRepositoryID != g.BaseRepositoryID ||
			prev.HeadRepositoryID != g.HeadRepositoryID || prev.HeadCommit != g.Commit || g.Commit == "") {
		return &PreviewBlockError{Code: PreviewReasonNeedsApproval, Message: "The pull request changed, so the preview needs approval for its current commit."}
	}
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
		(slices.Contains(g.Capabilities, "seed") && (authRec.ProjectID != g.ProjectID || authRec.SourceEnvironmentID != g.SourceEnvironmentID)) ||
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
	// Shared values reach ONLY same-repository generations, never forks (ADR 0139, section 7).
	if (slices.Contains(g.Capabilities, "shared-values") || slices.Contains(g.Capabilities, "seed")) && (g.BaseRepositoryID <= 0 || g.HeadRepositoryID != g.BaseRepositoryID) {
		return &PreviewBlockError{
			Code:    PreviewReasonPolicyChanged,
			Message: "fork pull request previews cannot receive shared values or database seeds, so this deploy stopped. Approve this commit with deploy only.",
		}
	}
	if GithubClosedAfter(prev.GithubClosedAt, authRec.GithubClosedAt, authRec.GithubUpdatedAt) {
		return &PreviewBlockError{
			Code:    PreviewReasonPRReopened,
			Message: "this pull request was closed and reopened after approval, so the preview waits for fresh approval.",
		}
	}
	return CheckPreviewAuthorizerGrants(ctx, tx, g.ProjectID, curProtected, authRec.AuthorizerUserID, g.Capabilities)
}

// GithubClosedAfter reports whether GitHub's closed_at timestamp is strictly
// later than the GitHub timestamps (closed_at or updated_at) observed when a
// preview generation started or was authorized. It never compares GitHub's
// timestamps against the control server's local clock (ADR 0139, section 7).
func GithubClosedAfter(closedAt, seenClosedAt, seenUpdatedAt *time.Time) bool {
	if closedAt == nil {
		return false
	}
	if seenClosedAt != nil {
		return closedAt.After(*seenClosedAt)
	}
	if seenUpdatedAt != nil {
		return closedAt.After(*seenUpdatedAt)
	}
	return true
}

// planPreviewZoneKeys records any unconfirmed (server, serving cert) pair for
// an enabled PreviewPolicy (whether from saving the policy itself or from
// adding/updating a matching DnsCertificate after the policy already exists)
// onto plan.ExtraKeyPairs and the edited item's HostAccess so ApplyChange
// requires an admin passkey (STEP_UP_ACTION_APPLY_ROOT_CHANGE) and confirms
// the key pair only through the standard ADR 0088 apply path.
func (e *Engine) planPreviewZoneKeys(ctx context.Context, keys **keyContext, items []item, plan *Plan, access map[string][]resource.Access, fp io.Writer) {
	seenPair := map[string]bool{}
	recordPair := func(itemID, server, certID, zone string, domains []string) {
		if server == "" || certID == "" || zone == "" {
			return
		}
		if (*keys).confirmed[server][certID] {
			return
		}
		pairKey := server + "\x00" + certID
		if seenPair[pairKey] {
			return
		}
		seenPair[pairKey] = true
		if plan.ExtraKeyPairs == nil {
			plan.ExtraKeyPairs = map[string][]string{}
		}
		if !slices.Contains(plan.ExtraKeyPairs[server], certID) {
			plan.ExtraKeyPairs[server] = append(plan.ExtraKeyPairs[server], certID)
		}
		wildcard := "*." + strings.ToLower(strings.TrimSuffix(strings.TrimSpace(zone), "."))
		a := resource.Access{
			Kind:    resource.AccessCertificateKey,
			Path:    wildcard,
			Address: certID,
			Detail:  strings.Join(domains, ", "),
		}
		access[itemID] = append(access[itemID], resource.NewAccess(access[itemID], []resource.Access{a})...)
		fmt.Fprintf(fp, "preview-key %s|%s|%s\n", server, certID, wildcard)
	}

	var certItems []*item
	for i := range items {
		switch spec := items[i].spec.(type) {
		case *resourcev1.Environment:
			pol := spec.GetPreviews()
			if pol == nil || !pol.GetEnabled() || pol.GetServer() == "" || pol.GetZone() == "" {
				continue
			}
			if *keys == nil {
				*keys = e.keysWith(ctx, items)
			}
			zone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pol.GetZone()), "."))
			cert, found := certificate.Serving((*keys).shared, "p."+zone, items[i].ref.Scope, pol.GetServer(), e.controlServer, (*keys).panels)
			if !found || cert.ID == "" {
				continue
			}
			recordPair(items[i].id, pol.GetServer(), cert.ID, pol.GetZone(), cert.Spec.GetDomains())
		case *resourcev1.DnsCertificate:
			if spec != nil && len(spec.GetDomains()) > 0 {
				certItems = append(certItems, &items[i])
			}
		}
	}
	if len(certItems) == 0 {
		return
	}
	// Deferred item 2 & M3: when a matching certificate is added or updated after
	// preview rules already exist, pair the certificate Serving will actually pick
	// with every enabled preview policy it covers in the same change.
	var storedEnvs []store.Resource
	_ = e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		storedEnvs, err = tx.ListKind(ctx, string(scope.EnvironmentKind))
		return err
	})
	editedEnv := map[string]bool{}
	for i := range items {
		if items[i].ref.Kind == scope.EnvironmentKind {
			editedEnv[items[i].id] = true
		}
	}
	for _, ci := range certItems {
		certSpec := ci.spec.(*resourcev1.DnsCertificate)
		if *keys == nil {
			*keys = e.keysWith(ctx, items)
		}
		for i := range storedEnvs {
			if editedEnv[storedEnvs[i].ID] || storedEnvs[i].Spec == nil {
				continue
			}
			var env resourcev1.Environment
			if proto.Unmarshal(storedEnvs[i].Spec, &env) != nil {
				continue
			}
			pol := env.GetPreviews()
			if pol == nil || !pol.GetEnabled() || pol.GetServer() == "" || pol.GetZone() == "" {
				continue
			}
			zone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pol.GetZone()), "."))
			serving, found := certificate.Serving((*keys).shared, "p."+zone, storedEnvs[i].Scope, pol.GetServer(), e.controlServer, (*keys).panels)
			if !found || serving.ID != ci.id {
				continue
			}
			recordPair(ci.id, pol.GetServer(), ci.id, pol.GetZone(), certSpec.GetDomains())
		}
	}
}

// PreviewWildcardCertUnconfirmed reports whether an enabled PreviewPolicy has a
// certificate that certificate.Serving would pick for *.<zone> covering projectID
// whose key pair is not yet confirmed on pol.Server (deferred item 2 & M3).
func (e *Engine) PreviewWildcardCertUnconfirmed(ctx context.Context, projectID string, pol *resourcev1.PreviewPolicy) bool {
	if e == nil || pol == nil || !pol.GetEnabled() || pol.GetServer() == "" || pol.GetZone() == "" {
		return false
	}
	keys := e.keysWith(ctx, nil)
	zone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pol.GetZone()), "."))
	cert, found := certificate.Serving(keys.shared, "p."+zone, projectID, pol.GetServer(), e.controlServer, keys.panels)
	if !found || cert.ID == "" {
		return false
	}
	return !keys.confirmed[pol.GetServer()][cert.ID]
}

// forgetPreviewZoneKeys removes (server, wildcard cert) confirmations from
// certificates.confirmed when a preview policy is disabled, deleted, or moved
// to a different server or zone, while keeping any (server, cert) pair still
// selected by certificate.Serving for a non-preview route on that server or
// another enabled preview policy (ADR 0088, ADR 0139).
func (e *Engine) forgetPreviewZoneKeys(ctx context.Context, tx *store.Tx, items []item) error {
	type pairKey struct {
		server string
		zone   string
	}
	var drop []pairKey
	for i := range items {
		before, _ := items[i].current.(*resourcev1.Environment)
		after, _ := items[i].spec.(*resourcev1.Environment)
		oldPol := before.GetPreviews()
		if oldPol == nil || !oldPol.GetEnabled() || oldPol.GetServer() == "" || oldPol.GetZone() == "" {
			continue
		}
		oldZone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(oldPol.GetZone()), "."))
		newPol := after.GetPreviews()
		stillSame := newPol != nil &&
			newPol.GetEnabled() &&
			newPol.GetServer() == oldPol.GetServer() &&
			strings.ToLower(strings.TrimSuffix(strings.TrimSpace(newPol.GetZone()), ".")) == oldZone
		if !stillSame {
			k := pairKey{server: oldPol.GetServer(), zone: oldZone}
			if !slices.Contains(drop, k) {
				drop = append(drop, k)
			}
		}
	}
	if len(drop) == 0 {
		return nil
	}

	var panels []string
	if e != nil && e.kinds != nil {
		if t, err := e.kinds.Type("route"); err == nil {
			if p, ok := t.(PanelDomains); ok {
				panels = p.PanelDomains()
			}
		}
	}
	controlServer := ""
	if e != nil {
		controlServer = e.controlServer
	}

	certs, err := tx.ListKind(ctx, string(certificate.Kind))
	if err != nil {
		return err
	}
	shared := make([]certificate.Shared, 0, len(certs))
	for i := range certs {
		if certs[i].Spec == nil {
			continue
		}
		var spec resourcev1.DnsCertificate
		if proto.Unmarshal(certs[i].Spec, &spec) != nil {
			continue
		}
		shared = append(shared, certificate.Shared{ID: certs[i].ID, Name: certs[i].Name, Spec: &spec})
	}
	slices.SortFunc(shared, func(a, b certificate.Shared) int { return strings.Compare(a.Name, b.Name) })

	// Check remaining enabled preview policies and live non-preview routes after
	// the updated specs were written. Keep any (server, cert) pair still selected
	// by certificate.Serving for a non-preview route or enabled preview policy.
	envs, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
	if err != nil {
		return err
	}
	envProject := make(map[string]string, len(envs))
	envIsPreview := make(map[string]bool, len(envs))
	keep := map[string]map[string]bool{}
	markKeep := func(server, certID string) {
		if server == "" || certID == "" {
			return
		}
		if keep[server] == nil {
			keep[server] = map[string]bool{}
		}
		keep[server][certID] = true
	}
	for i := range envs {
		if envs[i].Spec == nil {
			continue
		}
		envProject[envs[i].ID] = envs[i].Scope
		var es resourcev1.Environment
		if proto.Unmarshal(envs[i].Spec, &es) != nil {
			continue
		}
		if es.GetPreview() != nil {
			envIsPreview[envs[i].ID] = true
		}
		pol := es.GetPreviews()
		if pol != nil && pol.GetEnabled() && pol.GetServer() != "" && pol.GetZone() != "" {
			z := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pol.GetZone()), "."))
			if cert, ok := certificate.Serving(shared, "p."+z, envs[i].Scope, pol.GetServer(), controlServer, panels); ok {
				markKeep(pol.GetServer(), cert.ID)
			}
		}
	}

	routes, err := tx.ListKind(ctx, string(routeKind))
	if err != nil {
		return err
	}
	for i := range routes {
		r := &routes[i]
		if r.Spec == nil || envIsPreview[r.Scope] {
			continue
		}
		var rt *resourcev1.Route
		if e != nil {
			dec, derr := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if derr != nil {
				continue
			}
			rt, _ = dec.(*resourcev1.Route)
		} else {
			var parsed resourcev1.Route
			if proto.Unmarshal(r.Spec, &parsed) == nil {
				rt = &parsed
			}
		}
		if rt == nil || rt.GetDomain() == "" || rt.GetTls() != "" {
			continue
		}
		project := envProject[r.Scope]
		placed, perr := tx.Placement(ctx, r.ID, r.Revision)
		if perr != nil {
			return perr
		}
		for _, srv := range placed {
			if cert, ok := certificate.Serving(shared, rt.GetDomain(), project, srv, controlServer, panels); ok {
				markKeep(srv, cert.ID)
			}
		}
	}

	pairs := map[string][]string{}
	for _, d := range drop {
		for i := range shared {
			c := shared[i]
			if !certificate.CoversAny(c.Spec.GetDomains(), "p."+d.zone) {
				continue
			}
			if keep[d.server][c.ID] {
				continue
			}
			if !slices.Contains(pairs[d.server], c.ID) {
				pairs[d.server] = append(pairs[d.server], c.ID)
			}
		}
	}
	return ForgetKeyPairs(ctx, tx, pairs)
}
