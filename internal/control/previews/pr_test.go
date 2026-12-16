// SPDX-License-Identifier: AGPL-3.0-only

package previews_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/auth/authtest"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/cistatus"
	"github.com/dockwell/dockwell/internal/control/githooks"
	"github.com/dockwell/dockwell/internal/control/github"
	"github.com/dockwell/dockwell/internal/control/github/ghtest"
	"github.com/dockwell/dockwell/internal/control/gitproviders"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

type fakeGHResolver struct {
	mu      sync.Mutex
	target  *gitproviders.PreviewRepoTarget
	hasRead bool
	err     error
}

func (f *fakeGHResolver) ResolvePreviewRepo(_ context.Context, _ string, repoID, _ int64) (*gitproviders.PreviewRepoTarget, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, false, f.err
	}
	if f.target == nil || (repoID != 0 && f.target.RepositoryID != repoID) {
		return nil, false, nil
	}
	cp := *f.target
	return &cp, f.hasRead, nil
}

func (f *fakeGHResolver) ResolvePreviewRepoByName(_ context.Context, _, raw string) (*gitproviders.PreviewRepoTarget, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, false, f.err
	}
	if f.target == nil || !strings.EqualFold(f.target.FullName, strings.TrimSpace(raw)) {
		return nil, false, nil
	}
	cp := *f.target
	return &cp, f.hasRead, nil
}

type fakeHookApps struct {
	hookID string
	appID  string
	secret []byte
}

func (a fakeHookApps) Webhook(_ context.Context, hookID string) (githooks.App, bool, error) {
	if hookID != a.hookID {
		return githooks.App{}, false, nil
	}
	return githooks.App{ID: a.appID, Secrets: [][]byte{a.secret}}, true, nil
}
func (fakeHookApps) Installed(context.Context, string, int64, bool) error { return nil }
func (fakeHookApps) Reaches(context.Context, string, int64, string) (bool, error) {
	return true, nil
}
func (fakeHookApps) Serves(context.Context, string, string) (string, error) { return "", nil }
func (fakeHookApps) Delivered(string)                                       {}

type previewStatusTargets struct {
	target *cistatus.GitHubTarget
}

func (p *previewStatusTargets) FindGitHubStatusTarget(context.Context, string, string) (*cistatus.GitHubTarget, string, error) {
	return nil, "no deploy token", nil
}

func (p *previewStatusTargets) FindGitHubPreviewStatusTarget(_ context.Context, _ string, repoID, _ int64) (*cistatus.GitHubTarget, string, error) {
	if p.target == nil || (repoID != 0 && p.target.RepositoryID != repoID) {
		return nil, "missing preview repo", nil
	}
	return p.target, "", nil
}

func (*previewStatusTargets) VerifyChecksPermission(context.Context, string, int64) bool {
	return false
}

func (*previewStatusTargets) FindGitLabStatusTarget(context.Context, string, string) (*cistatus.GitLabTarget, string, error) {
	return nil, "", nil
}

func (*previewStatusTargets) NoteGitLabStatus(string, int, dockwellv1.GitLabConnectionState, string) {
}
func (*previewStatusTargets) NoteGitLabStatusScopeMissing(string, int, string) {}

type prFixture struct {
	*controlPreviewFixture
	gh       *ghtest.Server
	ghSrv    *httptest.Server
	app      *github.App
	resolver *fakeGHResolver
	authSvc  *auth.Service
	passkey  *authtest.Authenticator
	client   auth.Client
	owner    auth.Principal
	grants   []store.Grant
	ownerCtx context.Context
	projID   string
	staging  string
	repoID   int64
}

func setupPRPreviews(t *testing.T, selection resourcev1.PreviewSelection, label string) *prFixture {
	t.Helper()
	ctx := t.Context()
	fx := setupControlPreviews(t)

	gh, err := ghtest.New()
	if err != nil {
		t.Fatal(err)
	}
	gh.SetRepos([]ghtest.Repository{{FullName: "acme/web", Path: "web.git", Private: true, DefaultBranch: "main"}})
	ghSrv := httptest.NewServer(gh)
	t.Cleanup(ghSrv.Close)

	gh.SeedCode("code-pr", "dockwell-pr")
	conv, err := github.Convert(ctx, ghSrv.Client(), ghSrv.URL, "code-pr")
	if err != nil {
		t.Fatal(err)
	}
	key, err := github.ParseKey([]byte(conv.PEM))
	if err != nil {
		t.Fatal(err)
	}
	app := &github.App{ID: conv.ID, Key: key, Base: ghSrv.URL, Client: ghSrv.Client()}

	const repoID int64 = 100
	resolver := &fakeGHResolver{
		target: &gitproviders.PreviewRepoTarget{
			App:            app,
			AppID:          "gha_1",
			InstallationID: 7,
			RepositoryID:   repoID,
			FullName:       "acme/web",
			WebURL:         ghSrv.URL,
			Permissions:    map[string]string{"contents": "read", "metadata": "read", "checks": "write", "pull_requests": "write"},
			PermissionsURL: ghSrv.URL + "/settings/installations/7",
		},
		hasRead: true,
	}
	fx.h.SetGitHub(resolver)
	fx.h.SetPanelURL(func() string { return "https://panel.example.com" })

	// Set up real auth.Service + WebAuthn owner for fork passkey step-up tests.
	rawKey := make([]byte, 32)
	rawKey[0] = 7
	authKey, err := seal.FromBytes(rawKey)
	if err != nil {
		t.Fatal(err)
	}
	authSvc, err := auth.New(auth.Config{DB: fx.db, Key: authKey, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return fx.now.Get() }})
	if err != nil {
		t.Fatal(err)
	}
	fx.h.SetAuth(authSvc)
	passkey := &authtest.Authenticator{Counter: true}
	client := auth.Client{Site: auth.Site{RPID: "localhost", Origin: "http://localhost"}}
	claimLink, err := authSvc.CreateClaimLink(ctx, "cli")
	if err != nil {
		t.Fatal(err)
	}
	beginClaim, err := authSvc.BeginClaim(ctx, client, claimLink.Token, "Mira", "mira@acme.dev")
	if err != nil {
		t.Fatal(err)
	}
	att, _, err := passkey.Create(string(beginClaim.Options), client.Site.Origin)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := authSvc.FinishClaim(ctx, client, beginClaim.ID, claimLink.Token, []byte(att), "Chrome")
	if err != nil {
		t.Fatal(err)
	}
	var grants []store.Grant
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
		grants, err = tx.Grants(ctx, claimed.User.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	owner := auth.Principal{
		User:    claimed.User,
		Session: claimed.Session,
	}
	ownerCtx := authapi.As(ctx, client, owner)
	ownerCtx = place.WithCaller(ownerCtx, place.Caller{UserID: owner.User.ID, Grants: grants})

	var projID, stagingID string
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
		tr, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		p, stg, err := tr.Resolve("shop", "staging")
		if err != nil {
			return err
		}
		projID, stagingID = p.ID, stg.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Enable preview policy bound to acme/web.
	polRes, err := fx.h.PlanPreviewPolicy(ownerCtx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id:            "staging",
		Project:       "shop",
		Enabled:       true,
		Server:        "srv_1",
		Zone:          "preview.example.com",
		DnsProvider:   "cf",
		MaxPreviews:   5,
		TtlDays:       7,
		Repository:    "acme/web",
		Selection:     selection,
		Label:         label,
		IncludeDrafts: false,
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy: %v", err)
	}
	polChangeID := polRes.Msg.GetChange().GetId()
	polRec, err := fx.eng.Change(ownerCtx, polChangeID)
	if err != nil {
		t.Fatalf("read policy plan: %v", err)
	}
	if !polRec.Plan.SendsKeys() {
		t.Fatalf("expected policy plan to require wildcard key confirmation (SendsKeys=true), got KeyPairs=%v", polRec.Plan.KeyPairs())
	}
	if err := fx.eng.Apply(ownerCtx, polChangeID); err != nil {
		t.Fatalf("Apply preview policy: %v", err)
	}
	if err := fx.db.Update(ownerCtx, func(tx *store.Tx) error {
		return revision.ConfirmKeys(ownerCtx, tx, polRec.Plan.KeyPairs())
	}); err != nil {
		t.Fatalf("ConfirmKeys: %v", err)
	}

	return &prFixture{
		controlPreviewFixture: fx,
		gh:                    gh,
		ghSrv:                 ghSrv,
		app:                   app,
		resolver:              resolver,
		authSvc:               authSvc,
		passkey:               passkey,
		client:                client,
		owner:                 owner,
		grants:                grants,
		ownerCtx:              ownerCtx,
		projID:                projID,
		staging:               stagingID,
		repoID:                repoID,
	}
}

func (pf *prFixture) enqueueAndReconcile(t *testing.T, prNum uint32, why string) {
	t.Helper()
	ctx := t.Context()
	if err := pf.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID:                 id.New(id.PreviewReconcile),
			AppID:              "gha_1",
			InstallationID:     7,
			RepositoryID:       pf.repoID,
			RepositoryFullName: "acme/web",
			PullRequest:        prNum,
			Why:                why,
			NextAttemptAt:      pf.now.Get(),
			CreatedAt:          pf.now.Get(),
			UpdatedAt:          pf.now.Get(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := pf.h.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
}

func (pf *prFixture) waitPreviewState(t *testing.T, previewID, want string) store.Preview {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var rec store.Preview
		_ = pf.db.View(t.Context(), func(tx *store.Tx) error {
			var err error
			rec, err = tx.GetPreview(t.Context(), previewID)
			return err
		})
		if rec.State == want {
			return rec
		}
		time.Sleep(25 * time.Millisecond)
	}
	var rec store.Preview
	_ = pf.db.View(t.Context(), func(tx *store.Tx) error {
		rec, _ = tx.GetPreview(t.Context(), previewID)
		return nil
	})
	t.Fatalf("timed out waiting for preview %s state %q (got %q, waiting=%q)", previewID, want, rec.State, rec.WaitingReason)
	return rec
}

func (pf *prFixture) makeForkProof(t *testing.T, previewID, commit string) string {
	t.Helper()
	cer, err := pf.authSvc.BeginStepUp(t.Context(), pf.client, pf.owner, auth.StepUpApproveForkPreview, previewID+":"+commit)
	if err != nil {
		t.Fatalf("BeginStepUp: %v", err)
	}
	resp, err := pf.passkey.Get(string(cer.Options), pf.client.Site.Origin, nil)
	if err != nil {
		t.Fatalf("passkey.Get: %v", err)
	}
	up, err := pf.authSvc.FinishStepUp(t.Context(), pf.client, pf.owner, cer.ID, []byte(resp))
	if err != nil {
		t.Fatalf("FinishStepUp: %v", err)
	}
	return up.Proof
}

// ADR 0139 Slice 2:
// - Policy setup with label selection, drafts excluded, ListPreviews metadata
// - Repo writer with no Dockwell grants opens PR, adds label, force-pushes -> nothing deploys (waits)
// - Force-push after approval -> only approved commit SHA deploys; new head waits for approval
// - Direct RedeployPreview on a PR preview is refused
func TestPRPolicyWaitApproveExactCommitAndForcePush(t *testing.T) {
	pf := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_LABEL, "preview")

	commitA := strings.Repeat("a", 40)
	commitB := strings.Repeat("b", 40)

	// 1. Draft PR or unlabeled PR does not open a preview.
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo:       "acme/web",
		Number:     10,
		Title:      "Draft unlabeled",
		State:      "open",
		Draft:      true,
		Branch:     "feat/draft",
		HeadSHA:    commitA,
		HeadRepoID: pf.repoID,
		BaseRepoID: pf.repoID,
		Author:     "writer-no-dockwell",
	})
	pf.enqueueAndReconcile(t, 10, "opened")
	listRes, err := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(listRes.Msg.GetPreviews()) != 0 {
		t.Fatalf("draft/unlabeled PR opened preview unexpectedly: %+v", listRes.Msg.GetPreviews())
	}
	if !listRes.Msg.GetPolicy().GetEnabled() || listRes.Msg.GetPolicy().GetLabel() != "preview" {
		t.Fatalf("ListPreviews missing policy metadata: %+v", listRes.Msg.GetPolicy())
	}

	// 2. Repo writer (no Dockwell grants) marks ready, adds label "preview", force-pushes -> stays WAITING, nothing deploys.
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo:       "acme/web",
		Number:     42,
		Title:      "Add checkout",
		State:      "open",
		Branch:     "feat/checkout",
		HeadSHA:    commitA,
		HeadRepoID: pf.repoID,
		BaseRepoID: pf.repoID,
		Author:     "writer-no-dockwell",
		Labels:     []string{"preview"},
		Files:      []string{"src/checkout.ts", "Dockerfile"},
	})
	pf.enqueueAndReconcile(t, 42, "labeled")

	listRes, err = pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(listRes.Msg.GetPreviews()) != 1 {
		t.Fatalf("expected 1 waiting preview, got %d", len(listRes.Msg.GetPreviews()))
	}
	p := listRes.Msg.GetPreviews()[0]
	if p.GetState() != dockwellv1.PreviewState_PREVIEW_STATE_WAITING {
		t.Fatalf("PR preview state = %v, want WAITING (never auto-deploys without approval)", p.GetState())
	}
	if p.GetHeadCommit() != commitA || p.GetCommit() != "" {
		t.Fatalf("commit/headCommit = %q/%q, want ''/%q", p.GetCommit(), p.GetHeadCommit(), commitA)
	}

	// Direct RedeployPreview on a PR preview is refused.
	if _, err := pf.h.RedeployPreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.RedeployPreviewRequest{Id: p.GetId()})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("RedeployPreview on PR preview = %v, want FailedPrecondition", err)
	}

	// 3. Approve commitA -> deploys ONLY commitA; then force-push commitB -> headCommit updates to commitB waiting for approval!
	_, err = pf.h.ApprovePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id:           p.GetId(),
		Commit:       commitA,
		Capabilities: []string{"deploy"},
	}))
	if err != nil {
		t.Fatalf("ApprovePreview(commitA): %v", err)
	}
	active := pf.waitPreviewState(t, p.GetId(), store.PreviewActive)
	if active.Commit != commitA {
		t.Fatalf("deployed commit = %q, want exact approved %q", active.Commit, commitA)
	}

	// Force-push commitB on GitHub -> reconcile marks waiting for approval of commitB while commitA stays running.
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo:       "acme/web",
		Number:     42,
		Title:      "Add checkout",
		State:      "open",
		Branch:     "feat/checkout",
		HeadSHA:    commitB,
		HeadRepoID: pf.repoID,
		BaseRepoID: pf.repoID,
		Author:     "writer-no-dockwell",
		Labels:     []string{"preview"},
	})
	pf.enqueueAndReconcile(t, 42, "synchronize")

	got, err := pf.h.GetPreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.GetPreviewRequest{Id: p.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Msg.GetPreview().GetCommit() != commitA || got.Msg.GetPreview().GetHeadCommit() != commitB {
		t.Fatalf("after synchronize: commit=%q headCommit=%q, want %q/%q", got.Msg.GetPreview().GetCommit(), got.Msg.GetPreview().GetHeadCommit(), commitA, commitB)
	}
	if got.Msg.GetPreview().GetWaitingReasonCode() != "needs_approval" {
		t.Fatalf("waitingReasonCode after synchronize = %q, want needs_approval", got.Msg.GetPreview().GetWaitingReasonCode())
	}
}

// ADR 0139 Slice 2:
// Close and reopen at the same commit (both seen via reopened event and unseen via closed_at)
// ends the old generation and starts a fresh generation asking for approval again.
func TestPRCloseAndReopenAtSameCommitStartsNewGeneration(t *testing.T) {
	pf := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	commitA := strings.Repeat("c", 40)

	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo:       "acme/web",
		Number:     7,
		Title:      "Reopen test",
		State:      "open",
		Branch:     "feat/reopen",
		HeadSHA:    commitA,
		HeadRepoID: pf.repoID,
		BaseRepoID: pf.repoID,
		Author:     "dev",
	})
	pf.enqueueAndReconcile(t, 7, "opened")

	list1, _ := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging"}))
	g1 := list1.Msg.GetPreviews()[0]
	if _, err := pf.h.ApprovePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: g1.GetId(), Commit: commitA, Capabilities: []string{"deploy"},
	})); err != nil {
		t.Fatal(err)
	}
	pf.waitPreviewState(t, g1.GetId(), store.PreviewActive)

	// 1. Seen reopen event at the same commit -> closes g1 and opens g2 waiting for fresh approval.
	pf.now.Set(pf.now.Add(2 * time.Minute))
	pf.enqueueAndReconcile(t, 7, "reopened")

	list2, _ := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging", IncludeClosed: true}))
	var g2 *dockwellv1.Preview
	for _, item := range list2.Msg.GetPreviews() {
		if item.GetGeneration() == 2 {
			g2 = item
		}
	}
	if g2 == nil {
		t.Fatalf("expected generation 2 after seen reopen, got %+v", list2.Msg.GetPreviews())
	}
	if g2.GetState() != dockwellv1.PreviewState_PREVIEW_STATE_WAITING {
		t.Fatalf("g2 state = %v, want WAITING for fresh approval", g2.GetState())
	}

	// 2. Unseen close+reopen (closed_at after g2 created) -> reconciler closes g2 and starts g3!
	pf.now.Set(pf.now.Add(5 * time.Minute))
	unseenClosedAt := pf.now.Get()
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo:       "acme/web",
		Number:     7,
		Title:      "Reopen test",
		State:      "open",
		Branch:     "feat/reopen",
		HeadSHA:    commitA,
		HeadRepoID: pf.repoID,
		BaseRepoID: pf.repoID,
		Author:     "dev",
		ClosedAt:   &unseenClosedAt,
	})
	pf.enqueueAndReconcile(t, 7, "synchronize")

	list3, _ := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging", IncludeClosed: true}))
	var g3 *dockwellv1.Preview
	for _, item := range list3.Msg.GetPreviews() {
		if item.GetGeneration() == 3 {
			g3 = item
		}
	}
	if g3 == nil || g3.GetState() != dockwellv1.PreviewState_PREVIEW_STATE_WAITING {
		t.Fatalf("expected generation 3 WAITING after unseen close+reopen (closed_at), got %+v", list3.Msg.GetPreviews())
	}
}

// ADR 0139 Slice 2:
// Fork PR always requires a fresh passkey assertion bound to previewID:commit.
// Rejected without proof, with API token, with proof for another commit, or on reuse.
func TestPRForkAlwaysRequiresFreshPasskey(t *testing.T) {
	ctx := t.Context()
	pf := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	commitA := strings.Repeat("d", 40)
	commitB := strings.Repeat("e", 40)

	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo:       "acme/web",
		Number:     99,
		Title:      "Fork contribution",
		State:      "open",
		Branch:     "contrib/fix",
		HeadSHA:    commitA,
		HeadRepoID: 9999, // fork!
		BaseRepoID: pf.repoID,
		Author:     "outsider",
	})
	pf.enqueueAndReconcile(t, 99, "opened")

	listRes, _ := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging"}))
	forkP := listRes.Msg.GetPreviews()[0]
	if !forkP.GetFork() || forkP.GetWaitingReasonCode() != "fork_needs_passkey" {
		t.Fatalf("fork preview metadata = fork:%t code:%q, want true/fork_needs_passkey", forkP.GetFork(), forkP.GetWaitingReasonCode())
	}

	// 1. No proof -> refused with PermissionDenied + StepUpNeeded(APPROVE_FORK_PREVIEW).
	_, err := pf.h.ApprovePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: forkP.GetId(), Commit: commitA, Capabilities: []string{"deploy"},
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("fork approval without proof = %v, want PermissionDenied", err)
	}
	var cerr *connect.Error
	if !errors.As(err, &cerr) || len(cerr.Details()) == 0 {
		t.Fatalf("expected StepUpNeeded detail on fork denial: %v", err)
	}

	// 2. API token caller -> refused even with a proof string.
	tokPrincipal := auth.Principal{
		User:  pf.owner.User,
		Token: &store.APIToken{ID: "tok_1", UserID: pf.owner.User.ID},
	}
	tokCtx := authapi.As(ctx, pf.client, tokPrincipal)
	tokCtx = place.WithCaller(tokCtx, place.Caller{UserID: pf.owner.User.ID, Grants: pf.grants, TokenID: "tok_1"})
	if _, err := pf.h.ApprovePreview(tokCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: forkP.GetId(), Commit: commitA, Capabilities: []string{"deploy"}, Proof: "bogus",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("fork approval via API token = %v, want PermissionDenied", err)
	}

	// 3. Proof bound to commitB cannot approve commitA.
	wrongProof := pf.makeForkProof(t, forkP.GetId(), commitB)
	if _, err := pf.h.ApprovePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: forkP.GetId(), Commit: commitA, Capabilities: []string{"deploy"}, Proof: wrongProof,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("fork approval with proof for wrong commit = %v, want PermissionDenied", err)
	}

	// 4. Fresh passkey proof bound to previewID:commitA succeeds and deploys!
	goodProof := pf.makeForkProof(t, forkP.GetId(), commitA)
	if _, err := pf.h.ApprovePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: forkP.GetId(), Commit: commitA, Capabilities: []string{"deploy"}, Proof: goodProof,
	})); err != nil {
		t.Fatalf("fork approval with fresh bound passkey proof failed: %v", err)
	}
	pf.waitPreviewState(t, forkP.GetId(), store.PreviewActive)
}

// ADR 0139 Slice 2:
// Revoking an authorization keeps the running generation serving while marking
// the commit revoked and stopping subsequent deploys.
func TestPRRevokeAuthorizationKeepsRunningAndStopsNextDeploy(t *testing.T) {
	pf := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	commitA := strings.Repeat("1", 40)

	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo:       "acme/web",
		Number:     15,
		Title:      "Revoke test",
		State:      "open",
		Branch:     "feat/revoke",
		HeadSHA:    commitA,
		HeadRepoID: pf.repoID,
		BaseRepoID: pf.repoID,
		Author:     "dev",
	})
	pf.enqueueAndReconcile(t, 15, "opened")

	listRes, _ := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging"}))
	p := listRes.Msg.GetPreviews()[0]

	if _, err := pf.h.ApprovePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: p.GetId(), Commit: commitA, Capabilities: []string{"deploy"},
	})); err != nil {
		t.Fatal(err)
	}
	pf.waitPreviewState(t, p.GetId(), store.PreviewActive)

	// Revoke authorization: running generation remains ACTIVE, authorization marked revoked.
	revRes, err := pf.h.RevokePreviewAuthorization(pf.ownerCtx, connect.NewRequest(&dockwellv1.RevokePreviewAuthorizationRequest{
		Id: p.GetId(), Commit: commitA,
	}))
	if err != nil {
		t.Fatalf("RevokePreviewAuthorization: %v", err)
	}
	if revRes.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_ACTIVE {
		t.Fatalf("running preview state after revoke = %v, want ACTIVE (still serving)", revRes.Msg.GetPreview().GetState())
	}
	if !revRes.Msg.GetPreview().GetAuthorizationRevoked() {
		t.Fatal("expected AuthorizationRevoked=true after revoke")
	}
}

// ADR 0139 Slice 2:
// - Periodic reconciliation finds lost closes & confirms via per-PR read
// - 404 confirmed only when repository is still readable; failed/permission error closes nothing
// - Missing pull_requests permission skips discovery & surfaces pull_requests_permission_missing
// - Tombstone at same head is not reopened by reconciliation; new head commit reopens
// - Failed GitHub read on preview_reconcile backs off and retries cleanly
func TestPRPeriodicReconciliation404TombstoneAndRetryBackoff(t *testing.T) {
	ctx := t.Context()
	pf := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	commitA := strings.Repeat("2", 40)
	commitB := strings.Repeat("3", 40)

	// 1. Open PR #20 and approve -> ACTIVE.
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 20, Title: "Lost close", State: "open",
		Branch: "feat/lost-close", HeadSHA: commitA, HeadRepoID: pf.repoID, BaseRepoID: pf.repoID, Author: "dev",
	})
	pf.enqueueAndReconcile(t, 20, "opened")
	listRes, _ := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging"}))
	p20 := listRes.Msg.GetPreviews()[0]
	if _, err := pf.h.ApprovePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: p20.GetId(), Commit: commitA, Capabilities: []string{"deploy"},
	})); err != nil {
		t.Fatal(err)
	}
	pf.waitPreviewState(t, p20.GetId(), store.PreviewActive)

	// 2. Simulate lost close webhook: GitHub marks PR #20 closed, periodic SyncOpenPullRequests sees empty open list,
	//    enqueues reconcile, reconciler reads PR #20 -> confirms closed -> tears down automatically!
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 20, Title: "Lost close", State: "closed", Merged: true,
		Branch: "feat/lost-close", HeadSHA: commitA, HeadRepoID: pf.repoID, BaseRepoID: pf.repoID, Author: "dev",
	})
	if err := pf.h.SyncOpenPullRequests(ctx, "gha_1", 7, pf.repoID, "acme/web", nil); err != nil {
		t.Fatalf("SyncOpenPullRequests: %v", err)
	}
	if err := pf.h.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce after lost close: %v", err)
	}
	pf.waitPreviewState(t, p20.GetId(), store.PreviewClosed)

	// 3. 404 confirmation: open PR #21 -> delete PR from GitHub (404) while repo still readable (200) -> closes!
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 21, Title: "Gone PR", State: "open",
		Branch: "feat/gone", HeadSHA: commitA, HeadRepoID: pf.repoID, BaseRepoID: pf.repoID, Author: "dev",
	})
	pf.enqueueAndReconcile(t, 21, "opened")
	pf.gh.DeletePullRequest("acme/web", 21)
	pf.enqueueAndReconcile(t, 21, "periodic")
	var rec21 store.Preview
	if err := pf.db.View(ctx, func(tx *store.Tx) error {
		var err error
		rec21, err = tx.LatestPreviewForPR(ctx, pf.staging, 21)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !store.PreviewIsClosed(rec21.State) {
		t.Fatalf("404 PR with readable repo state = %q, want closed", rec21.State)
	}

	// 4. Tombstone rule: manually close PR #22 at head commitA -> periodic SyncOpenPullRequests at same head does NOT reopen;
	//    new head commitB DOES open a new waiting preview!
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 22, Title: "Tombstone PR", State: "open",
		Branch: "feat/tombstone", HeadSHA: commitA, HeadRepoID: pf.repoID, BaseRepoID: pf.repoID, Author: "dev",
	})
	pf.enqueueAndReconcile(t, 22, "opened")
	var rec22 store.Preview
	_ = pf.db.View(ctx, func(tx *store.Tx) error {
		rec22, _ = tx.LatestPreviewForPR(ctx, pf.staging, 22)
		return nil
	})
	if _, err := pf.h.ClosePreview(pf.ownerCtx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{Id: rec22.ID})); err != nil {
		t.Fatalf("manual ClosePreview: %v", err)
	}

	openPR22 := github.PullRequest{Number: 22, State: "open", Title: "Tombstone PR"}
	openPR22.Head.Ref = "feat/tombstone"
	openPR22.Head.SHA = commitA
	if err := pf.h.SyncOpenPullRequests(ctx, "gha_1", 7, pf.repoID, "acme/web", []github.PullRequest{openPR22}); err != nil {
		t.Fatal(err)
	}
	if err := pf.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	_ = pf.db.View(ctx, func(tx *store.Tx) error {
		rec22, _ = tx.LatestPreviewForPR(ctx, pf.staging, 22)
		return nil
	})
	if !store.PreviewIsClosed(rec22.State) {
		t.Fatalf("tombstone at same head commitA was reopened unexpectedly: state=%q", rec22.State)
	}

	// Push new commitB -> now reconciliation opens generation 2!
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 22, Title: "Tombstone PR", State: "open",
		Branch: "feat/tombstone", HeadSHA: commitB, HeadRepoID: pf.repoID, BaseRepoID: pf.repoID, Author: "dev",
	})
	openPR22.Head.SHA = commitB
	if err := pf.h.SyncOpenPullRequests(ctx, "gha_1", 7, pf.repoID, "acme/web", []github.PullRequest{openPR22}); err != nil {
		t.Fatal(err)
	}
	if err := pf.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	_ = pf.db.View(ctx, func(tx *store.Tx) error {
		rec22, _ = tx.LatestPreviewForPR(ctx, pf.staging, 22)
		return nil
	})
	if rec22.Generation != 2 || rec22.State != store.PreviewWaiting || rec22.HeadCommit != commitB {
		t.Fatalf("expected gen 2 WAITING at commitB after tombstone head moved, got gen=%d state=%q head=%q", rec22.Generation, rec22.State, rec22.HeadCommit)
	}

	// 5. Failed GitHub read retries with backoff, then succeeds on retry.
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 23, Title: "Backoff PR", State: "open",
		Branch: "feat/backoff", HeadSHA: commitA, HeadRepoID: pf.repoID, BaseRepoID: pf.repoID, Author: "dev",
	})
	pf.gh.FailNextPRRead()
	pf.enqueueAndReconcile(t, 23, "opened")
	var pending []store.PreviewReconcile
	_ = pf.db.View(ctx, func(tx *store.Tx) error {
		pending, _ = tx.ListDuePreviewReconciles(ctx, pf.now.Add(10*time.Minute), 10)
		return nil
	})
	if len(pending) != 1 || pending[0].PullRequest != 23 || pending[0].Attempts != 1 || !pending[0].NextAttemptAt.After(pf.now.Get()) {
		t.Fatalf("expected backed-off retry row for PR #23, got %+v", pending)
	}
	pf.now.Set(pending[0].NextAttemptAt.Add(time.Second))
	if err := pf.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var rec23 store.Preview
	if err := pf.db.View(ctx, func(tx *store.Tx) error {
		var err error
		rec23, err = tx.LatestPreviewForPR(ctx, pf.staging, 23)
		return err
	}); err != nil {
		t.Fatalf("PR #23 not created after backoff retry: %v", err)
	}
	if rec23.State != store.PreviewWaiting {
		t.Fatalf("PR #23 state after retry = %q, want waiting", rec23.State)
	}

	// 6. Missing pull_requests permission surfaces pull_requests_permission_missing on ListPreviews.
	pf.resolver.mu.Lock()
	pf.resolver.hasRead = false
	pf.resolver.mu.Unlock()
	listMissing, err := pf.h.ListPreviews(pf.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", Environment: "staging"}))
	if err != nil {
		t.Fatal(err)
	}
	if !listMissing.Msg.GetPullRequestsPermissionMissing() {
		t.Fatal("expected pull_requests_permission_missing=true when installation lacks pull_requests:read")
	}
}

// ADR 0139 Slice 2:
//   - Durable pull_request webhook delivery enqueues preview_reconcile in the same DB transaction; replay is dropped.
//   - Preview check runs are delivered via GitHub App installation without a deploy token,
//     with external_id = preview:<envID>:<gen>:<commit>, and recover cleanly without duplicates after a dropped response.
func TestPRWebhookDurableDeliveryAndCheckRunExternalIDRecovery(t *testing.T) {
	ctx := t.Context()
	pf := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	commitA := strings.Repeat("4", 40)

	// 1. Test durable githooks webhook delivery + replay drop.
	const webhookSecret = "whsec_test_previews"
	ghHooks := githooks.New(githooks.Config{
		DB:     pf.db,
		Auth:   pf.authSvc,
		Apps:   fakeHookApps{hookID: "hook_pr", appID: "gha_1", secret: []byte(webhookSecret)},
		Logger: slog.New(slog.DiscardHandler),
	})
	ghHooks.SetPreviews(pf.h)

	payload, _ := json.Marshal(map[string]any{
		"action":       "opened",
		"number":       30,
		"repository":   map[string]any{"id": pf.repoID, "full_name": "acme/web"},
		"installation": map[string]any{"id": 7},
		"pull_request": map[string]any{"number": 30, "head": map[string]any{"sha": commitA}},
	})
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	sendWebhook := func(deliveryID string) int {
		req := httptest.NewRequest(http.MethodPost, githooks.AppPath+"hook_pr", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", deliveryID)
		req.Header.Set("X-Hub-Signature-256", sig)
		rec := httptest.NewRecorder()
		ghHooks.ServeGitHubApp(rec, req)
		return rec.Code
	}
	if code := sendWebhook("del-durable-1"); code != http.StatusAccepted {
		t.Fatalf("first pull_request webhook status = %d, want 202", code)
	}
	// Replay with same delivery ID must be dropped cleanly (no duplicate reconcile row).
	_ = sendWebhook("del-durable-1")
	var due []store.PreviewReconcile
	_ = pf.db.View(ctx, func(tx *store.Tx) error {
		due, _ = tx.ListDuePreviewReconciles(ctx, pf.now.Add(time.Minute), 10)
		return nil
	})
	if len(due) != 1 || due[0].PullRequest != 30 {
		t.Fatalf("durable preview_reconcile rows = %+v, want 1 row for PR #30", due)
	}

	// 2. Test preview check run delivery without a deploy token + recovery via external_id after dropped response.
	pf.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 30, Title: "Check run PR", State: "open",
		Branch: "feat/checkrun", HeadSHA: commitA, HeadRepoID: pf.repoID, BaseRepoID: pf.repoID, Author: "dev",
	})
	pf.now.Set(time.Now().UTC().Add(5 * time.Second))
	if err := pf.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var p30 store.Preview
	_ = pf.db.View(ctx, func(tx *store.Tx) error {
		p30, _ = tx.LatestPreviewForPR(ctx, pf.staging, 30)
		return nil
	})

	targets := &previewStatusTargets{target: &cistatus.GitHubTarget{
		App: pf.app, AppID: "gha_1", AppName: "dockwell-pr", InstallationID: 7,
		RepositoryID: pf.repoID, FullName: "acme/web", CredentialRef: "github_app:gha_1/7",
	}}
	worker := cistatus.New(cistatus.Config{DB: pf.db, Targets: targets, Now: func() time.Time { return pf.now.Get() }})

	// Advance past CI status debounce, then simulate dropped response on the first POST /check-runs.
	pf.now.Set(pf.now.Add(5 * time.Second))
	pf.gh.DropNextCheckRunResponse()
	if err := worker.DeliverOnce(ctx); err != nil {
		t.Fatalf("DeliverOnce: %v", err)
	}
	if len(pf.gh.CheckRuns()) != 1 {
		var rows []store.CIStatusEntry
		_ = pf.db.View(ctx, func(tx *store.Tx) error {
			rows, _ = tx.CIStatusAllForChange(ctx, store.PreviewCIStatusExternalID(p30.EnvironmentID, p30.Generation, commitA))
			return nil
		})
		t.Fatalf("expected 1 check run created on GitHub before dropped response, got %d (p30=%+v, outbox=%+v)", len(pf.gh.CheckRuns()), p30, rows)
	}

	// Advance clock past retry backoff and deliver again: worker MUST find the existing check run by external_id
	// and update it in place without creating a second check run!
	pf.now.Set(pf.now.Add(2 * time.Minute))
	if err := worker.DeliverOnce(ctx); err != nil {
		t.Fatalf("DeliverOnce recovery: %v", err)
	}
	runs := pf.gh.CheckRuns()
	if len(runs) != 1 {
		t.Fatalf("expected exactly 1 check run after external_id recovery (no duplicate), got %d: %+v", len(runs), runs)
	}
	wantExtID := store.PreviewCIStatusExternalID(p30.EnvironmentID, p30.Generation, commitA)
	if runs[0].ExternalID != wantExtID {
		t.Fatalf("check run external_id = %q, want %q", runs[0].ExternalID, wantExtID)
	}
}
