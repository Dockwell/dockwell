// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/desectest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/dotest"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// TestEveryRequestIsGated: a deSEC or DigitalOcean client holds no way to
// send but its gate, the HTTP side refuses a request the gate didn't mark,
// and every request a fake received was counted, through zone and account
// discovery, token management, reads, writes, probes and drift's listing.
func TestEveryRequestIsGated(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[DeSEC](), reflect.TypeFor[DigitalOcean]()} {
		for i := range typ.NumField() {
			f := typ.Field(i)
			switch f.Type {
			case reflect.TypeFor[rest](), reflect.TypeFor[Doer](), reflect.TypeFor[*http.Client](), reflect.TypeFor[*Budget]():
				t.Fatalf("%s.%s can send around the gate", typ.Name(), f.Name)
			}
		}
	}
	if _, err := newRest(Endpoint{Base: "http://127.0.0.1:1"}, "", "test", "").do(t.Context(), http.MethodGet, "/", nil, nil); !errors.Is(err, errUngated) {
		t.Fatalf("an unmarked request went out: %v", err)
	}

	ctx := t.Context()
	db := testDB(t)
	d, dapi, _ := newDeSEC(t, db)
	z := zoneOf(t, d)
	if _, err := d.FindZones(ctx); err != nil {
		t.Fatal(err)
	}
	if res := d.Check(ctx, []Zone{z}); res.Err != nil {
		t.Fatal(res.Err)
	}
	id := Identity{Kind: "desec", ZoneID: z.ID, Name: "gate." + z.Name, Type: "A", Value: "192.0.2.1", TTL: 3600}
	if _, err := d.Create(ctx, z, id, setKey(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadZone(ctx, z); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(ctx, z, "none."+z.Name, "A"); err != nil {
		t.Fatal(err)
	}
	o, oapi := newDO(t, db)
	oz := zoneOf(t, o)
	if res := o.Check(ctx, []Zone{oz}); res.Err != nil {
		t.Fatal(res.Err)
	}
	if _, err := o.ReadZone(ctx, oz); err != nil {
		t.Fatal(err)
	}
	counted := func(l store.QuotaLimit) int {
		t.Helper()
		var n int
		if err := db.View(ctx, func(tx *store.Tx) error { var e error; n, e = tx.DNSQuotaUsed(ctx, time.Now(), l); return e }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// This deSEC token can't see its account, so every request counts in the pool.
	dapi.Lock()
	sent := dapi.Requests["acct-1"]
	dapi.Unlock()
	if got := counted(store.QuotaLimit{Scope: desecUnknown, Period: "day", Span: 24 * time.Hour}); got != sent || sent == 0 {
		t.Fatalf("deSEC received %d requests, the gate counted %d", sent, got)
	}
	oapi.Lock()
	osent := oapi.Requests[doToken]
	oapi.Unlock()
	if got := counted(store.QuotaLimit{Scope: doTokenClass + tokenScope(doToken), Period: "hour", Span: time.Hour}); got != osent || osent == 0 {
		t.Fatalf("DigitalOcean received %d requests, the gate counted %d", osent, got)
	}
}

// TestOpenGuardedNamesItsShare: a counted client opened at an entry point
// that named no share is refused in a test, so a forgotten entry point is
// found; one that named a share spends it.
func TestOpenGuardedNamesItsShare(t *testing.T) {
	db := testDB(t)
	p := New(db, nil)
	saved := Saved{ID: "dnp_x", Name: "desec", Spec: &resourcev1.DnsProvider{Provider: "desec", Zones: []string{restZone}, ApiToken: desecToken}}
	if _, err := p.OpenGuarded(t.Context(), saved); err == nil {
		t.Fatal("a counted client opened with no share")
	}
	g, err := p.OpenGuarded(WithShare(t.Context(), ShareKeeper), saved)
	if err != nil {
		t.Fatal(err)
	}
	if share := g.(*DeSEC).g.share; share != ShareKeeper {
		t.Fatalf("opened under %q", share)
	}
}

// M7 of the review: Postgres ran the dry check's cleanup in a read-only
// transaction, and read the error as "not spent".
func TestReviewDry(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		l := doLimits("dry")[1]
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.AddDNSQuota(ctx, time.Now(), l, l.Max) }); err != nil {
			t.Fatal(err)
		}
		until, err := (&Budget{DB: db}).Blocked(ctx, []store.QuotaLimit{l})
		if err != nil || until.IsZero() {
			t.Fatalf("a spent window read as open: %v, %v", until, err)
		}
	})
}

// H2: what a token spent before its account was known still counts for the
// account, once.
func TestReviewDiscovery(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	c, api, srv := newDeSEC(t, db)
	_ = zoneOf(t, c)
	if err := db.Update(ctx, func(tx *store.Tx) error {
		for p, n := range map[string]int{"day": 1997, "day:other": 497, "day:dns01": 100, "day:keeper": 400, "day:checks": 1000} {
			if err := tx.AddDNSQuota(ctx, time.Now(), limit(desecUnknown, desecAccountClass, p, 24*time.Hour, desecDayLimit), n); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// 1,999 spent under a token that couldn't see its account. A replacement
	// token for the same account can ask which account it is (the 2,000th),
	// and nothing more.
	api.Tokens["replacement"] = desectest.Token{ManageTokens: true, Account: "acct-1"}
	c = openDeSEC(t, db, srv, "replacement", restZone)
	api.Lock()
	sent := api.Requests["acct-1"]
	api.Unlock()
	_, err := c.Zones(ctx)
	api.Lock()
	after := api.Requests["acct-1"]
	api.Unlock()
	if !errors.Is(err, ErrBudget) || after-sent != 1 {
		t.Fatalf("sent %d after the account's day was spent: %v", after-sent, err)
	}
	if seen, err := c.account(ctx); err != nil || seen == "" {
		t.Fatalf("the account wasn't learned: %q %v", seen, err)
	}
}

// M5: after a restore, every window holds at least what pacing allows in the
// gap, bursts included.
func TestReviewBurst(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	b := &Budget{DB: testDB(t)}
	for _, kind := range []desecKind{desecRead, desecManage, desecWrite} {
		limits, err := b.desecLimits(ctx, "a", restZone, kind, ShareOther)
		if err != nil {
			t.Fatal(err)
		}
		restored := testDB(t)
		if err := restored.Update(ctx, func(tx *store.Tx) error { return ResumeBudgets(ctx, tx, now, now.Add(5*time.Second), 1) }); err != nil {
			t.Fatal(err)
		}
		if err := restored.View(ctx, func(tx *store.Tx) error {
			for _, l := range limits {
				n, e := tx.DNSQuotaUsed(ctx, now.Add(5*time.Second), l)
				if e != nil {
					return e
				}
				// Pacing lets a window take its whole limit in a burst, up to
				// eight a second for reads.
				want := min(l.Max, 8)
				if l.Scope == desecDomainClass+restZone {
					want = min(l.Max, 5) // one write a second for five seconds
				}
				if n < want {
					t.Errorf("%v %s: pacing allows %d in 5 s, restored only %d", kind, l.Period, want, n)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// M8: deSEC's 429 on account discovery is kept, and nothing else is sent.
func TestReview429(t *testing.T) {
	db := testDB(t)
	c, api, _ := newDeSEC(t, db)
	api.Throttle("account:acct-1", time.Hour)
	for range 2 {
		if _, err := c.Zones(t.Context()); !errors.Is(err, ErrBudget) {
			t.Fatalf("a 429 on discovery wasn't a spent budget: %v", err)
		}
	}
	api.Lock()
	defer api.Unlock()
	if api.Requests["acct-1"] != 1 {
		t.Fatalf("%d requests went to a refused account", api.Requests["acct-1"])
	}
}

// M9: one TTL holds for a set, so Dockwell refuses to change it where anyone
// else's value is in the set.
func TestReviewTTL(t *testing.T) {
	d, a, _ := newDeSEC(t, unpaced)
	o, f := newDO(t, unpaced)
	for _, tc := range []struct {
		g     Guarded
		owner owner
	}{{d, desecOwner{a}}, {o, doOwner{f}}} {
		z := zoneOf(t, tc.g)
		id := Identity{Kind: kindOf(tc.g), ZoneID: z.ID, Name: "www." + z.Name, Type: "A", Value: "192.0.2.1", TTL: 3600}
		id, err := tc.g.Create(t.Context(), z, id, setKey(id))
		if err != nil {
			t.Fatal(err)
		}
		tc.owner.add(id.Name, "A", 3600, "192.0.2.2")
		s, err := tc.g.Read(t.Context(), z, id.Name, "A")
		if err != nil {
			t.Fatal(err)
		}
		_, err = tc.g.SetTTL(t.Context(), z, id, 7200, s)
		after, _ := tc.g.Read(t.Context(), z, id.Name, "A")
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "share one TTL") || after.TTL != 3600 {
			t.Fatalf("%s: %v, %+v", id.Kind, err, after)
		}
	}
}

// L11: a client that writes no markers leaves no marker rows to check.
func TestReviewMarkerless(t *testing.T) {
	db := testDB(t)
	c, _ := newDO(t, unpaced)
	z := zoneOf(t, c)
	r := store.CloudflareRecord{Provider: "conn", ProviderKind: "digitalocean", ZoneID: z.ID, Zone: z.Name, Name: "a." + z.Name, Type: "A", Content: "192.0.2.1", TTL: 60, RouteID: "rte", CreatedAt: time.Now()}
	r.ID = Receipt(r).Key()
	j := Journal{DB: db, API: c, Zone: z, Provider: r.Provider}
	if err := j.Run(t.Context(), []dnswork.Intent{{Row: r, Goal: dnswork.Publish}}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		m, e := tx.DNSMarkers(t.Context())
		if len(m) > 0 {
			t.Errorf("markerless success left %d marker rows", len(m))
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
}

// H4: an owner's binary TXT beside a DNS-01 challenge goes back to deSEC byte
// for byte, through the challenge's write and its removal.
func TestReviewOwnerTXT(t *testing.T) {
	db := testDB(t)
	c, a, _ := newDeSEC(t, unpaced)
	z := zoneOf(t, c)
	const original = `"\255" "abc"`
	a.Put(z.Name, "_acme-challenge", "TXT", 3600, original)
	r := store.CloudflareRecord{Provider: "conn", ProviderKind: "desec", ZoneID: z.ID, Zone: z.Name, Name: "_acme-challenge." + z.Name, Type: "TXT", Content: "proof", TTL: 3600, RouteID: "dns-01:proof", CreatedAt: time.Now()}
	r.ID = Receipt(r).Key()
	j := Journal{DB: db, API: c, Zone: z, Provider: r.Provider}
	for _, goal := range []string{dnswork.Publish, dnswork.Remove} {
		if err := j.Run(t.Context(), []dnswork.Intent{{Row: r, Goal: goal}}); err != nil {
			t.Fatal(err)
		}
		if goal == dnswork.Publish {
			mid, _ := a.Get(z.Name, "_acme-challenge", "TXT")
			if !slices.Contains(mid.Records, original) || !slices.Contains(mid.Records, `"proof"`) {
				t.Fatalf("with the challenge: %v", mid.Records)
			}
		}
	}
	after, ok := a.Get(z.Name, "_acme-challenge", "TXT")
	if !ok || len(after.Records) != 1 || after.Records[0] != original {
		t.Fatalf("owner TXT changed from %s to %v", original, after.Records)
	}
}

// M6: a DigitalOcean write confirmed before the caller went away is kept as
// it landed, with its record ID.
func TestReviewPartialCancel(t *testing.T) {
	db := testDB(t)
	c, a := newDO(t, unpaced)
	z := zoneOf(t, c)
	row := func(name string) store.CloudflareRecord {
		r := store.CloudflareRecord{Provider: "conn", ProviderKind: "digitalocean", ZoneID: z.ID, Zone: z.Name, Name: name + "." + z.Name, Type: "A", Content: "192.0.2.1", TTL: 60, RouteID: "rte", CreatedAt: time.Now(), Fleet: true}
		r.ID = Receipt(r).Key()
		return r
	}
	first, second := row("first"), row("second")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The second create lands at the fake, and its answer never reaches the
	// client: the caller goes away first. The fake keeps the record either way,
	// so the client can't tell whether it landed.
	created := false
	a.AfterCreate = func(record dotest.Record) { created = created || record.Name == "second" }
	fake := c.g.http.client
	c.g.http.client = doerFunc(func(req *http.Request) (*http.Response, error) {
		res, err := fake.Do(req)
		a.Lock()
		lost := created
		a.Unlock()
		if err != nil || !lost {
			return res, err
		}
		_ = res.Body.Close()
		cancel()
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	j := Journal{DB: db, API: c, Zone: z, Provider: first.Provider}
	if err := j.Run(ctx, []dnswork.Intent{{Row: first, Goal: dnswork.Publish}, {Row: second, Goal: dnswork.Publish}}); err == nil {
		t.Fatal("the cancelled batch succeeded")
	}
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		got, e := tx.CloudflareRecordByID(t.Context(), first.ID)
		if got.State != store.CloudflarePublished || got.ProviderRecordID == "" {
			t.Errorf("the confirmed create is %s with ID %q", got.State, got.ProviderRecordID)
		}
		other, e2 := tx.CloudflareRecordByID(t.Context(), second.ID)
		if other.State != store.DNSWriting {
			t.Errorf("the unconfirmed create is %s, not writing", other.State)
		}
		return errors.Join(e, e2)
	}); err != nil {
		t.Fatal(err)
	}
}

// L12: counts no window can sum go in a bounded sweep, refusals that have
// ended and a restore's bound included; live ones stay.
func TestQuotaSweep(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		now := time.Now()
		old := now.Add(-store.QuotaKeep - time.Hour)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for i := range 5 {
				l := store.QuotaLimit{Scope: "desec:domain:gone" + string(rune('a'+i)), Period: "day", Span: 24 * time.Hour}
				if err := tx.AddDNSQuota(ctx, old, l, 1); err != nil {
					return err
				}
			}
			if err := tx.AddDNSQuota(ctx, old, store.QuotaLimit{Scope: desecAccountClass + "*", Period: "day", Span: 24 * time.Hour}, 9); err != nil {
				return err
			}
			if err := tx.BlockDNSQuota(ctx, "desec:account:x", now.Add(-time.Minute)); err != nil {
				return err
			}
			if err := tx.BlockDNSQuota(ctx, "desec:account:y", now.Add(time.Hour)); err != nil {
				return err
			}
			return tx.AddDNSQuota(ctx, now, store.QuotaLimit{Scope: "desec:domain:live", Period: "day", Span: 24 * time.Hour}, 1)
		}); err != nil {
			t.Fatal(err)
		}
		sweep := func(most int) int64 {
			t.Helper()
			var n int64
			if err := db.Update(ctx, func(tx *store.Tx) error { var e error; n, e = tx.SweepDNSQuota(ctx, now, most); return e }); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := sweep(3); n != 3 {
			t.Fatalf("a sweep of 3 took %d", n)
		}
		if n := sweep(100); n != 4 {
			t.Fatalf("the rest: %d", n)
		}
		var scopes []string
		if err := db.View(ctx, func(tx *store.Tx) error { var e error; scopes, e = tx.DNSQuotaScopes(ctx, ""); return e }); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(scopes, []string{"desec:account:y", "desec:domain:live"}) {
			t.Fatalf("left %v", scopes)
		}
	})
}
