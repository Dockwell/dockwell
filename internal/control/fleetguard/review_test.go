// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The first review of slice 1 found the guard accepting changes it couldn't
// prove (ADR 0147). Each case is its reproduction: a change taking web-2 off
// app.example.com, where web-1 lacks one key the decision needs. Each must refuse
// the family it can't prove.

// pendingReaddress is a record keeper whose provider hasn't moved a record to
// its server's new address yet.
type pendingReaddress struct{ fleetingress.Recorder }

func (pendingReaddress) Readdress(context.Context, string, string) error {
	return errors.New("pending provider update")
}

// noZone can't find the zone a provider publishes the domain at.
type noZone struct{ *fakeDNS }

func (noZone) ScopeOf(context.Context, string, string) (DNSScope, error) {
	return DNSScope{}, errors.New("zone unavailable")
}

func TestEveryKeyMustMatchExactly(t *testing.T) {
	for _, tc := range []string{"OnlyLeavingServerHasAAAA", "AddressChanged", "ScopeFailed", "UpstreamNotReady", "ExpiredAtCommit", "ChangedPath", "ManualRelease", "ProxiedChange", "WriteUnsettled", "LookedAtOldAddress"} {
		t.Run(tc, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				s := newStand(t, b)
				s.records.Recorder = pendingReaddress{}
				ed := s.takeOff(t, "srv_2")
				family := 4
				addrs := s.records.Addresses()
				switch tc {
				case "OnlyLeavingServerHasAAAA":
					// web-1 has an IPv6 address, but only web-2 has an AAAA record: an A
					// record never stands for it.
					addrs["srv_1"] = append(addrs["srv_1"], netip.MustParseAddr("2001:db8::1"))
					addrs["srv_2"] = append(addrs["srv_2"], netip.MustParseAddr("2001:db8::2"))
					s.dns.records = append(s.dns.records, LiveRecord{ID: "cf-6", Type: "AAAA", Content: "2001:db8::2", TTL: 60})
					if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
						return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
							ID: "cf-6", Provider: "cf", ProviderKind: "cloudflare", ZoneID: "zone-1", Zone: "example.com", Name: domainName, Type: "AAAA",
							Content: "2001:db8::2", TTL: 60, RouteID: s.routeID, ChangeID: "chg_1", State: store.CloudflarePublished, CreatedAt: s.now, Fleet: true, ServerID: "srv_2",
						})
					}); err != nil {
						t.Fatal(err)
					}
					family = 6
				case "AddressChanged":
					// web-1's looks went to its new address; its record holds the old one.
					addrs["srv_1"] = []netip.Addr{netip.MustParseAddr("192.0.2.99")}
				case "ScopeFailed":
					s.guard.DNS = noZone{s.dns}
					s.dns.failing = true
				case "UpstreamNotReady":
					s.statuses["srv_1"].Upstreams = s.statuses["srv_1"].Upstreams[:1]
					s.statuses["srv_1"].Upstreams[0].FleetAddressReady = false
				case "ExpiredAtCommit":
					// Reading the ingresses' status takes long enough that the first look
					// is 17 s old when the commit judges it.
					s.guard.Status = func(_ context.Context, server string) (*agentv1.FleetStatusResult, time.Time, error) {
						s.now = s.now.Add(7 * time.Second)
						return s.statuses[server], s.now, nil
					}
				case "ChangedPath":
					ed.After.(*resourcev1.Route).Path = "/other"
				case "ManualRelease":
					ed.After.(*resourcev1.Route).Publish = &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true}
				case "ProxiedChange":
					ed.After.(*resourcev1.Route).Publish.Way = resourcev1.RouteWay_ROUTE_WAY_PROXY
				case "WriteUnsettled":
					if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
						return tx.PutDNSWriteIntent(t.Context(), store.DNSWriteIntent{RouteID: s.routeID, ChangeID: "chg_1", Operation: "create", IdentityJSON: "{}"})
					}); err != nil {
						t.Fatal(err)
					}
				}
				s.look(t)
				if tc == "LookedAtOldAddress" {
					// web-1's address and its record both move on after its looks: they
					// were of the old one.
					addrs["srv_1"] = []netip.Addr{netip.MustParseAddr("192.0.2.77")}
					s.dns.records[0].Content = "192.0.2.77"
					if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
						return tx.ReaddressCloudflareRecord(t.Context(), "cf-1", "cf-1", "192.0.2.77")
					}); err != nil {
						t.Fatal(err)
					}
				}
				got, err := s.commit(t, ed)
				if err != nil {
					t.Fatal(err)
				}
				if gapOf(got, family) == nil {
					t.Errorf("accepted IPv%d without proof: %+v", family, got)
				}
			})
		})
	}
}

// Both families refuse once the zone and the records can't be read, though
// only a service moves.
func TestABlindDualStackDomainRefusesBoth(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		addrs := s.records.Addresses()
		addrs["srv_1"] = append(addrs["srv_1"], netip.MustParseAddr("2001:db8::1"))
		s.guard.DNS = noZone{s.dns}
		s.dns.failing = true
		s.look(t)
		got, err := s.commit(t, s.moveService("srv_2"))
		if err != nil {
			t.Fatal(err)
		}
		if gapOf(got, 4) == nil || gapOf(got, 6) == nil {
			t.Errorf("a family passed after its zone and records couldn't be read: %+v", got)
		}
	})
}

// Stopping every replica of the route's service, though it stays placed,
// shrinks what serves: no upstream is kept.
func TestStoppingTheServiceIsGuarded(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		stop := s.moveService("")
		stop.After = &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{DesiredRunState: resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED}}}
		stop.Servers = stop.Placed
		got, err := s.commit(t, stop)
		if err != nil {
			t.Fatal(err)
		}
		if g := gapOf(got, 4); g == nil || g.Reason != "no_upstream" {
			t.Errorf("stopping every replica passed: %+v", got)
		}
	})
}

// A Hetzner entry's family is proven only by a surviving target eligible for
// it, never by another ingress (ADR 0125).
func TestAnEntrysFamilyNeedsAnEligibleTarget(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		entry := Entry{IPv4: true, Known: true, Eligible: []string{"srv_2"}}
		s.guard.Entry = func(context.Context, string) (Entry, bool, error) { return entry, true, nil }
		got, err := s.commit(t, s.takeOff(t, "srv_2"))
		if err != nil {
			t.Fatal(err)
		}
		if g := gapOf(got, 4); g == nil || g.Reason != "no_target" {
			t.Fatalf("web-1, outside the entry's pool, proved its family: %+v", got)
		}
		entry.Eligible = []string{"srv_1", "srv_2"}
		if got, err = s.commit(t, s.takeOff(t, "srv_2")); err != nil || got.Refused() {
			t.Fatalf("an eligible, proven web-1 didn't prove the entry's family: %v %+v", err, got)
		}
		// A cordon of the only eligible target shrinks the entry.
		entry.Eligible = []string{"srv_1"}
		cordon := revision.FleetEdit{Ref: resource.Ref{Kind: "server.host", Scope: "srv_1", Name: "host"}, After: &resourcev1.ServerHost{Cordoned: true}, Before: &resourcev1.ServerHost{}}
		if got, err = s.commit(t, cordon); err != nil || gapOf(got, 4) == nil {
			t.Fatalf("cordoning the entry's last eligible target passed: %v %+v", err, got)
		}
		// Without an entry, a cordon isn't read.
		s.guard.Entry = nil
		if got, err = s.commit(t, cordon); err != nil || got.Refused() {
			t.Fatalf("a cordon with no entry was refused: %v %+v", err, got)
		}
	})
}
