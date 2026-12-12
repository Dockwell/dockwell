// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

type countingDelegation struct {
	inner       dnsproviders.DelegationReader
	calls       atomic.Int64
	onDelegRead func()
}

func (c *countingDelegation) Delegation(ctx context.Context, zone string) (dnsproviders.DelegationResult, error) {
	c.calls.Add(1)
	if c.onDelegRead != nil {
		c.onDelegRead()
	}
	return c.inner.Delegation(ctx, zone)
}

func (c *countingDelegation) AuthoritativeLookup(ctx context.Context, ns, name, rrType string) (dnsproviders.AuthoritativeAnswer, error) {
	return c.inner.AuthoritativeLookup(ctx, ns, name, rrType)
}

func (c *countingDelegation) ZoneNSAndSOATTL(ctx context.Context, nameservers []string, zone string) (uint32, error) {
	return c.inner.ZoneNSAndSOATTL(ctx, nameservers, zone)
}

func (c *countingDelegation) ZoneDNSKEY(ctx context.Context, nameservers []string, zone string) (bool, error) {
	return c.inner.ZoneDNSKEY(ctx, nameservers, zone)
}

// D20: Interactive delegation reads cache unavailable/split results for 15 s
// when fresh=false so filtered networks don't stall every form check, while
// fresh=true always reads live.
func TestMoveInteractiveDelegationCachesUnavailableForFifteenSeconds(t *testing.T) {
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "srv-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	del := dnsproviders.NewFakeDelegationReader()
	del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone: "example.com", State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNoReply,
	})
	counter := &countingDelegation{inner: del}
	s.pub.Delegation = counter

	if prov, ok := s.pub.ResolveProviderByDelegation(t.Context(), "prj_1", "app.example.com", false); ok || prov != "" {
		t.Fatalf("first unavailable lookup = (%q, %v), want empty/false", prov, ok)
	}
	if got := counter.calls.Load(); got != 1 {
		t.Fatalf("after first lookup: delegation calls = %d, want 1", got)
	}
	// Second non-fresh lookup within 15 s hits the cache (zero extra DNS work).
	s.now = s.now.Add(5 * time.Second)
	if prov, ok := s.pub.ResolveProviderByDelegation(t.Context(), "prj_1", "app.example.com", false); ok || prov != "" {
		t.Fatalf("cached unavailable lookup = (%q, %v), want empty/false", prov, ok)
	}
	if got := counter.calls.Load(); got != 1 {
		t.Fatalf("D20: second non-fresh unavailable lookup made %d DNS calls, want 1 (cached)", got)
	}
	// Fresh lookup bypasses the cache.
	if prov, ok := s.pub.ResolveProviderByDelegation(t.Context(), "prj_1", "app.example.com", true); ok || prov != "" {
		t.Fatalf("fresh unavailable lookup = (%q, %v), want empty/false", prov, ok)
	}
	if got := counter.calls.Load(); got != 2 {
		t.Fatalf("fresh lookup calls = %d, want 2", got)
	}
	// After 16 s the negative cache expires and picks up a newly agreed delegation.
	del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone: "example.com", State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers,
	})
	s.now = s.now.Add(16 * time.Second)
	if prov, ok := s.pub.ResolveProviderByDelegation(t.Context(), "prj_1", "app.example.com", false); !ok || prov != "hetzner" {
		t.Fatalf("post-expiry lookup = (%q, %v), want (hetzner, true)", prov, ok)
	}
}

// D14 & D16: WatchMoves sleeps idle with zero DNS work when no moves are
// active, wakes when Committed records a new move (without Committed itself
// running any live DNS calls synchronously), and returns to idle once the move
// ends.
func TestMoveWatchMovesStaysIdleWithNoActiveMoves(t *testing.T) {
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "srv-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	const domain = "watch.example.com"
	const routeID = "rte_watch"
	del := dnsproviders.NewFakeDelegationReader()
	del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone: "example.com", State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers,
	})
	probed := make(chan struct{}, 4)
	counter := &countingDelegation{
		inner: del,
		onDelegRead: func() {
			select {
			case probed <- struct{}{}:
			default:
			}
		},
	}
	s.pub.Delegation = counter

	activeRoute := &resourcev1.Route{
		Domain: domain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
		Publish: &resourcev1.RoutePublish{
			Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
			Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	finishedRoute := &resourcev1.Route{
		Domain: domain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
		Publish: &resourcev1.RoutePublish{
			Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
		},
	}
	var current atomic.Pointer[resourcev1.Route]
	s.pub.Routes = func(context.Context, *store.Tx) (map[string]*resourcev1.Route, error) {
		if r := current.Load(); r != nil {
			return map[string]*resourcev1.Route{routeID: r}, nil
		}
		return map[string]*resourcev1.Route{}, nil
	}

	// D16: Committed itself runs zero DNS probes synchronously when WatchMoves is
	// not started yet.
	current.Store(activeRoute)
	s.pub.Committed(t.Context(), "chg_start", []revision.PublishRoute{{
		ID: routeID, Before: finishedRoute, After: activeRoute,
	}})
	if got := counter.calls.Load(); got != 0 {
		t.Fatalf("D16: Committed ran %d live DNS calls synchronously, want 0", got)
	}

	// Clear the row so WatchMoves starts completely idle (D14).
	if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.DeleteDNSProviderMove(t.Context(), domain)
	}); err != nil {
		t.Fatal(err)
	}
	current.Store(nil)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.pub.WatchMoves(ctx, nil)
	}()

	time.Sleep(50 * time.Millisecond)
	if got := counter.calls.Load(); got != 0 {
		t.Fatalf("D14: idle WatchMoves made %d DNS calls, want 0", got)
	}

	// Recording a move via Committed wakes WatchMoves and triggers a probe.
	current.Store(activeRoute)
	s.pub.Committed(t.Context(), "chg_start_2", []revision.PublishRoute{{
		ID: routeID, Before: finishedRoute, After: activeRoute,
	}})
	select {
	case <-probed:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchMoves did not probe after Committed woke it")
	}

	// Ending the move via Committed marks it finished and returns WatchMoves to idle.
	current.Store(finishedRoute)
	s.pub.Committed(t.Context(), "chg_finish", []revision.PublishRoute{{
		ID: routeID, Before: activeRoute, After: finishedRoute,
	}})
	var phase string
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		row, err := tx.DNSProviderMoveOf(t.Context(), domain)
		if err != nil {
			return err
		}
		phase = row.Phase
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if phase != store.DNSMoveFinished {
		t.Fatalf("phase after finish Committed = %q, want %q", phase, store.DNSMoveFinished)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchMoves did not stop after ctx cancel")
	}
}
