// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// A fleet of three in two regions, with the private network on every server, and
// a route served from all three to web, which runs on two of them.
func threeServers() Inputs {
	return Inputs{
		Routes: []Route{{
			ID: "rte_1", Environment: "env_a", Name: "www", Domain: "app.example.com", Service: "web", Port: 8080,
			Ingress: []string{"srv_1", "srv_2", "srv_3"}, Replicas: []string{"srv_1", "srv_2"},
		}},
		Servers: map[string]Server{
			"srv_1": {ID: "srv_1", Name: "web-1", Region: "eu"},
			"srv_2": {ID: "srv_2", Name: "web-2", Region: "us"},
			"srv_3": {ID: "srv_3", Name: "web-3", Region: "eu"},
		},
		Mesh: map[string]Member{
			"srv_1": {Address: netip.MustParseAddr("10.111.255.1"), Running: true},
			"srv_2": {Address: netip.MustParseAddr("10.111.255.2"), Running: true},
			"srv_3": {Address: netip.MustParseAddr("10.111.255.3"), Running: true},
		},
		Addresses: func(r Replica) []Address {
			if r.Environment != "env_a" || r.Service != "web" {
				return nil
			}
			switch r.Server {
			case "srv_1":
				return []Address{{Address: "10.112.0.5", Container: "c1"}}
			case "srv_2":
				return []Address{{Address: "10.112.16.5", Container: "c2"}}
			}
			return nil
		},
		Draining: map[Replica]bool{},
		Gone:     map[string]bool{},
	}
}

func upstreams(p Plan, server string) []*agentv1.FleetUpstream {
	if c := p.Calls[server]; c != nil && len(c.GetRoutes()) > 0 {
		return c.GetRoutes()[0].GetUpstreams()
	}
	return nil
}

func addresses(ups []*agentv1.FleetUpstream) []string {
	var out []string
	for _, u := range ups {
		out = append(out, u.GetAddress())
	}
	return out
}

func TestEachIngressGetsTheReplicasOnOtherServers(t *testing.T) {
	p := Compute(threeServers())
	// web-1 runs a replica, which its own proxy reaches directly: it's given web-2's.
	if got := addresses(upstreams(p, "srv_1")); !slices.Equal(got, []string{"10.112.16.5:8080"}) {
		t.Errorf("web-1 is given %v, want web-2's replica alone", got)
	}
	// web-3 runs none: it's given both, each with its server and region.
	ups := upstreams(p, "srv_3")
	if got := addresses(ups); !slices.Equal(got, []string{"10.112.0.5:8080", "10.112.16.5:8080"}) {
		t.Fatalf("web-3 is given %v, want both replicas", got)
	}
	if ups[0].GetServerId() != "srv_1" || ups[0].GetRegion() != "eu" || ups[1].GetServerId() != "srv_2" || ups[1].GetRegion() != "us" {
		t.Errorf("web-3's replicas say %v", ups)
	}
	r := p.Calls["srv_3"].GetRoutes()[0]
	if r.GetService() != "web" || r.GetPort() != 8080 || r.GetEnvironment() != "env_a" || r.GetName() != "www" || p.Calls["srv_3"].GetRegion() != "eu" {
		t.Errorf("web-3's route reads %v in %q", r, p.Calls["srv_3"].GetRegion())
	}
	// The private network opens each ingress to each replica's port, at both ends.
	want := []*agentv1.MeshIngress{
		{From: "10.111.255.3", To: "10.112.0.5", Port: 8080},
		{From: "10.111.255.3", To: "10.112.16.5", Port: 8080},
	}
	got := p.Paths["srv_3"]
	if len(got) != len(want) {
		t.Fatalf("web-3's paths are %v", got)
	}
	for i := range want {
		if got[i].GetFrom() != want[i].GetFrom() || got[i].GetTo() != want[i].GetTo() || got[i].GetPort() != want[i].GetPort() {
			t.Errorf("web-3's path %d is %v, want %v", i, got[i], want[i])
		}
	}
	if !slices.ContainsFunc(p.Paths["srv_1"], func(m *agentv1.MeshIngress) bool { return m.GetFrom() == "10.111.255.3" && m.GetTo() == "10.112.0.5" }) {
		t.Errorf("web-1, where the replica runs, doesn't open web-3's path to it: %v", p.Paths["srv_1"])
	}
	if slices.ContainsFunc(p.Paths["srv_3"], func(m *agentv1.MeshIngress) bool { return m.GetFrom() == "10.111.255.1" }) {
		t.Errorf("web-3 opens a path that isn't its: %v", p.Paths["srv_3"])
	}
}

func TestWithThePrivateNetworkOffAServerReachesItsOwnReplicasAlone(t *testing.T) {
	in := threeServers()
	in.Mesh["srv_2"] = Member{Address: netip.MustParseAddr("10.111.255.2")}
	p := Compute(in)
	if got := addresses(upstreams(p, "srv_1")); len(got) != 0 {
		t.Errorf("web-1 is given %v, though web-2's private network is off", got)
	}
	if got := addresses(upstreams(p, "srv_2")); len(got) != 0 {
		t.Errorf("web-2, off the private network, is given %v", got)
	}
	if got := addresses(upstreams(p, "srv_3")); !slices.Equal(got, []string{"10.112.0.5:8080"}) {
		t.Errorf("web-3 is given %v, want web-1's alone", got)
	}
	in.Mesh = nil
	p = Compute(in)
	for _, s := range []string{"srv_1", "srv_2", "srv_3"} {
		if len(upstreams(p, s)) != 0 || len(p.Paths[s]) != 0 {
			t.Errorf("with no private network %s is given %v and %v", s, upstreams(p, s), p.Paths[s])
		}
	}
}

func TestADrainedReplicaIsMarkedButNeverTheLastOne(t *testing.T) {
	in := threeServers()
	in.Draining[Replica{Server: "srv_2", Environment: "env_a", Service: "web"}] = true
	p := Compute(in)
	for _, u := range upstreams(p, "srv_3") {
		if u.GetDraining() != (u.GetServerId() == "srv_2") {
			t.Errorf("on web-3, %s reads draining %t", u.GetAddress(), u.GetDraining())
		}
	}
	// On web-1, its own replica serves, so web-2's may drain.
	if ups := upstreams(p, "srv_1"); len(ups) != 1 || !ups[0].GetDraining() {
		t.Errorf("on web-1, web-2's replica reads %v", ups)
	}
	// On web-2, what drains is its own, and web-1's serves.
	if r := p.Calls["srv_2"].GetRoutes()[0]; !r.GetLocalDraining() || r.GetUpstreams()[0].GetDraining() {
		t.Errorf("on web-2, its own replica should drain and web-1's serve: %v", r)
	}

	// Both drain at once: none is taken out anywhere, as nothing would serve.
	in.Draining[Replica{Server: "srv_1", Environment: "env_a", Service: "web"}] = true
	p = Compute(in)
	for _, s := range []string{"srv_1", "srv_2", "srv_3"} {
		r := p.Calls[s].GetRoutes()[0]
		if r.GetLocalDraining() || slices.ContainsFunc(r.GetUpstreams(), func(u *agentv1.FleetUpstream) bool { return u.GetDraining() }) {
			t.Errorf("with every replica draining, %s still takes one out: %v", s, r)
		}
	}
}

func TestAContainerThatLeftStaysOut(t *testing.T) {
	in := threeServers()
	in.Gone["c2"] = true
	p := Compute(in)
	if got := addresses(upstreams(p, "srv_3")); !slices.Equal(got, []string{"10.112.0.5:8080"}) {
		t.Errorf("web-3 is given %v; the container that left still reads as serving", got)
	}
}

func TestOnlyTheRoutedServicesReplicasAreUpstreams(t *testing.T) {
	in := threeServers()
	in.Routes = append(in.Routes, Route{ID: "rte_2", Environment: "env_b", Name: "api", Service: "api", Port: 9000, Ingress: []string{"srv_3"}, Replicas: []string{"srv_1"}})
	p := Compute(in)
	routes := p.Calls["srv_3"].GetRoutes()
	if len(routes) != 2 {
		t.Fatalf("web-3 is given %d routes", len(routes))
	}
	for _, r := range routes {
		if r.GetName() == "api" && len(r.GetUpstreams()) != 0 {
			t.Errorf("env_b's api route reaches %v, which are env_a's web replicas", r.GetUpstreams())
		}
	}
	if slices.ContainsFunc(p.Paths["srv_3"], func(m *agentv1.MeshIngress) bool { return m.GetPort() == 9000 }) {
		t.Errorf("a path opened to a port nothing of api's serves on: %v", p.Paths["srv_3"])
	}
}

// A replica on another server is listed to an ingress only once its path through
// the private network is open at both ends; the path is opened all the same (the
// review's M2).
func TestAReplicaIsListedOnceItsPathIsOpen(t *testing.T) {
	in := threeServers()
	in.Opened = func(p *agentv1.MeshIngress, from, to string) bool {
		if p.GetFrom() != in.Mesh[from].Address.String() || to != map[string]string{"10.112.0.5": "srv_1", "10.112.16.5": "srv_2"}[p.GetTo()] {
			t.Errorf("path %v asked from %s to %s", p, from, to)
		}
		return p.GetTo() != "10.112.16.5"
	}
	p := Compute(in)
	if got := addresses(upstreams(p, "srv_3")); !slices.Equal(got, []string{"10.112.0.5:8080"}) {
		t.Errorf("web-3 is given %v before web-2's path is open", got)
	}
	if !slices.ContainsFunc(p.Paths["srv_3"], func(m *agentv1.MeshIngress) bool { return m.GetTo() == "10.112.16.5" }) {
		t.Errorf("the path to web-2's replica isn't opened: %v", p.Paths["srv_3"])
	}
}

// N6: while a policy change waits for its report, no path reads as open, but what a
// server was given stays: a server with no replica of its own keeps sending to the
// others, and a draining replica stays out of its own server's list.
func TestAMissingConfirmationTakesNothingAway(t *testing.T) {
	in := threeServers()
	in.Opened = func(*agentv1.MeshIngress, string, string) bool { return false }
	in.Draining[Replica{Server: "srv_2", Environment: "env_a", Service: "web"}] = true
	given := map[string][]string{"srv_2": {"10.112.0.5:8080"}, "srv_3": {"10.112.0.5:8080", "10.112.16.5:8080"}}
	in.Given = func(server, environment, name, address string) bool {
		return environment == "env_a" && name == "www" && slices.Contains(given[server], address)
	}
	p := Compute(in)
	if got := addresses(upstreams(p, "srv_3")); !slices.Equal(got, []string{"10.112.0.5:8080", "10.112.16.5:8080"}) {
		t.Errorf("web-3, which runs no replica, is given %v while the policy waits", got)
	}
	web2 := p.Calls["srv_2"].GetRoutes()[0]
	if !web2.GetLocalDraining() || !slices.Equal(addresses(web2.GetUpstreams()), []string{"10.112.0.5:8080"}) {
		t.Errorf("web-2 sends to its draining replica again while the policy waits: %v", web2)
	}
	// A replica it was never given waits for its path all the same.
	given["srv_3"] = given["srv_3"][:1]
	p = Compute(in)
	if got := addresses(upstreams(p, "srv_3")); !slices.Equal(got, []string{"10.112.0.5:8080"}) {
		t.Errorf("web-3 is given %v, a new replica before its path is open", got)
	}
}

func TestComputeBindsMeshPathsToReplicaIdentities(t *testing.T) {
	member := func(a string) Member { return Member{Address: netip.MustParseAddr(a), Running: true} }
	id := strings.Repeat("a", 64)
	in := Inputs{
		Routes: []Route{{Environment: "env_example", Name: "example", Service: "web", Port: 8080, Ingress: []string{"ingress"}, Replicas: []string{"replica"}}},
		Mesh:   map[string]Member{"ingress": member("10.111.255.1"), "replica": member("10.111.255.2")},
		Addresses: func(Replica) []Address {
			return []Address{{Address: "10.112.16.5", Container: id}, {Address: "10.112.16.6"}}
		},
		Identity: replicaKeys(Plan{}),
	}
	plan := Compute(in)
	up := plan.Calls["ingress"].GetRoutes()[0].GetUpstreams()
	targets := plan.Calls["replica"].GetTargets()
	paths := plan.Paths["ingress"]
	if len(up) != 1 || len(targets) != 1 || len(paths) != 1 {
		t.Fatalf("made %d upstreams, %d targets and %d paths", len(up), len(targets), len(paths))
	}
	if up[0].GetContainerId() != id || targets[0].GetContainerId() != id ||
		up[0].GetKey() == "" || up[0].GetKey() != targets[0].GetKey() ||
		up[0].GetAddress() != "10.112.16.5:8080" || paths[0].GetPort() == 8080 {
		t.Fatal("the source and receiving endpoint don't describe the same replica")
	}
	in.Identity = replicaKeys(plan)
	next := Compute(in)
	if next.Calls["replica"].GetTargets()[0].GetKey() != targets[0].GetKey() {
		t.Fatal("the replica lost its identity on refresh")
	}
	id = strings.Repeat("b", 64)
	recreated := Compute(in)
	if recreated.Calls["replica"].GetTargets()[0].GetKey() == targets[0].GetKey() {
		t.Fatal("a replacement container inherited the old identity")
	}
}
