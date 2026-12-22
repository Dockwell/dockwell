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

// names is a stand server's name: hz-1, or move-2.
func (ms *dnsMoveStand) names(id string) string {
	if id == ms.second {
		return "move-2"
	}
	return "hz-1"
}

// placedWeb is where web runs now, sorted.
func placedWeb(t *testing.T, ms *dnsMoveStand) []string {
	t.Helper()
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

// restartNoted says the plan states a move of web as a restart on where, and
// whether it says web is unavailable until then.
func restartNoted(ch *dockwellv1.Change, where string) (noted, unavailable bool) {
	for _, n := range ch.GetPlan().GetNotes() {
		if n.GetReason() == "fleet_restart" && len(n.GetNames()) >= 2 && n.GetNames()[0] == "web" && n.GetNames()[1] == where {
			return true, len(n.GetNames()) > 2 && n.GetNames()[2] == "unavailable"
		}
	}
	return false, false
}

// Draining the server that runs a fleet domain's only replica moves it, which
// keeps its count of copies: a restart, stated on the plan, applied with ordinary
// approval and no outage to accept, through the real guard (ADR 0147, round 5).
func TestASingleReplicaDrainIsARestart(t *testing.T) {
	const domain, name = "drained.example.com", "drained"
	ms, statuses := guardedStand(t, name, domain, true)
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	res, err := ms.person.PlanDrainServer(t.Context(), connect.NewRequest(&dockwellv1.PlanDrainServerRequest{ServerIds: []string{ms.second}}))
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Msg.GetChange()
	if noted, unavailable := restartNoted(ch, "hz-1"); ch.GetPlan().GetFleetOutage() || !noted || !unavailable {
		t.Fatalf("draining web's only server didn't plan as its restart on hz-1: outage %v, %v", ch.GetPlan().GetFleetOutage(), ch.GetPlan().GetNotes())
	}
	if got := ms.applyChange(t, ch); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the drain: %v (%s)", got.GetState(), got.GetError())
	}
	if got := placedWeb(t, ms); !slices.Equal(got, []string{ms.server}) {
		t.Errorf("web runs on %v after the drain, want hz-1", got)
	}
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
	if p := path.Msg.GetPath(); p.GetRefusedChange() == "" || p.GetRefusedReason() == "" || p.GetRefusedGap().GetReason() == "" || p.GetRefusedGap().GetFamily() == 0 || !slices.Contains(p.GetRefusedServerIds(), ms.second) {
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

// A lost replica's recovery moves it in one change, as main does: a restart of
// web on the server that's left, stated on the plan and not refused, through
// the real guard (ADR 0147, round 5).
func TestALostReplicaIsRecoveredThroughTheGuard(t *testing.T) {
	const domain, name = "lost.example.com", "lost"
	withFleetGuard(t)
	statuses := &fleetStatuses{}
	var offset atomic.Int64
	ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
		srv.fleetIngress.guarded.Status = statuses.read
		srv.changes.SetFleetLossEvery(50 * time.Millisecond)
		srv.changes.SetClock(func() time.Time { return time.Now().Add(time.Duration(offset.Load())) })
		// web keeps no data, so a recovery may move it.
		srv.changes.SetImageVolumes(func(context.Context, resource.Ref, []string, string) ([]string, bool) { return nil, true })
	})
	apply(t, ms.person, propose(t, ms.person, "Run web", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "service", Scope: ms.env, Name: "web"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
			Runs:      &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
			Placement: &resourcev1.Placement{Replicas: 1},
		}}},
	}))
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	first := placedWeb(t, ms)
	if len(first) != 1 {
		t.Fatalf("web runs on %v, not one server", first)
	}
	source, target := first[0], ms.server
	if source == ms.server {
		target = ms.second
	}
	var svcID string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		row, err := tx.GetResource(t.Context(), "service", ms.env, "web")
		svcID = row.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	policy, err := ms.person.PlanFleetPlacement(t.Context(), connect.NewRequest(&dockwellv1.PlanFleetPlacementRequest{ServiceId: svcID, Enabled: proto.Bool(true), BoundSeconds: 120}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, policy.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the loss policy: %v (%s)", got.GetState(), got.GetError())
	}
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	agent, ok := ms.f.fakes.Load(source)
	if !ok {
		t.Fatalf("no agent for %s", source)
	}
	agent.(*testServer).stop()
	waitConnected(t, ms.f, source, false)
	offset.Store(int64(time.Hour))
	deadline := time.Now().Add(20 * time.Second)
	for !slices.Equal(placedWeb(t, ms), []string{target}) {
		if time.Now().After(deadline) {
			t.Fatalf("the lost replica wasn't recovered through the guard: web on %v", placedWeb(t, ms))
		}
		offset.Add(int64(time.Minute))
		time.Sleep(20 * time.Millisecond)
	}
	var recovery store.Change
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		cs, err := tx.ListChanges(t.Context(), store.ChangePage{}, 20)
		for i := range cs {
			if strings.HasPrefix(cs[i].Summary, "Replace lost replica of web") {
				recovery = cs[i]
			}
		}
		return err
	}); err != nil || recovery.ID == "" {
		t.Fatalf("no recovery change: %v", err)
	}
	c := getChange(t, ms.person, recovery.ID)
	if noted, _ := restartNoted(c, ms.names(target)); c.GetPlan().GetFleetOutage() || !noted {
		t.Errorf("the recovery wasn't planned as web's restart on %s: %v", ms.names(target), c.GetPlan().GetNotes())
	}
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

// A reboot that drains first moves a scheduled replica off, as main does: the
// move is a restart, stated on the plan and not refused, and the server restarts
// once web runs elsewhere (ADR 0147, round 5).
func TestASingleReplicaRebootIsARestart(t *testing.T) {
	const domain, name = "reboot.example.com", "reboot"
	// The reboot's own check that another ingress answers each fleet domain
	// over HTTPS (ADR 0140) reaches no real Caddy here: it passes.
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
	if got := placedWeb(t, ms); !slices.Equal(got, []string{ms.second}) {
		t.Fatalf("web runs on %v, not move-2", got)
	}
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	res, err := ms.person.PlanReboot(t.Context(), connect.NewRequest(&dockwellv1.PlanRebootRequest{ServerIds: []string{ms.second}, Drain: true}))
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Msg.GetChange()
	if noted, _ := restartNoted(ch, "hz-1"); ch.GetPlan().GetFleetOutage() || !noted {
		t.Fatalf("the reboot's move wasn't planned as web's restart on hz-1: outage %v, %v", ch.GetPlan().GetFleetOutage(), ch.GetPlan().GetNotes())
	}
	if err := ms.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	waitChange(t, ms.person, ch.GetId(), "move-2 to restart", func(*dockwellv1.Change) bool {
		ms.boots.mu.Lock()
		defer ms.boots.mu.Unlock()
		return ms.boots.reboots > 0
	})
	if got := placedWeb(t, ms); !slices.Equal(got, []string{ms.server}) {
		t.Errorf("move-2 restarted with web on %v, want hz-1", got)
	}
}

// A pinned single copy that reboots keeps main's downtime warning: the plan
// says it stays and is down while its server restarts, and ordinary approval
// applies it (ADR 0118, ADR 0147 round 5).
func TestAPinnedRebootKeepsItsDowntimeWarning(t *testing.T) {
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
	if ch.GetPlan().GetFleetOutage() || !slices.ContainsFunc(ch.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool { return n.GetReason() == "drain_pinned" }) {
		t.Fatalf("the pinned reboot didn't keep its downtime warning: outage %v, %v", ch.GetPlan().GetFleetOutage(), ch.GetPlan().GetNotes())
	}
	if err := ms.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	waitChange(t, ms.person, ch.GetId(), "move-2 to restart", func(*dockwellv1.Change) bool {
		ms.boots.mu.Lock()
		defer ms.boots.mu.Unlock()
		return ms.boots.reboots > 0
	})
}
