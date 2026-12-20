// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// traceStand is an install with two projects, three servers and the routes a
// trace walks: a fleet domain on web-1 and web-2, its paths behind a password,
// an address rule and a rate limit, a domain answering only /api, a domain on one
// server, redirects into and out of the caller's project, and a chain of five.
type traceStand struct {
	h            *Handler
	db           *store.DB
	projA, projB string
	envA, envB   string
	servers      []*dockwellv1.Server
	clock        time.Time
	// What public DNS answers, by name, and whether conclusively.
	answers    map[string]map[string]uint32
	conclusive bool
	guarded    bool
	reads      atomic.Int64
	// Each server's fleet status, and how many times an agent was asked.
	status  map[string]func(context.Context) (*agentv1.FleetStatusResult, error)
	asked   atomic.Int64
	serving map[string]bool
	mesh    *dockwellv1.GetServerMeshResponse
	mu      sync.Mutex
	// apply plans and applies edits on the stand's engine.
	apply func(edits ...revision.Edit)
	org   string
	// The stand's engine, its agents and its kinds, for a join's plans (ADR 0145).
	eng    *revision.Engine
	agents *answeringAgents
	kinds  *resource.Registry
}

func (s *traceStand) now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clock
}

func (s *traceStand) advance(d time.Duration) {
	s.mu.Lock()
	s.clock = s.clock.Add(d)
	s.mu.Unlock()
}

// answeringAgents are agents that answer HTTP-01 challenges, as a domain whose
// records you keep asks of its servers (ADR 0143), but for a server a test has
// taken offline or whose agent doesn't answer.
type answeringAgents struct {
	mu       sync.Mutex
	offline  map[string]bool
	noAnswer map[string]bool
}

func (a *answeringAgents) Agent(id string) (resource.Agent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.offline[id] {
		return nil, false
	}
	if a.noAnswer[id] {
		return anAgent{}, true
	}
	return answeringAgent{}, true
}

type traceAgents struct{ s *traceStand }

func (a traceAgents) Connected() []string { return []string{"srv_1", "srv_2", "srv_3"} }
func (a traceAgents) Balancer(server string) (fleetingress.Balancer, bool) {
	fn, ok := a.s.status[server]
	if !ok {
		return nil, false
	}
	return &fakeFleetBalancer{server: server, fn: func(ctx context.Context) (*agentv1.FleetStatusResult, error) {
		a.s.asked.Add(1)
		return fn(ctx)
	}}, true
}

func newTraceStand(t *testing.T, b store.Backend) *traceStand {
	t.Helper()
	db, _ := storetest.Open(t, b)
	logger := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		for _, srv := range []string{"srv_1", "srv_2", "srv_3"} {
			if err := tx.CreateServer(t.Context(), store.Server{ID: srv, Name: srv, CreatedAt: now, CertSerial: srv, CertNotAfter: now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(&dnsprovider.Type{}, &service.Driver{}, &route.Driver{}, certificate.Type{}, &host.Driver{})
	agents := &answeringAgents{offline: map[string]bool{}, noAnswer: map[string]bool{}}
	e := revision.New(db, kinds, agents, secretstest.Keeper(db, kinds), logger)
	apply := func(edits ...revision.Edit) {
		t.Helper()
		p, err := e.Propose(t.Context(), revision.Proposal{Summary: "stand", Actor: "usr_test", Edits: edits})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Apply(t.Context(), p.Change); err != nil {
			t.Fatal(err)
		}
	}
	tree := func() scope.Tree {
		var tr scope.Tree
		if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
			tr, err = scope.Load(t.Context(), tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	s := &traceStand{db: db, clock: now, conclusive: true, guarded: true, answers: map[string]map[string]uint32{}, serving: map[string]bool{}, apply: apply, eng: e, agents: agents, kinds: kinds}
	org := tree().Organization.ID
	s.org = org
	s.projA, s.envA = tree().Projects[0].ID, tree().Projects[0].Environments[0].ID
	apply(revision.Edit{Ref: resource.Ref{Kind: scope.ProjectKind, Scope: org, Name: "other"}, Spec: &resourcev1.Project{}})
	for _, p := range tree().Projects {
		if p.Name == "other" {
			s.projB = p.ID
		}
	}
	apply(revision.Edit{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: s.projB, Name: "prod"}, Spec: &resourcev1.Environment{}})
	for _, p := range tree().Projects {
		if p.ID == s.projB {
			s.envB = p.Environments[0].ID
		}
	}
	svc := func(env, name string, servers ...string) revision.Edit {
		return revision.Edit{Ref: resource.Ref{Kind: service.Kind, Scope: env, Name: name}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: servers}
	}
	rt := func(env, name string, spec *resourcev1.Route, servers ...string) revision.Edit {
		if spec.Port == 0 && spec.Redirect == nil {
			spec.Port = 80
		}
		return revision.Edit{Ref: resource.Ref{Kind: route.Kind, Scope: env, Name: name}, Spec: spec, Servers: servers}
	}
	redirect := func(to string) *resourcev1.RouteRedirect { return &resourcev1.RouteRedirect{To: to} }
	apply(
		revision.Edit{Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: org, Name: "cf"}, Spec: &resourcev1.DnsProvider{
			Provider: "cloudflare", ApiToken: "tok_test_1234567890", Zones: []string{"example.com"}, Projects: []string{s.projA, s.projB},
		}},
		svc(s.envA, "web", "srv_1", "srv_2"),
		svc(s.envB, "docs", "srv_1"),
		rt(s.envA, "r-shop", &resourcev1.Route{Domain: "shop.example.com", Service: "web", Fleet: &resourcev1.RouteFleet{}}, "srv_1", "srv_2"),
		rt(s.envA, "r-members", &resourcev1.Route{
			Domain: "shop.example.com", Path: "/members", Service: "web", Fleet: &resourcev1.RouteFleet{},
			Access: &resourcev1.RouteAccess{Users: []*resourcev1.RouteUser{{Name: "ann", PasswordHash: "$2y$10$Q9N3oVQX2b9R5o3b0sVhVeL7m5Gz0mJ8y8dD1p6g9xY2b3c4d5e6f"}}},
		}, "srv_1", "srv_2"),
		rt(s.envA, "r-office", &resourcev1.Route{
			Domain: "shop.example.com", Path: "/office", Service: "web", Fleet: &resourcev1.RouteFleet{},
			Access: &resourcev1.RouteAccess{Allow: []string{"203.0.113.7"}},
		}, "srv_1", "srv_2"),
		rt(s.envA, "r-api", &resourcev1.Route{Domain: "api.example.com", Path: "/api", Service: "web", Proof: "http"}, "srv_1"),
		rt(s.envA, "r-plain", &resourcev1.Route{Domain: "plain.example.com", Service: "web", Proof: "dns"}, "srv_1"),
		rt(s.envA, "r-old", &resourcev1.Route{Domain: "old.example.com", Redirect: redirect("https://shop.example.com/sale"), Proof: "http"}, "srv_1"),
		rt(s.envA, "r-out", &resourcev1.Route{Domain: "out.example.com", Redirect: redirect("https://docs.example.com"), Proof: "http"}, "srv_1"),
		rt(s.envB, "r-docs", &resourcev1.Route{Domain: "docs.example.com", Service: "docs", Proof: "dns"}, "srv_1"),
		rt(s.envA, "r-hop1", &resourcev1.Route{Domain: "hop1.example.com", Redirect: redirect("https://hop2.example.com"), Proof: "http"}, "srv_1"),
		rt(s.envA, "r-hop2", &resourcev1.Route{Domain: "hop2.example.com", Redirect: redirect("https://hop3.example.com"), Proof: "http"}, "srv_1"),
		rt(s.envA, "r-hop3", &resourcev1.Route{Domain: "hop3.example.com", Redirect: redirect("https://hop4.example.com"), Proof: "http"}, "srv_1"),
		rt(s.envA, "r-hop4", &resourcev1.Route{Domain: "hop4.example.com", Redirect: redirect("https://hop5.example.com"), Proof: "http"}, "srv_1"),
		rt(s.envA, "r-hop5", &resourcev1.Route{Domain: "hop5.example.com", Redirect: redirect("https://hop6.example.com"), Proof: "http"}, "srv_1"),
		rt(s.envA, "r-hop6", &resourcev1.Route{Domain: "hop6.example.com", Service: "web", Proof: "http"}, "srv_1"),
	)
	s.servers = []*dockwellv1.Server{
		{Id: "srv_1", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_CONNECTED, ControlServer: true, Labels: map[string]string{"region": "fra"}, Network: &dockwellv1.ServerNetwork{Ipv4: &dockwellv1.PublicAddress{Address: "192.0.2.1"}}},
		{Id: "srv_2", Name: "web-2", Connection: dockwellv1.Connection_CONNECTION_CONNECTED, Labels: map[string]string{"region": "fra"}, Network: &dockwellv1.ServerNetwork{Ipv4: &dockwellv1.PublicAddress{Address: "192.0.2.2"}}},
		{Id: "srv_3", Name: "web-3", Connection: dockwellv1.Connection_CONNECTION_CONNECTED, Network: &dockwellv1.ServerNetwork{Ipv4: &dockwellv1.PublicAddress{Address: "192.0.2.3"}}},
	}
	s.answers["shop.example.com"] = map[string]uint32{"192.0.2.1": 60, "192.0.2.2": 60}
	s.serving = map[string]bool{"srv_1": true, "srv_2": true}
	healthyAt := func(env string) func(context.Context) (*agentv1.FleetStatusResult, error) {
		return func(context.Context) (*agentv1.FleetStatusResult, error) {
			var ups []*agentv1.FleetUpstreamStatus
			for _, name := range []string{"r-shop", "r-members", "r-office"} {
				ups = append(ups,
					&agentv1.FleetUpstreamStatus{Environment: env, Name: name, Healthy: true, InFlight: 2, FleetAddress: "10.210.0.1:80"},
					&agentv1.FleetUpstreamStatus{Environment: env, Name: name, ServerId: "srv_2", Healthy: true, InFlight: 1, FleetAddress: "10.210.0.2:80"},
				)
			}
			return &agentv1.FleetStatusResult{Upstreams: ups}, nil
		}
	}
	s.status = map[string]func(context.Context) (*agentv1.FleetStatusResult, error){"srv_1": healthyAt(s.envA), "srv_2": healthyAt(s.envA)}
	// Every fleet certificate is held, approved and taken.
	s.holdCertificate(t, "fleet.shop.example.com", []string{"shop.example.com"}, now.Add(60*24*time.Hour), []string{"srv_1", "srv_2"}, []string{"srv_1", "srv_2"})
	// web-1's own certificate names a domain of each project.
	s.holdCertificate(t, "srv_1", []string{"plain.example.com", "docs.example.com"}, now.Add(60*24*time.Hour), []string{"srv_1"}, []string{"srv_1"})

	h := New(kinds, db, reports{}, nil, logger)
	h.Now = s.now
	view := &fleetingress.View{
		Keeper:  &fleetingress.Keeper{Agents: traceAgents{s}},
		Servers: func() []*dockwellv1.Server { return s.servers },
		Serving: func(server, _ string) (bool, bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			h, ok := s.serving[server]
			return h, ok
		},
	}
	view.Statuses = &fleetingress.StatusCache{Fetch: view.Status, Now: s.now}
	view.Reading = &fleetingress.PublicReading{
		Read: func(_ context.Context, name string) (map[string]uint32, bool) {
			s.reads.Add(1)
			s.mu.Lock()
			defer s.mu.Unlock()
			a, ok := s.answers[name]
			if !ok {
				// A domain on web-1 alone.
				a = map[string]uint32{"192.0.2.1": 60}
			}
			return a, s.conclusive
		},
		Guarded: func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.guarded },
		Now:     s.now,
	}
	h.Fleet = view
	h.MeshStatus = func(context.Context) (*dockwellv1.GetServerMeshResponse, error) { return s.mesh, nil }
	s.h = h
	return s
}

// holdCertificate puts a certificate the control plane holds, the servers an
// admin approved, and those whose agents took its key.
func (s *traceStand) holdCertificate(t *testing.T, holder string, names []string, notAfter time.Time, approved, delivered []string) {
	t.Helper()
	if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
		read := func(key string, into any) error {
			b, err := tx.GetSetting(t.Context(), key)
			if err != nil {
				return nil //nolint:nilerr // none yet
			}
			return json.Unmarshal(b, into)
		}
		st := map[string]map[string]any{}
		gv := map[string]map[string]any{}
		if err := read("certificates.state", &st); err != nil {
			return err
		}
		if err := read("certificates.given", &gv); err != nil {
			return err
		}
		serial := "serial-" + holder
		st[holder] = map[string]any{"gen": 1, "names": names, "serial": serial, "not_after": notAfter}
		gv[serial] = map[string]any{"holder": holder, "gen": 1, "names": names, "not_after": notAfter, "servers": delivered, "delivered": delivered}
		for key, v := range map[string]any{"certificates.state": st, "certificates.given": gv} {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			if err := tx.PutSetting(t.Context(), key, b); err != nil {
				return err
			}
		}
		pairs := map[string][]string{}
		for _, srv := range approved {
			pairs[srv] = []string{holder}
		}
		return revision.ConfirmKeys(t.Context(), tx, pairs)
	}); err != nil {
		t.Fatal(err)
	}
}

func (s *traceStand) as(role, project string) context.Context {
	g := store.Grant{UserID: "usr_" + role + project, Role: role, ProjectID: project}
	return place.WithCaller(context.Background(), place.Caller{UserID: g.UserID, Grants: []store.Grant{g}})
}

func (s *traceStand) admin() context.Context {
	return place.WithCaller(context.Background(), place.Caller{UserID: "usr_admin", Grants: []store.Grant{{UserID: "usr_admin", Role: store.RoleAdmin}}})
}

func (s *traceStand) trace(ctx context.Context, t *testing.T, u string) *dockwellv1.RequestTrace {
	t.Helper()
	// Each trace in its own minute, so the limits don't cap a test that isn't about them.
	s.advance(61 * time.Second)
	res, err := s.h.TraceRequest(ctx, connect.NewRequest(&dockwellv1.TraceRequestRequest{Url: u}))
	if err != nil {
		t.Fatalf("trace %s: %v", u, err)
	}
	return res.Msg.GetTrace()
}

func stepOf(steps []*dockwellv1.TraceStep, kind dockwellv1.TraceStepKind) *dockwellv1.TraceStep {
	for _, s := range steps {
		if s.GetKind() == kind {
			return s
		}
	}
	return nil
}

func hasUnknown(tr *dockwellv1.RequestTrace, kind dockwellv1.TraceUnknownKind) bool {
	return slices.ContainsFunc(tr.GetUnknowns(), func(u *dockwellv1.TraceUnknown) bool { return u.GetKind() == kind })
}

// Every row of ADR 0144's result table, each the one line a trace leads with:
// the first failing step in the order a request takes them, how many servers
// share it, and the notes that aren't failures.
func TestTraceSaysTheFirstStepThatFails(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		type want struct {
			state   dockwellv1.TraceState
			step    dockwellv1.TraceStepKind
			problem dockwellv1.TraceProblem
			servers uint32
		}
		ok := want{state: dockwellv1.TraceState_TRACE_STATE_OK}
		for _, tc := range []struct {
			name   string
			url    string
			change func(s *traceStand)
			want   want
		}{
			{name: "nothing fails", url: "https://shop.example.com/cart", want: ok},
			{name: "no answer", url: "shop.example.com", change: func(s *traceStand) {
				s.answers["shop.example.com"] = map[string]uint32{}
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS, dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_NO_ANSWER, 0}},
			{name: "an address that isn't yours", url: "shop.example.com", change: func(s *traceStand) {
				s.answers["shop.example.com"] = map[string]uint32{"192.0.2.1": 60, "198.51.100.7": 60}
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS, dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_FOREIGN, 0}},
			{name: "a serving server not in DNS", url: "shop.example.com", change: func(s *traceStand) {
				s.answers["shop.example.com"] = map[string]uint32{"192.0.2.1": 60}
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS, dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_MISSING_SERVER, 0}},
			{name: "a server down", url: "shop.example.com", change: func(s *traceStand) {
				s.servers[1].Connection = dockwellv1.Connection_CONNECTION_UNREACHABLE
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS, dockwellv1.TraceProblem_TRACE_PROBLEM_INGRESS_DOWN, 1}},
			{name: "a server not serving", url: "shop.example.com", change: func(s *traceStand) {
				s.serving["srv_2"] = false
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS, dockwellv1.TraceProblem_TRACE_PROBLEM_INGRESS_NOT_SERVING, 1}},
			{name: "a key waiting for an admin", url: "shop.example.com", change: func(s *traceStand) {
				s.holdCertificateFresh(t, []string{"srv_1"}, []string{"srv_1"}, 60)
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE, dockwellv1.TraceProblem_TRACE_PROBLEM_CERTIFICATE_WAITING_KEY, 1}},
			{name: "a key approved and not taken", url: "shop.example.com", change: func(s *traceStand) {
				s.holdCertificateFresh(t, []string{"srv_1", "srv_2"}, []string{"srv_1"}, 60)
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE, dockwellv1.TraceProblem_TRACE_PROBLEM_CERTIFICATE_NOT_TAKEN, 1}},
			{name: "a certificate about to expire", url: "shop.example.com", change: func(s *traceStand) {
				s.holdCertificateFresh(t, []string{"srv_1", "srv_2"}, []string{"srv_1", "srv_2"}, 5)
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE, dockwellv1.TraceProblem_TRACE_PROBLEM_CERTIFICATE_EXPIRING, 2}},
			{name: "no route answers", url: "https://api.example.com/other", want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_ROUTE, dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_NONE, 0}},
			{name: "no replica it can reach", url: "shop.example.com", change: func(s *traceStand) {
				s.status["srv_2"] = func(context.Context) (*agentv1.FleetStatusResult, error) {
					return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{{Environment: s.envA, Name: "r-shop", ServerId: "srv_1"}}}, nil
				}
			}, want: want{dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceStepKind_TRACE_STEP_KIND_REPLICA, dockwellv1.TraceProblem_TRACE_PROBLEM_REPLICA_NONE, 1}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newTraceStand(t, b)
				if tc.change != nil {
					tc.change(s)
				}
				tr := s.trace(s.as(store.RoleDeveloper, s.projA), t, tc.url)
				r := tr.GetResult()
				if r.GetState() != tc.want.state || r.GetStep() != tc.want.step || r.GetProblem() != tc.want.problem || r.GetServers() != tc.want.servers {
					t.Fatalf("result %v, want %+v", r, tc.want)
				}
			})
		}
	})
}

// holdCertificateFresh puts shop.example.com's fleet certificate again, expiring
// in days, approved and taken by the servers named.
func (s *traceStand) holdCertificateFresh(t *testing.T, approved, delivered []string, days int) {
	t.Helper()
	if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.PutSetting(t.Context(), "certificates.confirmed", []byte(`{}`))
	}); err != nil {
		t.Fatal(err)
	}
	s.holdCertificate(t, "fleet.shop.example.com", []string{"shop.example.com"}, s.now().Add(time.Duration(days)*24*time.Hour+2*time.Hour), approved, delivered)
}

// The notes a route answers with before its app are the route's, never a
// replica's, and fail nothing: a password, an address rule; and a relay between
// servers is a note on the replica step.
func TestTraceTellsARoutesOwnAnswersFromTheApp(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		for path, want := range map[string]dockwellv1.TraceProblem{
			"/members/home": dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_SIGN_IN,
			"/office":       dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_ALLOW,
		} {
			tr := s.trace(dev, t, "https://shop.example.com"+path)
			rs := stepOf(tr.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_ROUTE)
			if tr.GetResult().GetState() != dockwellv1.TraceState_TRACE_STATE_OK || rs.GetState() != dockwellv1.TraceState_TRACE_STATE_NOTE || rs.GetProblem() != want {
				t.Fatalf("%s: result %v, route %v", path, tr.GetResult(), rs)
			}
			if rs.GetRoute().GetService() != "web" {
				t.Fatalf("%s: the route lost its app: %v", path, rs.GetRoute())
			}
		}
		s.mesh = &dockwellv1.GetServerMeshResponse{Servers: []*dockwellv1.ServerMesh{{ServerId: "srv_1", Peers: []*dockwellv1.ServerMeshPeer{{ServerId: "srv_2", Path: "relay"}}}}}
		tr := s.trace(dev, t, "shop.example.com")
		for _, ti := range tr.GetIngress() {
			replica := stepOf(ti.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_REPLICA)
			want := dockwellv1.TraceProblem_TRACE_PROBLEM_UNSPECIFIED
			if ti.GetServerId() == "srv_1" {
				want = dockwellv1.TraceProblem_TRACE_PROBLEM_REPLICA_RELAY
			}
			if replica.GetProblem() != want {
				t.Fatalf("%s: replica step %v", ti.GetServerName(), replica)
			}
		}
		if tr.GetResult().GetState() != dockwellv1.TraceState_TRACE_STATE_OK || tr.GetResult().GetIngressCount() != 2 || tr.GetResult().GetReplicaCount() != 2 {
			t.Fatalf("a relay failed the trace: %v", tr.GetResult())
		}
	})
}

// What a computed trace can't know is said as unknown, never as passing: which
// replica a request gets, what the app answers, which certificate a server
// presents, a status older than 30 s, and DNS with no conclusive answer.
func TestTraceSaysWhatItCantKnow(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		tr := s.trace(dev, t, "shop.example.com")
		for _, k := range []dockwellv1.TraceUnknownKind{dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_WHICH_REPLICA, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_APP_ANSWER} {
			if !hasUnknown(tr, k) {
				t.Fatalf("%v not said: %v", k, tr.GetUnknowns())
			}
		}
		s.status["srv_2"] = func(context.Context) (*agentv1.FleetStatusResult, error) { return nil, context.Canceled }
		s.conclusive = false
		tr = s.trace(dev, t, "shop.example.com")
		if !hasUnknown(tr, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_DNS_INCONCLUSIVE) || stepOf(tr.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS).GetState() != dockwellv1.TraceState_TRACE_STATE_UNKNOWN {
			t.Fatalf("inconclusive DNS said as known: %v", tr)
		}
		// web-2's last status is 61 s old: what it says is unknown, and nothing passes for it.
		var web2 *dockwellv1.TraceIngress
		for _, ti := range tr.GetIngress() {
			if ti.GetServerId() == "srv_2" {
				web2 = ti
			}
		}
		if !hasUnknown(tr, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_STALE_STATUS) ||
			stepOf(web2.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_REPLICA).GetState() != dockwellv1.TraceState_TRACE_STATE_UNKNOWN {
			t.Fatalf("a stale status passed: %v", web2)
		}
		// A route whose certificate the server's own proxy gets is the proxy's: unknown here.
		tr = s.trace(dev, t, "https://api.example.com/api")
		cert := stepOf(tr.GetIngress()[0].GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE).GetCertificate()
		if cert.GetHolder() != dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_PROXY || cert.GetHeld() {
			t.Fatalf("a proxy's certificate read as held: %v", cert)
		}
	})
}

// A server's own certificate names domains of several projects: a developer of
// one project sees only that project's names, not how many others there are; an
// install admin sees them all. Approval and delivery are read apart.
func TestTraceShowsOnlyCertificateNamesTheCallerMayRead(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		certOf := func(tr *dockwellv1.RequestTrace) *dockwellv1.TraceCertificate {
			return stepOf(tr.GetIngress()[0].GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE).GetCertificate()
		}
		mine := certOf(s.trace(s.as(store.RoleDeveloper, s.projA), t, "plain.example.com"))
		if !slices.Equal(mine.GetNames(), []string{"plain.example.com"}) || mine.GetHolder() != dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_SERVER {
			t.Fatalf("developer of one project saw %v", mine)
		}
		all := certOf(s.trace(s.admin(), t, "plain.example.com"))
		if !slices.Equal(all.GetNames(), []string{"plain.example.com", "docs.example.com"}) {
			t.Fatalf("admin saw %v", all.GetNames())
		}
		theirs := certOf(s.trace(s.as(store.RoleViewer, s.projB), t, "docs.example.com"))
		if !slices.Equal(theirs.GetNames(), []string{"docs.example.com"}) {
			t.Fatalf("viewer of the other project saw %v", theirs.GetNames())
		}
		// Approved, and the agent hasn't said it took it: not delivered.
		s.holdCertificate(t, "srv_1", []string{"plain.example.com", "docs.example.com"}, s.now().Add(60*24*time.Hour), []string{"srv_1"}, nil)
		c := certOf(s.trace(s.as(store.RoleDeveloper, s.projA), t, "plain.example.com"))
		if !c.GetApproved() || c.GetDelivered() {
			t.Fatalf("delivery read from approval: %v", c)
		}
	})
}

// Redirects are followed to four hops, each checked for the caller's rights
// before it's read: one into another project stops there, naming nothing of it.
func TestTraceFollowsRedirectsTheCallerMayRead(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		tr := s.trace(dev, t, "https://old.example.com/x")
		if len(tr.GetHops()) != 1 || tr.GetHops()[0].GetDomain() != "shop.example.com" || tr.GetHops()[0].GetRoute().GetService() != "web" || tr.GetHops()[0].GetStopped() != 0 {
			t.Fatalf("hops %v", tr.GetHops())
		}
		if r := stepOf(tr.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_ROUTE).GetRoute(); r.GetRedirectTo() != "https://shop.example.com/sale" || r.GetRedirectStatus() != 301 {
			t.Fatalf("redirect route %v", r)
		}
		tr = s.trace(dev, t, "out.example.com")
		hop := tr.GetHops()[0]
		if hop.GetStopped() != dockwellv1.TraceProblem_TRACE_PROBLEM_REDIRECT_ELSEWHERE || hop.GetRoute() != nil {
			t.Fatalf("a hop into another project was read: %v", hop)
		}
		if hop := s.trace(s.admin(), t, "out.example.com").GetHops()[0]; hop.GetStopped() != 0 || hop.GetRoute().GetService() != "docs" {
			t.Fatalf("admin's hop %v", hop)
		}
		tr = s.trace(dev, t, "hop1.example.com")
		if n := len(tr.GetHops()); n != traceMaxHops+1 || tr.GetHops()[n-1].GetStopped() != dockwellv1.TraceProblem_TRACE_PROBLEM_REDIRECT_TOO_MANY ||
			tr.GetResult().GetProblem() != dockwellv1.TraceProblem_TRACE_PROBLEM_REDIRECT_TOO_MANY {
			t.Fatalf("five redirects: %v", tr.GetHops())
		}
	})
}

// What isn't one of the caller's domains, or isn't a request a browser would
// make, is refused before anything is read: no DNS, no agent.
func TestTraceRefusesBeforeReadingAnything(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		for u, code := range map[string]connect.Code{
			"":                                connect.CodeInvalidArgument,
			"https://ann:pw@shop.example.com": connect.CodeInvalidArgument,
			"ftp://shop.example.com":          connect.CodeInvalidArgument,
			"https://shop.example.com:8443/":  connect.CodeInvalidArgument,
			"https://10.0.0.1/":               connect.CodeInvalidArgument,
			"shop.example.net":                connect.CodeNotFound,
			"docs.example.com":                connect.CodeNotFound,
		} {
			_, err := s.h.TraceRequest(dev, connect.NewRequest(&dockwellv1.TraceRequestRequest{Url: u}))
			if connect.CodeOf(err) != code {
				t.Errorf("%q: %v, want %v", u, err, code)
			}
		}
		if s.reads.Load() != 0 || s.asked.Load() != 0 {
			t.Fatalf("a refused trace read DNS %d times and asked agents %d times", s.reads.Load(), s.asked.Load())
		}
	})
}

// Until the DNS reader refuses private nameservers (#1275), a trace starts no
// reading: it shows the last one kept, marked as stored, or says DNS wasn't read.
func TestTraceStartsNoReadingWithoutTheGuard(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		s.guarded = false
		dev := s.as(store.RoleDeveloper, s.projA)
		tr := s.trace(dev, t, "shop.example.com")
		if s.reads.Load() != 0 || !tr.GetDnsStored() || !hasUnknown(tr, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_DNS_NOT_READ) {
			t.Fatalf("read %d, trace %v", s.reads.Load(), tr)
		}
		// Owner-kept records' own schedule still reads, and the trace shows that reading.
		if _, outcome := s.h.Fleet.Reading.Scheduled(context.Background(), "shop.example.com", false); outcome != fleetingress.Got {
			t.Fatal("the scheduled reading didn't read")
		}
		tr = s.trace(dev, t, "shop.example.com")
		if s.reads.Load() != 1 || !tr.GetDnsStored() || tr.GetReadAt() == nil || len(stepOf(tr.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS).GetAddresses()) != 2 {
			t.Fatalf("read %d, trace %v", s.reads.Load(), tr)
		}
	})
}

// With the guard, a delegation naming a nameserver at a private address is
// refused as it's dialed: the trace reads DNS as inconclusive, and sends nothing.
func TestTraceRefusesAPrivateNameserverAtDial(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		if !dnsproviders.DialsOnlyInternet() {
			t.Fatal("the reader would dial a private nameserver")
		}
		reader := &dnsproviders.PublicDelegationReader{Resolvers: []string{"10.0.0.53:53"}}
		if _, err := reader.AuthoritativeLookup(t.Context(), "10.0.0.53:53", "shop.example.com", "A"); err == nil || !strings.Contains(err.Error(), "10.0.0.53") {
			t.Fatalf("a private nameserver wasn't refused: %v", err)
		}
		s.h.Fleet.Reading.Read = func(ctx context.Context, name string) (map[string]uint32, bool) {
			return dnsproviders.ReadOwnerDNS(ctx, reader, name)
		}
		s.h.Fleet.Reading.Guarded = dnsproviders.DialsOnlyInternet
		tr := s.trace(s.as(store.RoleDeveloper, s.projA), t, "shop.example.com")
		if stepOf(tr.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS).GetState() != dockwellv1.TraceState_TRACE_STATE_UNKNOWN {
			t.Fatalf("DNS read through a private nameserver: %v", tr.GetSteps())
		}
	})
}

// A trace answers within its deadline with what's known by then: DNS that
// hasn't answered is still reading, and the steps that did answer are there.
func TestTraceAnswersPartlyAtItsDeadline(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		was := traceDeadline
		traceDeadline = 200 * time.Millisecond
		t.Cleanup(func() { traceDeadline = was })
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		s.h.Fleet.Reading.Read = func(context.Context, string) (map[string]uint32, bool) {
			<-release
			return nil, false
		}
		start := time.Now()
		tr := s.trace(s.as(store.RoleDeveloper, s.projA), t, "shop.example.com")
		if time.Since(start) > 2*time.Second {
			t.Fatalf("took %v", time.Since(start))
		}
		if stepOf(tr.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS).GetState() != dockwellv1.TraceState_TRACE_STATE_PENDING ||
			tr.GetResult().GetState() != dockwellv1.TraceState_TRACE_STATE_PENDING || len(tr.GetIngress()) != 2 ||
			stepOf(tr.GetIngress()[0].GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_REPLICA).GetState() != dockwellv1.TraceState_TRACE_STATE_OK {
			t.Fatalf("partial trace %v", tr)
		}
	})
}

// The limits are one count per person, whatever token or tab they use, and one
// for the install, never passed by calls at once. A capped trace still answers,
// from what's been read already, saying until when.
func TestTraceLimitsArePerPersonAndInstall(t *testing.T) {
	var l traceLimits
	now := time.Now()
	var got atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if ok, _ := l.take("usr_ann", now); ok {
				got.Add(1)
			}
		})
	}
	wg.Wait()
	if got.Load() != tracePerPerson {
		t.Fatalf("one person got %d of 50, want %d", got.Load(), tracePerPerson)
	}
	var many traceLimits
	got.Store(0)
	for i := range 50 {
		for j := range 4 {
			wg.Go(func() {
				if ok, _ := many.take("usr_"+string(rune('a'+i%26))+string(rune('a'+i/26))+string(rune('0'+j)), now); ok {
					got.Add(1)
				}
			})
		}
	}
	wg.Wait()
	if got.Load() != traceInstall {
		t.Fatalf("the install got %d, want %d", got.Load(), traceInstall)
	}
	if ok, until := many.take("usr_new", now.Add(time.Second)); ok || !until.Equal(now.Add(traceWindow)) {
		t.Fatalf("over the install's limit: %v until %v", ok, until)
	}

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		// Every call reads DNS afresh, on a clock of its own, so each one counts.
		var tick atomic.Int64
		s.h.Fleet.Reading.Now = func() time.Time { return s.now().Add(time.Duration(tick.Add(1)) * time.Minute) }
		s.advance(time.Minute)
		for i := range tracePerPerson + 1 {
			c := place.Caller{UserID: "usr_ann", TokenID: []string{"tok_a", "tok_b"}[i%2], Grants: []store.Grant{{UserID: "usr_ann", Role: store.RoleViewer, ProjectID: s.projA}}}
			before := s.reads.Load()
			res, err := s.h.TraceRequest(place.WithCaller(context.Background(), c), connect.NewRequest(&dockwellv1.TraceRequestRequest{Url: "shop.example.com"}))
			if err != nil {
				t.Fatal(err)
			}
			tr := res.Msg.GetTrace()
			if i < tracePerPerson {
				if tr.GetLimitedUntil() != nil || s.reads.Load() != before+1 {
					t.Fatalf("trace %d limited or unread", i)
				}
				continue
			}
			if tr.GetLimitedUntil() == nil || s.reads.Load() != before || !tr.GetDnsStored() || len(tr.GetIngress()) != 2 {
				t.Fatalf("the capped trace: %v, read %d", tr, s.reads.Load()-before)
			}
		}
	})
}

// The trace's code path reads; it never builds a client or a dialer of its own.
func TestTraceBuildsNoClientOrDialer(t *testing.T) {
	for _, file := range []string{"trace.go", "trace_steps.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && (x.Name == "http" || x.Name == "net" && sel.Sel.Name != "" || x.Name == "tls") {
				t.Errorf("%s uses %s.%s", file, x.Name, sel.Sel.Name)
			}
			return true
		})
		for _, imp := range f.Imports {
			if p := strings.Trim(imp.Path.Value, `"`); p == "net" || p == "net/http" || p == "crypto/tls" || strings.HasPrefix(p, "net/http/") {
				t.Errorf("%s imports %s", file, p)
			}
		}
	}
}

// An ingress's own words can name private ranges and Docker networks, as a subnet
// conflict's do: a developer's trace says what's wrong by its code alone, in a fleet
// trace and a single-server one; an install admin's carries the agent's words
// (review H1).
func TestTraceKeepsIngressDiagnosticsForAdmins(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		const words = "the ingress network dockwell_ingress has gone, and the network orchard_default now has its subnet, 172.27.0.0/16"
		for _, srv := range s.servers[:2] {
			srv.Ingress = &dockwellv1.IngressStatus{Problem: dockwellv1.IngressProblem_INGRESS_PROBLEM_SUBNET_TAKEN, Message: words}
		}
		for _, domain := range []string{"shop.example.com", "plain.example.com"} {
			dev := s.trace(s.as(store.RoleDeveloper, s.projA), t, domain)
			b, err := protojson.Marshal(dev)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), "172.27") || strings.Contains(string(b), "orchard_default") {
				t.Fatalf("%s: a developer's trace carries the agent's words: %s", domain, b)
			}
			step := stepOf(dev.GetIngress()[0].GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS)
			if step.GetIngressProblem() != dockwellv1.IngressProblem_INGRESS_PROBLEM_SUBNET_TAKEN || step.GetState() != dockwellv1.TraceState_TRACE_STATE_PROBLEM {
				t.Fatalf("%s: no code for the developer: %v", domain, step)
			}
			admin := s.trace(s.admin(), t, domain)
			if m := stepOf(admin.GetIngress()[0].GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS).GetMessage(); m != words {
				t.Fatalf("%s: the admin's trace lost the agent's words: %q", domain, m)
			}
		}
	})
}

// The DNS step is judged against the route's own servers, per address family:
// the address of a server that isn't on the route fails it, as does a serving
// server's IPv6 address missing while its IPv4 is there; and Cloudflare's proxy
// stands in for servers only where Dockwell's records are proxied (review M4).
func TestTraceJudgesDNSPerFamilyAgainstTheRoute(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		s.answers["shop.example.com"] = map[string]uint32{"192.0.2.1": 60, "192.0.2.2": 60, "192.0.2.3": 60}
		r := s.trace(dev, t, "shop.example.com").GetResult()
		if r.GetProblem() != dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_NOT_INGRESS || r.GetServerName() != "web-3" || r.GetAddress() != "192.0.2.3" {
			t.Fatalf("a third server in DNS: %v", r)
		}
		s.answers["shop.example.com"] = map[string]uint32{"192.0.2.1": 60, "192.0.2.2": 60}
		s.servers[1].Network.Ipv6 = &dockwellv1.PublicAddress{Address: "2001:db8::2"}
		r = s.trace(dev, t, "shop.example.com").GetResult()
		if r.GetProblem() != dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_MISSING_SERVER || r.GetAddress() != "2001:db8::2" || r.GetServerName() != "web-2" {
			t.Fatalf("a serving server's IPv6 missing: %v", r)
		}
		s.servers[1].Network.Ipv6 = nil
		// Cloudflare's addresses aren't yours, unless Dockwell's records are proxied.
		s.answers["shop.example.com"] = map[string]uint32{"104.16.0.1": 300}
		if r := s.trace(dev, t, "shop.example.com").GetResult(); r.GetProblem() != dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_FOREIGN {
			t.Fatalf("unproxied Cloudflare address: %v", r)
		}
		var shopID string
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			res, err := tx.GetResource(t.Context(), string(route.Kind), s.envA, "r-shop")
			if err != nil {
				return err
			}
			shopID = res.ID
			return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
				ID: "rec_web1", Provider: "cf", ProviderKind: "cloudflare", ZoneID: "z", Zone: "example.com", Name: "shop.example.com",
				Type: "A", Content: "192.0.2.1", Proxied: true, TTL: 1, RouteID: shopID, State: store.CloudflarePublished,
				CreatedAt: s.now(), Fleet: true, ServerID: "srv_1",
			})
		}); err != nil {
			t.Fatal(err)
		}
		tr := s.trace(dev, t, "shop.example.com")
		if tr.GetResult().GetState() != dockwellv1.TraceState_TRACE_STATE_OK || tr.GetDnsMode() != dockwellv1.TraceDnsMode_TRACE_DNS_MODE_KEPT {
			t.Fatalf("proxied: %v", tr.GetResult())
		}
		for _, ti := range tr.GetIngress() {
			if reached := len(ti.GetAddresses()) > 0; reached != (ti.GetServerId() == "srv_1") {
				t.Fatalf("%s reached %v through the proxy", ti.GetServerName(), reached)
			}
		}
	})
}

// A step every request needs that can't be resolved keeps the trace from passing:
// inconclusive DNS, and a shared certificate a fleet route takes that isn't issued
// yet, which is the control plane's by DNS, never the proxy's (review M5).
func TestTraceIsNeverGreenOverAnUnresolvedStep(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		s.conclusive = false
		if r := s.trace(dev, t, "shop.example.com").GetResult(); r.GetState() != dockwellv1.TraceState_TRACE_STATE_UNKNOWN || r.GetStep() != dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS {
			t.Fatalf("inconclusive DNS: %v", r)
		}
		s.conclusive = true
		s.apply(revision.Edit{Ref: resource.Ref{Kind: certificate.Kind, Scope: s.org, Name: "wild"}, Spec: &resourcev1.DnsCertificate{
			Domains: []string{"*.example.com"}, DnsProvider: "cf", Projects: []string{s.projA},
		}})
		tr := s.trace(dev, t, "shop.example.com")
		cert := stepOf(tr.GetIngress()[0].GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE)
		if cert.GetCertificate().GetHolder() != dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_SHARED || cert.GetState() != dockwellv1.TraceState_TRACE_STATE_UNKNOWN {
			t.Fatalf("an unissued shared certificate: %v", cert)
		}
		if r := tr.GetResult(); r.GetState() != dockwellv1.TraceState_TRACE_STATE_UNKNOWN || r.GetStep() != dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE {
			t.Fatalf("passed over an unissued certificate: %v", r)
		}
	})
}

// Admission at a reading's expiry: at 9.999 s a capped caller shares the reading
// and isn't capped; at 10 s it would start one, so it's refused, starts nothing,
// and says until when (review M3).
func TestTraceCapsOnlyTheCallerThatStartsWork(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		var mu sync.Mutex
		readClock := s.now()
		s.h.Fleet.Reading.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return readClock }
		ann := place.WithCaller(context.Background(), place.Caller{UserID: "usr_ann", Grants: []store.Grant{{UserID: "usr_ann", Role: store.RoleViewer, ProjectID: s.projA}}})
		call := func() *dockwellv1.RequestTrace {
			t.Helper()
			res, err := s.h.TraceRequest(ann, connect.NewRequest(&dockwellv1.TraceRequestRequest{Url: "plain.example.com"}))
			if err != nil {
				t.Fatal(err)
			}
			return res.Msg.GetTrace()
		}
		if tr := call(); tr.GetLimitedUntil() != nil || s.reads.Load() != 1 {
			t.Fatalf("the first trace: %v, %d reads", tr.GetLimitedUntil(), s.reads.Load())
		}
		for range tracePerPerson - 1 {
			s.h.traceLimits.take("usr_ann", s.now())
		}
		mu.Lock()
		readClock = readClock.Add(fleetingress.ReadingFresh - time.Millisecond)
		mu.Unlock()
		if tr := call(); tr.GetLimitedUntil() != nil || s.reads.Load() != 1 || tr.GetDnsStored() {
			t.Fatalf("at 9.999 s: limited %v, %d reads", tr.GetLimitedUntil(), s.reads.Load())
		}
		mu.Lock()
		readClock = readClock.Add(time.Millisecond)
		mu.Unlock()
		if tr := call(); tr.GetLimitedUntil() == nil || s.reads.Load() != 1 || !tr.GetDnsStored() {
			t.Fatalf("at 10 s: limited %v, %d reads", tr.GetLimitedUntil(), s.reads.Load())
		}
	})
}

// For records you keep, the trace asks for, and expects, what ADR 0143's Traffic
// path does: before the first certificate a failed look excludes nobody, and a
// leaving server isn't asked back into DNS (#1282).
func TestTraceOwnerRecordsAgreeWithTrafficPath(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		owned := func(leaving ...*resourcev1.RouteFleetLeaving) {
			s.apply(revision.Edit{
				Ref: resource.Ref{Kind: route.Kind, Scope: s.envA, Name: "r-own"}, Servers: []string{"srv_1", "srv_2", "srv_3"},
				Spec: &resourcev1.Route{Domain: "own.example.org", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{OwnerDns: true, Leaving: leaving}},
			})
		}
		owned()
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return revision.ConfirmKeys(t.Context(), tx, map[string][]string{"srv_1": {"fleet.own.example.org"}, "srv_2": {"fleet.own.example.org"}, "srv_3": {"fleet.own.example.org"}})
		}); err != nil {
			t.Fatal(err)
		}
		// Three looks failed, and there's no certificate yet: all three stay eligible.
		s.serving = map[string]bool{"srv_1": false, "srv_2": false, "srv_3": false}
		s.answers["own.example.org"] = map[string]uint32{"192.0.2.1": 60, "192.0.2.2": 60}
		tr := s.trace(dev, t, "own.example.org")
		if len(tr.GetOwnerRecords()) != 3 {
			t.Fatalf("records to set before the first certificate: %v", tr.GetOwnerRecords())
		}
		if r := tr.GetResult(); r.GetProblem() != dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_MISSING_SERVER || r.GetServerName() != "web-3" {
			t.Fatalf("an eligible server missing from DNS: %v", r)
		}
		// web-3 leaves, healthy: it isn't asked back into DNS.
		s.serving = map[string]bool{"srv_1": true, "srv_2": true, "srv_3": true}
		owned(&resourcev1.RouteFleetLeaving{ServerId: "srv_3", SinceUnix: s.now().Unix()})
		tr = s.trace(dev, t, "own.example.org")
		if dns := stepOf(tr.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS); dns.GetState() != dockwellv1.TraceState_TRACE_STATE_OK {
			t.Fatalf("a leaving server was asked back: %v", dns)
		}
		if len(tr.GetOwnerRecords()) != 2 || slices.ContainsFunc(tr.GetOwnerRecords(), func(l string) bool { return strings.HasSuffix(l, "192.0.2.3") }) {
			t.Fatalf("records to set with web-3 leaving: %v", tr.GetOwnerRecords())
		}
	})
}

// With Dockwell's records proxied, an answer that isn't Cloudflare's is drift; and
// a server the answer doesn't reach fails nobody's request (#1282).
func TestTraceChecksTheProxysAnswers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			res, err := tx.GetResource(t.Context(), string(route.Kind), s.envA, "r-shop")
			if err != nil {
				return err
			}
			return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
				ID: "rec_web1", Provider: "cf", ProviderKind: "cloudflare", ZoneID: "z", Zone: "example.com", Name: "shop.example.com",
				Type: "A", Content: "192.0.2.1", Proxied: true, TTL: 1, RouteID: res.ID, State: store.CloudflarePublished,
				CreatedAt: s.now(), Fleet: true, ServerID: "srv_1",
			})
		}); err != nil {
			t.Fatal(err)
		}
		s.answers["shop.example.com"] = map[string]uint32{"192.0.2.9": 300}
		if r := s.trace(dev, t, "shop.example.com").GetResult(); r.GetProblem() != dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_PROXY_DRIFT || r.GetAddress() != "192.0.2.9" {
			t.Fatalf("an answer that isn't Cloudflare's: %v", r)
		}
		s.answers["shop.example.com"] = map[string]uint32{"104.16.0.1": 300}
		s.servers[1].Connection = dockwellv1.Connection_CONNECTION_UNREACHABLE
		tr := s.trace(dev, t, "shop.example.com")
		if r := tr.GetResult(); r.GetState() != dockwellv1.TraceState_TRACE_STATE_OK || r.GetOf() != 1 {
			t.Fatalf("web-2, outside the proxy's records, failed the trace: %v", r)
		}
	})
}

// Each family the answer reaches is judged on its own: a failing IPv6 the answer
// doesn't give doesn't blame the IPv4 it does; and an ingress that can't reach
// other servers' replicas, not looked at yet, is unknown, not passing (#1282).
func TestTraceJudgesIngressByTheFamiliesReached(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		dev := s.as(store.RoleDeveloper, s.projA)
		s.servers[1].Network.Ipv6 = &dockwellv1.PublicAddress{Address: "2001:db8::2"}
		s.h.Fleet.ServingFamily = func(server, _ string, f fleetingress.Family) (bool, bool) {
			if server == "srv_2" && f == fleetingress.IPv6 {
				return false, true
			}
			return true, true
		}
		tr := s.trace(dev, t, "shop.example.com")
		for _, ti := range tr.GetIngress() {
			if step := stepOf(ti.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS); step.GetState() != dockwellv1.TraceState_TRACE_STATE_OK {
				t.Fatalf("%s blamed for a family the answer doesn't reach: %v", ti.GetServerName(), step)
			}
		}
		s.h.Fleet.ServingFamily = func(server, _ string, f fleetingress.Family) (bool, bool) {
			return server != "srv_2", server != "srv_2"
		}
		s.status["srv_2"] = func(context.Context) (*agentv1.FleetStatusResult, error) {
			return &agentv1.FleetStatusResult{RemotesClosed: true, Upstreams: []*agentv1.FleetUpstreamStatus{{Environment: s.envA, Name: "r-shop", Healthy: true}}}, nil
		}
		tr = s.trace(dev, t, "shop.example.com")
		for _, ti := range tr.GetIngress() {
			if ti.GetServerId() != "srv_2" {
				continue
			}
			if step := stepOf(ti.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS); step.GetState() != dockwellv1.TraceState_TRACE_STATE_UNKNOWN {
				t.Fatalf("remotes closed and not looked at yet: %v", step)
			}
		}
		if tr.GetResult().GetState() == dockwellv1.TraceState_TRACE_STATE_OK {
			t.Fatalf("passed over an ingress not looked at: %v", tr.GetResult())
		}
	})
}

// A private address public DNS returns is shown to an install admin, and to anyone
// else as a private address (#1282).
func TestTraceShowsPrivateAddressesToAdminsAlone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		s.answers["shop.example.com"] = map[string]uint32{"10.0.0.5": 60, "192.0.2.1": 60, "192.0.2.2": 60}
		dev := s.trace(s.as(store.RoleDeveloper, s.projA), t, "shop.example.com")
		raw, err := protojson.Marshal(dev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "10.0.0.5") || !dev.GetResult().GetPrivateAddress() ||
			!slices.ContainsFunc(stepOf(dev.GetSteps(), dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS).GetAddresses(), (*dockwellv1.TraceAddress).GetPrivate) {
			t.Fatalf("a developer's trace: %s", raw)
		}
		if admin := s.trace(s.admin(), t, "shop.example.com"); admin.GetResult().GetAddress() != "10.0.0.5" {
			t.Fatalf("the admin's trace: %v", admin.GetResult())
		}
	})
}
