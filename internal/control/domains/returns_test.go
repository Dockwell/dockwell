// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"slices"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
)

// A server the plan left out is added to the route once it's back and can serve
// it, and comes off the awaited list; one still down stays on it (ADR 0120, #1049).
func TestAServerThatsBackIsAddedToItsFleetRoutes(t *testing.T) {
	spec := func(domain, service string, awaiting ...string) *resourcev1.Route {
		return &resourcev1.Route{Domain: domain, Service: service, Port: 8080, Fleet: &resourcev1.RouteFleet{SignInKeyFingerprint: "fp", Awaiting: awaiting}}
	}
	routes := []awaited{
		{
			ref: resource.Ref{Kind: route.Kind, Scope: "env_1", Name: "blog"}, revision: 4,
			spec: spec("blog.example.com", "blog", "srv_3", "srv_5"), placed: []string{"srv_1", "srv_2"}, replicas: []string{"srv_2"},
		},
		{
			// Back, but off the private network and running no replica: it can't reach one, so it waits.
			ref: resource.Ref{Kind: route.Kind, Scope: "env_1", Name: "shop"}, revision: 2,
			spec: spec("shop.example.com", "shop", "srv_4"), placed: []string{"srv_1"},
		},
		{
			// Planned onto it since by hand: nothing to add, and it comes off the list when anything else changes.
			ref: resource.Ref{Kind: route.Kind, Scope: "env_1", Name: "api"}, revision: 7,
			spec: spec("api.example.com", "api", "srv_1"), placed: []string{"srv_1"},
		},
	}
	ready := func(id string) bool { return id == "srv_3" || id == "srv_4" || id == "srv_1" }
	mesh := map[string]bool{"srv_1": true, "srv_2": true, "srv_3": true}
	fleet := map[string]string{"srv_1": "web-1", "srv_2": "web-2", "srv_3": "web-3", "srv_4": "web-4", "srv_5": "web-5"}
	edits, notes, summary := returning(routes, ready, mesh, fleet)
	if len(edits) != 1 {
		t.Fatalf("edits %+v, want blog's alone", edits)
	}
	e := edits[0]
	if e.Ref.Name != "blog" || e.Base != 4 || !slices.Equal(e.Servers, []string{"srv_1", "srv_2", "srv_3"}) {
		t.Errorf("edit %+v, want blog at revision 4 on srv_1, srv_2 and srv_3", e)
	}
	next, ok := e.Spec.(*resourcev1.Route)
	if !ok || !slices.Equal(next.GetFleet().GetAwaiting(), []string{"srv_5"}) || next.GetFleet().GetSignInKeyFingerprint() != "fp" {
		t.Errorf("spec %+v, want srv_5 still awaited and the rest kept", next)
	}
	if routes[0].spec.GetFleet().GetAwaiting()[0] != "srv_3" {
		t.Error("the route read was changed in place")
	}
	if len(notes) != 1 || notes[0].Reason != ReturnedReason || !slices.Equal(notes[0].Names, []string{"blog.example.com", "web-3", "srv_3"}) {
		t.Errorf("notes %+v, want one naming the domain, web-3 and its ID", notes)
	}
	if summary != "Serve blog.example.com from web-3 again" {
		t.Errorf("summary %q", summary)
	}
}

// Nothing ready is no change at all.
func TestNoServerBackIsNoChange(t *testing.T) {
	routes := []awaited{{
		ref:  resource.Ref{Kind: route.Kind, Scope: "env_1", Name: "blog"},
		spec: &resourcev1.Route{Domain: "blog.example.com", Fleet: &resourcev1.RouteFleet{Awaiting: []string{"srv_3"}}},
	}}
	if edits, notes, summary := returning(routes, func(string) bool { return false }, nil, map[string]string{"srv_3": "web-3"}); edits != nil || notes != nil || summary != "" {
		t.Errorf("got %v %v %q, want nothing", edits, notes, summary)
	}
}

// The note of records kept by hand names the addresses to point the domain at, of
// the servers it's served from alone, for the plan's Copy (#1049, D3).
func TestRecordsByHandNameTheAddresses(t *testing.T) {
	v4 := func(a string) *dockwellv1.ServerNetwork {
		return &dockwellv1.ServerNetwork{Ipv4: &dockwellv1.PublicAddress{Address: a}}
	}
	fleet := []*dockwellv1.Server{
		{Id: "srv_1", Network: v4("198.51.100.7")},
		{Id: "srv_2", Network: &dockwellv1.ServerNetwork{Ipv4: &dockwellv1.PublicAddress{Address: "198.51.100.8"}, Ipv6: &dockwellv1.PublicAddress{Address: "2001:db8::8"}}},
		{Id: "srv_3", Network: v4("198.51.100.9")},
	}
	got := byHandNames("blog.example.com", "", []string{"srv_1", "srv_2"}, fleet)
	if want := []string{"blog.example.com", "", "198.51.100.7", "198.51.100.8", "2001:db8::8"}; !slices.Equal(got, want) {
		t.Errorf("names %v, want %v", got, want)
	}
}

// A server that left the fleet isn't awaited any more: it comes off the list in a
// change of its own, and nothing else changes (#1049's review, M4). With no fleet
// read, nobody is taken for gone.
func TestAServerThatLeftIsNotAwaited(t *testing.T) {
	routes := []awaited{{
		ref: resource.Ref{Kind: route.Kind, Scope: "env_1", Name: "blog"}, revision: 2,
		spec:   &resourcev1.Route{Domain: "blog.example.com", Fleet: &resourcev1.RouteFleet{Awaiting: []string{"srv_3", "srv_9"}}},
		placed: []string{"srv_1"},
	}}
	edits, notes, summary := returning(routes, func(string) bool { return false }, nil, map[string]string{"srv_1": "web-1", "srv_3": "web-3"})
	if len(edits) != 1 || !slices.Equal(edits[0].Servers, []string{"srv_1"}) {
		t.Fatalf("edits %+v, want blog on srv_1 alone", edits)
	}
	if got := edits[0].Spec.(*resourcev1.Route).GetFleet().GetAwaiting(); !slices.Equal(got, []string{"srv_3"}) {
		t.Errorf("awaiting %v, want srv_3 alone", got)
	}
	if len(notes) != 1 || notes[0].Reason != ForgottenReason || !slices.Equal(notes[0].Names, []string{"blog.example.com", "srv_9"}) {
		t.Errorf("notes %+v", notes)
	}
	if summary != "Stop waiting for removed servers to serve blog.example.com" {
		t.Errorf("summary %q", summary)
	}
	if edits, _, _ := returning(routes, func(string) bool { return false }, nil, nil); edits != nil {
		t.Errorf("with no fleet read, it changed %+v", edits)
	}
}

// B12: while a fleet route moves away from Cloudflare's proxy to DNS-only
// records, Returns does not silently admit an awaited server without passkey
// consent; once the move ends, or on moves that keep the same way, it admits it.
func TestReturnsHoldsAwaitedServersWhileLeavingProxy(t *testing.T) {
	ready := func(id string) bool { return id == "srv_3" }
	mesh := map[string]bool{"srv_1": true, "srv_3": true}
	fleet := map[string]string{"srv_1": "web-1", "srv_3": "web-3"}

	leaving := []awaited{{
		ref: resource.Ref{Kind: route.Kind, Scope: "env_1", Name: "proxied"}, revision: 3,
		spec: &resourcev1.Route{
			Domain: "proxied.example.com", Service: "web", Port: 8080,
			Fleet: &resourcev1.RouteFleet{Awaiting: []string{"srv_3"}},
			Publish: &resourcev1.RoutePublish{
				Provider: "cloudflare",
				Way:      resourcev1.RouteWay_ROUTE_WAY_PROXY,
				Move:     &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			},
		},
		placed: []string{"srv_1"}, replicas: []string{"srv_1"},
	}}
	if edits, _, _ := returning(leaving, ready, mesh, fleet); len(edits) != 0 {
		t.Fatalf("leaving proxy admitted awaited server automatically: %+v", edits)
	}

	direct := []awaited{{
		ref: resource.Ref{Kind: route.Kind, Scope: "env_1", Name: "direct"}, revision: 3,
		spec: &resourcev1.Route{
			Domain: "direct.example.com", Service: "web", Port: 8080,
			Fleet: &resourcev1.RouteFleet{Awaiting: []string{"srv_3"}},
			Publish: &resourcev1.RoutePublish{
				Provider: "cloudflare",
				Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
				Move:     &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			},
		},
		placed: []string{"srv_1"}, replicas: []string{"srv_1"},
	}}
	if edits, _, _ := returning(direct, ready, mesh, fleet); len(edits) != 1 || !slices.Equal(edits[0].Servers, []string{"srv_1", "srv_3"}) {
		t.Fatalf("direct move returning = %+v, want srv_3 admitted", edits)
	}
}

// What the traffic path says of an awaited server matches what Returns waits for.
func TestAnAwaitedServerSaysWhyItWaits(t *testing.T) {
	h := &Handler{}
	srv := func(c dockwellv1.Connection) *dockwellv1.Server {
		return &dockwellv1.Server{Id: "srv_3", Name: "web-3", Connection: c}
	}
	for _, c := range []struct {
		srv          *dockwellv1.Server
		mesh         map[string]bool
		runs         bool
		leavingProxy bool
		want         dockwellv1.TrafficAwaitedReason
	}{
		{srv(dockwellv1.Connection_CONNECTION_UNREACHABLE), nil, false, false, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DOWN},
		{srv(dockwellv1.Connection_CONNECTION_PENDING), nil, false, false, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_WAITING_AGENT},
		{srv(dockwellv1.Connection_CONNECTION_CONNECTED), nil, false, false, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_MESH_OFF},
		{srv(dockwellv1.Connection_CONNECTION_CONNECTED), nil, true, false, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_READY},
		{srv(dockwellv1.Connection_CONNECTION_CONNECTED), map[string]bool{"srv_3": true}, false, false, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_READY},
		// C4: while a fleet move leaves Cloudflare's proxy, a ready server waits for the move to end.
		{srv(dockwellv1.Connection_CONNECTION_CONNECTED), nil, true, true, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DNS_MOVE},
		{srv(dockwellv1.Connection_CONNECTION_CONNECTED), map[string]bool{"srv_3": true}, false, true, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DNS_MOVE},
		{srv(dockwellv1.Connection_CONNECTION_UNREACHABLE), nil, true, true, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DOWN},
		{srv(dockwellv1.Connection_CONNECTION_CONNECTED), nil, false, true, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_MESH_OFF},
	} {
		if got := h.awaitedNow(c.srv, c.mesh, c.runs, c.leavingProxy); got != c.want {
			t.Errorf("%v mesh %v runs %v leavingProxy %v: %v, want %v", c.srv.GetConnection(), c.mesh, c.runs, c.leavingProxy, got, c.want)
		}
	}
}
