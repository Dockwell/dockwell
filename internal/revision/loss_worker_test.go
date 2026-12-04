// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type lossCleanupAgent struct {
	resource.Agent
	ref       resource.Ref
	blocked   atomic.Bool
	attempted chan struct{}
}

func (a *lossCleanupAgent) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if step.Ref == a.ref && step.Action == resource.ActionDelete && a.blocked.Load() {
		select {
		case a.attempted <- struct{}{}:
		default:
		}
		return errors.New("Docker temporarily refused to remove the stale container")
	}
	return a.Agent.Apply(ctx, step, desired)
}

func useLossClock(e *Engine, online fleet, seen map[string]time.Time, now time.Time) {
	e.SetClock(func() time.Time { return now })
	e.SetLive(func() map[string]Live {
		return map[string]Live{
			"srv_A": {Connected: online["srv_A"].online.Load(), LastSeen: seen["srv_A"], Known: true, MemoryFree: 0.8, CPUFree: 0.75},
			"srv_B": {Connected: online["srv_B"].online.Load(), LastSeen: seen["srv_B"], Known: true, MemoryFree: 0.5, CPUFree: 0.50},
			"srv_C": {Connected: online["srv_C"].online.Load(), LastSeen: seen["srv_C"], Known: true, MemoryFree: 0.2, CPUFree: 0.25},
		}
	})
}

func TestLossPolicyAndReplacement(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		web := scaled(env, 1, "pool:web")
		apply(t, e, propose(t, e, "Pool labels", labelled("srv_A", map[string]string{"pool": "web"}),
			labelled("srv_B", map[string]string{"pool": "web"}), labelled("srv_C", map[string]string{"pool": "web"})))
		run := propose(t, e, "Run web", web)
		apply(t, e, run)
		serviceID := run.Resources[0].ID
		enable := true
		unprivileged := place.WithCaller(ctx, place.Caller{UserID: "usr_developer"})
		if _, err := e.PlanLossPolicy(unprivileged, serviceID, "", &enable, 0, restoreBy()); !errors.Is(err, ErrNeedsRole) {
			t.Fatalf("a non-admin could propose loss recovery: %v", err)
		}
		p, err := e.PlanLossPolicy(ctx, "", "web", &enable, 0, restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		if noteOf(p, "loss_partition") != lossDuringPartition {
			t.Fatalf("partition note: %v", p.Notes)
		}
		apply(t, e, p)
		on, seconds, err := e.PoolLossPolicy(ctx, "web")
		if err != nil || !on || seconds != 300 {
			t.Fatalf("pool policy = %t / %d / %v", on, seconds, err)
		}
		if _, err := e.PlanLossPolicy(ctx, serviceID, "", &enable, 119, restoreBy()); err == nil {
			t.Fatal("short bound allowed")
		}

		f["srv_A"].online.Store(false)
		now := time.Now()
		seen := map[string]time.Time{"srv_A": now.Add(-4 * time.Minute)}
		useLossClock(e, f, seen, now)
		check := func(started time.Time) {
			t.Helper()
			if err := e.checkFleetLoss(ctx, started); err != nil {
				t.Fatal(err)
			}
			e.Wait()
		}
		start := now.Add(-time.Hour)
		check(start)
		seen["srv_A"] = now.Add(-5 * time.Minute)
		check(now.Add(-4 * time.Minute))
		f["srv_B"].online.Store(false)
		seen["srv_B"] = seen["srv_A"]
		check(start)
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Fatalf("moved while loss was uncertain: %v", got)
		}

		f["srv_B"].online.Store(true)
		pending, release, err := e.BeginFleetAdmission(ctx, "srv_A")
		if err != nil || pending {
			t.Fatalf("unexpected stale cleanup before loss recovery: %t, %v", pending, err)
		}
		check(start)
		release()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Fatalf("moved while the source was returning: %v", got)
		}
		check(start)
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Fatalf("replacement placement: %v", got)
		}
		if running(t, f["srv_A"], web.Ref) == "" || running(t, f["srv_B"], web.Ref) == "" {
			t.Fatal("expected the disconnected copy and its replacement")
		}
		var alerts []store.Alert
		if err := db.View(ctx, func(tx *store.Tx) error { var err error; alerts, err = tx.OpenAlerts(ctx); return err }); err != nil {
			t.Fatal(err)
		}
		if len(alerts) != 1 || !strings.Contains(alerts[0].Detail, "srv_A to srv_B") {
			t.Fatalf("replacement alerts: %+v", alerts)
		}
		check(start)
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Fatalf("another replica replaced the same loss: %v", got)
		}

		cleanup := &lossCleanupAgent{Agent: f["srv_A"].agent, ref: web.Ref, attempted: make(chan struct{}, 1)}
		cleanup.blocked.Store(true)
		f["srv_A"].agent = cleanup
		f["srv_A"].online.Store(true)
		const unrelated = "chg_unrelated"
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{ID: unrelated, State: store.ChangeApplying, CreatedAt: now, Plan: []byte(`{}`)})
		}); err != nil {
			t.Fatal(err)
		}
		if !e.own(unrelated) {
			t.Fatal("could not hold the unrelated change")
		}
		defer e.letGo(ctx, unrelated)
		admit, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		admitted := make(chan error, 1)
		go func() { admitted <- e.AdmitFleetServer(admit, "srv_A") }()
		select {
		case err := <-admitted:
			t.Fatalf("the returning server was admitted with its stale copy: %v", err)
		case <-cleanup.attempted:
		case <-admit.Done():
			t.Fatal("admission never attempted to remove the stale copy")
		}
		if running(t, f["srv_A"], web.Ref) == "" {
			t.Fatal("the failed removal unexpectedly removed the stale copy")
		}
		cleanup.blocked.Store(false)
		if err := <-admitted; err != nil {
			t.Fatal(err)
		}
		e.pmu.Lock()
		wokeUnrelated := e.waiters[unrelated]
		e.pmu.Unlock()
		if wokeUnrelated {
			t.Fatal("admission tried to resume an unrelated applying change")
		}
		if running(t, f["srv_A"], web.Ref) != "" || running(t, f["srv_B"], web.Ref) == "" {
			t.Fatal("returned copy was not removed before admission")
		}
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Fatalf("reconnection moved the service: %v", got)
		}
		rebalance, err := e.PlanRebalance(ctx, serviceID, "srv_A", restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, rebalance)
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Fatalf("rebalance placement: %v", got)
		}
		// A rebalance moves a replica between servers, so it's the fleet's (ADR 0130).
		if err := db.View(ctx, func(tx *store.Tx) error {
			c, err := tx.GetChange(ctx, rebalance.Change)
			if err == nil && c.Fleet != store.FleetMove {
				t.Errorf("the rebalance's fleet scope is %q, want %q", c.Fleet, store.FleetMove)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestBlockedLossAlertResolvesWhenItsReplicaNoLongerQualifies(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, condition := range []string{"source removed", "service removed", "policy disabled", "one server left"} {
			t.Run(condition, func(t *testing.T) {
				free := map[string]float64{"srv_A": 0.8, "srv_B": 0.5}
				if condition == "one server left" {
					delete(free, "srv_B")
				}
				e, f, db := setupFleet(t, b, free)
				ctx := t.Context()
				web := scaled(production(t, db), 1, "")
				p := propose(t, e, "Run web", web)
				apply(t, e, p)
				source, service := "srv_A", p.Resources[0].ID
				switch condition {
				case "source removed":
					source = "srv_removed"
				case "service removed":
					service = "svc_removed"
				}
				f["srv_A"].online.Store(false)
				if err := e.recordLossAlert(ctx, &LossMove{Source: source, ServiceID: service, Service: web.Ref}, "", false); err != nil {
					t.Fatal(err)
				}
				if err := e.resolveBlockedLossAlerts(ctx, map[string]Live{"srv_A": {}}, nil); err != nil {
					t.Fatal(err)
				}
				if err := db.View(ctx, func(tx *store.Tx) error {
					open, err := tx.OpenAlerts(ctx)
					if err == nil && len(open) != 0 {
						t.Errorf("blocked alert stayed open after %s: %+v", condition, open)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func TestLossAlertsWhenNoTargetFits(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		web := scaled(production(t, db), 1, "")
		run := propose(t, e, "Run web", web)
		apply(t, e, run)
		serviceID := run.Resources[0].ID
		enable := true
		p, err := e.PlanLossPolicy(ctx, serviceID, "", &enable, 120, restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, p)
		ap, err := e.Cordon(ctx, []string{"srv_B", "srv_C"}, true, "", restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, ap)
		now := time.Now()
		f["srv_A"].online.Store(false)
		useLossClock(e, f, map[string]time.Time{"srv_A": now.Add(-2 * time.Minute)}, now)
		for range 2 {
			if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			a, err := tx.OpenAlerts(ctx)
			if err == nil && (len(a) != 1 || !strings.Contains(a[0].Detail, "Add capacity")) {
				t.Errorf("capacity alerts: %+v", a)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		f["srv_A"].online.Store(true)
		if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			open, err := tx.OpenAlerts(ctx)
			if err == nil && len(open) != 0 {
				t.Errorf("capacity alert remained open after the source returned: %v", open)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
