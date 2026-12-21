// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
)

// The control plane wires the fleet guard into the engine (ADR 0147): with both
// servers' records live at Cloudflare and no agent's fleet status showing either
// reaches a replica, taking one off the domain plans as refused, and applying it
// without the plan's code is refused, saying how to stop serving anyway.
func TestTheControlPlaneGuardsFleetDomains(t *testing.T) {
	withFleetGuard(t)
	ms := newDNSMoveStand(t)
	const domain, name = "guarded.example.com", "guarded"
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	ch := propose(t, ms.person, "Take move-2 off "+domain, fleetRouteEdit(ms, name, domain, ms.server))
	if !ch.GetPlan().GetFleetOutage() {
		t.Fatalf("taking move-2 off %s with nothing shown to serve it planned as fine: %v", domain, ch.GetPlan().GetNotes())
	}
	err := ms.applyWithPasskey(t, ch)
	if err == nil || !strings.Contains(err.Error(), "Stop serving anyway") {
		t.Fatalf("a refused plan applied without its code: %v", err)
	}
}

// fleetRouteEdit is name's fleet route for domain, published at Cloudflare by
// the servers' own HTTPS, on servers.
func fleetRouteEdit(ms *dnsMoveStand, name, domain string, servers ...string) *dockwellv1.Edit {
	return &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: servers,
	}
}

// fleetStatuses stands in for each agent's fleet status, as the guard reads it.
type fleetStatuses struct {
	mu sync.Mutex
	of map[string]*agentv1.FleetStatusResult
}

func (s *fleetStatuses) read(_ context.Context, server string) (*agentv1.FleetStatusResult, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.of[server], time.Now(), nil
}

// serve has each of servers report the route env/name as reaching its own
// replica and every other one's, each ready as ready says.
func (s *fleetStatuses) serve(env, name string, ready bool, servers ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.of = map[string]*agentv1.FleetStatusResult{}
	for _, at := range servers {
		st := &agentv1.FleetStatusResult{}
		for _, to := range servers {
			u := &agentv1.FleetUpstreamStatus{Environment: env, Name: name, Address: "10.0.0.1:8080", Healthy: true, FleetAddressReady: ready}
			if to != at {
				u.ServerId, u.Address = to, "10.1.0.1:8080"
			}
			st.Upstreams = append(st.Upstreams, u)
		}
		s.of[at] = st
	}
}

// guardedFleet is the two-server stand with the fleet guard on, each agent's
// fleet status what statuses say, and the loss worker's tick fast: what runs on
// it is the test's.
func guardedFleet(t *testing.T, more ...func(*Server)) (*dnsMoveStand, *fleetStatuses) {
	t.Helper()
	withFleetGuard(t)
	statuses := &fleetStatuses{}
	ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
		srv.fleetIngress.guarded.Status = statuses.read
		// A drain's second step comes on the loss worker's tick.
		srv.changes.SetFleetLossEvery(50 * time.Millisecond)
		// The stand's agents can't fence a replica at its fleet address (ADR
		// 0129), which isn't what these tests are of: a replica taken off is
		// let go at once.
		srv.changes.SetReplicaDrain(func(context.Context, resource.Ref, string, bool, bool) (func(bool), error) { return func(bool) {}, nil })
		for _, f := range more {
			f(srv)
		}
	})
	// What runs keeps no data, so a drain moves it.
	ms.f.engine.SetImageVolumes(func(context.Context, resource.Ref, []string, string) ([]string, bool) { return nil, true })
	return ms, statuses
}

// guardedStand is a two-server stand with the fleet guard on and each agent's
// fleet status what statuses say, where web runs on both servers, or on second
// alone, and the fleet domain name serves it from both, its records live at
// Cloudflare.
func guardedStand(t *testing.T, name, domain string, secondAlone bool) (*dnsMoveStand, *fleetStatuses) {
	t.Helper()
	ms, statuses := guardedFleet(t)
	web := []string{ms.server, ms.second}
	if secondAlone {
		web = web[1:]
	}
	apply(t, ms.person, propose(t, ms.person, "Run web", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "service", Scope: ms.env, Name: "web"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
		}}},
		Servers: web,
	}))
	// web keeps no data, so a drain moves it.
	ms.f.engine.SetImageVolumes(func(context.Context, resource.Ref, []string, string) ([]string, bool) { return nil, true })
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	return ms, statuses
}

// look has the record keeper look twice now, as it does every 5 s.
func (ms *dnsMoveStand) look(t *testing.T) {
	t.Helper()
	for range 2 {
		if err := ms.f.server.fleetIngress.records.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// The guard judges each real way to take a server off a fleet domain on the
// evidence alone (ADR 0147, the review's real entry points): with both servers
// shown serving and ready, taking move-2 off the route and removing it from the
// fleet each plan as fine. Once the first server's status says
// its replicas aren't ready at their fleet addresses, each is refused by the
// guard's own reading, with nothing told what to decide, and says why.
func TestAFleetRemovalIsJudgedOnItsEvidence(t *testing.T) {
	const domain, name = "judged.example.com", "judged"
	ms, statuses := guardedStand(t, name, domain, false)
	plans := map[string]func() *dockwellv1.Change{
		"route": func() *dockwellv1.Change {
			return propose(t, ms.person, "Take move-2 off "+domain, fleetRouteEdit(ms, name, domain, ms.server))
		},
		"remove": func() *dockwellv1.Change {
			res, err := ms.person.PlanRemoveServer(t.Context(), connect.NewRequest(&dockwellv1.PlanRemoveServerRequest{ServerId: ms.second}))
			if err != nil {
				t.Fatal(err)
			}
			return res.Msg.GetChange()
		},
	}
	ways := slices.Sorted(func(yield func(string) bool) {
		for k := range plans {
			if !yield(k) {
				return
			}
		}
	})

	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	for _, way := range ways {
		if ch := plans[way](); ch.GetPlan().GetFleetOutage() {
			t.Errorf("%s: refused with both servers shown serving and ready: %v", way, ch.GetPlan().GetNotes())
		}
	}

	statuses.serve(ms.env, name, false, ms.server, ms.second)
	ms.look(t)
	for _, way := range ways {
		ch := plans[way]()
		if !ch.GetPlan().GetFleetOutage() {
			t.Errorf("%s: planned as fine with no replica ready: %v", way, ch.GetPlan().GetNotes())
			continue
		}
		if !slices.ContainsFunc(ch.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
			return strings.Contains(n.GetMessage(), "reaches no ready replica of web")
		}) {
			t.Errorf("%s: refused without saying no replica is ready: %v", way, ch.GetPlan().GetNotes())
		}
	}
}

// Draining the server that runs a fleet domain's only replica runs replacement
// first, through the real guard (ADR 0147, the re-check's H3): the drain plans
// as fine, with the source waiting on its replacement; once applied web runs on
// both servers and move-2 reads as draining; while no status shows the new
// replica ready, the source stays, and nothing is proposed; once one does, the
// source comes off on its own, and move-2 no longer reads as draining.
func TestADrainRunsReplacementFirstThroughTheGuard(t *testing.T) {
	const domain, name = "drained.example.com", "drained"
	ms, statuses := guardedStand(t, name, domain, true)
	statuses.serve(ms.env, name, false, ms.server, ms.second)
	ms.look(t)
	res, err := ms.person.PlanDrainServer(t.Context(), connect.NewRequest(&dockwellv1.PlanDrainServerRequest{ServerIds: []string{ms.second}}))
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Msg.GetChange()
	if ch.GetPlan().GetFleetOutage() || !slices.ContainsFunc(ch.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool { return n.GetReason() == "drain_replacing" }) {
		t.Fatalf("draining web's only server wasn't planned replacement first: %v", ch.GetPlan().GetNotes())
	}
	if got := ms.applyChange(t, ch); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the drain's first change: %v (%s)", got.GetState(), got.GetError())
	}
	placed := func() []string {
		var out []string
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			row, err := tx.GetResource(t.Context(), "service", ms.env, "web")
			if err != nil {
				return err
			}
			out, err = tx.Placement(t.Context(), row.ID, row.Revision)
			slices.Sort(out)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	both := []string{ms.server, ms.second}
	slices.Sort(both)
	if got := placed(); !slices.Equal(got, both) {
		t.Fatalf("the replacement didn't run beside its source: %v", got)
	}
	draining := func() string {
		res, err := ms.f.config.Fleet.Get(ms.second)
		if err != nil {
			t.Fatal(err)
		}
		return res.GetDrainChangeId()
	}
	eventually(t, "move-2 to read as drained by its drain", func() bool { return draining() == ch.GetId() })
	// No status shows the replacement ready: the source stays, for several ticks.
	time.Sleep(300 * time.Millisecond)
	if got := placed(); !slices.Equal(got, both) {
		t.Fatalf("the source came off with nothing shown to serve: %v", got)
	}
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	eventually(t, "the source to come off once its replacement is shown serving", func() bool {
		ms.look(t)
		return slices.Equal(placed(), []string{ms.server})
	})
	eventually(t, "move-2 to stop reading as draining", func() bool { return draining() == "" })
}

// Serving a fleet domain from one server again is refused until the change is
// accepted: nothing proves the one server keeps a record through it.
func TestServingFromOneServerIsGuarded(t *testing.T) {
	const domain, name = "single.example.com", "single"
	ms, statuses := guardedStand(t, name, domain, false)
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	res, err := ms.dom.PlanFleetDomain(ms.admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Msg.GetChange().GetPlan().GetFleetOutage() {
		t.Fatalf("serving %s from one server planned as fine: %v", domain, res.Msg.GetChange().GetPlan().GetNotes())
	}
}

// A move's Start only adds (departure 3): with the guard on and nothing shown
// serving, it applies, and the source keeps every record it served. Releasing
// the source then is refused, as nothing shows the new provider's records are
// served.
func TestAMoveStartKeepsTheSourceAndItsReleaseIsGuarded(t *testing.T) {
	withFleetGuard(t)
	ms := newDNSMoveStand(t)
	const domain = "release.example.com"
	before := ms.cf.Records("example.com")
	ms.establishMove(t, "release", domain)
	after := ms.cf.Records("example.com")
	if len(after) < 2 || len(after) < len(before) {
		t.Fatalf("a move's Start took records off the source: %d before, %d after", len(before), len(after))
	}
	err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		live := 0
		for i := range rows {
			if strings.EqualFold(rows[i].Name, domain) && rows[i].ProviderKind == "cloudflare" && rows[i].State == store.CloudflarePublished {
				live++
			}
		}
		if err == nil && live < 2 {
			t.Errorf("the source holds %d published records for %s after Start, want both servers'", live, domain)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	ms.delegateToHetzner(domain)
	plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Msg.GetChange().GetPlan().GetFleetOutage() {
		t.Errorf("releasing %s with nothing shown serving planned as fine: %v", domain, plan.Msg.GetChange().GetPlan().GetNotes())
	}
}

// A join that fails on the new server, whose rollback the guard refuses, keeps
// the server on the domain as the failed change left it, and Traffic path says
// which change was refused and why, naming the server to take off again.
func TestARefusedJoinRollbackStaysAndShowsOnTrafficPath(t *testing.T) {
	withFleetGuard(t)
	ms := newDNSMoveStand(t)
	const domain, name = "joined.example.com", "joined"
	if got := ms.applyChange(t, propose(t, ms.person, "Serve "+domain+" from "+ms.server, fleetRouteEdit(ms, name, domain, ms.server))); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("serve from the first server: %v (%s)", got.GetState(), got.GetError())
	}
	ms.putBackFleetRecords(t, domain)
	ms.ing.mu.Lock()
	ms.ing.refuseNext = true
	ms.ing.mu.Unlock()
	got := ms.applyChange(t, propose(t, ms.person, "Serve "+domain+" from both", fleetRouteEdit(ms, name, domain, ms.server, ms.second)))
	if got.GetState() == dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal("the join applied though move-2 refused its route")
	}
	err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		row, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
		if err != nil {
			return err
		}
		placed, err := tx.Placement(t.Context(), row.ID, row.Revision)
		if err == nil && !slices.Contains(placed, ms.second) {
			t.Errorf("a refused rollback took move-2 off %s anyway: %v", domain, placed)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	ms.dom.FleetRefusal = ms.f.engine.FleetRefusalOf
	path, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	if p := path.Msg.GetPath(); p.GetRefusedChange() == "" || p.GetRefusedReason() == "" || !slices.Contains(p.GetRefusedServerIds(), ms.second) {
		t.Fatalf("Traffic path doesn't show the refused rollback: change %q, reason %q, servers %v", p.GetRefusedChange(), p.GetRefusedReason(), p.GetRefusedServerIds())
	}
}

// A route whose port changes as a server comes off it is planned as refused:
// every status is of the port it dials now (the re-check's H2).
func TestAPortChangeWithARemovalIsGuarded(t *testing.T) {
	const domain, name = "port.example.com", "port"
	ms, statuses := guardedStand(t, name, domain, false)
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	edit := fleetRouteEdit(ms, name, domain, ms.server)
	edit.Spec.GetRoute().Port = 9999
	ch := propose(t, ms.person, "Change the port and take move-2 off", edit)
	if !ch.GetPlan().GetFleetOutage() {
		t.Fatalf("the old port proved the new one: %v", ch.GetPlan().GetNotes())
	}
	if err := ms.applyWithPasskey(t, ch); err == nil {
		t.Fatal("a port change with a removal applied without its code")
	}
}

// Two fleet domains in one Cloudflare zone, each proven alone, are both proven
// as the server they share is removed: each is read for its own records (the
// re-check's H1).
func TestTwoDomainsInOneZoneAreProvenTogether(t *testing.T) {
	ms, statuses := guardedStand(t, "aaa", "aaa.example.com", false)
	ms.seedLiveFleetDomainOnCloudflare(t, "bbb", "bbb.example.com")
	statuses.serve(ms.env, "aaa", true, ms.server, ms.second)
	statuses.mu.Lock()
	for _, st := range statuses.of {
		var more []*agentv1.FleetUpstreamStatus
		for _, u := range st.Upstreams {
			b := proto.CloneOf(u)
			b.Name = "bbb"
			more = append(more, b)
		}
		st.Upstreams = append(st.Upstreams, more...)
	}
	statuses.mu.Unlock()
	ms.look(t)
	for _, n := range []string{"aaa", "bbb"} {
		if ch := propose(t, ms.person, "Take move-2 off "+n, fleetRouteEdit(ms, n, n+".example.com", ms.server)); ch.GetPlan().GetFleetOutage() {
			t.Fatalf("%s alone was refused: %v", n, ch.GetPlan().GetNotes())
		}
	}
	res, err := ms.person.PlanRemoveServer(t.Context(), connect.NewRequest(&dockwellv1.PlanRemoveServerRequest{ServerId: ms.second}))
	if err != nil {
		t.Fatal(err)
	}
	if ch := res.Msg.GetChange(); ch.GetPlan().GetFleetOutage() {
		t.Errorf("both domains proven alone, and removing their shared server was refused: %v", ch.GetPlan().GetNotes())
	}
}

// changesSummed counts the changes whose summary starts with prefix, by state.
func changesSummed(t *testing.T, db *store.DB, prefix string) map[string]int {
	t.Helper()
	out := map[string]int{}
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		cs, err := tx.ListChanges(t.Context(), store.ChangePage{}, 200)
		for i := range cs {
			if strings.HasPrefix(cs[i].Summary, prefix) {
				out[cs[i].State]++
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// A lost replica is recovered through the real guard, replacement first, across
// a restart (ADR 0147, the re-check's "Also"): with nothing shown to serve the
// fleet domain from the other server, the recovery only adds the replacement
// beside the lost copy, once, and proposes nothing it would refuse; the control
// plane restarts; once a status shows the replacement ready, the copy comes off,
// and the replacement isn't added again.
func TestALostReplicaIsRecoveredThroughTheGuardAcrossARestart(t *testing.T) {
	const domain, name = "lost.example.com", "lost"
	withFleetGuard(t)
	statuses := &fleetStatuses{}
	var offset atomic.Int64
	prepare := func(srv *Server) {
		srv.fleetIngress.guarded.Status = statuses.read
		srv.changes.SetFleetLossEvery(50 * time.Millisecond)
		srv.changes.SetClock(func() time.Time { return time.Now().Add(time.Duration(offset.Load())) })
		// web keeps no data, so a recovery may move it.
		srv.changes.SetImageVolumes(func(context.Context, resource.Ref, []string, string) ([]string, bool) { return nil, true })
	}
	ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) { prepare(srv) })
	apply(t, ms.person, propose(t, ms.person, "Run web", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "service", Scope: ms.env, Name: "web"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
			Runs:      &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
			Placement: &resourcev1.Placement{Replicas: 1},
		}}},
	}))
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	var svcID string
	placed := func() []string {
		var out []string
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			row, err := tx.GetResource(t.Context(), "service", ms.env, "web")
			if err != nil {
				return err
			}
			svcID = row.ID
			out, err = tx.Placement(t.Context(), row.ID, row.Revision)
			slices.Sort(out)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := placed()
	if len(first) != 1 {
		t.Fatalf("web runs on %v, not one server", first)
	}
	source, target := first[0], ms.server
	if source == ms.server {
		target = ms.second
	}
	policy, err := ms.person.PlanFleetPlacement(t.Context(), connect.NewRequest(&dockwellv1.PlanFleetPlacementRequest{ServiceId: svcID, Enabled: proto.Bool(true), BoundSeconds: 120}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, policy.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the loss policy: %v (%s)", got.GetState(), got.GetError())
	}
	statuses.serve(ms.env, name, false, ms.server, ms.second)
	ms.look(t)

	agent, ok := ms.f.fakes.Load(source)
	if !ok {
		t.Fatalf("no agent for %s", source)
	}
	agent.(*testServer).stop()
	waitConnected(t, ms.f, source, false)
	offset.Store(int64(time.Hour))
	both := sortedStrings(source, target)
	eventually(t, "the replacement to run beside the lost copy", func() bool { return slices.Equal(placed(), both) })
	time.Sleep(300 * time.Millisecond)
	if got := placed(); !slices.Equal(got, both) {
		t.Fatalf("the copy came off with nothing shown to serve: %v", got)
	}
	if got := changesSummed(t, ms.f.store, "Replace lost replica of web"); len(got) != 0 {
		t.Errorf("a removal the guard refuses was proposed: %v", got)
	}

	// The control plane restarts; the lost server stays away.
	again, _ := beforeRuns.Load(t)
	srv, letIn := ms.f.restart(t, again.(func(*Server)))
	letIn()
	offset.Store(int64(2 * time.Hour))
	waitConnected(t, ms.f, target, true)
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	deadline := time.Now().Add(30 * time.Second)
	for !slices.Equal(placed(), []string{target}) {
		if time.Now().After(deadline) {
			t.Fatalf("the copy stayed once its replacement was shown serving, across a restart: %v", placed())
		}
		for range 2 {
			if err := srv.fleetIngress.records.Look(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		// Time passes for the engine, as the worker waits out its own start.
		offset.Add(int64(time.Minute))
		time.Sleep(20 * time.Millisecond)
	}
	if got := changesSummed(t, ms.f.store, "Add a replica of web"); got[string(store.ChangeApplied)] != 1 || len(got) != 1 {
		t.Errorf("the replacement was added other than once: %v", got)
	}
	// One change takes the copy off, committed (it may still be finishing on the
	// lost server), and none was discarded on the way.
	if got := changesSummed(t, ms.f.store, "Replace lost replica of web"); got[string(store.ChangeApplied)]+got[string(store.ChangeApplying)] != 1 || got[string(store.ChangeDiscarded)] != 0 {
		t.Errorf("the copy came off other than in one change: %v", got)
	}
}

func sortedStrings(s ...string) []string {
	slices.Sort(s)
	return s
}

// labelPool puts servers in pool, by a change.
func labelPool(t *testing.T, ms *dnsMoveStand, pool string, servers ...string) {
	t.Helper()
	res, err := ms.person.PlanServerLabels(t.Context(), connect.NewRequest(&dockwellv1.PlanServerLabelsRequest{ServerIds: servers, Set: []string{"pool:" + pool}}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, res.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("labels: %v (%s)", got.GetState(), got.GetError())
	}
}

// A reboot that drains first runs replacement first too, through the real guard
// (ADR 0147): with web's only replica on move-2 and nothing shown to serve the
// fleet domain from hz-1, the plan isn't refused; once applied, web runs on
// both, and the reboot waits, saying what for, with move-2 not asked to restart;
// once a status shows web ready on hz-1, the source comes off through the
// guard, and only then does move-2 restart, once.
func TestARebootWaitsForItsReplacementThroughTheGuard(t *testing.T) {
	const domain, name = "reboot.example.com", "reboot"
	// The reboot's own check that another ingress answers each fleet domain
	// over HTTPS (ADR 0140) reaches no real Caddy here: it passes, as this test
	// is of the wait before it.
	ms, statuses := guardedFleet(t, func(srv *Server) {
		srv.changes.SetDockerChecks(
			func(context.Context, string, string, []string) bool { return true },
			func(context.Context, resource.Ref, string) bool { return true },
		)
	})
	labelPool(t, ms, "web", ms.second)
	apply(t, ms.person, propose(t, ms.person, "Run web", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "service", Scope: ms.env, Name: "web"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
			Runs:      &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
			Placement: &resourcev1.Placement{Replicas: 1, Selector: "pool:web"},
		}}},
	}))
	labelPool(t, ms, "web", ms.server)
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	placed := func() []string {
		var out []string
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			row, err := tx.GetResource(t.Context(), "service", ms.env, "web")
			if err != nil {
				return err
			}
			out, err = tx.Placement(t.Context(), row.ID, row.Revision)
			slices.Sort(out)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := placed(); !slices.Equal(got, []string{ms.second}) {
		t.Fatalf("web runs on %v, not move-2", got)
	}
	statuses.serve(ms.env, name, false, ms.server, ms.second)
	ms.look(t)

	res, err := ms.person.PlanReboot(t.Context(), connect.NewRequest(&dockwellv1.PlanRebootRequest{ServerIds: []string{ms.second}, Drain: true}))
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Msg.GetChange()
	if ch.GetPlan().GetFleetOutage() || !slices.ContainsFunc(ch.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool { return n.GetReason() == "drain_replacing" }) {
		t.Fatalf("the reboot's drain wasn't planned replacement first: %v", ch.GetPlan().GetNotes())
	}
	if err := ms.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	waitChange(t, ms.person, ch.GetId(), "the reboot to wait for web to come off move-2", func(c *dockwellv1.Change) bool {
		return slices.ContainsFunc(c.GetSteps(), func(st *dockwellv1.StepProgress) bool {
			return st.GetState() == dockwellv1.StepState_STEP_STATE_WAITING && strings.HasPrefix(st.GetMessage(), "Waiting for web to come off move-2")
		})
	})
	both := sortedStrings(ms.server, ms.second)
	if got := placed(); !slices.Equal(got, both) {
		t.Fatalf("the replacement didn't run beside its source: %v", got)
	}
	time.Sleep(300 * time.Millisecond)
	ms.boots.mu.Lock()
	early := ms.boots.reboots
	ms.boots.mu.Unlock()
	if early != 0 || !slices.Equal(placed(), both) {
		t.Fatalf("move-2 restarted, or its replica came off, with nothing shown to serve: %d reboots, on %v", early, placed())
	}

	statuses.serve(ms.env, name, true, ms.server, ms.second)
	restarting := func(c *dockwellv1.Change) bool {
		return slices.ContainsFunc(c.GetSteps(), func(st *dockwellv1.StepProgress) bool {
			return st.GetState() == dockwellv1.StepState_STEP_STATE_WAITING && strings.Contains(st.GetMessage(), "is restarting")
		})
	}
	deadline := time.Now().Add(20 * time.Second)
	for !restarting(getChange(t, ms.person, ch.GetId())) {
		if time.Now().After(deadline) {
			t.Fatalf("the reboot didn't go on once web served from hz-1: web on %v", placed())
		}
		ms.look(t)
		time.Sleep(20 * time.Millisecond)
	}
	if got := placed(); !slices.Equal(got, []string{ms.server}) {
		t.Fatalf("move-2 restarts with web still on it: %v", got)
	}
	agent, _ := ms.f.fakes.Load(ms.second)
	ms.boots.reboot(t, ms.f, agent.(*testServer), "boot-after-drain")
	if err := ms.f.engine.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	done := waitChange(t, ms.person, ch.GetId(), "the reboot to end", func(c *dockwellv1.Change) bool {
		return c.GetState() == dockwellv1.ChangeState_CHANGE_STATE_APPLIED || c.GetState() == dockwellv1.ChangeState_CHANGE_STATE_FAILED
	})
	if done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the reboot ended %v: %s", done.GetState(), done.GetError())
	}
	ms.boots.mu.Lock()
	defer ms.boots.mu.Unlock()
	if ms.boots.reboots != 1 {
		t.Errorf("move-2 was asked to restart %d times, want once", ms.boots.reboots)
	}
}

// A reboot of the one server a pinned app a fleet route sends to runs on is
// reviewed as an outage: its plan is refused, applying it without the plan's
// code is refused, and the server restarts only once the person stops serving
// anyway, the pinned copy the plan's own acknowledged exception (the re-check's
// pinned reboot).
func TestAPinnedRebootIsAnAcknowledgedOutage(t *testing.T) {
	const domain, name = "pinned.example.com", "pinned"
	ms, statuses := guardedFleet(t, func(srv *Server) {
		srv.changes.SetDockerChecks(
			func(context.Context, string, string, []string) bool { return true },
			func(context.Context, resource.Ref, string) bool { return true },
		)
	})
	apply(t, ms.person, propose(t, ms.person, "Run web", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "service", Scope: ms.env, Name: "web"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
		}}},
		Servers: []string{ms.second},
	}))
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	res, err := ms.person.PlanReboot(t.Context(), connect.NewRequest(&dockwellv1.PlanRebootRequest{ServerIds: []string{ms.second}, Drain: true}))
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Msg.GetChange()
	if !ch.GetPlan().GetFleetOutage() {
		t.Fatalf("rebooting the only server of a pinned fleet app planned as fine: %v", ch.GetPlan().GetNotes())
	}
	if err := ms.applyWithPasskey(t, ch); err == nil || !strings.Contains(err.Error(), "Stop serving anyway") {
		t.Fatalf("the reboot applied without its code: %v", err)
	}
	ms.boots.mu.Lock()
	early := ms.boots.reboots
	ms.boots.mu.Unlock()
	if early != 0 {
		t.Fatal("move-2 restarted though the reboot was refused")
	}
	fp := ch.GetPlan().GetFingerprint()
	if _, err := ms.person.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id: ch.GetId(), Fingerprint: fp, Proof: rootProof(t, ms.b, ch), AcceptFleetOutage: fp[:8],
	})); err != nil {
		t.Fatalf("stopping serving anyway: %v", err)
	}
	waitChange(t, ms.person, ch.GetId(), "move-2 to restart once the outage was accepted", func(*dockwellv1.Change) bool {
		ms.boots.mu.Lock()
		defer ms.boots.mu.Unlock()
		return ms.boots.reboots > 0
	})
}
