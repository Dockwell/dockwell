// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// readStand is the stand's app.example.com with its records kept by its owner
// (ADR 0143), which Dockwell reads from public DNS, or by hand, which it doesn't
// read at all: no provider publishes it, and what Dockwell once wrote is gone.
type readStand struct {
	*stand
	mu      sync.Mutex
	reading store.OwnerDNS
	readErr error
	reads   int
	// auth are the addresses the zone's own nameservers answered; nil is every
	// address in the reading.
	auth map[string]bool
}

func newReadStand(t *testing.T, b store.Backend, owner bool) *readStand {
	t.Helper()
	s := &readStand{stand: newStand(t, b)}
	s.spec = &resourcev1.Route{Domain: domainName, Service: "shop", Port: 8080, Fleet: &resourcev1.RouteFleet{OwnerDns: owner}}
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
		if err := tx.PlaceRevision(ctx, rev.ID, rev.Revision, []string{"srv_1", "srv_2"}, s.now); err != nil {
			return err
		}
		for i, srv := range []string{"srv_1", "srv_2"} {
			if err := tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
				ID: "cf-" + string(rune('1'+i)), Provider: "cf", ProviderKind: "cloudflare", ZoneID: "zone-1", Zone: "example.com", Name: domainName,
				Type: "A", Content: "192.0.2." + string(rune('1'+i)), TTL: 60, RouteID: s.routeID, ChangeID: "chg_1", State: store.CloudflareGone,
				CreatedAt: s.now, Fleet: true, ServerID: srv,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.dns.records = nil
	s.reading = s.clear("192.0.2.1")
	s.guard.Owner = func(context.Context, string) (fleetingress.GuardReading, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reads++
		auth := s.auth
		if auth == nil {
			auth = map[string]bool{}
			for ip, a := range s.reading.Addresses {
				auth[ip] = a.InReading
			}
		}
		// Stored, as a reading is, so a commit can tell whether it's the last.
		if s.readErr == nil {
			if err := s.db.Update(context.Background(), func(tx *store.Tx) error { return tx.PutOwnerDNS(context.Background(), domainName, s.reading) }); err != nil {
				return fleetingress.GuardReading{}, err
			}
		}
		return fleetingress.GuardReading{Stored: s.reading, Authoritative: auth}, s.readErr
	}
	return s
}

// clear is a conclusive reading taken now that holds ips and nothing else.
func (s *readStand) clear(ips ...string) store.OwnerDNS {
	ms := s.now.UnixMilli()
	d := store.OwnerDNS{Checked: ms, Conclusive: ms, Addresses: map[string]store.OwnerAddress{}}
	for _, ip := range ips {
		f := 4
		if strings.Contains(ip, ":") {
			f = 6
		}
		d.Addresses[ip] = store.OwnerAddress{Family: f, First: ms, Last: ms, InReading: true}
	}
	return d
}

func (s *readStand) set(d store.OwnerDNS, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reading, s.readErr = d, err
}

// A clear, fresh reading with web-1's address in it shows web-1 in DNS, so with
// its looks and its upstream, taking web-2 off passes. The reading is taken
// afresh at plan and again before commit (ADR 0147).
func TestAClearReadingShowsAServerWhoseRecordsTheOwnerKeeps(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		s.set(s.clear("192.0.2.1"), nil)
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.takeOff(t, "srv_2")})
		if err != nil || o.Refused() {
			t.Fatalf("refused with web-1 seen in DNS and proven: %v %+v", err, o)
		}
		if got, err := s.commit(t, s.takeOff(t, "srv_2")); err != nil || got.Refused() {
			t.Fatalf("refused at commit: %v %+v", err, got)
		}
		if s.reads != 2 {
			t.Errorf("DNS was read %d times, not afresh at plan and again before commit", s.reads)
		}
	})
}

// A blind or contradictory reading proves nothing, and keeps both families
// protected, IPv6 too though no AAAA was ever seen: absence is only a clear
// reading without it.
func TestABlindOrContradictoryReadingProvesNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		blindSince := s.clear("192.0.2.1", "192.0.2.2")
		blindSince.Conclusive = s.now.Add(-time.Minute).UnixMilli()
		blindSince.Blind = s.now.UnixMilli()
		never := s.clear()
		never.Conclusive, never.Blind = 0, s.now.UnixMilli()
		for name, c := range map[string]struct {
			d   store.OwnerDNS
			err error
		}{
			"blind since a clear one": {d: blindSince},
			"never clear":             {d: never},
			"unreadable":              {err: errors.New("no nameserver answers")},
		} {
			t.Run(name, func(t *testing.T) {
				s.set(c.d, c.err)
				got, err := s.commit(t, s.takeOff(t, "srv_2"))
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range []int{4, 6} {
					if g := gapOf(got, f); g == nil || g.Reason != "dns_unclear" {
						t.Errorf("IPv%d isn't protected by an unclear reading: %+v", f, got)
					}
				}
			})
		}
	})
}

// An address removed before the first reading proves nothing: web-1's isn't in
// the reading, whether DNS never held it or held it once, and only web-2's,
// which this takes off, is. A reading older than 10 minutes proves nothing
// either.
func TestAnAddressRemovedBeforeTheFirstReadingProvesNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		never := s.clear("192.0.2.2")
		once := s.clear("192.0.2.2")
		once.Addresses["192.0.2.1"] = store.OwnerAddress{Family: 4, First: s.now.Add(-time.Hour).UnixMilli(), Last: s.now.Add(-time.Hour).UnixMilli(), Absent: s.now.UnixMilli()}
		old := s.clear("192.0.2.1", "192.0.2.2")
		old.Conclusive = s.now.Add(-fleetingress.OwnerSeenFor - time.Second).UnixMilli()
		for name, d := range map[string]store.OwnerDNS{"never in DNS": never, "in DNS once": once, "read too long ago": old} {
			t.Run(name, func(t *testing.T) {
				s.set(d, nil)
				got, err := s.commit(t, s.takeOff(t, "srv_2"))
				if err != nil {
					t.Fatal(err)
				}
				g := gapOf(got, 4)
				if g == nil || g.Reason != "not_seen" {
					t.Fatalf("web-1, not in DNS, was counted: %+v", got)
				}
				if !strings.Contains(g.Message, "web-1's address 192.0.2.1 isn't in app.example.com's DNS") {
					t.Errorf("message: %s", g.Message)
				}
				if gapOf(got, 6) != nil {
					t.Errorf("IPv6, absent from a clear reading, was protected: %+v", got)
				}
			})
		}
	})
}

// A change on a domain whose records Dockwell doesn't read always needs its
// outage accepted, every server proven by its looks or not: nothing shows where
// DNS sends visitors.
func TestAChangeOnADomainKeptByHandAlwaysNeedsAcceptance(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, false)
		s.look(t)
		got, err := s.commit(t, s.takeOff(t, "srv_2"))
		if err != nil {
			t.Fatal(err)
		}
		g := gapOf(got, 4)
		if g == nil || g.Reason != "by_hand" {
			t.Fatalf("a by-hand domain's change passed: %+v", got)
		}
		if g.Message != "Dockwell doesn't read app.example.com's DNS, so no server can be shown to serve it over IPv4." {
			t.Errorf("message: %s", g.Message)
		}
		if gapOf(got, 6) != nil {
			t.Errorf("IPv6 protected where no server has an IPv6 address: %+v", got)
		}
		if s.reads != 0 {
			t.Error("a by-hand domain's DNS was read")
		}
	})
}

// peers stand in for the fleet's agents: which look when asked, what they find,
// and who was asked.
type peers struct {
	mu      sync.Mutex
	looks   map[string]bool
	serving bool
	asked   []string
}

func (p *peers) LooksFleet(server string) bool { return p.looks[server] }

func (p *peers) Look(_ context.Context, looker, _ string, address netip.Addr, _ []string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, looker+">"+address.String())
	return p.serving, nil
}

// sixStand is the owner-kept stand where both servers have IPv6 too, which the
// control server can't reach, and DNS holds both families.
func sixStand(t *testing.T, b store.Backend) *readStand {
	t.Helper()
	s := newReadStand(t, b, true)
	s.addresses["srv_1"] = append(s.addresses["srv_1"], netip.MustParseAddr("2001:db8::1"))
	s.addresses["srv_2"] = append(s.addresses["srv_2"], netip.MustParseAddr("2001:db8::2"))
	s.records.IPv6 = func() bool { return false }
	s.look(t)
	if !s.records.IPv6Unchecked() {
		t.Fatal("the control server reaches IPv6")
	}
	s.set(s.clear("192.0.2.1", "2001:db8::1"), nil)
	return s
}

// Where the control server can't reach IPv6, another server looks at each one
// left serving over IPv6, the leaving server first, and its looks count as the
// control plane's own. A server without IPv6, or whose agent doesn't look, is
// never asked; with nobody to look, IPv6 stays unproven.
func TestIPv6IsLookedAtFromAnotherServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Run("the leaving server first", func(t *testing.T) {
			s := sixStand(t, b)
			s.addresses["srv_3"] = []netip.Addr{netip.MustParseAddr("2001:db8::3")}
			p := &peers{looks: map[string]bool{"srv_2": true, "srv_3": true}, serving: true}
			s.guard.Peers = p
			got, err := s.commit(t, s.takeOff(t, "srv_2"))
			if err != nil || got.Refused() {
				t.Fatalf("refused with web-1's IPv6 looked at from web-2: %v %+v", err, got)
			}
			if !slices.Equal(p.asked, []string{"srv_2>2001:db8::1", "srv_2>2001:db8::1"}) {
				t.Errorf("asked: %v", p.asked)
			}
		})
		t.Run("never one without IPv6 or without the look", func(t *testing.T) {
			s := sixStand(t, b)
			s.addresses["srv_3"] = []netip.Addr{netip.MustParseAddr("192.0.2.3")}
			s.addresses["srv_4"] = []netip.Addr{netip.MustParseAddr("2001:db8::4")}
			s.addresses["srv_5"] = []netip.Addr{netip.MustParseAddr("fd00::5")}
			p := &peers{looks: map[string]bool{"srv_3": true, "srv_4": true, "srv_5": true}, serving: true}
			s.guard.Peers = p
			if _, err := s.commit(t, s.takeOff(t, "srv_2")); err != nil {
				t.Fatal(err)
			}
			for _, a := range p.asked {
				if !strings.HasPrefix(a, "srv_4>") {
					t.Errorf("asked %s: web-2's agent doesn't look, srv_3 has no IPv6, srv_5 no global one", a)
				}
			}
			if len(p.asked) != 2 {
				t.Errorf("asked: %v", p.asked)
			}
		})
		t.Run("nobody to look", func(t *testing.T) {
			s := sixStand(t, b)
			s.guard.Peers = &peers{looks: map[string]bool{}}
			got, err := s.commit(t, s.takeOff(t, "srv_2"))
			if err != nil {
				t.Fatal(err)
			}
			if g := gapOf(got, 6); g == nil || g.Reason != "ipv6_unchecked" {
				t.Fatalf("IPv6 passed with nobody to look: %+v", got)
			}
			if gapOf(got, 4) != nil {
				t.Errorf("IPv4 refused: %+v", got)
			}
		})
		t.Run("a look that finds it not served", func(t *testing.T) {
			s := sixStand(t, b)
			s.guard.Peers = &peers{looks: map[string]bool{"srv_2": true}}
			got, err := s.commit(t, s.takeOff(t, "srv_2"))
			if err != nil {
				t.Fatal(err)
			}
			if g := gapOf(got, 6); g == nil || g.Reason != "not_shown" {
				t.Fatalf("IPv6 passed on a failed look: %+v", got)
			}
		})
	})
}

// The address-seen key is built from what the change leaves serving and the
// server's address now, and matched exactly: a reading that differs from it in
// any one of the key's fields, or isn't clear and recent, proves nothing; and
// any field of the route left serving changed refuses, as for any domain.
func TestEveryFieldOfTheSeenKeyIsInTheReading(t *testing.T) {
	if n := reflect.TypeFor[seenKey]().NumField(); n != 3 {
		t.Fatalf("seenKey has %d fields: add the new one to this test", n)
	}
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	k := seenKey{domain: domainName, family: 4, address: netip.MustParseAddr("192.0.2.1")}
	read := func(edit func(*store.OwnerDNS)) ownerRead {
		d := store.OwnerDNS{Conclusive: now.UnixMilli(), Addresses: map[string]store.OwnerAddress{"192.0.2.1": {Family: 4, InReading: true}}}
		edit(&d)
		auth := map[string]bool{}
		for ip := range d.Addresses {
			auth[ip] = true
		}
		return ownerRead{reading: d, authoritative: auth}
	}
	if !k.heldBy(read(func(*store.OwnerDNS) {}), now) {
		t.Fatal("the key's own reading doesn't hold it")
	}
	for name, r := range map[string]ownerRead{
		"family": read(func(d *store.OwnerDNS) { d.Addresses["192.0.2.1"] = store.OwnerAddress{Family: 6, InReading: true} }),
		"address": read(func(d *store.OwnerDNS) {
			d.Addresses = map[string]store.OwnerAddress{"192.0.2.9": {Family: 4, InReading: true}}
		}),
		"not in it":   read(func(d *store.OwnerDNS) { d.Addresses["192.0.2.1"] = store.OwnerAddress{Family: 4} }),
		"blind since": read(func(d *store.OwnerDNS) { d.Blind = now.UnixMilli() }),
		"too old": read(func(d *store.OwnerDNS) {
			d.Conclusive = now.Add(-fleetingress.OwnerSeenFor - time.Millisecond).UnixMilli()
		}),
		"from later":              read(func(d *store.OwnerDNS) { d.Conclusive = now.Add(time.Second).UnixMilli() }),
		"never clear":             read(func(d *store.OwnerDNS) { d.Conclusive = 0 }),
		"unreadable":              {err: errors.New("no answer"), reading: read(func(*store.OwnerDNS) {}).reading},
		"another name":            {},
		"only a resolver's cache": {reading: read(func(*store.OwnerDNS) {}).reading, authoritative: map[string]bool{"192.0.2.1": false}},
	} {
		if name == "another name" {
			// A reading is of one domain: the evidence holds none for this one.
			ev := evidence{owner: map[string]ownerRead{"other.example.com": read(func(*store.OwnerDNS) {})}}
			r = ev.owner[k.domain]
		}
		if k.heldBy(r, now) {
			t.Errorf("%s differs, and the key still held", name)
		}
	}

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newReadStand(t, b, true)
		s.look(t)
		route := (&resourcev1.Route{}).ProtoReflect().Descriptor()
		for i := range route.Fields().Len() {
			fd := route.Fields().Get(i)
			// Another domain is another domain's change; how a domain whose
			// records its owner keeps is published is the owner's, which the
			// reading shows.
			if fd.Name() == "domain" || fd.Name() == "publish" {
				continue
			}
			t.Run(string(fd.Name()), func(t *testing.T) {
				s.set(s.clear("192.0.2.1"), nil)
				ed := s.takeOff(t, "srv_2")
				after := proto.CloneOf(ed.After.(*resourcev1.Route))
				changed(after.ProtoReflect(), fd)
				ed.After = after
				got, err := s.commit(t, ed)
				if err == nil && !got.Refused() {
					t.Errorf("%s changed, and the proof still held: %+v", fd.Name(), got)
				}
			})
		}
	})
}
