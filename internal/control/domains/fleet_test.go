// SPDX-License-Identifier: AGPL-3.0-only

package domains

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

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Serving a domain from every server takes the connected ones, and says of each
// other one why it doesn't serve: down, or waiting for its agent, as the server
// list says them, naming the domain, the server and its ID in that order, which
// the panel reads its words and its way to the server from (ADR 0120).
func TestConnectedServersAreIngressAndTheRestAreSaid(t *testing.T) {
	ref := resource.Ref{Kind: route.Kind, Scope: "env_01", Name: "www"}
	chosen, awaiting, notes := connectedIngress("app.example.com", ref, []*dockwellv1.Server{
		{Id: "srv_1", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_CONNECTED},
		{Id: "srv_2", Name: "web-2", Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE},
		{Id: "srv_3", Name: "cache-1", Connection: dockwellv1.Connection_CONNECTION_PENDING},
		{Id: "srv_4", Name: "web-4", Connection: dockwellv1.Connection_CONNECTION_CONNECTED},
	})
	if !slices.Equal(chosen, []string{"srv_1", "srv_4"}) {
		t.Errorf("ingress is %v, want the connected servers", chosen)
	}
	// Each one left out is awaited, so it's added once it connects.
	if !slices.Equal(awaiting, []string{"srv_2", "srv_3"}) {
		t.Errorf("awaiting %v, want the servers left out", awaiting)
	}
	if len(notes) != 2 {
		t.Fatalf("notes %v, want one for each server left out", notes)
	}
	for i, want := range []struct{ reason, server, id, says string }{
		{"fleet_ingress_away", "web-2", "srv_2", "web-2 is down, so it isn't ingress for app.example.com"},
		{"fleet_ingress_waiting", "cache-1", "srv_3", "cache-1 is waiting for its agent, so it isn't ingress for app.example.com"},
	} {
		n := notes[i]
		if n.Reason != want.reason || !slices.Equal(n.Names, []string{"app.example.com", want.server, want.id, "awaited"}) || n.Ref != ref {
			t.Errorf("note %d is %+v, want %s naming the domain, %s and %s", i, n, want.reason, want.server, want.id)
		}
		if !strings.HasPrefix(n.Message, want.says) {
			t.Errorf("note %d says %q, want it to start %q", i, n.Message, want.says)
		}
	}
}

// An ingress server that isn't connected is down, but one whose agent never
// connected is waiting for it, as Servers says, and Traffic path and the server's
// Fleet traffic word it so: never down (#1049, A2).
func TestAnIngressWaitingForItsAgentIsNotDown(t *testing.T) {
	broken := &dockwellv1.IngressStatus{Problem: dockwellv1.IngressProblem(1), Message: "caddy stopped"}
	pending := &dockwellv1.Server{Connection: dockwellv1.Connection_CONNECTION_PENDING}
	away := &dockwellv1.Server{Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE}
	live := &dockwellv1.Server{Connection: dockwellv1.Connection_CONNECTION_CONNECTED}
	failing := &dockwellv1.Server{Connection: dockwellv1.Connection_CONNECTION_CONNECTED, Ingress: broken}
	for _, c := range []struct {
		name          string
		srv           *dockwellv1.Server
		old, remotes  bool
		known, health bool
		want          dockwellv1.TrafficProblem
		message       string
	}{
		{name: "waiting", srv: pending, old: true, want: dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_WAITING_AGENT},
		{name: "down", srv: away, old: true, want: dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OFFLINE},
		{name: "old agent", srv: live, old: true, want: dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OLD_AGENT},
		{name: "ingress", srv: failing, want: dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_INGRESS, message: "caddy stopped"},
		{name: "remotes closed", srv: live, remotes: true, want: dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED},
		{name: "not serving", srv: live, known: true, want: dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_NOT_SERVING},
		{name: "serving", srv: live, known: true, health: true, want: dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED},
	} {
		got, message := ingressProblem(c.srv, c.old, c.remotes, c.known, c.health)
		if got != c.want || message != c.message {
			t.Errorf("%s: problem %v %q, want %v %q", c.name, got, message, c.want, c.message)
		}
	}
}

type fakeFleetBalancer struct {
	server string
	fn     func(ctx context.Context) (*agentv1.FleetStatusResult, error)
}

func (f *fakeFleetBalancer) BalancesFleet() bool { return true }
func (f *fakeFleetBalancer) PutFleet(context.Context, *agentv1.PutFleetCall) (uint64, error) {
	return 0, nil
}

func (f *fakeFleetBalancer) FleetStatus(ctx context.Context) (*agentv1.FleetStatusResult, error) {
	return f.fn(ctx)
}

type fakeFleetAgents struct {
	mu        sync.Mutex
	calls     map[string]int
	balancers map[string]func(ctx context.Context) (*agentv1.FleetStatusResult, error)
}

func (f *fakeFleetAgents) Connected() []string {
	out := make([]string, 0, len(f.balancers))
	for id := range f.balancers {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func (f *fakeFleetAgents) Balancer(server string) (fleetingress.Balancer, bool) {
	fn, ok := f.balancers[server]
	if !ok {
		return nil, false
	}
	return &fakeFleetBalancer{
		server: server,
		fn: func(ctx context.Context) (*agentv1.FleetStatusResult, error) {
			f.mu.Lock()
			f.calls[server]++
			f.mu.Unlock()
			return fn(ctx)
		},
	}, true
}

func (f *fakeFleetAgents) count(server string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[server]
}

// ListTrafficPaths reads routes once and asks each involved server's agent for
// status once per call, even across several fleet domains; a down server or a
// timed-out agent reads as unavailable without failing the rest, and callers
// scoped to a project see only that project's domains (#1049).
func TestListTrafficPathsBatchesServerStatusAndHandlesDownAndSlowAgents(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		logger := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(t.Context(), db, logger); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			for _, srv := range []struct{ id, name string }{
				{"srv_1", "web-1"},
				{"srv_2", "web-2"},
				{"srv_3", "web-3"},
			} {
				if err := tx.CreateServer(t.Context(), store.Server{ID: srv.id, Name: srv.name, CreatedAt: now, CertSerial: srv.id, CertNotAfter: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		kinds := resource.NewRegistry(&dnsprovider.Type{}, &service.Driver{}, &route.Driver{})
		e := revision.New(db, kinds, agents{}, secretstest.Keeper(db, kinds), logger)
		apply := func(summary string, edits ...revision.Edit) {
			t.Helper()
			p, err := e.Propose(t.Context(), revision.Proposal{Summary: summary, Actor: "usr_test", Edits: edits})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Apply(t.Context(), p.Change); err != nil {
				t.Fatal(err)
			}
		}
		loadTree := func() scope.Tree {
			var tr scope.Tree
			if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
				tr, err = scope.Load(t.Context(), tx)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return tr
		}
		orgID := loadTree().Organization.ID
		projA := loadTree().Projects[0].ID
		envA := loadTree().Projects[0].Environments[0].ID

		// Add a second project + environment to test project-scoped filtering.
		apply("Add second project", revision.Edit{
			Ref:  resource.Ref{Kind: scope.ProjectKind, Scope: orgID, Name: "other"},
			Spec: &resourcev1.Project{},
		})
		var projB, envB string
		for _, p := range loadTree().Projects {
			if p.Name == "other" {
				projB = p.ID
			}
		}
		apply("Add other env", revision.Edit{
			Ref:  resource.Ref{Kind: scope.EnvironmentKind, Scope: projB, Name: "prod"},
			Spec: &resourcev1.Environment{},
		})
		for _, p := range loadTree().Projects {
			if p.ID == projB {
				envB = p.Environments[0].ID
			}
		}

		svcEdit := func(env, name string, servers ...string) revision.Edit {
			return revision.Edit{
				Ref:     resource.Ref{Kind: service.Kind, Scope: env, Name: name},
				Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
				Servers: servers,
			}
		}
		fleetRouteEdit := func(env, name, domain, svc string, servers ...string) revision.Edit {
			return revision.Edit{
				Ref:     resource.Ref{Kind: route.Kind, Scope: env, Name: name},
				Spec:    &resourcev1.Route{Domain: domain, Service: svc, Port: 80, Fleet: &resourcev1.RouteFleet{}},
				Servers: servers,
			}
		}
		plainRouteEdit := func(env, name, domain, svc, srv string) revision.Edit {
			return revision.Edit{
				Ref:     resource.Ref{Kind: route.Kind, Scope: env, Name: name},
				Spec:    &resourcev1.Route{Domain: domain, Service: svc, Port: 80},
				Servers: []string{srv},
			}
		}

		apply("Create apps and routes",
			revision.Edit{
				Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cf"},
				Spec: &resourcev1.DnsProvider{
					Provider: "cloudflare",
					ApiToken: "tok_test_1234567890",
					Zones:    []string{"example.com"},
					Projects: []string{projA, projB},
				},
			},
			svcEdit(envA, "web", "srv_1", "srv_2"),
			svcEdit(envA, "api", "srv_2"),
			svcEdit(envB, "docs", "srv_1"),
			fleetRouteEdit(envA, "r-shop", "shop.example.com", "web", "srv_1", "srv_2", "srv_3"),
			fleetRouteEdit(envA, "r-blog", "blog.example.com", "web", "srv_1", "srv_2", "srv_3"),
			fleetRouteEdit(envA, "r-api", "api.example.com", "api", "srv_1", "srv_2"),
			plainRouteEdit(envA, "r-plain", "plain.example.com", "web", "srv_1"),
			fleetRouteEdit(envB, "r-other", "other.example.com", "docs", "srv_1", "srv_2"),
		)

		fa := &fakeFleetAgents{
			calls: map[string]int{},
			balancers: map[string]func(ctx context.Context) (*agentv1.FleetStatusResult, error){
				"srv_1": func(context.Context) (*agentv1.FleetStatusResult, error) {
					return &agentv1.FleetStatusResult{
						Upstreams: []*agentv1.FleetUpstreamStatus{
							{Environment: envA, Name: "r-shop", ServerId: "srv_1", Sampled: 60},
							{Environment: envA, Name: "r-shop", ServerId: "srv_2", Sampled: 40},
							{Environment: envA, Name: "r-blog", ServerId: "srv_1", Sampled: 10},
							{Environment: envA, Name: "r-api", ServerId: "srv_2", Sampled: 25},
						},
					}, nil
				},
				// srv_2 hangs until statusWait expires; it must not fail srv_1 or the RPC.
				"srv_2": func(ctx context.Context) (*agentv1.FleetStatusResult, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			},
		}

		h := New(kinds, db, reports{}, nil, logger)
		h.statusTimeout = 50 * time.Millisecond
		h.Fleet = &fleetingress.View{
			Keeper: &fleetingress.Keeper{Agents: fa},
			Servers: func() []*dockwellv1.Server {
				return []*dockwellv1.Server{
					{Id: "srv_1", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_CONNECTED},
					{Id: "srv_2", Name: "web-2", Connection: dockwellv1.Connection_CONNECTION_CONNECTED},
					{Id: "srv_3", Name: "web-3", Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE},
				}
			},
		}

		res, err := h.ListTrafficPaths(t.Context(), connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatalf("ListTrafficPaths failed: %v", err)
		}
		var gotDomains []string
		byDomain := map[string]*dockwellv1.TrafficPath{}
		for _, p := range res.Msg.GetPaths() {
			gotDomains = append(gotDomains, p.GetDomain())
			byDomain[p.GetDomain()] = p
		}
		wantDomains := []string{"api.example.com", "blog.example.com", "other.example.com", "shop.example.com"}
		if !slices.Equal(gotDomains, wantDomains) {
			t.Fatalf("domains = %v, want %v (plain.example.com must be excluded)", gotDomains, wantDomains)
		}
		// Crucial H3 invariant: exactly ONE Status call per connected server per request across all 4 fleet domains.
		if fa.count("srv_1") != 1 || fa.count("srv_2") != 1 || fa.count("srv_3") != 0 {
			t.Errorf("Status calls = srv_1:%d srv_2:%d srv_3:%d, want 1, 1, 0", fa.count("srv_1"), fa.count("srv_2"), fa.count("srv_3"))
		}

		shop := byDomain["shop.example.com"]
		if shop.GetEnvironmentId() != envA {
			t.Errorf("shop environment_id = %q, want %q", shop.GetEnvironmentId(), envA)
		}
		if len(shop.GetIngress()) != 3 {
			t.Fatalf("shop ingress len = %d, want 3", len(shop.GetIngress()))
		}
		// srv_1 answered and carried 100% of sampled traffic; srv_2 timed out cleanly; srv_3 is down.
		if !shop.GetIngress()[0].GetHealthy() || shop.GetIngress()[0].GetShare() != 1.0 {
			t.Errorf("shop srv_1 ingress = %+v, want healthy with share 1.0", shop.GetIngress()[0])
		}
		if shop.GetIngress()[2].GetProblem() != dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OFFLINE || !shop.GetIngress()[2].GetStale() {
			t.Errorf("shop srv_3 ingress = %+v, want OFFLINE + stale", shop.GetIngress()[2])
		}
		// Replicas for shop got 0.6 and 0.4 from srv_1's upstream samples.
		if len(shop.GetReplicas()) != 2 || shop.GetReplicas()[0].GetShare() != 0.6 || shop.GetReplicas()[1].GetShare() != 0.4 {
			t.Errorf("shop replica shares = %+v, want 0.6 and 0.4", shop.GetReplicas())
		}

		// Filtering by environment + service returns only that service's fleet domains
		// and does not query unrelated servers (srv_3 is not on api.example.com).
		apiRes, err := h.ListTrafficPaths(t.Context(), connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{
			Environment: envA,
			Service:     "api",
		}))
		if err != nil {
			t.Fatalf("filtered ListTrafficPaths failed: %v", err)
		}
		if len(apiRes.Msg.GetPaths()) != 1 || apiRes.Msg.GetPaths()[0].GetDomain() != "api.example.com" {
			t.Fatalf("filtered paths = %v, want [api.example.com]", apiRes.Msg.GetPaths())
		}
		if fa.count("srv_1") != 2 || fa.count("srv_2") != 2 {
			t.Errorf("after filtered call, Status calls = srv_1:%d srv_2:%d, want 2, 2", fa.count("srv_1"), fa.count("srv_2"))
		}

		// Service without environment is invalid.
		if _, err := h.ListTrafficPaths(t.Context(), connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{Service: "api"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("service without env err = %v, want InvalidArgument", err)
		}

		// Project-scoped caller sees only their project's fleet domains.
		projACtx := place.WithCaller(t.Context(), place.Caller{
			UserID: "usr_viewer",
			Grants: []store.Grant{{ProjectID: projA, Role: store.RoleViewer}},
		})
		scopedRes, err := h.ListTrafficPaths(projACtx, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatalf("scoped ListTrafficPaths failed: %v", err)
		}
		var scopedDomains []string
		for _, p := range scopedRes.Msg.GetPaths() {
			scopedDomains = append(scopedDomains, p.GetDomain())
		}
		wantScoped := []string{"api.example.com", "blog.example.com", "shop.example.com"}
		if !slices.Equal(scopedDomains, wantScoped) {
			t.Errorf("scoped domains = %v, want %v", scopedDomains, wantScoped)
		}
	})
}

type moveRenewalErrCloudflare struct {
	CloudflareChecker
	view *publish.MoveView
	err  error
}

func (f moveRenewalErrCloudflare) MoveStatus(context.Context, string, bool, bool) (*publish.MoveView, error) {
	return f.view, nil
}

func (f moveRenewalErrCloudflare) MoveRenewal(context.Context, *publish.MoveView, string, string, string, *resourcev1.Route) (*publish.MoveRenewal, error) {
	return nil, f.err
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (*captureLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (c *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *captureLogHandler) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *captureLogHandler) WithGroup(string) slog.Handler      { return c }

type nopPublisher struct{}

func (nopPublisher) Plan(context.Context, string, []revision.PublishRoute, []revision.PublishProvider) (map[resource.Ref][]resource.Step, error) {
	return nil, nil
}

func (nopPublisher) Apply(context.Context, string, revision.PublishRoute, resource.ProviderStep) (string, error) {
	return "", nil
}

// ADR 0138, section 8, part d1 (K3): a store or decode error reading the moving
// domain's certificate renewal line logs a warning and leaves only that line out
// so Traffic path still loads with Finish, Cancel and Check again available.
func TestGetTrafficPathLogsAndOmitsMoveRenewalError(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		logs := &captureLogHandler{}
		logger := slog.New(logs)
		if _, err := revision.Setup(t.Context(), db, logger); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.CreateServer(t.Context(), store.Server{ID: "srv_1", Name: "web-1", CreatedAt: now, CertSerial: "srv_1", CertNotAfter: now})
		}); err != nil {
			t.Fatal(err)
		}
		kinds := resource.NewRegistry(&dnsprovider.Type{}, &service.Driver{}, &route.Driver{})
		e := revision.New(db, kinds, agents{}, secretstest.Keeper(db, kinds), logger)
		e.SetPublisher(nopPublisher{})
		var tr scope.Tree
		if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
			tr, err = scope.Load(t.Context(), tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		orgID := tr.Organization.ID
		projID := tr.Projects[0].ID
		envID := tr.Projects[0].Environments[0].ID

		p, err := e.Propose(t.Context(), revision.Proposal{
			Summary: "Create moving fleet domain",
			Actor:   "usr_test",
			Edits: []revision.Edit{
				{
					Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cf"},
					Spec: &resourcev1.DnsProvider{
						Provider: dnsprovider.Cloudflare,
						ApiToken: "tok_cf_1234567890",
						Zones:    []string{"example.com"},
						Projects: []string{projID},
					},
				},
				{
					Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "hz"},
					Spec: &resourcev1.DnsProvider{
						Provider: dnsprovider.Hetzner,
						ApiToken: "tok_hz_1234567890",
						Zones:    []string{"example.com"},
						Projects: []string{projID},
					},
				},
				{
					Ref:     resource.Ref{Kind: service.Kind, Scope: envID, Name: "web"},
					Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
					Servers: []string{"srv_1"},
				},
				{
					Ref: resource.Ref{Kind: route.Kind, Scope: envID, Name: "r-app"},
					Spec: &resourcev1.Route{
						Domain:  "app.example.com",
						Service: "web",
						Port:    80,
						Fleet:   &resourcev1.RouteFleet{},
						Publish: &resourcev1.RoutePublish{
							Provider: "cf",
							Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
							Move: &resourcev1.RouteDnsMove{
								Provider: "hz",
								Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
							},
						},
					},
					Servers: []string{"srv_1"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Apply(t.Context(), p.Change); err != nil {
			t.Fatal(err)
		}

		h := New(kinds, db, reports{}, nil, logger)
		h.Fleet = &fleetingress.View{
			Keeper: &fleetingress.Keeper{Agents: &fakeFleetAgents{calls: map[string]int{}}},
			Servers: func() []*dockwellv1.Server {
				return []*dockwellv1.Server{{Id: "srv_1", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_CONNECTED}}
			},
		}
		h.Cloudflare = moveRenewalErrCloudflare{
			view: &publish.MoveView{
				Move: store.DNSProviderMove{
					Domain:           "app.example.com",
					FromProvider:     "cf",
					FromProviderKind: dnsprovider.Cloudflare,
					FromZone:         "example.com",
					ToProvider:       "hz",
					ToProviderKind:   dnsprovider.Hetzner,
					ToZone:           "example.com",
					ToWay:            int32(resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS),
					Phase:            store.DNSMoveVerified,
				},
				CanFinish: true,
				CanCancel: true,
			},
			err: errors.New("decode destination spec: corrupt sealed key"),
		}

		res, err := h.GetTrafficPath(t.Context(), connect.NewRequest(&dockwellv1.GetTrafficPathRequest{
			Domain:       "app.example.com",
			CheckDnsMove: true,
		}))
		if err != nil {
			t.Fatalf("GetTrafficPath must still load when MoveRenewal fails, got: %v", err)
		}
		dm := res.Msg.GetPath().GetDnsMove()
		if dm == nil {
			t.Fatal("DnsMove = nil, want active move view")
		}
		if dm.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED || !dm.GetCanFinish() || !dm.GetCanCancel() {
			t.Fatalf("DnsMove actions = phase=%v canFinish=%v canCancel=%v, want VERIFIED with Finish and Cancel intact", dm.GetPhase(), dm.GetCanFinish(), dm.GetCanCancel())
		}
		if dm.GetCertificateRenewal() != nil {
			t.Fatalf("CertificateRenewal = %+v, want nil when MoveRenewal errors", dm.GetCertificateRenewal())
		}

		logs.mu.Lock()
		defer logs.mu.Unlock()
		foundWarn := false
		for _, rec := range logs.records {
			if rec.Level != slog.LevelWarn {
				continue
			}
			var gotDomain, gotErr string
			rec.Attrs(func(a slog.Attr) bool {
				switch a.Key {
				case "domain":
					gotDomain = a.Value.String()
				case "error":
					gotErr = a.Value.String()
				}
				return true
			})
			if gotDomain == "app.example.com" && strings.Contains(gotErr, "corrupt sealed key") {
				foundWarn = true
				break
			}
		}
		if !foundWarn {
			t.Fatalf("expected warning log with domain=app.example.com and error; got %d records", len(logs.records))
		}
	})
}

func TestTrafficPathShowsEditedReceiptDuringAndOutsideAMove(t *testing.T) {
	h := &Handler{}
	plan := &trafficDomainPlan{cfRecords: []store.CloudflareRecord{
		{Provider: "cloudflare", Type: "A", Content: "192.0.2.1", State: store.CloudflareChanged},
		{Provider: "cloudflare", Type: "A", Content: "192.0.2.2", State: store.CloudflareWithdrawn},
	}}
	for _, entry := range []*dockwellv1.TrafficEntry{
		h.trafficEntryFromRecords(plan, nil, nil, nil),
		h.trafficEntryForProvider(plan, plan.cfRecords, "cloudflare", "cloudflare", "example.com", false, nil, nil, true, nil, false),
	} {
		if len(entry.Records) != 2 || !entry.Records[0].ExternallyEdited || entry.Records[0].Withdrawn || entry.Records[1].ExternallyEdited || !entry.Records[1].Withdrawn {
			t.Errorf("Traffic path lost the distinction between an edit and a health withdrawal: %v", entry.Records)
		}
	}
}
