// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/resource"
)

func TestWhichRemoteReplicasAFleetRouteSendsTo(t *testing.T) {
	r := FleetRoute{Upstreams: []FleetUpstream{
		{Server: "srv_2", Address: "10.112.16.5:8080", Region: "eu"},
		{Server: "srv_3", Address: "10.112.32.5:8080", Region: "us"},
		{Server: "srv_4", Address: "10.112.48.5:8080", Region: "eu", Draining: true},
	}}
	health := func(down ...string) func(string) (bool, bool) {
		return func(a string) (bool, bool) { return !slices.Contains(down, a), true }
	}
	unprobed := func(string) (bool, bool) { return false, false }
	for _, c := range []struct {
		what   string
		region string
		local  []string
		health func(string) (bool, bool)
		want   []string
	}{
		{"its own region first, beside its own replica", "eu", []string{"172.30.0.2:8080"}, health(), []string{"10.112.16.5:8080"}},
		{"its own region first, with none of its own", "eu", nil, health(), []string{"10.112.16.5:8080"}},
		{"none in its region answers, but its own does: no spill", "eu", []string{"172.30.0.2:8080"}, health("10.112.16.5:8080"), nil},
		{"none in its region answers, nor its own: spills over", "eu", nil, health("10.112.16.5:8080"), []string{"10.112.32.5:8080"}},
		{"its own is down, and so is its region: spills over", "eu", []string{"172.30.0.2:8080"}, health("172.30.0.2:8080", "10.112.16.5:8080"), []string{"10.112.32.5:8080"}},
		{"nothing answers: every one not draining, for the proxy to try", "eu", nil, health("10.112.16.5:8080", "10.112.32.5:8080"), []string{"10.112.16.5:8080", "10.112.32.5:8080"}},
		{"no region on the server: every region is its own", "", nil, health(), []string{"10.112.16.5:8080", "10.112.32.5:8080"}},
		{"not probed yet isn't seen to answer: with none that is, every one not draining", "us", nil, unprobed, []string{"10.112.16.5:8080", "10.112.32.5:8080"}},
		{"not probed yet, beside its own replica: its own alone", "us", []string{"172.30.0.2:8080"}, unprobed, nil},
	} {
		if got := Remote(r, c.region, c.local, c.health); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.what, got, c.want)
		}
	}
	// A draining replica is never sent to, even with nothing else.
	only := FleetRoute{Upstreams: []FleetUpstream{{Address: "10.112.48.5:8080", Draining: true}}}
	if got := Remote(only, "", nil, health()); len(got) != 0 {
		t.Errorf("a draining replica was sent to: %v", got)
	}
}

func TestPutFleetRefusesWhatIsntAPrivateAddress(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Proxy: &fakeProxy{}}
	for _, bad := range []string{"203.0.113.5:8080", "127.0.0.1:8080", "10.112.0.5", "[fd00::5]:80", "unix//run/x.sock"} {
		err := m.PutFleet(t.Context(), Fleet{Routes: []FleetRoute{{Environment: "env_a", Name: "www", Upstreams: []FleetUpstream{{Address: bad}}}}})
		if err == nil {
			t.Errorf("%s was taken as a replica's address", bad)
		}
	}
}

// What the control plane gave is kept on disk: the agent starts again with the
// control plane away and its fleet route still balances across the replicas it
// had, and reads back as its spec, not drift.
func TestAFleetRouteKeepsItsReplicasWithTheControlPlaneAway(t *testing.T) {
	dir := t.TempDir()
	ref := resource.Ref{Kind: "route", Scope: "env_a", Name: "www"}
	id := RouteID(ref)
	proxy := &fakeProxy{status: Status{Exists: true, Running: true}}
	proxy.routes = []Route{{ID: id, Domain: "app.example.com", Balance: &Balance{}}}
	var probedMu sync.Mutex
	probed := map[string]int{}
	probe := func(_ context.Context, a string) bool {
		probedMu.Lock()
		defer probedMu.Unlock()
		probed[a]++
		return a != "10.112.32.5:8080"
	}
	var closed atomic.Bool
	open := func() bool { return !closed.Load() }
	m := &Manager{Dir: dir, Proxy: proxy, FleetProbe: probe, PathsReady: open}
	if err := m.mu.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.ownFleet(id, "web", 8080); err != nil {
		t.Fatal(err)
	}
	m.mu.unlock()
	fleet := Fleet{Generation: 7, Region: "eu", Routes: []FleetRoute{{
		Environment: "env_a", Name: "www", Service: "web", Port: 8080,
		Upstreams: []FleetUpstream{
			{Server: "srv_2", Address: "10.112.16.5:8080", Region: "eu"},
			{Server: "srv_3", Address: "10.112.32.5:8080", Region: "eu"},
		},
	}}}
	if err := m.PutFleet(t.Context(), fleet); err != nil {
		t.Fatal(err)
	}
	routes, _ := proxy.Routes(t.Context())
	// Each replica is probed before it's sent to, so the one that doesn't answer isn't.
	if got := routes[0].Remote; !slices.Equal(got, []string{"10.112.16.5:8080"}) || routes[0].Balance == nil {
		t.Fatalf("the route sends to %v, balanced %v", got, routes[0].Balance)
	}
	if _, err := os.Stat(filepath.Join(dir, fleetFile)); err != nil {
		t.Fatalf("the fleet routes weren't kept on disk: %v", err)
	}

	// The agent starts again, with no control plane: it reads what it kept, probes,
	// and takes the replica that doesn't answer out.
	again := &Manager{Dir: dir, Proxy: proxy, FleetProbe: probe, PathsReady: open}
	if changed := again.probeFleet(t.Context()); !changed {
		t.Error("the first probe after a start found nothing new")
	}
	// Until then, it hadn't probed anything: it sent to every replica it kept.
	if err := again.applyFleet(t.Context()); err != nil {
		t.Fatal(err)
	}
	routes, _ = proxy.Routes(t.Context())
	if got := routes[0].Remote; !slices.Equal(got, []string{"10.112.16.5:8080"}) {
		t.Errorf("after a restart, with one replica down, the route sends to %v", got)
	}
	gen, status, err := again.FleetStatus(t.Context())
	if err != nil || gen != 7 || len(status) != 2 {
		t.Fatalf("its status is generation %d, %v, %v", gen, status, err)
	}
	for _, s := range status {
		if s.Healthy != (s.Address == "10.112.16.5:8080") || s.Server == "" || !s.SameRegion {
			t.Errorf("status of %s reads %+v", s.Address, s)
		}
	}

	// It reads back as the spec: the service and port it was put with, balanced,
	// with nothing of the replicas on other servers in it.
	got, err := again.Observe(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetService() != "web" || got.GetPort() != 8080 || got.GetFleet() == nil || got.GetFleet().GetSticky() {
		t.Errorf("the fleet route reads back as %v", got)
	}

	// A replica that drains is out at once; the control plane says so in a new list.
	fleet.Routes[0].Upstreams[0].Draining = true
	if err := again.PutFleet(t.Context(), fleet); err != nil {
		t.Fatal(err)
	}
	routes, _ = proxy.Routes(t.Context())
	if got := routes[0].Remote; len(got) != 0 && slices.Contains(got, "10.112.16.5:8080") {
		t.Errorf("a draining replica is still sent to: %v", got)
	}

	// N9: while the private network doesn't name the proxy's cgroup as it is now,
	// the proxy can't dial a replica elsewhere, whatever the agent's probe says: it
	// lists none, and says so, and lists them again once the paths open.
	fleet.Routes[0].Upstreams[0].Draining = false
	closed.Store(true)
	if err := again.PutFleet(t.Context(), fleet); err != nil {
		t.Fatal(err)
	}
	routes, _ = proxy.Routes(t.Context())
	if got := routes[0].Remote; len(got) != 0 || !again.RemotesClosed() {
		t.Errorf("with the paths closed to the proxy, the route sends to %v, closed %v", got, again.RemotesClosed())
	}
	closed.Store(false)
	if err := again.applyFleet(t.Context()); err != nil {
		t.Fatal(err)
	}
	routes, _ = proxy.Routes(t.Context())
	if got := routes[0].Remote; !slices.Equal(got, []string{"10.112.16.5:8080"}) || again.RemotesClosed() {
		t.Errorf("with the paths open again, the route sends to %v", got)
	}
	if (&Manager{}).RemotesClosed() != true {
		t.Error("with nothing to say the paths are open, they read open")
	}
}

// fleetStand is a fleet route on a fake proxy, sending to two replicas on other
// servers that answer their probes.
func fleetStand(t *testing.T) (*Manager, *fakeProxy, Fleet, *time.Time) {
	t.Helper()
	ref := resource.Ref{Kind: "route", Scope: "env_a", Name: "www"}
	proxy := &fakeProxy{status: Status{Exists: true, Running: true}, inFlight: map[string]int{}}
	proxy.routes = []Route{{ID: RouteID(ref), Domain: "app.example.com", Balance: &Balance{}}}
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	m := &Manager{Dir: t.TempDir(), Proxy: proxy, FleetProbe: func(context.Context, string) bool { return true }, Now: func() time.Time { return now }, PathsReady: func() bool { return true }}
	f := Fleet{Generation: 1, Routes: []FleetRoute{{Environment: "env_a", Name: "www", Service: "web", Port: 8080, Upstreams: []FleetUpstream{
		{Server: "srv_2", Address: "10.112.16.5:8080"}, {Server: "srv_3", Address: "10.112.32.5:8080"},
	}}}}
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	return m, proxy, f, &now
}

func remoteOf(t *testing.T, p *fakeProxy) []string {
	t.Helper()
	routes, _ := p.Routes(t.Context())
	return routes[0].Remote
}

// A replica the proxy saw fail, by a 5xx or a reset, is passed over for 5 s, then
// for twice as long each time it fails again; one that answers for long enough
// starts again from 5 s. Every replica failing at once takes none out.
func TestAFailingReplicaIsPassedOverForLongerEachTime(t *testing.T) {
	m, proxy, _, now := fleetStand(t)
	fail := func(addresses ...string) {
		proxy.mu.Lock()
		proxy.fails = map[string]int{}
		for _, a := range addresses {
			proxy.fails[a] = 1
		}
		proxy.mu.Unlock()
		if m.ejectFailing(t.Context()) {
			if err := m.applyFleet(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	fail("10.112.16.5:8080")
	if got := remoteOf(t, proxy); !slices.Equal(got, []string{"10.112.32.5:8080"}) {
		t.Fatalf("after a failure the route sends to %v", got)
	}
	*now = now.Add(6 * time.Second)
	fail()
	if got := remoteOf(t, proxy); len(got) != 2 {
		t.Fatalf("5 s later the replica isn't back: %v", got)
	}
	fail("10.112.16.5:8080")
	*now = now.Add(6 * time.Second)
	fail()
	if got := remoteOf(t, proxy); len(got) != 1 {
		t.Fatalf("failing again soon after, it's out for 10 s, but it's back after 6: %v", got)
	}
	*now = now.Add(5 * time.Second)
	fail()
	if got := remoteOf(t, proxy); len(got) != 2 {
		t.Fatalf("after its 10 s the replica isn't back: %v", got)
	}
	// Both fail at once: neither is taken out, as that would leave the route nothing.
	fail("10.112.16.5:8080", "10.112.32.5:8080")
	if got := remoteOf(t, proxy); len(got) != 2 {
		t.Errorf("with every replica failing, the route sends to %v; it should keep them all", got)
	}
	// The proxy's counts alone never turn its passive check off (N14).
	routes, _ := proxy.Routes(t.Context())
	if routes[0].Balance.NoPassive {
		t.Error("the proxy's own counts turned its passive check off")
	}
}

// N14: a route whose every replica fails the agent's probes has the proxy's passive
// check off, once, and it stays off though the proxy then counts no failure; it's
// on again once one replica has passed its probes for passiveBack.
func TestABrokenRouteTurnsItsPassiveCheckOffOnce(t *testing.T) {
	m, proxy, f, now := fleetStand(t)
	var up atomic.Int32 // how many of the two replicas answer, the first first
	m.FleetProbe = func(_ context.Context, a string) bool {
		return a == "10.112.16.5:8080" && up.Load() >= 1 || up.Load() >= 2
	}
	look := func() {
		t.Helper()
		changed := m.ejectFailing(t.Context())
		changed = m.probeFleet(t.Context()) || changed
		changed = m.decidePassive() || changed
		changed = m.listsStale(f) || changed
		if changed {
			if err := m.applyFleet(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		*now = now.Add(FleetProbeEvery)
	}
	noPassive := func() bool {
		routes, _ := proxy.Routes(t.Context())
		return routes[0].Balance.NoPassive
	}
	look() // the first probes see both down
	proxy.mu.Lock()
	before := proxy.reloads
	proxy.mu.Unlock()
	for range 15 { // 30 s of looks, the proxy counting nothing with its check off
		look()
	}
	proxy.mu.Lock()
	reloads := proxy.reloads - before
	proxy.mu.Unlock()
	if !noPassive() || reloads > 1 {
		t.Fatalf("a broken route's passive check is off %v, after %d reloads in 30 s", noPassive(), reloads)
	}
	up.Store(1)
	for range 4 { // 8 s of one passing
		look()
	}
	if !noPassive() {
		t.Fatal("the passive check came back before a replica had passed for 10 s")
	}
	look()
	look()
	if noPassive() {
		t.Error("10 s after a replica passed again, the passive check is still off")
	}
}

// N17: a list put while the mesh rules load, which reads the paths as closed for
// that moment, lists the others' replicas again at the next look.
func TestAListPutWhileTheRulesLoadIsMendedAtTheNextLook(t *testing.T) {
	m, proxy, f, _ := fleetStand(t)
	var closed atomic.Bool
	m.PathsReady = func() bool { return !closed.Load() }
	closed.Store(true)
	f.Generation = 2
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if got := remoteOf(t, proxy); len(got) != 0 {
		t.Fatalf("with the paths closed, the route lists %v", got)
	}
	closed.Store(false)
	if !m.listsStale(f) {
		t.Fatal("the next look doesn't see the list is short")
	}
	if err := m.applyFleet(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := remoteOf(t, proxy); len(got) != 2 || m.listsStale(f) {
		t.Errorf("after the look the route lists %v", got)
	}
}

// What's on its way to a draining replica is read as it is, not from the last
// sample, and the drained replica stays counted after the next probe, which a drain
// waits on (ADR 0120, the review's H1).
func TestADrainingReplicaIsCountedUntilItsRequestsEnd(t *testing.T) {
	m, proxy, f, _ := fleetStand(t)
	proxy.mu.Lock()
	proxy.inFlight["10.112.16.5:8080"] = 5
	proxy.mu.Unlock()
	f.Generation = 2
	f.Routes[0].Upstreams[0].Draining = true
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	m.probeFleet(t.Context())
	status := func() int {
		m.fleet.mu.Lock()
		m.fleet.status = nil
		m.fleet.mu.Unlock()
		_, list, err := m.FleetStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.Address == "10.112.16.5:8080" {
				if !s.Draining {
					t.Errorf("the draining replica reads %+v", s)
				}
				return s.InFlight
			}
		}
		t.Fatalf("the draining replica is missing from %+v", list)
		return 0
	}
	if n := status(); n != 5 {
		t.Fatalf("after a probe, the draining replica reads %d in flight, want 5", n)
	}
	proxy.mu.Lock()
	proxy.inFlight["10.112.16.5:8080"] = 0
	proxy.mu.Unlock()
	if n := status(); n != 0 {
		t.Errorf("once its requests ended it reads %d", n)
	}
}

// A server with no fleet route reads nothing of its proxy for them (the review's M7).
func TestAnAgentWithNoFleetRouteReadsNothingExtra(t *testing.T) {
	proxy := &fakeProxy{status: Status{Exists: true, Running: true}}
	m := &Manager{Dir: t.TempDir(), Proxy: proxy}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	m.RunFleet(ctx)
	if _, _, err := m.FleetStatus(t.Context()); err != nil {
		t.Fatal(err)
	}
	if proxy.routesRead != 0 {
		t.Errorf("with no fleet route the agent read the proxy's routes %d times", proxy.routesRead)
	}
}

// N23: a fleet route a person edited by hand in the proxy is passed over, and
// keeps nothing of what it dialed, so a change in its replicas' health doesn't
// read as a stale list at every look, each one reading the proxy's routes again.
func TestAHandEditedRouteStopsTheLooksReadingTheProxy(t *testing.T) {
	m, proxy, f, _ := fleetStand(t)
	proxy.mu.Lock()
	proxy.routes[0].Edited = true
	proxy.mu.Unlock()
	if err := m.applyFleet(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.FleetProbe = func(_ context.Context, a string) bool { return a != "10.112.16.5:8080" }
	m.probeFleet(t.Context())
	proxy.mu.Lock()
	before := proxy.routesRead
	proxy.mu.Unlock()
	for range 5 {
		if m.listsStale(f) {
			if err := m.applyFleet(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	proxy.mu.Lock()
	read := proxy.routesRead - before
	proxy.mu.Unlock()
	if read != 0 {
		t.Errorf("a route edited by hand had the looks read the proxy's routes %d times", read)
	}
}

// A server with no fleet route keeps no timer for them, and starts looking at its
// replicas as soon as the control plane gives it a route (#996).
func TestFleetLooksStartWhenTheFirstRouteArrives(t *testing.T) {
	ref := resource.Ref{Kind: "route", Scope: "env_a", Name: "www"}
	proxy := &fakeProxy{status: Status{Exists: true, Running: true}, inFlight: map[string]int{}}
	proxy.routes = []Route{{ID: RouteID(ref), Domain: "app.example.com", Balance: &Balance{}}}
	var probes atomic.Int32
	m := &Manager{
		Dir: t.TempDir(), Proxy: proxy, PathsReady: func() bool { return true },
		FleetProbe: func(context.Context, string) bool { probes.Add(1); return true },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); m.RunFleet(ctx) }()
	defer func() { cancel(); <-done }()
	time.Sleep(3 * FleetProbeEvery / 2)
	if n := probes.Load(); n != 0 {
		t.Fatalf("with no fleet route the agent probed %d times", n)
	}
	f := Fleet{Generation: 1, Routes: []FleetRoute{{Environment: "env_a", Name: "www", Service: "web", Port: 8080, Upstreams: []FleetUpstream{
		{Server: "srv_2", Address: "10.112.16.5:8080"}, {Server: "srv_3", Address: "10.112.32.5:8080"},
	}}}}
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	// PutFleet probes each new replica once, and the looks probe them again.
	deadline := time.Now().Add(5 * FleetProbeEvery)
	for probes.Load() < 4 {
		if time.Now().After(deadline) {
			t.Fatalf("the fleet's looks didn't start once a route arrived: %d probes", probes.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDrainingFleetStatusReadsTheNextConnection(t *testing.T) {
	addr := "10.112.16.5:8080"
	proxy := &fakeProxy{reads: []int{0, 1}}
	m := &Manager{Dir: t.TempDir(), Proxy: proxy}
	f := Fleet{Generation: 2, Routes: []FleetRoute{{
		Environment: "env_example", Name: "web",
		Upstreams: []FleetUpstream{{Server: "srv_b", Address: addr, Draining: true}},
	}}}
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{0, 1} {
		gen, found, err := m.FleetStatus(t.Context())
		if err != nil || gen != 2 || len(found) != 1 || found[0].InFlight != want {
			t.Fatalf("drain generation %d returned %+v and %v, want %d open", gen, found, err, want)
		}
	}
}
