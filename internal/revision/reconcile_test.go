// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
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

// tick runs the lost-replica worker's tick once, the reconciler with it, and
// waits for what it started.
func tick(t *testing.T, e *Engine, started time.Time) {
	t.Helper()
	if err := e.checkFleetLoss(t.Context(), started); err != nil {
		t.Fatal(err)
	}
	e.Wait()
}

// The reconciler's rule, from any placement, server states and desired count,
// with the guard passing and each step applied: repeated ticks reach exactly the
// desired count on servers that stay, never take a service's last copy that
// stays off, and leave no surplus or leaving copy for good (ADR 0147).
func TestTheReconcilerConverges(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 47))
	servers := []string{"s1", "s2", "s3", "s4", "s5", "s6"}
	for run := range 2000 {
		// What the system can reach: the person's placement of desired copies,
		// some copies more from replacements, and then servers leaving.
		leaving := map[string]bool{}
		for _, s := range servers {
			if rng.IntN(4) == 0 {
				leaving[s] = true
			}
		}
		stay := slices.DeleteFunc(slices.Clone(servers), func(s string) bool { return leaving[s] })
		desired := rng.IntN(len(stay) + 1)
		shuffled := slices.Clone(servers)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		placed := slices.Clone(shuffled[:min(len(servers), desired+rng.IntN(3))])
		pinned := slices.Clone(placed[:desired])
		slices.Sort(placed)
		start := fmt.Sprint(placed, leaving, desired, pinned)
		for step := range 20 {
			s := replicaState{placed: slices.Clone(placed), leaving: leaving, desired: desired, pinned: pinned, eligible: stay}
			next := nextCopyStep(s)
			if next.none() {
				break
			}
			if next.remove != "" {
				kept := 0
				for _, p := range placed {
					if !leaving[p] && p != next.remove {
						kept++
					}
				}
				if kept == 0 && !leaving[next.remove] {
					t.Fatalf("run %d, step %d from %s: took the last copy that stays off %v", run, step, start, placed)
				}
				placed = slices.DeleteFunc(placed, func(p string) bool { return p == next.remove })
			}
			placed = append(placed, next.add...)
			slices.Sort(placed)
		}
		var keep, leave int
		for _, p := range placed {
			if leaving[p] {
				leave++
			} else {
				keep++
			}
		}
		if keep < desired {
			t.Fatalf("run %d from %s: %d copies stay, want %d: %v", run, start, keep, desired, placed)
		}
		if keep > desired && desired > 0 {
			surplus := slices.ContainsFunc(placed, func(p string) bool { return !leaving[p] && !slices.Contains(pinned, p) })
			if surplus {
				t.Fatalf("run %d from %s: a surplus copy stayed: %v", run, start, placed)
			}
		}
		if leave > 0 {
			t.Fatalf("run %d from %s: a leaving copy stayed: %v", run, start, placed)
		}
	}
}

// lostStand is web, lost with srv_A, and the clock the loss worker reads.
type lostStand struct {
	e       *Engine
	f       fleet
	db      *store.DB
	web     Edit
	guard   *fleetRefuses
	started time.Time
}

// lostWeb is web, asked for one replica in pool web of three servers, with a
// loss policy, placed on srv_A, and the clock as the loss worker reads it.
func lostWeb(t *testing.T, b store.Backend) lostStand {
	t.Helper()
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
	return lostStand{e: e, f: f, db: db, web: web, guard: guard, started: now.Add(-time.Hour)}
}

// A recovery the guard keeps refusing adds its replacement once, proposes no
// removal it would refuse, so no refused plan piles up, and once the guard lets
// the copy go, it goes (the re-check's M7, by reconciliation).
func TestARefusedRecoveryLeavesNothingBehind(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		l := lostWeb(t, b)
		e, db, web, guard, started := l.e, l.db, l.web, l.guard, l.started
		for range 4 {
			tick(t, e, started)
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
		guard.refuse = false
		tick(t, e, started)
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Fatalf("the copy stayed once the guard let it go: %v", got)
		}
	})
}

// A lost server that comes back before its copy comes off leaves one copy, not
// two: back, it isn't leaving, and the copy the person's own placement didn't
// have comes off as surplus (the re-check's H2).
func TestALostServerThatReturnsLeavesOneCopy(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		l := lostWeb(t, b)
		e, f, db, web, guard, started := l.e, l.f, l.db, l.web, l.guard, l.started
		for range 2 {
			tick(t, e, started)
		}
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("the replacement didn't run beside the lost copy: %v", got)
		}
		guard.refuse = false
		f["srv_A"].online.Store(true)
		for range 4 {
			tick(t, e, started)
		}
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Errorf("after srv_A came back, web runs on %v, want srv_A alone, where the person placed it", got)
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
	if p.FleetOutage.Refused() || !slices.ContainsFunc(p.Notes, func(n Note) bool { return n.Reason == "drain_replacing" }) {
		t.Fatalf("the drain wasn't planned replacement first: refused %v, %+v", p.FleetOutage.Refused(), p.Notes)
	}
	apply(t, e, p)
	e.Wait()
	got := placedOn(t, db, web.Ref)
	if len(got) != 2 || !slices.Contains(got, "srv_A") {
		t.Fatalf("the replacement didn't run beside its source: %v", got)
	}
	target := slices.DeleteFunc(got, func(s string) bool { return s == "srv_A" })[0]
	return p.Change, target, web
}

// A drain the guard would refuse runs replacement first (ADR 0147): the one
// plan a person approves cordons srv_A and adds web's replacement; srv_A reads
// as draining, by that change, with nothing tracked; nothing is proposed while
// the guard refuses taking the source off; once it lets it, the source comes
// off in a change of its own. A drain the guard passes is one change.
func TestADrainRunsReplacementFirst(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		guard := &fleetRefuses{refuse: true}
		drain, target, web := drainedReplacementFirst(t, e, db, env, guard)
		var draining map[string]string
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			draining, err = e.DrainingServers(ctx, tx)
			return err
		}); err != nil || draining["srv_A"] != drain {
			t.Errorf("srv_A doesn't read as drained by %s: %v %v", drain, draining, err)
		}
		for range 3 {
			tick(t, e, time.Now())
		}
		if got := changesNamed(t, db, "Finish draining"); len(got) != 0 {
			t.Errorf("a removal the guard refuses was proposed: %v", got)
		}
		guard.refuse = false
		tick(t, e, time.Now())
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{target}) {
			t.Fatalf("the source stayed once its replacement was shown serving: %v", got)
		}
		if got := changesNamed(t, db, "Finish draining"); got[string(store.ChangeApplied)] != 1 {
			t.Errorf("the source didn't come off in one change of its own: %v", got)
		}
		apply(t, e, propose(t, e, "Run api", Edit{Ref: resource.Ref{Kind: serviceKind, Scope: env, Name: "api"}, Spec: web.Spec, SetsPlacement: true}))
		q, err := e.Drain(ctx, []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(q.Notes, func(n Note) bool { return n.Reason == "drain_replacing" }) {
			t.Errorf("a drain the guard passes ran replacement first: %+v", q.Notes)
		}
	})
}

// Draining a server twice adds no second replacement: the second adds nothing a
// service isn't short of, and one copy is left (the re-check's H1).
func TestARepeatedDrainLeavesOneCopy(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
	ctx := t.Context()
	env := production(t, db)
	web := app(env, "web:1", "srv_A")
	apply(t, e, propose(t, e, "Run web", web))
	servedRoute(t, db, env, "app.example.com")
	guard := &fleetRefuses{refuse: true}
	e.SetFleetProver(guard)
	p, err := e.Drain(ctx, []string{"srv_A"}, "", By{Actor: "usr_test"})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, e, p)
	e.Wait()
	if _, err := e.Drain(ctx, []string{"srv_A"}, "", By{Actor: "usr_test"}); err == nil {
		t.Error("draining srv_A again planned something more")
	}
	guard.refuse = false
	for range 3 {
		tick(t, e, time.Now())
	}
	if got := placedOn(t, db, web.Ref); len(got) != 1 || got[0] == "srv_A" {
		t.Errorf("after two drains, web runs on %v, want one copy off srv_A", got)
	}
}

// A stale recovery's replacement beside a drain's converges too: the drained
// copy comes off, then the copy beyond what the person asked for (the
// re-check's H1).
func TestADrainOverlappingARecoveryLeavesOneCopy(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
	ctx := t.Context()
	env := production(t, db)
	guard := &fleetRefuses{refuse: true}
	_, target, web := drainedReplacementFirst(t, e, db, env, guard)
	other := "srv_C"
	if target == other {
		other = "srv_B"
	}
	var it item
	if err := db.View(ctx, func(tx *store.Tx) (err error) { it, err = e.load(ctx, tx, web.Ref); return err }); err != nil {
		t.Fatal(err)
	}
	servers := append(slices.Clone(it.placed), other)
	slices.Sort(servers)
	stale, err := e.Propose(ctx, Proposal{
		Summary: "Add a replica of web beside its lost one", Actor: system.Actor, Via: system.Via, Reconciles: true,
		Edits: []Edit{{Ref: web.Ref, Spec: it.current, Base: it.base, Servers: servers}},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, e, stale)
	e.Wait()
	guard.refuse = false
	for range 4 {
		tick(t, e, time.Now())
	}
	if got := placedOn(t, db, web.Ref); len(got) != 1 {
		t.Errorf("after a drain and a stale recovery, web runs on %v, want one copy", got)
	}
}

// Scaling up while a drain waits keeps what the person asked for: two copies
// off the drained server (the re-check's M7).
func TestScalingWhileDrainingKeepsTheNewCount(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
	ctx := t.Context()
	env := production(t, db)
	guard := &fleetRefuses{refuse: true}
	_, _, web := drainedReplacementFirst(t, e, db, env, guard)
	p, err := e.Propose(ctx, Proposal{Summary: "Scale web to two", Actor: "usr_test", Edits: []Edit{scaled(env, 2, "")}})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, e, p)
	e.Wait()
	guard.refuse = false
	for range 4 {
		tick(t, e, time.Now())
	}
	if got := placedOn(t, db, web.Ref); len(got) != 2 || slices.Contains(got, "srv_A") {
		t.Errorf("scaled to two while draining srv_A, web runs on %v", got)
	}
}

// A removal that fails, and one undone, leave the drained copy to come off
// again: nothing strands an extra replica (the re-check's H3).
func TestAFailedOrUndoneRemovalConverges(t *testing.T) {
	for _, mode := range []string{"fail", "undo"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
			guard := &fleetRefuses{refuse: true}
			_, _, web := drainedReplacementFirst(t, e, db, production(t, db), guard)
			guard.refuse = false
			if mode == "fail" {
				e.SetReplicaDrain(func(_ context.Context, ref resource.Ref, s string, _, _ bool) (func(bool), error) {
					if ref == web.Ref && s == "srv_A" {
						return nil, errors.New("could not verify fence")
					}
					return func(bool) {}, nil
				})
			}
			tick(t, e, time.Now())
			e.SetReplicaDrain(nil)
			if mode == "undo" {
				var finish string
				if err := db.View(ctx, func(tx *store.Tx) error {
					cs, err := tx.ListChanges(ctx, store.ChangePage{}, 10)
					for _, c := range cs {
						if strings.HasPrefix(c.Summary, "Finish draining") {
							finish = c.ID
						}
					}
					return err
				}); err != nil || finish == "" {
					t.Fatalf("no second step to undo: %v", err)
				}
				p, err := e.Undo(ctx, finish, By{Actor: "usr_test"})
				if err != nil {
					t.Fatal(err)
				}
				apply(t, e, p)
				e.Wait()
			}
			for range 3 {
				tick(t, e, time.Now())
			}
			if got := placedOn(t, db, web.Ref); len(got) != 1 || got[0] == "srv_A" {
				t.Errorf("web runs on %v, want one copy off the draining srv_A", got)
			}
		})
	}
}

// Uncordoning a server whose drain waits ends it: srv_A isn't leaving any more,
// and the replacement, which the person's own placement didn't have, comes off
// as surplus, through the guard (ADR 0147).
func TestAnUncordonEndsAWaitingDrain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		guard := &fleetRefuses{refuse: true}
		_, _, web := drainedReplacementFirst(t, e, db, env, guard)
		p, err := e.Cordon(ctx, []string{"srv_A"}, false, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, p)
		e.Wait()
		for range 2 {
			tick(t, e, time.Now())
		}
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Errorf("after the uncordon, web runs on %v, want srv_A alone", got)
		}
	})
}

// Undoing a drain after its source came off takes it back whole: web runs on
// srv_A again, the replacement comes off, and srv_A takes replicas again.
func TestUndoAfterADrainsSecondStep(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		guard := &fleetRefuses{refuse: true}
		drain, target, web := drainedReplacementFirst(t, e, db, env, guard)
		guard.refuse = false
		tick(t, e, time.Now())
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{target}) {
			t.Fatalf("the drain's second step didn't take web off srv_A: %v", got)
		}
		u, err := e.Undo(ctx, drain, By{Actor: "usr_test"})
		if err != nil {
			t.Fatalf("undoing the drain after its second step: %v", err)
		}
		apply(t, e, u)
		e.Wait()
		tick(t, e, time.Now())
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
	})
}

// maintained is srv_A draining for a restart with web served by a fleet route,
// the guard refusing to move it in one change: a reboot, or with upgrade an
// upgrade of Docker whose starts are counted.
type maintenance struct {
	e      *Engine
	db     *store.DB
	web    Edit
	guard  *fleetRefuses
	p      *Plan
	starts *atomic.Int32
}

func maintained(t *testing.T, upgrade bool) maintenance {
	t.Helper()
	ctx := t.Context()
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
	env := production(t, db)
	web := scaled(env, 1, "")
	rolloutBackend(f["srv_A"], false)
	apply(t, e, propose(t, e, "Run web", web))
	servedRoute(t, db, env, "app.example.com")
	guard := &fleetRefuses{refuse: true}
	e.SetFleetProver(guard)
	moves, _, err := e.RebootDrainEdits(ctx, []string{"srv_A"})
	if err != nil || len(moves) != 1 {
		t.Fatalf("moves %v err %v", moves, err)
	}
	ed := rolloutAction("srv_A", "reboot")
	var starts atomic.Int32
	if upgrade {
		ed = upgradeEdit("srv_A")
		f["srv_A"].agent = upgradeAgent{Agent: f["srv_A"].agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
			if q.Operation == "start" {
				starts.Add(1)
			}
			return &v1.HostDockerUpgrade{Progress: &v1.DockerUpgradeProgress{Held: true, Phase: "ready", EngineReady: time.Now().Unix()}}, nil
		}}
	}
	e.SetReplicaHealth(func(resource.Ref, string) (ReplicaState, time.Time) { return ReplicaHealthy, time.Now() })
	p, err := e.Propose(ctx, Proposal{Summary: "Drain and maintain", Actor: "usr_test", Edits: append(moves, ed), Drains: []string{"srv_A"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPending) {
		t.Fatalf("the restart didn't wait for web to come off srv_A: %v", err)
	}
	e.Wait()
	return maintenance{e: e, db: db, web: web, guard: guard, p: p, starts: &starts}
}

// waitsFor says the change's step on srv_A waits at the serving-copy gate.
func waitsFor(t *testing.T, db *store.DB, change string) bool {
	t.Helper()
	progress, err := decodeProgress(stored(t, db, change).Progress)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(progress.Steps, func(s StepProgress) bool {
		return s.State == StepWaiting && s.DockerUpgrade.GetGate().GetReason() == servingCopyReason
	})
}

// A restart waits on one predicate, at every dispatch: while a copy a fleet
// route sends to is on the server, the reboot or the upgrade doesn't start, on
// its first run or a resume, however often it's resumed (the re-check's H5).
func TestARestartWaitsAtEveryDispatch(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprint("upgrade=", upgrade), func(t *testing.T) {
			m := maintained(t, upgrade)
			e, db, web, p, starts := m.e, m.db, m.web, m.p, m.starts
			if !waitsFor(t, db, p.Change) {
				t.Fatalf("the restart doesn't wait for web: %+v", stored(t, db, p.Change).Progress)
			}
			for range 3 {
				if err := e.Resume(t.Context()); err != nil && !errors.Is(err, ErrPending) {
					t.Log(err)
				}
				e.Wait()
				if err := e.resumeServing(t.Context()); err != nil {
					t.Fatal(err)
				}
				e.Wait()
			}
			if starts.Load() != 0 || !waitsFor(t, db, p.Change) {
				t.Errorf("Docker started %d times, or the wait ended, with web still on srv_A: %v", starts.Load(), placedOn(t, db, web.Ref))
			}
		})
	}
}

// Once the reconciler takes the copy off, an upgrade goes on by itself, and its
// fence reads placement at dispatch: web, already off srv_A, isn't fenced there
// (the re-check's H6).
func TestAnUpgradeFencesOnlyWhatsThere(t *testing.T) {
	m := maintained(t, true)
	e, db, web, guard, p, starts := m.e, m.db, m.web, m.guard, m.p, m.starts
	guard.refuse = false
	tick(t, e, time.Now())
	if got := placedOn(t, db, web.Ref); slices.Contains(got, "srv_A") {
		t.Fatalf("web didn't come off srv_A: %v", got)
	}
	e.SetReplicaDrain(func(_ context.Context, ref resource.Ref, s string, _, _ bool) (func(bool), error) {
		if ref == web.Ref && s == "srv_A" {
			t.Errorf("asked to fence %v on %s, already off it", ref, s)
			return nil, errors.New("missing replica")
		}
		return func(bool) {}, nil
	})
	if err := e.resumeServing(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	if starts.Load() == 0 {
		t.Errorf("the upgrade didn't go on once web was off srv_A: %s %s", stored(t, db, p.Change).State, stored(t, db, p.Change).Error)
	}
}

// A restart's wait is an ordinary one: Stop ends the change, whether the copy's
// removal hasn't come or failed, and what's placed settles to one copy (the
// re-check's H4).
func TestARestartsWaitStops(t *testing.T) {
	for _, mode := range []string{"waiting", "failed"} {
		t.Run(mode, func(t *testing.T) {
			m := maintained(t, false)
			e, db, web, guard, p := m.e, m.db, m.web, m.guard, m.p
			if mode == "failed" {
				guard.refuse = false
				e.SetReplicaDrain(func(_ context.Context, ref resource.Ref, s string, _, _ bool) (func(bool), error) {
					if ref == web.Ref && s == "srv_A" {
						return nil, errors.New("could not verify fence")
					}
					return func(bool) {}, nil
				})
				tick(t, e, time.Now())
				e.SetReplicaDrain(nil)
				guard.refuse = true
			}
			if err := e.ManageDockerUpgrade(t.Context(), p.Change, "srv_A", "stop"); err != nil {
				t.Fatalf("stopping the restart's wait: %v", err)
			}
			e.Wait()
			if c := stored(t, db, p.Change); c.State == store.ChangeApplying {
				t.Errorf("the change goes on after Stop: %s", c.Error)
			}
			if got := placedOn(t, db, web.Ref); len(got) != 1 {
				t.Errorf("after Stop, web runs on %v, want one copy", got)
			}
		})
	}
}

// A refusal is known by the routes its domain had: a hostname made again by
// other routes doesn't inherit a rollback's refusal, which went with the routes
// it was of (the re-check's M8).
func TestARecreatedDomainInheritsNoRefusal(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
	ctx := t.Context()
	env := production(t, db)
	servedRoute(t, db, env, "app.example.com")
	c := store.Change{ID: "chg_one", Summary: "Replace lost replica of web"}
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
		if _, err := tx.AddRevision(ctx, store.NewRevision{Kind: string(routeKind), Scope: env, Name: "app", ID: row.ID, Number: row.Revision + 1, Change: "chg_delete", At: time.Now()}); err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_recreate", Summary: "Recreate route", Actor: "usr_test", State: store.ChangeApplied, CreatedAt: time.Now(), Plan: []byte("{}")}); err != nil {
			return err
		}
		b, err := resource.Encode(&resourcev1.Route{Domain: "app.example.com", Service: "other", Port: 8080, Fleet: &resourcev1.RouteFleet{}})
		if err != nil {
			return err
		}
		rev, err := tx.AddRevision(ctx, store.NewRevision{Kind: string(routeKind), Scope: env, Name: "different", ID: "rte_different", Spec: b, Change: "chg_recreate", At: time.Now()})
		if err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, rev.ID, rev.Revision, nil, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	e.fleetPassed(ctx, nil, "change", nil)
	if got, ok, err := e.FleetRefusalOf(ctx, "app.example.com"); ok || err != nil {
		t.Errorf("a domain made again inherited an old rollback's refusal: %+v, err %v", got, err)
	}
	var kept map[string]FleetRefusal
	if err := db.View(ctx, func(tx *store.Tx) (err error) { kept, err = readRefusals(ctx, tx); return err }); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 0 {
		t.Errorf("the refusal was hidden, not purged: %+v", kept)
	}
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
