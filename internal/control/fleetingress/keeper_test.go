// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// fakeAgent is one server's agent: what it was given, and what its ingress says
// is in flight to each address.
type fakeAgent struct {
	mu          sync.Mutex
	given       []*agentv1.PutFleetCall
	inFlight    map[string]uint32
	asked       int
	direct      bool
	selected    bool
	targetReads []uint32
	targetPolls int
}

func (f *fakeAgent) BalancesFleet() bool { return true }

func (f *fakeAgent) FleetAddress() bool { return f.direct }

func (f *fakeAgent) PutFleet(_ context.Context, call *agentv1.PutFleetCall) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.given = append(f.given, call)
	return call.GetGeneration(), nil
}

func (f *fakeAgent) FleetStatus(context.Context) (*agentv1.FleetStatusResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	// It answers for the list it was given last, as an agent does.
	out := &agentv1.FleetStatusResult{}
	draining := map[string]bool{}
	if len(f.given) > 0 {
		last := f.given[len(f.given)-1]
		out.Generation = last.GetGeneration()
		for _, r := range last.GetRoutes() {
			if f.direct && r.GetLocalAddress() != "" {
				out.Upstreams = append(out.Upstreams, &agentv1.FleetUpstreamStatus{
					Environment: r.GetEnvironment(), Name: r.GetName(), FleetAddress: r.GetLocalAddress(), FleetAddressReady: true,
					FleetAddressSelected: f.selected,
				})
			}
			for _, u := range r.GetUpstreams() {
				draining[u.GetAddress()] = u.GetDraining()
				if f.direct && u.GetFleetAddress() != "" {
					out.Upstreams = append(out.Upstreams, &agentv1.FleetUpstreamStatus{
						Environment: r.GetEnvironment(), Name: r.GetName(), ServerId: u.GetServerId(), FleetAddress: u.GetFleetAddress(),
						FleetAddressReady: true, FleetAddressSelected: f.selected,
					})
				}
			}
		}
		for _, target := range last.GetTargets() {
			var open uint32
			if target.GetDraining() {
				f.targetPolls++
				if len(f.targetReads) > 0 {
					open, f.targetReads = f.targetReads[0], f.targetReads[1:]
				}
			}
			out.Targets = append(out.Targets, &agentv1.FleetTargetStatus{
				FleetAddress: target.GetFleetAddress(), Environment: target.GetEnvironment(), Service: target.GetService(),
				Stamped: true, Draining: target.GetDraining(), OpenSockets: open,
			})
		}
	}
	for a, n := range f.inFlight {
		out.Upstreams = append(out.Upstreams, &agentv1.FleetUpstreamStatus{Environment: "env_a", Name: "www", Address: a, ServerId: "srv_2", InFlight: n, Draining: draining[a]})
		// Each look, one fewer is on its way.
		if n > 0 {
			f.inFlight[a] = n - 1
		}
	}
	return out, nil
}

func (f *fakeAgent) last() *agentv1.PutFleetCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.given) == 0 {
		return nil
	}
	return f.given[len(f.given)-1]
}

type fakeAgents struct {
	mu        sync.Mutex
	connected []string
	agents    map[string]*fakeAgent
}

func (f *fakeAgents) Connected() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.connected)
}

func (f *fakeAgents) Balancer(server string) (Balancer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.agents[server]
	return a, ok
}

type fakeHealth struct{ in Inputs }

func (h fakeHealth) Addresses(ref resource.Ref, server string) []Address {
	return h.in.Addresses(Replica{Server: server, Environment: ref.Scope, Service: ref.Name})
}

func (fakeHealth) Replica(resource.Ref, string) dockwellv1.HealthState {
	return dockwellv1.HealthState_HEALTH_STATE_HEALTHY
}

type fakeMesh struct {
	in    Inputs
	mu    sync.Mutex
	fn    func(string) []*agentv1.MeshIngress
	woken int
}

func (m *fakeMesh) Members() map[string]Member { return m.in.Mesh }
func (m *fakeMesh) SetIngress(fn func(string) []*agentv1.MeshIngress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fn = fn
}

func (m *fakeMesh) Wake() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.woken++
}

func newKeeper(t *testing.T) (*Keeper, *fakeAgents, *fakeMesh) {
	t.Helper()
	in := threeServers()
	agents := &fakeAgents{connected: []string{"srv_1", "srv_2", "srv_3"}, agents: map[string]*fakeAgent{
		"srv_1": {inFlight: map[string]uint32{}}, "srv_2": {inFlight: map[string]uint32{}}, "srv_3": {inFlight: map[string]uint32{}},
	}}
	mesh := &fakeMesh{in: in}
	k := &Keeper{
		Agents: agents, Health: fakeHealth{in}, Mesh: mesh,
		Routes: func(context.Context) ([]Route, error) { return slices.Clone(in.Routes), nil },
		Servers: func() []*dockwellv1.Server {
			var out []*dockwellv1.Server
			for _, s := range in.Servers {
				out = append(out, &dockwellv1.Server{Id: s.ID, Name: s.Name, Labels: map[string]string{RegionLabel: s.Region}})
			}
			return out
		},
	}
	return k, agents, mesh
}

func TestTheKeeperGivesEachServerItsRoutesOnceAndAgainAfterAReconnect(t *testing.T) {
	k, agents, mesh := newKeeper(t)
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	web3 := agents.agents["srv_3"]
	got := web3.last()
	if got == nil || len(got.GetRoutes()) != 1 || len(got.GetRoutes()[0].GetUpstreams()) != 2 || got.GetGeneration() == 0 {
		t.Fatalf("web-3 was given %v", got)
	}
	if mesh.woken != 1 || len(mesh.fn("srv_3")) != 2 {
		t.Errorf("the private network was woken %d times, with web-3's paths %v", mesh.woken, mesh.fn("srv_3"))
	}
	// Nothing changed: nothing more is sent, and the private network isn't woken.
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(web3.given); n != 1 || mesh.woken != 1 {
		t.Errorf("an unchanged fleet sent web-3 %d lists, and woke the private network %d times", n, mesh.woken)
	}
	// web-3 drops and comes back: it's given its routes again.
	agents.mu.Lock()
	agents.connected = []string{"srv_1", "srv_2"}
	agents.mu.Unlock()
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	agents.mu.Lock()
	agents.connected = []string{"srv_1", "srv_2", "srv_3"}
	agents.mu.Unlock()
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(web3.given); n != 2 {
		t.Errorf("web-3, back, was given %d lists in all, want 2", n)
	}
	// The route goes: each server that had it is given an empty list, once.
	k.Routes = func(context.Context) ([]Route, error) { return nil, nil }
	for range 2 {
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if last := web3.last(); len(web3.given) != 3 || len(last.GetRoutes()) != 0 {
		t.Errorf("with no fleet route left, web-3 was given %d lists, the last %v", len(web3.given), last)
	}
}

func TestADrainWaitsForEveryIngressAndPutsTheReplicaBack(t *testing.T) {
	k, agents, _ := newKeeper(t)
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	// web-3's ingress has three requests on their way to web-2's replica.
	web3 := agents.agents["srv_3"]
	web3.mu.Lock()
	web3.inFlight["10.112.16.5:8080"] = 3
	web3.mu.Unlock()
	ref := resource.Ref{Kind: "service", Scope: "env_a", Name: "web"}
	started := time.Now()
	release := k.Drain(t.Context(), ref, "srv_2", false)
	if web3.asked < 3 {
		t.Errorf("the drain asked web-3 %d times, so it didn't wait for the 3 in flight", web3.asked)
	}
	if time.Since(started) > DrainFor {
		t.Errorf("the drain took %s, past its bound", time.Since(started))
	}
	for _, u := range web3.last().GetRoutes()[0].GetUpstreams() {
		if u.GetServerId() == "srv_2" && !u.GetDraining() {
			t.Errorf("while draining, web-3 still sends to web-2's replica: %v", u)
		}
	}
	release()
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The container it stopped stays out, though its report still says it.
	if got := addresses(web3.last().GetRoutes()[0].GetUpstreams()); slices.Contains(got, "10.112.16.5:8080") {
		t.Errorf("after the drain, web-3 sends to the container that left: %v", got)
	}
}

func TestADrainOfAServiceWithNoFleetRouteTakesNothing(t *testing.T) {
	k, agents, _ := newKeeper(t)
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := len(agents.agents["srv_3"].given)
	release := k.Drain(t.Context(), resource.Ref{Kind: "service", Scope: "env_a", Name: "worker"}, "srv_2", false)
	release()
	if after := len(agents.agents["srv_3"].given); after != before {
		t.Errorf("draining a service no fleet route sends to changed web-3's list")
	}
}

// A path stays open for LingerFor after its replica leaves every list, so what was
// on its way there ends rather than being dropped (the review's M2).
func TestAPathOutlivesItsReplicaForADrain(t *testing.T) {
	k, _, mesh := newKeeper(t)
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	k.Now = func() time.Time { return now }
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(mesh.fn("srv_3")) != 2 {
		t.Fatalf("web-3's paths are %v", mesh.fn("srv_3"))
	}
	// web-2's replica turns unhealthy: it leaves the lists at once, its path doesn't.
	k.Health = fakeHealth{in: Inputs{Addresses: func(r Replica) []Address {
		if r.Server == "srv_1" {
			return []Address{{Address: "10.112.0.5", Container: "c1"}}
		}
		return nil
	}}}
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan, _ := k.Plan()
	if got := addresses(upstreams(plan, "srv_3")); slices.Contains(got, "10.112.16.5:8080") {
		t.Errorf("web-3 still sends to web-2's unhealthy replica: %v", got)
	}
	if !slices.ContainsFunc(mesh.fn("srv_3"), func(p *agentv1.MeshIngress) bool { return p.GetTo() == "10.112.16.5" }) {
		t.Fatal("the path closed with its upstream")
	}
	now = now.Add(LingerFor + time.Second)
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(mesh.fn("srv_3"), func(p *agentv1.MeshIngress) bool { return p.GetTo() == "10.112.16.5" }) {
		t.Error("the path is still open past LingerFor")
	}
}

// openerMesh is a private network that says which paths each server holds.
type openerMesh struct {
	*fakeMesh
	held func(server string) ([]*agentv1.MeshIngress, bool)
}

func (m openerMesh) Applied(server string) ([]*agentv1.MeshIngress, bool) { return m.held(server) }

// N6: a mesh policy that changes while a drain runs leaves every path unconfirmed
// for a moment. The lists keep what each server was given, so the replica stays
// draining everywhere, and the drain still waits for what's on its way to it.
func TestADrainHoldsAcrossAPolicyChange(t *testing.T) {
	k, agents, mesh := newKeeper(t)
	var mu sync.Mutex
	confirmed := true
	k.Mesh = openerMesh{fakeMesh: mesh, held: func(server string) ([]*agentv1.MeshIngress, bool) {
		mu.Lock()
		defer mu.Unlock()
		if !confirmed {
			return nil, true // a new policy is on its way, and nothing it holds is known
		}
		return mesh.fn(server), true
	}}
	k.init()
	k.Mesh.SetIngress(k.paths)
	for range 2 { // the first opens the paths, the second lists what they reach
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	web2, web3 := agents.agents["srv_2"], agents.agents["srv_3"]
	if got := addresses(web3.last().GetRoutes()[0].GetUpstreams()); len(got) != 2 {
		t.Fatalf("web-3 sends to %v before the drain", got)
	}
	web3.mu.Lock()
	web3.inFlight["10.112.16.5:8080"] = 12 // 3 s of looks, past the next push
	web3.mu.Unlock()
	before2, before3 := len(web2.given), len(web3.given)
	ref := resource.Ref{Kind: "service", Scope: "env_a", Name: "web"}
	k.DrainBound = 5 * time.Second
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.Drain(t.Context(), ref, "srv_2", false)()
	}()
	// The policy changes as the drain starts.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	confirmed = false
	mu.Unlock()
	<-done
	if web3.asked < 12 {
		t.Errorf("the drain asked web-3 %d times, so it didn't wait for the 12 in flight", web3.asked)
	}
	if len(web3.given) == before3 {
		t.Fatal("web-3 wasn't given the list that drains web-2's replica")
	}
	for _, call := range web3.given[before3:] {
		for _, u := range call.GetRoutes()[0].GetUpstreams() {
			if u.GetServerId() == "srv_2" && !u.GetDraining() {
				t.Errorf("web-3 was given web-2's replica back mid-drain: %v", call)
			}
		}
		if len(call.GetRoutes()[0].GetUpstreams()) == 0 {
			t.Errorf("web-3, which runs no replica, was given an empty list: %v", call)
		}
	}
	for _, call := range web2.given[before2:] {
		if len(call.GetRoutes()) > 0 && len(call.GetRoutes()[0].GetUpstreams()) > 0 && !call.GetRoutes()[0].GetLocalDraining() {
			t.Errorf("web-2 was told to send to its own draining replica again: %v", call)
		}
	}
}

// N11: a drain just after the control plane starts reads the fleet first, and
// tries again while it can't, up to its bound.
func TestADrainJustAfterAStartReadsTheFleetFirst(t *testing.T) {
	k, agents, _ := newKeeper(t)
	read := k.Routes
	fails := 2
	k.Routes = func(ctx context.Context) ([]Route, error) {
		if fails > 0 {
			fails--
			return nil, errors.New("the store isn't there yet")
		}
		return read(ctx)
	}
	k.FirstRead = 5 * time.Second
	ref := resource.Ref{Kind: "service", Scope: "env_a", Name: "web"}
	release := k.Drain(t.Context(), ref, "srv_2", false)
	if fails != 0 || !k.hasRead() {
		t.Fatalf("the drain didn't read the fleet again: %d failures left", fails)
	}
	for _, u := range agents.agents["srv_3"].last().GetRoutes()[0].GetUpstreams() {
		if u.GetServerId() == "srv_2" && !u.GetDraining() {
			t.Errorf("the drain read the fleet but didn't drain web-2's replica: %v", u)
		}
	}
	release()

	// One that never reads it goes on at its bound, with nothing drained.
	k2, agents2, _ := newKeeper(t)
	k2.Routes = func(context.Context) ([]Route, error) { return nil, errors.New("the store isn't there") }
	k2.FirstRead = 600 * time.Millisecond
	started := time.Now()
	k2.Drain(t.Context(), ref, "srv_2", false)()
	if took := time.Since(started); took < k2.FirstRead || took > 5*time.Second {
		t.Errorf("a drain that can't read the fleet took %s", took)
	}
	if agents2.agents["srv_3"].last() != nil {
		t.Error("a drain that couldn't read the fleet gave a server a list")
	}
}

// N11: a rollback's drain waits RollbackDrainFor at most, less than another's.
func TestARollbackDrainsForLess(t *testing.T) {
	k, agents, _ := newKeeper(t)
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	web3 := agents.agents["srv_3"]
	web3.mu.Lock()
	web3.inFlight["10.112.16.5:8080"] = 1 << 30 // never done
	web3.mu.Unlock()
	k.DrainBound, k.RollbackBound = 20*time.Second, 400*time.Millisecond
	ref := resource.Ref{Kind: "service", Scope: "env_a", Name: "web"}
	started := time.Now()
	k.Drain(t.Context(), ref, "srv_2", true)()
	if took := time.Since(started); took < k.RollbackBound || took > 5*time.Second {
		t.Errorf("a rollback's drain took %s, want its bound of %s", took, k.RollbackBound)
	}
	if RollbackDrainFor >= DrainFor {
		t.Errorf("a rollback drains for %s, no less than another's %s", RollbackDrainFor, DrainFor)
	}
}

// N11: a path that lingers when the control plane stops still lingers when it
// starts again, until its time is up.
func TestALingeringPathOutlivesARestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fleet-lingering.json")
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	k, _, _ := newKeeper(t)
	k.LingerFile, k.Now = file, func() time.Time { return now }
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	onlyWeb1 := fakeHealth{in: Inputs{Addresses: func(r Replica) []Address {
		if r.Server == "srv_1" {
			return []Address{{Address: "10.112.0.5", Container: "c1"}}
		}
		return nil
	}}}
	k.Health = onlyWeb1
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	toWeb2 := func(m *fakeMesh) bool {
		return slices.ContainsFunc(m.fn("srv_3"), func(p *agentv1.MeshIngress) bool { return p.GetTo() == "10.112.16.5" })
	}

	// The control plane starts again 10 s later.
	now = now.Add(10 * time.Second)
	again, _, mesh := newKeeper(t)
	again.LingerFile, again.Now, again.Health = file, func() time.Time { return now }, onlyWeb1
	if err := again.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !toWeb2(mesh) {
		t.Fatalf("after a restart, the path to web-2's replica that left closed at once: %v", mesh.fn("srv_3"))
	}
	now = now.Add(LingerFor)
	if err := again.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if toWeb2(mesh) {
		t.Error("the path lingered past LingerFor from when its replica left")
	}
}

// startMesh is the private network just after the control plane starts: a member
// runs, and is heard from, once its agent has reported.
type startMesh struct {
	*fakeMesh
	mu    sync.Mutex
	heard map[string]bool
}

func (m *startMesh) Heard(server string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.heard[server]
}

func (m *startMesh) Members() map[string]Member {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]Member{}
	for s, member := range m.in.Mesh {
		if m.heard[s] {
			out[s] = member
		}
	}
	return out
}

// heardHealth says a replica's addresses once its server's agent has reported.
type heardHealth struct {
	fakeHealth
	mesh *startMesh
}

func (h heardHealth) Addresses(ref resource.Ref, server string) []Address {
	if !h.mesh.Heard(server) {
		return nil
	}
	return h.fakeHealth.Addresses(ref, server)
}

// N13: a control-plane start shrinks nothing. Its agents come back 30 s apart,
// web-3, which runs no replica, first: until each has been heard from, what it
// was given stays, so no list loses a replica and no path closes.
func TestAStartShrinksNothingWhileAgentsComeBack(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fleet-plan.json")
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	before, _, _ := newKeeper(t)
	before.PlanFile, before.Now = file, func() time.Time { return now }
	for range 2 {
		if err := before.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	had, _ := before.Plan()
	if len(upstreams(had, "srv_3")) != 2 || len(had.Paths["srv_3"]) != 2 {
		t.Fatalf("before the restart web-3 had %v and paths %v", upstreams(had, "srv_3"), had.Paths["srv_3"])
	}

	// The control plane starts again a moment later.
	now = now.Add(5 * time.Second)
	k, agents, fm := newKeeper(t)
	mesh := &startMesh{fakeMesh: fm, heard: map[string]bool{}}
	k.Mesh, k.PlanFile, k.Now = mesh, file, func() time.Time { return now }
	k.Health = heardHealth{fakeHealth: fakeHealth{in: threeServers()}, mesh: mesh}
	agents.connected = nil
	k.Init()
	for server, want := range had.Paths {
		if got := mesh.fn(server); len(got) != len(want) {
			t.Errorf("before its first read, the keeper gives %s the paths %v, not the %v it had", server, got, want)
		}
	}
	back := func(server string) {
		agents.mu.Lock()
		agents.connected = append(agents.connected, server)
		agents.mu.Unlock()
		mesh.mu.Lock()
		mesh.heard[server] = true
		mesh.mu.Unlock()
	}
	for step := range 51 { // 100 s of refreshes, every 2 s
		switch step {
		case 0:
			back("srv_3")
		case 15:
			back("srv_1")
		case 30:
			back("srv_2")
		}
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := agents.agents["srv_3"].last(); got == nil || len(got.GetRoutes()) != 1 || len(got.GetRoutes()[0].GetUpstreams()) != 2 {
			t.Fatalf("%d s after the start, web-3 was given %v", step*2, got)
		}
		for server, want := range had.Paths {
			for _, p := range want {
				if !slices.ContainsFunc(mesh.fn(server), func(q *agentv1.MeshIngress) bool { return pathKey(q) == pathKey(p) }) {
					t.Fatalf("%d s after the start, %s's path %v closed", step*2, server, p)
				}
			}
		}
		now = now.Add(Every)
	}
	if k.holding {
		t.Error("with every server heard from for long enough, the keeper still holds to the old plan")
	}
	if n := len(agents.agents["srv_3"].given); n > 2 {
		t.Errorf("web-3 was given %d lists across the start, where nothing changed", n)
	}
}

func TestAdmissionKeepsStaleReplicasOutOfUpstreamsAndPaths(t *testing.T) {
	k, agents, mesh := newKeeper(t)
	k.Excluded = func() map[string]bool { return map[string]bool{"srv_2": true} }
	held := Compute(threeServers())
	k.Init()
	k.mu.Lock()
	k.held, k.plan, k.holding = held, held, true
	k.startedAt = k.now()
	k.mu.Unlock()
	for range 2 {
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := agents.agents["srv_3"].last()
	if got == nil || len(got.GetRoutes()) == 0 || len(got.GetRoutes()[0].GetUpstreams()) != 1 ||
		got.GetRoutes()[0].GetUpstreams()[0].GetServerId() != "srv_1" {
		t.Fatalf("another ingress received a stale replica: %v", got)
	}
	if got := mesh.fn("srv_2"); len(got) != 0 {
		t.Fatalf("the returning server was sent mesh paths: %v", got)
	}
	if got := mesh.fn("srv_3"); len(got) != 1 {
		t.Fatalf("another server got paths to the returning replica: %v", got)
	}
	if got := agents.agents["srv_2"].last(); got != nil {
		t.Fatalf("the returning server got an ingress list: %v", got)
	}
}

// N13: a start holds to the old plan for StartHold at most, as a server that never
// comes back, removed while the control plane was away, would hold it forever.
func TestAStartHoldsTheOldPlanForAWhileAtMost(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fleet-plan.json")
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	before, _, _ := newKeeper(t)
	before.PlanFile, before.Now = file, func() time.Time { return now }
	if err := before.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	k, agents, fm := newKeeper(t)
	mesh := &startMesh{fakeMesh: fm, heard: map[string]bool{"srv_1": true, "srv_3": true}}
	k.Mesh, k.PlanFile, k.Now = mesh, file, func() time.Time { return now }
	k.Health = heardHealth{fakeHealth: fakeHealth{in: threeServers()}, mesh: mesh}
	agents.connected = []string{"srv_1", "srv_3"}
	k.Init()
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := addresses(upstreams(k.plan, "srv_3")); len(got) != 2 {
		t.Fatalf("at the start, web-3 is given %v", got)
	}
	now = now.Add(StartHold)
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := addresses(upstreams(k.plan, "srv_3")); !slices.Equal(got, []string{"10.112.0.5:8080"}) {
		t.Errorf("past the hold, web-3 is still given %v, web-2's replica included", got)
	}
}

// With no fleet route, nothing given and nothing lingering, the keeper reads the
// fleet only every IdleEvery, and a change wakes it; with one, every Every.
func TestTheKeeperIdlesWithNoFleetRoute(t *testing.T) {
	k, _, _ := newKeeper(t)
	routes := k.Routes
	k.Routes = func(context.Context) ([]Route, error) { return nil, nil }
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !k.idle() {
		t.Error("with no fleet route, the keeper doesn't idle")
	}
	k.Routes = routes
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if k.idle() {
		t.Error("with a fleet route, the keeper idles")
	}
	// The route goes: its paths linger, so it isn't idle until they're gone.
	k.Routes = func(context.Context) ([]Route, error) { return nil, nil }
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if k.idle() {
		t.Error("with paths lingering, the keeper idles")
	}
}

// movedHealth is web-2's replica back at another address after a restart.
type movedHealth struct{ heardHealth }

func (h movedHealth) Addresses(ref resource.Ref, server string) []Address {
	got := h.heardHealth.Addresses(ref, server)
	if server == "srv_2" && len(got) > 0 {
		return []Address{{Address: "10.112.16.9", Container: "c2-new"}}
	}
	return got
}

// N19: the hold is a server's own. web-2 comes back 2 s after the start with its
// replica at a new address, which may be another container's old one by now;
// web-1 never comes back. Once web-2 has settled, no list holds its old address
// and its old path is left to linger; what web-1 had is still held.
func TestAStartHoldsOnlyWhatServersNotHeardFromHad(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fleet-plan.json")
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	before, _, _ := newKeeper(t)
	before.PlanFile, before.Now = file, func() time.Time { return now }
	for range 2 {
		if err := before.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	k, agents, fm := newKeeper(t)
	mesh := &startMesh{fakeMesh: fm, heard: map[string]bool{"srv_3": true}}
	k.Mesh, k.PlanFile, k.Now = mesh, file, func() time.Time { return now }
	k.Health = movedHealth{heardHealth{fakeHealth: fakeHealth{in: threeServers()}, mesh: mesh}}
	agents.connected = []string{"srv_3"}
	k.Init()
	old := func(p *agentv1.MeshIngress) bool { return p.GetTo() == "10.112.16.5" }
	for step := range 10 { // 20 s of refreshes
		if step == 1 {
			agents.mu.Lock()
			agents.connected = append(agents.connected, "srv_2")
			agents.mu.Unlock()
			mesh.mu.Lock()
			mesh.heard["srv_2"] = true
			mesh.mu.Unlock()
		}
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(Every)
	}
	if !k.holding {
		t.Fatal("with web-1 never back, the hold ended before its bound")
	}
	got := addresses(upstreams(k.plan, "srv_3"))
	if slices.Contains(got, "10.112.16.5:8080") || !slices.Contains(got, "10.112.16.9:8080") || !slices.Contains(got, "10.112.0.5:8080") {
		t.Errorf("past web-2's settle, web-3 is given %v: web-2's new address and web-1's held one, not web-2's old", got)
	}
	_, lingers := k.lingering[pathKey(&agentv1.MeshIngress{From: "10.111.255.3", To: "10.112.16.5", Port: 8080})]
	if !lingers || !slices.ContainsFunc(mesh.fn("srv_3"), old) {
		t.Error("web-2's old path closed at once, rather than lingering")
	}
	// It lingers its time, and goes, while the hold goes on for web-1's.
	for range 15 {
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(Every)
	}
	web1 := func(p *agentv1.MeshIngress) bool { return p.GetTo() == "10.112.0.5" }
	if !k.holding || slices.ContainsFunc(mesh.fn("srv_3"), old) || !slices.ContainsFunc(mesh.fn("srv_3"), web1) {
		t.Errorf("past its linger, web-3's paths are %v, held %v", mesh.fn("srv_3"), k.holding)
	}
}

// lockingMesh is a private network that answers Heard under its own lock, as the
// control plane's does, which its distribute holds while it asks for paths.
type lockingMesh struct {
	*startMesh
	lock    sync.Mutex
	entered chan struct{}
}

func (m *lockingMesh) Heard(server string) bool {
	select {
	case m.entered <- struct{}{}:
	default:
	}
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.startMesh.Heard(server)
}

// N25: the keeper never asks the mesh while it holds its own lock, so the mesh
// asking the keeper for paths under its lock, as distribute does, while the start
// hold asks who's been heard from, finishes.
func TestTheStartHoldAndTheMeshNeverWaitOnEachOther(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fleet-plan.json")
	before, _, _ := newKeeper(t)
	before.PlanFile = file
	if err := before.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	k, agents, fm := newKeeper(t)
	mesh := &lockingMesh{startMesh: &startMesh{fakeMesh: fm, heard: map[string]bool{"srv_3": true}}, entered: make(chan struct{}, 1)}
	k.Mesh, k.PlanFile = mesh, file
	agents.connected = []string{"srv_3"}
	k.Init()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The mesh's distribute: its lock, then the keeper's paths, once the hold is
		// asking Heard.
		mesh.lock.Lock()
		refreshed := make(chan error, 1)
		go func() { refreshed <- k.Refresh(t.Context()) }()
		select {
		case <-mesh.entered:
		case <-time.After(5 * time.Second):
			t.Error("the hold never asked who's been heard from")
		}
		_ = k.paths("srv_3")
		mesh.lock.Unlock()
		if err := <-refreshed; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the keeper and the mesh wait on each other")
	}
}

// lateHealth is health that hasn't arrived yet from some servers, as from an agent
// whose monitor is still reading a slow Docker.
type lateHealth struct {
	heardHealth
	late map[string]bool
}

func (h lateHealth) Reported(server string) bool { return !h.late[server] }

func (h lateHealth) Addresses(ref resource.Ref, server string) []Address {
	if h.late[server] {
		return nil
	}
	return h.heardHealth.Addresses(ref, server)
}

// N26: a server whose agent reported to the private network but hasn't sent its
// health doesn't settle, however long that takes within the hold: its replicas
// stay as they were.
func TestAServerSettlesOnlyOnceItsHealthArrived(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fleet-plan.json")
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	before, _, _ := newKeeper(t)
	before.PlanFile, before.Now = file, func() time.Time { return now }
	for range 2 {
		if err := before.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	k, agents, fm := newKeeper(t)
	mesh := &startMesh{fakeMesh: fm, heard: map[string]bool{"srv_1": true, "srv_2": true, "srv_3": true}}
	health := lateHealth{heardHealth: heardHealth{fakeHealth: fakeHealth{in: threeServers()}, mesh: mesh}, late: map[string]bool{"srv_2": true}}
	k.Mesh, k.PlanFile, k.Now, k.Health = mesh, file, func() time.Time { return now }, health
	agents.connected = []string{"srv_1", "srv_2", "srv_3"}
	k.Init()
	for range 15 { // 30 s
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(Every)
	}
	if got := addresses(upstreams(k.plan, "srv_3")); !slices.Contains(got, "10.112.16.5:8080") {
		t.Errorf("web-2, with no health yet, settled: web-3 is given %v", got)
	}
	if !k.holding {
		t.Error("the hold ended with web-2's health not in")
	}
}

func TestFleetProtectionKeepsTheControlFirstUpgradeServing(t *testing.T) {
	k, agents, mesh := newKeeper(t)
	k.DB, _ = storetest.Open(t, store.SQLite)
	in := mesh.in
	for i, server := range []string{"srv_1", "srv_2", "srv_3"} {
		m := in.Mesh[server]
		m.Block = netip.MustParsePrefix(fmt.Sprintf("10.112.%d.0/20", 16*i))
		in.Mesh[server] = m
	}
	r := in.Routes[0]
	r.Ingress = []string{"srv_1"}
	r.Replicas = []string{"srv_2"}
	r.Candidates = []string{"srv_3"}
	k.Routes = func(context.Context) ([]Route, error) { return []Route{r}, nil }
	ingress, replica := agents.agents["srv_1"], agents.agents["srv_2"]
	read := func() *agentv1.FleetUpstream {
		t.Helper()
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		u := ingress.last().GetRoutes()[0].GetUpstreams()
		if len(u) != 1 {
			t.Fatalf("the remote-only route got %v", u)
		}
		return u[0]
	}
	ingress.direct = true
	if u := read(); u.GetAddress() == "" || u.GetFleetAddress() != "" {
		t.Fatal("an upgraded control plane dropped the old remote replica")
	}
	replica.direct = true
	if u := read(); u.GetAddress() == "" || u.GetFleetAddress() == "" {
		t.Fatal("a new replica path displaced the existing path before its probe")
	}
	if u := read(); u.GetAddress() == "" {
		t.Fatal("probe success without an active serving file retired the old path")
	}
	ingress.selected = true
	if u := read(); u.GetAddress() == "" {
		t.Fatal("a placement candidate with an old agent did not retain the fallback")
	}
	agents.agents["srv_3"].direct = true
	if u := read(); u.GetAddress() != "" || u.GetFleetAddress() == "" {
		t.Fatal("the verified direct address did not become permanent")
	}
}

func TestFleetDrainRequiresTwoFreshEmptyTargetSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, agents, mesh := newKeeper(t)
		in := mesh.in
		for i, server := range []string{"srv_1", "srv_2", "srv_3"} {
			m := in.Mesh[server]
			m.Block = netip.MustParsePrefix(fmt.Sprintf("10.112.%d.0/20", 16*i))
			in.Mesh[server] = m
			agents.agents[server].direct = true
		}
		for i := range in.Routes {
			in.Routes[i].Slot = 1
			in.Routes[i].Protected = true
		}
		k.Routes = func(context.Context) ([]Route, error) { return slices.Clone(in.Routes), nil }
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		target := agents.agents["srv_2"]
		target.targetReads = []uint32{0, 1, 0, 0}
		agents.connected = []string{"srv_1", "srv_2"}
		k.DrainBound = 4 * time.Second
		start := time.Now()
		release := k.Drain(t.Context(), resource.Ref{Kind: "service", Scope: "env_a", Name: "web"}, "srv_2", false)
		defer release()
		if target.targetPolls != 4 || time.Since(start) >= k.DrainBound {
			t.Fatalf("the keeper waited %s and took %d namespace readings, want four readings within %s", time.Since(start), target.targetPolls, k.DrainBound)
		}
	})
}

func TestFleetProtectionOnlyExpectsLocalProbesForOffMeshServers(t *testing.T) {
	k, _, mesh := newKeeper(t)
	member := mesh.in.Mesh["srv_1"]
	member.Block = netip.MustParsePrefix("10.112.0.0/20")
	members := map[string]Member{"srv_1": member}
	r := Route{Environment: "env_a", Name: "www", Service: "web", Ingress: []string{"srv_1", "srv_2"}, Replicas: []string{"srv_1", "srv_2"}}
	status := map[string]*agentv1.FleetStatusResult{}
	for _, server := range r.Ingress {
		status[server] = &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{{
			Environment: r.Environment, Name: r.Name, FleetAddressReady: true, FleetAddressSelected: true,
		}}}
	}
	if !k.protectionReady(t.Context(), []Route{r}, r.Environment, r.Service, map[string]bool{"srv_1": true, "srv_2": true}, members, status) {
		t.Fatal("the off-mesh route could not finish cutover after both local probes passed")
	}
}
