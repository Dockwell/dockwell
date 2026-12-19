// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/rfc2136test"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

const (
	testZone   = "guarded.example.org"
	fixtureKey = "ZHVtbXktdGVzdC1vbmx5LWRvY2t3ZWxsLWtleQ=="
)

func testRFC(t *testing.T, server string) *RFC2136 {
	t.Helper()
	c, err := NewRFC2136(Credentials{ID: "dnp_test", Spec: &resourcev1.DnsProvider{Provider: "rfc2136", Zones: []string{testZone}, Rfc2136: &resourcev1.DnsProviderRfc2136{Server: server, KeyName: "dockwell", Secret: fixtureKey}}})
	if err != nil {
		t.Fatal(err)
	}
	c.dial = (&net.Dialer{}).DialContext
	return c
}

func TestGuardedInterface(t *testing.T) {
	g := reflect.TypeFor[Guarded]()
	if g.NumMethod() != 8 || g.Implements(reflect.TypeFor[RecordAPI]()) || g.Implements(reflect.TypeFor[API]()) {
		t.Fatal("guarded write surface changed")
	}
	for i := range g.NumMethod() {
		m := g.Method(i)
		switch m.Name {
		case "Zones", "Read", "ReadNames", "Check":
		case "Create", "SetTTL", "Delete":
			if m.Type.In(2) != reflect.TypeFor[Identity]() || m.Type.In(3) != reflect.TypeFor[RRSet]() && m.Type.In(4) != reflect.TypeFor[RRSet]() {
				t.Fatalf("unguarded method %s", m.Name)
			}
		case "Apply":
			if m.Type.In(2) != reflect.TypeFor[[]Change]() {
				t.Fatal("unguarded batch")
			}
		default:
			t.Fatal(m.Name)
		}
	}
	p := Providers{Factories: map[string]func(string) API{"rfc2136": func(string) API { t.Fatal("legacy factory called"); return nil }}}
	if _, err := p.APIFor("rfc2136", ""); err == nil {
		t.Fatal("guard bypass")
	}
}

func conformance(t *testing.T, g Guarded, z Zone) {
	t.Helper()
	ctx := t.Context()
	kind := kindOf(g)
	ttl := max(60, z.MinTTL)
	name := "www-" + strings.ToLower(rand.Text()) + "." + z.Name
	id := Identity{Kind: kind, ZoneID: z.ID, Name: name, Type: "A", Value: "192.0.2.11", TTL: ttl}
	read := func() RRSet {
		t.Helper()
		s, err := g.Read(ctx, z, name, "A")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	empty := read()
	id, err := g.Create(ctx, z, id, empty)
	if err != nil {
		t.Fatal(err)
	}
	one := read()
	if !one.Holds(id) {
		t.Fatalf("create: %+v", one)
	}
	if err := g.Delete(ctx, z, id, one, true); !errors.Is(err, ErrLastLiveRecord) {
		t.Fatalf("last: %v", err)
	}
	other := id
	other.Value = "192.0.2.12"
	other.ProviderID = ""
	if other, err = g.Create(ctx, z, other, one); err != nil {
		t.Fatal(err)
	}
	for _, op := range []Operation{AddValue, RemoveValue, SetLifetime} {
		target := id
		if op == AddValue {
			target.Value = "192.0.2.13"
			target.ProviderID = ""
		}
		if err := g.Apply(ctx, z, []Change{{Operation: op, Identity: target, Expect: one, TTL: ttl + 240}}); !errors.Is(err, ErrRRSetChanged) {
			t.Fatalf("stale sibling %v: %v", op, err)
		}
	}
	two := read()
	if !two.Holds(other) || !two.Holds(id) {
		t.Fatalf("stale write changed records: %+v", two)
	}
	wrong := id
	wrong.TTL++
	if err := g.Delete(ctx, z, wrong, two, false); !errors.Is(err, ErrNotOurs) {
		t.Fatalf("TTL mismatch: %v", err)
	}
	if err := g.Delete(ctx, z, id, two, true); err != nil {
		t.Fatal(err)
	}
	if err := g.Delete(ctx, z, id, two, false); !errors.Is(err, ErrNotOurs) {
		t.Fatalf("gone: %v", err)
	}
	if s := read(); !s.Holds(other) || len(s.Values) != 1 {
		t.Fatalf("sibling lost: %+v", s)
	}
	changed, err := g.SetTTL(ctx, z, other, ttl+60, read())
	if err != nil {
		t.Fatal(err)
	}
	if !read().Holds(changed) {
		t.Fatalf("TTL not changed: %+v", read())
	}
	if err := g.Delete(ctx, z, changed, read(), false); err != nil {
		t.Fatal(err)
	}
}

// kindOf is the provider kind a test client writes as.
func kindOf(g Guarded) string {
	switch g.(type) {
	case *Route53:
		return "route53"
	case *DeSEC:
		return "desec"
	case *DigitalOcean:
		return "digitalocean"
	}
	return "rfc2136"
}

func TestRFC2136KnotOnRealDocker(t *testing.T)     { realServer(t, "DOCKWELL_TEST_RFC2136_KNOT") }
func TestRFC2136PowerDNSOnRealDocker(t *testing.T) { realServer(t, "DOCKWELL_TEST_RFC2136_POWERDNS") }

func realServer(t *testing.T, env string) {
	server := os.Getenv(env)
	if server == "" {
		t.Skip(env + " is unset")
	}
	c := testRFC(t, server)
	checkServer(t, c)
}

func checkServer(t *testing.T, c *RFC2136) {
	ctx := t.Context()
	zs, err := c.Zones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	z := zs[0]
	if z.ID != "rfc2136:dnp_test:"+testZone || len(z.Nameservers) == 0 {
		t.Fatal(z)
	}
	if r := c.Check(ctx, zs); r.Err != nil || len(r.Checks) != 9 || r.Checks[1].State != Has || r.Checks[2].State != Unknown {
		t.Fatalf("check: %+v", r)
	}
	owner := Identity{Kind: "rfc2136", ZoneID: z.ID, Name: "_dockwell-check-owned." + z.Name, Type: "TXT", Value: "owned", TTL: 60}
	if _, err := c.Create(ctx, z, owner, setKey(owner)); err != nil {
		t.Fatal(err)
	}
	c.probeName = func() string { return "_dockwell-check-owned" }
	if r := c.Check(ctx, zs); r.Err != nil || r.Checks[1].State != Unknown || r.Checks[7].State != Unknown {
		t.Fatalf("occupied probe: %+v", r)
	}
	live, err := c.Read(ctx, z, owner.Name, owner.Type)
	if err != nil || !live.Holds(owner) {
		t.Fatalf("owner lost: %+v %v", live, err)
	}
	if err := c.Delete(ctx, z, owner, live, false); err != nil {
		t.Fatal(err)
	}
	bad := *c
	bad.key = "wrong."
	if _, err := bad.Zones(ctx); err == nil {
		t.Fatal("wrong key accepted")
	}
	bad = *c
	bad.zones = []string{"elsewhere.example.org"}
	if _, err := bad.Zones(ctx); err == nil {
		t.Fatal("not authoritative")
	}
	t.Run("wildcard TXT", func(t *testing.T) { wildcardTXT(t, c, z) })
	t.Run("wildcard CNAME", func(t *testing.T) { wildcardCNAME(t, c, z) })
	wildcardPublish(t, c, z)
	conformance(t, c, z)
	interruptedCreate(t, c, z)
}

type cutOff struct {
	Guarded
	land bool
}

func (c cutOff) Apply(ctx context.Context, z Zone, changes []Change) error {
	if c.land {
		if err := c.Guarded.Apply(ctx, z, changes); err != nil {
			return err
		}
	}
	return context.DeadlineExceeded
}

func interruptedCreate(t *testing.T, g Guarded, z Zone) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	kind := kindOf(g)
	// Where a provider's writes are one request, the marker proves a create
	// that landed after the cut. Where they aren't, nothing can: it's held.
	_, held := g.(markerless)
	for _, land := range []bool{false, true} {
		r := store.CloudflareRecord{Provider: "primary", ProviderKind: kind, ZoneID: z.ID, Zone: z.Name, Name: "cut-" + strings.ToLower(rand.Text()) + "." + z.Name, Type: "A", Content: "192.0.2.11", TTL: max(60, z.MinTTL), Fleet: true, ServerID: "srv_1", RouteID: "rte_1", CreatedAt: time.Now()}
		id := Receipt(r)
		r.ID = id.Key()
		j := Journal{DB: db, API: cutOff{g, land}, Zone: z, Provider: r.Provider}
		if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Publish}}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cut off: %v", err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			r, err = tx.CloudflareRecordByID(ctx, r.ID)
			if err != nil {
				return err
			}
			if r.State != store.DNSWriting || r.CreateNonce == "" {
				t.Fatal(r)
			}
			past := time.Now().Add(-3 * time.Minute)
			r.AttemptUntil = &past
			return tx.PutCloudflareRecord(ctx, r)
		}); err != nil {
			t.Fatal(err)
		}
		if !land {
			if _, err := g.Create(ctx, z, id, setKey(id)); err != nil {
				t.Fatal(err)
			}
		}
		proven := land && !held
		j.API = g
		err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Withdraw}})
		if proven && err != nil || !proven && !errors.Is(err, ErrUnsure) {
			t.Fatalf("withdraw: %v", err)
		}
		live, err := g.Read(ctx, z, id.Name, id.Type)
		if err != nil || slices.Contains(live.Values, id.Value) == proven {
			t.Fatalf("land=%t: %+v %v", land, live, err)
		}
		if !proven {
			if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Publish}}); !errors.Is(err, ErrUnsure) {
				t.Fatalf("adopted value: %v", err)
			}
			// A plan made before the hold has no nonce for its marker (#1261):
			// it's told of the hold, and changes nothing.
			fresh := r
			fresh.CreateNonce, fresh.AttemptUntil, fresh.State = "", nil, ""
			for _, goal := range []string{dnswork.Publish, dnswork.Remove} {
				if err := j.Run(ctx, []dnswork.Intent{{Row: fresh, Goal: goal}}); !errors.Is(err, ErrUnsure) {
					t.Fatalf("fresh %s: %v", goal, err)
				}
			}
			// Check again keeps the hold while the value is there, and lets go
			// once someone removes it.
			if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Recheck}}); !errors.Is(err, ErrUnsure) {
				t.Fatalf("recheck with the value: %v", err)
			}
			owner := id
			owner.ProviderID = live.IDs[id.Value]
			if err := g.Delete(ctx, z, owner, live, false); err != nil {
				t.Fatal(err)
			}
			if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Recheck}}); err != nil {
				t.Fatalf("recheck once gone: %v", err)
			}
		} else {
			if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Publish}}); err != nil {
				t.Fatal(err)
			}
			if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Remove}}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRFC2136Fake(t *testing.T) {
	primary, err := rfc2136test.Start("127.0.0.1:0", testZone)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	for _, rr := range []string{
		"*.wild." + testZone + ". 60 IN A 192.0.2.99",
		"*." + testZone + `. 60 IN TXT "fallback"`,
		"*.alias." + testZone + ". 60 IN CNAME target.example.net.",
		"owned.alias." + testZone + ". 60 IN CNAME target.example.net.",
	} {
		if err := primary.Seed(rr); err != nil {
			t.Fatal(err)
		}
	}
	c := testRFC(t, primary.Addr)
	checkServer(t, c)
	if err := primary.Seed("*." + testZone + ". 60 IN A 192.0.2.199"); err != nil {
		t.Fatal(err)
	}
	primary.Deny("_dockwell-check-denied."+testZone, "A")
	c.probeName = func() string { return "_dockwell-check-denied" }
	zs, err := c.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Check(t.Context(), zs); r.Err != nil || r.Checks[1].State != Lacks {
		t.Fatal(r)
	}
}

func TestGuardedLeaseFencesExpiredHolder(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, location := storetest.Open(t, backend)
		sets := []RRSet{{Name: "z.example.org", Type: "TXT"}, {Name: "a.example.org", Type: "A"}}
		acquire := func(fn func(context.Context, *Leases) error) error {
			return WithLeases(ctx, db, "primary", "zone", sets, fn)
		}
		err := acquire(func(ctx context.Context, old *Leases) error {
			if len(old.rows) != 2 || old.rows[0].Name != "a.example.org" {
				t.Fatal(old.rows)
			}
			wait, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			if err := WithLeases(wait, db, "primary", "zone", sets, func(context.Context, *Leases) error { t.Fatal("double lease"); return nil }); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			storetest.Exec(t, location, "UPDATE dns_rrset_leases SET expires_at=0")
			return acquire(func(_ context.Context, current *Leases) error {
				if current.rows[1].Generation <= old.rows[1].Generation {
					t.Fatal("stale generation")
				}
				if err := old.Commit(ctx, func(*store.Tx) error { t.Fatal("expired holder committed"); return nil }); !errors.Is(err, store.ErrDNSLease) {
					t.Fatal(err)
				}
				return current.Commit(ctx, func(*store.Tx) error { return nil })
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "dns_guarded_held", []byte("1")) }); err != nil {
			t.Fatal(err)
		}
		if err := acquire(func(context.Context, *Leases) error { t.Fatal("write while held"); return nil }); !errors.Is(err, store.ErrDNSHeld) {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.ResumeDNSWork(ctx) }); err != nil {
			t.Fatal(err)
		}
		if err := acquire(func(context.Context, *Leases) error { return nil }); err != nil {
			t.Fatal(err)
		}
	})
}

type unreadableMarker struct{ Guarded }

func (c unreadableMarker) Read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	if strings.HasPrefix(name, "_dockwell-create-") {
		return RRSet{}, errors.New("marker unavailable")
	}
	return c.Guarded.Read(ctx, z, name, typ)
}

func TestGuardedUncertainSetWaitsForOwner(t *testing.T) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	primary, err := rfc2136test.Start("127.0.0.1:0", testZone)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	api := testRFC(t, primary.Addr)
	zs, err := api.Zones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	z := zs[0]
	r := store.CloudflareRecord{Provider: "primary", ProviderKind: "rfc2136", ZoneID: z.ID, Zone: z.Name, Name: "www." + testZone, Type: "A", Content: "192.0.2.11", TTL: 60, RouteID: "route", CreatedAt: time.Now()}
	id := Receipt(r)
	r.ID = id.Key()
	fresh := r
	j := Journal{DB: db, API: cutOff{api, false}, Zone: z, Provider: r.Provider}
	run := func(goal string) error { return j.Run(ctx, []dnswork.Intent{{Row: r, Goal: goal}}) }
	if err := run(dnswork.Publish); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	read := func() error {
		return db.View(ctx, func(tx *store.Tx) error {
			row, e := tx.CloudflareRecordByID(ctx, r.ID)
			if e == nil {
				r = row
			}
			return e
		})
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Create(ctx, z, id, setKey(id)); err != nil {
		t.Fatal(err)
	}
	j.API = unreadableMarker{api}
	if err := run(dnswork.Withdraw); err == nil || !strings.Contains(err.Error(), "marker unavailable") {
		t.Fatal(err)
	}
	if err := read(); err != nil || r.State != store.DNSWriting || r.CreateNonce == "" {
		t.Fatal(r, err)
	}
	past := time.Now().Add(-3 * time.Minute)
	r.AttemptUntil = &past
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRecord(ctx, r) }); err != nil {
		t.Fatal(err)
	}
	j.API = api
	if err := run(dnswork.Inspect); !errors.Is(err, ErrUnsure) {
		t.Fatal(err)
	}
	if err := read(); err != nil || r.State != store.DNSUnsure || r.CreateNonce == "" {
		t.Fatal(r, err)
	}
	// A plan made before the interrupted create has no nonce for its marker.
	for _, goal := range []string{dnswork.Publish, dnswork.Remove} {
		if err := j.Run(ctx, []dnswork.Intent{{Row: fresh, Goal: goal}}); !errors.Is(err, ErrUnsure) {
			t.Errorf("fresh %s: %v", goal, err)
		}
	}
	for _, goal := range []string{dnswork.Publish, dnswork.Withdraw, dnswork.Recheck} {
		if err := run(goal); !errors.Is(err, ErrUnsure) {
			t.Fatalf("%s: %v", goal, err)
		}
	}
	sibling := r
	sibling.Content = "192.0.2.12"
	sibling.ID = Receipt(sibling).Key()
	if err := j.Run(ctx, []dnswork.Intent{{Row: sibling, Goal: dnswork.Publish}}); !errors.Is(err, ErrUnsure) {
		t.Fatal(err)
	}
	live, err := api.Read(ctx, z, id.Name, id.Type)
	if err != nil || len(live.Values) != 1 || !live.Holds(id) {
		t.Fatal(live, err)
	}
	if err := api.Delete(ctx, z, id, live, false); err != nil {
		t.Fatal(err)
	}
	if err := run(dnswork.Recheck); err != nil {
		t.Fatal(err)
	}
	if err := read(); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	primary.Deny(id.Name, id.Type)
	if err := run(dnswork.Publish); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	if err := read(); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refusal left an intent: %v", err)
	}
}

// expireAfterWrite loses the fence after a successful external update but
// before a receipt can be committed.
type expireAfterWrite struct {
	Guarded
	expire func()
}

func (f expireAfterWrite) Apply(ctx context.Context, z Zone, changes []Change) error {
	if err := f.Guarded.Apply(ctx, z, changes); err != nil {
		return err
	}
	f.expire()
	return nil
}

func TestGuardedExpiredWriterReconcilesFromEvidence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, location := storetest.Open(t, backend)
		server, err := rfc2136test.Start("127.0.0.1:0", testZone)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		api := testRFC(t, server.Addr)
		zones, err := api.Zones(ctx)
		if err != nil {
			t.Fatal(err)
		}
		z := zones[0]
		expired := expireAfterWrite{api, func() { storetest.Exec(t, location, "UPDATE dns_rrset_leases SET expires_at=0") }}
		row := store.CloudflareRecord{Provider: "primary", ProviderKind: "rfc2136", ZoneID: z.ID, Zone: z.Name, Name: "lease." + testZone, Type: "AAAA", Content: "2001:db8::1", TTL: 60, Fleet: true, ServerID: "one", RouteID: "route", CreatedAt: time.Now()}
		row.ID = Receipt(row).Key()
		check := func(want string) {
			t.Helper()
			if err := db.View(ctx, func(tx *store.Tx) error { var e error; row, e = tx.CloudflareRecordByID(ctx, row.ID); return e }); err != nil || row.State != want {
				t.Fatalf("receipt %q, want %q: %v", row.State, want, err)
			}
		}
		j := Journal{DB: db, Zone: z, Provider: row.Provider}
		for _, tt := range []struct{ goal, pending, final string }{{dnswork.Publish, store.DNSWriting, store.CloudflarePublished}, {dnswork.Withdraw, store.CloudflareWithdrawing, store.CloudflareWithdrawn}} {
			j.API = expired
			if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: tt.goal}}); !errors.Is(err, store.ErrDNSLease) {
				t.Fatalf("expired writer: %v", err)
			}
			check(tt.pending)
			j.API = api
			if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Inspect}}); err != nil {
				t.Fatal(err)
			}
			check(tt.final)
		}
	})
}

func TestGuardedLeasesLeaveNoRows(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, location := storetest.Open(t, backend)
		primary, err := rfc2136test.Start("127.0.0.1:0", testZone)
		if err != nil {
			t.Fatal(err)
		}
		defer primary.Close()
		api := testRFC(t, primary.Addr)
		zones, err := api.Zones(ctx)
		if err != nil {
			t.Fatal(err)
		}
		z := zones[0]
		p := New(db, nil)
		p.GuardedFactories = map[string]func(Credentials) (Guarded, error){"rfc2136": func(Credentials) (Guarded, error) { return api, nil }}
		saved := Saved{ID: api.id, Name: "primary", Spec: &resourcev1.DnsProvider{Provider: "rfc2136", Zones: []string{z.Name}}}
		j := Journal{DB: db, API: api, Zone: z, Provider: saved.Name}
		row := store.CloudflareRecord{Provider: saved.Name, ProviderKind: "rfc2136", ZoneID: z.ID, Zone: z.Name, Name: "denied." + z.Name, Type: "A", Content: "192.0.2.1", TTL: 60, RouteID: "route", CreatedAt: time.Now()}
		row.ID = Receipt(row).Key()
		primary.Deny(row.Name, row.Type)
		storetest.Exec(t, location, "INSERT INTO dns_rrset_leases VALUES ('lost','zone','old','A','gone',1,0)")
		for range 20 {
			if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Publish}}); !errors.Is(err, ErrRefused) {
				t.Fatal(err)
			}
			if _, res := p.CheckGuarded(ctx, saved); res.Err != nil {
				t.Fatal(res.Err)
			}
		}
		if n := len(storetest.Dump(t, location)["dns_rrset_leases"]); n != 0 {
			t.Fatalf("%d leases left after refused writes and checks", n)
		}
	})
}

func wildcardPublish(t *testing.T, api Guarded, z Zone) {
	t.Helper()
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	j := Journal{DB: db, API: api, Zone: z, Provider: "primary"}
	name := strings.ToLower(rand.Text()) + ".wild." + z.Name
	row := store.CloudflareRecord{Provider: j.Provider, ProviderKind: "rfc2136", ZoneID: z.ID, Zone: z.Name, Name: name, Type: "A", Content: "192.0.2.12", TTL: 60, RouteID: "route", CreatedAt: time.Now()}
	row.ID = Receipt(row).Key()
	check := func(name, want string) {
		t.Helper()
		s, err := api.Read(ctx, z, name, "A")
		if err != nil || !slices.Equal(s.Values, []string{want}) {
			t.Fatalf("wildcard %s: %+v %v", name, s, err)
		}
	}
	check(name, "192.0.2.99")
	if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Publish}}); err != nil {
		t.Fatal(err)
	}
	check(name, row.Content)
	check("*.wild."+z.Name, "192.0.2.99")
	if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Remove}}); err != nil {
		t.Fatal(err)
	}
	check(name, "192.0.2.99")
	// An explicit record identical to the wildcard still blocks the atomic create.
	exact := Receipt(row)
	exact.Value = "192.0.2.99"
	if _, err := api.Create(ctx, z, exact, setKey(exact)); err != nil {
		t.Fatal(err)
	}
	if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Publish}}); err == nil {
		t.Fatal("published over the explicit record")
	}
	check(name, exact.Value)
	live, err := api.Read(ctx, z, name, "A")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Delete(ctx, z, exact, live, false); err != nil {
		t.Fatal(err)
	}
}

func TestGuardedRetryAndLateMarker(t *testing.T) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	primary, err := rfc2136test.Start("127.0.0.1:0", testZone)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	api := testRFC(t, primary.Addr)
	zs, err := api.Zones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	z := zs[0]
	for _, mode := range []string{"retry", "recheck", "drift"} {
		t.Run(mode, func(t *testing.T) {
			j := Journal{DB: db, API: cutOff{api, true}, Zone: z, Provider: "primary"}
			row := store.CloudflareRecord{Provider: j.Provider, ProviderKind: "rfc2136", ZoneID: z.ID, Zone: z.Name, Name: mode + "." + z.Name, Type: "A", Content: "192.0.2.2", TTL: 60, RouteID: "route", CreatedAt: time.Now()}
			row.ID = Receipt(row).Key()
			run := func(goal string) error { return j.Run(ctx, []dnswork.Intent{{Row: row, Goal: goal}}) }
			read := func() {
				t.Helper()
				if err := db.View(ctx, func(tx *store.Tx) error { var e error; row, e = tx.CloudflareRecordByID(ctx, row.ID); return e }); err != nil {
					t.Fatal(err)
				}
			}
			if err := run(dnswork.Publish); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			read()
			proof := marker(row)
			j.API = unreadableMarker{api}
			if err := run(dnswork.Inspect); err == nil || errors.Is(err, ErrUnsure) {
				t.Fatal(err)
			}
			read()
			if row.State != store.DNSWriting || row.CreateNonce != proof.Value {
				t.Fatal(row)
			}
			j.API = api
			if mode != "retry" {
				set, err := api.Read(ctx, z, proof.Name, proof.Type)
				if err != nil {
					t.Fatal(err)
				}
				if err := api.Delete(ctx, z, proof, set, false); err != nil {
					t.Fatal(err)
				}
				past := time.Now().Add(-3 * time.Minute)
				row.AttemptUntil = &past
				if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRecord(ctx, row) }); err != nil {
					t.Fatal(err)
				}
				if err := run(dnswork.Inspect); !errors.Is(err, ErrUnsure) {
					t.Fatal(err)
				}
				read()
				if row.State != store.DNSUnsure || row.CreateNonce != proof.Value {
					t.Fatal(row)
				}
				if _, err := api.Create(ctx, z, proof, setKey(proof)); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "drift" {
				var markers []store.CloudflareRecord
				if err := db.View(ctx, func(tx *store.Tx) error { var e error; markers, e = tx.DNSMarkers(ctx); return e }); err != nil || len(markers) != 1 {
					t.Fatal(markers, err)
				}
				if err := j.CheckMarker(ctx, markers[0]); err != nil {
					t.Fatal(err)
				}
			} else if err := run(dnswork.Recheck); err != nil {
				t.Fatal(err)
			}
			read()
			if row.State != store.CloudflarePublished || row.CreateNonce != "" {
				t.Fatal(row)
			}
			if set, err := api.Read(ctx, z, proof.Name, proof.Type); err != nil || len(set.Values) != 0 {
				t.Fatal(set, err)
			}
		})
	}
}

func wildcardTXT(t *testing.T, api Guarded, z Zone) {
	t.Helper()
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	j := Journal{DB: db, API: api, Zone: z, Provider: "primary"}
	row := store.CloudflareRecord{Provider: j.Provider, ProviderKind: "rfc2136", ZoneID: z.ID, Zone: z.Name, Name: "_acme-challenge." + z.Name, Type: "TXT", Content: "proof", TTL: 60, RouteID: "dns-01:proof", CreatedAt: time.Now()}
	row.ID = Receipt(row).Key()
	run := func(goal string) error { return j.Run(ctx, []dnswork.Intent{{Row: row, Goal: goal}}) }
	check := func(name, want string) {
		t.Helper()
		s, err := api.Read(ctx, z, name, "TXT")
		if err != nil || !slices.Equal(s.Values, []string{want}) {
			t.Fatalf("%s TXT: %+v %v", name, s, err)
		}
	}
	check(row.Name, "fallback")
	if err := run(dnswork.Publish); err != nil {
		t.Fatal(err)
	}
	check(row.Name, "proof")
	if err := run(dnswork.Remove); err != nil {
		t.Fatal(err)
	}
	check(row.Name, "fallback")
	check("*."+z.Name, "fallback")

	// A lost create with neither value nor marker must retire after the window.
	j.API = cutOff{api, false}
	if err := run(dnswork.Publish); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, row.ID)
		if err != nil {
			return err
		}
		past := time.Now().Add(-3 * time.Minute)
		row.AttemptUntil = &past
		return tx.PutCloudflareRecord(ctx, row)
	}); err != nil {
		t.Fatal(err)
	}
	j.API = api
	m := marker(row)
	if proof, err := api.Read(ctx, z, m.Name, m.Type); err != nil || len(proof.Values) != 0 {
		t.Fatalf("absent marker: %+v %v", proof, err)
	}
	if err := run(dnswork.Inspect); err != nil {
		t.Fatal(err)
	}
	if err := db.View(ctx, func(tx *store.Tx) error { _, e := tx.CloudflareRecordByID(ctx, row.ID); return e }); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("phantom marker held the receipt: %v", err)
	}
}

func wildcardCNAME(t *testing.T, api Guarded, z Zone) {
	t.Helper()
	ctx := t.Context()
	name := "owned.alias." + z.Name
	check := func() {
		t.Helper()
		live, err := api.Read(ctx, z, name, "CNAME")
		if err != nil || !live.PossibleWildcard || !slices.Equal(live.Values, []string{"target.example.net"}) {
			t.Fatal(live, err)
		}
	}
	check()
	id := Identity{Kind: "rfc2136", ZoneID: z.ID, Name: name, Type: "A", Value: "192.0.2.81", TTL: 60}
	if _, err := api.Create(ctx, z, id, setKey(id)); !errors.Is(err, ErrRRSetChanged) || !strings.Contains(err.Error(), "CNAME") || !strings.Contains(err.Error(), name) {
		t.Fatalf("CNAME refusal: %v", err)
	}
	check()
}
