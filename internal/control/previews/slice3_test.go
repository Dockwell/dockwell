// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/github"
	"github.com/dockwell/dockwell/internal/control/github/ghtest"
	"github.com/dockwell/dockwell/internal/control/gitproviders"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/route/routehash"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type fakeGHUserAuth struct {
	app *gitproviders.GitHubUserAuthApp
}

func (f *fakeGHUserAuth) ResolveGitHubUserAuth(context.Context) (*gitproviders.GitHubUserAuthApp, error) {
	return f.app, nil
}

type slice3Fixture struct {
	h         *Handler
	eng       *revision.Engine
	db        *store.DB
	agents    capFakeAgents
	gh        *ghtest.Server
	ghSrv     *httptest.Server
	ghTarget  *gitproviders.PreviewRepoTarget
	projID    string
	stagingID string
	nowMu     sync.Mutex
	now       time.Time
	ownerCtx  context.Context
	devCtx    context.Context
	viewerCtx context.Context
}

func (f *slice3Fixture) currentTime() time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	return f.now
}

func (f *slice3Fixture) advance(d time.Duration) {
	f.nowMu.Lock()
	f.now = f.now.Add(d)
	f.nowMu.Unlock()
}

func newSlice3Fixture(t *testing.T) *slice3Fixture {
	t.Helper()
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	if _, err := revision.Setup(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	engDocker := dockertest.New(t)
	engDocker.Registry["nginx:1.27"] = dockertest.Image{Config: docker.Config{Cmd: []string{"nginx"}}}
	client := engDocker.Client()
	kept := &volume.Kept{}
	containers := container.Driver{Runtime: &container.Docker{Client: client, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1, Deleted: kept}}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateServer(ctx, store.Server{ID: "srv_1", Name: "srv-1", CreatedAt: now, CertSerial: "s1", CertNotAfter: now.Add(time.Hour)}); err != nil {
			return err
		}
		if err := tx.CreateUser(ctx, store.User{ID: "usr_owner", Email: "owner@example.com", Name: "Owner", Role: store.RoleOwner, WebAuthnHandle: []byte("o"), CreatedAt: now}); err != nil {
			return err
		}
		if err := tx.CreateUser(ctx, store.User{ID: "usr_dev", Email: "dev@example.com", Name: "Dev", Role: store.RoleDeveloper, WebAuthnHandle: []byte("d"), CreatedAt: now}); err != nil {
			return err
		}
		return tx.CreateUser(ctx, store.User{ID: "usr_viewer", Email: "viewer@example.com", Name: "Viewer", Role: store.RoleViewer, WebAuthnHandle: []byte("v"), CreatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(
		&container.Driver{}, &service.Driver{}, &volume.Driver{}, &network.Driver{},
		&route.Driver{Hash: routehash.Hash}, variable.Type{}, variable.SecretType{}, dnsprovider.Type{}, certificate.Type{},
	)
	keeper := secretstest.Keeper(db, kinds.With(scope.Types()...))
	agents := capFakeAgents{
		"srv_1": onServerAgent{
			Agent: resource.Local{
				Server: "srv_1", Values: keeper,
				Drivers: resource.NewRegistry(
					&containers, &service.Driver{Containers: containers},
					&volume.Driver{Runtime: &volume.Docker{Client: client, Kept: kept}},
					&network.Driver{Client: client}, &route.Driver{Ingress: &capNoopIngress{}},
				),
			},
			kinds: kinds,
		},
	}
	eng := revision.New(db, kinds, agents, keeper, slog.New(slog.DiscardHandler))
	eng.SetPreviewStorage(func(string) bool { return true })
	ch := changes.New(eng, nil, db, slog.New(slog.DiscardHandler))
	h := New(ch, eng, db, slog.New(slog.DiscardHandler))
	eng.SetOnSourceProtected(h.HandleSourceProtected)
	fx := &slice3Fixture{h: h, eng: eng, db: db, agents: agents, now: now}
	h.Now = fx.currentTime
	h.SetPanelURL(func() string { return "https://panel.example.com" })

	gh, err := ghtest.New()
	if err != nil {
		t.Fatal(err)
	}
	gh.SetRepos([]ghtest.Repository{{FullName: "acme/web", Path: "web.git", Private: true, DefaultBranch: "main"}})
	ghSrv := httptest.NewServer(gh)
	t.Cleanup(ghSrv.Close)
	gh.SeedCode("code-s3", "dockwell-s3")
	conv, err := github.Convert(ctx, ghSrv.Client(), ghSrv.URL, "code-s3")
	if err != nil {
		t.Fatal(err)
	}
	key, err := github.ParseKey([]byte(conv.PEM))
	if err != nil {
		t.Fatal(err)
	}
	const repoID int64 = 100
	target := &gitproviders.PreviewRepoTarget{
		App:            &github.App{ID: conv.ID, Slug: conv.Slug, Key: key, Base: ghSrv.URL, Client: ghSrv.Client()},
		AppID:          "gha_1",
		InstallationID: 7,
		RepositoryID:   repoID,
		FullName:       "acme/web",
		WebURL:         ghSrv.URL + "/acme/web",
		Permissions:    map[string]string{"contents": "read", "metadata": "read", "checks": "write", "pull_requests": "write"},
	}
	h.SetGitHub(&capFakeGH{target: target})
	h.SetGitHubUserAuth(&fakeGHUserAuth{app: &gitproviders.GitHubUserAuthApp{
		AppResourceID: "gha_1",
		Slug:          "dockwell-s3",
		ClientID:      conv.ClientID,
		ClientSecret:  conv.ClientSecret,
		WebBase:       ghSrv.URL,
		APIBase:       ghSrv.URL,
		SettingsURL:   ghSrv.URL + "/settings/apps/dockwell-s3",
		CallbackURL:   "https://panel.example.com/profile/github/linked",
		Client:        ghSrv.Client(),
	}})
	fx.gh, fx.ghSrv, fx.ghTarget = gh, ghSrv, target

	var orgID string
	_ = db.View(ctx, func(tx *store.Tx) error { o, _ := tx.Organization(ctx); orgID = o.ID; return nil })
	p1, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Setup", Actor: "owner",
		Edits: []revision.Edit{
			{Ref: resource.Ref{Kind: scope.ProjectKind, Scope: orgID, Name: "shop"}, Spec: &resourcev1.Project{}},
			{Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cf"}, Spec: &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: "t", EveryProject: true}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, p1.Change); err != nil {
		t.Fatal(err)
	}
	_ = db.View(ctx, func(tx *store.Tx) error {
		tr, _ := scope.Load(ctx, tx)
		p, _ := tr.Project("shop")
		fx.projID = p.ID
		return nil
	})
	p2, _ := eng.Propose(ctx, revision.Proposal{
		Summary: "Add staging", Actor: "owner",
		Edits: []revision.Edit{{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: fx.projID, Name: "staging"}, Spec: &resourcev1.Environment{}}},
	})
	_ = eng.Apply(ctx, p2.Change)
	_ = db.View(ctx, func(tx *store.Tx) error {
		tr, _ := scope.Load(ctx, tx)
		_, s, _ := tr.Resolve("shop", "staging")
		fx.stagingID = s.ID
		return nil
	})
	p3, _ := eng.Propose(ctx, revision.Proposal{
		Summary: "Add web + secret", Actor: "owner",
		Edits: []revision.Edit{
			{Ref: resource.Ref{Kind: variable.SecretKind, Scope: fx.stagingID, Name: "API_KEY"}, Spec: &resourcev1.Secret{Value: "secret-val"}},
			{Ref: resource.Ref{Kind: service.Kind, Scope: fx.stagingID, Name: "web"}, Spec: &resourcev1.Service{
				Runs:    &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}},
				Secrets: map[string]string{"API_KEY": "API_KEY"},
			}, Servers: []string{"srv_1"}},
		},
	})
	_ = eng.Apply(ctx, p3.Change)

	makeCtx := func(uid, email, name, role string) context.Context {
		var grants []store.Grant
		_ = db.View(ctx, func(tx *store.Tx) error { grants, _ = tx.Grants(ctx, uid); return nil })
		c := authapi.As(ctx, auth.Client{}, auth.Principal{
			User:    store.User{ID: uid, Email: email, Name: name, Role: role},
			Session: store.Session{ID: "ses_" + uid, UserID: uid},
		})
		return place.WithCaller(c, place.Caller{UserID: uid, Grants: grants})
	}
	fx.ownerCtx = makeCtx("usr_owner", "owner@example.com", "Owner", store.RoleOwner)
	fx.devCtx = makeCtx("usr_dev", "dev@example.com", "Dev", store.RoleDeveloper)
	fx.viewerCtx = makeCtx("usr_viewer", "viewer@example.com", "Viewer", store.RoleViewer)

	polRes, err := h.PlanPreviewPolicy(fx.ownerCtx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id: "staging", Project: "shop", Enabled: true, Server: "srv_1", Zone: "preview.example.com",
		DnsProvider: "cf", MaxPreviews: 5, TtlDays: 7, Repository: "acme/web", Selection: resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	polRec, _ := eng.Change(fx.ownerCtx, polRes.Msg.GetChange().GetId())
	if err := eng.Apply(fx.ownerCtx, polRes.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	_ = db.Update(fx.ownerCtx, func(tx *store.Tx) error {
		return revision.ConfirmKeys(fx.ownerCtx, tx, polRec.Plan.KeyPairs())
	})
	return fx
}

func TestLinkUnlinkGitHubAccountAndConflicts(t *testing.T) {
	ctx := t.Context()
	fx := newSlice3Fixture(t)

	// Token callers cannot link a GitHub account (must be user's browser session).
	tokCtx := authapi.As(ctx, auth.Client{}, auth.Principal{
		User:  store.User{ID: "usr_dev", Email: "dev@example.com", Role: store.RoleDeveloper},
		Token: &store.APIToken{ID: "tok_1", UserID: "usr_dev"},
	})
	if _, err := fx.h.LinkGitHubAccount(tokCtx, connect.NewRequest(&dockwellv1.LinkGitHubAccountRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("token LinkGitHubAccount = %v, want PermissionDenied", err)
	}

	// Start linking as usr_dev.
	startRes, err := fx.h.LinkGitHubAccount(fx.devCtx, connect.NewRequest(&dockwellv1.LinkGitHubAccountRequest{}))
	if err != nil {
		t.Fatalf("start link: %v", err)
	}
	authURL := startRes.Msg.GetAuthorizeUrl()
	if !strings.Contains(authURL, "/login/oauth/authorize") || !strings.Contains(authURL, "state=") {
		t.Fatalf("unexpected authorize_url: %s", authURL)
	}
	// Extract state and seed OAuth code on ghtest for numeric GitHub ID 7777.
	_, afterState, _ := strings.Cut(authURL, "state=")
	state, _, _ := strings.Cut(afterState, "&")
	fx.gh.SeedOAuthCode("oauth-code-1", ghtest.OAuthUser{ID: 7777, Login: "alice-gh"})

	// Another user's session cannot redeem usr_dev's state!
	if _, err := fx.h.LinkGitHubAccount(fx.ownerCtx, connect.NewRequest(&dockwellv1.LinkGitHubAccountRequest{
		Code: "oauth-code-1", State: state,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-session redeem = %v, want PermissionDenied", err)
	}

	// usr_dev redeems state and proves numeric ID 7777.
	finRes, err := fx.h.LinkGitHubAccount(fx.devCtx, connect.NewRequest(&dockwellv1.LinkGitHubAccountRequest{
		Code: "oauth-code-1", State: state,
	}))
	if err != nil {
		t.Fatalf("finish link: %v", err)
	}
	if finRes.Msg.GetIdentity().GetGithubUserId() != 7777 || finRes.Msg.GetIdentity().GetGithubLogin() != "alice-gh" {
		t.Fatalf("identity = %+v", finRes.Msg.GetIdentity())
	}

	// Second user trying to link the SAME numeric GitHub user ID 7777 is refused.
	start2, _ := fx.h.LinkGitHubAccount(fx.ownerCtx, connect.NewRequest(&dockwellv1.LinkGitHubAccountRequest{}))
	_, s2, _ := strings.Cut(start2.Msg.GetAuthorizeUrl(), "state=")
	s2, _, _ = strings.Cut(s2, "&")
	fx.gh.SeedOAuthCode("oauth-code-2", ghtest.OAuthUser{ID: 7777, Login: "alice-gh"})
	if _, err := fx.h.LinkGitHubAccount(fx.ownerCtx, connect.NewRequest(&dockwellv1.LinkGitHubAccountRequest{
		Code: "oauth-code-2", State: s2,
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate github_user_id = %v, want AlreadyExists", err)
	}

	// Viewer cannot unlink usr_dev; owner (install admin) CAN unlink usr_dev.
	if _, err := fx.h.UnlinkGitHubAccount(fx.viewerCtx, connect.NewRequest(&dockwellv1.UnlinkGitHubAccountRequest{UserId: "usr_dev"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer unlinking dev = %v, want PermissionDenied", err)
	}
	if _, err := fx.h.UnlinkGitHubAccount(fx.ownerCtx, connect.NewRequest(&dockwellv1.UnlinkGitHubAccountRequest{UserId: "usr_dev"})); err != nil {
		t.Fatalf("owner unlinking dev: %v", err)
	}
	acct, err := fx.h.GetGitHubAccount(fx.devCtx, connect.NewRequest(&dockwellv1.GetGitHubAccountRequest{}))
	if err != nil || acct.Msg.GetIdentity() != nil {
		t.Fatalf("expected unlinked account, got %+v, err=%v", acct.Msg, err)
	}
}

func TestAuthorAuthorizationSecurityContractAndPRComment(t *testing.T) {
	ctx := t.Context()
	fx := newSlice3Fixture(t)

	// Link usr_dev -> numeric GitHub ID 7777, usr_viewer -> numeric GitHub ID 8888.
	if err := fx.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.SetGitHubIdentity(ctx, store.GitHubIdentity{UserID: "usr_dev", GitHubUserID: 7777, GitHubLogin: "dev-gh", LinkedAt: fx.now, UpdatedAt: fx.now}); err != nil {
			return err
		}
		return tx.SetGitHubIdentity(ctx, store.GitHubIdentity{UserID: "usr_viewer", GitHubUserID: 8888, GitHubLogin: "viewer-gh", LinkedAt: fx.now, UpdatedAt: fx.now})
	}); err != nil {
		t.Fatal(err)
	}

	commitA := strings.Repeat("a", 40)
	commitB := strings.Repeat("b", 40)
	commitC := strings.Repeat("c", 40)
	commitD := strings.Repeat("d", 40)

	// Case 1: Polling ("periodic") for linked dev NEVER auto-authorizes -> waits for approval.
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 10, Title: "Polled PR", State: "open", Branch: "feat/poll",
		HeadSHA: commitA, BaseRepoID: 100, HeadRepoID: 100, Author: "dev-gh", AuthorID: 7777,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 10,
			Why: "periodic", NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var p10 store.Preview
	_ = fx.db.View(ctx, func(tx *store.Tx) error { p10, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 10); return nil })
	if p10.State != store.PreviewWaiting {
		t.Fatalf("polled PR state = %q, want waiting", p10.State)
	}

	// Case 2: Fork PR by linked dev on signed "opened" NEVER auto-authorizes -> waits for passkey.
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 11, Title: "Fork PR", State: "open", Branch: "feat/fork",
		HeadSHA: commitB, BaseRepoID: 100, HeadRepoID: 999, Author: "dev-gh", AuthorID: 7777,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 11,
			Why: "opened", SenderID: 7777, SenderLogin: "dev-gh", SenderCommit: commitB,
			NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var p11 store.Preview
	_ = fx.db.View(ctx, func(tx *store.Tx) error { p11, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 11); return nil })
	if p11.State != store.PreviewWaiting || p11.WaitingReasonCode != revision.PreviewReasonForkNeedsPasskey {
		t.Fatalf("fork PR state = %q (%s), want waiting/fork_needs_passkey", p11.State, p11.WaitingReasonCode)
	}

	// Case 3: Linked VIEWER (cannot deploy) on same-repo signed "opened" NEVER auto-authorizes.
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 12, Title: "Viewer PR", State: "open", Branch: "feat/viewer",
		HeadSHA: commitC, BaseRepoID: 100, HeadRepoID: 100, Author: "viewer-gh", AuthorID: 8888,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 12,
			Why: "opened", SenderID: 8888, SenderLogin: "viewer-gh", SenderCommit: commitC,
			NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var p12 store.Preview
	_ = fx.db.View(ctx, func(tx *store.Tx) error { p12, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 12); return nil })
	if p12.State != store.PreviewWaiting {
		t.Fatalf("viewer PR state = %q, want waiting", p12.State)
	}

	// Case 4: Linked DEV (may deploy in staging) on same-repo signed "opened" auto-authorizes AND posts one PR comment!
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 13, Title: "Dev PR", State: "open", Branch: "feat/dev",
		HeadSHA: commitD, BaseRepoID: 100, HeadRepoID: 100, Author: "dev-gh", AuthorID: 7777,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 13,
			Why: "opened", SenderID: 7777, SenderLogin: "dev-gh", SenderCommit: commitD,
			NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// Wait briefly for Start's background deploy to finish.
	var p13 store.Preview
	for range 40 {
		_ = fx.db.View(ctx, func(tx *store.Tx) error { p13, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 13); return nil })
		p13 = fx.h.syncState(ctx, p13)
		if p13.State == store.PreviewActive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if p13.State != store.PreviewActive {
		t.Fatalf("linked dev same-repo PR state = %q (waiting=%q), want active", p13.State, p13.WaitingReason)
	}

	// Verify exactly ONE PR comment was created for PR #13 and edited in place (not duplicated!).
	commentsFor13 := func() []ghtest.IssueComment {
		var out []ghtest.IssueComment
		for _, c := range fx.gh.Comments() {
			if c.Number == 13 {
				out = append(out, c)
			}
		}
		return out
	}
	// The deploy publishes Active to the store before the GitHub request
	// completes. Observe both effects, still rejecting duplicate comments.
	c1 := commentsFor13()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && (len(c1) == 0 || len(c1) == 1 && !strings.Contains(c1[0].Body, "Active")); {
		time.Sleep(25 * time.Millisecond)
		c1 = commentsFor13()
	}
	if len(c1) != 1 || !strings.Contains(c1[0].Body, "Active") {
		t.Fatalf("PR #13 comments = %+v, want 1 Active comment", c1)
	}
	// L5: public PR comment omits panel URL, project ID, and environment names, and includes expiry.
	if strings.Contains(c1[0].Body, "panel.example.com") || strings.Contains(c1[0].Body, fx.projID) || strings.Contains(c1[0].Body, fx.stagingID) || strings.Contains(c1[0].Body, "staging") {
		t.Fatalf("L5: PR comment leaked internal panel/project/env info: %s", c1[0].Body)
	}
	if !strings.Contains(c1[0].Body, "Expires on merge, close, or ") {
		t.Fatalf("L5: PR comment missing expiry: %s", c1[0].Body)
	}
	origCommentID := c1[0].ID

	// M2: a linked author's push to a LIVE deploy-only generation auto-deploys!
	commitE := strings.Repeat("e", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 13, Title: "Dev PR", State: "open", Branch: "feat/dev",
		HeadSHA: commitE, BaseRepoID: 100, HeadRepoID: 100, Author: "dev-gh", AuthorID: 7777,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 13,
			Why: "synchronize", SenderID: 7777, SenderLogin: "dev-gh", SenderCommit: commitE,
			NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for range 40 {
		_ = fx.db.View(ctx, func(tx *store.Tx) error { p13, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 13); return nil })
		p13 = fx.h.syncState(ctx, p13)
		if p13.State == store.PreviewActive && p13.Commit == commitE {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if p13.State != store.PreviewActive || p13.Commit != commitE {
		t.Fatalf("M2: linked dev push to deploy-only gen = state:%q commit:%q, want active/%s", p13.State, p13.Commit, commitE)
	}

	// Clear stored comment_id on DB to simulate lost comment_id, then re-sync:
	// Dockwell MUST find it by hidden marker and edit it in place instead of posting a 2nd comment!
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpdatePreviewComment(ctx, p13.ID, 0, "")
	})
	p13.CommentID = 0
	p13.CommentURL = ""
	fx.h.syncPreviewComment(ctx, p13)
	c2 := commentsFor13()
	if len(c2) != 1 || c2[0].ID != origCommentID {
		t.Fatalf("after lost comment_id, PR #13 comments = %+v, want single edited comment %d", c2, origCommentID)
	}
}

func TestSlotLeakRecoveryReleasesStaleDeployingPreview(t *testing.T) {
	ctx := t.Context()
	fx := newSlice3Fixture(t)
	fx.h.SlotGrace = time.Minute

	reservedAt := fx.now.Add(-5 * time.Minute)
	leaked := store.Preview{
		ID:                  id.New(id.Preview),
		ProjectID:           fx.projID,
		SourceEnvironmentID: fx.stagingID,
		EnvironmentID:       id.New(id.Environment),
		EnvironmentName:     "pr-99",
		BaseRepositoryID:    100,
		HeadRepositoryID:    100,
		PullRequest:         99,
		Branch:              "feat/leaked",
		Commit:              strings.Repeat("e", 40),
		HeadCommit:          strings.Repeat("e", 40),
		Generation:          1,
		State:               store.PreviewDeploying,
		Capabilities:        "deploy",
		ChangeID:            "", // crashed before ChangeID was written
		SlotReservedAt:      &reservedAt,
		CreatedAt:           reservedAt,
	}
	if err := fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.CreatePreview(ctx, leaked)
	}); err != nil {
		t.Fatal(err)
	}

	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var got store.Preview
	_ = fx.db.View(ctx, func(tx *store.Tx) error {
		var err error
		got, err = tx.GetPreview(ctx, leaked.ID)
		return err
	})
	if got.State != store.PreviewWaiting || got.Commit != "" || got.SlotReservedAt != nil {
		t.Fatalf("stale leaked slot = state:%q commit:%q reservedAt:%v, want waiting with cleared slot", got.State, got.Commit, got.SlotReservedAt)
	}
}

func TestSharePreviewValueAndApproveSharedValues(t *testing.T) {
	ctx := t.Context()
	fx := newSlice3Fixture(t)

	shareRes, err := fx.h.SharePreviewValue(fx.ownerCtx, connect.NewRequest(&dockwellv1.SharePreviewValueRequest{
		Id: "staging", Project: "shop", Kind: dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_SECRET, Name: "API_KEY", Shared: true,
	}))
	if err != nil {
		t.Fatalf("SharePreviewValue: %v", err)
	}
	if err := fx.eng.Apply(fx.ownerCtx, shareRes.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	listRes, err := fx.h.ListPreviewSharedValues(fx.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewSharedValuesRequest{
		Project: "shop", Environment: "staging",
	}))
	if err != nil || len(listRes.Msg.GetValues()) != 1 || listRes.Msg.GetValues()[0].GetName() != "API_KEY" {
		t.Fatalf("ListPreviewSharedValues = %+v, err=%v", listRes.Msg, err)
	}

	commit := strings.Repeat("1", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 77, Title: "Shared PR", State: "open", Branch: "feat/shared",
		HeadSHA: commit, BaseRepoID: 100, HeadRepoID: 100, Author: "ext", AuthorID: 555,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 77,
			Why: "opened", NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var pr77 store.Preview
	_ = fx.db.View(ctx, func(tx *store.Tx) error { pr77, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 77); return nil })

	// Approve with ["deploy", "shared-values"] via public ApprovePreview RPC.
	if _, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: pr77.ID, Commit: commit, Capabilities: []string{"deploy", "shared-values"},
	})); err != nil {
		t.Fatalf("ApprovePreview shared-values: %v", err)
	}
	for range 40 {
		_ = fx.db.View(ctx, func(tx *store.Tx) error { pr77, _ = tx.GetPreview(ctx, pr77.ID); return nil })
		pr77 = fx.h.syncState(ctx, pr77)
		if pr77.State == store.PreviewActive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pr77.State != store.PreviewActive {
		t.Fatalf("pr77 state = %q, want active", pr77.State)
	}
	_ = fx.db.View(ctx, func(tx *store.Tx) error {
		if _, err := tx.GetResource(ctx, string(variable.SecretKind), pr77.EnvironmentID, "API_KEY"); err != nil {
			t.Fatalf("approved shared-values preview missing API_KEY: %v", err)
		}
		return nil
	})

	// Commit B approved without shared-values after commit A with shared-values
	// starts a new generation with fresh storage and NONE of A's shared values.
	commitB := strings.Repeat("2", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 77, Title: "Shared PR", State: "open", Branch: "feat/shared",
		HeadSHA: commitB, BaseRepoID: 100, HeadRepoID: 100, Author: "ext", AuthorID: 555,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 77,
			Why: "synchronize", NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	resB, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: pr77.ID, Commit: commitB, Capabilities: []string{"deploy"},
	}))
	if err != nil {
		t.Fatalf("ApprovePreview commitB without shared-values: %v", err)
	}
	gen2ID := resB.Msg.GetPreview().GetId()
	if gen2ID == pr77.ID || resB.Msg.GetPreview().GetGeneration() != 2 {
		t.Fatalf("downgrade returned id=%q gen=%d, want new gen=2", gen2ID, resB.Msg.GetPreview().GetGeneration())
	}
	var gen2 store.Preview
	for range 40 {
		_ = fx.db.View(ctx, func(tx *store.Tx) error { gen2, _ = tx.GetPreview(ctx, gen2ID); return nil })
		gen2 = fx.h.syncState(ctx, gen2)
		if gen2.State == store.PreviewActive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if gen2.State != store.PreviewActive {
		t.Fatalf("gen2 state = %q, want active", gen2.State)
	}
	_ = fx.db.View(ctx, func(tx *store.Tx) error {
		if _, err := tx.GetResource(ctx, string(variable.SecretKind), gen2.EnvironmentID, "API_KEY"); err == nil {
			t.Fatal("gen2 without shared-values unexpectedly inherited API_KEY from gen1")
		}
		return nil
	})

	// L6: viewer cannot read ListPreviewSharedValues and gets SharedValueCount=0 on ListPreviews.
	if _, err := fx.h.ListPreviewSharedValues(fx.viewerCtx, connect.NewRequest(&dockwellv1.ListPreviewSharedValuesRequest{
		Project: "shop",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("L6: viewer ListPreviewSharedValues = %v, want PermissionDenied", err)
	}
	vList, err := fx.h.ListPreviews(fx.viewerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop"}))
	if err != nil {
		t.Fatalf("viewer ListPreviews: %v", err)
	}
	if vList.Msg.GetSharedValueCount() != 0 {
		t.Fatalf("L6: viewer ListPreviews.SharedValueCount = %d, want 0", vList.Msg.GetSharedValueCount())
	}
	oList, err := fx.h.ListPreviews(fx.ownerCtx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop"}))
	if err != nil || oList.Msg.GetSharedValueCount() != 1 {
		t.Fatalf("owner ListPreviews.SharedValueCount = %d (err=%v), want 1", oList.Msg.GetSharedValueCount(), err)
	}
}

// M2: a linked author's push to a live shared-values generation MUST wait for
// approval rather than auto-deploying with shared-values carried forward.
func TestLinkedAuthorPushToSharedValuesGenerationWaits(t *testing.T) {
	ctx := t.Context()
	fx := newSlice3Fixture(t)

	if err := fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.SetGitHubIdentity(ctx, store.GitHubIdentity{UserID: "usr_dev", GitHubUserID: 7777, GitHubLogin: "dev-gh", LinkedAt: fx.now, UpdatedAt: fx.now})
	}); err != nil {
		t.Fatal(err)
	}
	shareRes, err := fx.h.SharePreviewValue(fx.ownerCtx, connect.NewRequest(&dockwellv1.SharePreviewValueRequest{
		Id: "staging", Project: "shop", Kind: dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_SECRET, Name: "API_KEY", Shared: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(fx.ownerCtx, shareRes.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}

	commitA := strings.Repeat("3", 40)
	commitB := strings.Repeat("4", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 88, Title: "Shared push", State: "open", Branch: "feat/shared-push",
		HeadSHA: commitA, BaseRepoID: 100, HeadRepoID: 100, Author: "dev-gh", AuthorID: 7777,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 88,
			Why: "periodic", NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var p88 store.Preview
	_ = fx.db.View(ctx, func(tx *store.Tx) error { p88, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 88); return nil })
	if _, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: p88.ID, Commit: commitA, Capabilities: []string{"deploy", "shared-values"},
	})); err != nil {
		t.Fatalf("ApprovePreview shared-values: %v", err)
	}
	for range 40 {
		_ = fx.db.View(ctx, func(tx *store.Tx) error { p88, _ = tx.GetPreview(ctx, p88.ID); return nil })
		p88 = fx.h.syncState(ctx, p88)
		if p88.State == store.PreviewActive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if p88.State != store.PreviewActive {
		t.Fatalf("p88 state = %q, want active", p88.State)
	}

	// Linked dev pushes commitB to this live shared-values generation -> MUST wait for approval!
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 88, Title: "Shared push", State: "open", Branch: "feat/shared-push",
		HeadSHA: commitB, BaseRepoID: 100, HeadRepoID: 100, Author: "dev-gh", AuthorID: 7777,
	})
	_ = fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 88,
			Why: "synchronize", SenderID: 7777, SenderLogin: "dev-gh", SenderCommit: commitB,
			NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
		})
	})
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	_ = fx.db.View(ctx, func(tx *store.Tx) error { p88, _ = tx.GetPreview(ctx, p88.ID); return nil })
	if p88.Commit != commitA || p88.HeadCommit != commitB || p88.WaitingReasonCode != revision.PreviewReasonNeedsApproval {
		t.Fatalf("M2: linked push to shared-values gen = commit:%q head:%q reason:%q, want commitA/commitB/needs_approval", p88.Commit, p88.HeadCommit, p88.WaitingReasonCode)
	}
}

// H1: Protecting the source environment durably removes shared values across
// all four failure modes: (1) process stop / missed callback, (2) busy deploy,
// (3) plan error, and (4) teardown_blocked.
func TestDurableProtectionStrippingFourCases(t *testing.T) {
	ctx := t.Context()

	hasSecret := func(db *store.DB, envID string) bool {
		var ok bool
		_ = db.View(ctx, func(tx *store.Tx) error {
			r, err := tx.GetResource(ctx, string(variable.SecretKind), envID, "API_KEY")
			ok = err == nil && r.Spec != nil
			return nil
		})
		return ok
	}

	protectStaging := func(t *testing.T, fx *slice3Fixture) {
		t.Helper()
		var spec resourcev1.Environment
		_ = fx.db.View(ctx, func(tx *store.Tx) error {
			r, err := tx.GetResourceByID(ctx, fx.stagingID)
			if err != nil {
				return err
			}
			return proto.Unmarshal(r.Spec, &spec)
		})
		next := proto.CloneOf(&spec)
		next.Protection = resourcev1.Protection_PROTECTION_PROTECTED
		plan, err := fx.eng.Propose(ctx, revision.Proposal{
			Summary: "Protect staging", Actor: "owner",
			Edits: []revision.Edit{{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: fx.projID, Name: "staging"}, Spec: next}},
		})
		if err != nil {
			t.Fatalf("propose protect staging: %v", err)
		}
		if err := fx.eng.Apply(ctx, plan.Change); err != nil {
			t.Fatalf("apply protect staging: %v", err)
		}
	}

	setupActiveShared := func(t *testing.T, prNum uint32) (*slice3Fixture, store.Preview) {
		t.Helper()
		fx := newSlice3Fixture(t)
		shareRes, err := fx.h.SharePreviewValue(fx.ownerCtx, connect.NewRequest(&dockwellv1.SharePreviewValueRequest{
			Id: "staging", Project: "shop", Kind: dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_SECRET, Name: "API_KEY", Shared: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.eng.Apply(fx.ownerCtx, shareRes.Msg.GetChange().GetId()); err != nil {
			t.Fatal(err)
		}
		commit := strings.Repeat("5", 40)
		fx.gh.SetPullRequest(ghtest.PullRequest{
			Repo: "acme/web", Number: prNum, Title: "H1 PR", State: "open", Branch: "feat/h1",
			HeadSHA: commit, BaseRepoID: 100, HeadRepoID: 100, Author: "ext", AuthorID: 555,
		})
		_ = fx.db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
				ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
				RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: prNum,
				Why: "periodic", NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
			})
		})
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		var prev store.Preview
		_ = fx.db.View(ctx, func(tx *store.Tx) error { prev, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, prNum); return nil })
		if _, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
			Id: prev.ID, Commit: commit, Capabilities: []string{"deploy", "shared-values"},
		})); err != nil {
			t.Fatal(err)
		}
		for range 40 {
			_ = fx.db.View(ctx, func(tx *store.Tx) error { prev, _ = tx.GetPreview(ctx, prev.ID); return nil })
			prev = fx.h.syncState(ctx, prev)
			if prev.State == store.PreviewActive {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !hasSecret(fx.db, prev.EnvironmentID) {
			t.Fatal("expected API_KEY present before protection")
		}
		return fx, prev
	}

	waitStripped := func(t *testing.T, fx *slice3Fixture, prevID, envID string) store.Preview {
		t.Helper()
		var got store.Preview
		for range 60 {
			_ = fx.db.View(ctx, func(tx *store.Tx) error { got, _ = tx.GetPreview(ctx, prevID); return nil })
			got = fx.h.syncState(ctx, got)
			if !hasSecret(fx.db, envID) && !got.SharedStripOwed && !strings.Contains(got.Capabilities, "shared-values") {
				return got
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("shared value still present after pass: state=%q caps=%q stripOwed=%v hasSecret=%v", got.State, got.Capabilities, got.SharedStripOwed, hasSecret(fx.db, envID))
		return got
	}

	t.Run("process_stop_missed_callback", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 101)
		// Simulate process stopping before onSourceProtected runs.
		fx.eng.SetOnSourceProtected(nil)
		protectStaging(t, fx)

		// Durable flag is set on the preview row inside commitOwned.
		var mid store.Preview
		_ = fx.db.View(ctx, func(tx *store.Tx) error { mid, _ = tx.GetPreview(ctx, prev.ID); return nil })
		if !mid.SharedStripOwed {
			t.Fatal("expected SharedStripOwed=true after protecting staging")
		}
		// Next ReconcileOnce / ExpireOnce pass strips API_KEY!
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		waitStripped(t, fx, prev.ID, prev.EnvironmentID)
	})

	t.Run("unreadable_preview_fails_closed", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 108)
		fx.eng.SetOnSourceProtected(nil)
		protectStaging(t, fx)
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		waitStripped(t, fx, prev.ID, prev.EnvironmentID)
		if live, holds := fx.eng.PreviewHoldsSourceSharedValues(ctx, prev.EnvironmentID, ""); !live || holds {
			t.Fatalf("after strip: live=%v holds=%v, want live and not holding", live, holds)
		}
		// A read that fails must report "holds", so an owed strip is never
		// cleared on an error.
		failed, cancel := context.WithCancel(ctx)
		cancel()
		if live, holds := fx.eng.PreviewHoldsSourceSharedValues(failed, prev.EnvironmentID, ""); !live || !holds {
			t.Fatalf("failed read: live=%v holds=%v, want both true", live, holds)
		}
	})

	t.Run("busy_deploy_retries_cleanly", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 102)
		fx.eng.SetOnSourceProtected(nil)
		// Simulate a busy deploying state pointing at an actively applying change.
		busyChID := id.New("chg")
		if err := fx.db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: busyChID, Summary: "Busy deploy", Actor: "dev", State: store.ChangePlanned, Plan: []byte(`{}`), CreatedAt: fx.now}); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, busyChID, "dev", "panel", nil, fx.now); err != nil {
				return err
			}
			p, _ := tx.GetPreview(ctx, prev.ID)
			p.State = store.PreviewDeploying
			p.ChangeID = busyChID
			return tx.UpdatePreview(ctx, p)
		}); err != nil {
			t.Fatal(err)
		}
		protectStaging(t, fx)
		// Pass while busy MUST NOT overwrite ChangeID with an unstarted strip change.
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		var during store.Preview
		_ = fx.db.View(ctx, func(tx *store.Tx) error { during, _ = tx.GetPreview(ctx, prev.ID); return nil })
		if during.ChangeID != busyChID || !during.SharedStripOwed {
			t.Fatalf("while busy: change=%q (want %q), stripOwed=%v", during.ChangeID, busyChID, during.SharedStripOwed)
		}
		// Mark busy change applied; next ExpireOnce pass syncs and strips API_KEY!
		if err := fx.db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.SetChangeState(ctx, busyChID, store.ChangeApplied, "", fx.now)
		}); err != nil {
			t.Fatal(err)
		}
		if err := fx.h.ExpireOnce(ctx); err != nil {
			t.Fatal(err)
		}
		waitStripped(t, fx, prev.ID, prev.EnvironmentID)
	})

	t.Run("plan_error_retries_next_pass", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 103)
		// Force PlanPreviewStripSharedValues to fail by marking preview agent incompatible.
		fx.eng.SetPreviewStorage(func(string) bool { return false })
		protectStaging(t, fx)
		if !hasSecret(fx.db, prev.EnvironmentID) {
			t.Fatal("expected API_KEY still present while plan fails")
		}
		if err := fx.db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetPreview(ctx, prev.ID)
			if err == nil && (!got.SharedStripOwed || got.WaitingReasonCode != stripPlanFailed || got.WaitingReason != stripPlanWarning) {
				t.Errorf("plan failure was not visible or scheduled for retry: %q %q owed=%v", got.WaitingReasonCode, got.WaitingReason, got.SharedStripOwed)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// Restore preview agent; next ExpireOnce pass strips API_KEY!
		fx.eng.SetPreviewStorage(func(string) bool { return true })
		if err := fx.h.ExpireOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if got := waitStripped(t, fx, prev.ID, prev.EnvironmentID); got.WaitingReasonCode == stripPlanFailed || strings.Contains(got.WaitingReason, stripPlanWarning) {
			t.Fatal("strip warning survived successful retry")
		}
	})

	t.Run("teardown_blocked_warns_and_strips", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 104)
		fx.eng.SetOnSourceProtected(nil)
		// Put preview into teardown_blocked with a planned (blocked) teardown change.
		blockedChID := id.New("chg")
		if err := fx.db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: blockedChID, Summary: "Close preview", Actor: "system", State: store.ChangePlanned, Plan: []byte(`{}`), CreatedAt: fx.now}); err != nil {
				return err
			}
			p, _ := tx.GetPreview(ctx, prev.ID)
			p.State = store.PreviewTeardownBlocked
			p.ChangeID = blockedChID
			p.WaitingReason = "blocked by manual volume"
			return tx.UpdatePreview(ctx, p)
		}); err != nil {
			t.Fatal(err)
		}
		// While strip cannot start yet (agent paused), warning is surfaced on the card.
		fx.eng.SetPreviewStorage(func(string) bool { return false })
		protectStaging(t, fx)
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		var warned store.Preview
		_ = fx.db.View(ctx, func(tx *store.Tx) error { warned, _ = tx.GetPreview(ctx, prev.ID); return nil })
		if !strings.Contains(warned.WaitingReason, teardownBlockedSharedValuesWarning) || !strings.Contains(warned.WaitingReason, "Blocked by manual volume.") {
			t.Fatalf("teardown_blocked waiting reason before strip = %q, want warning + original reason", warned.WaitingReason)
		}
		// Restore agent; strip completes, clears the warning, and restores the original teardown-blocked reason (Low 3).
		fx.eng.SetPreviewStorage(func(string) bool { return true })
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		got := waitStripped(t, fx, prev.ID, prev.EnvironmentID)
		if got.State != store.PreviewTeardownBlocked {
			t.Fatalf("expected preview to stay teardown_blocked, got %q", got.State)
		}
		if got.WaitingReason != "Blocked by manual volume." {
			t.Fatalf("Low 3: expected original teardown-blocked reason restored after strip, got %q", got.WaitingReason)
		}
	})

	t.Run("failed_strip_with_concurrent_pass_tears_down_without_rollback", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 105)
		fx.eng.SetOnSourceProtected(nil)

		// Swap srv_1's agent so applying the stripped service blocks mid-apply while
		// a concurrent reconcile/expiry pass runs, then fails (simulating a container
		// exiting during the 5 s soak when API_KEY is withdrawn), while delete steps
		// for teardown succeed cleanly.
		origAgent := fx.agents["srv_1"]
		inStrip := make(chan struct{})
		releaseStrip := make(chan struct{})
		var signalOnce sync.Once
		fx.agents["srv_1"] = &hookAgent{
			inner: origAgent,
			onApply: func(ctx context.Context, st resource.Step, desired proto.Message) error {
				if st.Ref.Kind == service.Kind && st.Ref.Scope == prev.EnvironmentID && st.Action != resource.ActionDelete {
					signalOnce.Do(func() { close(inStrip) })
					<-releaseStrip
					return errors.New("container exited during soak: missing API_KEY")
				}
				return origAgent.Apply(ctx, st, desired)
			},
		}

		protectStaging(t, fx)

		// Start pass 1 (triggers strip change, which blocks inside hookAgent mid-apply).
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case <-inStrip:
		case <-time.After(5 * time.Second):
			t.Fatal("strip change did not reach agent Apply")
		}

		// Concurrent pass 2 while strip is applying MUST NOT clear SharedStripOwed or StripChangeID.
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if err := fx.h.ExpireOnce(ctx); err != nil {
			t.Fatal(err)
		}
		var mid store.Preview
		_ = fx.db.View(ctx, func(tx *store.Tx) error { mid, _ = tx.GetPreview(ctx, prev.ID); return nil })
		if !mid.SharedStripOwed || mid.StripChangeID == "" {
			t.Fatalf("H1: concurrent pass mid-apply cleared owed/stripChange: owed=%v stripChange=%q caps=%q", mid.SharedStripOwed, mid.StripChangeID, mid.Capabilities)
		}

		// Let the strip fail (soak failure). It must NOT roll back API_KEY, and the
		// watcher / subsequent passes must tear down the preview cleanly.
		close(releaseStrip)
		var final store.Preview
		for range 80 {
			_ = fx.h.ReconcileOnce(ctx)
			_ = fx.db.View(ctx, func(tx *store.Tx) error { final, _ = tx.GetPreview(ctx, prev.ID); return nil })
			if store.PreviewIsClosed(final.State) {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if final.State != store.PreviewClosed {
			t.Fatalf("H1: expected failed strip to tear preview down to closed, got state=%q waiting=%q close=%q hasSecret=%v",
				final.State, final.WaitingReason, final.CloseReason, hasSecret(fx.db, prev.EnvironmentID))
		}
		if hasSecret(fx.db, prev.EnvironmentID) {
			t.Fatal("H1: API_KEY was restored or remained in the store after failed strip")
		}
		if final.CloseReason != "shared_values_withdrawn" || !strings.Contains(final.WaitingReason, "withdrawn") {
			t.Fatalf("H1: expected close/waiting reason explaining shared values withdrawn, got close=%q waiting=%q", final.CloseReason, final.WaitingReason)
		}
	})

	t.Run("scan_finds_secret_even_without_row_flag_or_capability", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 106)
		fx.eng.SetOnSourceProtected(nil)
		protectStaging(t, fx)

		// Corrupt the preview row to lose both SharedStripOwed and shared-values capability
		// while API_KEY is still in the live preview environment.
		if err := fx.db.Update(ctx, func(tx *store.Tx) error {
			p, err := tx.GetPreview(ctx, prev.ID)
			if err != nil {
				return err
			}
			p.SharedStripOwed = false
			p.StripChangeID = ""
			p.Capabilities = "deploy"
			return tx.UpdatePreview(ctx, p)
		}); err != nil {
			t.Fatal(err)
		}
		if !hasSecret(fx.db, prev.EnvironmentID) {
			t.Fatal("expected API_KEY still in store before scan")
		}
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		waitStripped(t, fx, prev.ID, prev.EnvironmentID)
	})

	t.Run("plain_variable_and_shown_env_do_not_loop_strips_or_extend_expiry", func(t *testing.T) {
		fx := newSlice3Fixture(t)
		fx.eng.SetOnSourceProtected(nil)

		// Add plain variable LOG_LEVEL and shown inline env PUBLIC_FLAG on staging web,
		// and mark LOG_LEVEL, web/PUBLIC_FLAG, and API_KEY as shared with previews.
		webNext := &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image: "nginx:1.27",
				Env:   map[string]string{"PUBLIC_FLAG": "1"},
			}},
			ShownEnv:  []string{"PUBLIC_FLAG"},
			Secrets:   map[string]string{"API_KEY": "API_KEY"},
			Variables: map[string]string{"LOG_LEVEL": "LOG_LEVEL"},
		}
		addPlan, err := fx.eng.Propose(ctx, revision.Proposal{
			Summary: "Add plain LOG_LEVEL and shown PUBLIC_FLAG", Actor: "owner",
			Edits: []revision.Edit{
				{Ref: resource.Ref{Kind: variable.VariableKind, Scope: fx.stagingID, Name: "LOG_LEVEL"}, Spec: &resourcev1.Variable{Value: "debug"}},
				{Ref: resource.Ref{Kind: service.Kind, Scope: fx.stagingID, Name: "web"}, Spec: webNext, Servers: []string{"srv_1"}, Run: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.eng.Apply(ctx, addPlan.Change); err != nil {
			t.Fatal(err)
		}
		for _, mark := range []struct {
			kind dockwellv1.PreviewSharedValueKind
			name string
		}{
			{dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_SECRET, "API_KEY"},
			{dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_VARIABLE, "LOG_LEVEL"},
			{dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_VARIABLE, "web/PUBLIC_FLAG"},
		} {
			res, serr := fx.h.SharePreviewValue(fx.ownerCtx, connect.NewRequest(&dockwellv1.SharePreviewValueRequest{
				Id: "staging", Project: "shop", Kind: mark.kind, Name: mark.name, Shared: true,
			}))
			if serr != nil {
				t.Fatalf("SharePreviewValue(%s): %v", mark.name, serr)
			}
			if aerr := fx.eng.Apply(fx.ownerCtx, res.Msg.GetChange().GetId()); aerr != nil {
				t.Fatalf("apply share(%s): %v", mark.name, aerr)
			}
		}

		commit := strings.Repeat("6", 40)
		fx.gh.SetPullRequest(ghtest.PullRequest{
			Repo: "acme/web", Number: 107, Title: "Plain var repro", State: "open", Branch: "feat/repro",
			HeadSHA: commit, BaseRepoID: 100, HeadRepoID: 100, Author: "ext", AuthorID: 555,
		})
		_ = fx.db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
				ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
				RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 107,
				Why: "periodic", NextAttemptAt: fx.now, CreatedAt: fx.now, UpdatedAt: fx.now,
			})
		})
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		var prev store.Preview
		_ = fx.db.View(ctx, func(tx *store.Tx) error { prev, _ = tx.LatestPreviewForPR(ctx, fx.stagingID, 107); return nil })
		if _, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
			Id: prev.ID, Commit: commit, Capabilities: []string{"deploy", "shared-values"},
		})); err != nil {
			t.Fatal(err)
		}
		for range 40 {
			_ = fx.db.View(ctx, func(tx *store.Tx) error { prev, _ = tx.GetPreview(ctx, prev.ID); return nil })
			prev = fx.h.syncState(ctx, prev)
			if prev.State == store.PreviewActive {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if prev.ExpiresAt == nil || prev.DeployedAt == nil {
			t.Fatalf("expected active preview with DeployedAt and ExpiresAt, got %+v", prev)
		}
		origDeployed := *prev.DeployedAt
		origExpires := *prev.ExpiresAt

		// Advance clock before protecting staging so any unintended bump of DeployedAt/ExpiresAt stands out.
		fx.advance(2 * time.Hour)
		protectStaging(t, fx)

		for pass := range 8 {
			fx.advance(15 * time.Second)
			if err := fx.h.ReconcileOnce(ctx); err != nil {
				t.Fatalf("pass %d ReconcileOnce: %v", pass, err)
			}
			for range 40 {
				_ = fx.db.View(ctx, func(tx *store.Tx) error { prev, _ = tx.GetPreview(ctx, prev.ID); return nil })
				prev = fx.h.syncState(ctx, prev)
				if prev.State == store.PreviewActive && !prev.SharedStripOwed && prev.StripChangeID == "" {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
		}

		// Count applied "Remove shared values" changes: MUST be at most 1 across 8 passes.
		var stripApplied int
		var hasPlainLogLevel bool
		_ = fx.db.View(ctx, func(tx *store.Tx) error {
			changes, cerr := tx.ListChanges(ctx, store.ChangePage{}, 100)
			if cerr != nil {
				return cerr
			}
			for _, ch := range changes {
				if strings.HasPrefix(ch.Summary, "Remove shared values") && ch.State == store.ChangeApplied {
					stripApplied++
				}
			}
			r, rerr := tx.GetResource(ctx, string(variable.VariableKind), prev.EnvironmentID, "LOG_LEVEL")
			hasPlainLogLevel = rerr == nil && r.Spec != nil
			return nil
		})
		if stripApplied != 1 {
			t.Fatalf("High repro: expected exactly 1 applied strip across 8 passes, got %d", stripApplied)
		}
		if envLive, holds := fx.eng.PreviewHoldsSourceSharedValues(ctx, prev.EnvironmentID, prev.SourceEnvironmentID); !envLive || holds {
			t.Fatalf("High repro: PreviewHoldsSourceSharedValues = (live=%v, holds=%v), want (true, false)", envLive, holds)
		}
		if hasSecret(fx.db, prev.EnvironmentID) {
			t.Fatal("High repro: API_KEY still present after strip")
		}
		if !hasPlainLogLevel {
			t.Fatal("High repro: plain LOG_LEVEL variable was unexpectedly removed")
		}
		if prev.State != store.PreviewActive {
			t.Fatalf("High repro: preview state = %q, want active", prev.State)
		}
		if prev.ExpiresAt == nil || !prev.ExpiresAt.Equal(origExpires) {
			t.Fatalf("High repro: ExpiresAt moved from %v to %v", origExpires, prev.ExpiresAt)
		}
		if prev.DeployedAt == nil || !prev.DeployedAt.Equal(origDeployed) {
			t.Fatalf("High repro: DeployedAt moved from %v to %v", origDeployed, prev.DeployedAt)
		}
	})

	t.Run("link_added_after_shared_secret_does_not_claim_it", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 108)
		fx.eng.SetOnSourceProtected(nil)
		origExpires := *prev.ExpiresAt

		// The preview already copied API_KEY. Adding a link that names it
		// did not generate the password and cannot change its provenance.
		linkBytes, err := proto.Marshal(&resourcev1.Link{
			Service: "web",
			Engine:  resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Sets: []*resourcev1.LinkSet{
				{Part: resourcev1.LinkPart_LINK_PART_PASSWORD, Name: "API_KEY"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.db.Revise(ctx, func(tx *store.RevisionTx) error {
			linkChID := id.New("chg")
			if err := tx.CreateChange(ctx, store.Change{
				ID: linkChID, Summary: "Seed preview DB link", Actor: "system", State: store.ChangeApplied, Plan: []byte(`{}`), CreatedAt: fx.now, AppliedAt: fx.now,
			}); err != nil {
				return err
			}
			_, err := tx.AddRevision(ctx, store.NewRevision{
				ID:     id.New("lnk"),
				Kind:   "link",
				Scope:  prev.EnvironmentID,
				Name:   "db-link",
				Spec:   linkBytes,
				Change: linkChID,
				At:     fx.now,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		fx.advance(time.Hour)
		protectStaging(t, fx)

		for pass := range 8 {
			fx.advance(15 * time.Second)
			if err := fx.h.ReconcileOnce(ctx); err != nil {
				t.Fatalf("pass %d ReconcileOnce: %v", pass, err)
			}
			for range 40 {
				_ = fx.db.View(ctx, func(tx *store.Tx) error { prev, _ = tx.GetPreview(ctx, prev.ID); return nil })
				prev = fx.h.syncState(ctx, prev)
				if prev.State == store.PreviewActive && !prev.SharedStripOwed && prev.StripChangeID == "" {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
		}

		var stripApplied int
		_ = fx.db.View(ctx, func(tx *store.Tx) error {
			changes, _ := tx.ListChanges(ctx, store.ChangePage{}, 100)
			for _, ch := range changes {
				if strings.HasPrefix(ch.Summary, "Remove shared values") && ch.State == store.ChangeApplied {
					stripApplied++
				}
			}
			return nil
		})
		if stripApplied != 1 {
			t.Fatalf("High link-secret case: expected 1 strip across 8 passes, got %d", stripApplied)
		}
		if envLive, holds := fx.eng.PreviewHoldsSourceSharedValues(ctx, prev.EnvironmentID, prev.SourceEnvironmentID); !envLive || holds {
			t.Fatalf("High link-secret case: PreviewHoldsSourceSharedValues = (live=%v, holds=%v), want (true, false)", envLive, holds)
		}
		if hasSecret(fx.db, prev.EnvironmentID) {
			t.Fatal("a later link kept the shared API_KEY secret after protection")
		}
		if prev.State != store.PreviewActive || prev.ExpiresAt == nil || !prev.ExpiresAt.Equal(origExpires) {
			t.Fatalf("High link-secret case: unexpected state=%q expires=%v (want active, %v)", prev.State, prev.ExpiresAt, origExpires)
		}
	})

	t.Run("orphaned_planned_strip_is_discarded_and_replanned", func(t *testing.T) {
		fx, prev := setupActiveShared(t, 109)
		fx.eng.SetOnSourceProtected(nil)
		protectStaging(t, fx)

		// Plan a strip change, record StripChangeID on the row, and NEVER call Start
		// (simulating crash or cancelled ctx between recording StripChangeID and Start).
		sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
		scopedCtx := place.WithCaller(ctx, revision.ScopedPreviewCaller(prev.ProjectID, ""))
		orphanPlan, err := fx.eng.PlanPreviewStripSharedValues(scopedCtx, revision.PreviewStripSharedValuesRequest{
			PreviewEnvID: prev.EnvironmentID,
			By:           sys,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.db.Update(ctx, func(tx *store.Tx) error {
			p, err := tx.GetPreview(ctx, prev.ID)
			if err != nil {
				return err
			}
			p.StripChangeID = orphanPlan.Change
			p.SharedStripOwed = true
			return tx.UpdatePreview(ctx, p)
		}); err != nil {
			t.Fatal(err)
		}

		// Next pass must discard the orphaned planned strip, re-plan, start, and finish stripping.
		if err := fx.h.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		got := waitStripped(t, fx, prev.ID, prev.EnvironmentID)
		if got.StripChangeID != "" || got.SharedStripOwed {
			t.Fatalf("Medium: expected strip flags cleared, got strip=%q owed=%v", got.StripChangeID, got.SharedStripOwed)
		}
		var orphanCh store.Change
		_ = fx.db.View(ctx, func(tx *store.Tx) error { orphanCh, _ = tx.GetChange(ctx, orphanPlan.Change); return nil })
		if orphanCh.State != store.ChangeDiscarded {
			t.Fatalf("Medium: orphaned planned strip state = %q, want discarded", orphanCh.State)
		}
	})
}

type onServerAgent struct {
	resource.Agent
	kinds *resource.Registry
}

func (a onServerAgent) Plan(ctx context.Context, desired []resource.Desired) ([]resource.Step, error) {
	out := make([]resource.Desired, len(desired))
	for i := range desired {
		out[i] = desired[i]
		if out[i].Spec != nil {
			out[i].Spec = a.kinds.OnServer(out[i].Ref.Kind, out[i].Spec)
		}
	}
	return a.Agent.Plan(ctx, out)
}

func (a onServerAgent) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if desired != nil {
		desired = a.kinds.OnServer(step.Ref.Kind, desired)
	}
	return a.Agent.Apply(ctx, step, desired)
}

type hookAgent struct {
	inner   resource.Agent
	onApply func(ctx context.Context, st resource.Step, desired proto.Message) error
}

func (a *hookAgent) Plan(ctx context.Context, desired []resource.Desired) ([]resource.Step, error) {
	return a.inner.Plan(ctx, desired)
}

func (a *hookAgent) Observe(ctx context.Context, refs []resource.Ref) ([]proto.Message, error) {
	return a.inner.Observe(ctx, refs)
}

func (a *hookAgent) Apply(ctx context.Context, st resource.Step, desired proto.Message) error {
	if a.onApply != nil {
		return a.onApply(ctx, st, desired)
	}
	return a.inner.Apply(ctx, st, desired)
}

type flakeyCredIssuer struct {
	mu          sync.Mutex
	failRevoke  bool
	revokeCalls int
	firstCall   func()
}

func (f *flakeyCredIssuer) Issue(context.Context, string, string, uint32) (string, bool, error) {
	return "cred_secret_ref_999", true, nil
}

func (f *flakeyCredIssuer) Revoke(context.Context, string, string) error {
	f.mu.Lock()
	f.revokeCalls++
	first, fail := f.revokeCalls == 1, f.failRevoke
	f.mu.Unlock()
	if first && f.firstCall != nil {
		f.firstCall()
	}
	if fail {
		return errors.New("provider 503 unavailable")
	}
	return nil
}

type warnCountHandler struct {
	mu    sync.Mutex
	warns int
}

func (w *warnCountHandler) Enabled(context.Context, slog.Level) bool { return true }
func (w *warnCountHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		w.mu.Lock()
		w.warns++
		w.mu.Unlock()
	}
	return nil
}
func (w *warnCountHandler) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnCountHandler) WithGroup(string) slog.Handler      { return w }
func (w *warnCountHandler) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.warns
}

func TestCredentialRevokeFailureRetriesAutomatically(t *testing.T) {
	ctx := t.Context()
	fx := newSlice3Fixture(t)
	warns := &warnCountHandler{}
	fx.h.logger = slog.New(warns)
	creds := &flakeyCredIssuer{failRevoke: true}
	fx.eng.SetPreviewCredentials(creds)

	// Seed a closed preview whose teardown failed to revoke a provenance credential.
	envID := id.New(id.Environment)
	p := store.Preview{
		ID:                  id.New(id.Preview),
		ProjectID:           fx.projID,
		SourceEnvironmentID: fx.stagingID,
		EnvironmentID:       envID,
		EnvironmentName:     "staging-pr-77-g1",
		Branch:              "feat/creds",
		Generation:          1,
		State:               store.PreviewClosed,
		CloseReason:         "closed",
		WaitingReasonCode:   "credential_revoke_failed",
		WaitingReason:       "Preview closed, but Dockwell could not revoke its preview credentials yet. Dockwell retries automatically.",
		CreatedAt:           fx.now,
	}
	if err := fx.db.Update(ctx, func(tx *store.Tx) error {
		return tx.CreatePreview(ctx, p)
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.db.Revise(ctx, func(tx *store.RevisionTx) error {
		return tx.RecordPreviewResource(ctx, store.PreviewResource{
			ResourceID:    id.New("lnk"),
			EnvironmentID: envID,
			Generation:    1,
			ChangeID:      id.New("chg"),
			CredentialRef: "cred_secret_ref_999",
			Kind:          "link",
			Name:          "r2-assets",
		})
	}); err != nil {
		t.Fatal(err)
	}

	// Expiry overlaps reconciliation while the provider is still handling
	// the first revoke. Only one caller should take the retry slot.
	entered, release := make(chan struct{}), make(chan struct{})
	creds.firstCall = func() { close(entered); <-release }
	done := make(chan error, 1)
	go func() { done <- fx.h.ReconcileOnce(ctx) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("no retry: %v", err)
	}
	err := fx.h.ExpireOnce(ctx)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var afterFail store.Preview
	_ = fx.db.View(ctx, func(tx *store.Tx) error { afterFail, _ = tx.GetPreview(ctx, p.ID); return nil })
	if afterFail.WaitingReasonCode != "credential_revoke_failed" {
		t.Fatalf("expected credential_revoke_failed to persist while revoke fails, got %q", afterFail.WaitingReasonCode)
	}
	if strings.Contains(afterFail.WaitingReason, "cred_secret_ref_999") || strings.Contains(strings.ToLower(afterFail.WaitingReason), "revoke them") {
		t.Fatalf("Low 2: waiting reason leaked credential ref or manual revoke instruction: %q", afterFail.WaitingReason)
	}
	if warns.count() != 1 {
		t.Fatalf("Low 1: expected 1 warning on initial failure, got %d", warns.count())
	}

	// Immediate second pass within 1m backoff MUST skip without calling Revoke again.
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	creds.mu.Lock()
	callsAfterImmediate := creds.revokeCalls
	creds.mu.Unlock()
	if callsAfterImmediate != 1 {
		t.Fatalf("Low 1: expected backoff to skip immediate retry, got %d calls", callsAfterImmediate)
	}

	// Advance 1m while still failing: retries once (doubling backoff to 2m) and does NOT log a second warning.
	fx.advance(time.Minute)
	if err := fx.h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	creds.mu.Lock()
	callsAfterFirstBackoff := creds.revokeCalls
	creds.mu.Unlock()
	if callsAfterFirstBackoff != 2 {
		t.Fatalf("Low 1: expected retry after 1m backoff, got %d calls", callsAfterFirstBackoff)
	}
	if warns.count() != 1 {
		t.Fatalf("Low 1: expected warning only on state change (still 1), got %d", warns.count())
	}

	// Advance 1m (still inside 2m backoff): skipped.
	fx.advance(time.Minute)
	if err := fx.h.ExpireOnce(ctx); err != nil {
		t.Fatal(err)
	}
	creds.mu.Lock()
	callsMidSecondBackoff := creds.revokeCalls
	creds.mu.Unlock()
	if callsMidSecondBackoff != 2 {
		t.Fatalf("Low 1: expected 2m doubled backoff to skip at +1m, got %d calls", callsMidSecondBackoff)
	}

	// Next pass after remaining 1m (2m total) succeeds: credential_ref cleared and waiting reason cleared.
	creds.mu.Lock()
	creds.failRevoke = false
	creds.mu.Unlock()
	fx.advance(time.Minute)
	if err := fx.h.ExpireOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var afterOK store.Preview
	var remainingRef string
	_ = fx.db.View(ctx, func(tx *store.Tx) error {
		afterOK, _ = tx.GetPreview(ctx, p.ID)
		rows, _ := tx.ListPreviewResources(ctx, envID, 1)
		for i := range rows {
			r := &rows[i]
			if r.CredentialRef != "" {
				remainingRef = r.CredentialRef
			}
		}
		return nil
	})
	if remainingRef != "" {
		t.Fatalf("Low 2: expected credential_ref cleared after retry succeeded, got %q", remainingRef)
	}
	if afterOK.WaitingReasonCode != "" || afterOK.WaitingReason != "" {
		t.Fatalf("Low 2: expected waiting reason cleared after retry succeeded, got code=%q msg=%q", afterOK.WaitingReasonCode, afterOK.WaitingReason)
	}
}

func TestWithTeardownSharedWarning(t *testing.T) {
	cases := []struct{ reason, warning, want string }{
		{"", teardownBlockedSharedValuesWarning, teardownBlockedSharedValuesWarning + " " + teardownBlockedDefaultReason},
		{
			"volume data in preview p1 has no recorded storage identity, so automatic removal stopped",
			teardownBlockedSharedValuesWarning,
			teardownBlockedSharedValuesWarning + " Volume data in preview p1 has no recorded storage identity, so automatic removal stopped.",
		},
		// Already warned: unchanged, so passes don't rewrite the row.
		{teardownBlockedSharedValuesWarning + " Blocked.", teardownBlockedSharedValuesWarning, teardownBlockedSharedValuesWarning + " Blocked."},
		// Switching warnings keeps one warning and the original reason.
		{teardownBlockedSharedValuesWarning + " Blocked.", teardownBlockedStripFailedWarning, teardownBlockedStripFailedWarning + " Blocked."},
	}
	for _, c := range cases {
		if got := withTeardownSharedWarning(c.reason, c.warning); got != c.want {
			t.Errorf("withTeardownSharedWarning(%q) = %q, want %q", c.reason, got, c.want)
		}
		if got := stripTeardownSharedWarning(withTeardownSharedWarning(c.reason, c.warning)); strings.HasPrefix(got, "Shared values") {
			t.Errorf("stripTeardownSharedWarning left the warning in %q", got)
		}
	}
}
