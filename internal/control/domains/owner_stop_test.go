// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"log/slog"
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

// The automatic stop of a server that left an owner-kept domain's DNS goes
// through the fleet guard and never accepts an outage (ADR 0147): while web-1,
// the server left, isn't shown to serve the domain, it's refused, nothing is
// left proposed, the refusal is kept for Traffic path, and it's tried again on
// the next tick; once web-1 is shown serving, the next tick stops web-2.
func TestTheAutomaticOwnerKeptStopWaitsForAProvenServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		const domain, a, b = "shop.example.com", "srv_a", "srv_b"
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		logger := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(ctx, db, logger); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		now := time.Now().Truncate(time.Second)
		clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
		advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for id, name := range map[string]string{a: "web-1", b: "web-2"} {
				if err := tx.CreateServer(ctx, store.Server{ID: id, Name: name, CreatedAt: now, CertSerial: id, CertNotAfter: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		kinds := resource.NewRegistry(&service.Driver{}, &route.Driver{})
		keeper := secretstest.Keeper(db, kinds)
		eng := revision.New(db, kinds, &answeringFleet{}, keeper, logger)
		eng.SetClock(clock)
		var env string
		if err := db.View(ctx, func(tx *store.Tx) error {
			tr, err := scope.Load(ctx, tx)
			if err == nil {
				env = tr.Projects[0].Environments[0].ID
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// web-2 left the domain on the private network: it keeps serving, marked
		// leaving, until DNS stops sending visitors there.
		plan, err := eng.Propose(ctx, revision.Proposal{Summary: "Serve shop", Actor: "user:usr_1", Edits: []revision.Edit{
			{Ref: resource.Ref{Kind: service.Kind, Scope: env, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: []string{a, b}},
			{
				Ref: resource.Ref{Kind: route.Kind, Scope: env, Name: "main"},
				Spec: &resourcev1.Route{Domain: domain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{
					OwnerDns: true, Leaving: []*resourcev1.RouteFleetLeaving{{ServerId: b, SinceUnix: now.Add(-time.Hour).Unix()}},
				}},
				Servers: []string{a, b},
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, plan.Change); err != nil {
			t.Fatal(err)
		}
		servers := []*v1.Server{
			{Id: a, Name: "web-1", Connection: v1.Connection_CONNECTION_CONNECTED, Network: &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: "192.0.2.1"}}},
			{Id: b, Name: "web-2", Connection: v1.Connection_CONNECTION_CONNECTED, Network: &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: "192.0.2.2"}}},
		}
		healthy := map[string]bool{}
		rec := &fleetingress.Records{
			DB: db, Decoder: keeper, Now: clock,
			Addresses: func() map[string][]netip.Addr {
				return map[string][]netip.Addr{a: {netip.MustParseAddr("192.0.2.1")}, b: {netip.MustParseAddr("192.0.2.2")}}
			},
			Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
				mu.Lock()
				defer mu.Unlock()
				return healthy[server], true
			},
		}
		seen := map[string]uint32{"192.0.2.1": 60, "192.0.2.2": 60}
		o := &fleetingress.OwnerDNS{Records: rec, Servers: func() []*v1.Server { return servers }, KeysConfirmed: revision.KeysConfirmed, Read: func(context.Context, string) (map[string]uint32, bool) {
			mu.Lock()
			defer mu.Unlock()
			return maps(seen), true
		}}
		eng.SetFleetProver(&fleetguard.Guard{
			DB: db, Decoder: keeper, Records: rec, Owner: o.Guard, Now: clock,
			Status: func(context.Context, string) (*agentv1.FleetStatusResult, time.Time, error) {
				return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{
					{Environment: env, Name: "main", Address: "10.0.0.1:8080", Healthy: true, FleetAddressReady: true},
				}}, clock(), nil
			},
		})
		ret := &Returns{DB: db, Decoder: keeper, Engine: eng, Logger: logger, Owner: o, Ready: func(string) bool { return true }}
		placed := func() []string {
			t.Helper()
			var on []string
			if err := db.View(ctx, func(tx *store.Tx) error {
				row, err := tx.GetResource(ctx, "route", env, "main")
				if err != nil {
					return err
				}
				on, err = tx.Placement(ctx, row.ID, row.Revision)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			slices.Sort(on)
			return on
		}
		look := func() {
			t.Helper()
			for range 2 {
				if err := rec.Look(ctx); err != nil {
					t.Fatal(err)
				}
			}
		}
		// DNS sends visitors to both, then drops web-2's address, and its TTL runs out.
		if err := ret.Once(ctx); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		delete(seen, "192.0.2.2")
		mu.Unlock()
		advance(time.Minute)
		if err := ret.Once(ctx); err != nil {
			t.Fatal(err)
		}
		advance(2 * time.Minute)

		// web-1 isn't shown serving: the stop is refused, and waits.
		look()
		for range 2 {
			if err := ret.Once(ctx); err != nil {
				t.Fatalf("a refused automatic stop is an error: %v", err)
			}
			if got := placed(); !slices.Equal(got, []string{a, b}) {
				t.Fatalf("web-2 stopped though web-1 isn't shown serving: %v", got)
			}
			advance(time.Minute)
		}
		if r, ok, err := eng.FleetRefusalOf(ctx, domain); err != nil || !ok || !slices.Equal(r.ServerIDs, []string{b}) {
			t.Fatalf("the refusal isn't kept for Traffic path: %+v %v %v", r, ok, err)
		}
		changes, err := eng.Changes(ctx, store.ChangePage{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range changes {
			if c.State == store.ChangePlanned {
				t.Errorf("a refused automatic stop was left proposed: %s", c.Summary)
			}
		}

		// web-1 is shown serving, and its address is in DNS: the next tick stops web-2.
		mu.Lock()
		healthy[a] = true
		mu.Unlock()
		look()
		if err := ret.Once(ctx); err != nil {
			t.Fatal(err)
		}
		if got := placed(); !slices.Equal(got, []string{a}) {
			t.Fatalf("web-2 kept serving once web-1 was shown serving: %v", got)
		}
		if _, ok, err := eng.FleetRefusalOf(ctx, domain); err != nil || ok {
			t.Errorf("the refusal outlived the stop: %v %v", ok, err)
		}
	})
}

func maps(m map[string]uint32) map[string]uint32 {
	out := make(map[string]uint32, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
