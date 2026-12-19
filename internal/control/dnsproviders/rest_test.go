// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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

const (
	desecToken = "desec-test-token"
	doToken    = "do-test-token"
	restZone   = "fleet.example.org"
)

// owner edits records by hand at a fake, as someone at the provider would.
type owner interface {
	set(name, typ string, ttl int, values ...string)
	add(name, typ string, ttl int, value string)
	snapshot() string
}

type desecOwner struct{ api *desectest.API }

func (o desecOwner) set(name, typ string, ttl int, values ...string) {
	sub := strings.TrimSuffix(strings.TrimSuffix(name, restZone), ".")
	for i, v := range values {
		if typ == "TXT" {
			values[i] = strconv.Quote(v)
		}
	}
	o.api.Put(restZone, sub, typ, ttl, values...)
}

func (o desecOwner) add(name, typ string, ttl int, value string) {
	sub := strings.TrimSuffix(strings.TrimSuffix(name, restZone), ".")
	cur, _ := o.api.Get(restZone, sub, typ)
	o.api.Put(restZone, sub, typ, ttl, append(cur.Records, value)...)
}

func (o desecOwner) snapshot() string {
	o.api.Lock()
	defer o.api.Unlock()
	sets := slices.Clone(o.api.Domains[restZone].RRSets)
	slices.SortFunc(sets, func(a, b desectest.RRSet) int { return strings.Compare(a.Subname+a.Type, b.Subname+b.Type) })
	return fmt.Sprint(sets)
}

type doOwner struct{ api *dotest.API }

func (o doOwner) set(name, typ string, ttl int, values ...string) {
	sub := cmpOr(strings.TrimSuffix(strings.TrimSuffix(name, restZone), "."), "@")
	for _, r := range o.api.Records(restZone) {
		if r.Name == sub && r.Type == typ {
			o.api.Remove(restZone, r.ID)
		}
	}
	for _, v := range values {
		o.api.Add(restZone, dotest.Record{Type: typ, Name: sub, Data: v, TTL: ttl})
	}
}

func (o doOwner) add(name, typ string, ttl int, value string) {
	o.api.Add(restZone, dotest.Record{Type: typ, Name: cmpOr(strings.TrimSuffix(strings.TrimSuffix(name, restZone), "."), "@"), Data: value, TTL: ttl})
}

func (o doOwner) snapshot() string { return fmt.Sprint(o.api.Records(restZone)) }

func testDB(t *testing.T) *store.DB {
	t.Helper()
	db, _ := storetest.Open(t, store.SQLite)
	return db
}

// unpaced is a test client's budget where a test isn't about budgets: no
// count, so a suite of writes isn't paced at one a second.
var unpaced *store.DB

func newDeSEC(t *testing.T, db *store.DB, zones ...string) (*DeSEC, *desectest.API, *httptest.Server) {
	token := desecToken
	t.Helper()
	api := desectest.New(token, append([]string{restZone}, zones...)...)
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return openDeSEC(t, db, srv, token, append([]string{restZone}, zones...)...), api, srv
}

func openDeSEC(t *testing.T, db *store.DB, srv *httptest.Server, token string, zones ...string) *DeSEC {
	t.Helper()
	desecAccountCache.Lock()
	clear(desecAccountCache.m)
	desecAccountCache.Unlock()
	desecZoneCache.Lock()
	clear(desecZoneCache.m)
	desecZoneCache.Unlock()
	c, err := NewDeSEC(Credentials{ID: "dnp_desec", Spec: &resourcev1.DnsProvider{Provider: "desec", Zones: zones, ApiToken: token}}, Endpoint{Base: srv.URL + "/api/v1", Client: srv.Client()}, &Budget{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newDO(t *testing.T, db *store.DB) (*DigitalOcean, *dotest.API) {
	token := doToken
	t.Helper()
	api := dotest.New(token, restZone)
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	c, err := NewDigitalOcean(Credentials{ID: "dnp_do", Spec: &resourcev1.DnsProvider{Provider: "digitalocean", Zones: []string{restZone}, ApiToken: token}}, Endpoint{Base: srv.URL + "/v2", Client: srv.Client()}, &Budget{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	return c, api
}

func zoneOf(t *testing.T, g Guarded) Zone {
	t.Helper()
	zs, err := g.Zones(t.Context())
	if err != nil || len(zs) == 0 {
		t.Fatal(zs, err)
	}
	return zs[0]
}

// TestRESTProvidersConform runs slice 1's conformance suite, the
// interrupted create and the guard matrix on both fakes.
func TestRESTProvidersConform(t *testing.T) {
	t.Run("deSEC", func(t *testing.T) {
		c, api, _ := newDeSEC(t, unpaced)
		z := zoneOf(t, c)
		if z.ID != restZone || z.MinTTL != 3600 || !slices.Equal(z.Nameservers, DesecNameservers) {
			t.Fatalf("zone: %+v", z)
		}
		conformance(t, c, z)
		interruptedCreate(t, c, z)
		guardMatrix(t, c, z, desecOwner{api})
	})
	t.Run("DigitalOcean", func(t *testing.T) {
		c, api := newDO(t, unpaced)
		z := zoneOf(t, c)
		if z.MinTTL != dotest.MinTTL || len(z.Nameservers) != 3 {
			t.Fatalf("zone: %+v", z)
		}
		conformance(t, c, z)
		interruptedCreate(t, c, z)
		guardMatrix(t, c, z, doOwner{api})
	})
}

// staleRead answers Read with what the set was before someone changed it, as
// a read that raced a writer outside Dockwell.
type staleRead struct {
	Guarded
	stale map[string]RRSet
}

func (s staleRead) Read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	if set, ok := s.stale[name+" "+typ]; ok {
		return set, nil
	}
	return s.Guarded.Read(ctx, z, name, typ)
}

// guardMatrix is ADR 0143's matrix: create, TTL change, delete, keep-one and a
// batch, against Dockwell's value gone, its value or TTL edited, its record ID
// changed, a sibling added or removed between the read and the write, a record
// that isn't Dockwell's, and a value put back by someone else after a
// withdrawal. Each case asserts the receipt afterwards, and that nothing
// Dockwell didn't make was written or deleted.
func guardMatrix(t *testing.T, g Guarded, z Zone, o owner) {
	ctx := t.Context()
	db := testDB(t)
	kind := kindOf(g)
	ttl := max(60, z.MinTTL)
	j := Journal{DB: db, API: g, Zone: z, Provider: "conn"}
	row := func(name, value string) store.CloudflareRecord {
		r := store.CloudflareRecord{Provider: "conn", ProviderKind: kind, ZoneID: z.ID, Zone: z.Name, Name: name + "." + z.Name, Type: "A", Content: value, TTL: ttl, Fleet: true, ServerID: "srv_" + value, RouteID: "rte", CreatedAt: time.Now()}
		r.ID = Receipt(r).Key()
		return r
	}
	state := func(r store.CloudflareRecord) string {
		t.Helper()
		var got store.CloudflareRecord
		err := db.View(ctx, func(tx *store.Tx) error { var e error; got, e = tx.CloudflareRecordByID(ctx, r.ID); return e })
		if errors.Is(err, store.ErrNotFound) {
			return "none"
		}
		if err != nil {
			t.Fatal(err)
		}
		return got.State
	}
	run := func(r store.CloudflareRecord, goal string, keepOne bool) error {
		return j.Run(ctx, []dnswork.Intent{{Row: r, Goal: goal, KeepOne: keepOne}})
	}
	publish := func(r store.CloudflareRecord) {
		t.Helper()
		if err := run(r, dnswork.Publish, false); err != nil {
			t.Fatal(err)
		}
		if s := state(r); s != store.CloudflarePublished {
			t.Fatalf("published receipt %q", s)
		}
	}
	unchanged := func(before string) {
		t.Helper()
		if after := o.snapshot(); after != before {
			t.Fatalf("records changed:\n%s\n%s", before, after)
		}
	}

	t.Run("value gone", func(t *testing.T) {
		r := row("gone", "192.0.2.21")
		publish(r)
		o.set(r.Name, "A", ttl)
		before := o.snapshot()
		if err := run(r, dnswork.Withdraw, false); !errors.Is(err, ErrNotOurs) || state(r) != store.CloudflareChanged {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
	})
	t.Run("TTL edited", func(t *testing.T) {
		r := row("ttl", "192.0.2.22")
		publish(r)
		o.set(r.Name, "A", ttl+60, r.Content)
		before := o.snapshot()
		if err := run(r, dnswork.Withdraw, false); !errors.Is(err, ErrNotOurs) || state(r) != store.CloudflareChanged {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
	})
	t.Run("value edited", func(t *testing.T) {
		r := row("edit", "192.0.2.23")
		publish(r)
		o.set(r.Name, "A", ttl, "192.0.2.99")
		before := o.snapshot()
		if err := run(r, dnswork.Withdraw, false); !errors.Is(err, ErrNotOurs) || state(r) != store.CloudflareChanged {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
	})
	if kind == "digitalocean" {
		t.Run("record ID changed", func(t *testing.T) {
			r := row("rid", "192.0.2.24")
			publish(r)
			// Deleted and made again by hand: the same value and TTL, a new ID.
			o.set(r.Name, "A", ttl, r.Content)
			before := o.snapshot()
			if err := run(r, dnswork.Withdraw, false); !errors.Is(err, ErrNotOurs) || state(r) != store.CloudflareChanged {
				t.Fatalf("%v %s", err, state(r))
			}
			unchanged(before)
		})
	}
	t.Run("sibling added between read and write", func(t *testing.T) {
		r := row("race", "192.0.2.25")
		publish(r)
		live, err := g.Read(ctx, z, r.Name, "A")
		if err != nil {
			t.Fatal(err)
		}
		o.add(r.Name, "A", ttl, "192.0.2.26")
		before := o.snapshot()
		stale := staleRead{g, map[string]RRSet{r.Name + " A": live}}
		j2 := j
		j2.API = stale
		if err := j2.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Withdraw}}); !errors.Is(err, ErrRRSetChanged) || state(r) != store.CloudflarePublished {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
	})
	t.Run("sibling removed between read and write", func(t *testing.T) {
		r := row("race2", "192.0.2.32")
		publish(r)
		o.add(r.Name, "A", ttl, "192.0.2.33")
		live, err := g.Read(ctx, z, r.Name, "A")
		if err != nil {
			t.Fatal(err)
		}
		cur, _ := g.Read(ctx, z, r.Name, "A")
		sib := Identity{Kind: kind, ZoneID: z.ID, Name: r.Name, Type: "A", Value: "192.0.2.33", TTL: ttl, ProviderID: cur.IDs["192.0.2.33"]}
		if err := g.Delete(ctx, z, sib, cur, false); err != nil {
			t.Fatal(err)
		}
		before := o.snapshot()
		j2 := j
		j2.API = staleRead{g, map[string]RRSet{r.Name + " A": live}}
		if err := j2.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Withdraw}}); !errors.Is(err, ErrRRSetChanged) || state(r) != store.CloudflarePublished {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
	})
	t.Run("record not Dockwell's", func(t *testing.T) {
		r := row("foreign", "192.0.2.27")
		o.set(r.Name, "A", ttl, r.Content)
		before := o.snapshot()
		if err := run(r, dnswork.Publish, false); !errors.Is(err, ErrNotOurs) || state(r) != "none" {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
	})
	t.Run("value put back after a withdrawal", func(t *testing.T) {
		r := row("back", "192.0.2.28")
		publish(r)
		if err := run(r, dnswork.Withdraw, false); err != nil || state(r) != store.CloudflareWithdrawn {
			t.Fatalf("%v %s", err, state(r))
		}
		o.set(r.Name, "A", ttl, r.Content)
		before := o.snapshot()
		if err := run(r, dnswork.Publish, false); !errors.Is(err, ErrNotOurs) || state(r) != store.CloudflareWithdrawn {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
	})
	t.Run("keep one", func(t *testing.T) {
		r := row("last", "192.0.2.29")
		publish(r)
		before := o.snapshot()
		if err := run(r, dnswork.Withdraw, true); !errors.Is(err, ErrLastLiveRecord) || state(r) != store.CloudflarePublished {
			t.Fatalf("%v %s", err, state(r))
		}
		unchanged(before)
		if err := run(r, dnswork.Remove, false); err != nil || state(r) != "none" {
			t.Fatalf("%v %s", err, state(r))
		}
	})
	t.Run("batch and TTL change", func(t *testing.T) {
		a, b := row("batch-a", "192.0.2.30"), row("batch-b", "192.0.2.31")
		if err := j.Run(ctx, []dnswork.Intent{{Row: a, Goal: dnswork.Publish}, {Row: b, Goal: dnswork.Publish}}); err != nil {
			t.Fatal(err)
		}
		if state(a) != store.CloudflarePublished || state(b) != store.CloudflarePublished {
			t.Fatal(state(a), state(b))
		}
		var got store.CloudflareRecord
		if err := db.View(ctx, func(tx *store.Tx) error { var e error; got, e = tx.CloudflareRecordByID(ctx, a.ID); return e }); err != nil {
			t.Fatal(err)
		}
		live, err := g.Read(ctx, z, a.Name, "A")
		if err != nil || !live.Holds(Receipt(got)) {
			t.Fatalf("receipt doesn't hold: %+v %+v %v", got, live, err)
		}
		if kind == "digitalocean" && got.ProviderRecordID == "" {
			t.Fatal("the receipt didn't keep DigitalOcean's record ID")
		}
		moved, err := g.SetTTL(ctx, z, Receipt(got), ttl+60, live)
		if err != nil {
			t.Fatal(err)
		}
		if l, _ := g.Read(ctx, z, a.Name, "A"); !l.Holds(moved) {
			t.Fatalf("TTL change: %+v", l)
		}
	})
}

func TestDeSECZonesPagesAndRestrictedTokens(t *testing.T) {
	db := testDB(t)
	c, api, srv := newDeSEC(t, unpaced, "a.example.org", "b.example.org", "c.example.org", "d.example.org")
	api.PageSize = 2
	api.Domains["c.example.org"].MinimumTTL = 60
	zs, err := c.Zones(t.Context())
	if err != nil || len(zs) != 5 {
		t.Fatal(zs, err)
	}
	if i := slices.IndexFunc(zs, func(z Zone) bool { return z.Name == "c.example.org" }); zs[i].MinTTL != 60 {
		t.Fatal(zs[i])
	}
	// A token restricted by policies: deSEC doesn't say whether it may list
	// domains. Both ways work.
	restricted := desectest.Token{Account: "acct-1", Policies: []desectest.Policy{
		{Write: false},
		{Domain: desectest.Str(restZone), Type: desectest.Str("A"), Write: true},
		{Domain: desectest.Str(restZone), Type: desectest.Str("AAAA"), Write: true},
		{Domain: desectest.Str(restZone), Type: desectest.Str("TXT"), Write: true},
	}}
	for _, list := range []bool{true, false} {
		restricted.ListDomains = list
		api.Tokens["restricted"] = restricted
		r := openDeSEC(t, db, srv, "restricted", restZone)
		zs, err := r.Zones(t.Context())
		if err != nil || len(zs) != 1 || zs[0].MinTTL != 3600 {
			t.Fatalf("list=%t: %+v %v", list, zs, err)
		}
		res := r.Check(t.Context(), zs)
		if res.Err != nil || res.Checks[0].State != Lacks || !slices.ContainsFunc(res.Checks, func(s Scope) bool {
			return s.Type == "TXT" && s.Operation == "add" && s.NameScope == "random" && s.State == Has
		}) {
			t.Fatalf("restricted check: %+v", res)
		}
	}
	// A token that can make tokens is found, and its account is seen.
	api.Tokens["manager"] = desectest.Token{Account: "acct-1", ManageTokens: true}
	m := openDeSEC(t, db, srv, "manager", restZone)
	if res := m.Check(t.Context(), []Zone{zoneOf(t, m)}); res.Err != nil || res.Checks[0].State != Has {
		t.Fatalf("manager: %+v", res)
	}
	if seen, err := m.account(t.Context()); err != nil || seen == "" {
		t.Fatal("a token-managing token's account wasn't seen", err)
	}
	if seen, err := c.account(t.Context()); err != nil || seen != "" {
		t.Fatal("a token that can't read its account was given one", seen, err)
	}
}

func TestDeSECPoliciesAndBulkAtomicity(t *testing.T) {
	c, api, _ := newDeSEC(t, unpaced)
	ctx := t.Context()
	z := zoneOf(t, c)
	a := Identity{Kind: "desec", ZoneID: z.ID, Name: "one." + z.Name, Type: "A", Value: "192.0.2.1", TTL: 3600}
	b := Identity{Kind: "desec", ZoneID: z.ID, Name: "_x." + z.Name, Type: "TXT", Value: "two", TTL: 3600}
	tok := api.Tokens[desecToken]
	tok.Policies = []desectest.Policy{{Write: true}, {Domain: desectest.Str(restZone), Subname: desectest.Str("_x"), Write: false}}
	api.Tokens[desecToken] = tok
	before := desecOwner{api}.snapshot()
	err := c.Apply(ctx, z, []Change{{Operation: AddValue, Identity: a, Expect: setKey(a)}, {Operation: AddValue, Identity: b, Expect: setKey(b)}})
	if !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	if after := (desecOwner{api}).snapshot(); after != before {
		t.Fatal("a refused bulk PATCH changed records")
	}
	// minimum_ttl: below the floor is refused before anything is sent.
	writes := api.Writes[restZone]
	low := a
	low.TTL = 60
	if _, err := c.Create(ctx, z, low, setKey(low)); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "3600") || api.Writes[restZone] != writes {
		t.Fatal(err)
	}
	// Dockwell writes only TXT values that need no escape, and they round-trip.
	tok.Policies = nil
	api.Tokens[desecToken] = tok
	for _, v := range []string{`say "hi"`, `back\slash`, "x\x01y", "x"} {
		id := b
		id.Name = "_q" + strconv.Itoa(len(v)) + "." + z.Name
		id.Value = v
		_, err := c.Create(ctx, z, id, setKey(id))
		if v != "x" {
			if !errors.Is(err, ErrNotOurs) {
				t.Fatalf("%q: a value needing an escape was written: %v", v, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if s, err := c.Read(ctx, z, id.Name, "TXT"); err != nil || !s.Holds(id) {
			t.Fatalf("%q: %+v %v", v, s, err)
		}
	}
}

func TestDeSECTooManyRequests(t *testing.T) {
	db := testDB(t)
	c, api, _ := newDeSEC(t, db)
	ctx := t.Context()
	z := zoneOf(t, c)
	id := Identity{Kind: "desec", ZoneID: z.ID, Name: "www." + z.Name, Type: "A", Value: "192.0.2.1", TTL: 3600}
	// A write's 429 doesn't say whether the domain's limit or the account's was
	// hit, so it holds both: neither another write nor a read goes out.
	api.Throttle("domain:"+restZone, time.Hour)
	var spent *BudgetError
	if _, err := c.Create(ctx, z, id, setKey(id)); !errors.As(err, &spent) || !spent.Refused || spent.Until.Before(time.Now().Add(50*time.Minute)) {
		t.Fatalf("first 429: %v", err)
	}
	api.Lock()
	sent := api.Requests["acct-1"]
	api.Unlock()
	if _, err := c.Create(ctx, z, id, setKey(id)); !errors.Is(err, ErrBudget) {
		t.Fatalf("Dockwell wrote where the provider had refused until later: %v", err)
	}
	if _, err := c.Read(ctx, z, id.Name, "A"); !errors.Is(err, ErrBudget) {
		t.Fatalf("Dockwell read through a write's 429: %v", err)
	}
	api.Lock()
	if api.Requests["acct-1"] != sent {
		t.Fatalf("%d requests went out after the 429", api.Requests["acct-1"]-sent)
	}
	api.Unlock()

	// A read's 429 holds the account: every request stops.
	c2, api2, _ := newDeSEC(t, testDB(t))
	z2 := zoneOf(t, c2)
	api2.Throttle("account:acct-1", 2*time.Hour)
	if _, err := c2.Read(ctx, z2, id.Name, "A"); !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
	api2.Lock()
	sent = api2.Requests["acct-1"]
	api2.Unlock()
	if _, err := c2.Read(ctx, z2, id.Name, "A"); !errors.Is(err, ErrBudget) {
		t.Fatal("Dockwell read through an account the provider had refused", err)
	}
	api2.Lock()
	defer api2.Unlock()
	if api2.Requests["acct-1"] != sent {
		t.Fatal("a request went to a refused account")
	}
}

func TestDigitalOceanPagesScopesAndLimits(t *testing.T) {
	db := testDB(t)
	c, api := newDO(t, db)
	ctx := t.Context()
	for i := range 250 {
		api.Domains[fmt.Sprintf("d%03d.example.net", i)] = nil
	}
	c.zones = []string{"d249.example.net", restZone}
	zs, err := c.Zones(ctx)
	if err != nil || len(zs) != 2 {
		t.Fatal(zs, err)
	}
	z := zs[1]
	for i := range 210 {
		api.Add(restZone, dotest.Record{Type: "A", Name: "many", Data: fmt.Sprintf("192.0.2.%d", i%250+1), TTL: 60 + i})
	}
	s, err := c.Read(ctx, z, "many."+z.Name, "A")
	if err != nil || len(s.Values) != 210 || s.TTL != -1 {
		t.Fatalf("pages: %d %d %v", len(s.Values), s.TTL, err)
	}
	// Scopes: domain:update creates, changes and deletes records, as
	// DigitalOcean's spec has it; a delete is checked before anything is written.
	before := doOwner{api}.snapshot()
	for _, tc := range []struct {
		scopes      []string
		add, update Have
		del         Have
	}{
		// The token the sheet asks for, through the whole probe.
		{[]string{"domain:read", "domain:update"}, Has, Has, Has},
		{[]string{"domain:read", "domain:create", "domain:delete"}, Has, Lacks, Has},
		{[]string{"domain:read", "domain:create"}, Unknown, Unknown, Lacks},
		{[]string{"domain:read", "domain:delete"}, Lacks, Lacks, Has},
	} {
		api.Tokens[doToken] = dotest.Token{Scopes: tc.scopes}
		res := c.Check(ctx, []Zone{z})
		if res.Err != nil {
			t.Fatal(tc.scopes, res.Err)
		}
		got := func(op, scope string) Have {
			i := slices.IndexFunc(res.Checks, func(s Scope) bool { return s.Type == "A" && s.Operation == op && s.NameScope == scope })
			return res.Checks[i].State
		}
		if got("add", HostScope) != tc.add || got("update", HostScope) != tc.update || got("delete", "random") != tc.del {
			t.Fatalf("%v: %+v", tc.scopes, res.Checks)
		}
		if after := (doOwner{api}).snapshot(); after != before {
			t.Fatalf("%v: the check left records changed", tc.scopes)
		}
	}
	api.Tokens[doToken] = dotest.ReadUpdate
	// 429: Dockwell keeps the reset, and sends nothing to that token until then.
	api.Throttle(doToken, 30*time.Minute)
	if _, err := c.Read(ctx, z, z.Name, "A"); !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
	sent := api.Requests[doToken]
	if _, err := c.Read(ctx, z, z.Name, "A"); !errors.Is(err, ErrBudget) || api.Requests[doToken] != sent {
		t.Fatal("Dockwell read through a refused token", err)
	}
}

// TestProbesCantDelete runs each provider's check while the owner's records
// sit at the apex and at every name a probe could touch, and asserts every one
// of them is as it was.
func TestProbesCantDelete(t *testing.T) {
	label := "_dockwell-check-taken"
	for _, tc := range []struct {
		name  string
		open  func(*testing.T) (probingClient, owner)
		probe func(Guarded) Guarded
	}{
		{"deSEC", func(t *testing.T) (probingClient, owner) {
			c, api, _ := newDeSEC(t, unpaced)
			return c, desecOwner{api}
		}, nil},
		{"DigitalOcean", func(t *testing.T) (probingClient, owner) {
			c, api := newDO(t, unpaced)
			return c, doOwner{api}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, o := tc.open(t)
			z := zoneOf(t, c)
			for _, typ := range []string{"A", "AAAA", "TXT"} {
				v := map[string]string{"A": "192.0.2.80", "AAAA": "2001:db8::80", "TXT": "owner"}[typ]
				o.set(z.Name, typ, 3600, v)
				o.set(label+"."+z.Name, typ, 3600, v)
			}
			before := o.snapshot()
			// The probe name is taken: the create's guard refuses, and the
			// check can't delete what it didn't make.
			res := c.withProbe(label).Check(t.Context(), []Zone{z})
			if after := o.snapshot(); after != before {
				t.Fatalf("the check changed the owner's records:\n%s\n%s", before, after)
			}
			if res.Err == nil && slices.ContainsFunc(res.Checks, func(s Scope) bool { return s.NameScope == "random" && s.Operation == "add" && s.State == Has }) {
				t.Fatalf("a taken name proved a write: %+v", res.Checks)
			}
		})
	}
}

func TestBudgetsAcrossRestartAndRestore(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		b := &Budget{DB: db, Now: func() time.Time { return now }}
		writes, err := b.desecLimits(ctx, "acctA", restZone, desecWrite, ShareOther)
		if err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if err := b.Spend(ctx, "deSEC", restZone, writes); err != nil {
				t.Fatal(err)
			}
			now = now.Add(5 * time.Second)
		}
		day := limit(desecDomainClass+restZone, desecDomainClass, "day", 24*time.Hour, desecWritePerDay)
		used := func(db *store.DB, l store.QuotaLimit) int {
			t.Helper()
			var n int
			if err := db.View(ctx, func(tx *store.Tx) error { var e error; n, e = tx.DNSQuotaUsed(ctx, now, l); return e }); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := used(db, day); n != 5 {
			t.Fatal(n)
		}
		// A restart: a new budget over the same store keeps what was spent.
		again := &Budget{DB: db, Now: func() time.Time { return now }}
		if n := used(again.DB, day); n != 5 {
			t.Fatal("restart lost counts", n)
		}
		// A restore: the snapshot's counts, plus the most the older copy's own
		// pacing could have sent since it was taken.
		if backend != store.SQLite {
			return
		}
		path := filepath.Join(t.TempDir(), "snap.db")
		if _, err := db.SnapshotControl(ctx, path); err != nil {
			t.Fatal(err)
		}
		taken := now
		if err := store.HoldDNSInSnapshot(ctx, path, taken); err != nil {
			t.Fatal(err)
		}
		restored, err := store.OpenExisting(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer restored.Close()
		now = now.Add(10 * time.Minute)
		if err := restored.Update(ctx, func(tx *store.Tx) error {
			since, err := tx.DNSHeldSince(ctx)
			if err != nil || !since.Equal(taken) {
				return fmt.Errorf("held since %v: %w", since, err)
			}
			if err := ResumeBudgets(ctx, tx, since, now, 1); err != nil {
				return err
			}
			return tx.ResumeDNSWork(ctx)
		}); err != nil {
			t.Fatal(err)
		}
		// Ten minutes of one domain's writes: its hour's 100 at most, on top of the 5.
		if n := used(restored, day); n < 5+desecWritePerHour {
			t.Fatalf("restored day window %d, below what could have been spent", n)
		}
		hour := limit(desecDomainClass+restZone, desecDomainClass, "hour", time.Hour, desecWritePerHour)
		if n := used(restored, hour); n < desecWritePerHour {
			t.Fatalf("restored hour window %d, below its cap", n)
		}
		rb := &Budget{DB: restored, Now: func() time.Time { return now }}
		var spent *BudgetError
		if err := rb.Spend(ctx, "deSEC", restZone, writes); !errors.As(err, &spent) {
			t.Fatal("a write went through a window the older copy could have spent", err)
		}
	})
}

func TestBudgetUnknownAccountAndShares(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	c, api, _ := newDeSEC(t, db)
	z := zoneOf(t, c)
	now := time.Now()
	// Account A, which another token can see, spent its day.
	if err := db.Update(ctx, func(tx *store.Tx) error {
		return tx.AddDNSQuota(ctx, now, limit(desecAccountClass+"acctA", desecAccountClass, "day", 24*time.Hour, desecDayLimit), desecDayLimit)
	}); err != nil {
		t.Fatal(err)
	}
	// This token can't see its account, so it may be account A's.
	sent := api.Requests["acct-1"]
	var spent *BudgetError
	if _, err := c.Read(ctx, z, z.Name, "A"); !errors.As(err, &spent) || spent.Refused {
		t.Fatalf("unknown-account token read through a spent known account: %v", err)
	}
	if api.Requests["acct-1"] != sent {
		t.Fatal("request sent")
	}
	// Drift stops at its 800, and live checks go on from the checks' share.
	db2 := testDB(t)
	b := &Budget{DB: db2}
	acct := desecAccountClass + "acctB"
	if err := db2.Update(ctx, func(tx *store.Tx) error {
		return tx.AddDNSQuota(ctx, time.Now(), limit(acct, desecAccountClass, "day:drift", 24*time.Hour, desecDriftShare), desecDriftShare)
	}); err != nil {
		t.Fatal(err)
	}
	drift, _ := b.desecLimits(ctx, "acctB", "", desecRead, ShareDrift)
	live, _ := b.desecLimits(ctx, "acctB", "", desecRead, ShareLive)
	if err := b.Spend(ctx, "deSEC", restZone, drift); !errors.Is(err, ErrBudget) {
		t.Fatal("drift beyond its share", err)
	}
	if err := b.Spend(ctx, "deSEC", restZone, live); err != nil {
		t.Fatal("live check refused", err)
	}
	// The split adds up to the day, and drift is paced to its share.
	if desecKeeperShare+desecDNS01Share+desecChecksShare+desecOtherShare != desecDayLimit || desecDriftShare >= desecChecksShare {
		t.Fatal("deSEC's day split")
	}
	if got := DesecDriftEvery(7); got < 12*time.Minute || got > 13*time.Minute {
		t.Fatal(got)
	}
	if DesecDriftEvery(1) != 5*time.Minute {
		t.Fatal("drift faster than 5 minutes")
	}
}

func TestBudgetPacesShortWindows(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	b := &Budget{DB: db, Now: func() time.Time { return now }}
	reads, _ := b.desecLimits(ctx, "acctC", "", desecRead, ShareOther)
	for i := range desecReadPerMinute {
		if err := b.Spend(ctx, "deSEC", restZone, reads); err != nil {
			t.Fatal(i, err)
		}
		now = now.Add(time.Second)
	}
	// The minute is spent: Dockwell waits for it rather than send a 41st, and
	// gives up only when the caller's deadline comes first.
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	var spent *BudgetError
	if err := b.Spend(short, "deSEC", restZone, reads); !errors.As(err, &spent) || spent.Refused {
		t.Fatal(err)
	}
	if reflect.TypeOf(spent).Kind() != reflect.Pointer {
		t.Fatal()
	}
}

// TestRestoreHoldsRESTWrites: after a restore, nothing is written at deSEC or
// DigitalOcean until an admin resumes, and reads go on.
func TestRestoreHoldsRESTWrites(t *testing.T) {
	ctx := t.Context()
	desec, dapi, _ := newDeSEC(t, unpaced)
	do, oapi := newDO(t, unpaced)
	for _, tc := range []struct {
		g      Guarded
		writes func() int
	}{
		{desec, func() int { dapi.Lock(); defer dapi.Unlock(); return dapi.Writes[restZone] }},
		{do, func() int { return len(oapi.Records(restZone)) }},
	} {
		db := testDB(t)
		z := zoneOf(t, tc.g)
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "dns_guarded_held", []byte("1")) }); err != nil {
			t.Fatal(err)
		}
		r := store.CloudflareRecord{Provider: "conn", ProviderKind: kindOf(tc.g), ZoneID: z.ID, Zone: z.Name, Name: "held." + z.Name, Type: "A", Content: "192.0.2.40", TTL: max(60, z.MinTTL), RouteID: "rte", CreatedAt: time.Now()}
		r.ID = Receipt(r).Key()
		before := tc.writes()
		j := Journal{DB: db, API: tc.g, Zone: z, Provider: "conn"}
		if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Publish}}); !errors.Is(err, store.ErrDNSHeld) || tc.writes() != before {
			t.Fatalf("%s wrote while held: %v", kindOf(tc.g), err)
		}
		if _, err := tc.g.Read(ctx, z, r.Name, "A"); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.ResumeDNSWork(ctx) }); err != nil {
			t.Fatal(err)
		}
		if err := j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Publish}}); err != nil {
			t.Fatal(err)
		}
	}
}
