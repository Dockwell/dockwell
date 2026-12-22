// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

const stopDomain, stopA, stopB = "shop.example.com", "srv_a", "srv_b"

// stopStand is shop.example.com, whose records its owner keeps, served from
// web-1 and web-2, with web-2 leaving on the private network: it keeps serving,
// marked leaving, until DNS stops sending visitors there. The real engine runs
// with the fleet guard, owner DNS reads what seen holds, and web-1 is shown
// serving once healthy says so.
type stopStand struct {
	t       *testing.T
	db      *store.DB
	eng     *revision.Engine
	ret     *Returns
	rec     *fleetingress.Records
	owner   *fleetingress.OwnerDNS
	env     string
	mu      sync.Mutex
	now     time.Time
	seen    map[string]uint32
	healthy map[string]bool
	// onRead, when set, runs as each reading is taken, under mu.
	onRead func()
}

func newStopStand(t *testing.T, backend store.Backend) *stopStand {
	t.Helper()
	return newStopStandTTL(t, backend, 60)
}

// newStopStandTTL is newStopStand with web-2's address seen in DNS with ttl.
func newStopStandTTL(t *testing.T, backend store.Backend, ttl uint32) *stopStand {
	t.Helper()
	ctx := t.Context()
	db, _ := storetest.Open(t, backend)
	logger := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(ctx, db, logger); err != nil {
		t.Fatal(err)
	}
	s := &stopStand{t: t, db: db, now: time.Now().Truncate(time.Second), seen: map[string]uint32{"192.0.2.1": 60, "192.0.2.2": ttl}, healthy: map[string]bool{}}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		for id, name := range map[string]string{stopA: "web-1", stopB: "web-2"} {
			if err := tx.CreateServer(ctx, store.Server{ID: id, Name: name, CreatedAt: s.now, CertSerial: id, CertNotAfter: s.now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(&service.Driver{}, &route.Driver{})
	keeper := secretstest.Keeper(db, kinds)
	s.eng = revision.New(db, kinds, &answeringFleet{}, keeper, logger)
	s.eng.SetClock(s.clock)
	if err := db.View(ctx, func(tx *store.Tx) error {
		tr, err := scope.Load(ctx, tx)
		if err == nil {
			s.env = tr.Projects[0].Environments[0].ID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := s.eng.Propose(ctx, revision.Proposal{Summary: "Serve shop", Actor: "user:usr_1", Edits: []revision.Edit{
		{Ref: resource.Ref{Kind: service.Kind, Scope: s.env, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: []string{stopA, stopB}},
		{
			Ref: resource.Ref{Kind: route.Kind, Scope: s.env, Name: "main"},
			Spec: &resourcev1.Route{Domain: stopDomain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{
				OwnerDns: true, Leaving: []*resourcev1.RouteFleetLeaving{{ServerId: stopB, SinceUnix: s.now.Add(-time.Hour).Unix()}},
			}},
			Servers: []string{stopA, stopB},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.eng.Apply(ctx, plan.Change); err != nil {
		t.Fatal(err)
	}
	servers := []*v1.Server{
		{Id: stopA, Name: "web-1", Connection: v1.Connection_CONNECTION_CONNECTED, Network: &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: "192.0.2.1"}}},
		{Id: stopB, Name: "web-2", Connection: v1.Connection_CONNECTION_CONNECTED, Network: &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: "192.0.2.2"}}},
	}
	s.rec = &fleetingress.Records{
		DB: db, Decoder: keeper, Now: s.clock,
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{stopA: {netip.MustParseAddr("192.0.2.1")}, stopB: {netip.MustParseAddr("192.0.2.2")}}
		},
		Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.healthy[server], true
		},
	}
	o := &fleetingress.OwnerDNS{Records: s.rec, Servers: func() []*v1.Server { return servers }, KeysConfirmed: revision.KeysConfirmed, Read: func(context.Context, string) (map[string]uint32, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.onRead != nil {
			s.onRead()
		}
		return maps.Clone(s.seen), true
	}}
	s.eng.SetFleetProver(&fleetguard.Guard{
		DB: db, Decoder: keeper, Records: s.rec, Owner: o.Guard, Now: s.clock,
		Status: func(context.Context, string) (*agentv1.FleetStatusResult, time.Time, error) {
			return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{
				{Environment: s.env, Name: "main", Address: "10.0.0.1:8080", Healthy: true, FleetAddressReady: true},
			}}, s.clock(), nil
		},
	})
	s.owner = o
	s.ret = &Returns{DB: db, Decoder: keeper, Engine: s.eng, Logger: logger, Owner: o, Ready: func(string) bool { return true }}
	// DNS sends visitors to both, then drops web-2's address, and its TTL runs out.
	s.once()
	s.mu.Lock()
	delete(s.seen, "192.0.2.2")
	s.mu.Unlock()
	s.advance(time.Minute)
	s.once()
	s.advance(2 * time.Minute)
	return s
}

func (s *stopStand) clock() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.now }

func (s *stopStand) advance(d time.Duration) { s.mu.Lock(); s.now = s.now.Add(d); s.mu.Unlock() }

func (s *stopStand) once() {
	s.t.Helper()
	if err := s.ret.Once(s.t.Context()); err != nil {
		s.t.Fatalf("an automatic stop the guard refuses is an error: %v", err)
	}
}

// look has the record keeper look twice now, as it does every 5 s.
func (s *stopStand) look() {
	s.t.Helper()
	for range 2 {
		if err := s.rec.Look(s.t.Context()); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *stopStand) placed() []string {
	s.t.Helper()
	var on []string
	if err := s.db.View(s.t.Context(), func(tx *store.Tx) error {
		row, err := tx.GetResource(s.t.Context(), "route", s.env, "main")
		if err != nil {
			return err
		}
		on, err = tx.Placement(s.t.Context(), row.ID, row.Revision)
		return err
	}); err != nil {
		s.t.Fatal(err)
	}
	slices.Sort(on)
	return on
}

// The automatic stop of a server that left an owner-kept domain's DNS goes
// through the fleet guard and never accepts an outage (ADR 0147): while web-1,
// the server left, isn't shown to serve the domain, it's refused before
// anything is saved, so no plan is left, proposed or discarded, however many
// ticks it waits; the refusal is kept for Traffic path, and it's tried again
// on the next tick. Once web-1 is shown serving, the next tick stops web-2.
func TestTheAutomaticOwnerKeptStopWaitsForAProvenServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		s := newStopStand(t, backend)
		ctx := t.Context()
		before, err := s.eng.Changes(ctx, store.ChangePage{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		s.look()
		for range 4 {
			s.once()
			if got := s.placed(); !slices.Equal(got, []string{stopA, stopB}) {
				t.Fatalf("web-2 stopped though web-1 isn't shown serving: %v", got)
			}
			s.advance(time.Minute)
		}
		if r, ok, err := s.eng.FleetRefusalOf(ctx, stopDomain); err != nil || !ok || !slices.Equal(r.ServerIDs, []string{stopB}) {
			t.Fatalf("the refusal isn't kept for Traffic path: %+v %v %v", r, ok, err)
		}
		after, err := s.eng.Changes(ctx, store.ChangePage{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before) {
			for _, c := range after[:len(after)-len(before)] {
				t.Errorf("a refused automatic stop left a %s change: %s", c.State, c.Summary)
			}
		}

		s.mu.Lock()
		s.healthy[stopA] = true
		s.mu.Unlock()
		s.look()
		s.once()
		if got := s.placed(); !slices.Equal(got, []string{stopA}) {
			t.Fatalf("web-2 kept serving once web-1 was shown serving: %v", got)
		}
		if _, ok, err := s.eng.FleetRefusalOf(ctx, stopDomain); err != nil || ok {
			t.Errorf("the refusal outlived the stop: %v %v", ok, err)
		}
	})
}

// web-2's address comes back into DNS between the tick that saw it gone and
// the guard's own readings: the stop is checked again with what DNS holds then,
// and it waits (the review's medium).
func TestTheAutomaticStopWaitsWhenTheAddressComesBack(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		s := newStopStand(t, backend)
		s.mu.Lock()
		s.healthy[stopA] = true
		reads := 0
		s.onRead = func() {
			// The tick's own reading still finds it gone; the guard's find it back.
			reads++
			if reads == 2 {
				s.seen["192.0.2.2"] = 60
			}
		}
		s.mu.Unlock()
		s.look()
		s.once()
		if got := s.placed(); !slices.Equal(got, []string{stopA, stopB}) {
			t.Errorf("web-2 stopped though DNS sends visitors to it again: %v", got)
		}
	})
}

// The address comes back at the very reading the commit takes, after the
// guard's check before it passed: the commit refuses, and the stop leaves
// nothing but its refusal, no change planned or discarded (the re-check's low).
func TestALateRefusalOfTheAutomaticStopLeavesNoChange(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		s := newStopStand(t, backend)
		ctx := t.Context()
		s.mu.Lock()
		s.healthy[stopA] = true
		reads := 0
		s.onRead = func() {
			// The tick's reading, then the guard's before anything is saved, find
			// it gone; the commit's finds it back.
			reads++
			if reads == 3 {
				s.seen["192.0.2.2"] = 60
			}
		}
		s.mu.Unlock()
		s.look()
		before, err := s.eng.Changes(ctx, store.ChangePage{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		s.once()
		if reads != 3 {
			t.Fatalf("the stand read DNS %d times, not at the tick, the check and the commit", reads)
		}
		if got := s.placed(); !slices.Equal(got, []string{stopA, stopB}) {
			t.Fatalf("web-2 stopped though DNS sends visitors to it again: %v", got)
		}
		after, err := s.eng.Changes(ctx, store.ChangePage{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before) {
			t.Errorf("a stop refused at commit left a %s change", after[0].State)
		}
		if _, ok, err := s.eng.FleetRefusalOf(ctx, stopDomain); err != nil || !ok {
			t.Errorf("the refusal isn't kept: %v %v", ok, err)
		}
	})
}

// With no TTL seen for web-2's address, the automatic stop and the guard both
// wait 48 hours after it left DNS, by the one rule they share (the re-check's
// medium 3).
func TestTheStopAndTheGuardWait48HoursWithNoTTL(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		s := newStopStandTTL(t, backend, 0)
		s.mu.Lock()
		s.healthy[stopA] = true
		s.mu.Unlock()
		s.look()
		s.once()
		if got := s.placed(); !slices.Equal(got, []string{stopA, stopB}) {
			t.Fatalf("web-2 stopped before 48 hours: %v", got)
		}
		s.advance(48 * time.Hour)
		s.look()
		s.once()
		if got := s.placed(); !slices.Equal(got, []string{stopA}) {
			t.Fatalf("web-2 kept serving 48 hours after it left DNS: %v", got)
		}
	})
}

// Traffic path shows a server in DNS only by the zone's own nameservers'
// answer: web-1's address, seen only in a resolver's cache, reads as not
// proven, and web-2's, which the nameservers answered, doesn't (the re-check's
// medium 6).
func TestTrafficPathShowsDNSProofByTheAuthoritativeAnswerAlone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		s := newStopStand(t, backend)
		ctx := t.Context()
		s.owner.Observe = func(context.Context, string, bool) (fleetingress.Reading, bool) {
			return fleetingress.Reading{
				Addresses: map[string]uint32{"192.0.2.1": 60, "192.0.2.2": 60}, Authoritative: map[string]bool{"192.0.2.2": true},
				Conclusive: true, At: s.clock(),
			}, true
		}
		s.look()
		h := &Handler{Fleet: &fleetingress.View{Owner: s.owner, Records: s.rec}}
		path := &v1.TrafficPath{Entry: &v1.TrafficEntry{}, Ingress: []*v1.TrafficIngress{{ServerId: stopA}, {ServerId: stopB}}}
		plan := &trafficDomainPlan{domain: stopDomain, entries: []string{stopA, stopB}, routes: []boundRoute{{spec: &resourcev1.Route{Domain: stopDomain, Fleet: &resourcev1.RouteFleet{OwnerDns: true}}}}}
		if err := h.ownerTraffic(ctx, path, plan, true); err != nil {
			t.Fatal(err)
		}
		if got := path.Ingress[0].GetUnprovenReason(); got != UnprovenNotSeen {
			t.Errorf("web-1, in a resolver's cache alone, reads %q", got)
		}
		if got := path.Ingress[1].GetUnprovenReason(); got != "" {
			t.Errorf("web-2, which the nameservers answered, reads %q", got)
		}
		// After a restart, until a reading is taken, the answer isn't known.
		restarted := &fleetingress.OwnerDNS{Records: s.rec, Servers: s.owner.Servers, KeysConfirmed: revision.KeysConfirmed, Read: s.owner.Read}
		h.Fleet.Owner = restarted
		path.Ingress = []*v1.TrafficIngress{{ServerId: stopA}, {ServerId: stopB}}
		if err := h.ownerTraffic(ctx, path, plan, false); err != nil {
			t.Fatal(err)
		}
		for _, ti := range path.Ingress {
			if ti.GetUnprovenReason() != UnprovenUnclear {
				t.Errorf("%s reads %q with no answer known", ti.GetServerId(), ti.GetUnprovenReason())
			}
		}
	})
}
