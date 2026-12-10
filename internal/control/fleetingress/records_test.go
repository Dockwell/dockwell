// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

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

type blockingWithdrawRecorder struct {
	Recorder
	blockID string
	blocked chan struct{}
}

func (b *blockingWithdrawRecorder) Withdraw(ctx context.Context, id string) error {
	if id == b.blockID {
		select {
		case b.blocked <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return b.Recorder.Withdraw(ctx, id)
}

// D10: A stalled DNS provider call on one route times out under AttemptTimeout
// so the keeper moves on to reconcile other routes and retries the stalled
// route on a later tick.
func TestKeeperBoundsStalledAttemptAndMovesOnToNextRoute(t *testing.T) {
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

	blocker := &blockingWithdrawRecorder{Recorder: s.records.Recorder, blockID: rte1ID, blocked: make(chan struct{}, 1)}
	s.records.Recorder = blocker
	s.records.AttemptTimeout = 50 * time.Millisecond

	s.set("srv_1", false)
	s.look(t, badLooks)

	// rte_1 stalled and timed out, yet rte_2 was STILL reconciled in the same tick!
	got2 := s.states(t, "rte_2")
	if got2["192.0.2.1"] != store.CloudflareWithdrawn {
		t.Fatalf("second route was blocked behind stalled first route: rte_2 states = %v, want srv_1 withdrawn", got2)
	}
	// Once the stall clears and retry backoff elapses, rte_1 retries and succeeds.
	blocker.blockID = ""
	s.now = s.now.Add(2 * time.Minute)
	s.look(t, 1)
	got1 := s.states(t, "rte_1")
	if got1["192.0.2.1"] != store.CloudflareWithdrawn {
		t.Fatalf("first route did not recover on retry: rte_1 states = %v, want srv_1 withdrawn", got1)
	}
}
