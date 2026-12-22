// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// specs decodes what the stand stores, in the clear.
type specs struct{}

func (specs) Decode(_ context.Context, _ *store.Tx, at store.SpecAt, b []byte) (proto.Message, error) {
	var m proto.Message
	switch at.Kind {
	case "route":
		m = &resourcev1.Route{}
	case "service":
		m = &resourcev1.Service{}
	default:
		return nil, errors.New("not a stand kind: " + at.Kind)
	}
	return m, proto.Unmarshal(b, m)
}

// fakeDNS is Cloudflare's view of the stand's zone: what it holds, and whether
// a read came while the leases were held.
type fakeDNS struct {
	mu      sync.Mutex
	records []LiveRecord
	failing bool
	held    bool
	// unleased counts reads made while Hold wasn't holding.
	unleased int
	// lost has the fence fail, as a lease taken over would.
	lost bool
}

func (f *fakeDNS) ScopeOf(context.Context, string, string) (DNSScope, error) {
	return DNSScope{Provider: "cf", Kind: "cloudflare", ZoneID: "zone-1", Display: "Cloudflare"}, nil
}

func (f *fakeDNS) Read(context.Context, DNSScope, string) ([]LiveRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.held {
		f.unleased++
	}
	if f.failing {
		return nil, errors.New("Cloudflare: Authentication error (10000)")
	}
	return slices.Clone(f.records), nil
}

func (f *fakeDNS) Hold(ctx context.Context, _ string, _ []DNSScope, fn func(context.Context, func(context.Context, *store.Tx) error) error) error {
	f.mu.Lock()
	f.held = true
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.held = false; f.mu.Unlock() }()
	return fn(ctx, func(context.Context, *store.Tx) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.lost {
			return store.ErrDNSLease
		}
		return nil
	})
}

// stand is app.example.com, a fleet domain whose records Dockwell keeps at
// Cloudflare, served by web-1 and web-2, each running a replica of shop.
type stand struct {
	db       *store.DB
	guard    *Guard
	dns      *fakeDNS
	records  *fleetingress.Records
	now      time.Time
	healthy  map[string]bool
	statuses map[string]*agentv1.FleetStatusResult
	routeID  string
	svcID    string
	// spec is the route as stored, where a test stores another; nil is
	// Cloudflare's.
	spec      *resourcev1.Route
	addresses map[string][]netip.Addr
}

const domainName = "app.example.com"

func newStand(t *testing.T, b store.Backend) *stand {
	t.Helper()
	db, _ := storetest.Open(t, b)
	s := &stand{
		db: db, now: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC), healthy: map[string]bool{"srv_1": true, "srv_2": true},
		dns: &fakeDNS{records: []LiveRecord{
			{ID: "cf-1", Type: "A", Content: "192.0.2.1", TTL: 60},
			{ID: "cf-2", Type: "A", Content: "192.0.2.2", TTL: 60},
		}},
		statuses: map[string]*agentv1.FleetStatusResult{},
	}
	ctx := t.Context()
	route := &resourcev1.Route{Domain: domainName, Service: "shop", Port: 8080, Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{Provider: "cf"}}
	svc := &resourcev1.Service{}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		org := store.Organization{ID: "org_1", Name: "default", CreatedAt: s.now}
		if err := tx.CreateOrganization(ctx, org); err != nil {
			return err
		}
		for _, srv := range []string{"srv_1", "srv_2", "srv_3"} {
			if err := tx.CreateServer(ctx, store.Server{ID: srv, Name: srv, CreatedAt: s.now, CertSerial: srv, CertNotAfter: s.now}); err != nil {
				return err
			}
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_1", Summary: "Stand", Actor: "dockwell", State: store.ChangeApplied, CreatedAt: s.now, Plan: []byte("{}")}); err != nil {
			return err
		}
		for _, r := range []struct {
			kind, name string
			spec       proto.Message
		}{{"service", "shop", svc}, {"route", "www", route}} {
			b, err := resource.Encode(r.spec)
			if err != nil {
				return err
			}
			rev, err := tx.AddRevision(ctx, store.NewRevision{Kind: r.kind, Scope: "env_a", Name: r.name, ID: r.kind + "_1", Spec: b, Change: "chg_1", At: s.now})
			if err != nil {
				return err
			}
			if err := tx.PlaceRevision(ctx, rev.ID, rev.Revision, []string{"srv_1", "srv_2"}, s.now); err != nil {
				return err
			}
		}
		for i, srv := range []string{"srv_1", "srv_2"} {
			if err := tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
				ID: "cf-" + string(rune('1'+i)), Provider: "cf", ProviderKind: "cloudflare", ZoneID: "zone-1", Zone: "example.com", Name: domainName,
				Type: "A", Content: "192.0.2." + string(rune('1'+i)), TTL: 60, RouteID: "route_1", ChangeID: "chg_1", State: store.CloudflarePublished,
				CreatedAt: s.now, Fleet: true, ServerID: srv,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.routeID, s.svcID = "route_1", "service_1"
	s.addresses = map[string][]netip.Addr{"srv_1": {netip.MustParseAddr("192.0.2.1")}, "srv_2": {netip.MustParseAddr("192.0.2.2")}}
	s.records = &fleetingress.Records{
		DB: db,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{ID: "route_1", Environment: "env_a", Name: "www", Domain: domainName}}, nil
		},
		Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			return s.healthy[server], true
		},
		Addresses: func() map[string][]netip.Addr { return s.addresses },
		Now:       func() time.Time { return s.now },
	}
	// Each server reaches its own replica, and the other's over the private network.
	for _, at := range []string{"srv_1", "srv_2"} {
		other := "srv_2"
		if at == "srv_2" {
			other = "srv_1"
		}
		s.statuses[at] = &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{
			{Environment: "env_a", Name: "www", Address: "10.0.0.1:8080", Healthy: true, FleetAddressReady: true},
			{Environment: "env_a", Name: "www", Address: "10.1.0.1:8080", ServerId: other, Healthy: true, FleetAddressReady: true},
		}}
	}
	s.guard = &Guard{
		DB: db, Decoder: specs{}, Records: s.records, DNS: s.dns, Now: func() time.Time { return s.now },
		Status: func(_ context.Context, server string) (*agentv1.FleetStatusResult, time.Time, error) {
			return s.statuses[server], s.now, nil
		},
		Names: func() map[string]string { return map[string]string{"srv_1": "web-1", "srv_2": "web-2"} },
	}
	return s
}

// look has the record keeper look twice, as it does every 5 s.
func (s *stand) look(t *testing.T) {
	t.Helper()
	for range 2 {
		s.records.Routes = func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{ID: "route_1", Environment: "env_a", Name: "www", Domain: domainName, Ingress: []string{"srv_1", "srv_2"}}}, nil
		}
		if err := s.records.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.now = s.now.Add(fleetingress.RecordsEvery)
	}
}

func (s *stand) route(t *testing.T) *resourcev1.Route {
	t.Helper()
	if s.spec != nil {
		return proto.CloneOf(s.spec)
	}
	return &resourcev1.Route{Domain: domainName, Service: "shop", Port: 8080, Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{Provider: "cf"}}
}

// takeOff is the edit that takes server off the route.
func (s *stand) takeOff(t *testing.T, server string) revision.FleetEdit {
	left := slices.DeleteFunc([]string{"srv_1", "srv_2"}, func(x string) bool { return x == server })
	return revision.FleetEdit{Ref: resource.Ref{Kind: "route", Scope: "env_a", Name: "www"}, ID: s.routeID, Before: s.route(t), After: s.route(t), Placed: []string{"srv_1", "srv_2"}, Servers: left}
}

// moveService is the edit that takes shop's replica off server, as a drain does.
func (s *stand) moveService(server string) revision.FleetEdit {
	left := slices.DeleteFunc([]string{"srv_1", "srv_2"}, func(x string) bool { return x == server })
	svc := &resourcev1.Service{}
	return revision.FleetEdit{Ref: resource.Ref{Kind: "service", Scope: "env_a", Name: "shop"}, ID: s.svcID, Before: svc, After: svc, Placed: []string{"srv_1", "srv_2"}, Servers: left}
}

// commit runs the edits through the guard as a commit does: under its leases,
// judged in a transaction of the store's, and returns what it judged.
func (s *stand) commit(t *testing.T, edits ...revision.FleetEdit) (*revision.FleetOutage, error) {
	t.Helper()
	var got *revision.FleetOutage
	err := s.guard.Hold(t.Context(), edits, func(ctx context.Context, judge func(context.Context, *store.Tx) (*revision.FleetOutage, error)) error {
		return s.db.Update(ctx, func(tx *store.Tx) (err error) {
			got, err = judge(ctx, tx)
			return err
		})
	})
	return got, err
}

func gapOf(o *revision.FleetOutage, family int) *revision.FleetGap {
	if o == nil {
		return nil
	}
	for i := range o.Gaps {
		if o.Gaps[i].Family == family {
			return &o.Gaps[i]
		}
	}
	return nil
}

func TestTakingOffOneOfTwoProvenServersPasses(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2")})
		if err != nil {
			t.Fatal(err)
		}
		if o.Refused() {
			t.Fatalf("refused with web-1 proven: %+v", o.Gaps)
		}
		if len(o.Leaving) != 1 || o.Leaving[0].Server != "srv_2" || o.Leaving[0].TTL != 60 {
			t.Errorf("leaving record with its live TTL: %+v", o.Leaving)
		}
	})
}

// A drain that takes the only server with a working upstream refuses: web-1's
// own replica is down, so all web-1 reaches is web-2's, which the drain moves.
func TestDrainingTheOnlyServerWithAWorkingUpstreamIsRefused(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		s.statuses["srv_1"].Upstreams[0].Healthy = false
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2"), s.moveService("srv_2")})
		if err != nil {
			t.Fatal(err)
		}
		g := gapOf(o, 4)
		if g == nil || g.Reason != "no_upstream" {
			t.Fatalf("draining web-2 left web-1 reaching nothing, and passed: %+v", o)
		}
		if !strings.Contains(g.Message, "web-1 reaches no ready replica of shop that this change keeps") {
			t.Errorf("message: %s", g.Message)
		}
	})
}

// A service-only change that removes the only working replica refuses, though
// both of web-1's looks passed through it and web-1's own replica is placed:
// it's unhealthy.
func TestRemovingTheOnlyWorkingReplicaWhileTheOtherIsUnhealthyIsRefused(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		for _, at := range []string{"srv_1", "srv_2"} {
			for _, u := range s.statuses[at].Upstreams {
				// srv_1's replica is unhealthy everywhere.
				if u.GetServerId() == "srv_1" || u.GetServerId() == "" && at == "srv_1" {
					u.Healthy = false
				}
			}
		}
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.moveService("srv_2")})
		if err != nil {
			t.Fatal(err)
		}
		if !o.Refused() {
			t.Fatal("removing the only working replica passed, as the looks went through it")
		}
		// With srv_1's replica healthy again, the same change passes.
		s.statuses["srv_1"].Upstreams[0].Healthy = true
		s.statuses["srv_2"].Upstreams[1].Healthy = true
		if o, err = s.guard.Outage(t.Context(), []revision.FleetEdit{s.moveService("srv_2")}); err != nil || o.Refused() {
			t.Fatalf("refused with web-1's own replica healthy: %v %+v", err, o)
		}
	})
}

// A family whose state is uncertain stays protected: an AAAA receipt that drift
// marked unreadable keeps IPv6 protected, though no AAAA reads live and no server
// can be proven over it.
func TestAnUncertainFamilyStaysProtected(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
				ID: "cf-6", Provider: "cf", ProviderKind: "cloudflare", ZoneID: "zone-1", Zone: "example.com", Name: domainName,
				Type: "AAAA", Content: "2001:db8::2", TTL: 60, RouteID: s.routeID, ChangeID: "chg_1", State: store.CloudflareUnreadable,
				CreatedAt: s.now, Fleet: true, ServerID: "srv_2",
			})
		}); err != nil {
			t.Fatal(err)
		}
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2")})
		if err != nil {
			t.Fatal(err)
		}
		g := gapOf(o, 6)
		if g == nil || g.Reason != "uncertain" {
			t.Fatalf("an unreadable AAAA left IPv6 out of what the guard protects: %+v", o)
		}
		// A read that fails keeps both families protected too.
		s.dns.failing = true
		if o, err = s.guard.Outage(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2")}); err != nil || gapOf(o, 4) == nil {
			t.Fatalf("a failed read proved IPv4: %v %+v", err, o)
		}
	})
}

// An IPv4 look never proves IPv6, through the guard: with the control server
// without IPv6, a domain that serves IPv6 refuses taking a server off.
func TestTheGuardNeverTakesIPv4LooksForIPv6(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.records.IPv6 = func() bool { return false }
		addresses := map[string][]netip.Addr{
			"srv_1": {netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")},
			"srv_2": {netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::2")},
		}
		s.records.Addresses = func() map[string][]netip.Addr { return addresses }
		s.dns.records = append(s.dns.records, LiveRecord{ID: "cf-6", Type: "AAAA", Content: "2001:db8::1", TTL: 60})
		s.look(t)
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2")})
		if err != nil {
			t.Fatal(err)
		}
		if g := gapOf(o, 6); g == nil || g.Reason != "ipv6_unchecked" {
			t.Fatalf("IPv6 passed on IPv4 looks: %+v", o)
		}
		if gapOf(o, 4) != nil {
			t.Errorf("IPv4 refused: %+v", o.Gaps)
		}
	})
}

// At commit, DNS is read under the leases, a proven server's record must be live
// by its identity, and a fence that lost its lease refuses.
func TestTheLiveReadAtCommitIsUnderTheLease(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		s.dns.unleased = 0
		got, err := s.commit(t, s.takeOff(t, "srv_2"))
		if err != nil {
			t.Fatal(err)
		}
		if s.dns.unleased != 0 {
			t.Errorf("%d reads at commit came outside the lease", s.dns.unleased)
		}
		if got.Refused() {
			t.Fatalf("refused: %+v", got.Gaps)
		}
		// web-1's record deleted at the provider, though its receipt says published.
		s.dns.records = s.dns.records[1:]
		got, _ = s.commit(t, s.takeOff(t, "srv_2"))
		if g := gapOf(got, 4); g == nil || g.Reason != "record_not_live" {
			t.Fatalf("a receipt alone proved web-1: %+v", got)
		}
		// Its TTL changed at the provider: still the record the receipt is, as a
		// record's identity has no TTL in it.
		s.dns.records = []LiveRecord{{ID: "cf-1", Type: "A", Content: "192.0.2.1", TTL: 300}, {ID: "cf-2", Type: "A", Content: "192.0.2.2", TTL: 60}}
		got, _ = s.commit(t, s.takeOff(t, "srv_2"))
		if got.Refused() {
			t.Fatalf("a record whose TTL changed no longer proved web-1: %+v", got.Gaps)
		}
		// A lease lost before the commit's transaction: the fence refuses.
		s.dns.records = []LiveRecord{{ID: "cf-1", Type: "A", Content: "192.0.2.1", TTL: 60}, {ID: "cf-2", Type: "A", Content: "192.0.2.2", TTL: 60}}
		s.dns.lost = true
		_, err = s.commit(t, s.takeOff(t, "srv_2"))
		if !errors.Is(err, store.ErrDNSLease) {
			t.Errorf("a lost lease committed: %v", err)
		}
	})
}

// Evidence older than ProvenFor proves nothing, as the guard reads it.
func TestStaleEvidenceProvesNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		s.now = s.now.Add(fleetingress.ProvenFor)
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2")})
		if err != nil {
			t.Fatal(err)
		}
		if g := gapOf(o, 4); g == nil || g.Reason != "not_shown" {
			t.Fatalf("looks older than 15 s proved web-1: %+v", o)
		}
	})
}

// A change that shrinks nothing, as adding a server, isn't read.
func TestAChangeThatShrinksNothingIsNotRead(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		ed := s.takeOff(t, "")
		ed.Servers = []string{"srv_1", "srv_2", "srv_3"}
		s.dns.failing = true
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{ed})
		if err != nil || !o.Empty() {
			t.Fatalf("a join was read: %v %+v", err, o)
		}
	})
}

// A move's Start publishes at its destination beside its source, so it takes
// nothing away and isn't read; its Finish, which leaves the source, is.
func TestAMovesStartIsntReadAndItsFinishIs(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.dns.failing = true
		start := s.takeOff(t, "")
		start.Servers = []string{"srv_1", "srv_2"}
		moving := s.route(t)
		moving.Publish.Move = &resourcev1.RouteDnsMove{Provider: "hz"}
		start.After = moving
		if o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{start}); err != nil || !o.Empty() {
			t.Fatalf("a move's Start was read: %v %+v", err, o)
		}
		finish := start
		finish.Before = moving
		done := s.route(t)
		done.Publish.Provider = "hz"
		finish.After = done
		if o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{finish}); err != nil || !o.Refused() {
			t.Fatalf("a move's Finish, with nothing readable, passed: %v %+v", err, o)
		}
	})
}
