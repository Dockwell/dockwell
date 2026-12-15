// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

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

type capFakeAgents map[string]resource.Agent

func (f capFakeAgents) Agent(serverID string) (resource.Agent, bool) {
	a, ok := f[serverID]
	return a, ok
}

type capNoopIngress struct{}

func (*capNoopIngress) Observe(context.Context, resource.Ref) (*resourcev1.Route, error) {
	return nil, nil
}
func (*capNoopIngress) Check(context.Context, resource.Ref, []resource.Desired) error { return nil }
func (*capNoopIngress) Judge(context.Context, resource.Ref, *resourcev1.Route, []resource.Desired) (*resource.IngressEffect, *resource.DomainCheck, error) {
	return nil, nil, nil
}

func (*capNoopIngress) Apply(context.Context, resource.Ref, *resourcev1.Route, *resource.IngressEffect) error {
	return nil
}

func (*capNoopIngress) Goes(context.Context, resource.Ref, []resource.Desired) *resource.RouteGoes {
	return nil
}

func (*capNoopIngress) Returning(context.Context, resource.Ref, *resourcev1.Route, []resource.Desired) []string {
	return nil
}
func (*capNoopIngress) Listening(context.Context, uint32) (string, bool) { return "", false }
func (*capNoopIngress) Verify(context.Context, resource.Ref) error       { return nil }
func (*capNoopIngress) Ready(context.Context) error                      { return nil }
func (c *capNoopIngress) ReadyKey() any                                  { return c }

type capFakeGH struct {
	target *gitproviders.PreviewRepoTarget
}

func (f *capFakeGH) ResolvePreviewRepo(context.Context, string, int64, int64) (*gitproviders.PreviewRepoTarget, bool, error) {
	cp := *f.target
	return &cp, true, nil
}

func (f *capFakeGH) ResolvePreviewRepoByName(context.Context, string, string) (*gitproviders.PreviewRepoTarget, bool, error) {
	cp := *f.target
	return &cp, true, nil
}

// ADR 0139 Slice 2:
//   - Public ApprovePreview only grants "deploy" in slice 2 and refuses other capabilities.
//   - Changing the capability set ("deploy" -> "deploy,shared-values" -> "deploy")
//     tears down the old generation and starts a fresh generation with empty storage.
func TestCapabilityChangeStartsFreshGenerationWithEmptyStorage(t *testing.T) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	if _, err := revision.Setup(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	engDocker := dockertest.New(t)
	engDocker.Registry["nginx:1.27"] = dockertest.Image{Config: docker.Config{Cmd: []string{"nginx"}}}
	client := engDocker.Client()
	kept := &volume.Kept{}
	containers := container.Driver{Runtime: &container.Docker{Client: client, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1, Deleted: kept}}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateServer(ctx, store.Server{ID: "srv_1", Name: "srv-1", CreatedAt: now, CertSerial: "s1", CertNotAfter: now.Add(time.Hour)}); err != nil {
			return err
		}
		return tx.CreateUser(ctx, store.User{ID: "usr_owner", Email: "owner@acme.dev", Name: "Owner", Role: store.RoleOwner, WebAuthnHandle: []byte("o"), CreatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(
		&container.Driver{}, &service.Driver{}, &volume.Driver{}, &network.Driver{},
		&route.Driver{Hash: routehash.Hash}, variable.Type{}, variable.SecretType{}, dnsprovider.Type{}, certificate.Type{},
	)
	keeper := secretstest.Keeper(db, kinds.With(scope.Types()...))
	agents := capFakeAgents{
		"srv_1": resource.Local{
			Server: "srv_1", Values: keeper,
			Drivers: resource.NewRegistry(
				&containers, &service.Driver{Containers: containers},
				&volume.Driver{Runtime: &volume.Docker{Client: client, Kept: kept}},
				&network.Driver{Client: client}, &route.Driver{Ingress: &capNoopIngress{}},
			),
		},
	}
	eng := revision.New(db, kinds, agents, keeper, slog.New(slog.DiscardHandler))
	eng.SetPreviewStorage(func(string) bool { return true })
	ch := changes.New(eng, nil, db, slog.New(slog.DiscardHandler))
	h := New(ch, eng, db, slog.New(slog.DiscardHandler))
	h.Now = func() time.Time { return now }

	gh, err := ghtest.New()
	if err != nil {
		t.Fatal(err)
	}
	gh.SetRepos([]ghtest.Repository{{FullName: "acme/web", Path: "web.git", Private: true, DefaultBranch: "main"}})
	ghSrv := httptest.NewServer(gh)
	t.Cleanup(ghSrv.Close)
	gh.SeedCode("code-cap", "dockwell-cap")
	conv, err := github.Convert(ctx, ghSrv.Client(), ghSrv.URL, "code-cap")
	if err != nil {
		t.Fatal(err)
	}
	key, err := github.ParseKey([]byte(conv.PEM))
	if err != nil {
		t.Fatal(err)
	}
	const repoID int64 = 1001
	h.SetGitHub(&capFakeGH{target: &gitproviders.PreviewRepoTarget{
		App:            &github.App{ID: conv.ID, Key: key, Base: ghSrv.URL, Client: ghSrv.Client()},
		AppID:          "gha_1",
		InstallationID: 7,
		RepositoryID:   repoID,
		FullName:       "acme/web",
		Permissions:    map[string]string{"contents": "read", "metadata": "read", "checks": "write", "pull_requests": "write"},
	}})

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
	_ = eng.Apply(ctx, p1.Change)
	var projID string
	_ = db.View(ctx, func(tx *store.Tx) error {
		tr, _ := scope.Load(ctx, tx)
		p, _ := tr.Project("shop")
		projID = p.ID
		return nil
	})
	p2, _ := eng.Propose(ctx, revision.Proposal{
		Summary: "Add staging", Actor: "owner",
		Edits: []revision.Edit{{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: projID, Name: "staging"}, Spec: &resourcev1.Environment{}}},
	})
	_ = eng.Apply(ctx, p2.Change)
	var stagingID string
	_ = db.View(ctx, func(tx *store.Tx) error {
		tr, _ := scope.Load(ctx, tx)
		_, s, _ := tr.Resolve("shop", "staging")
		stagingID = s.ID
		return nil
	})
	p3, _ := eng.Propose(ctx, revision.Proposal{
		Summary: "Add web + vol", Actor: "owner",
		Edits: []revision.Edit{
			{Ref: resource.Ref{Kind: volume.Kind, Scope: stagingID, Name: "data"}, Spec: &resourcev1.Volume{}, Servers: []string{"srv_1"}},
			{Ref: resource.Ref{Kind: service.Kind, Scope: stagingID, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image: "nginx:1.27", Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/data"}},
			}}}, Servers: []string{"srv_1"}},
		},
	})
	_ = eng.Apply(ctx, p3.Change)

	var grants []store.Grant
	_ = db.View(ctx, func(tx *store.Tx) error { grants, _ = tx.Grants(ctx, "usr_owner"); return nil })
	ownerCtx := authapi.As(ctx, auth.Client{}, auth.Principal{
		User:    store.User{ID: "usr_owner", Name: "Owner", Role: store.RoleOwner},
		Session: store.Session{ID: "ses_1", UserID: "usr_owner"},
	})
	ownerCtx = place.WithCaller(ownerCtx, place.Caller{UserID: "usr_owner", Grants: grants})

	polRes, err := h.PlanPreviewPolicy(ownerCtx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id: "staging", Project: "shop", Enabled: true, Server: "srv_1", Zone: "preview.example.com",
		DnsProvider: "cf", MaxPreviews: 5, TtlDays: 7, Repository: "acme/web", Selection: resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	polRec, err := eng.Change(ownerCtx, polRes.Msg.GetChange().GetId())
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ownerCtx, polRes.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ownerCtx, func(tx *store.Tx) error {
		return revision.ConfirmKeys(ownerCtx, tx, polRec.Plan.KeyPairs())
	}); err != nil {
		t.Fatal(err)
	}

	commitA := strings.Repeat("f", 40)
	gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 55, Title: "Cap test", State: "open",
		Branch: "feat/caps", HeadSHA: commitA, HeadRepoID: repoID, BaseRepoID: repoID, Author: "dev",
	})
	_ = db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
			ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
			RepositoryID: repoID, RepositoryFullName: "acme/web", PullRequest: 55,
			Why: "opened", NextAttemptAt: now, CreatedAt: now, UpdatedAt: now,
		})
	})
	if err := h.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var g1 store.Preview
	_ = db.View(ctx, func(tx *store.Tx) error { g1, _ = tx.LatestPreviewForPR(ctx, stagingID, 55); return nil })

	// 1. Public ApprovePreview rejects non-deploy capabilities in slice 2.
	if _, err := h.ApprovePreview(ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: g1.ID, Commit: commitA, Capabilities: []string{"deploy", "shared-values"},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("public ApprovePreview with shared-values = %v, want InvalidArgument in slice 2", err)
	}

	// 2. Approve g1 with ["deploy"] -> ACTIVE with generation 1 storage volume.
	if _, err := h.approveWithCapabilities(ownerCtx, g1.ID, "", "", commitA, []string{"deploy"}, ""); err != nil {
		t.Fatalf("approve g1: %v", err)
	}
	waitState := func(previewID, want string) store.Preview {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var r store.Preview
			_ = db.View(ctx, func(tx *store.Tx) error { r, _ = tx.GetPreview(ctx, previewID); return nil })
			if r.State == want {
				return r
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s to reach %s", previewID, want)
		return store.Preview{}
	}
	g1 = waitState(g1.ID, store.PreviewActive)
	g1Vol := strings.ToLower(g1.EnvironmentID) + "_data"
	if engDocker.Volume(g1Vol) == nil {
		t.Fatalf("expected g1 volume %s to exist", g1Vol)
	}

	// 3. Changing capabilities to ["deploy", "shared-values"] tears down g1 (deleting g1's volume) and starts fresh g2!
	res2, err := h.approveWithCapabilities(ownerCtx, g1.ID, "", "", commitA, []string{"deploy", "shared-values"}, "")
	if err != nil {
		t.Fatalf("approve capability upgrade: %v", err)
	}
	g2ID := res2.Msg.GetPreview().GetId()
	if g2ID == g1.ID || res2.Msg.GetPreview().GetGeneration() != 2 {
		t.Fatalf("capability change returned id=%q gen=%d, want new preview gen=2", g2ID, res2.Msg.GetPreview().GetGeneration())
	}
	g2 := waitState(g2ID, store.PreviewActive)
	_ = waitState(g1.ID, store.PreviewClosed)
	if engDocker.Volume(g1Vol) != nil {
		t.Fatalf("g1 volume %s was not removed when capability change started g2", g1Vol)
	}
	g2Vol := strings.ToLower(g2.EnvironmentID) + "_data"
	if engDocker.Volume(g2Vol) == nil {
		t.Fatalf("expected fresh g2 volume %s to exist", g2Vol)
	}
	if g2.Capabilities != "deploy,shared-values" {
		t.Fatalf("g2 capabilities = %q, want deploy,shared-values", g2.Capabilities)
	}

	// 4. Downgrading capabilities back to ["deploy"] tears down g2 and starts fresh g3!
	res3, err := h.approveWithCapabilities(ownerCtx, g2ID, "", "", commitA, []string{"deploy"}, "")
	if err != nil {
		t.Fatalf("approve capability downgrade: %v", err)
	}
	if res3.Msg.GetPreview().GetGeneration() != 3 {
		t.Fatalf("capability downgrade generation = %d, want 3", res3.Msg.GetPreview().GetGeneration())
	}
	waitState(res3.Msg.GetPreview().GetId(), store.PreviewActive)
	waitState(g2ID, store.PreviewClosed)
	if engDocker.Volume(g2Vol) != nil {
		t.Fatalf("g2 volume %s was not removed when capability downgrade started g3", g2Vol)
	}
}
