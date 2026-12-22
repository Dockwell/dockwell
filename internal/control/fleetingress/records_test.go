// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// fakeRecorder stands in for Cloudflare: what it takes out and puts back is the
// store's row state, as the publisher's is. refuse makes it fail for a route.
type fakeRecorder struct {
	db       *store.DB
	mu       sync.Mutex
	withdraw []string
	putBack  []string
	moved    []string
	refuse   string
}

func (f *fakeRecorder) refused(ctx context.Context, id string) error {
	f.mu.Lock()
	refuse := f.refuse
	f.mu.Unlock()
	if refuse == "" {
		return nil
	}
	var route string
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(ctx, id)
		route = row.RouteID
		return err
	})
	if route == refuse {
		return errors.New("Cloudflare: Authentication error (10000)")
	}
	return nil
}

func (f *fakeRecorder) Withdraw(ctx context.Context, id string) error {
	if err := f.refused(ctx, id); err != nil {
		return err
	}
	f.mu.Lock()
	f.withdraw = append(f.withdraw, id)
	f.mu.Unlock()
	return f.db.Update(ctx, func(tx *store.Tx) error {
		return tx.MarkCloudflareRecord(ctx, id, store.CloudflareWithdrawn, time.Now())
	})
}

func (f *fakeRecorder) PutBack(ctx context.Context, id string) error {
	if err := f.refused(ctx, id); err != nil {
		return err
	}
	f.mu.Lock()
	f.putBack = append(f.putBack, id)
	f.mu.Unlock()
	return f.db.Update(ctx, func(tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(ctx, id)
		if err != nil {
			return err
		}
		if err := tx.DeleteCloudflareRecord(ctx, id); err != nil {
			return err
		}
		row.ID, row.State = id+"-back", store.CloudflarePublished
		return tx.PutCloudflareRecord(ctx, row)
	})
}

func (f *fakeRecorder) Readdress(ctx context.Context, id, content string) error {
	f.mu.Lock()
	f.moved = append(f.moved, id+">"+content)
	f.mu.Unlock()
	return f.db.Update(ctx, func(tx *store.Tx) error { return tx.ReaddressCloudflareRecord(ctx, id, id, content) })
}

// recordStand is fleet routes on three servers with a record of each, and a health
// a test sets, by server.
type recordStand struct {
	db      *store.DB
	rec     *fakeRecorder
	records *Records
	mu      sync.Mutex
	healthy map[string]bool
	// down6 are servers whose IPv6 address doesn't serve, and asked the paths
	// each look asked for.
	down6     map[string]bool
	asked     map[string][]string
	addresses map[string][]netip.Addr
	routes    []Route
	now       time.Time
}

func newRecordStand(t *testing.T, b store.Backend) *recordStand {
	t.Helper()
	db, _ := storetest.Open(t, b)
	s := &recordStand{
		db: db, rec: &fakeRecorder{db: db}, healthy: map[string]bool{"srv_1": true, "srv_2": true, "srv_3": true},
		addresses: map[string][]netip.Addr{
			"srv_1": {netip.MustParseAddr("192.0.2.1")},
			"srv_2": {netip.MustParseAddr("192.0.2.2")},
			"srv_3": {netip.MustParseAddr("192.0.2.3")},
		},
		routes: []Route{{ID: "rte_1", Environment: "env_a", Name: "www", Domain: "app.example.com", Ingress: []string{"srv_1", "srv_2", "srv_3"}}},
		now:    time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC),
	}
	s.records = s.keeper()
	s.put(t, "rte_1", "app.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2", "srv_3": "192.0.2.3"}, store.CloudflarePublished)
	return s
}

func (s *recordStand) keeper() *Records {
	return &Records{
		DB: s.db, Recorder: s.rec,
		Routes: func(context.Context) ([]Route, error) { return s.routes, nil },
		Healthy: func(_ context.Context, server, domain string, paths []string, family Family) (bool, bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.asked == nil {
				s.asked = map[string][]string{}
			}
			s.asked[domain] = paths
			return s.healthy[server] && (family != IPv6 || !s.down6[server]), true
		},
		Addresses: func() map[string][]netip.Addr {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.addresses
		},
		Now: func() time.Time { return s.now },
	}
}

func (s *recordStand) put(t *testing.T, route, name, typ string, of map[string]string, state string) {
	t.Helper()
	if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
		for server, a := range of {
			if err := tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
				ID: route + "-" + a, Provider: "cloudflare", ZoneID: "zone-example-com", Zone: "example.com", Name: name,
				Type: typ, Content: a, TTL: 60, Comment: "dockwell inst " + route, RouteID: route, ChangeID: "chg_1", State: state,
				CreatedAt: time.Now(), Fleet: true, ServerID: server,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (s *recordStand) set(server string, healthy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.healthy[server] = healthy
}

func (s *recordStand) look(t *testing.T, n int) {
	t.Helper()
	for range n {
		if err := s.records.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.now = s.now.Add(RecordsEvery)
	}
}

func (s *recordStand) states(t *testing.T, route string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsOf(t.Context(), route)
		for i := range rows {
			out[rows[i].Content] = rows[i].State
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAdmissionWithdrawsRecordsDespiteAHealthyProbe(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		excluded := map[string]bool{"srv_2": true}
		s.records.Excluded = func() map[string]bool { return excluded }
		s.look(t, goodLooks+1)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflareWithdrawn {
			t.Fatalf("the returning server rejoined DNS during cleanup: %s", got)
		}
		// A provider entry reads the same standing, so it skips the server too.
		if healthy, known := s.records.IPv4Standing("srv_2", "app.example.com"); healthy || !known {
			t.Fatalf("a held server stood for a provider entry: healthy %v, known %v", healthy, known)
		}
		if healthy, known := s.records.FamilyStanding("srv_1", "app.example.com", IPv4); !healthy || !known {
			t.Fatalf("an admitted server lost its standing: healthy %v, known %v", healthy, known)
		}
		delete(excluded, "srv_2")
		if healthy, _ := s.records.IPv4Standing("srv_2", "app.example.com"); !healthy {
			t.Fatal("the admitted server still reads as down to a provider entry")
		}
		s.now = s.now.Add(holdFirst)
		s.look(t, goodLooks)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflarePublished {
			t.Fatalf("the admitted server did not rejoin DNS: %s", got)
		}
	})
}

func TestTheRecordKeeperFollowsEachServersHealth(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.look(t, goodLooks)
		if len(s.rec.withdraw)+len(s.rec.putBack) != 0 {
			t.Fatalf("serving servers had records changed: %v %v", s.rec.withdraw, s.rec.putBack)
		}
		// web-2 stops serving the domain: its record is out within three looks, 15 s
		// apart, inside the 30 s the PRD allows.
		if badLooks*RecordsEvery > 30*time.Second {
			t.Fatalf("%d looks every %s is past 30 s", badLooks, RecordsEvery)
		}
		s.set("srv_2", false)
		s.look(t, badLooks-1)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflarePublished {
			t.Fatalf("web-2's record went after %d looks, before the %d it takes: %s", badLooks-1, badLooks, got)
		}
		s.look(t, 1)
		if got := s.states(t, "rte_1"); got["192.0.2.2"] != store.CloudflareWithdrawn || got["192.0.2.1"] != store.CloudflarePublished {
			t.Fatalf("after %d bad looks, the records are %v", badLooks, got)
		}
		// It serves again at once: it stays out for its 2-minute hold-down (L2).
		s.set("srv_2", true)
		s.look(t, goodLooks+2)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflareWithdrawn {
			t.Fatalf("back inside its hold-down: %s", got)
		}
		s.now = s.now.Add(holdFirst)
		s.look(t, 1)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflarePublished {
			t.Fatalf("serving, past its hold-down, web-2's record is %s", got)
		}
		// It flaps: out again soon after, for twice as long.
		s.set("srv_2", false)
		s.look(t, badLooks)
		s.set("srv_2", true)
		s.now = s.now.Add(holdFirst + RecordsEvery)
		s.look(t, goodLooks)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflareWithdrawn {
			t.Fatalf("a flapping server came back after %s, not twice that: %s", holdFirst, got)
		}
		s.now = s.now.Add(holdFirst)
		s.look(t, 1)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflarePublished {
			t.Fatalf("after twice its hold-down web-2's record is %s", got)
		}
	})
}

// The last record of each type stays: an IPv4 server and an IPv6-only one, the
// IPv4 one failing, keeps its A record, as IPv4-only clients would find nothing
// (the review's L1).
func TestTheRecordKeeperKeepsTheLastRecordOfEachType(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.routes = []Route{{ID: "rte_2", Environment: "env_a", Name: "api", Domain: "api.example.com", Ingress: []string{"srv_1", "srv_6"}}}
		s.addresses["srv_6"] = []netip.Addr{netip.MustParseAddr("2001:db8::6")}
		s.healthy["srv_6"] = true
		s.put(t, "rte_2", "api.example.com", "A", map[string]string{"srv_1": "192.0.2.1"}, store.CloudflarePublished)
		s.put(t, "rte_2", "api.example.com", "AAAA", map[string]string{"srv_6": "2001:db8::6"}, store.CloudflarePublished)
		s.look(t, goodLooks)
		s.set("srv_1", false)
		s.look(t, badLooks+1)
		if got := s.states(t, "rte_2")["192.0.2.1"]; got != store.CloudflarePublished {
			t.Errorf("the only A record was taken out, as the AAAA kept the name: %s", got)
		}
		// Every server of a type failing: they all stay.
		s.routes = []Route{s.routes[0], {ID: "rte_1", Environment: "env_a", Name: "www", Domain: "app.example.com", Ingress: []string{"srv_1", "srv_2", "srv_3"}}}
		for _, srv := range []string{"srv_2", "srv_3"} {
			s.set(srv, false)
		}
		s.look(t, badLooks+1)
		for a, st := range s.states(t, "rte_1") {
			if st != store.CloudflarePublished {
				t.Errorf("with no server serving it, %s's record was taken out", a)
			}
		}
	})
}

// With the control plane away nothing writes the records; as it starts again it
// knows nothing of anyone's health, and changes nothing until it has looked as many
// times as it takes.
func TestTheRecordKeeperStartsAgainWithoutGuessing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.look(t, goodLooks)
		s.set("srv_2", false)
		s.look(t, badLooks)
		s.records = s.keeper() // the control plane restarts
		s.set("srv_1", false)
		s.look(t, 1)
		got := s.states(t, "rte_1")
		if got["192.0.2.1"] != store.CloudflarePublished || got["192.0.2.2"] != store.CloudflareWithdrawn {
			t.Fatalf("one look after a restart changed the records: %v", got)
		}
		s.set("srv_2", true)
		s.look(t, 1)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflareWithdrawn {
			t.Errorf("one look after a restart put web-2 back: %s", got)
		}
		s.look(t, goodLooks)
		if got := s.states(t, "rte_1")["192.0.2.2"]; got != store.CloudflarePublished {
			t.Errorf("web-2, serving again, is still out: %s", got)
		}
	})
}

// A new fleet route's records are written held, and each is written at Cloudflare
// once its server serves the domain, with its certificate (the review's M9 and H2).
func TestARecordIsWrittenOnceItsServerServesTheDomain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.routes = []Route{{ID: "rte_3", Environment: "env_a", Name: "new", Domain: "new.example.com", Ingress: []string{"srv_1", "srv_2"}}}
		s.put(t, "rte_3", "new.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflareWithdrawn)
		// web-2 hasn't got its certificate yet, so it doesn't serve the domain.
		s.set("srv_2", false)
		s.look(t, goodLooks)
		got := s.states(t, "rte_3")
		if got["192.0.2.1"] != store.CloudflarePublished || got["192.0.2.2"] != store.CloudflareWithdrawn {
			t.Fatalf("with web-1 serving and web-2 not yet: %v", got)
		}
		s.set("srv_2", true)
		s.look(t, goodLooks)
		if got := s.states(t, "rte_3")["192.0.2.2"]; got != store.CloudflarePublished {
			t.Errorf("web-2, serving now, isn't written: %s", got)
		}
	})
}

// A server whose address changed has its record moved to the new address (L4), and
// one domain whose provider refuses holds up no other, and says so (M1).
func TestTheRecordKeeperFollowsAddressesAndGoesOnPastARefusal(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.routes = append(s.routes, Route{ID: "rte_4", Environment: "env_a", Name: "blog", Domain: "blog.example.com", Ingress: []string{"srv_1", "srv_2"}})
		s.put(t, "rte_4", "blog.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflarePublished)
		s.look(t, goodLooks)
		s.mu.Lock()
		s.addresses["srv_3"] = []netip.Addr{netip.MustParseAddr("192.0.2.33")}
		s.mu.Unlock()
		s.look(t, 1)
		if got := s.states(t, "rte_1"); got["192.0.2.33"] == "" || got["192.0.2.3"] != "" {
			t.Errorf("web-3's record didn't follow its new address: %v", got)
		}
		// The first route's provider refuses: the blog's records still follow web-2.
		s.rec.mu.Lock()
		s.rec.refuse = "rte_1"
		s.rec.mu.Unlock()
		s.set("srv_2", false)
		s.look(t, badLooks+1)
		if got := s.states(t, "rte_4")["192.0.2.2"]; got != store.CloudflareWithdrawn {
			t.Errorf("a refusal for app.example.com held up blog.example.com: %s", got)
		}
		troubles := s.records.Troubles()
		var said string
		for _, tr := range troubles {
			if tr.Domain == "app.example.com" {
				said = tr.Problem
			} else if tr.Problem != "" {
				t.Errorf("%s says %q", tr.Domain, tr.Problem)
			}
		}
		if said != "Cloudflare: Authentication error (10000)" {
			t.Errorf("the refused domain says %q, want the provider's words", said)
		}
	})
}

// N12: a server's AAAA records follow a probe of its IPv6 address, and its A
// records its IPv4 one, as either can fail alone.
func TestAAAARecordsFollowTheIPv6Probe(t *testing.T) {
	s := newRecordStand(t, store.SQLite)
	s.addresses["srv_1"] = append(s.addresses["srv_1"], netip.MustParseAddr("2001:db8::1"))
	s.addresses["srv_2"] = append(s.addresses["srv_2"], netip.MustParseAddr("2001:db8::2"))
	s.put(t, "rte_1", "app.example.com", "AAAA", map[string]string{"srv_1": "2001:db8::1", "srv_2": "2001:db8::2"}, store.CloudflarePublished)
	s.look(t, 2)
	s.mu.Lock()
	s.down6 = map[string]bool{"srv_1": true}
	s.mu.Unlock()
	s.look(t, badLooks)
	got := s.states(t, "rte_1")
	if got["2001:db8::1"] != store.CloudflareWithdrawn || got["2001:db8::2"] != store.CloudflarePublished {
		t.Errorf("with web-1's IPv6 down, its AAAA records read %v", got)
	}
	if got["192.0.2.1"] != store.CloudflarePublished {
		t.Errorf("with web-1's IPv4 up, its A record was taken out: %v", got)
	}
	if h, known := s.records.Standing("srv_1", "app.example.com"); h || !known {
		t.Errorf("web-1, down on IPv6, stands as healthy %v, known %v", h, known)
	}
}

// N10: each fleet route of a domain is checked at its own path.
func TestEachRouteOfADomainIsCheckedAtItsPath(t *testing.T) {
	s := newRecordStand(t, store.SQLite)
	s.routes = append(s.routes, Route{ID: "rte_2", Environment: "env_a", Name: "api", Domain: "app.example.com", Path: "/api", Ingress: []string{"srv_1"}})
	s.look(t, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := s.asked["app.example.com"]; !slices.Equal(got, []string{"", "/api"}) {
		t.Errorf("the domain was checked at %q", got)
	}
}

// N15: a control server that can't reach IPv6 looks at no server's IPv6 address,
// and AAAA records follow the IPv4 looks, so its own network takes none out.
func TestAControlServerWithoutIPv6LeavesAAAAToTheIPv4Look(t *testing.T) {
	s := newRecordStand(t, store.SQLite)
	s.addresses["srv_1"] = append(s.addresses["srv_1"], netip.MustParseAddr("2001:db8::1"))
	s.addresses["srv_2"] = append(s.addresses["srv_2"], netip.MustParseAddr("2001:db8::2"))
	s.put(t, "rte_1", "app.example.com", "AAAA", map[string]string{"srv_1": "2001:db8::1", "srv_2": "2001:db8::2"}, store.CloudflarePublished)
	s.records.IPv6 = func() bool { return false }
	s.mu.Lock()
	s.down6 = map[string]bool{"srv_1": true, "srv_2": true} // what a look from here would see
	s.mu.Unlock()
	s.look(t, badLooks+2)
	got := s.states(t, "rte_1")
	if got["2001:db8::1"] != store.CloudflarePublished || got["2001:db8::2"] != store.CloudflarePublished {
		t.Errorf("with no IPv6 on the control server, the AAAA records read %v", got)
	}
	if !s.records.IPv6Unchecked() {
		t.Error("the record keeper doesn't say IPv6 isn't checked")
	}
	// The IPv4 look still takes a server's AAAA record out with its A record.
	s.set("srv_1", false)
	s.look(t, badLooks)
	got = s.states(t, "rte_1")
	if got["2001:db8::1"] != store.CloudflareWithdrawn || got["192.0.2.1"] != store.CloudflareWithdrawn {
		t.Errorf("a server down on IPv4 keeps records: %v", got)
	}
}

// N21: with no fleet route, or none whose servers have an IPv6 address, the
// record keeper asks nothing of IPv6 and says nothing of it.
func TestNoFleetRouteAsksNothingOfIPv6(t *testing.T) {
	s := newRecordStand(t, store.SQLite)
	asked := 0
	s.records.IPv6 = func() bool { asked++; return false }
	s.look(t, 2) // servers with IPv4 alone
	s.routes = nil
	s.look(t, 2)
	if asked != 0 || s.records.IPv6Unchecked() {
		t.Errorf("with no IPv6 to look at, IPv6 was asked %d times, unchecked %v", asked, s.records.IPv6Unchecked())
	}
}

type hetznerLockRecorder struct {
	Recorder
	db      *store.DB
	hz      *dnsproviders.Hetzner
	zone    dnsproviders.Zone
	blockID string
	hzID    string
}

func (r *hetznerLockRecorder) Withdraw(ctx context.Context, id string) error {
	if id == r.blockID {
		if err := r.hz.DeleteKeepingOne(ctx, r.zone, r.hzID); err != nil {
			return err
		}
		return r.db.Update(ctx, func(tx *store.Tx) error {
			return tx.MarkCloudflareRecord(ctx, id, store.CloudflareWithdrawn, time.Now())
		})
	}
	return r.Recorder.Withdraw(ctx, id)
}

// D10 & E1: Waiting to enter a held Hetzner RRSet lock is bounded by
// LockWaitTimeout so the keeper moves on to reconcile other routes and retries
// the blocked route on a later tick once the RRSet lock clears.
func TestKeeperBoundsHetznerRRSetLockWaitAndMovesOnToNextRoute(t *testing.T) {
	s := newRecordStand(t, store.SQLite)
	s.routes = append(s.routes, Route{
		ID: "rte_2", Environment: "env_a", Name: "other", Domain: "other.example.com", Ingress: []string{"srv_1", "srv_2"},
	})
	s.put(t, "rte_1", "app.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflarePublished)
	s.put(t, "rte_2", "other.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflarePublished)

	var rte1ID string
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsOf(t.Context(), "rte_1")
		for _, r := range rows {
			if r.ServerID == "srv_1" {
				rte1ID = r.ID
			}
		}
		return err
	})
	if rte1ID == "" {
		t.Fatal("missing rte_1 srv_1 receipt")
	}

	const hzTok = "hz-lock-test-token-0123456789abcdefghijkl"
	hzAPI := hztest.New(hzTok, "example.com")
	hzAPI.AddRecord("example.com", "app", "A", "192.0.2.1", "dockwell inst rte_1", 60)
	hzAPI.AddRecord("example.com", "app", "A", "192.0.2.2", "dockwell inst rte_1", 60)

	inFlight := make(chan struct{})
	releaseHolder := make(chan struct{})
	var holdOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actions/add_records") {
			holdOnce.Do(func() {
				close(inFlight)
				<-releaseHolder
			})
		}
		hzAPI.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	hzClient := &dnsproviders.Hetzner{
		Token:           hzTok,
		Base:            srv.URL + "/v1",
		Client:          srv.Client(),
		PollInterval:    time.Millisecond,
		LockWaitTimeout: 80 * time.Millisecond,
	}
	zones, err := hzClient.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %+v, %v", zones, err)
	}
	recs, err := hzClient.RecordsAt(t.Context(), zones[0], "app.example.com")
	if err != nil {
		t.Fatal(err)
	}
	var hzRecID string
	for _, rec := range recs {
		if rec.Content == "192.0.2.1" {
			hzRecID = rec.ID
		}
	}
	if hzRecID == "" {
		t.Fatalf("missing Hetzner record ID for 192.0.2.1 in %+v", recs)
	}

	// Hold the app.example.com/A RRSet lock in another goroutine.
	holderDone := make(chan error, 1)
	go func() {
		_, err := hzClient.CreateRecord(t.Context(), zones[0], dnsproviders.Record{
			Type: "A", Name: "app.example.com", Content: "192.0.2.99", TTL: 60, Comment: "dockwell inst rte_1",
		})
		holderDone <- err
	}()
	<-inFlight

	s.records.Recorder = &hetznerLockRecorder{
		Recorder: s.records.Recorder,
		db:       s.db,
		hz:       hzClient,
		zone:     zones[0],
		blockID:  rte1ID,
		hzID:     hzRecID,
	}

	s.set("srv_1", false)
	s.look(t, badLooks)

	// rte_1 timed out waiting on the Hetzner RRSet lock, yet rte_2 was STILL reconciled!
	got2 := s.states(t, "rte_2")
	if got2["192.0.2.1"] != store.CloudflareWithdrawn {
		close(releaseHolder)
		if herr := <-holderDone; herr != nil {
			t.Logf("holder CreateRecord = %v", herr)
		}
		t.Fatalf("second route was blocked behind Hetzner RRSet lock wait: rte_2 states = %v, want srv_1 withdrawn", got2)
	}
	if got1 := s.states(t, "rte_1"); got1["192.0.2.1"] != store.CloudflarePublished {
		close(releaseHolder)
		if herr := <-holderDone; herr != nil {
			t.Logf("holder CreateRecord = %v", herr)
		}
		t.Fatalf("rte_1 unexpectedly changed while RRSet lock was held: %v", got1)
	}

	// Release the RRSet lock and let retry backoff elapse: rte_1 retries and succeeds.
	close(releaseHolder)
	if err := <-holderDone; err != nil {
		t.Fatalf("holder CreateRecord = %v", err)
	}
	s.now = s.now.Add(2 * time.Minute)
	s.look(t, 1)
	got1 := s.states(t, "rte_1")
	if got1["192.0.2.1"] != store.CloudflareWithdrawn {
		t.Fatalf("first route did not recover after RRSet lock released: rte_1 states = %v, want srv_1 withdrawn", got1)
	}
}

type cfSlowWithdrawRecorder struct {
	Recorder
	db   *store.DB
	cf   *dnsproviders.Cloudflare
	zone dnsproviders.Zone
	cfID string
}

func (r *cfSlowWithdrawRecorder) Withdraw(ctx context.Context, id string) error {
	if err := r.cf.Delete(ctx, r.zone, r.cfID); err != nil {
		return err
	}
	return r.db.Update(ctx, func(tx *store.Tx) error {
		return tx.MarkCloudflareRecord(ctx, id, store.CloudflareWithdrawn, time.Now())
	})
}

// E1: Provider calls keep their own client timeouts (15 s on Cloudflare as on
// main); the keeper must not cancel a valid 11-second Cloudflare DELETE at 10 s.
func TestKeeperAllowsElevenSecondCloudflareDeleteToComplete(t *testing.T) {
	t.Parallel()
	s := newRecordStand(t, store.SQLite)
	s.put(t, "rte_1", "app.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflarePublished)

	const cfTok = "cf-slow-delete-token-0123456789abcdefghij"
	cfAPI := cftest.New(cfTok, "example.com")
	cfID := cfAPI.Put("example.com", cftest.Record{
		Type: "A", Name: "app.example.com", Content: "192.0.2.1", TTL: 60, Comment: "dockwell inst rte_1",
	})
	cfAPI.Put("example.com", cftest.Record{
		Type: "A", Name: "app.example.com", Content: "192.0.2.2", TTL: 60, Comment: "dockwell inst rte_1",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			select {
			case <-time.After(11 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		cfAPI.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	cfClient := &dnsproviders.Cloudflare{
		Token:  cfTok,
		Base:   srv.URL + "/client/v4",
		Client: &http.Client{Timeout: 15 * time.Second},
	}
	zones, err := cfClient.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %+v, %v", zones, err)
	}
	s.records.Recorder = &cfSlowWithdrawRecorder{
		Recorder: s.records.Recorder,
		db:       s.db,
		cf:       cfClient,
		zone:     zones[0],
		cfID:     cfID,
	}

	s.set("srv_1", false)
	s.look(t, badLooks)

	if got := s.states(t, "rte_1")["192.0.2.1"]; got != store.CloudflareWithdrawn {
		t.Fatalf("11-second Cloudflare DELETE failed in keeper: state = %q, want withdrawn", got)
	}
	if recs := cfAPI.Records("example.com"); len(recs) != 1 || recs[0].Content != "192.0.2.2" {
		t.Fatalf("Cloudflare records after 11s DELETE = %+v, want only 192.0.2.2", recs)
	}
}

// dualFakeRecorder wraps fakeRecorder with optional per-provider failure injection.
type dualFakeRecorder struct {
	*fakeRecorder
	failProvider string
}

func (d *dualFakeRecorder) isFailedProvider(ctx context.Context, id string) bool {
	if d.failProvider == "" {
		return false
	}
	var provider string
	_ = d.db.View(ctx, func(tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(ctx, id)
		provider = row.Provider
		return err
	})
	return provider == d.failProvider
}

func (d *dualFakeRecorder) Withdraw(ctx context.Context, id string) error {
	if d.isFailedProvider(ctx, id) {
		return errors.New("provider unavailable")
	}
	return d.fakeRecorder.Withdraw(ctx, id)
}

func (d *dualFakeRecorder) PutBack(ctx context.Context, id string) error {
	if d.isFailedProvider(ctx, id) {
		return errors.New("provider unavailable")
	}
	return d.fakeRecorder.PutBack(ctx, id)
}

func (d *dualFakeRecorder) Readdress(ctx context.Context, id, content string) error {
	if d.isFailedProvider(ctx, id) {
		return errors.New("provider unavailable")
	}
	return d.fakeRecorder.Readdress(ctx, id, content)
}

// During a live DNS provider move (ADR 0138), fleet ingress maintains both
// providers independently: failing servers are withdrawn at both, keep-one is
// enforced independently per provider, hold-down is recorded once per tick
// (not doubled across providers), recovery restores at both, readdress updates
// both, and an error at one provider never blocks withdrawals at the other.
func TestDualProviderRecordKeeperWithdrawRestoreKeepOneAndIsolation(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.routes = []Route{{ID: "rte_dual", Environment: "env_a", Name: "www", Domain: "dual.example.com", Ingress: []string{"srv_1", "srv_2"}}}
		s.healthy = map[string]bool{"srv_1": true, "srv_2": true}
		dualRec := &dualFakeRecorder{fakeRecorder: s.rec}
		s.records.Recorder = dualRec

		putProvider := func(provider, kind, zoneID, prefix string) {
			t.Helper()
			if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
				for srv, ip := range map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"} {
					if err := tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
						ID: prefix + srv, Provider: provider, ProviderKind: kind, ZoneID: zoneID, Zone: "example.com",
						Name: "dual.example.com", Type: "A", Content: ip, TTL: 60,
						Comment: "dockwell inst rte_dual", RouteID: "rte_dual", ChangeID: "chg_1",
						State: store.CloudflarePublished, CreatedAt: time.Now(), Fleet: true, ServerID: srv,
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		putProvider("cloudflare", "cloudflare", "cf-zone", "cf-")
		putProvider("hetzner", "hetzner", "hz-zone", "hz:")

		stateByProvider := func() map[string]string {
			t.Helper()
			out := map[string]string{}
			if err := s.db.View(t.Context(), func(tx *store.Tx) error {
				rows, err := tx.CloudflareRecordsOf(t.Context(), "rte_dual")
				for i := range rows {
					out[rows[i].Provider+":"+rows[i].ServerID] = rows[i].State
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return out
		}

		// Establish healthy standing on both servers.
		s.look(t, goodLooks)

		// Fail srv_2: withdraws at BOTH Cloudflare and Hetzner in one pass, and
		// hold-down stays at holdFirst (2m), NOT doubled to 4m.
		s.set("srv_2", false)
		s.look(t, badLooks)
		got := stateByProvider()
		if got["cloudflare:srv_2"] != store.CloudflareWithdrawn || got["hetzner:srv_2"] != store.CloudflareWithdrawn {
			t.Fatalf("expected srv_2 withdrawn at both providers, got %v", got)
		}
		if got["cloudflare:srv_1"] != store.CloudflarePublished || got["hetzner:srv_1"] != store.CloudflarePublished {
			t.Fatalf("expected srv_1 kept live at both providers, got %v", got)
		}
		s.records.mu.Lock()
		h := s.records.holds[lookKey{"srv_2", "dual.example.com", IPv4}]
		holdLast := time.Duration(0)
		if h != nil {
			holdLast = h.last
		}
		s.records.mu.Unlock()
		if holdLast != holdFirst {
			t.Fatalf("hold-down last = %v, want %v (must not double across two providers)", holdLast, holdFirst)
		}

		// Now fail srv_1 too while srv_2 is withdrawn: keep-one MUST keep srv_1
		// live at BOTH providers independently.
		s.set("srv_1", false)
		s.look(t, badLooks)
		got = stateByProvider()
		if got["cloudflare:srv_1"] != store.CloudflarePublished || got["hetzner:srv_1"] != store.CloudflarePublished {
			t.Fatalf("keep-one violated across providers: %v", got)
		}

		// Recover both servers past hold-down: srv_2 is put back at BOTH providers.
		s.set("srv_1", true)
		s.set("srv_2", true)
		s.now = s.now.Add(holdFirst + time.Second)
		s.look(t, goodLooks)
		got = stateByProvider()
		if got["cloudflare:srv_2"] != store.CloudflarePublished || got["hetzner:srv_2"] != store.CloudflarePublished {
			t.Fatalf("expected srv_2 restored at both providers, got %v", got)
		}

		// Error isolation: make Cloudflare fail while srv_2 fails again. Hetzner
		// must STILL withdraw srv_2 in the same tick even though Cloudflare errored.
		dualRec.failProvider = "cloudflare"
		s.set("srv_2", false)
		s.look(t, badLooks)
		got = stateByProvider()
		if got["hetzner:srv_2"] != store.CloudflareWithdrawn {
			t.Fatalf("Cloudflare error blocked Hetzner withdrawal: %v", got)
		}
		if got["cloudflare:srv_2"] != store.CloudflarePublished {
			t.Fatalf("unexpected Cloudflare state when failing: %v", got)
		}
		dualRec.failProvider = ""

		// Readdress srv_1: updates BOTH Cloudflare and Hetzner receipts.
		s.mu.Lock()
		s.addresses["srv_1"] = []netip.Addr{netip.MustParseAddr("198.51.100.11")}
		s.mu.Unlock()
		s.now = s.now.Add(retryMost)
		s.look(t, 1)
		if err := s.db.View(t.Context(), func(tx *store.Tx) error {
			rows, err := tx.CloudflareRecordsOf(t.Context(), "rte_dual")
			if err != nil {
				return err
			}
			seen := map[string]string{}
			for i := range rows {
				if rows[i].ServerID == "srv_1" {
					seen[rows[i].Provider] = rows[i].Content
				}
			}
			if seen["cloudflare"] != "198.51.100.11" || seen["hetzner"] != "198.51.100.11" {
				t.Fatalf("readdress did not update both providers: %v", seen)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// D3: Retry backoff is isolated per (route, provider, zone) scope. When one
// provider refuses repeatedly during a move and builds a multi-minute backoff,
// another failing server must still leave the healthy provider within ADR 0120's
// 30-second budget, and Troubles must name the failing provider.
func TestDualProviderRecordKeeperBackoffIsolatedPerProvider(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newRecordStand(t, b)
		s.routes = []Route{{ID: "rte_dual", Environment: "env_a", Name: "www", Domain: "dual.example.com", Ingress: []string{"srv_1", "srv_2", "srv_3"}}}
		s.healthy = map[string]bool{"srv_1": true, "srv_2": true, "srv_3": true}
		dualRec := &dualFakeRecorder{fakeRecorder: s.rec}
		s.records.Recorder = dualRec

		putProvider := func(provider, kind, zoneID, prefix string) {
			t.Helper()
			if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
				for srv, ip := range map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2", "srv_3": "192.0.2.3"} {
					if err := tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
						ID: prefix + srv, Provider: provider, ProviderKind: kind, ZoneID: zoneID, Zone: "example.com",
						Name: "dual.example.com", Type: "A", Content: ip, TTL: 60,
						Comment: "dockwell inst rte_dual", RouteID: "rte_dual", ChangeID: "chg_1",
						State: store.CloudflarePublished, CreatedAt: time.Now(), Fleet: true, ServerID: srv,
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		putProvider("cloudflare", "cloudflare", "cf-zone", "cf-")
		putProvider("hetzner", "hetzner", "hz-zone", "hz:")

		stateByProvider := func() map[string]string {
			t.Helper()
			out := map[string]string{}
			if err := s.db.View(t.Context(), func(tx *store.Tx) error {
				rows, err := tx.CloudflareRecordsOf(t.Context(), "rte_dual")
				for i := range rows {
					out[rows[i].Provider+":"+rows[i].ServerID] = rows[i].State
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return out
		}

		// Establish healthy standing across all three servers.
		s.look(t, goodLooks)

		// Hetzner starts refusing all writes. Fail srv_2 and tick through
		// several backoff escalations (~3 minutes) so Hetzner sits in a
		// multi-minute backoff window.
		dualRec.failProvider = "hetzner"
		s.set("srv_2", false)
		s.look(t, badLooks)
		got := stateByProvider()
		if got["cloudflare:srv_2"] != store.CloudflareWithdrawn || got["hetzner:srv_2"] != store.CloudflarePublished {
			t.Fatalf("after srv_2 failed with Hetzner down: %v", got)
		}
		// Advance through two retry cycles so Hetzner's backoff grows past 2m.
		s.now = s.now.Add(retryFirst + time.Second)
		s.look(t, 1) // retry #2 -> wait = 1m
		s.now = s.now.Add(2*retryFirst + time.Second)
		s.look(t, 1) // retry #3 -> wait = 2m
		s.now = s.now.Add(4*retryFirst + time.Second)
		s.look(t, 1) // retry #4 -> wait = 4m (multi-minute backoff now active)

		// Now srv_3 fails while Hetzner has nearly 4 full minutes of backoff left.
		// Measure virtual elapsed time from failure until Cloudflare withdraws srv_3.
		failedAt := s.now
		s.set("srv_3", false)
		s.look(t, badLooks)
		elapsed := s.now.Sub(failedAt)
		got = stateByProvider()
		if got["cloudflare:srv_3"] != store.CloudflareWithdrawn {
			t.Fatalf("Hetzner backoff delayed Cloudflare withdrawal of srv_3 after %s: %v", elapsed, got)
		}
		if elapsed > 30*time.Second {
			t.Fatalf("Cloudflare withdrawal took %s, exceeding ADR 0120 30s budget", elapsed)
		}
		if got["hetzner:srv_3"] != store.CloudflarePublished {
			t.Fatalf("Hetzner unexpectedly mutated while refusing: %v", got)
		}

		// Troubles must report one finding for the domain naming the failing provider (hetzner).
		troubles := s.records.Troubles()
		var matching []Trouble
		for _, tr := range troubles {
			if tr.Domain == "dual.example.com" {
				matching = append(matching, tr)
			}
		}
		if len(matching) != 1 || matching[0].Provider != "hetzner" || matching[0].Problem == "" {
			t.Fatalf("Troubles for dual.example.com = %+v, want 1 trouble naming hetzner", matching)
		}

		// Once Hetzner recovers and its backoff elapses, both srv_2 and srv_3
		// are withdrawn at Hetzner and the trouble clears.
		dualRec.failProvider = ""
		s.now = s.now.Add(retryMost + time.Second)
		s.look(t, 1)
		got = stateByProvider()
		if got["hetzner:srv_2"] != store.CloudflareWithdrawn || got["hetzner:srv_3"] != store.CloudflareWithdrawn {
			t.Fatalf("Hetzner did not catch up after recovery: %v", got)
		}
		for _, tr := range s.records.Troubles() {
			if tr.Domain == "dual.example.com" && tr.Problem != "" {
				t.Fatalf("unexpected trouble remaining after Hetzner recovered: %+v", tr)
			}
		}
	})
}

// blockedWithdrawal holds Cloudflare's call open until the test lets it finish.
type blockedWithdrawal struct {
	*fakeRecorder
	blocked, release chan struct{}
	peerDone         chan string
	first            sync.Once
}

func (f *blockedWithdrawal) Withdraw(ctx context.Context, id string) error {
	if strings.HasPrefix(id, "hz:") {
		if err := f.fakeRecorder.Withdraw(ctx, id); err != nil {
			return err
		}
		f.peerDone <- id
		return nil
	}
	f.first.Do(func() { close(f.blocked) })
	select {
	case <-f.release:
		return errors.New("the DNS provider did not answer")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDualProviderRecordKeeperWithdrawsWhilePeerIsBlocked(t *testing.T) {
	t.Parallel()
	s := newRecordStand(t, store.SQLite)
	s.routes = append(s.routes, Route{ID: "rte_2", Domain: "other.example.com", Ingress: []string{"srv_1", "srv_2"}})
	s.put(t, "rte_2", "other.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflarePublished)
	if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		if err != nil {
			return err
		}
		for _, row := range rows {
			row.ID = "hz:" + row.ID
			row.Provider, row.ProviderKind, row.ZoneID = "hetzner", "hetzner", "hz-zone"
			if err := tx.PutCloudflareRecord(t.Context(), row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.look(t, goodLooks)
	f := &blockedWithdrawal{fakeRecorder: s.rec, blocked: make(chan struct{}), release: make(chan struct{}), peerDone: make(chan string, 2)}
	s.records.Recorder = f
	s.set("srv_2", false)
	s.look(t, badLooks-1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.records.Look(ctx) }()
	defer func() {
		close(f.release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-f.blocked:
	case <-ctx.Done():
		t.Fatal("Cloudflare did not attempt the withdrawal")
	}
	for _, want := range []string{"hz:rte_1-192.0.2.2", "hz:rte_2-192.0.2.2"} {
		select {
		case got := <-f.peerDone:
			if got != want {
				t.Fatalf("withdrew %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("%s waited on Cloudflare's blocked call", want)
		}
	}
}

func TestProviderQueueDoesNotReportUnstartedWithdrawals(t *testing.T) {
	t.Parallel()
	s := newRecordStand(t, store.SQLite)
	s.routes = append(s.routes, Route{ID: "rte_2", Domain: "other.example.com", Ingress: []string{"srv_1", "srv_2"}})
	s.put(t, "rte_2", "other.example.com", "A", map[string]string{"srv_1": "192.0.2.1", "srv_2": "192.0.2.2"}, store.CloudflarePublished)
	s.look(t, goodLooks)
	f := &blockedWithdrawal{fakeRecorder: s.rec, blocked: make(chan struct{}), release: make(chan struct{})}
	s.records.Recorder = f
	s.set("srv_2", false)
	s.look(t, badLooks-1)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.records.Look(ctx) }()
	select {
	case <-f.blocked:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("the provider queue did not start")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	troubles := slices.DeleteFunc(s.records.Troubles(), func(tr Trouble) bool { return tr.Problem == "" })
	if len(troubles) != 1 || troubles[0].Domain != s.routes[0].Domain {
		t.Fatalf("only the attempted withdrawal should have a trouble: %+v", troubles)
	}
	s.records.Recorder = s.rec
	s.look(t, 1)
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(t.Context(), "rte_2-192.0.2.2")
		if err == nil && row.State != store.CloudflareWithdrawn {
			t.Fatalf("the unstarted withdrawal did not run in the next tick: %+v", row)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type pendingFirstWithdrawal struct {
	*fakeRecorder
	first string
}

func (r *pendingFirstWithdrawal) Withdraw(ctx context.Context, id string) error {
	if r.first == "" {
		r.first = id
	}
	if id == r.first {
		return dnswork.ErrRemovalPending
	}
	return r.fakeRecorder.Withdraw(ctx, id)
}

func TestKeeperContinuesPastPendingWithdrawal(t *testing.T) {
	s := newRecordStand(t, store.SQLite)
	rec := &pendingFirstWithdrawal{fakeRecorder: s.rec}
	s.records.Recorder = rec
	s.set("srv_1", false)
	s.set("srv_2", false)
	s.look(t, badLooks)
	if rec.first == "" || len(rec.withdraw) != 1 || rec.withdraw[0] == rec.first {
		t.Fatalf("pending %q, withdrawn %v", rec.first, rec.withdraw)
	}
}

type unconfirmedReaddress struct{ *fakeRecorder }

func (r unconfirmedReaddress) Readdress(context.Context, string, string) error {
	return errors.Join(dnswork.ErrRemovalPending, errors.New("lost removal response"))
}

func TestKeeperWarnsAboutUnconfirmedOldAddress(t *testing.T) {
	s := newRecordStand(t, store.SQLite)
	var logs bytes.Buffer
	s.records.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	s.records.Recorder = unconfirmedReaddress{s.rec}
	s.look(t, goodLooks)
	s.addresses["srv_3"] = []netip.Addr{netip.MustParseAddr("192.0.2.33")}
	s.look(t, 1)
	for _, want := range []string{"level=WARN", "app.example.com", "192.0.2.3", "lost removal response"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("missing %q in %s", want, logs.String())
		}
	}
}

func TestIPv4FailureRequiresThreeConsecutiveBadLooks(t *testing.T) {
	r := Records{looks: map[lookKey]*looks{}}
	k := lookKey{"srv_1", "shop.example.com", IPv4}
	for _, v := range []struct{ healthy, known, failed bool }{
		{false, true, false},
		{false, true, false},
		{false, false, false},
		{false, true, false},
		{false, true, false},
		{false, true, true},
		{true, true, false},
	} {
		r.look(k, v.healthy, v.known)
		if r.IPv4Failed("srv_1", "shop.example.com") != v.failed {
			t.Fatal(v)
		}
	}
}
