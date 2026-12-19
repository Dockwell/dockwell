// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders/rfc2136test"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/store"
)

// The second round of the gate's edge cases (#1268): each is ruled out by the
// gate's lane and its one transaction, not by a case of its own.

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func tooMany(body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"3600"}}, Body: body}
}

type cutReader struct{}

func (cutReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// A 429 whose request was cancelled as it came back is still kept.
func TestRecheckCancelled429(t *testing.T) {
	c, _ := newDO(t, testDB(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	c.g.http.client = doerFunc(func(*http.Request) (*http.Response, error) { calls++; cancel(); return tooMany(http.NoBody), nil })
	if _, err := c.FindZones(ctx); !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
	if _, err := c.FindZones(t.Context()); !errors.Is(err, ErrBudget) || calls != 1 {
		t.Fatalf("%d requests went out after a cancelled 429: %v", calls, err)
	}
}

// A 429's hold is kept from its headers: a request that comes while its body
// is still being read waits in the lane, and never goes out.
func TestRecheckInFlight429(t *testing.T) {
	c, _ := newDO(t, testDB(t))
	reader, writer := io.Pipe()
	defer reader.Close()
	seen := make(chan struct{})
	done := make(chan error, 1)
	calls := 0
	c.g.http.client = doerFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			close(seen)
			return tooMany(reader), nil
		}
		return tooMany(http.NoBody), nil
	})
	go func() { _, e := c.FindZones(t.Context()); done <- e }()
	<-seen
	if _, err := writer.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.FindZones(ctx); err == nil {
		t.Fatal("a request went out while a 429's body was read")
	}
	_ = writer.Close()
	if e := <-done; !errors.Is(e, ErrBudget) {
		t.Fatal(e)
	}
	if _, err := c.FindZones(t.Context()); !errors.Is(err, ErrBudget) || calls != 1 {
		t.Fatalf("%d requests after a 429: %v", calls, err)
	}
}

// A 429 whose body is cut off is a 429 all the same.
func TestRecheckTruncated429(t *testing.T) {
	c, _ := newDO(t, testDB(t))
	calls := 0
	c.g.http.client = doerFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return tooMany(io.NopCloser(io.MultiReader(strings.NewReader("cut"), cutReader{}))), nil
	})
	_, a := c.FindZones(t.Context())
	_, b := c.FindZones(t.Context())
	if !errors.Is(a, ErrBudget) || !errors.Is(b, ErrBudget) || calls != 1 {
		t.Fatalf("%d requests after a truncated 429: %v, %v", calls, a, b)
	}
}

// A 429 Dockwell can't keep stops the request with that, rather than look kept.
func TestRecheckHoldNotSaved(t *testing.T) {
	db := testDB(t)
	c, _ := newDO(t, db)
	c.g.http.client = doerFunc(func(*http.Request) (*http.Response, error) {
		_ = db.Close()
		return tooMany(http.NoBody), nil
	})
	_, err := c.FindZones(t.Context())
	if err == nil || errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "couldn't keep when to ask again") {
		t.Fatalf("a hold that wasn't saved: %v", err)
	}
}

// Retry-After and Ratelimit-Reset are bounded to a day before any arithmetic.
func TestRecheckHuge429(t *testing.T) {
	for _, h := range []http.Header{
		{"Retry-After": {"3153600000"}},
		{"Retry-After": {"10000000000"}},
		{"Retry-After": {"99999999999999999999"}},
		{"Ratelimit-Reset": {"9999999999999"}},
		{"Ratelimit-Reset": {strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)}},
	} {
		if got := retryAfter(h); got < time.Second || got > maxRetryAfter {
			t.Errorf("%v -> %s", h, got)
		}
	}
	if got := retryAfter(http.Header{"Retry-After": {"120"}}); got != 2*time.Minute {
		t.Fatal(got)
	}
}

// A request planned while its token's account was unknown is checked against
// the accounts the store knows when it's counted, in the same transaction: an
// account that became known meanwhile and spent its day stops it.
func TestRecheckScopeRace(t *testing.T) {
	b := &Budget{DB: testDB(t)}
	ctx := t.Context()
	if err := b.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.AddDNSQuota(ctx, time.Now(), limit(desecUnknown, desecAccountClass, "day:other", 24*time.Hour, desecOtherShare), 498)
	}); err != nil {
		t.Fatal(err)
	}
	unknown := func(ctx context.Context, tx *store.Tx) ([]store.QuotaLimit, error) {
		return desecLimitsTx(ctx, tx, "", "", desecRead, ShareOther)
	}
	known, err := b.desecLimits(ctx, "acct", "", desecRead, ShareOther)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.Spend(ctx, "deSEC", "", known); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.spendPlan(ctx, "deSEC", "", unknown); !errors.Is(err, ErrBudget) {
		t.Errorf("an unknown-account request went past a newly known account's spent share: %v", err)
	}
}

// A hold on the unknown-account pool holds an account that becomes known.
func TestRecheckHoldUnknown(t *testing.T) {
	b := &Budget{DB: testDB(t)}
	ctx := t.Context()
	scopes, err := b.desecAccounts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Refused(ctx, scopes, time.Hour); err != nil {
		t.Fatal(err)
	}
	known, _ := b.desecLimits(ctx, "first-seen", "", desecRead, ShareOther)
	if err := b.Spend(ctx, "deSEC", "", known); !errors.Is(err, ErrBudget) {
		t.Errorf("a newly known account's request went through the pool's 429: %v", err)
	}
}

// A write's 429 at deSEC holds the account as well as the domain.
func TestRecheckWriteAccount429(t *testing.T) {
	c, api, _ := newDeSEC(t, testDB(t))
	z := zoneOf(t, c)
	api.Throttle("account:acct-1", time.Hour)
	if _, err := c.send(t.Context(), desecWrite, z.Name, http.MethodPatch, "/domains/"+z.Name+"/rrsets/", []desecRRSet{}); !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
	api.Lock()
	n := api.Requests["acct-1"]
	api.Unlock()
	_, err := c.Read(t.Context(), z, z.Name, "A")
	api.Lock()
	defer api.Unlock()
	if got := api.Requests["acct-1"] - n; got != 0 || !errors.Is(err, ErrBudget) {
		t.Errorf("sent %d reads through a write's 429: %v", got, err)
	}
}

// Drift's listing wrapper keeps DigitalOcean's markerless capability: an
// expired writing receipt recovered in drift leaves no marker row.
func TestRecheckMarkerlessDrift(t *testing.T) {
	ctx := t.Context()
	db := testDB(t)
	c, _ := newDO(t, unpaced)
	z := zoneOf(t, c)
	expired := time.Now().Add(-10 * time.Minute)
	r := store.CloudflareRecord{Provider: "conn", ProviderKind: "digitalocean", ZoneID: z.ID, Zone: z.Name, Name: "a." + z.Name, Type: "A", Content: "192.0.2.1", TTL: 60, RouteID: "rte", CreatedAt: expired, AttemptUntil: &expired, CreateNonce: "unconfirmed", State: store.DNSWriting, Fleet: true}
	r.ID = Receipt(r).Key()
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRecord(ctx, r) }); err != nil {
		t.Fatal(err)
	}
	j := Journal{DB: db, API: c, Zone: z, Provider: r.Provider}
	if e := j.Drift(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Inspect}})[0]; e != nil {
		t.Fatal(e)
	}
	if err := db.View(ctx, func(tx *store.Tx) error {
		m, e := tx.DNSMarkers(ctx)
		if len(m) != 0 {
			t.Errorf("DigitalOcean drift recovery stored %d marker rows", len(m))
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if !isMarkerless(&listed{Guarded: c}) {
		t.Fatal("the listing wrapper hides markerless")
	}
	if _, ok := asCreator(&listed{Guarded: c}); !ok {
		t.Fatal("the listing wrapper hides ApplyCreated")
	}
}

// After a restore every window's floor is exactly what pacing allows in the
// part of the gap it covers, capped at its limit, at every gap.
func TestRecheckRestoreFloors(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	for _, gap := range []time.Duration{time.Millisecond, 5 * time.Second, 61 * time.Second, 7 * time.Minute, time.Hour, 24 * time.Hour} {
		db := testDB(t)
		b := &Budget{DB: db}
		if e := db.Update(ctx, func(tx *store.Tx) error { return ResumeBudgets(ctx, tx, now.Add(-gap), now, 3) }); e != nil {
			t.Fatal(e)
		}
		for _, s := range []Share{ShareOther, ShareKeeper, ShareDNS01, ShareDrift, ShareLive} {
			for _, kind := range []desecKind{desecRead, desecManage, desecWrite} {
				limits, e := b.desecLimits(ctx, "acct", restZone, kind, s)
				if e != nil {
					t.Fatal(e)
				}
				limits = append(limits, doLimits("do")...)
				if e := db.View(ctx, func(tx *store.Tx) error {
					for _, l := range limits {
						n, e := tx.DNSQuotaUsed(ctx, now, l)
						if e != nil {
							return e
						}
						ceil := func(d time.Duration) int { return int((min(max(gap, time.Second), l.Span) + d - 1) / d) }
						read := min(8*ceil(time.Second), 40*ceil(time.Minute))
						manage := min(40*ceil(time.Minute), 500*ceil(time.Hour))
						write := min(ceil(time.Second), 12*ceil(time.Minute), 100*ceil(time.Hour), 300*ceil(24*time.Hour))
						want := read + manage + 3*write
						switch {
						case strings.HasPrefix(l.Scope, doTokenClass):
							want = min(200*ceil(time.Minute), 4500*ceil(time.Hour))
						case strings.HasPrefix(l.Scope, desecDomainClass):
							want = write
						case strings.HasSuffix(l.Period, ":read"):
							want = read
						case strings.HasSuffix(l.Period, ":manage"):
							want = manage
						}
						if n != min(l.Max, want) {
							t.Fatalf("%s %s got %d want %d", gap, l.Period, n, min(l.Max, want))
						}
					}
					return nil
				}); e != nil {
					t.Fatal(e)
				}
			}
		}
	}
}

// RFC 2136 refuses a TTL change on an RRset with other values, as deSEC and
// DigitalOcean do, and changes nothing.
func TestRFC2136TTLGuard(t *testing.T) {
	primary, err := rfc2136test.Start("127.0.0.1:0", testZone)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	c := testRFC(t, primary.Addr)
	ctx := t.Context()
	z := zoneOf(t, c)
	id := Identity{Kind: "rfc2136", ZoneID: z.ID, Name: "ttl." + z.Name, Type: "A", Value: "192.0.2.1", TTL: 60}
	if _, err := c.Create(ctx, z, id, setKey(id)); err != nil {
		t.Fatal(err)
	}
	one, _ := c.Read(ctx, z, id.Name, "A")
	other := id
	other.Value = "192.0.2.2"
	if _, err := c.Create(ctx, z, other, one); err != nil {
		t.Fatal(err)
	}
	two, _ := c.Read(ctx, z, id.Name, "A")
	if _, err := c.SetTTL(ctx, z, id, 120, two); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "share one TTL") {
		t.Fatalf("a shared TTL was changed: %v", err)
	}
	if after, _ := c.Read(ctx, z, id.Name, "A"); after.TTL != 60 {
		t.Fatalf("TTL changed to %d", after.TTL)
	}
}

// A domain waiting out its write pacing doesn't hold the lane every deSEC
// request shares: a withdrawal at another domain goes through at once, and
// the waiting request sends nothing until its own window opens.
func TestPacingWaitFreesTheLane(t *testing.T) {
	const other = "other.example.org"
	db := testDB(t)
	c, api, _ := newDeSEC(t, db, other)
	ctx := t.Context()
	zones, err := c.Zones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var a, b Zone
	for _, z := range zones {
		if z.Name == other {
			b = z
		} else {
			a = z
		}
	}
	// A record at domain B to withdraw, then domain A's write minute spent.
	kept := Identity{Kind: "desec", ZoneID: b.ID, Name: "www." + b.Name, Type: "A", Value: "192.0.2.21", TTL: 3600}
	if _, err := c.Create(ctx, b, kept, setKey(kept)); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		return tx.AddDNSQuota(ctx, time.Now(), limit(desecDomainClass+a.Name, desecDomainClass, "minute", time.Minute, desecWritePerMinute), desecWritePerMinute)
	}); err != nil {
		t.Fatal(err)
	}
	api.Lock()
	writesA := api.Writes[a.Name]
	api.Unlock()
	waiting, stop := context.WithCancel(WithShare(ctx, ShareRestore))
	defer stop()
	done := make(chan error, 1)
	go func() {
		id := Identity{Kind: "desec", ZoneID: a.ID, Name: "www." + a.Name, Type: "A", Value: "192.0.2.11", TTL: 3600}
		_, err := c.Create(waiting, a, id, setKey(id))
		done <- err
	}()
	// Let domain A's request reach its pacing wait.
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	live, err := c.Read(WithShare(ctx, ShareKeeper), b, kept.Name, "A")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(WithShare(ctx, ShareKeeper), b, kept, live, false); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("domain B's withdrawal waited %s behind domain A's pacing", took)
	}
	select {
	case err := <-done:
		t.Fatalf("domain A's write didn't wait for its window: %v", err)
	default:
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("domain A's waiting write: %v", err)
	}
	api.Lock()
	defer api.Unlock()
	if api.Writes[a.Name] != writesA {
		t.Fatal("domain A's write went out while its window was spent")
	}
}
