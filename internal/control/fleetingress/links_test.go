// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"net/netip"
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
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
	if again := k.LinkHoldsNow(); !again[held].PassedOver {
		t.Fatalf("decided again: %v", again)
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

// A rollout that would leave the route with only replicas held for their link
// says so, with its fix.
func TestARolloutPastHeldReplicasNamesTheirLink(t *testing.T) {
	k := &Keeper{}
	k.init()
	k.holds = map[Replica]LinkHold{
		{Server: "srv_2", Environment: "env_a", Service: "web"}: {LinkFailure: failing("srv_2", time.Hour), PassedOver: true},
	}
	if got := k.heldOthers(Replica{Server: "srv_1", Environment: "env_a", Service: "web"}); got != "shared-db" {
		t.Fatalf("held others: %q", got)
	}
	if got := k.heldOthers(Replica{Server: "srv_2", Environment: "env_a", Service: "web"}); got != "" {
		t.Fatalf("a replica counts its own hold: %q", got)
	}
}
