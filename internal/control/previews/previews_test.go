// SPDX-License-Identifier: AGPL-3.0-only

package previews_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/events"
	"github.com/dockwell/dockwell/internal/control/previews"
	"github.com/dockwell/dockwell/internal/control/services"
	"github.com/dockwell/dockwell/internal/control/settings"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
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

type fakeAgents map[string]resource.Agent

func (f fakeAgents) Agent(id string) (resource.Agent, bool) {
	a, ok := f[id]
	return a, ok
}

type noopIngress struct {
	mu     sync.Mutex
	routes map[resource.Ref]*resourcev1.Route
}

func (n *noopIngress) Observe(_ context.Context, ref resource.Ref) (*resourcev1.Route, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.routes[ref], nil
}
func (*noopIngress) Check(context.Context, resource.Ref, []resource.Desired) error { return nil }
func (*noopIngress) Judge(context.Context, resource.Ref, *resourcev1.Route, []resource.Desired) (*resource.IngressEffect, *resource.DomainCheck, error) {
	return nil, nil, nil
}

func (n *noopIngress) Apply(_ context.Context, ref resource.Ref, spec *resourcev1.Route, _ *resource.IngressEffect) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.routes == nil {
		n.routes = map[resource.Ref]*resourcev1.Route{}
	}
	if spec == nil {
		delete(n.routes, ref)
		return nil
	}
	n.routes[ref] = spec
	return nil
}

func (*noopIngress) Goes(context.Context, resource.Ref, []resource.Desired) *resource.RouteGoes {
	return nil
}

func (*noopIngress) Returning(context.Context, resource.Ref, *resourcev1.Route, []resource.Desired) []string {
	return nil
}
func (*noopIngress) Listening(context.Context, uint32) (string, bool) { return "", false }
func (*noopIngress) Verify(context.Context, resource.Ref) error       { return nil }
func (*noopIngress) Ready(context.Context) error                      { return nil }
func (n *noopIngress) ReadyKey() any                                  { return n }

type controlPreviewFixture struct {
	h         *previews.Handler
	ch        *changes.Handler
	svcH      *services.Handler
	evH       *events.Handler
	eng       *revision.Engine
	db        *store.DB
	engDocker *dockertest.Engine
	now       *time.Time
}

func setupControlPreviews(t *testing.T) *controlPreviewFixture {
	t.Helper()
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	if _, err := revision.Setup(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	cur := time.Now().UTC()
	now := &cur
	engDocker := dockertest.New(t)
	engDocker.Registry["nginx:1.27"] = dockertest.Image{Config: docker.Config{Cmd: []string{"nginx"}}}
	client := engDocker.Client()
	kept := &volume.Kept{}
	containers := container.Driver{Runtime: &container.Docker{Client: client, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1, Deleted: kept}}
	ing := &noopIngress{}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		return tx.CreateServer(ctx, store.Server{ID: "srv_1", Name: "srv-1", CreatedAt: cur, CertSerial: "s1", CertNotAfter: cur.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(
		&container.Driver{},
		&service.Driver{},
		&volume.Driver{},
		&network.Driver{},
		&route.Driver{Hash: routehash.Hash},
		variable.Type{},
		variable.SecretType{},
		dnsprovider.Type{},
		certificate.Type{},
	)
	keeper := secretstest.Keeper(db, kinds.With(scope.Types()...))
	agents := fakeAgents{
		"srv_1": resource.Local{
			Server: "srv_1",
			Values: keeper,
			Drivers: resource.NewRegistry(
				&containers,
				&service.Driver{Containers: containers},
				&volume.Driver{Runtime: &volume.Docker{Client: client, Kept: kept}},
				&network.Driver{Client: client},
				&route.Driver{Ingress: ing},
			),
		},
	}
	eng := revision.New(db, kinds, agents, keeper, slog.New(slog.DiscardHandler))
	eng.SetPreviewStorage(func(string) bool { return true })
	ch := changes.New(eng, nil, db, slog.New(slog.DiscardHandler))
	h := previews.New(ch, eng, db, slog.New(slog.DiscardHandler))
	h.Now = func() time.Time { return *now }
	svcH := services.New(ch, eng, db, keeper, slog.New(slog.DiscardHandler))
	evH := events.New(eng, db, slog.New(slog.DiscardHandler), time.Second)

	// Create default project + staging env + DNS provider + staging app service.
	var orgID string
	if err := db.View(ctx, func(tx *store.Tx) error {
		o, err := tx.Organization(ctx)
		orgID = o.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p1, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Setup project, staging, and DNS provider",
		Actor:   "admin",
		Edits: []revision.Edit{
			{Ref: resource.Ref{Kind: scope.ProjectKind, Scope: orgID, Name: "shop"}, Spec: &resourcev1.Project{}},
			{Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cf"}, Spec: &resourcev1.DnsProvider{
				Provider:     "cloudflare",
				Zones:        []string{"example.com"},
				ApiToken:     "test-token",
				EveryProject: true,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, p1.Change); err != nil {
		t.Fatal(err)
	}
	var projID string
	if err := db.View(ctx, func(tx *store.Tx) error {
		tr, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		p, err := tr.Project("shop")
		if err != nil {
			return err
		}
		projID = p.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p2, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Add staging env",
		Actor:   "admin",
		Edits:   []revision.Edit{{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: projID, Name: "staging"}, Spec: &resourcev1.Environment{}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, p2.Change); err != nil {
		t.Fatal(err)
	}
	var stagingID string
	if err := db.View(ctx, func(tx *store.Tx) error {
		tr, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		_, stg, err := tr.Resolve("shop", "staging")
		stagingID = stg.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p3, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Add staging web + volume",
		Actor:   "admin",
		Edits: []revision.Edit{
			{Ref: resource.Ref{Kind: volume.Kind, Scope: stagingID, Name: "data"}, Spec: &resourcev1.Volume{}, Servers: []string{"srv_1"}},
			{
				Ref: resource.Ref{Kind: service.Kind, Scope: stagingID, Name: "web"},
				Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image:  "nginx:1.27",
					Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/data"}},
				}}},
				Servers: []string{"srv_1"},
			},
			{Ref: resource.Ref{Kind: route.Kind, Scope: stagingID, Name: "web"}, Spec: &resourcev1.Route{Domain: "staging.example.com", Service: "web", Port: 80}, Servers: []string{"srv_1"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, p3.Change); err != nil {
		t.Fatal(err)
	}
	return &controlPreviewFixture{h: h, ch: ch, svcH: svcH, evH: evH, eng: eng, db: db, engDocker: engDocker, now: now}
}

func TestPreviewServiceEndToEndPolicyOpenLimitCloseReopenAndExpiry(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	h, svcH, evH, eng, db, engDocker, now := fx.h, fx.svcH, fx.evH, fx.eng, fx.db, fx.engDocker, fx.now

	// 1. PlanPreviewPolicy sets rules AND creates the zone's shared wildcard DnsCertificate in the same plan.
	polRes, err := h.PlanPreviewPolicy(ctx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Project:     "shop",
		Id:          "staging",
		Enabled:     true,
		Server:      "srv-1",
		Zone:        "preview.example.com",
		TtlDays:     3,
		MaxPreviews: 1,
		DnsProvider: "cf",
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy failed: %v", err)
	}
	if err := eng.Apply(ctx, polRes.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply policy plan failed: %v", err)
	}

	// Verify wildcard DnsCertificate was created in the same plan.
	if err := db.View(ctx, func(tx *store.Tx) error {
		certs, err := tx.ListKind(ctx, string(certificate.Kind))
		if err != nil {
			return err
		}
		found := false
		for _, c := range certs {
			var spec resourcev1.DnsCertificate
			if proto.Unmarshal(c.Spec, &spec) == nil && slices.Contains(spec.GetDomains(), "*.preview.example.com") && spec.GetDnsProvider() == "cf" {
				found = true
			}
		}
		if !found {
			t.Fatalf("wildcard DnsCertificate for *.preview.example.com was not created with policy")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify settings.Takeable refuses setting panel domain overlapping preview.example.com.
	if err := db.View(ctx, func(tx *store.Tx) error {
		for _, badPanel := range []string{"preview.example.com", "panel.preview.example.com", "example.com"} {
			if why, err := settings.Takeable(ctx, tx, badPanel); err != nil || why == "" {
				t.Errorf("settings.Takeable(%s) = (%q, %v), want refusal overlapping preview zone", badPanel, why, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Open preview 1 on branch feature/alpha -> apply -> active.
	open1, err := h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/alpha",
	}))
	if err != nil {
		t.Fatalf("OpenPreview 1 failed: %v", err)
	}
	if open1.Msg.GetPreview().GetGeneration() != 1 || open1.Msg.GetChange() == nil {
		t.Fatalf("OpenPreview 1 = %+v", open1.Msg)
	}
	if err := eng.Apply(ctx, open1.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply OpenPreview 1 failed: %v", err)
	}
	got1, err := h.GetPreview(ctx, connect.NewRequest(&dockwellv1.GetPreviewRequest{Id: open1.Msg.GetPreview().GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if got1.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_ACTIVE {
		t.Fatalf("preview 1 state = %v, want ACTIVE", got1.Msg.GetPreview().GetState())
	}

	// 3. DeployService directly on the preview service is refused.
	if _, err := svcH.DeployService(ctx, connect.NewRequest(&dockwellv1.DeployServiceRequest{
		Project:     "shop",
		Environment: got1.Msg.GetPreview().GetEnvironmentName(),
		Id:          "web",
	})); err == nil || !strings.Contains(err.Error(), "preview") {
		t.Errorf("DeployService on preview service = %v, want preview refusal", err)
	}

	// 4. Opening a 2nd preview while max_previews=1 waits with a clear waiting reason.
	open2, err := h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/beta",
	}))
	if err != nil {
		t.Fatalf("OpenPreview 2 (over limit) failed: %v", err)
	}
	if open2.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_WAITING || open2.Msg.GetPreview().GetWaitingReason() == "" || open2.Msg.GetChange() != nil {
		t.Fatalf("over-limit preview = %+v, want WAITING with reason and no change", open2.Msg)
	}

	// 5. Close preview 1 -> apply -> tombstone; reopening feature/alpha starts generation 2.
	close1, err := h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{
		Id: got1.Msg.GetPreview().GetId(),
	}))
	if err != nil {
		t.Fatalf("ClosePreview 1 failed: %v", err)
	}
	if !close1.Msg.GetChange().GetPlan().GetPreviewTeardown() || close1.Msg.GetChange().GetPlan().GetDestructive() {
		t.Fatalf("ClosePreview 1 plan = PreviewTeardown:%t Destructive:%t, want true, false",
			close1.Msg.GetChange().GetPlan().GetPreviewTeardown(), close1.Msg.GetChange().GetPlan().GetDestructive())
	}
	if err := eng.Apply(ctx, close1.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply ClosePreview 1 failed: %v", err)
	}
	got1After, err := h.GetPreview(ctx, connect.NewRequest(&dockwellv1.GetPreviewRequest{Id: got1.Msg.GetPreview().GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if got1After.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_CLOSED || got1After.Msg.GetPreview().GetClosedAt() == nil {
		t.Fatalf("closed preview = %+v, want CLOSED tombstone with closed_at", got1After.Msg.GetPreview())
	}

	// Delete the waiting preview 2 row (close it) so max_previews=1 allows reopening feature/alpha.
	if _, err := h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{Id: open2.Msg.GetPreview().GetId()})); err != nil {
		t.Fatal(err)
	}

	// Reopen feature/alpha -> generation 2!
	reopen1, err := h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/alpha",
	}))
	if err != nil {
		t.Fatalf("reopen feature/alpha failed: %v", err)
	}
	if reopen1.Msg.GetPreview().GetGeneration() != 2 {
		t.Fatalf("reopened generation = %d, want 2", reopen1.Msg.GetPreview().GetGeneration())
	}
	if err := eng.Apply(ctx, reopen1.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply reopen failed: %v", err)
	}

	// Sync state so DeployedAt & ExpiresAt (3 days) are populated, then advance clock 4 days and run ExpireOnce!
	if err := h.ExpireOnce(ctx); err != nil {
		t.Fatal(err)
	}
	volName := strings.ToLower(reopen1.Msg.GetPreview().GetEnvironmentId()) + "_data"
	if engDocker.Volume(volName) == nil {
		t.Fatalf("expected preview gen 2 volume %s to exist before expiry", volName)
	}

	*now = now.Add(4 * 24 * time.Hour)
	if err := h.ExpireOnce(ctx); err != nil {
		t.Fatalf("ExpireOnce failed: %v", err)
	}
	if engDocker.Volume(volName) != nil {
		t.Fatalf("preview gen 2 volume %s still exists after TTL expiry", volName)
	}
	expiredGot, err := h.GetPreview(ctx, connect.NewRequest(&dockwellv1.GetPreviewRequest{Id: reopen1.Msg.GetPreview().GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if expiredGot.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_EXPIRED {
		t.Fatalf("expired preview state = %v, want EXPIRED", expiredGot.Msg.GetPreview().GetState())
	}

	// ListPreviews excludes closed by default and includes tombstones with IncludeClosed=true.
	openList, err := h.ListPreviews(ctx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(openList.Msg.GetPreviews()) != 0 {
		t.Errorf("ListPreviews(open) = %d, want 0", len(openList.Msg.GetPreviews()))
	}
	allList, err := h.ListPreviews(ctx, connect.NewRequest(&dockwellv1.ListPreviewsRequest{Project: "shop", IncludeClosed: true}))
	if err != nil {
		t.Fatal(err)
	}
	if len(allList.Msg.GetPreviews()) != 3 {
		t.Errorf("ListPreviews(include_closed) = %d, want 3 tombstones", len(allList.Msg.GetPreviews()))
	}

	// Verify EVENT_KIND_PREVIEW audit events were recorded and readable via EventService.
	evRes, err := evH.ListEvents(ctx, connect.NewRequest(&dockwellv1.ListEventsRequest{
		Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_PREVIEW},
	}))
	if err != nil {
		t.Fatalf("ListEvents(EVENT_KIND_PREVIEW) failed: %v", err)
	}
	if len(evRes.Msg.GetEvents()) == 0 {
		t.Errorf("expected EVENT_KIND_PREVIEW audit events, got 0")
	}
}
