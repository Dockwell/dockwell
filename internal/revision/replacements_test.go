// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// changesNamed counts the changes whose summary starts with prefix, by state.
func changesNamed(t *testing.T, db *store.DB, prefix string) map[string]int {
	t.Helper()
	out := map[string]int{}
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		cs, err := tx.ListChanges(t.Context(), store.ChangePage{}, 100)
		for i := range cs {
			if strings.HasPrefix(cs[i].Summary, prefix) {
				out[cs[i].State]++
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func tracked(t *testing.T, db *store.DB) map[string]Replacement {
	t.Helper()
	var m map[string]Replacement
	if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
		m, err = readReplacements(t.Context(), tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return m
}

// A recovery the guard keeps refusing leaves nothing behind: it adds its
// replacement once, proposes no removal it would refuse, so no refused plan piles
// up, and once the guard lets the copy go, it goes, and nothing stays tracked
// (the re-check's M7).
func TestARefusedRecoveryLeavesNothingBehind(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		web := scaled(env, 1, "pool:web")
		apply(t, e, propose(t, e, "Pool labels", labelled("srv_A", map[string]string{"pool": "web"}),
			labelled("srv_B", map[string]string{"pool": "web"}), labelled("srv_C", map[string]string{"pool": "web"})))
		apply(t, e, propose(t, e, "Run web", web))
		servedRoute(t, db, env, "app.example.com")
		enable := true
		p, err := e.PlanLossPolicy(ctx, "", "web", &enable, 0, restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, p)
		guard := &fleetRefuses{refuse: true}
		e.SetFleetProver(guard)
		f["srv_A"].online.Store(false)
		now := time.Now()
		useLossClock(e, f, map[string]time.Time{"srv_A": now.Add(-10 * time.Minute)}, now)
		check := func() {
			t.Helper()
			if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			e.Wait()
		}
		for range 4 {
			check()
		}
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("a refused recovery didn't keep the copy beside its replacement: %v", got)
		}
		if got := changesNamed(t, db, "Replace lost replica of web"); len(got) != 0 {
			t.Errorf("refused removals were proposed and left behind: %v", got)
		}
		if got := changesNamed(t, db, "Add a replica of web"); got[string(store.ChangeApplied)] != 1 || len(got) != 1 {
			t.Errorf("the replacement was added other than once: %v", got)
		}
		if m := tracked(t, db); len(m) != 1 {
			t.Errorf("the replacement isn't tracked: %+v", m)
		}
		refusals, err := e.FleetRefusals(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = refusals // the clock starts; 30 minutes haven't passed
		guard.refuse = false
		check()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Fatalf("the copy stayed once the guard let it go: %v", got)
		}
		if m := tracked(t, db); len(m) != 0 {
			t.Errorf("a replacement whose source came off is still tracked: %+v", m)
		}
	})
}

// A refusal is known by its domain, the kind of change and the servers it takes
// off, not by its summary: a change with the same words for another domain
// leaves its clock alone, and a kept rollback's goes with the domain's last
// route (the re-check's M7).
func TestARefusalIsKnownByWhatItsOf(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
	ctx := t.Context()
	env := production(t, db)
	servedRoute(t, db, env, "app.example.com")
	servedRoute(t, db, env, "elsewhere.example.com")
	c := store.Change{ID: "chg_one", Summary: "Replace lost replica of web", Actor: SystemActor}
	e.fleetRefused(ctx, c, gaps(4), system, "loss", []string{"srv_A"})
	e.fleetPassed(ctx, &FleetOutage{Touched: []string{"elsewhere.example.com"}}, "loss", []string{"srv_A"})
	if _, ok, err := e.FleetRefusalOf(ctx, "app.example.com"); !ok || err != nil {
		t.Errorf("a change for another domain cleared its clock: %v", err)
	}
	e.fleetPassed(ctx, &FleetOutage{Touched: []string{"app.example.com"}}, "loss", []string{"srv_B"})
	if _, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); !ok {
		t.Error("a change taking another server off cleared its clock")
	}
	e.fleetPassed(ctx, &FleetOutage{Touched: []string{"app.example.com"}}, "loss", []string{"srv_A"})
	if got, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); ok {
		t.Errorf("the same recovery committing left its refusal: %+v", got)
	}
	// A rollback kept web-2 on the domain; its route goes, and so does the refusal.
	e.keptRefusals(ctx, c, gaps(4), []Note{{Names: []string{"app.example.com"}, ServerIDs: []string{"srv_B"}}})
	if _, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); !ok {
		t.Fatal("the kept rollback wasn't recorded")
	}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_delete", Summary: "Delete the route", Actor: "usr_test", State: store.ChangeApplied, CreatedAt: time.Now(), Plan: []byte("{}")}); err != nil {
			return err
		}
		row, err := tx.GetResource(ctx, string(routeKind), env, "app")
		if err != nil {
			return err
		}
		_, err = tx.AddRevision(ctx, store.NewRevision{Kind: string(routeKind), Scope: env, Name: "app", ID: row.ID, Number: row.Revision + 1, Change: "chg_delete", At: time.Now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.fleetPassed(ctx, nil, "change", nil)
	e.fleetRefused(ctx, store.Change{Summary: "Something else", Actor: SystemActor}, gapsOf("elsewhere.example.com", 4), system, "change", nil)
	if got, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); ok {
		t.Errorf("a kept rollback outlived its domain's last route: %+v", got)
	}
}

// New labels on a server reach the guard, as they decide whether it may be a
// Hetzner entry's target (the re-check's M6).
func TestARelabelReachesTheGuard(t *testing.T) {
	it := item{
		ref:     resource.Ref{Kind: hostKind, Scope: "srv_A", Name: "host"},
		current: &resourcev1.ServerHost{Labels: map[string]string{"pool": "web"}},
		spec:    &resourcev1.ServerHost{Labels: map[string]string{"pool": "other"}},
	}
	if !it.changes() {
		t.Fatal("the relabel isn't a change")
	}
	if len(fleetEdits([]item{it})) == 0 {
		t.Error("taking a server out of a pool never reaches the guard")
	}
}

// A drain the guard would refuse runs replacement first (ADR 0147, the
// re-check's H3): the one plan a person approves cordons web-1 and adds web's
// replacement beside it, and refuses nothing; web-1 reads as draining while the
// source waits; nothing is proposed while the guard refuses taking it off, and
// once the guard lets it, it comes off in a change of its own, and nothing stays
// tracked. A drain the guard passes is one change, as it always was.
func TestADrainRunsReplacementFirst(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		web := scaled(env, 1, "")
		apply(t, e, propose(t, e, "Run web", web))
		servedRoute(t, db, env, "app.example.com")
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Fatalf("web runs on %v, not srv_A", got)
		}
		guard := &fleetRefuses{refuse: true}
		e.SetFleetProver(guard)

		p, err := e.Drain(ctx, []string{"srv_A"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if p.FleetOutage.Refused() || len(p.Replaces) != 1 || p.Replaces[0].Source != "srv_A" {
			t.Fatalf("the drain wasn't planned replacement first: refused %v, replaces %+v", p.FleetOutage.Refused(), p.Replaces)
		}
		if !slices.ContainsFunc(p.Notes, func(n Note) bool { return n.Reason == "drain_replacing" }) {
			t.Errorf("the plan doesn't say the source waits: %+v", p.Notes)
		}
		apply(t, e, p)
		e.Wait()
		target := p.Replaces[0].Target
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, sortedCopy([]string{"srv_A", target})) {
			t.Fatalf("the replacement didn't run beside its source: %v", got)
		}
		var draining map[string]string
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			draining, err = TrackedDrains(ctx, tx)
			return err
		}); err != nil || draining["srv_A"] != p.Change {
			t.Errorf("srv_A doesn't read as drained by %s: %v %v", p.Change, draining, err)
		}

		for range 3 {
			if err := e.finishDrains(ctx); err != nil {
				t.Fatal(err)
			}
			e.Wait()
		}
		if got := changesNamed(t, db, "Finish draining"); len(got) != 0 {
			t.Errorf("a removal the guard refuses was proposed: %v", got)
		}
		if got := placedOn(t, db, web.Ref); !slices.Contains(got, "srv_A") {
			t.Fatalf("the source came off while the guard refused it: %v", got)
		}

		guard.refuse = false
		if err := e.finishDrains(ctx); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{target}) {
			t.Fatalf("the source stayed once its replacement was shown serving: %v", got)
		}
		if got := changesNamed(t, db, "Finish draining"); got[string(store.ChangeApplied)] != 1 {
			t.Errorf("the source didn't come off in one change of its own: %v", got)
		}
		if m := tracked(t, db); len(m) != 0 {
			t.Errorf("a finished drain is still tracked: %+v", m)
		}

		// With the guard passing, a drain is one change, with no replacement.
		apply(t, e, propose(t, e, "Run api", Edit{Ref: resource.Ref{Kind: serviceKind, Scope: env, Name: "api"}, Spec: web.Spec, SetsPlacement: true}))
		q, err := e.Drain(ctx, []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if len(q.Replaces) != 0 {
			t.Errorf("a drain the guard passes ran replacement first: %+v", q.Replaces)
		}
	})
}

// drainedReplacementFirst runs web on srv_A alone, drains srv_A with the guard
// refusing to move it in one change, and returns the drain's change and where
// its replacement runs.
func drainedReplacementFirst(t *testing.T, e *Engine, db *store.DB, env string, guard *fleetRefuses) (string, string, Edit) {
	t.Helper()
	web := scaled(env, 1, "")
	apply(t, e, propose(t, e, "Run web", web))
	servedRoute(t, db, env, "app.example.com")
	e.SetFleetProver(guard)
	p, err := e.Drain(t.Context(), []string{"srv_A"}, "", By{Actor: "usr_test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Replaces) != 1 {
		t.Fatalf("the drain wasn't planned replacement first: %+v", p.Replaces)
	}
	apply(t, e, p)
	e.Wait()
	return p.Change, p.Replaces[0].Target, web
}

// Uncordoning a server whose drain still waits on a replacement ends the drain
// cleanly (ADR 0147): the uncordon takes the replacement off again, through the
// guard, the source stays, and nothing stays tracked.
func TestAnUncordonEndsAWaitingDrain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		guard := &fleetRefuses{refuse: true}
		_, target, web := drainedReplacementFirst(t, e, db, env, guard)
		p, err := e.Cordon(ctx, []string{"srv_A"}, false, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(p.Notes, func(n Note) bool { return n.Reason == "drain_cancelled" }) {
			t.Errorf("the uncordon doesn't say the drain ends: %+v", p.Notes)
		}
		if p.FleetOutage.Refused() {
			t.Fatalf("taking the replacement off again was refused: %+v", p.FleetOutage)
		}
		apply(t, e, p)
		e.Wait()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Errorf("web isn't back on its source alone, its replacement on %s off: %v", target, got)
		}
		if m := tracked(t, db); len(m) != 0 {
			t.Errorf("an ended drain is still tracked: %+v", m)
		}
		// Nothing comes off the source later.
		guard.refuse = false
		if err := e.finishDrains(ctx); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Errorf("the ended drain took web off srv_A after all: %v", got)
		}
	})
}

// Undoing a replacement-first drain after its second step puts it back the way
// a person reads it: web runs on the drained server again, its replacement
// comes off, the server takes replicas again, and the guard reads it (ADR 0147).
func TestUndoAfterADrainsSecondStep(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		guard := &fleetRefuses{refuse: true}
		drain, target, web := drainedReplacementFirst(t, e, db, env, guard)
		guard.refuse = false
		if err := e.finishDrains(ctx); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{target}) {
			t.Fatalf("the drain's second step didn't take web off srv_A: %v", got)
		}
		u, err := e.Undo(ctx, drain, By{Actor: "usr_test"})
		if err != nil {
			t.Fatalf("undoing the drain after its second step: %v", err)
		}
		apply(t, e, u)
		e.Wait()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Errorf("undoing the drain left web on %v, want srv_A, where it ran before", got)
		}
		cordoned := true
		if err := db.View(ctx, func(tx *store.Tx) error {
			hosts, err := e.hostsOf(ctx, tx)
			cordoned = hosts["srv_A"].GetCordoned()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if cordoned {
			t.Error("undoing the drain left srv_A cordoned")
		}
		if m := tracked(t, db); len(m) != 0 {
			t.Errorf("an undone drain is still tracked: %+v", m)
		}
	})
}
