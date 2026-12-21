// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/domains"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A fleet route at a connected Cloudflare zone, on two servers whose service runs
// on one: the plan writes an A record of each server, at 60 s, gives the domain's
// one certificate to each server once an admin confirms it, and the record keeper's
// steps take one out and put it back without drift reading it as gone (ADR 0120).
func TestAFleetRouteKeepsARecordOfEachServer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		addresses := map[string]netip.Addr{
			"hz-1": netip.MustParseAddr("198.51.100.7"),
			"hz-2": netip.MustParseAddr("198.51.100.8"),
		}
		beforeRun(t, func(srv *Server) { withPublicAddresses(srv, addresses) })
		s := newPublishStandOn(t, backend)
		ing := &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}
		s.f.addServerNamed(t, "hz-2", func() []resource.Type { return []resource.Type{&route.Driver{Ingress: ing}} }, nil)
		var second string
		deadline := time.Now().Add(10 * time.Second)
		for second == "" && time.Now().Before(deadline) {
			_ = s.f.store.View(t.Context(), func(tx *store.Tx) error {
				servers, err := tx.ListServers(t.Context())
				for _, srv := range servers {
					if srv.Name == "hz-2" {
						second = srv.ID
					}
				}
				return err
			})
		}
		if second == "" {
			t.Fatal("hz-2 never joined")
		}
		edit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: "www"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: "app.example.com", Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
				Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, Provider: "cloudflare"},
			}}},
			Servers: []string{s.server, second},
		}
		ch := propose(t, s.person, "Serve app.example.com from every server", edit)
		var writes int
		for _, st := range providerSteps(ch) {
			if st.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_CREATE_RECORD {
				writes++
			}
		}
		if writes != 2 {
			t.Fatalf("the plan writes %d records, want one of each server: %+v", writes, providerSteps(ch))
		}
		var keys []string
		for _, a := range keyAccess(ch) {
			keys = append(keys, a.GetAddress())
		}
		if !slices.Equal(keys, []string{certificate.FleetHolder("app.example.com")}) {
			t.Errorf("the plan gives the keys %v, want the domain's one certificate", keys)
		}
		w := watch(t, s.person, ch.GetId())
		if err := s.applyWithPasskey(t, ch); err != nil {
			t.Fatal(err)
		}
		if got := waitWatch(t, w).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("the change ended %v: %s", got.GetState(), got.GetError())
		}
		// Serving from every server is the fleet's, though this route has no sign-in
		// key, and so is serving from one again (ADR 0130).
		fleetOf := func(id string) string {
			t.Helper()
			var scope string
			if err := s.f.store.View(t.Context(), func(tx *store.Tx) error {
				c, err := tx.GetChange(t.Context(), id)
				scope = c.Fleet
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return scope
		}
		if got := fleetOf(ch.GetId()); got != store.FleetDomain {
			t.Errorf("serving from every server is recorded as %q, want %q", got, store.FleetDomain)
		}
		one := proto.CloneOf(edit)
		one.GetSpec().GetRoute().Fleet = nil
		one.Servers = []string{s.server}
		back := propose(t, s.person, "Serve app.example.com from one server", one)
		if got := fleetOf(back.GetId()); got != store.FleetDomain {
			t.Errorf("serving from one server again is recorded as %q, want %q", got, store.FleetDomain)
		}
		if _, err := s.person.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: back.GetId()})); err != nil {
			t.Fatal(err)
		}
		// Nothing points at a server before it serves the domain with its certificate
		// (the review's M9): the change keeps both records held.
		if got := s.cf.Records("example.com"); slices.ContainsFunc(got, func(r cftest.Record) bool { return r.Type == "A" }) {
			t.Fatalf("a record was written before its server served the domain: %+v", got)
		}
		// The record keeper writes each as its server serves it: hz-1 first, as hz-2
		// hasn't its certificate yet.
		serves := map[string]bool{s.server: true}
		pub := s.f.server.publisher
		keeper := &fleetingress.Records{
			DB: s.f.store, Decoder: s.f.server.fleetIngress.records.Decoder, Recorder: pub,
			Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
				return serves[server], true
			},
			Addresses: func() map[string][]netip.Addr {
				return map[string][]netip.Addr{s.server: {addresses["hz-1"]}, second: {addresses["hz-2"]}}
			},
		}
		look := func(n int) {
			for range n {
				if err := keeper.Look(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		look(2)
		if got := s.cf.Records("example.com"); len(got) != 1 || got[0].Content != "198.51.100.7" {
			t.Fatalf("with hz-1 alone serving, Cloudflare holds %+v", got)
		}
		serves[second] = true
		look(2)
		recs := s.cf.Records("example.com")
		var contents []string
		for _, r := range recs {
			if r.Type == "A" {
				contents = append(contents, r.Content)
				if r.TTL != publish.FleetTTL {
					t.Errorf("a fleet record's TTL is %d, want %d", r.TTL, publish.FleetTTL)
				}
			}
		}
		slices.Sort(contents)
		if !slices.Equal(contents, []string{"198.51.100.7", "198.51.100.8"}) {
			t.Fatalf("Cloudflare holds %+v", recs)
		}
		confirmed := s.confirmed(t)
		if !confirmed[s.server][certificate.FleetHolder("app.example.com")] || !confirmed[second][certificate.FleetHolder("app.example.com")] {
			t.Errorf("the domain's key isn't confirmed for both servers: %v", confirmed)
		}

		// hz-2 is unhealthy: its record comes out, and drift doesn't call it gone.
		var hz2 store.CloudflareRecord
		_ = s.f.store.View(t.Context(), func(tx *store.Tx) error {
			rows, err := tx.CloudflareRecordsAll(t.Context())
			for _, r := range rows {
				if r.Content == "198.51.100.8" {
					hz2 = r
				}
			}
			return err
		})
		if err := pub.Withdraw(t.Context(), hz2.ID); err != nil {
			t.Fatal(err)
		}
		if got := s.cf.Records("example.com"); slices.ContainsFunc(got, func(r cftest.Record) bool { return r.Content == "198.51.100.8" }) {
			t.Fatalf("hz-2's record is still at Cloudflare: %+v", got)
		}
		if err := pub.Sync(t.Context(), "cloudflare"); err != nil {
			t.Fatal(err)
		}
		_ = s.f.store.View(t.Context(), func(tx *store.Tx) error {
			r, err := tx.CloudflareRecordByID(t.Context(), hz2.ID)
			if err == nil && r.State != store.CloudflareWithdrawn {
				t.Errorf("after drift's read, hz-2's withdrawn record reads %s", r.State)
			}
			return err
		})
		// A plan made meanwhile keeps it out: putting it back is the keeper's.
		again := propose(t, s.person, "Serve it again", edit)
		if slices.ContainsFunc(providerSteps(again), func(st *dockwellv1.ProviderStep) bool {
			return st.GetAction() != dockwellv1.ProviderAction_PROVIDER_ACTION_UNSPECIFIED && strings.Contains(st.GetTo(), "198.51.100.8")
		}) {
			t.Errorf("a plan writes the withdrawn record again: %+v", providerSteps(again))
		}
		if err := pub.PutBack(t.Context(), hz2.ID); err != nil {
			t.Fatal(err)
		}
		if got := s.cf.Records("example.com"); !slices.ContainsFunc(got, func(r cftest.Record) bool { return r.Content == "198.51.100.8" }) {
			t.Errorf("hz-2's record isn't back: %+v", got)
		}

		// Add the fleet's published direct IPv6 record before switching IPv4.
		v6 := hz2
		v6.Type, v6.Content = "AAAA", "2001:db8::8"
		v6.ID = s.cf.Put(v6.Zone, cftest.Record{Type: v6.Type, Name: v6.Name, Content: v6.Content, TTL: v6.TTL, Comment: v6.Comment})
		if err := s.f.store.Update(t.Context(), func(tx *store.Tx) error { return tx.PutCloudflareRecord(t.Context(), v6) }); err != nil {
			t.Fatal(err)
		}
		keeper.Addresses = func() map[string][]netip.Addr {
			return map[string][]netip.Addr{s.server: {addresses["hz-1"]}, second: {addresses["hz-2"], netip.MustParseAddr(v6.Content)}}
		}
		// Provider entry holds the direct records and restores them before it
		// removes its own record. This uses the same fake Cloudflare as the keeper.
		const domain = "app.example.com"
		if err := pub.EntryDNSCheck(t.Context(), domain); err != nil {
			t.Fatal(err)
		}
		edge := store.CloudAsset{Name: domain, Marker: "dw-example", IPv4: "198.51.100.9"}
		if err := pub.EntryDNS(t.Context(), edge, true, nil); err != nil {
			t.Fatal(err)
		}
		if got := s.cf.Records("example.com"); len(got) != 2 || got[0].Content != edge.IPv4 || got[0].TTL != 60 || got[0].Proxied || got[1].Content != v6.Content {
			t.Fatalf("DNS did not move to the provider entry: %+v", got)
		}
		edge.ResourceID, edge.Kind, edge.State = "entry-test", string(cloud.EntryKind), "ready"
		if err := s.f.store.Update(t.Context(), func(tx *store.Tx) error { return tx.PutCloudAsset(t.Context(), edge) }); err != nil {
			t.Fatal(err)
		}
		keeper.External = func(ctx context.Context, domain string) (bool, bool, error) {
			return cloudOwnsDNS(ctx, s.f.store, domain)
		}
		look(2)
		if got := s.cf.Records("example.com"); len(got) != 2 || got[0].Content != edge.IPv4 || got[1].Content != v6.Content {
			t.Fatalf("the record keeper disturbed IPv4 entry or direct IPv6 DNS: %+v", got)
		}
		if err := pub.EntryDNS(t.Context(), edge, false, func(server string) bool { return server == s.server }); err != nil {
			t.Fatal(err)
		}
		if got := s.cf.Records("example.com"); len(got) != 2 || got[0].Content != "198.51.100.7" || got[1].Content != v6.Content {
			t.Fatalf("direct DNS did not return to healthy ingress: %+v", got)
		}
		if err := pub.EntryDNS(t.Context(), edge, true, nil); err != nil {
			t.Fatal(err)
		}
		available, err := pub.FallbackEntryDNS(t.Context(), edge, publish.EntryFallback{Exclude: s.server}, func(store.CloudflareRecord) bool { return true })
		if err != nil || !available {
			t.Fatalf("another ingress could not receive direct DNS: %t, %v", available, err)
		}
		if got := s.cf.Records("example.com"); len(got) != 2 || got[0].Content != "198.51.100.8" || got[1].Content != v6.Content {
			t.Fatalf("fallback restored the leaving server or left the entry: %+v", got)
		}
		if err := pub.EntryDNS(t.Context(), edge, true, nil); err != nil {
			t.Fatal(err)
		}
		available, err = pub.FallbackEntryDNS(t.Context(), edge, publish.EntryFallback{Exclude: s.server, Emergency: true}, func(store.CloudflareRecord) bool { return false })
		if err != nil || available || len(s.cf.Records("example.com")) != 0 {
			t.Fatalf("emergency withdrawal retained entry DNS: %t, %v, %v", available, err, s.cf.Records("example.com"))
		}
	})
}

// N20: a watcher the engine drops for falling behind watches again, and wakes
// both keepers once, as what it missed isn't known; then each change's end wakes
// them as before.
func TestTheFleetHearsChangesAgainOnceDropped(t *testing.T) {
	watches := make(chan chan revision.Update, 2)
	dropped := make(chan revision.Update)
	close(dropped)
	live := make(chan revision.Update, 4)
	watches <- dropped
	watches <- live
	var calls int
	woken := make(chan struct{}, 8)
	f := &fleetIngress{
		watch: func(context.Context) <-chan revision.Update {
			calls++
			return <-watches
		},
		wake: func() { woken <- struct{}{} },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.hearChanges(ctx)
	}()
	wait := func(what string) {
		t.Helper()
		select {
		case <-woken:
		case <-time.After(5 * time.Second):
			t.Fatalf("no wake %s", what)
		}
	}
	wait("once the watcher was dropped")
	live <- revision.Update{Change: "chg_1"} // a step: nothing
	live <- revision.Update{Change: "chg_1", State: store.ChangeApplied}
	wait("as a change applied")
	cancel()
	<-done
	if calls != 2 {
		t.Errorf("it watched %d times, want 2", calls)
	}
	if len(woken) != 0 {
		t.Errorf("a step woke the keepers")
	}
}

// A server the plan serving a domain from every server left out, as down, is added
// to the route in a change of Dockwell's own once it's back, and comes off the
// route's awaited list, so nobody has to plan the domain again (ADR 0120, #1049).
func TestAServerThatsBackServesItsFleetDomainAgain(t *testing.T) {
	t.Parallel()
	s := newPublishStandOn(t, store.SQLite)
	ing := &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}
	s.f.addServerNamed(t, "hz-2", func() []resource.Type { return []resource.Type{&route.Driver{Ingress: ing}} }, nil)
	var second string
	for deadline := time.Now().Add(10 * time.Second); second == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_ = s.f.store.View(t.Context(), func(tx *store.Tx) error {
			servers, err := tx.ListServers(t.Context())
			for _, srv := range servers {
				if srv.Name == "hz-2" {
					second = srv.ID
				}
			}
			return err
		})
	}
	if second == "" {
		t.Fatal("hz-2 never joined")
	}
	ref := resource.Ref{Kind: route.Kind, Scope: s.env, Name: "www"}
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: "www"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			// srv_left awaited, then removed from the fleet before it came back (#1049's review, M4).
			Domain: "app.example.com", Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{Awaiting: []string{second, "srv_left"}},
		}}},
		Servers: []string{s.server},
	}
	ch := propose(t, s.person, "Serve app.example.com from every server", edit)
	if err := s.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	placed := func() ([]string, *resourcev1.Route) {
		t.Helper()
		var on []string
		var rt *resourcev1.Route
		if err := s.f.store.View(t.Context(), func(tx *store.Tx) error {
			row, err := tx.GetResource(t.Context(), string(route.Kind), ref.Scope, ref.Name)
			if err != nil {
				return err
			}
			spec, err := s.f.server.fleetIngress.records.Decoder.Decode(t.Context(), tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err != nil {
				return err
			}
			rt = spec.(*resourcev1.Route)
			on, err = tx.Placement(t.Context(), row.ID, row.Revision)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(on)
		return on, rt
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		if on, _ := placed(); slices.Equal(on, []string{s.server}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first change never applied")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Its placement is on record before its steps end: the change it proposes
	// next would find www still being applied.
	s.f.engine.Wait()
	ready := false
	r := &domains.Returns{
		DB: s.f.store, Decoder: s.f.server.fleetIngress.records.Decoder, Engine: s.f.server.changes, Logger: slog.New(slog.DiscardHandler),
		Ready: func(id string) bool { return ready && id == second },
		Mesh:  func() map[string]bool { return map[string]bool{s.server: true, second: true} },
	}
	// Still away: nothing is added, and the server that left comes off the list.
	if err := r.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if on, rt := placed(); !slices.Equal(on, []string{s.server}) || !slices.Equal(rt.GetFleet().GetAwaiting(), []string{second}) {
		t.Fatalf("while hz-2 is away the route is on %v awaiting %v", on, rt.GetFleet().GetAwaiting())
	}
	ready = true
	if err := r.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{s.server, second}
	slices.Sort(want)
	on, rt := placed()
	if !slices.Equal(on, want) || len(rt.GetFleet().GetAwaiting()) != 0 {
		t.Fatalf("once hz-2 is back the route is on %v awaiting %v, want both and nothing awaited", on, rt.GetFleet().GetAwaiting())
	}
	var last store.Change
	if err := s.f.store.View(t.Context(), func(tx *store.Tx) error {
		page, err := tx.ListChanges(t.Context(), store.ChangePage{}, 1)
		if len(page) > 0 {
			last = page[0]
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if last.Summary != "Serve app.example.com from hz-2 again" || last.Actor != revision.SystemActor {
		t.Errorf("the change is %q by %q, want Dockwell's own naming the domain and hz-2", last.Summary, last.Actor)
	}
}
