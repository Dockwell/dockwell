// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/route53test"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type routeOwner struct{ *route53test.API }

func (o routeOwner) set(name, typ string, ttl int, values ...string) {
	o.Put(route53test.Set{Name: name, Type: typ, TTL: ttl, Values: values})
}

func (o routeOwner) add(name, typ string, ttl int, value string) {
	o.set(name, typ, ttl, append(slices.Clone(o.Records()[name+" "+typ].Values), value)...)
}
func (o routeOwner) snapshot() string { return fmt.Sprint(o.Records()) }

func routeSpec(key string) *resourcev1.DnsProvider {
	return &resourcev1.DnsProvider{Provider: "route53", Zones: []string{restZone}, Route53: &resourcev1.DnsProviderRoute53{AccessKeyId: key, SecretAccessKey: "fake", HostedZoneIds: []string{route53test.ZoneID}}}
}

func routeServer(t *testing.T) (*route53test.API, Endpoint) {
	t.Helper()
	a := route53test.New(restZone)
	s := httptest.NewServer(a)
	t.Cleanup(s.Close)
	return a, Endpoint{Base: s.URL, Client: s.Client()}
}

func openRoute(t *testing.T, e Endpoint, b *Budget, key string) *Route53 {
	t.Helper()
	r, err := NewRoute53(t.Context(), Credentials{Spec: routeSpec(key)}, e, b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRoute53Conforms(t *testing.T) {
	a, e := routeServer(t)
	r := openRoute(t, e, &Budget{}, "KEY")
	z := zoneOf(t, r)
	if z.ID != route53test.ZoneID || !slices.Equal(z.Nameservers, []string{"ns1.example.org", "ns2.example.org"}) {
		t.Fatal(z)
	}
	conformance(t, r, z)
	interruptedCreate(t, r, z)
	guardMatrix(t, r, z, routeOwner{a})
}

func TestRoute53ExplicitCredentialsAndZones(t *testing.T) {
	ctx := t.Context()
	mod, err := os.ReadFile("../../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"config", "credentials"} {
		if strings.Contains(string(mod), "github.com/aws/aws-sdk-go-v2/"+path+" ") {
			t.Fatalf("ambient credential dependency %s", path)
		}
	}
	a, e := routeServer(t)
	for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_PROFILE", "AWS_EXECUTION_ENV", "AWS_LAMBDA_FUNCTION_NAME", "_X_AMZN_TRACE_ID"} {
		t.Setenv(key, "ambient")
	}
	for _, key := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_ROUTE_53", "AWS_ENDPOINT_URL_STS", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(key, e.Base+"/ambient")
	}
	for i := range 100 {
		a.AddZone(fmt.Sprintf("Z%d", i), fmt.Sprintf("%d.example.org", i), i == 3)
	}
	r := openRoute(t, e, &Budget{}, "KEY")
	zs, err := r.ListPublicZones(ctx)
	if err != nil || len(zs) != 100 || slices.ContainsFunc(zs, func(z Zone) bool { return z.ID == "Z3" }) {
		t.Fatalf("pagination: %d %v", len(zs), err)
	}
	a.Mu.Lock()
	if a.Ambient || !slices.Equal(a.Keys, []string{"KEY", "KEY", "KEY"}) {
		t.Errorf("ambient configuration on request: %v %v", a.Ambient, a.Keys)
	}
	a.Mu.Unlock()
	r = openRoute(t, e, &Budget{}, "RESTRICTED")
	if _, err = r.ListPublicZones(ctx); !errors.Is(err, ErrZonesUnlisted) {
		t.Fatal(err)
	}
	z := zoneOf(t, r)
	if z.Name != restZone {
		t.Fatal(z)
	}
	r.ids = []string{"Z3"}
	if _, err = r.Zones(ctx); err == nil {
		t.Fatal("private zone connected by ID")
	}
}

func TestRoute53ScopeAndRoot(t *testing.T) {
	ctx := t.Context()
	db := testDB(t)
	p := New(db, nil)
	a, e := routeServer(t)
	p.Endpoints = map[string]Endpoint{"route53": e}
	s := Saved{Name: "aws", ID: "dnp_test", Spec: routeSpec("ROOT")}
	_, result := p.CheckGuarded(ctx, s)
	if !errors.Is(result.Err, ErrBadToken) || !strings.Contains(p.makesTokensReason(ctx, &s), "root key") {
		t.Fatal(result)
	}
	if err := p.VerifyReceipts(ctx, s, nil, true); !errors.Is(err, ErrBadToken) {
		t.Fatal("a plan accepted root", err)
	}
	a.Mu.Lock()
	if len(a.Requests) != 2 || a.Requests[0] != "POST /" || a.Requests[1] != "POST /" {
		t.Errorf("root reached Route 53: %v", a.Requests)
	}
	a.Mu.Unlock()
	s.Spec = routeSpec("KEY")
	_, result = p.CheckGuarded(ctx, s)
	if result.Err != nil || p.makesTokensReason(ctx, &s) != "" {
		t.Fatal(result)
	}
	if len(a.Records()) > 0 {
		t.Fatal("probe leaked a record")
	}
	if err := db.View(ctx, func(tx *store.Tx) error {
		arn, err := tx.DNSPrincipal(ctx, s.ID, dnsprovider.CredentialFingerprint(s.Spec))
		if !strings.HasSuffix(arn, ":user/dockwell") {
			t.Error(arn)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	a.Mu.Lock()
	defer a.Mu.Unlock()
	if a.Batches != 2 || !slices.Contains(a.Requests, "GET /2013-04-01/hostedzone/ZDOCKWELL/rrset?maxitems=1") {
		t.Fatal(a.Batches, a.Requests)
	}
}

func TestRoute53ProbeCannotDelete(t *testing.T) {
	if route53BatchProbe {
		t.Fatal("ADR 0143 section 10 requires the manual AWS check first")
	}
	ctx := t.Context()
	a, e := routeServer(t)
	r := openRoute(t, e, &Budget{}, "KEY")
	z := zoneOf(t, r)
	r.probeName = func() string { return "_dockwell-check-occupied" }
	name := r.nextProbe() + "." + z.Name
	o := routeOwner{a}
	o.set(name, "TXT", 60, `"absent"`)
	o.set(name, "A", 60, "192.0.2.1")
	o.set(name, "AAAA", 60, "2001:db8::1")
	before := o.snapshot()
	if res := r.Check(ctx, []Zone{z}); res.Err == nil {
		t.Fatal("probe took an occupied name")
	}
	if have, err := r.batchProbe(ctx, z, name); err != nil || have != Has {
		t.Fatal(have, err)
	}
	a.Mu.Lock()
	a.DenyType = "AAAA"
	a.Mu.Unlock()
	if have, err := r.batchProbe(ctx, z, name); err != nil || have != Lacks {
		t.Fatal(have, err)
	}
	if o.snapshot() != before {
		t.Fatal("probe changed owner records")
	}
}

func TestRoute53Gate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		a, e := routeServer(t)
		now := time.Now()
		b := &Budget{DB: db, Now: func() time.Time { return now }}
		first := openRoute(t, e, b, "KEY")
		second := openRoute(t, e, b, "OTHER")
		z := zoneOf(t, first)
		a.Mu.Lock()
		a.FailNext = "PriorRequestNotComplete"
		a.Mu.Unlock()
		id := Identity{Kind: "route53", ZoneID: z.ID, Name: "www." + z.Name, Type: "A", Value: "192.0.2.11", TTL: 60}
		start := time.Now()
		if _, err := first.Create(ctx, z, id, setKey(id)); err != nil || time.Since(start) < time.Second {
			t.Fatal("pending change retry", err)
		}
		a.Mu.Lock()
		a.FailNext = "Throttling"
		a.Mu.Unlock()
		if _, err := second.Read(ctx, z, id.Name, id.Type); !errors.Is(err, ErrBudget) {
			t.Fatal(err)
		}
		if _, err := first.Read(ctx, z, id.Name, id.Type); !errors.Is(err, ErrBudget) {
			t.Fatal("other key ignored throttle", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			n := 0
			for _, scope := range []string{"sts:identity:" + dnsprovider.CredentialFingerprint(routeSpec("KEY")), "sts:identity:" + dnsprovider.CredentialFingerprint(routeSpec("OTHER")), route53AccountClass + route53test.Account} {
				count, err := tx.DNSQuotaUsed(ctx, now, store.QuotaLimit{Scope: scope, Period: "second", Span: time.Second})
				if err != nil {
					return err
				}
				n += count
			}
			a.Mu.Lock()
			defer a.Mu.Unlock()
			if n != len(a.Requests) || n != 6 {
				t.Errorf("gate counted %d, fake received %v", n, a.Requests)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Minute)
		a.Mu.Lock()
		a.FailNext = "429"
		a.Mu.Unlock()
		if _, err := first.Zones(ctx); !errors.Is(err, ErrBudget) {
			t.Fatal(err)
		}
		if _, err := second.Zones(ctx); !errors.Is(err, ErrBudget) {
			t.Fatal("other key ignored 429", err)
		}
	})
}

func TestRoute53PacingAndRestore(t *testing.T) {
	ctx := t.Context()
	db := testDB(t)
	_, e := routeServer(t)
	b := &Budget{DB: db}
	first := openRoute(t, e, b, "KEY")
	second := openRoute(t, e, b, "OTHER")
	start := time.Now()
	for _, r := range []*Route53{first, second, first, first, second} {
		zoneOf(t, r)
	}
	if time.Since(start) < time.Second {
		t.Fatal("five requests in a second across two keys")
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.PutSetting(ctx, "dns_guarded_held", []byte("1")); err != nil {
			return err
		}
		return ResumeBudgets(ctx, tx, time.Time{}, time.Now(), 0)
	}); err != nil {
		t.Fatal(err)
	}
	if until, err := b.Blocked(ctx, []store.QuotaLimit{limit("route53:account:another", route53AccountClass, "second", time.Second, 4)}); err != nil || !until.After(time.Now()) {
		t.Fatal("restore forgot the account window", until, err)
	}
	p := New(db, nil)
	p.Endpoints = map[string]Endpoint{"route53": e}
	_, result := p.CheckGuarded(ctx, Saved{Name: "aws", Spec: routeSpec("KEY")})
	if !errors.Is(result.Err, store.ErrDNSHeld) {
		t.Fatal(result.Err)
	}
}

func TestRoute53AtomicTTLAndTXT(t *testing.T) {
	ctx := t.Context()
	a, e := routeServer(t)
	r := openRoute(t, e, &Budget{}, "KEY")
	z := zoneOf(t, r)
	owner := routeOwner{a}
	name := "_acme-challenge." + z.Name
	owner.set(name, "TXT", 300, `"one" "two"`, `"quoted\"word"`)
	before := owner.snapshot()
	set, err := r.Read(ctx, z, name, "TXT")
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{Kind: "route53", ZoneID: z.ID, Name: name, Type: "TXT", TTL: 300, Value: "challenge"}
	if _, err = r.Create(ctx, z, id, set); err != nil {
		t.Fatal(err)
	}
	live, err := r.Read(ctx, z, name, "TXT")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Delete(ctx, z, id, live, false); err != nil || owner.snapshot() != before {
		t.Fatal("owner TXT changed", err, owner.snapshot())
	}
	id = Identity{Kind: "route53", ZoneID: z.ID, Name: "ttl." + z.Name, Type: "A", TTL: 60, Value: "192.0.2.1"}
	owner.set(id.Name, id.Type, id.TTL, id.Value)
	set, err = r.Read(ctx, z, id.Name, id.Type)
	if err != nil {
		t.Fatal(err)
	}
	owner.set(id.Name, id.Type, 120, id.Value)
	before = owner.snapshot()
	newID := id
	newID.Name = "other." + z.Name
	err = r.Apply(ctx, z, []Change{{Operation: AddValue, Identity: newID, Expect: setKey(newID)}, {Operation: RemoveValue, Identity: id, Expect: set}})
	if !errors.Is(err, ErrNotOurs) || owner.snapshot() != before {
		t.Fatal("a mismatched TTL didn't stop the whole batch", err, owner.snapshot())
	}
}

func TestRoute53ConcurrentDNS01(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		a, e := routeServer(t)
		r := openRoute(t, e, &Budget{}, "KEY")
		z := zoneOf(t, r)
		name := "_acme-challenge." + z.Name
		owner := routeOwner{a}
		owner.set(name, "TXT", 300, `"owner"`)
		j := Journal{DB: db, Provider: "aws", Zone: z, API: r}
		run := func(value, goal string) {
			t.Helper()
			row := store.CloudflareRecord{Provider: "aws", ProviderKind: "route53", ZoneID: z.ID, Zone: z.Name, Name: name, Type: "TXT", Content: value, TTL: 60, RouteID: "dns-01:" + value, CreatedAt: time.Now()}
			row.ID = Receipt(row).Key()
			if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: goal}}); err != nil {
				t.Fatal(err)
			}
		}
		run("first", dnswork.Publish)
		run("second", dnswork.Publish)
		if err := db.View(ctx, func(tx *store.Tx) error {
			rows, err := tx.CloudflareRecordsAll(ctx)
			if len(rows) != 2 || rows[0].Fleet || rows[1].Fleet {
				t.Errorf("wrong challenge receipts: %+v", rows)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		run("first", dnswork.Remove)
		if s, err := r.Read(ctx, z, name, "TXT"); err != nil || !slices.Equal(s.Values, []string{"owner", "second"}) {
			t.Fatal(s, err)
		}
		run("second", dnswork.Remove)
		if s, err := r.Read(ctx, z, name, "TXT"); err != nil || !slices.Equal(s.Values, []string{"owner"}) {
			t.Fatal(s, err)
		}
	})
}

func TestRoute53ExactAddress(t *testing.T) {
	ctx := t.Context()
	a, e := routeServer(t)
	r := openRoute(t, e, &Budget{}, "KEY")
	z := zoneOf(t, r)
	id := Identity{Kind: "route53", ZoneID: z.ID, Name: "www." + z.Name, Type: "AAAA", TTL: 60, Value: "2001:db8::2"}
	owner := routeOwner{a}
	owner.set(id.Name, id.Type, id.TTL, "2001:0db8::0001")
	before := owner.snapshot()
	set, err := r.Read(ctx, z, id.Name, id.Type)
	if err != nil || !slices.Equal(set.Values, []string{"2001:db8::1"}) {
		t.Fatal("identity needs canonical addresses", set, err)
	}
	if _, err := r.Create(ctx, z, id, set); err != nil {
		t.Fatal("exact DELETE failed", err)
	}
	live, err := r.Read(ctx, z, id.Name, id.Type)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, z, id, live, false); err != nil || owner.snapshot() != before {
		t.Fatal("owner address spelling changed", err, owner.snapshot())
	}
}

func TestRoute53SuccessorAndInvalidBatch(t *testing.T) {
	ctx := t.Context()
	a, e := routeServer(t)
	r := openRoute(t, e, &Budget{}, "KEY")
	z := zoneOf(t, r)
	owner := routeOwner{a}
	owner.set("aa.z."+z.Name, "A", 60, "192.0.2.3")
	owner.set("zz.b."+z.Name, "A", 60, "192.0.2.2")
	name := "www.a." + z.Name
	page, err := awsCall(ctx, &r.g, r.api.ListResourceRecordSets, &route53.ListResourceRecordSetsInput{
		HostedZoneId: aws.String(z.ID), StartRecordName: aws.String(name), StartRecordType: types.RRTypeA, MaxItems: aws.Int32(1),
	})
	if err != nil || len(page.ResourceRecordSets) != 1 || aws.ToString(page.ResourceRecordSets[0].Name) != "zz.b."+z.Name+"." || !page.IsTruncated {
		t.Errorf("missing successor: %v %v", page, err)
	}
	owner.set("zz.b."+z.Name, "TXT", 60, `"next type"`)
	for _, n := range []string{name, "zz.b." + z.Name} {
		set, err := r.Read(ctx, z, n, "CNAME")
		if err != nil || len(set.Values) != 0 {
			t.Fatal("successor mistaken for exact match", set, err)
		}
	}
	bad := route53Change(types.ChangeActionDelete, RRSet{Name: name, Type: "A", TTL: 60, Values: []string{"192.0.2.1"}})
	err = r.change(ctx, z, []types.Change{bad})
	batch, ok := errors.AsType[*types.InvalidChangeBatch](err)
	if !ok || len(batch.Messages) == 0 || batch.ErrorCode() != "InvalidChangeBatch" {
		t.Fatalf("SDK didn't decode Route 53's batch errors: %+v", err)
	}
}

func TestRoute53ThrottleBackoff(t *testing.T) {
	ctx := t.Context()
	a, e := routeServer(t)
	now := time.Now().Truncate(time.Second)
	b := &Budget{DB: testDB(t), Now: func() time.Time { return now }}
	cache := new(route53Cache)
	for i, seconds := range []int{2, 4, 8, 8, 2} {
		// Reopening with another key in the same account carries the backoff.
		r, err := cache.open(ctx, Credentials{Spec: routeSpec(fmt.Sprintf("KEY%d", i))}, e, b, false)
		if err != nil {
			t.Fatal(err)
		}
		a.Mu.Lock()
		a.FailNext = "Throttling"
		a.Mu.Unlock()
		_, err = r.Zones(ctx)
		held, ok := errors.AsType[*BudgetError](err)
		want := now.Add(time.Duration(seconds) * time.Second)
		if !ok || !held.Until.Equal(want) {
			t.Fatalf("want hold until %s, got %v", want, err)
		}
		if until, err := b.Blocked(ctx, []store.QuotaLimit{limit(r.g.meter.lane, route53AccountClass, "second", time.Second, 4)}); err != nil || !until.Equal(want) {
			t.Fatal("wrong persisted hold", until, err)
		}
		now = want
		if i == 3 {
			zoneOf(t, r)
		}
	}
}

func TestRoute53DiscoveryIsolationAndRefresh(t *testing.T) {
	ctx := WithShare(t.Context(), ShareKeeper)
	a, e := routeServer(t)
	p := New(testDB(t), nil)
	p.Endpoints = map[string]Endpoint{dnsprovider.Route53: e}
	saved := Saved{Name: "aws", Spec: routeSpec("KEY")}
	open := func(s Saved) {
		t.Helper()
		g, err := p.OpenGuarded(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		zones, err := ZonesFor(ctx, g, []string{restZone})
		if err != nil || len(zones) != 1 {
			t.Fatal(zones, err)
		}
	}
	open(saved)
	a.Mu.Lock()
	a.FailNext = "Throttling"
	a.Mu.Unlock()
	// An admin check re-runs STS even when the key is known.
	if _, result := p.CheckGuarded(ctx, saved); !errors.Is(result.Err, ErrBudget) {
		t.Fatal(result.Err)
	}
	// The last success still identifies this fixed key. A different key
	// gets a separate STS gate even while the first one's is throttled.
	open(saved)
	open(Saved{Name: "other", Spec: routeSpec("OTHER")})
	a.Mu.Lock()
	defer a.Mu.Unlock()
	if !slices.Equal(a.Keys, []string{"KEY", "KEY", "KEY", "OTHER", "OTHER"}) || a.Requests[2] != "POST /" || a.Requests[3] != "POST /" {
		t.Fatal(a.Keys, a.Requests)
	}
}

func TestRoute53OrderDelegations(t *testing.T) {
	ctx := WithShare(t.Context(), ShareDNS01)
	a, e := routeServer(t)
	spec := routeSpec("KEY")
	for _, sub := range []string{"shop", "blog", "unused"} {
		id, name := "Z"+strings.ToUpper(sub), sub+"."+restZone
		a.AddZone(id, name, false)
		spec.Zones = append(spec.Zones, name)
		spec.Route53.HostedZoneIds = append(spec.Route53.HostedZoneIds, id)
	}
	now := time.Now()
	b := &Budget{Now: func() time.Time { return now }}
	cache := new(route53Cache)
	lookup := func() {
		t.Helper()
		r, err := cache.open(ctx, Credentials{Spec: spec}, e, b, false)
		if err != nil {
			t.Fatal(err)
		}
		zones, err := ZonesFor(ctx, r, []string{"a.shop." + restZone, "shop." + restZone, "www.blog." + restZone})
		if err != nil || len(zones) != 2 || zones[0].ID != "ZBLOG" || zones[1].ID != "ZSHOP" || zones[1].Nameservers[0] != "ns1.example.org" {
			t.Fatal(zones, err)
		}
		zones[1].Nameservers[0] = "mutated"
	}
	lookup()
	lookup()
	now = now.Add(time.Minute)
	lookup()
	a.Mu.Lock()
	defer a.Mu.Unlock()
	const path = "GET /2013-04-01/hostedzone/"
	if !slices.Equal(a.Requests, []string{"POST /", path + "ZSHOP", path + "ZBLOG", path + "ZSHOP", path + "ZBLOG"}) {
		t.Fatal(a.Requests)
	}
}

func TestRoute53DraftLaneCleanup(t *testing.T) {
	const name = "sts:identity:draft"
	release, err := takeLane(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := takeLane(ctx, name); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	lanesMu.Lock()
	held := lanes[name] != nil
	lanesMu.Unlock()
	release()
	lanesMu.Lock()
	defer lanesMu.Unlock()
	if !held || lanes[name] != nil {
		t.Fatal("draft lane must live exactly as long as its users")
	}
}
