// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The fleet guard counts a server as shown to serve a domain only on its last two
// looks of that family, both within ProvenFor (ADR 0147). The later look alone
// being recent isn't enough.
func TestBothLooksMustFallWithinProvenFor(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		a := netip.MustParseAddr("192.0.2.1")
		paths := []string{""}
		s.look(t, 1)
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, a, paths); ok {
			t.Fatal("one look proved a server")
		}
		s.look(t, 1)
		// Looks at t and t+5 s; now is t+10 s.
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, a, paths); !ok {
			t.Fatal("two healthy looks in a row within 15 s proved nothing")
		}
		// t+16 s: the later look is 11 s old, the earlier 16 s.
		s.now = s.now.Add(6 * time.Second)
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, a, paths); ok {
			t.Error("a proof stood on a look older than ProvenFor, as only the later one was checked")
		}
	})
}

// Evidence is bound to what was looked at: an unknown look, another address or
// another set of paths starts it over.
func TestEvidenceResetsOnUnknownLooksAndChangedInputs(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		a := netip.MustParseAddr("192.0.2.1")
		paths := []string{""}
		s.look(t, 2)
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, a, paths); !ok {
			t.Fatal("not proven after two looks")
		}
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, netip.MustParseAddr("192.0.2.9"), paths); ok {
			t.Error("evidence of one address proved another")
		}
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, a, []string{"", "/api"}); ok {
			t.Error("evidence of one set of paths proved another")
		}
		unknown := s.records.Healthy
		s.records.Healthy = func(context.Context, string, string, []string, Family) (bool, bool) { return false, false }
		s.look(t, 1)
		s.records.Healthy = unknown
		s.look(t, 1)
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, a, paths); ok {
			t.Error("an unknown look didn't reset the evidence: one healthy look since proved the server")
		}
		// The keeper's own standing stays known through the unknown look.
		if healthy, known := s.records.FamilyStanding("srv_1", "app.example.com", IPv4); !healthy || !known {
			t.Errorf("the keeper's standing changed with the guard's evidence: %v %v", healthy, known)
		}
	})
}

// Where the control server has no IPv6, no server's IPv6 is looked at: an IPv4 look
// never proves IPv6, though the keeper's AAAA standing is borrowed from it.
func TestAnIPv4LookNeverProvesIPv6(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		v6 := netip.MustParseAddr("2001:db8::1")
		s.addresses["srv_1"] = append(s.addresses["srv_1"], v6)
		s.records.IPv6 = func() bool { return false }
		s.look(t, 2)
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv4, netip.MustParseAddr("192.0.2.1"), []string{""}); !ok {
			t.Fatal("IPv4 not proven")
		}
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv6, v6, []string{""}); ok {
			t.Error("an IPv4 look proved IPv6")
		}
		if healthy, known := s.records.FamilyStanding("srv_1", "app.example.com", IPv6); !healthy || !known {
			t.Errorf("the keeper's borrowed AAAA standing changed: %v %v", healthy, known)
		}
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv6); ok {
			t.Error("Traffic path shows IPv6 proven from IPv4 looks")
		}
		// With IPv6 reachable, its own looks prove it.
		s.records.IPv6 = func() bool { return true }
		s.look(t, 2)
		if _, ok := s.records.Proven("srv_1", "app.example.com", IPv6, v6, []string{""}); !ok {
			t.Error("two IPv6 looks didn't prove IPv6")
		}
	})
}

// A sibling counts as live for a failing server's withdrawal only once looks show
// it serving: one never looked at keeps the failing server's record (ADR 0147).
func TestAnUnknownSiblingKeepsAFailingServersRecord(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.routes = []Route{{ID: "rte_2", Environment: "env_a", Name: "api", Domain: "api.example.com", Ingress: []string{"srv_1", "srv_2"}}}
		s.put(t, "rte_2", "api.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflarePublished)
		healthy := s.records.Healthy
		s.records.Healthy = func(ctx context.Context, server, domain string, paths []string, f Family) (bool, bool) {
			if server == "srv_2" {
				return false, false
			}
			return healthy(ctx, server, domain, paths, f)
		}
		s.look(t, goodLooks)
		s.set("srv_1", false)
		s.look(t, badLooks+1)
		if got := s.states(t, "rte_2")["192.0.2.1"]; got != store.CloudflarePublished {
			t.Errorf("a failing server's record was taken out with only a sibling nobody had looked at left: %s", got)
		}
	})
}

// Where the control server has no IPv6, the keeper's failover keeps counting a
// sibling's borrowed AAAA standing as main does, by the lead's decision: a failing
// server's AAAA still comes out (ADR 0147, amended).
func TestABorrowedIPv6StandingStillCountsForFailover(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.routes = []Route{{ID: "rte_2", Environment: "env_a", Name: "api", Domain: "api.example.com", Ingress: []string{"srv_1", "srv_2"}}}
		s.addresses["srv_1"] = append(s.addresses["srv_1"], netip.MustParseAddr("2001:db8::1"))
		s.addresses["srv_2"] = append(s.addresses["srv_2"], netip.MustParseAddr("2001:db8::2"))
		s.records.IPv6 = func() bool { return false }
		s.put(t, "rte_2", "api.example.com", "AAAA", map[string]string{"srv_1": "2001:db8::1", "srv_2": "2001:db8::2"}, store.CloudflarePublished)
		s.look(t, goodLooks)
		s.set("srv_1", false)
		s.look(t, badLooks+1)
		if got := s.states(t, "rte_2")["2001:db8::1"]; got != store.CloudflareWithdrawn {
			t.Errorf("a failing server's AAAA stayed though its sibling's borrowed standing is healthy: %s", got)
		}
	})
}

// Evidence of a route that's gone goes with it, at the next look: the map stays
// bounded by what's looked at (ADR 0147).
func TestEvidenceOfARouteThatsGoneIsLetGo(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.look(t, 2)
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv4); !ok {
			t.Fatal("not shown after two looks")
		}
		s.routes = nil
		s.look(t, 1)
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv4); ok {
			t.Error("evidence outlived its route")
		}
		if got := s.records.Proofs("app.example.com"); len(got) != 0 {
			t.Errorf("evidence kept for a route that's gone: %+v", got)
		}
	})
}

// Each probe's evidence is stamped when that probe finished, not when the
// slowest of its look did: srv_3 finishes first, then srv_1 ten seconds later,
// and their evidence says so.
func TestEachProbeIsStampedWhenItFinished(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		healthy := s.records.Healthy
		// srv_3 finishes first and is stamped; only then does srv_1's probe take
		// 10 s more; srv_2 waits for both, so srv_3's stamp is the only one
		// between them, whatever the scheduler does.
		var finished3 atomic.Bool
		var once sync.Once
		stamped, last := make(chan struct{}), make(chan struct{})
		s.records.Healthy = func(ctx context.Context, server, domain string, paths []string, f Family) (bool, bool) {
			h, k := healthy(ctx, server, domain, paths, f)
			switch server {
			case "srv_3":
				s.mu.Lock()
				s.now = s.now.Add(10 * time.Second)
				s.mu.Unlock()
				finished3.Store(true)
			case "srv_1":
				// Bounded, so stamping at the end of the look fails rather than hangs.
				select {
				case <-stamped:
				case <-time.After(2 * time.Second):
				}
				s.mu.Lock()
				s.now = s.now.Add(10 * time.Second)
				s.mu.Unlock()
				close(last)
			case "srv_2":
				<-last
			}
			return h, k
		}
		s.records.Now = func() time.Time {
			s.mu.Lock()
			now := s.now
			s.mu.Unlock()
			if finished3.Load() {
				once.Do(func() { close(stamped) })
			}
			return now
		}
		if err := s.records.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
		at := map[string]time.Time{}
		for _, p := range s.records.Proofs("app.example.com") {
			at[p.Server] = p.At[0]
		}
		if !at["srv_3"].Before(at["srv_1"]) {
			t.Errorf("srv_3 finished first but isn't stamped first: %v", at)
		}
	})
}

// Where another server's look over IPv6 proves a server's IPv6, its AAAA stays
// when its IPv4 fails: borrowed evidence never outweighs proof of the family
// itself (ADR 0147 section 5). Without that look, it comes out as main has it.
func TestAnAAAAProvenOverIPv6StaysWhenItsIPv4Fails(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, peer := range []bool{true, false} {
			s := newRecordStand(t, b)
			route := "rte_6"
			if !peer {
				route = "rte_7"
			}
			s.routes = []Route{{ID: route, Environment: "env_a", Name: "api", Domain: "api.example.com", Ingress: []string{"srv_1", "srv_2"}}}
			s.addresses["srv_1"] = append(s.addresses["srv_1"], netip.MustParseAddr("2001:db8::1"))
			s.addresses["srv_2"] = append(s.addresses["srv_2"], netip.MustParseAddr("2001:db8::2"))
			s.records.IPv6 = func() bool { return false }
			s.put(t, route, "api.example.com", "AAAA", map[string]string{"srv_1": "2001:db8::1", "srv_2": "2001:db8::2"}, store.CloudflarePublished)
			s.look(t, goodLooks)
			s.set("srv_1", false)
			for range badLooks + 1 {
				if peer {
					// The fleet guard asked srv_2 to look at srv_1 over IPv6, twice.
					for range 2 {
						s.records.PeerLook("srv_1", "api.example.com", netip.MustParseAddr("2001:db8::1"), nil, true, s.now)
					}
				}
				s.look(t, 1)
			}
			got := s.states(t, route)["2001:db8::1"]
			if peer && got != store.CloudflarePublished {
				t.Errorf("an AAAA another server showed serving over IPv6 came out as its IPv4 failed: %s", got)
			}
			if !peer && got != store.CloudflareWithdrawn {
				t.Errorf("with no look over IPv6, a failing server's AAAA stayed: %s", got)
			}
		}
	})
}

// Another server's look stands for IPv6 only where the control server can't
// reach it, only once two in a row are within ProvenFor, and never for IPv4; a
// failed one starts it over, and an old one goes (ADR 0147).
func TestAPeerLookIsEvidenceOfIPv6Only(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.addresses["srv_1"] = append(s.addresses["srv_1"], netip.MustParseAddr("2001:db8::1"))
		s.records.IPv6 = func() bool { return false }
		s.routes = []Route{{ID: "rte_1", Environment: "env_a", Name: "www", Domain: "app.example.com", Ingress: []string{"srv_1"}}}
		s.look(t, 1)
		a := netip.MustParseAddr("2001:db8::1")
		s.records.PeerLook("srv_1", "app.example.com", a, nil, true, s.now)
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv6); ok {
			t.Fatal("one look proved IPv6")
		}
		s.records.PeerLook("srv_1", "app.example.com", a, nil, true, s.now)
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv6); !ok {
			t.Fatal("two looks in a row from another server didn't prove IPv6")
		}
		if got := s.records.Proofs("app.example.com"); !slices.ContainsFunc(got, func(p LookProof) bool { return p.Family == IPv6 && p.Address == a }) {
			t.Errorf("the guard isn't given the IPv6 evidence: %+v", got)
		}
		s.records.PeerLook("srv_1", "app.example.com", a, nil, false, s.now)
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv6); ok {
			t.Error("a failed look left the proof standing")
		}
		s.records.PeerLook("srv_1", "app.example.com", netip.MustParseAddr("192.0.2.1"), nil, true, s.now)
		s.records.PeerLook("srv_1", "app.example.com", netip.MustParseAddr("192.0.2.1"), nil, true, s.now)
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv6); ok {
			t.Error("a look at an IPv4 address proved IPv6")
		}
		for range 2 {
			s.records.PeerLook("srv_1", "app.example.com", a, nil, true, s.now)
		}
		s.look(t, 4)
		if _, ok := s.records.ShownAt("srv_1", "app.example.com", IPv6); ok {
			t.Error("a look older than ProvenFor still proved IPv6")
		}
	})
}
