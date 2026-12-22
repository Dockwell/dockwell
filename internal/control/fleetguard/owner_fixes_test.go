// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// realOwner has the stand read public DNS as the control plane does: through a
// shared reading and owner DNS's own check, which stores what it read.
func realOwner(s *readStand, read func(ctx context.Context, name string) fleetingress.Reading) *fleetingress.OwnerDNS {
	s.records.Decoder = specs{}
	reading := &fleetingress.PublicReading{ReadAnswer: read, Now: func() time.Time { return s.now }}
	o := &fleetingress.OwnerDNS{
		Records: s.records, Servers: func() []*v1.Server { return nil }, KeysConfirmed: revision.KeysConfirmed,
		Observe: func(ctx context.Context, domain string, fresh bool) (fleetingress.Reading, bool) {
			r, outcome := reading.Scheduled(ctx, domain, fresh)
			return r, outcome == fleetingress.Got
		},
	}
	s.guard.Owner = o.Guard
	return o
}

// A public resolver's cached sighting of web-1's old address proves nothing:
// the zone's own nameservers answer web-2's alone, so taking web-2 off leaves no
// server shown in DNS (the review's H1).
func TestACachedSightingProvesNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		r := dnsproviders.NewFakeDelegationReader()
		r.SetDelegation(domainName, dnsproviders.DelegationResult{State: dnsproviders.DelegationAgreed, Nameservers: []string{"ns1.example.com", "ns2.example.com"}})
		r.AuthFunc = func(ns, _, typ string) (dnsproviders.AuthoritativeAnswer, error) {
			auth := ns == "ns1.example.com" || ns == "ns2.example.com"
			a := dnsproviders.AuthoritativeAnswer{Authoritative: auth}
			if typ == "A" {
				ip := "192.0.2.1"
				if auth {
					ip = "192.0.2.2"
				}
				a.Addresses, a.TTLs = []string{ip}, map[string]uint32{ip: 60}
			}
			return a, nil
		}
		realOwner(s, func(ctx context.Context, name string) fleetingress.Reading {
			a := dnsproviders.ReadOwnerAnswer(ctx, r, name)
			if !a.Conclusive || a.Seen["192.0.2.1"] == 0 || a.Authoritative["192.0.2.1"] {
				t.Fatalf("the stand's reading isn't a conclusive one with a cached sighting: %+v", a)
			}
			return fleetingress.Reading{Addresses: a.Seen, Conclusive: a.Conclusive, Authoritative: a.Authoritative}
		})
		got, err := s.commit(t, s.takeOff(t, "srv_2"))
		if err != nil {
			t.Fatal(err)
		}
		if g := gapOf(got, 4); g == nil || g.Reason != "not_seen" {
			t.Fatalf("web-1, cached at a resolver alone, was counted in DNS: %+v", got)
		}
	})
}

// The commit judges the reading it took, and only while it's the last: a
// reading taken since, here a blind one in the same millisecond, supersedes
// it, and the change is refused (the review's H2, the re-check's medium 1).
func TestACommitDoesntJudgeASupersededReading(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		conclusive := true
		o := realOwner(s, func(context.Context, string) fleetingress.Reading {
			return fleetingress.Reading{Addresses: map[string]uint32{"192.0.2.1": 60}, Conclusive: conclusive}
		})
		err := s.guard.Hold(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2")}, func(ctx context.Context, judge func(context.Context, *store.Tx) (*revision.FleetOutage, error)) error {
			conclusive = false
			// Within the same millisecond: the generation, not the time, tells
			// the readings apart (the re-check's medium 1).
			s.now = s.now.Add(time.Microsecond)
			if latest, err := o.Guard(ctx, domainName); err != nil || latest.Stored.Blind == 0 {
				t.Fatalf("the stand's second reading isn't blind: %+v %v", latest.Stored, err)
			}
			return s.db.Update(ctx, func(tx *store.Tx) error {
				got, err := judge(ctx, tx)
				if err != nil {
					return err
				}
				if g := gapOf(got, 4); g == nil || g.Reason != "dns_unclear" || !g.Uncertain {
					t.Errorf("the commit judged a reading a blind one took the place of: %+v", got)
				}
				return nil
			})
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// A by-hand departure always has its gap, though no server reported an
// address: with nothing to go by, both families are protected (the review's H3).
func TestAByHandDepartureWithNoAddressNeedsAcceptance(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, false)
		clear(s.addresses)
		got, err := s.commit(t, s.takeOff(t, "srv_2"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []int{4, 6} {
			if g := gapOf(got, f); g == nil || g.Reason != "by_hand" {
				t.Errorf("IPv%d isn't protected with no address reported: %+v", f, got)
			}
		}
	})
}

// A server added back to a route, coming off its awaited list, serves as the
// route did: the change only adds a server, and passes (the review's medium).
func TestAServerAddedBackPasses(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.spec.Fleet.Awaiting = []string{"srv_3"}
		ctx := t.Context()
		if err := s.db.Revise(ctx, func(tx *store.RevisionTx) error {
			spec, err := resource.Encode(s.spec)
			if err != nil {
				return err
			}
			rev, err := tx.AddRevision(ctx, store.NewRevision{Kind: "route", Scope: "env_a", Name: "www", ID: s.routeID, Spec: spec, Change: "chg_1", At: s.now})
			if err != nil {
				return err
			}
			return tx.PlaceRevision(ctx, rev.ID, rev.Revision, []string{"srv_1", "srv_2"}, s.now)
		}); err != nil {
			t.Fatal(err)
		}
		s.look(t)
		ed := s.takeOff(t, "")
		ed.Servers = append(ed.Servers, "srv_3")
		ed.After.(*resourcev1.Route).Fleet.Awaiting = nil
		got, err := s.commit(t, ed)
		if err != nil || got.Refused() {
			t.Fatalf("adding a server back was refused: %v %+v", err, got)
		}
	})
}

// Uncertainty is its own state on a gap, whatever its words: a reviewed gap of
// a server not seen doesn't cover the same family's DNS becoming unclear by
// commit, so the exposure has grown (the review's medium).
func TestUncertaintyThatGrowsIsGrowth(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		s.set(s.clear("2001:db8::2"), nil)
		reviewed, err := s.commit(t, s.takeOff(t, "srv_2"))
		if err != nil || !reviewed.Refused() {
			t.Fatalf("the reviewed outage: %v %+v", err, reviewed)
		}
		s.set(store.OwnerDNS{}, nil)
		now, err := s.commit(t, s.takeOff(t, "srv_2"))
		if err != nil {
			t.Fatal(err)
		}
		if !now.GrewFrom(reviewed) {
			t.Errorf("DNS became unclear by commit, and the outage didn't grow: reviewed %+v, now %+v", reviewed, now)
		}
		if !now.GrewFrom(nil) || reviewed.GrewFrom(now) {
			t.Error("growth reads the wrong way")
		}
	})
}

// A server a change takes off is a gap while visitors may still be sent to it:
// its address in DNS as just read, or out of it for less than its TTL. Checked
// at commit, so an address that comes back refuses an automatic stop (the
// review's medium).
func TestAServerStillSentVisitorsIsAGap(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		in := s.clear("192.0.2.1", "192.0.2.2")
		cached := s.clear("192.0.2.1")
		cached.Addresses["192.0.2.2"] = store.OwnerAddress{Family: 4, ServerID: "srv_2", First: s.now.Add(-time.Hour).UnixMilli(), Absent: s.now.Add(-30 * time.Second).UnixMilli(), TTL: 60}
		gone := s.clear("192.0.2.1")
		gone.Addresses["192.0.2.2"] = store.OwnerAddress{Family: 4, ServerID: "srv_2", First: s.now.Add(-time.Hour).UnixMilli(), Absent: s.now.Add(-2 * time.Minute).UnixMilli(), TTL: 60}
		for _, c := range []struct {
			name   string
			d      store.OwnerDNS
			reason string
		}{{"in DNS", in, "still_in_dns"}, {"out of it less than its TTL ago", cached, "dns_cached"}, {"out of it for longer", gone, ""}} {
			t.Run(c.name, func(t *testing.T) {
				s.set(c.d, nil)
				got, err := s.commit(t, s.takeOff(t, "srv_2"))
				if err != nil {
					t.Fatal(err)
				}
				if c.reason == "" {
					if got.Refused() {
						t.Errorf("refused once web-2 left DNS: %+v", got)
					}
					return
				}
				g := gapOf(got, 4)
				if g == nil || g.Reason != c.reason || g.Address != "192.0.2.2" {
					t.Fatalf("visitors may still be sent to web-2, and it passed: %+v", got)
				}
			})
		}
	})
}

// leaseDNS holds the stand's Cloudflare record sets under the store's own DNS
// leases, as the publisher does.
type leaseDNS struct {
	*fakeDNS
	db *store.DB
}

func (l leaseDNS) Hold(ctx context.Context, name string, _ []DNSScope, fn func(context.Context, func(context.Context, *store.Tx) error) error) error {
	sets := []dnsproviders.RRSet{{Name: strings.ToLower(name), Type: "A"}, {Name: strings.ToLower(name), Type: "AAAA"}}
	return dnsproviders.WithLeases(ctx, l.db, "cloudflare", "zone-1", sets, func(ctx context.Context, ls *dnsproviders.Leases) error {
		return fn(ctx, ls.Fence)
	})
}

// Four domains whose owners keep their records, read slowly, in one change
// beside a domain Dockwell keeps at Cloudflare, under that domain's real lease,
// with each server's fleet status taking 20 s whatever it's asked: they're all
// read side by side under one deadline that nothing waits past, and what isn't
// read in time refuses with its words, not a lost lease or a deadline error
// (the review's medium, the re-check's medium 5).
func TestSlowReadingsRefuseInTimeUnderALease(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		// A short deadline, and the guard's own, which must leave the commit
		// its time inside a lease's 35 s.
		for _, wait := range []time.Duration{300 * time.Millisecond, 0} {
			t.Run(cmp.Or(wait, readFor).String(), func(t *testing.T) { slowReadings(t, b, wait) })
		}
	})
}

func slowReadings(t *testing.T, b store.Backend, wait time.Duration) {
	t.Helper()
	s := newStand(t, b)
	s.guard.DNS = leaseDNS{fakeDNS: s.dns, db: s.db}
	s.guard.ReadFor = wait
	ctx := t.Context()
	edits := []revision.FleetEdit{s.takeOff(t, "srv_2")}
	var owners []string
	for i := range 4 {
		name := "shop" + string(rune('1'+i)) + ".example.com"
		owners = append(owners, name)
		spec := &resourcev1.Route{Domain: name, Service: "shop", Port: 8080, Fleet: &resourcev1.RouteFleet{OwnerDns: true}}
		id := "route_o" + string(rune('1'+i))
		if err := s.db.Revise(ctx, func(tx *store.RevisionTx) error {
			b, err := resource.Encode(spec)
			if err != nil {
				return err
			}
			rev, err := tx.AddRevision(ctx, store.NewRevision{Kind: "route", Scope: "env_a", Name: "o" + string(rune('1'+i)), ID: id, Spec: b, Change: "chg_1", At: s.now})
			if err != nil {
				return err
			}
			return tx.PlaceRevision(ctx, rev.ID, rev.Revision, []string{"srv_1", "srv_2"}, s.now)
		}); err != nil {
			t.Fatal(err)
		}
		edits = append(edits, revision.FleetEdit{Ref: resource.Ref{Kind: "route", Scope: "env_a", Name: "o" + string(rune('1'+i))}, ID: id, Before: spec, After: spec, Placed: []string{"srv_1", "srv_2"}, Servers: []string{"srv_1"}})
	}
	s.guard.Owner = func(ctx context.Context, _ string) (fleetingress.GuardReading, error) {
		select {
		case <-ctx.Done():
			return fleetingress.GuardReading{}, ctx.Err()
		case <-time.After(25 * time.Second):
			return fleetingress.GuardReading{}, errors.New("answered too late")
		}
	}
	// A status that takes 20 s, and doesn't stop when asked to.
	s.guard.Status = func(context.Context, string) (*agentv1.FleetStatusResult, time.Time, error) {
		time.Sleep(20 * time.Second)
		return nil, s.now, context.DeadlineExceeded
	}
	s.look(t)
	start := time.Now()
	got, err := s.commit(t, edits...)
	if err != nil {
		t.Fatalf("slow readings cost the change its lease: %v", err)
	}
	if took := time.Since(start); took > cmp.Or(wait, readFor)+1500*time.Millisecond {
		t.Errorf("four readings and two statuses took %v: not side by side under one deadline", took)
	}
	for _, name := range owners {
		found := false
		for _, g := range got.Gaps {
			if g.Domain == name && g.Reason == "dns_unclear" && strings.Contains(g.Message, "couldn't read "+name+"'s DNS in time") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s, read too slowly, doesn't say so: %+v", name, got.Gaps)
		}
	}
	if g := gapOf(got, 4); g == nil || g.Domain != domainName || !strings.Contains(g.Message, "fleet status can't be read now") {
		t.Errorf("app.example.com, its statuses too slow, doesn't say so: %+v", got.Gaps)
	}
	for _, g := range got.Gaps {
		if strings.Contains(g.Message, "deadline") {
			t.Errorf("a gap's words are a deadline error: %s", g.Message)
		}
	}
	// The lease was let go, and can be taken again.
	again, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.guard.DNS.Hold(again, domainName, nil, func(context.Context, func(context.Context, *store.Tx) error) error { return nil }); err != nil {
		t.Errorf("the lease wasn't let go: %v", err)
	}
}

// What a leaving server's address exposes is compared by kind and by how long
// it lasts: an address cached at review that's live in DNS by commit has grown,
// and so has a cache that now lasts longer; one that's gone from live to cached
// hasn't (the re-check's medium 2).
func TestExposureThatGrowsInKindIsGrowth(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		ed := s.takeOff(t, "srv_2")
		check := func(d store.OwnerDNS) *revision.FleetOutage {
			t.Helper()
			s.set(d, nil)
			o, err := s.commit(t, ed)
			if err != nil {
				t.Fatal(err)
			}
			return o
		}
		cachedFor := func(left time.Duration, ttl uint32) store.OwnerDNS {
			d := s.clear("192.0.2.1")
			d.Addresses["192.0.2.2"] = store.OwnerAddress{Family: 4, ServerID: "srv_2", First: s.now.Add(-time.Hour).UnixMilli(), Absent: s.now.Add(-left).UnixMilli(), TTL: ttl}
			return d
		}
		cached := check(cachedFor(30*time.Second, 60))
		live := check(s.clear("192.0.2.1", "192.0.2.2"))
		longer := check(cachedFor(30*time.Second, 300))
		if g := gapOf(cached, 4); g == nil || g.Reason != "dns_cached" || g.Until == 0 {
			t.Fatalf("the cached address's gap: %+v", cached)
		}
		if !live.GrewFrom(cached) {
			t.Error("a cached address live in DNS by commit didn't grow the outage")
		}
		if !longer.GrewFrom(cached) {
			t.Error("a cache that lasts longer by commit didn't grow the outage")
		}
		if cached.GrewFrom(live) || cached.GrewFrom(longer) {
			t.Error("less exposure read as growth")
		}
	})
}

// The guard waits for a leaving server's address as the automatic stop does:
// with no TTL seen, for 48 hours after it left; an address never seen counts
// for nothing (the re-check's medium 3).
func TestAnAddressWithNoTTLIsCachedFor48Hours(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		for _, c := range []struct {
			name    string
			a       store.OwnerAddress
			refused bool
		}{
			{"left 2 min ago", store.OwnerAddress{First: s.now.Add(-time.Hour).UnixMilli(), Absent: s.now.Add(-2 * time.Minute).UnixMilli()}, true},
			{"left 47 h ago", store.OwnerAddress{First: s.now.Add(-50 * time.Hour).UnixMilli(), Absent: s.now.Add(-47 * time.Hour).UnixMilli()}, true},
			{"left 49 h ago", store.OwnerAddress{First: s.now.Add(-50 * time.Hour).UnixMilli(), Absent: s.now.Add(-49 * time.Hour).UnixMilli()}, false},
			{"never seen", store.OwnerAddress{Absent: s.now.Add(-30 * time.Second).UnixMilli()}, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				d := s.clear("192.0.2.1")
				c.a.Family, c.a.ServerID = 4, "srv_2"
				d.Addresses["192.0.2.2"] = c.a
				s.set(d, nil)
				got, err := s.commit(t, s.takeOff(t, "srv_2"))
				if err != nil {
					t.Fatal(err)
				}
				if got.Refused() != c.refused {
					t.Errorf("refused %v, want %v: %+v", got.Refused(), c.refused, got)
				}
			})
		}
	})
}

// Uncertain is set from the evidence alone, whatever reason a gap shows: a
// release of both families whose provider then fails, and a domain every
// server leaves whose DNS then can't be read, have both grown (the re-check's
// medium 4).
func TestUncertaintyIsTheEvidencesWhateverTheReason(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Run("a release", func(t *testing.T) {
			s := newStand(t, b)
			s.look(t)
			ed := s.takeOff(t, "")
			ed.After.(*resourcev1.Route).Publish = &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true}
			s.dns.records = append(s.dns.records, LiveRecord{ID: "cf-6", Type: "AAAA", Content: "2001:db8::1", TTL: 60})
			reviewed, err := s.commit(t, ed)
			if err != nil {
				t.Fatal(err)
			}
			if g := gapOf(reviewed, 6); g == nil || g.Reason != "released" || g.Uncertain {
				t.Fatalf("the reviewed release: %+v", reviewed)
			}
			s.dns.failing = true
			now, err := s.commit(t, ed)
			if err != nil {
				t.Fatal(err)
			}
			if g := gapOf(now, 4); g == nil || g.Reason != "released" || !g.Uncertain {
				t.Errorf("a provider that fails left the release certain: %+v", now)
			}
			if !now.GrewFrom(reviewed) {
				t.Errorf("uncertainty at commit didn't grow the release: %+v -> %+v", reviewed, now)
			}
		})
		t.Run("every server leaving", func(t *testing.T) {
			s := newReadStand(t, b, true)
			s.look(t)
			ed := s.takeOff(t, "srv_2")
			ed.Servers = nil
			s.set(s.clear("192.0.2.1", "2001:db8::1"), nil)
			reviewed, err := s.commit(t, ed)
			if err != nil {
				t.Fatal(err)
			}
			s.set(store.OwnerDNS{}, nil)
			now, err := s.commit(t, ed)
			if err != nil {
				t.Fatal(err)
			}
			if g := gapOf(now, 4); g == nil || g.Reason != "no_server" || !g.Uncertain {
				t.Errorf("an unclear reading left no server certain: %+v", now)
			}
			if !now.GrewFrom(reviewed) {
				t.Errorf("DNS unclear by commit didn't grow the outage: %+v -> %+v", reviewed, now)
			}
		})
	})
}
