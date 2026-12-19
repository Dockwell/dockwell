// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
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

type refusingDomainEngine struct {
	returnsEngine
	refuseDomain string
}

func (e refusingDomainEngine) Propose(ctx context.Context, p revision.Proposal) (*revision.Plan, error) {
	for i := range p.Edits {
		if rt, ok := p.Edits[i].Spec.(*resourcev1.Route); ok && strings.EqualFold(route.Where(rt), e.refuseDomain) {
			return nil, errors.New(e.refuseDomain + " uses a Hetzner Cloud entry, so changing its servers is refused")
		}
	}
	return e.returnsEngine.Propose(ctx, p)
}

// A refusal on a provider route must not block returns on another path
// of the same domain or on another domain.
func TestReturnsProposesPerDomainSoOneRefusalDoesNotBlockOthers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		logger := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(t.Context(), db, logger); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			for _, id := range []string{"srv_1", "srv_2"} {
				if err := tx.CreateServer(t.Context(), store.Server{ID: id, Name: id, CreatedAt: now, CertSerial: id, CertNotAfter: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		kinds := resource.NewRegistry(&dnsprovider.Type{}, &service.Driver{}, &route.Driver{})
		keeper := secretstest.Keeper(db, kinds)
		eng := revision.New(db, kinds, agents{}, keeper, logger)
		var orgID, projectID, env string
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			tr, err := scope.Load(t.Context(), tx)
			if err == nil {
				orgID = tr.Organization.ID
				projectID = tr.Projects[0].ID
				env = tr.Projects[0].Environments[0].ID
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		plan, err := eng.Propose(t.Context(), revision.Proposal{
			Summary: "Seed three fleet routes awaiting srv_2",
			Actor:   "usr_test",
			Edits: []revision.Edit{
				{
					Ref:        resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cloudflare"},
					MustCreate: true,
					Spec:       &resourcev1.DnsProvider{Provider: "cloudflare", ApiToken: strings.Repeat("a", 32), Zones: []string{"example.com"}, Projects: []string{projectID}},
				},
				{
					Ref:        resource.Ref{Kind: service.Kind, Scope: env, Name: "web"},
					MustCreate: true,
					Servers:    []string{"srv_1", "srv_2"},
					Spec:       &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
				},
				{
					Ref:        resource.Ref{Kind: route.Kind, Scope: env, Name: "entry-rt"},
					MustCreate: true,
					Servers:    []string{"srv_1"},
					Spec:       &resourcev1.Route{Domain: "a-entry.example.com", Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{Awaiting: []string{"srv_2"}}},
				},
				{
					Ref:        resource.Ref{Kind: route.Kind, Scope: env, Name: "path-rt"},
					MustCreate: true,
					Servers:    []string{"srv_1"},
					Spec:       &resourcev1.Route{Domain: "a-entry.example.com", Path: "/shop", Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{Awaiting: []string{"srv_2"}}},
				},
				{
					Ref:        resource.Ref{Kind: route.Kind, Scope: env, Name: "direct-rt"},
					MustCreate: true,
					Servers:    []string{"srv_1"},
					Spec:       &resourcev1.Route{Domain: "b-direct.example.com", Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{Awaiting: []string{"srv_2"}}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(t.Context(), plan.Change); err != nil {
			t.Fatal(err)
		}

		h := &Handler{DNS: dnsproviders.New(db, keeper)}
		for project, want := range map[string]string{projectID: "cloudflare", "marketing": ""} {
			if got, tied, err := h.resolveFleetProvider(t.Context(), project, "a-entry.example.com"); err != nil || got != want || len(tied) != 0 {
				t.Fatalf("project %s provider = %q, %v, %v", project, got, tied, err)
			}
		}

		r := &Returns{
			DB:      db,
			Decoder: keeper,
			Engine:  refusingDomainEngine{returnsEngine: eng, refuseDomain: "a-entry.example.com"},
			Ready:   func(id string) bool { return id == "srv_2" },
			Mesh:    func() map[string]bool { return map[string]bool{"srv_1": true, "srv_2": true} },
			Logger:  logger,
		}
		err = r.Once(t.Context())
		if err == nil || !strings.Contains(err.Error(), "a-entry.example.com") {
			t.Fatalf("Once() error = %v, want error naming refused a-entry.example.com", err)
		}

		checkPlaced := func(name string) ([]string, []string) {
			t.Helper()
			var placed, awaiting []string
			if err := db.View(t.Context(), func(tx *store.Tx) error {
				row, err := tx.GetResource(t.Context(), string(route.Kind), env, name)
				if err != nil {
					return err
				}
				placed, err = tx.Placement(t.Context(), row.ID, row.Revision)
				if err != nil {
					return err
				}
				dec, err := keeper.Decode(t.Context(), tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
				if err != nil {
					return err
				}
				awaiting = dec.(*resourcev1.Route).GetFleet().GetAwaiting()
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			slices.Sort(placed)
			return placed, awaiting
		}
		if on, wait := checkPlaced("path-rt"); !slices.Equal(on, []string{"srv_1", "srv_2"}) || len(wait) != 0 {
			t.Fatalf("provider return on /shop blocked by another path: placed=%v awaiting=%v", on, wait)
		}
		if on, wait := checkPlaced("direct-rt"); !slices.Equal(on, []string{"srv_1", "srv_2"}) || len(wait) != 0 {
			t.Fatalf("direct-rt after Once: placed=%v awaiting=%v, want [srv_1 srv_2] and empty awaiting", on, wait)
		}
		if on, wait := checkPlaced("entry-rt"); !slices.Equal(on, []string{"srv_1"}) || !slices.Equal(wait, []string{"srv_2"}) {
			t.Fatalf("entry-rt after Once: placed=%v awaiting=%v, want unchanged [srv_1] awaiting [srv_2]", on, wait)
		}
	})
}
