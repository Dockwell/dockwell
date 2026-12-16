// SPDX-License-Identifier: AGPL-3.0-only

package previews_test

import (
	"context"
	"errors"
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
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/events"
	"github.com/dockwell/dockwell/internal/control/place"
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
	"github.com/dockwell/dockwell/internal/secrets"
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
	keeper    *secrets.Keeper
	engDocker *dockertest.Engine
	now       *testClock
}

func setupControlPreviews(t *testing.T) *controlPreviewFixture {
	t.Helper()
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	if _, err := revision.Setup(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	cur := time.Now().UTC()
	now := &testClock{t: cur}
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
	h.Now = func() time.Time { return now.Get() }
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
	return &controlPreviewFixture{h: h, ch: ch, svcH: svcH, evH: evH, eng: eng, db: db, keeper: keeper, engDocker: engDocker, now: now}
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

	// A viewer can wake a visible preview, but only a source editor can
	// put it to sleep. This fixture has no live agent stream.
	preview := got1.Msg.GetPreview()
	viewer := place.WithCaller(ctx, place.Caller{Grants: []store.Grant{{ProjectID: preview.GetProjectId(), Role: store.RoleViewer}}})
	if _, err := h.SleepPreview(viewer, connect.NewRequest(&dockwellv1.SleepPreviewRequest{Id: preview.GetId()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer sleep: %v", err)
	}
	if _, err := h.WakePreview(viewer, connect.NewRequest(&dockwellv1.WakePreviewRequest{Id: preview.GetId(), StartStopped: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer tried to override a person's stop: %v", err)
	}
	wake := connect.NewRequest(&dockwellv1.WakePreviewRequest{Id: preview.GetId()})
	if _, err := h.WakePreview(viewer, wake); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("viewer wake: %v", err)
	}
	if _, err := h.WakePreview(place.WithCaller(ctx, place.Caller{}), wake); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("wake outside project: %v", err)
	}

	// 3. DeployService directly on the preview service is refused.
	if _, err := svcH.DeployService(ctx, connect.NewRequest(&dockwellv1.DeployServiceRequest{
		Project:     "shop",
		Environment: got1.Msg.GetPreview().GetEnvironmentName(),
		Id:          "web",
	})); err == nil || !strings.Contains(err.Error(), "preview") {
		t.Errorf("DeployService on preview service = %v, want preview refusal", err)
	}

	// 4. M5: Opening a 2nd preview while max_previews=1 is refused with FailedPrecondition
	// naming the limit and how to free a slot, and saves NO waiting row.
	if _, err := h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/beta",
	})); err == nil {
		t.Fatal("OpenPreview 2 (over limit) succeeded; want FailedPrecondition refusal")
	} else if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "limit 1") || !strings.Contains(err.Error(), "Close an existing preview") {
		t.Fatalf("OpenPreview 2 (over limit) = %v (code %v), want CodeFailedPrecondition naming limit 1 and how to free a slot", err, connect.CodeOf(err))
	}

	// 5. Close preview 1 -> apply -> tombstone; opening another preview succeeds
	// immediately with no waiting row left behind.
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

	// Open a fresh preview C (succeeds immediately after A closed, proving B did not block the slot).
	openC, err := h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/gamma",
	}))
	if err != nil {
		t.Fatalf("OpenPreview C after closing A failed: %v", err)
	}
	if err := eng.Apply(ctx, openC.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply OpenPreview C failed: %v", err)
	}
	closeC, err := h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{
		Id: openC.Msg.GetPreview().GetId(),
	}))
	if err != nil {
		t.Fatalf("ClosePreview C failed: %v", err)
	}
	if err := eng.Apply(ctx, closeC.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply ClosePreview C failed: %v", err)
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

	now.Set(now.Add(4 * 24 * time.Hour))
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
		t.Errorf("ListPreviews(include_closed) = %d, want 3 tombstones (A, C, A-gen2; refused B was not saved)", len(allList.Msg.GetPreviews()))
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

func enableStagingPreviewPolicy(t *testing.T, fx *controlPreviewFixture, maxPreviews, ttlDays uint32) {
	t.Helper()
	ctx := t.Context()
	polRes, err := fx.h.PlanPreviewPolicy(ctx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Project:     "shop",
		Id:          "staging",
		Enabled:     true,
		Server:      "srv-1",
		Zone:        "preview.example.com",
		TtlDays:     ttlDays,
		MaxPreviews: maxPreviews,
		DnsProvider: "cf",
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy failed: %v", err)
	}
	if err := fx.eng.Apply(ctx, polRes.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply policy plan failed: %v", err)
	}
}

// M1: Closing a preview before its open change applies discards the pending
// change, and even a racing Apply against a closed/expired preview row is
// refused inside the commit transaction.
func TestPreviewCloseBeforeApplyDiscardsAndRefusesLateCommit(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	enableStagingPreviewPolicy(t, fx, 5, 3)

	// Part 1: Open, close before applying -> open change is discarded and Apply fails.
	open1, err := fx.h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/close-early",
	}))
	if err != nil {
		t.Fatal(err)
	}
	openChangeID := open1.Msg.GetChange().GetId()
	close1, err := fx.h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{
		Id: open1.Msg.GetPreview().GetId(),
	}))
	if err != nil {
		t.Fatalf("ClosePreview before apply failed: %v", err)
	}
	if close1.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_CLOSED {
		t.Fatalf("state after early close = %v, want CLOSED", close1.Msg.GetPreview().GetState())
	}
	if err := fx.eng.Apply(ctx, openChangeID); err == nil {
		t.Fatal("Apply of discarded open change succeeded; want refusal")
	}

	// Part 2: Commit-transaction guard — even if a pending open change wasn't
	// discarded (race), committing it when the preview row is closed/expired fails.
	open2, err := fx.h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/race-close",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.db.Update(ctx, func(tx *store.Tx) error {
		rec, err := tx.GetPreview(ctx, open2.Msg.GetPreview().GetId())
		if err != nil {
			return err
		}
		closedAt := fx.now.UTC()
		rec.State = store.PreviewClosed
		rec.CloseReason = "closed"
		rec.ClosedAt = &closedAt
		return tx.UpdatePreview(ctx, rec)
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(ctx, open2.Msg.GetChange().GetId()); !errors.Is(err, revision.ErrStale) {
		t.Fatalf("Apply racing against closed preview = %v, want ErrStale refusal inside commit tx", err)
	}
}

// M2: A blocked expiry plans ONE teardown change even if ExpireOnce runs three
// times, and applying that teardown marks the preview EXPIRED (never ACTIVE).
func TestPreviewBlockedExpiryPlansOnceAndApplyMarksExpired(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	enableStagingPreviewPolicy(t, fx, 5, 3)

	openRes, err := fx.h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/blocked-exp",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(ctx, openRes.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	// Sync to ACTIVE so DeployedAt/ExpiresAt are set.
	if err := fx.h.ExpireOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// Hand-add a volume inside the preview environment (breaking provenance).
	envID := openRes.Msg.GetPreview().GetEnvironmentId()
	if err := fx.db.Revise(ctx, func(tx *store.RevisionTx) error {
		raw, err := proto.Marshal(&resourcev1.Volume{})
		if err != nil {
			return err
		}
		sealed, err := fx.keeper.Seal(ctx, tx.Tx, store.InRevision("vol_hand_added", string(volume.Kind), 1), raw)
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{
			ID: "chg_hand_vol", Summary: "hand volume", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: fx.now.Get(),
		}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{
			ID: "vol_hand_added", Kind: string(volume.Kind), Scope: envID, Name: "hand-added", Spec: sealed, Change: "chg_hand_vol", Position: 1, At: fx.now.Get(),
		}); err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, "vol_hand_added", 1, []string{"srv_1"}, fx.now.Get())
	}); err != nil {
		t.Fatal(err)
	}
	fx.engDocker.AddVolume(docker.Volume{Name: strings.ToLower(envID) + "_hand-added", Driver: "local"})

	// Advance clock past TTL and run ExpireOnce THREE times.
	fx.now.Set(fx.now.Add(4 * 24 * time.Hour))
	var firstChangeID string
	for i := range 3 {
		if err := fx.h.ExpireOnce(ctx); err != nil {
			t.Fatalf("ExpireOnce #%d failed: %v", i+1, err)
		}
		got, err := fx.h.GetPreview(ctx, connect.NewRequest(&dockwellv1.GetPreviewRequest{Id: openRes.Msg.GetPreview().GetId()}))
		if err != nil {
			t.Fatal(err)
		}
		p := got.Msg.GetPreview()
		if p.GetState() != dockwellv1.PreviewState_PREVIEW_STATE_WAITING {
			t.Fatalf("run #%d: state = %v, want WAITING (teardown_blocked)", i+1, p.GetState())
		}
		if p.GetChangeId() == "" || p.GetChangeId() == openRes.Msg.GetChange().GetId() {
			t.Fatalf("run #%d: expected teardown change ID, got %q", i+1, p.GetChangeId())
		}
		if firstChangeID == "" {
			firstChangeID = p.GetChangeId()
		} else if p.GetChangeId() != firstChangeID {
			t.Fatalf("run #%d planned a second teardown change %s (already had %s)", i+1, p.GetChangeId(), firstChangeID)
		}
	}

	// Verify a person applying that blocked teardown transitions the preview to EXPIRED (never ACTIVE).
	if err := fx.eng.Apply(ctx, firstChangeID); err != nil {
		t.Fatalf("person apply of blocked teardown failed: %v", err)
	}
	after, err := fx.h.GetPreview(ctx, connect.NewRequest(&dockwellv1.GetPreviewRequest{Id: openRes.Msg.GetPreview().GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if after.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_EXPIRED {
		t.Fatalf("state after applying blocked expiry teardown = %v, want EXPIRED", after.Msg.GetPreview().GetState())
	}
}

// M3: Forged preview fields, direct edits, drift adoption, and service rollback
// are refused when sent through the public API handlers (ProposeChange,
// Engine.Adopt, and RollBackService).
func TestPreviewAPIRefusesForgedFieldsDirectEditsAdoptAndRollback(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	enableStagingPreviewPolicy(t, fx, 5, 3)

	openRes, err := fx.h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/api-guards",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(ctx, openRes.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	// Update staging web's plain env so RedeployPreview creates revision 2 of
	// preview service `web`, allowing RollBackService to reach the preview guard.
	var stagingID string
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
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
	bumpPlan, err := fx.eng.Propose(ctx, revision.Proposal{
		Summary: "Bump staging command",
		Actor:   "admin",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: service.Kind, Scope: stagingID, Name: "web"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image:   "nginx:1.27",
					Command: []string{"nginx", "-g", "daemon off;"},
					Mounts:  []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/data"}},
				}},
			},
			Servers: []string{"srv_1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(ctx, bumpPlan.Change); err != nil {
		t.Fatal(err)
	}
	redeployRes, err := fx.h.RedeployPreview(ctx, connect.NewRequest(&dockwellv1.RedeployPreviewRequest{
		Id: openRes.Msg.GetPreview().GetId(),
	}))
	if err != nil {
		t.Fatalf("RedeployPreview failed: %v", err)
	}
	if err := fx.eng.Apply(ctx, redeployRes.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply RedeployPreview failed: %v", err)
	}

	envID := openRes.Msg.GetPreview().GetEnvironmentId()
	envName := openRes.Msg.GetPreview().GetEnvironmentName()
	authedCtx := authapi.As(ctx, auth.Client{}, auth.Principal{User: store.User{ID: "usr_alice", Email: "alice@example.com"}})

	// 1. ProposeChange with forged Environment.preview is refused.
	if _, err := fx.ch.ProposeChange(authedCtx, connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "forged preview env",
		Edits: []*dockwellv1.Edit{{
			Resource: &dockwellv1.ResourceRef{Kind: string(scope.EnvironmentKind), Scope: "shop", Name: "forged"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{
				Preview: &resourcev1.PreviewSource{Branch: "main", Generation: 1},
			}}},
		}},
	})); err == nil || connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("ProposeChange(forged Environment.preview) = %v, want CodeInvalidArgument", err)
	}

	// 2. ProposeChange with direct edit inside preview environment is refused.
	if _, err := fx.ch.ProposeChange(authedCtx, connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "direct edit in preview",
		Edits: []*dockwellv1.Edit{{
			Project:  "shop",
			Resource: &dockwellv1.ResourceRef{Kind: string(variable.VariableKind), Scope: envName, Name: "HACK"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Variable{Variable: &resourcev1.Variable{Value: "1"}}},
		}},
	})); err == nil || !strings.Contains(err.Error(), "Redeploy or Close the preview instead") {
		t.Errorf("ProposeChange(direct edit in preview) = %v, want refusal with Redeploy or Close guidance", err)
	}

	// 3. RollBackService on a preview service is refused with Redeploy or Close guidance.
	if _, err := fx.svcH.RollBackService(authedCtx, connect.NewRequest(&dockwellv1.RollBackServiceRequest{
		Project:     "shop",
		Environment: envName,
		Id:          "web",
		Revision:    1,
	})); err == nil || !strings.Contains(err.Error(), "Redeploy or Close the preview instead") {
		t.Errorf("RollBackService on preview service = %v, want refusal with Redeploy or Close guidance", err)
	}

	// 4. Drift adoption (Adopt) on a preview service is refused with Redeploy or Close guidance.
	if _, err := fx.eng.Adopt(ctx, revision.Drift{
		Server: "srv_1",
		Ref:    resource.Ref{Kind: service.Kind, Scope: envID, Name: "web"},
		Observed: &resourcev1.Service{
			Preview: true,
			Runs:    &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}},
		},
	}, revision.By{Actor: "alice", Via: revision.ViaAPI}); err == nil || !strings.Contains(err.Error(), "Redeploy or Close the preview instead") {
		t.Errorf("Adopt on preview service = %v, want refusal with Redeploy or Close guidance", err)
	}
}

// A redeploy of a preview that is being torn down is refused, so it can't
// replace the teardown change and leave the preview running with no way to
// close it.
func TestPreviewRedeployRefusedWhileClosing(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	enableStagingPreviewPolicy(t, fx, 2, 7)

	open1, err := fx.h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/redeploy-closing",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(ctx, open1.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.ExpireOnce(ctx); err != nil {
		t.Fatal(err)
	}
	id := open1.Msg.GetPreview().GetId()
	closeRes, err := fx.h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{Id: id}))
	if err != nil {
		t.Fatal(err)
	}
	if closeRes.Msg.GetPreview().GetState() != dockwellv1.PreviewState_PREVIEW_STATE_CLOSING {
		t.Fatalf("state after close = %v, want CLOSING", closeRes.Msg.GetPreview().GetState())
	}
	teardownID := closeRes.Msg.GetChange().GetId()

	for _, state := range []string{store.PreviewClosing, store.PreviewTeardownBlocked} {
		if err := fx.db.Update(ctx, func(tx *store.Tx) error {
			rec, err := tx.GetPreview(ctx, id)
			if err != nil {
				return err
			}
			rec.State = state
			return tx.UpdatePreview(ctx, rec)
		}); err != nil {
			t.Fatal(err)
		}
		_, err := fx.h.RedeployPreview(ctx, connect.NewRequest(&dockwellv1.RedeployPreviewRequest{Id: id}))
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "being torn down") {
			t.Fatalf("RedeployPreview while %s = %v, want FailedPrecondition saying it is being torn down", state, err)
		}
		var rec store.Preview
		if err := fx.db.View(ctx, func(tx *store.Tx) error {
			var gerr error
			rec, gerr = tx.GetPreview(ctx, id)
			return gerr
		}); err != nil {
			t.Fatal(err)
		}
		if rec.ChangeID != teardownID {
			t.Fatalf("change after refused redeploy while %s = %q, want the teardown %q kept", state, rec.ChangeID, teardownID)
		}
	}
}

func TestPreviewPolicyWarnsAboutAllocation(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	var env scope.Environment
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		_, env, err = tree.Resolve("shop", "staging")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p, err := fx.eng.Propose(ctx, revision.Proposal{Summary: "Add another service", Actor: "admin", Edits: []revision.Edit{{
		Ref:     resource.Ref{Kind: service.Kind, Scope: env.ID, Name: "worker"},
		Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27", Resources: &resourcev1.Resources{Memory: "1G"}}}},
		Servers: []string{"srv_1"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(ctx, p.Change); err != nil {
		t.Fatal(err)
	}
	resp, err := fx.h.PlanPreviewPolicy(ctx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Project: "shop", Id: "staging", Enabled: true, Server: "srv-1", Zone: "preview.example.com", DnsProvider: "cf", MemoryGib: 1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	notes := resp.Msg.GetChange().GetPlan().GetNotes()
	for _, n := range notes {
		if n.GetReason() == "preview_over_budget" && strings.Contains(n.GetMessage(), "1.5 GiB") {
			return
		}
	}
	t.Fatalf("missing warning about allocation: %v", notes)
}
