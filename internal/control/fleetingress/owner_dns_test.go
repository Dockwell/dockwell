// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestOwnerDNSClocksAcrossRestarts(t *testing.T) {
	const name, one, two, old = "shop.example.com", "192.0.2.1", "192.0.2.2", "192.0.2.99"
	const (
		notYet  = v1.OwnerDnsState_OWNER_DNS_STATE_NOT_YET_SEEN
		matches = v1.OwnerDnsState_OWNER_DNS_STATE_MATCHES
		missing = v1.OwnerDnsState_OWNER_DNS_STATE_MISSING
		stale   = v1.OwnerDnsState_OWNER_DNS_STATE_STALE
		gone    = v1.OwnerDnsState_OWNER_DNS_STATE_GONE
		blind   = v1.OwnerDnsState_OWNER_DNS_STATE_CANT_TELL
	)
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, issued := range []bool{false, true} {
			db, location := storetest.Open(t, b)
			ctx := t.Context()
			now := time.Unix(1800000000, 0)
			fake := dnsproviders.NewFakeDelegationReader()
			ns := []string{"ns1.example.net", "ns2.example.net"}
			fake.SetDelegation(name, dnsproviders.DelegationResult{State: dnsproviders.DelegationAgreed, Nameservers: ns})
			set := func(ips ...string) {
				for _, n := range ns {
					fake.SetAuthoritative(n, name, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: ips, TTLs: map[string]uint32{one: 5, two: 90}})
					fake.SetAuthoritative(n, name, "AAAA", dnsproviders.AuthoritativeAnswer{Authoritative: true, RCode: 3})
				}
			}
			split := func(ips ...string) {
				fake.SetAuthoritative(ns[1], name, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: ips})
			}
			r := &OwnerRoute{Domain: name, Servers: []string{"a", "b"}, Leaving: map[string]bool{}}
			reads := 0
			failing, approved, ready := false, true, true
			read := func(reason CheckReason, want v1.OwnerDnsState) (*v1.TrafficOwnerDns, store.OwnerDNS) {
				t.Helper()
				records := &Records{DB: db, Now: func() time.Time { return now }, Addresses: func() map[string][]netip.Addr {
					ips := map[string][]netip.Addr{"a": {netip.MustParseAddr(one)}, "b": {netip.MustParseAddr(two)}}
					if r.Leaving["b"] {
						ips["b"] = append(ips["b"], netip.MustParseAddr("2001:db8::2"))
					}
					return ips
				}}
				if failing {
					records.looks = map[lookKey]*looks{{"b", name, IPv4}: {known: true, bad: badLooks}}
				}
				o := &OwnerDNS{
					Records: records, Servers: func() []*v1.Server { return []*v1.Server{{Id: "a", Name: "web-1"}, {Id: "b", Name: "web-2"}} },
					KeysConfirmed: func(context.Context, *store.Tx) (map[string]map[string]bool, error) {
						h := certificate.FleetHolder(r.Domain)
						return map[string]map[string]bool{"a": {h: true}, "b": {h: approved}}, nil
					},
					Ready: func(_, s string) bool { return s != "b" || ready },
					Read: func(ctx context.Context, domain string) (map[string]uint32, bool) {
						reads++
						return dnsproviders.ReadOwnerDNS(ctx, fake, domain)
					},
					Certificate: func(context.Context, string) (*v1.TrafficCertificateRenewal, error) {
						renewal := &v1.TrafficCertificateRenewal{}
						if issued {
							renewal.ExpiresAt = timestamppb.New(now.Add(time.Hour))
						}
						return renewal, nil
					},
				}
				p, renewal, d, err := o.Check(ctx, r, reason)
				if err != nil || p.State != want || (renewal.ExpiresAt != nil) != issued {
					t.Fatalf("issued %t, want %s, got %v / %+v: %v", issued, want, p, d, err)
				}
				if err = db.Close(); err != nil {
					t.Fatal(err)
				}
				db, err = store.OpenExisting(ctx, location)
				if err != nil {
					t.Fatal(err)
				}
				return p, d
			}
			tick := func(d time.Duration, want v1.OwnerDnsState) (*v1.TrafficOwnerDns, store.OwnerDNS) {
				t.Helper()
				now = now.Add(d)
				return read(CheckAgain, want)
			}
			set()
			read(Scheduled, notYet)
			set(one)
			tick(9*time.Second, notYet)
			if reads != 1 {
				t.Fatal("manual check was not throttled")
			}
			tick(time.Second, missing)
			set(one, old)
			p, _ := tick(10*time.Second, stale)
			if !slices.Equal(p.Missing, []string{"web-2"}) || !slices.Equal(p.Stale, []string{old}) || len(p.Records) != 2 {
				t.Fatalf("stale and missing: %v", p)
			}
			set(one, two)
			tick(10*time.Second, matches)
			before := reads
			now = now.Add(59 * time.Minute)
			read(Scheduled, matches)
			if reads != before {
				t.Fatal("rechecked a match within an hour")
			}
			now = now.Add(time.Minute)
			read(Scheduled, matches)
			now = now.Add(5 * time.Minute)
			read(TrafficOpen, matches)
			if reads != before+2 {
				t.Fatal("hourly or open check missed")
			}
			failing = true
			want := matches
			if issued {
				want = stale
			}
			read(TrafficOpen, want)
			failing = false
			approved = false
			p, _ = read(TrafficOpen, stale)
			if !p.Servers[1].WaitingForKey || len(p.Records) != 1 {
				t.Fatalf("unconfirmed key offered: %v", p)
			}
			approved, ready = true, false
			p, _ = read(TrafficOpen, matches)
			if !p.Servers[1].GettingReady || len(p.Records) != 1 {
				t.Fatalf("unacknowledged join offered: %v", p)
			}
			ready = true
			set(old)
			tick(time.Minute, gone)
			set(one, two)
			tick(time.Minute, matches)
			r.Leaving["b"] = true
			rec := dnsproviders.DefaultPublicResolvers[0]
			set(one)
			fake.SetAuthoritative(rec, name, "A", dnsproviders.AuthoritativeAnswer{Addresses: []string{two, old}, TTLs: map[string]uint32{two: 300}})
			p, _ = tick(time.Minute, matches)
			if p.Servers[1].StopsAt != nil || len(p.Records) != 1 || !slices.Contains(p.Seen, two) {
				t.Fatal(p)
			}
			fake.SetAuthoritative(rec, name, "A", dnsproviders.AuthoritativeAnswer{})
			now = now.Add(time.Minute)
			p, d := read(Scheduled, matches)
			if !p.Servers[1].StopsAt.AsTime().Equal(now.Add(300*time.Second)) || d.Addresses[two].TTL != 300 {
				t.Fatal(p, d)
			}
			split(one, two)
			p, d = tick(time.Minute, matches)
			if d.Addresses[two].Absent != 0 || d.Addresses[two].Last != now.UnixMilli() || slices.Contains(p.Seen, two) {
				t.Fatalf("blind sighting overwrote previous answer or kept wait: %v %+v", p, d)
			}
			set(one)
			tick(time.Minute, matches)
			split(old)
			tick(time.Minute, matches)
			_, d = tick(121*time.Second, matches)
			if d.Addresses[two].Absent != 0 {
				t.Fatal("blind interval did not clear absence")
			}
			p, _ = tick(7*time.Minute, blind)
			if !slices.Equal(p.Seen, []string{one}) || p.CheckedAt == nil {
				t.Fatal(p)
			}
			set(one)
			p, _ = tick(time.Minute, matches)
			if !p.Servers[1].StopsAt.AsTime().Equal(now.Add(300 * time.Second)) {
				t.Fatal(p)
			}
			set(one, two)
			p, _ = tick(time.Minute, matches)
			if p.Servers[1].StopsAt != nil {
				t.Fatal("still leaving on the old clock")
			}
			set(two)
			r.Leaving = map[string]bool{"a": true}
			p, _ = tick(time.Minute, matches)
			if !p.Servers[0].StopsAt.AsTime().Equal(now.Add(time.Minute)) {
				t.Fatal(p)
			}
			// Only a previously seen address with no observed TTL waits 48 hours.
			r.Domain = "fresh.example.com"
			fake.SetDelegation(r.Domain, dnsproviders.DelegationResult{State: dnsproviders.DelegationAgreed, Nameservers: ns})
			for _, n := range ns {
				for _, typ := range []string{"A", "AAAA"} {
					fake.SetAuthoritative(n, r.Domain, typ, dnsproviders.AuthoritativeAnswer{Authoritative: true})
				}
			}
			p, _ = tick(time.Minute, notYet)
			if p.Servers[0].StopsAt != nil {
				t.Fatal("incomplete metadata started the stop")
			}
			for _, n := range ns {
				fake.SetAuthoritative(n, r.Domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{one, two}})
			}
			tick(time.Minute, matches)
			for _, n := range ns {
				fake.SetAuthoritative(n, r.Domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{two}})
			}
			p, _ = tick(time.Minute, matches)
			now = now.Add(time.Minute)
			again, _ := read(Scheduled, matches)
			if !again.Servers[0].StopsAt.AsTime().Equal(now.Add(48*time.Hour-time.Minute)) || !p.Servers[0].StopsAt.AsTime().Equal(again.Servers[0].StopsAt.AsTime()) {
				t.Fatal(p, again)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestOwnerDNSAlertClocks(t *testing.T) {
	now := time.Now()
	for state, delay := range map[v1.OwnerDnsState]time.Duration{
		v1.OwnerDnsState_OWNER_DNS_STATE_GONE: 0, v1.OwnerDnsState_OWNER_DNS_STATE_MISSING: 30 * time.Minute,
		v1.OwnerDnsState_OWNER_DNS_STATE_STALE: 30 * time.Minute, v1.OwnerDnsState_OWNER_DNS_STATE_CANT_TELL: 6 * time.Hour,
	} {
		if !ownerAlert(state, now, nil, now.Add(delay)) || delay > 0 && ownerAlert(state, now, nil, now.Add(delay-time.Second)) {
			t.Errorf("%s at %v", state, delay)
		}
	}
	r := &v1.TrafficCertificateRenewal{WaitingOn: &v1.CertificateWait{Kind: v1.CertificateWait_KIND_AGENT_UNREACHABLE, Server: "web-2"}, ExpiresAt: timestamppb.New(now.Add(14 * 24 * time.Hour))}
	if !ownerAlert(v1.OwnerDnsState_OWNER_DNS_STATE_MATCHES, now, r, now) || ownerAlert(v1.OwnerDnsState_OWNER_DNS_STATE_MATCHES, now, r, now.Add(-time.Second)) {
		t.Fatal("renewal risk threshold")
	}
}

func TestOwnerDNSPrunesForeignAddresses(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		now := time.Unix(1800000000, 0)
		const own, long = "192.0.2.1", "198.51.100.1"
		seen := map[string]uint32{own: 60, long: 72 * 3600}
		r := &OwnerRoute{Domain: "shop.example.com", Servers: []string{"web"}}
		o := &OwnerDNS{
			Records:       &Records{DB: db, Now: func() time.Time { return now }, Addresses: func() map[string][]netip.Addr { return map[string][]netip.Addr{"web": {netip.MustParseAddr(own)}} }},
			Servers:       func() []*v1.Server { return []*v1.Server{{Id: "web"}} },
			Read:          func(context.Context, string) (map[string]uint32, bool) { return seen, true },
			KeysConfirmed: func(context.Context, *store.Tx) (map[string]map[string]bool, error) { return nil, nil },
		}
		check := func(want int) {
			t.Helper()
			if _, _, _, err := o.Check(ctx, r, CheckAgain); err != nil {
				t.Fatal(err)
			}
			if err := db.View(ctx, func(tx *store.Tx) error {
				d, err := tx.OwnerDNS(ctx, r.Domain)
				if len(d.Addresses) != want || d.Addresses[own].First == 0 {
					t.Fatalf("stored addresses: %+v, want %d including route", d.Addresses, want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		check(2)
		for i := range 12 {
			now = now.Add(6 * time.Hour)
			seen = map[string]uint32{netip.AddrFrom4([4]byte{203, 0, 113, byte(i + 1)}).String(): 60}
			check(2 + min(i+1, 9))
		}
		now = now.Add(49 * time.Hour)
		seen = nil
		check(1)
	})
}

func TestOwnerDNSTrafficReadDoesNotWaitForAgent(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	r := &OwnerRoute{Domain: "shop.example.com", Servers: []string{"web"}}
	started, release := make(chan struct{}), make(chan struct{})
	o := &OwnerDNS{
		Records: &Records{DB: db, Addresses: func() map[string][]netip.Addr { return nil }},
		Servers: func() []*v1.Server { return []*v1.Server{{Id: "web"}} },
		Read:    func(context.Context, string) (map[string]uint32, bool) { return nil, true },
		Ready:   func(string, string) bool { return false },
		Refresh: func(ctx context.Context, _, _ string) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		},
		KeysConfirmed: func(context.Context, *store.Tx) (map[string]map[string]bool, error) { return nil, nil },
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, _, _, err := o.Check(ctx, r, CheckAgain); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	p, _, _, err := o.Check(ctx, r, TrafficOpen)
	close(release)
	if err != nil || !p.GetServers()[0].GetGettingReady() {
		t.Fatalf("GET waited for refresh: %v %v", p, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestOwnerDNSDepartureWithMissingMetadata(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		const id, ip = "web-3", "203.0.113.12"
		ctx := t.Context()
		db, location := storetest.Open(t, b)
		now := time.Unix(1800000000, 0)
		r := &OwnerRoute{Domain: "shop.example.com", Servers: []string{id}, Leaving: map[string]bool{id: true}}
		seen := map[string]uint32{ip: 300}
		v4, v6 := netip.MustParseAddr(ip), netip.MustParseAddr("2001:db8::3")
		srv := &v1.Server{Id: id, Connection: v1.Connection_CONNECTION_UNREACHABLE}
		read := func(want time.Time, ips ...netip.Addr) {
			t.Helper()
			now = now.Add(time.Minute)
			srv.Network = &v1.ServerNetwork{}
			for _, a := range ips {
				if a.Is4() {
					srv.Network.Ipv4 = &v1.PublicAddress{Address: a.String()}
				} else {
					srv.Network.Ipv6 = &v1.PublicAddress{Address: a.String()}
				}
			}
			o := &OwnerDNS{
				Records: &Records{DB: db, Now: func() time.Time { return now }, Addresses: func() map[string][]netip.Addr {
					return map[string][]netip.Addr{id: ips}
				}},
				Servers:       func() []*v1.Server { return []*v1.Server{srv} },
				Read:          func(context.Context, string) (map[string]uint32, bool) { return seen, true },
				KeysConfirmed: func(context.Context, *store.Tx) (map[string]map[string]bool, error) { return nil, nil },
			}
			p, _, _, err := o.Check(ctx, r, Scheduled)
			if err != nil {
				t.Fatal(err)
			}
			if end := p.Servers[0].StopsAt; (end == nil) != want.IsZero() || end != nil && !end.AsTime().Equal(want) {
				t.Errorf("DNS %v, assigned %v: stop at %v, want %v", seen, ips, end, want)
			}
		}
		// Boot before this server has ever reported its public IPv4 address.
		read(time.Time{})
		read(time.Time{}, v6)
		srv.Connection = v1.Connection_CONNECTION_CONNECTED
		read(time.Time{}, v4, v6)
		srv.Connection = v1.Connection_CONNECTION_UNREACHABLE
		read(time.Time{})
		read(time.Time{}, v6)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		db, err = store.OpenExisting(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		read(time.Time{})
		read(time.Time{}, v6)
		// The stored A record still sets the wait with no live metadata.
		seen = nil
		end := now.Add(6 * time.Minute)
		read(end)
		read(end, v6)
		read(end, v4, v6)
		seen = map[string]uint32{ip: 300}
		read(time.Time{})

		// With no DNS history, both families must be current to stop.
		r.Domain, seen = "unpublished.example.com", nil
		read(time.Time{}, v4, v6)
		srv.Connection = v1.Connection_CONNECTION_CONNECTED
		read(time.Time{}, v6)
		read(now.Add(time.Minute), v4, v6)
	})
}

func TestOwnerDNSUnpublishedIPv4OnlyDeparture(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		now := time.Unix(1800000000, 0)
		srv := store.Server{ID: "web", Name: "web", CreatedAt: now, CertSerial: "web", CertNotAfter: now}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, srv) }); err != nil {
			t.Fatal(err)
		}
		hub, err := fleet.New(ctx, db, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		ip := netip.MustParseAddr("203.0.113.12")
		inventory := &v1.ServerInventory{Addresses: []string{ip.String()}}
		attach := func() func() {
			t.Helper()
			detach, err := hub.Attach(ctx, srv, inventory, nil)
			if err != nil {
				t.Fatal(err)
			}
			return detach
		}
		detach := attach()
		defer detach()
		o := &OwnerDNS{
			Records: &Records{DB: db, Now: func() time.Time { return now }, Addresses: func() map[string][]netip.Addr {
				return map[string][]netip.Addr{srv.ID: {ip}}
			}},
			Servers:          hub.List,
			HasNetworkReport: hub.HasNetworkReport,
			Read:             func(context.Context, string) (map[string]uint32, bool) { return nil, true },
			KeysConfirmed:    func(context.Context, *store.Tx) (map[string]map[string]bool, error) { return nil, nil },
		}
		check := func(domain string, want time.Time) {
			t.Helper()
			r := &OwnerRoute{Domain: domain, Servers: []string{srv.ID}, Leaving: map[string]bool{srv.ID: true}}
			p, _, _, err := o.Check(ctx, r, Scheduled)
			if err != nil {
				t.Fatal(err)
			}
			if end := p.GetServers()[0].GetStopsAt(); (end == nil) != want.IsZero() || end != nil && !end.AsTime().Equal(want) {
				t.Errorf("%s: stop at %v, want %v", domain, end, want)
			}
		}
		check("missing.example.com", time.Time{})
		hub.RecordNetwork(srv.ID, &agentv1.Network{})
		check("reported.example.com", now)
		hub.Hold(srv.ID, time.Hour)
		detach()
		check("held.example.com", time.Time{})
		detachAgain := attach()
		defer detachAgain()
		check("reconnected.example.com", time.Time{})
	})
}

// A trace reads a domain's DNS, its owner changes the records, and a certificate
// try 9 s later reads afresh: its members are the new ones, and what's stored as
// the last conclusive reading is the try's own reading's time, not the trace's
// and not the time a cached one was handed out (ADR 0143, "taken afresh for each
// try"; review H2).
func TestOwnerDNSCertificateTryReadsAfresh(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		var mu sync.Mutex
		now := time.Unix(1800000000, 0)
		clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
		const old, fresh = "192.0.2.1", "192.0.2.2"
		answer := map[string]uint32{old: 60}
		reading := &PublicReading{Now: clock, Guarded: func() bool { return true }, Read: func(context.Context, string) (map[string]uint32, bool) {
			mu.Lock()
			defer mu.Unlock()
			return answer, true
		}}
		r := &OwnerRoute{Domain: "shop.example.com", Servers: []string{"web-1", "web-2"}}
		o := &OwnerDNS{
			Records: &Records{DB: db, Now: clock, Addresses: func() map[string][]netip.Addr {
				return map[string][]netip.Addr{"web-1": {netip.MustParseAddr(old)}, "web-2": {netip.MustParseAddr(fresh)}}
			}},
			Servers: func() []*v1.Server { return []*v1.Server{{Id: "web-1"}, {Id: "web-2"}} },
			Observe: func(ctx context.Context, domain string, fresh bool) (Reading, bool) {
				r, outcome := reading.Scheduled(ctx, domain, fresh)
				return r, outcome == Got
			},
			KeysConfirmed: func(context.Context, *store.Tx) (map[string]map[string]bool, error) { return nil, nil },
		}
		if _, o := reading.Get(ctx, r.Domain, nil); o != Got {
			t.Fatal("the trace didn't read")
		}
		mu.Lock()
		answer = map[string]uint32{fresh: 60}
		now = now.Add(9 * time.Second)
		mu.Unlock()
		path, _, d, err := o.Check(ctx, r, CertificateTry)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(path.GetSeen(), []string{fresh}) {
			t.Fatalf("the try saw %v, want only %s", path.GetSeen(), fresh)
		}
		if d.Conclusive != clock().UnixMilli() {
			t.Fatalf("stored conclusive %d, want the try's reading's %d", d.Conclusive, clock().UnixMilli())
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			stored, err := tx.OwnerDNS(ctx, r.Domain)
			if stored.Conclusive != clock().UnixMilli() || !stored.Addresses[fresh].InReading || stored.Addresses[old].InReading {
				t.Fatalf("stored %+v", stored)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
