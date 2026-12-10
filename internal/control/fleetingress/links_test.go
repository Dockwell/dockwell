// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/ingress"
)

var linkNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// failing is web's link on server failing since ago.
func failing(server string, ago time.Duration) LinkFailure {
	return LinkFailure{
		Replica: Replica{Server: server, Environment: "env_a", Service: "web"},
		Link:    "db", Database: "shared-db", DatabaseID: "svc_db", DatabaseServer: "srv_3",
		Problem: dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NO_PATH, Port: 5432, Since: linkNow.Add(-ago),
	}
}

func TestALinkThatFailsLongEnoughIsHeld(t *testing.T) {
	routes := threeServers().Routes
	// Under the alert's two minutes, nothing is held: a path that falls back
	// commits within 20 s (ADR 0127).
	if got := HoldsFor(routes, []LinkFailure{failing("srv_1", LinkFailsAfter-time.Second)}, linkNow); len(got) != 0 {
		t.Fatalf("a link failing for under %s is held: %v", LinkFailsAfter, got)
	}
	got := HoldsFor(routes, []LinkFailure{failing("srv_1", LinkFailsAfter)}, linkNow)
	h, ok := got[Replica{Server: "srv_1", Environment: "env_a", Service: "web"}]
	if len(got) != 1 || !ok || !h.PassedOver || h.Database != "shared-db" {
		t.Fatalf("web-1's replica, whose link failed for %s while web-2's answers, is held as %v", LinkFailsAfter, got)
	}
	// Every replica fails: none is passed over, each is kept.
	got = HoldsFor(routes, []LinkFailure{failing("srv_1", 3*time.Minute), failing("srv_2", 5*time.Minute)}, linkNow)
	if len(got) != 2 {
		t.Fatalf("holds %v", got)
	}
	for r, h := range got {
		if h.PassedOver {
			t.Errorf("%v is passed over though every replica of web fails", r)
		}
	}
	// A replica no route sends to isn't held, and a failure with no time isn't counted.
	other := failing("srv_3", time.Hour)
	other.Service = "worker"
	if got := HoldsFor(routes, []LinkFailure{other, {Replica: Replica{Server: "srv_2", Environment: "env_a", Service: "web"}}}, linkNow); len(got) != 0 {
		t.Fatalf("holds %v", got)
	}
}

func TestAReplicaWithTwoFailingLinksIsHeldForTheFirst(t *testing.T) {
	first, second := failing("srv_1", 10*time.Minute), failing("srv_1", 3*time.Minute)
	second.Link, second.Database = "cache", "shared-cache"
	for _, order := range [][]LinkFailure{{first, second}, {second, first}} {
		got := HoldsFor(threeServers().Routes, order, linkNow)
		if h := got[first.Replica]; h.Link != "db" {
			t.Fatalf("held for %q, want the link that failed first", h.Link)
		}
	}
}

func heldInputs(held ...string) Inputs {
	in := threeServers()
	in.LinkHeld = map[Replica]bool{}
	for _, s := range held {
		in.LinkHeld[Replica{Server: s, Environment: "env_a", Service: "web"}] = true
	}
	return in
}

func TestIngressPassesOverAReplicaHeldForItsLink(t *testing.T) {
	p := Compute(heldInputs("srv_1"))
	// web-1's own replica is held: its proxy sends to web-2's.
	r1 := p.Calls["srv_1"].GetRoutes()[0]
	if !r1.GetLocalDraining() {
		t.Error("web-1 sends to its own replica, whose link fails")
	}
	if ups := r1.GetUpstreams(); len(ups) != 1 || ups[0].GetDraining() {
		t.Errorf("web-1's list of the others: %v", ups)
	}
	// web-2 and web-3 list web-1's replica as draining, so they send it nothing new.
	for _, s := range []string{"srv_2", "srv_3"} {
		for _, u := range upstreams(p, s) {
			if u.GetDraining() != (u.GetServerId() == "srv_1") {
				t.Errorf("%s lists %s draining %v", s, u.GetServerId(), u.GetDraining())
			}
		}
	}
	if p.Calls["srv_2"].GetRoutes()[0].GetLocalDraining() {
		t.Error("web-2's own replica, whose link answers, is passed over")
	}
	if len(p.Kept) != 0 {
		t.Errorf("kept %v", p.Kept)
	}
	// Its path stays open, as its container still serves what's on its way.
	if len(p.Paths["srv_1"]) == 0 {
		t.Error("the paths to web-1's replica closed")
	}
	// No fence: a held replica isn't drained at its own server (ADR 0129).
	for _, target := range p.Calls["srv_1"].GetTargets() {
		if target.GetDraining() {
			t.Errorf("web-1's target is fenced: %v", target)
		}
	}
}

func TestAnIngressWithNothingElseKeepsAHeldReplica(t *testing.T) {
	// The private network is off at web-1, so it reaches its own replica alone,
	// and keeps sending to it.
	in := heldInputs("srv_1")
	in.Mesh["srv_1"] = Member{Address: netip.MustParseAddr("10.111.255.1")}
	p := Compute(in)
	if p.Calls["srv_1"].GetRoutes()[0].GetLocalDraining() {
		t.Error("web-1, with nothing else to send to, passes over its own replica")
	}
	self := Replica{Server: "srv_1", Environment: "env_a", Service: "web"}
	if !p.Kept[self] {
		t.Errorf("the plan doesn't say web-1 keeps its replica: %v", p.Kept)
	}
	// The keeper says why: web-1 has nothing else, though web-2's link answers.
	holds := keptHolds(map[Replica]LinkHold{self: {PassedOver: true}}, p.Kept)
	if h := holds[self]; h.PassedOver || !h.KeptAlone {
		t.Errorf("kept alone: %+v", h)
	}
	// web-3 reaches web-2's alone now, which answers.
	if got := addresses(upstreams(p, "srv_3")); len(got) != 1 || got[0] != "10.112.16.5:8080" {
		t.Errorf("web-3 is given %v", got)
	}
}

func TestAHeldReplicaComesBackBeforeOneThatDrains(t *testing.T) {
	// web-2's replica drains in a rollout, and web-1's link fails: web-3 has
	// nothing else, so web-1's comes back first, and web-2's drains still.
	in := heldInputs("srv_1")
	in.Draining[Replica{Server: "srv_2", Environment: "env_a", Service: "web"}] = true
	p := Compute(in)
	for _, u := range upstreams(p, "srv_3") {
		if u.GetDraining() != (u.GetServerId() == "srv_2") {
			t.Errorf("web-3 lists %s draining %v", u.GetServerId(), u.GetDraining())
		}
	}
	if !p.Kept[Replica{Server: "srv_1", Environment: "env_a", Service: "web"}] {
		t.Errorf("kept %v", p.Kept)
	}
	// The same on a route with fleet addresses, which a drain may leave empty
	// (ADR 0129): a link never does.
	in.Routes[0].Protected = true
	p = Compute(in)
	if r1 := p.Calls["srv_1"].GetRoutes()[0]; r1.GetLocalDraining() {
		t.Error("web-1 passes over its own replica, though web-2's drains")
	}
}

func TestTheKeeperHoldsAReplicaWhileItsLinkFailsAndListsItOnceItAnswers(t *testing.T) {
	k, agents, _ := newKeeper(t)
	// Each ingress finds every replica it's given answering.
	for _, a := range agents.agents {
		a.answers = map[string]bool{"srv_1": true, "srv_2": true}
	}
	var links []LinkFailure
	now := linkNow
	k.Links = func() []LinkFailure { return links }
	k.Now = func() time.Time { return now }
	refresh := func() {
		t.Helper()
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// What web-3's agent was given last says of web-1's replica.
	draining := func() bool {
		t.Helper()
		for _, u := range agents.agents["srv_3"].last().GetRoutes()[0].GetUpstreams() {
			if u.GetServerId() == "srv_1" {
				return u.GetDraining()
			}
		}
		t.Fatal("web-3 isn't given web-1's replica")
		return false
	}
	links = []LinkFailure{failing("srv_1", time.Minute)}
	refresh()
	if draining() || len(k.LinkHolds()) != 0 {
		t.Fatal("web-1's replica is passed over a minute into its link failing")
	}
	now = now.Add(time.Minute)
	refresh()
	if !draining() {
		t.Fatal("web-1's replica isn't passed over once its link failed for two minutes")
	}
	held := Replica{Server: "srv_1", Environment: "env_a", Service: "web"}
	if h := k.LinkHolds()[held]; !h.PassedOver || h.Problem != dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NO_PATH {
		t.Fatalf("the keeper holds %v", k.LinkHolds())
	}
	if !k.Routed("env_a", "web") || k.Routed("env_a", "worker") {
		t.Fatal("the keeper doesn't say which services its routes reach")
	}
	// Its check passes: it's listed again at once.
	links = nil
	refresh()
	if draining() || len(k.LinkHolds()) != 0 {
		t.Fatal("web-1's replica stays passed over once its link answers")
	}
	// Every replica fails: none is passed over, and the keeper says it keeps them.
	links = []LinkFailure{failing("srv_1", 3*time.Minute), failing("srv_2", 3*time.Minute)}
	refresh()
	if draining() || len(k.LinkHolds()) != 2 {
		t.Fatalf("with every replica failing, web-1's is passed over or not held: %v", k.LinkHolds())
	}
	for r, h := range k.LinkHolds() {
		if h.PassedOver {
			t.Errorf("%v is passed over", r)
		}
	}
}

// A change that replaces a replica goes ahead while the others are held for their
// link and serve: the hold's rule gives each ingress them back while it drains.
// Only one that would leave no replica serving is refused (the review's M2).
func TestAChangeGoesAheadWhileTheOtherReplicasAreHeld(t *testing.T) {
	k, agents, _ := newKeeper(t)
	for _, a := range agents.agents {
		a.answers = map[string]bool{"srv_1": true, "srv_2": true}
	}
	// Every server reaches every other through the private network.
	k.Reaches = func(string, string) bool { return true }
	k.Links = func() []LinkFailure { return []LinkFailure{failing("srv_2", time.Hour)} }
	k.Now = func() time.Time { return linkNow }
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	web1 := Replica{Server: "srv_1", Environment: "env_a", Service: "web"}
	// web-2's replica is held, so no ingress lists it as an alternate that answers.
	if err := k.checkDrainCoverage(t.Context(), web1); err != nil {
		t.Fatalf("replacing web-1's replica while web-2's is held: %v", err)
	}
	// While web-1's drains, web-2's comes back at every ingress.
	k.mu.Lock()
	k.draining[web1] = 1
	k.mu.Unlock()
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, _ := k.Plan()
	for _, s := range []string{"srv_1", "srv_3"} {
		for _, u := range upstreams(p, s) {
			if u.GetServerId() == "srv_2" && u.GetDraining() {
				t.Errorf("%s passes over web-2's replica while web-1's drains", s)
			}
		}
	}
	if !p.Kept[Replica{Server: "srv_2", Environment: "env_a", Service: "web"}] {
		t.Errorf("the plan doesn't say it keeps web-2's: %v", p.Kept)
	}
	// web-2's replica stops serving: replacing web-1's would leave nothing.
	k2, _, _ := newKeeper(t)
	k2.Links, k2.Now = k.Links, k.Now
	k2.Health = fakeHealth{func() Inputs {
		in := threeServers()
		served := in.Addresses
		in.Addresses = func(r Replica) []Address {
			if r.Server == "srv_2" {
				return nil
			}
			return served(r)
		}
		return in
	}()}
	if err := k2.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := k2.checkDrainCoverage(t.Context(), web1); err == nil || !strings.Contains(err.Error(), "Bring up a healthy replica") {
		t.Fatalf("replacing the last replica that serves: %v", err)
	}
}

// replicaAt is web's replica on a server.
func replicaAt(server string) Replica {
	return Replica{Server: server, Environment: "env_a", Service: "web"}
}

// dials is what an ingress's proxy dials of a route, as its agent does: its own
// replicas unless its list drains them, and what Remote picks of the others.
func dials(fr *agentv1.FleetRoute, own []string, answers func(string) bool) []string {
	r := ingress.FleetRoute{Environment: fr.GetEnvironment(), Name: fr.GetName(), Service: fr.GetService(), Port: fr.GetPort(), LocalDraining: fr.GetLocalDraining()}
	for _, u := range fr.GetUpstreams() {
		r.Upstreams = append(r.Upstreams, ingress.FleetUpstream{Server: u.GetServerId(), Address: u.GetAddress(), Draining: u.GetDraining()})
	}
	var local []string
	if !r.LocalDraining {
		local = own
	}
	health := func(a string) (bool, bool) { return answers(a), true }
	return append(slices.Clone(local), ingress.Remote(r, "", local, health)...)
}

// The database runs beside web-1's replica, and the path between web-1 and web-2
// breaks: web-2's replica is held for its link, and web-2's own proxy can't reach
// web-1's over the same path. So web-2 keeps sending to its own replica, rather
// than dial only what it can't reach (the review's H1).
func TestAnIngressCutOffFromTheOthersKeepsItsHeldReplica(t *testing.T) {
	in := heldInputs("srv_2")
	in.Answers = func(ingress string, _ *Route, server string) bool { return ingress != "srv_2" || server != "srv_1" }
	p := Compute(in)
	r2 := p.Calls["srv_2"].GetRoutes()[0]
	if r2.GetLocalDraining() || !p.Kept[replicaAt("srv_2")] {
		t.Fatalf("web-2 passes over its own replica though it reaches no other: local draining %t, kept %v", r2.GetLocalDraining(), p.Kept)
	}
	got := dials(r2, []string{"10.112.16.5:8080"}, func(a string) bool { return a != "10.112.0.5:8080" })
	if !slices.Contains(got, "10.112.16.5:8080") {
		t.Fatalf("web-2's proxy dials %v, not its own replica", got)
	}
	// web-3 reaches web-1's, so it passes over web-2's.
	for _, u := range upstreams(p, "srv_3") {
		if u.GetDraining() != (u.GetServerId() == "srv_2") {
			t.Errorf("web-3 lists %s draining %t", u.GetServerId(), u.GetDraining())
		}
	}
}

// A replica on the ingress itself is something else to send to only while its
// server reports it serving (decision 3, the review's L6).
func TestAnOwnReplicaThatDoesntServeIsNothingElse(t *testing.T) {
	in := heldInputs("srv_2")
	served := in.Addresses
	in.Addresses = func(r Replica) []Address {
		if r.Server == "srv_1" {
			return nil
		}
		return served(r)
	}
	p := Compute(in)
	for _, u := range upstreams(p, "srv_1") {
		if u.GetServerId() == "srv_2" && u.GetDraining() {
			t.Fatal("web-1, whose own replica doesn't serve, passes over web-2's")
		}
	}
	if !p.Kept[replicaAt("srv_2")] {
		t.Fatalf("kept %v", p.Kept)
	}
}

// A replica a rollout drains stays drained where held replicas come back: the
// drain wins over the hold (the review's L6).
func TestADrainWinsOverAHold(t *testing.T) {
	in := heldInputs("srv_1", "srv_2")
	in.Draining[replicaAt("srv_2")] = true
	p := Compute(in)
	for _, u := range upstreams(p, "srv_3") {
		if u.GetDraining() != (u.GetServerId() == "srv_2") {
			t.Errorf("web-3 lists %s draining %t", u.GetServerId(), u.GetDraining())
		}
	}
}

// What the keeper says of a held replica an ingress keeps, as it has nothing
// else: kept alone, not held out, so the panel says so (the review's L6).
func TestTheKeeperSaysWhichHeldReplicasAnIngressKeeps(t *testing.T) {
	k, agents, mesh := newKeeper(t)
	for _, a := range agents.agents {
		a.answers = map[string]bool{"srv_1": true, "srv_2": true}
	}
	// web-1 is off the private network, so it reaches its own replica alone.
	mesh.in.Mesh["srv_1"] = Member{Address: netip.MustParseAddr("10.111.255.1")}
	k.Links = func() []LinkFailure { return []LinkFailure{failing("srv_1", time.Hour)} }
	k.Now = func() time.Time { return linkNow }
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h := k.LinkHolds()[replicaAt("srv_1")]; h.PassedOver || !h.KeptAlone {
		t.Fatalf("web-1's replica, which web-1 keeps: %+v", h)
	}
}

// A server held for admission leaves the lists after Compute counted its replica
// as the one that answers: the lists as they finally stand still give no ingress
// held replicas alone (the review's L1).
func TestACutListStillKeepsAHeldReplica(t *testing.T) {
	k, agents, _ := newKeeper(t)
	for _, a := range agents.agents {
		a.answers = map[string]bool{"srv_1": true, "srv_2": true}
	}
	k.Links = func() []LinkFailure { return []LinkFailure{failing("srv_2", time.Hour)} }
	k.Now = func() time.Time { return linkNow }
	// Each ingress is given its lists, and finds web-1's replica answering: until
	// it says so, web-2's is kept.
	for range 2 {
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range agents.agents["srv_3"].last().GetRoutes()[0].GetUpstreams() {
		if u.GetDraining() != (u.GetServerId() == "srv_2") {
			t.Fatalf("before the cut, web-3 lists %s draining %t", u.GetServerId(), u.GetDraining())
		}
	}
	k.Excluded = func() map[string]bool { return map[string]bool{"srv_1": true} }
	if err := k.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	given := agents.agents["srv_3"].last()
	if given == nil || len(given.GetRoutes()) != 1 {
		t.Fatalf("web-3 was given %v", given)
	}
	ups := given.GetRoutes()[0].GetUpstreams()
	if len(ups) != 1 || ups[0].GetServerId() != "srv_2" || ups[0].GetDraining() {
		t.Fatalf("web-3, with web-1 held for admission, lists %v", ups)
	}
	if p, _ := k.Plan(); !p.Kept[replicaAt("srv_2")] {
		t.Fatalf("kept %v", p.Kept)
	}
}

// web-2's replica is held because the path between web-1 and web-2 broke, so
// web-1's ingress reaches no other replica: a change that drains web-1's replica
// would leave web-1's ingress only web-2's, which it can't reach, so it's refused
// with the path to fix (the check's C1). Where web-1 reaches web-2, it goes ahead.
func TestADrainLeavesNoIngressOnlyAHeldReplicaItCantReach(t *testing.T) {
	k, agents, _ := newKeeper(t)
	// web-1's and web-2's proxies find only their own replicas; web-3's both.
	agents.agents["srv_1"].answers = map[string]bool{"srv_1": true}
	agents.agents["srv_2"].answers = map[string]bool{"srv_2": true}
	agents.agents["srv_3"].answers = map[string]bool{"srv_1": true, "srv_2": true}
	k.Links = func() []LinkFailure { return []LinkFailure{failing("srv_2", time.Hour)} }
	k.Now = func() time.Time { return linkNow }
	reach := map[[2]string]bool{{"srv_3", "srv_1"}: true, {"srv_3", "srv_2"}: true, {"srv_1", "srv_3"}: true, {"srv_2", "srv_3"}: true}
	k.Reaches = func(from, to string) bool { return reach[[2]string{from, to}] }
	for range 2 {
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, held := k.LinkHolds()[replicaAt("srv_2")]; !held {
		t.Fatalf("web-2's replica isn't held: %v", k.LinkHolds())
	}
	const refused = "web-1's ingress reaches no other replica of web: web-2's is held out for its link, and web-1 has no working path to web-2. " +
		"Draining web's replica on web-1 would leave web-1's ingress nothing it can reach. Fix the private network between web-1 and web-2, and retry the change"
	if err := k.checkDrainCoverage(t.Context(), replicaAt("srv_1")); err == nil || err.Error() != refused {
		t.Fatalf("draining web-1's replica while web-1 can't reach web-2's: %v", err)
	}
	// Nothing says whether web-1 reaches web-2: it doesn't.
	k.Reaches = nil
	if err := k.checkDrainCoverage(t.Context(), replicaAt("srv_1")); err == nil || err.Error() != refused {
		t.Fatalf("draining web-1's replica with nothing to say web-1 reaches web-2: %v", err)
	}
	// Once web-1's agent finds web-2 again, web-2's stands in at every ingress.
	reach[[2]string{"srv_1", "srv_2"}] = true
	k.Reaches = func(from, to string) bool { return reach[[2]string{from, to}] }
	if err := k.checkDrainCoverage(t.Context(), replicaAt("srv_1")); err != nil {
		t.Fatalf("draining web-1's replica once web-1 reaches web-2: %v", err)
	}
}

// The keeper asks each ingress what its proxy finds answering, and matches each
// answer to its route and server: web-1's ingress finds no other replica, so it
// keeps its own, held one, while web-2's and web-3's pass it over (the check's
// C2).
func TestTheKeeperAsksEachIngressWhatItReaches(t *testing.T) {
	k, agents, _ := newKeeper(t)
	agents.agents["srv_1"].answers = map[string]bool{"srv_1": true}
	agents.agents["srv_2"].answers = map[string]bool{"srv_1": true, "srv_2": true}
	agents.agents["srv_3"].answers = map[string]bool{"srv_2": true}
	k.Links = func() []LinkFailure { return []LinkFailure{failing("srv_1", time.Hour)} }
	k.Now = func() time.Time { return linkNow }
	// The first gives each ingress its list, which the second's statuses answer for.
	for range 2 {
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := k.Plan()
	if r := p.Calls["srv_1"].GetRoutes()[0]; r.GetLocalDraining() || !p.Kept[replicaAt("srv_1")] {
		t.Fatalf("web-1, which reaches no other replica, passes over its own %t, kept %v", r.GetLocalDraining(), p.Kept)
	}
	for _, s := range []string{"srv_2", "srv_3"} {
		for _, u := range upstreams(p, s) {
			if u.GetServerId() == "srv_1" && !u.GetDraining() {
				t.Errorf("%s doesn't pass over web-1's held replica", s)
			}
		}
	}
	if h := k.LinkHolds()[replicaAt("srv_1")]; h.PassedOver || !h.KeptAlone {
		t.Fatalf("the keeper says of web-1's replica %+v", h)
	}
}

// gatedAgents are ingresses whose statuses each say nothing until all of them
// have been asked, so a keeper that asks one after another hears from none in
// time. failing ones say nothing at all.
type gatedAgents struct {
	mu      sync.Mutex
	asked   int
	all     chan struct{}
	failing map[string]bool
	// answers are the servers each ingress finds answering.
	answers map[string][]string
}

func (g *gatedAgents) round() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked, g.all = 0, make(chan struct{})
}

func (g *gatedAgents) Connected() []string { return []string{"srv_1", "srv_2", "srv_3"} }

func (g *gatedAgents) Balancer(server string) (Balancer, bool) {
	return gatedAgent{g: g, ingress: server}, true
}

type gatedAgent struct {
	g       *gatedAgents
	ingress string
}

func (gatedAgent) BalancesFleet() bool { return true }

func (gatedAgent) PutFleet(_ context.Context, call *agentv1.PutFleetCall) (uint64, error) {
	return call.GetGeneration(), nil
}

func (a gatedAgent) FleetStatus(ctx context.Context) (*agentv1.FleetStatusResult, error) {
	g := a.g
	g.mu.Lock()
	g.asked++
	if g.asked == 3 {
		close(g.all)
	}
	all, fail, answers := g.all, g.failing[a.ingress], g.answers[a.ingress]
	g.mu.Unlock()
	select {
	case <-all:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if fail {
		return nil, errors.New("the agent is busy")
	}
	out := &agentv1.FleetStatusResult{}
	for _, s := range answers {
		out.Upstreams = append(out.Upstreams, &agentv1.FleetUpstreamStatus{Environment: "env_a", Name: "www", ServerId: s, Healthy: true})
	}
	return out, nil
}

// The keeper asks every ingress at once, and one that doesn't answer in time
// keeps what it said last for a while rather than flip its list (the check's C3).
func TestTheKeeperAsksTheIngressesAtOnceAndKeepsALateAnswerAWhile(t *testing.T) {
	k, _, _ := newKeeper(t)
	agents := &gatedAgents{failing: map[string]bool{}, answers: map[string][]string{"srv_1": {"srv_2"}, "srv_3": {"srv_2"}}}
	k.Agents = agents
	now := linkNow
	k.Links = func() []LinkFailure { return []LinkFailure{failing("srv_1", time.Hour)} }
	k.Now = func() time.Time { return now }
	passedOver := func() bool {
		t.Helper()
		agents.round()
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		p, _ := k.Plan()
		return p.Calls["srv_1"].GetRoutes()[0].GetLocalDraining()
	}
	// Each status answers only once every ingress is asked: asked one after
	// another, none would in time.
	if !passedOver() {
		t.Fatal("web-1, which finds web-2 answering, keeps its held replica")
	}
	// web-1's next read says nothing: its last answer stands.
	agents.mu.Lock()
	agents.failing["srv_1"] = true
	agents.mu.Unlock()
	now = now.Add(answerKeep)
	if !passedOver() {
		t.Fatal("one missed read flips web-1's list")
	}
	// Past answerKeep since it last said, web-1 has none answering, so it keeps
	// its own.
	now = now.Add(time.Second)
	if passedOver() {
		t.Fatal("web-1 still passes over its held replica long after it last said what it reaches")
	}
}
