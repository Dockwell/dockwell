// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type rolloutHost struct {
	fakeSyncHostBackend
	keepsRunning bool
	starts       atomic.Int32
}

func (b *rolloutHost) Plan(context.Context, bool, []string) (*resource.Install, error) {
	return &resource.Install{Packages: []resource.InstallPackage{{Name: "docker-ce", From: "27", To: "28", Docker: true}}, DockerRestarts: true, KeepsRunning: b.keepsRunning}, nil
}

func (*rolloutHost) Left(_ context.Context, _ string, ps []resource.InstallPackage) ([]resource.InstallPackage, bool, error) {
	return ps, false, nil
}

func (b *rolloutHost) Install(context.Context, string, []resource.InstallPackage, func(string)) error {
	b.starts.Add(1)
	return nil
}
func (b *rolloutHost) Reboot(context.Context, string) error { b.starts.Add(1); return nil }

func rolloutBackend(s *server, keepsRunning bool) *rolloutHost {
	b := &rolloutHost{keepsRunning: keepsRunning}
	a := s.agent.(asServer)
	l := a.Agent.(resource.Local)
	l.Drivers = l.Drivers.With(&host.Driver{Backend: b})
	a.Agent = l
	s.agent = a
	return b
}

func rolloutAction(server, action string) Edit {
	ed := upgradeEdit(server)
	switch action {
	case "reboot":
		return Edit{Ref: ed.Ref, Reboot: true}
	case "install":
		return Edit{Ref: ed.Ref, Install: &resource.InstallAsked{All: true}}
	default:
		return ed
	}
}

func TestDisruptiveRolloutsSharePoolRules(t *testing.T) {
	for _, action := range []string{"upgrade", "install", "reboot"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			ids := []string{"srv_A", "srv_B", "srv_C"}
			e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
			var labels, edits []Edit
			for _, id := range ids {
				rolloutBackend(f[id], false)
				labels = append(labels, labelled(id, map[string]string{"pool": "edge"}))
				edits = append(edits, rolloutAction(id, action))
			}
			apply(t, e, propose(t, e, "Label", labels...))
			p := rollOut(t, e, 3, ids, edits...)
			if p.WaveRules != dockerWaveRules || !reflect.DeepEqual(p.Waves.Order, [][]string{{"srv_A"}, {"srv_B"}, {"srv_C"}}) || p.Waves.HeldNotes["srv_C"].GetReason() != "docker_pool_wait" || !strings.Contains(p.Waves.Held["srv_C"], "pool:edge") {
				t.Fatalf("pool: %+v", p.Waves)
			}
			two, err := e.Propose(ctx, Proposal{Summary: "Pairs", Actor: "usr_test", Edits: edits, Rollout: &Rollout{Servers: ids, Batch: 3, PerPool: 2, KeepGoing: true}})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(two.Waves.Order, [][]string{{"srv_A", "srv_B"}, {"srv_C"}}) || two.Waves.KeepGoing != (action != "upgrade") {
				t.Fatalf("override: %+v", two.Waves)
			}
			if action != "upgrade" {
				assertLegacyRollout(t, e, db, stored(t, db, p.Change), edits, ids)
			}
			apply(t, e, propose(t, e, "Relabel", labelled("srv_C", map[string]string{"pool": "blue"})))
			if err := e.dockerGate(ctx, p, "srv_A"); err == nil {
				t.Fatal("accepted changed pool membership")
			}
		})
	}
}

// Record a pre-slice review with its unversioned fingerprint and one
// wave. Both admission and a restart must use that stored order.
func assertLegacyRollout(t *testing.T, e *Engine, db *store.DB, c store.Change, edits []Edit, ids []string) {
	t.Helper()
	ctx := t.Context()
	c.ID = "chg_prior"
	items, err := e.items(ctx, edits, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if edits[i].Reboot {
			items[i].reboot = c.ID
		} else {
			items[i].install = &resource.InstallAsked{Change: c.ID, All: true}
		}
	}
	before, err := e.plan(ctx, c.ID, items, false, planWith{reviewed: &Plan{}, waves: wavesOf(ids, "", false, 3, 0, false)})
	if err != nil {
		t.Fatal(err)
	}
	c.Fingerprint = before.Fingerprint
	c.Plan, err = json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error { return e.recordPlanned(ctx, tx, c, items) }); err != nil {
		t.Fatal(err)
	}
	check := func(r *committed, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer e.letGo(ctx, c.ID)
		if r == nil || r.plan.WaveRules != 0 || len(r.plan.WaveConstraints) != 0 || !reflect.DeepEqual(r.plan.Waves.Order, [][]string{ids}) {
			t.Fatalf("regrouped an old rollout: %+v", r)
		}
	}
	check(e.commit(ctx, c.ID, system))
	check(e.prepareResume(ctx, c.ID, false))
}

func TestHostAvailabilityGate(t *testing.T) {
	for _, action := range []string{"install", "reboot"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8})
			backend := rolloutBackend(f["srv_A"], false)
			apply(t, e, propose(t, e, "Serve", scaled(production(t, db), 2, "")))
			e.gateWait = time.Millisecond
			var healthy atomic.Bool
			e.SetReplicaHealth(func(resource.Ref, string) (ReplicaState, time.Time) {
				if healthy.Load() {
					return ReplicaHealthy, time.Now()
				}
				return ReplicaState(0), time.Now()
			})
			p, err := e.Propose(ctx, Proposal{Summary: "Restart", Actor: "usr_test", Edits: []Edit{rolloutAction("srv_A", action)}, Rollout: &Rollout{Servers: []string{"srv_A"}, KeepGoing: true}})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPending) {
				t.Fatalf("gate: %v", err)
			}
			c := stored(t, db, p.Change)
			progress, err := decodeProgress(c.Progress)
			if err != nil {
				t.Fatal(err)
			}
			if len(progress.Steps) != 1 || progress.Steps[0].DockerUpgrade.GetGate().GetReason() != "docker_replica_gate" || len(waitingReboots(c)) != 0 {
				t.Fatalf("progress: %+v", progress)
			}
			healthy.Store(true)
			if err := e.Resume(ctx); err != nil {
				t.Fatal(err)
			}
			e.Wait()
			if backend.starts.Load() != 0 {
				t.Fatal("resumed without an operator")
			}
			choice := "check"
			if action == "reboot" {
				choice = "stop"
			}
			if err := e.ManageDockerUpgrade(ctx, p.Change, "srv_A", choice); err != nil {
				t.Fatal(err)
			}
			e.Wait()
			c = stored(t, db, p.Change)
			if action == "install" && (backend.starts.Load() != 1 || c.State != store.ChangeApplied) || action == "reboot" && (backend.starts.Load() != 0 || c.State != store.ChangeFailed) {
				t.Fatalf("after %s: starts %d, state %s: %s, %s", choice, backend.starts.Load(), c.State, c.Error, c.Progress)
			}
		})
	}
}

func TestInstallWithLiveRestoreDoesNotConsumeAvailability(t *testing.T) {
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8})
	rolloutBackend(f["srv_A"], false)
	rolloutBackend(f["srv_B"], true)
	apply(t, e, propose(t, e, "Serve", scaled(production(t, db), 2, "")))
	p := rollOut(t, e, 2, []string{"srv_A", "srv_B"}, rolloutAction("srv_A", "install"), rolloutAction("srv_B", "install"))
	if len(p.Waves.Order) != 1 || !slices.Equal(p.disruptiveServers(), []string{"srv_A"}) {
		t.Fatalf("mixed installs: %+v", p.Waves)
	}
	e.gateWait = time.Millisecond
	e.SetReplicaHealth(func(_ resource.Ref, s string) (ReplicaState, time.Time) {
		if s == "srv_B" {
			return ReplicaHealthy, time.Now()
		}
		return ReplicaState(0), time.Now()
	})
	apply(t, e, p)
}

func TestDockerDrainBeforeFirstWave(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Run("connected", func(t *testing.T) { testDockerDrain(t, b, false) })
		t.Run("resume", func(t *testing.T) { testDockerDrain(t, b, true) })
	})
}

func testDockerDrain(t *testing.T, b store.Backend, offline bool) {
	ctx := t.Context()
	free := map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7}
	e, f, db := setupFleet(t, b, free)
	env := production(t, db)
	web := scaled(env, 1, "")
	apply(t, e, propose(t, e, "Serve", web))
	ids := []string{"srv_A", "srv_B"}
	if err := db.View(ctx, func(tx *store.Tx) error {
		moves, notes, err := e.DrainEdits(ctx, tx, []string{"srv_A", "srv_B", "srv_C"}, true)
		if len(moves) != 0 || len(notes) == 0 || !strings.Contains(notes[0].Message, "no other server") {
			t.Fatalf("fleet-wide drain: %v, %v", moves, notes)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var moves []Edit
	if err := db.View(ctx, func(tx *store.Tx) (err error) { moves, _, err = e.DrainEdits(ctx, tx, ids, true); return err }); err != nil {
		t.Fatal(err)
	}
	if len(moves) != 1 {
		t.Fatalf("moves: %+v", moves)
	}
	var starts atomic.Int32
	var edits []Edit
	for _, id := range ids {
		ed := upgradeEdit(id)
		if id == "srv_A" {
			ed.DockerUpgrade.Containers = []*v1.DockerUpgradeContainer{{Id: "moved", Managed: true, Environment: env, Service: web.Ref.Name}, {Id: "unmanaged"}}
		}
		edits = append(edits, ed)
		f[id].agent = upgradeAgent{Agent: f[id].agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
			switch q.Operation {
			case "start":
				starts.Add(1)
				if running(t, f["srv_A"], web.Ref) != "" || running(t, f["srv_C"], web.Ref) != "web:1" {
					t.Error("upgrade dispatched before drain completed")
				}
				if id == "srv_A" && (len(q.Reviewed.Containers) != 1 || q.Reviewed.Containers[0].Id != "unmanaged") {
					t.Errorf("inventory: %v", q.Reviewed.Containers)
				}
			case "status":
				return &v1.HostDockerUpgrade{Progress: &v1.DockerUpgradeProgress{Phase: "ready", EngineReady: time.Now().Unix()}}, nil
			}
			return nil, nil
		}}
	}
	p, err := e.Propose(ctx, Proposal{Summary: "Move before upgrading", Actor: "usr_test", Edits: append(edits, moves...), Drains: ids, Rollout: &Rollout{Servers: ids, Canary: true}})
	if err != nil {
		t.Fatal(err)
	}
	if offline {
		r, err := e.commit(ctx, p.Change, system)
		if err != nil {
			t.Fatal(err)
		}
		f["srv_A"].online.Store(false)
		if err := e.run(ctx, r); !errors.Is(err, ErrPending) {
			t.Fatalf("offline drain: %v", err)
		}
		if starts.Load() != 0 {
			t.Fatal("dispatched before the source finished draining")
		}
		f["srv_A"].online.Store(true)
		next := fleetEngine(db, f, free)
		if err := next.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		next.Wait()
		if c := stored(t, db, p.Change); c.State != store.ChangeApplied {
			t.Fatalf("resumed: %s, %s, %s", c.State, c.Error, c.Progress)
		}
	} else {
		apply(t, e, p)
	}
	if starts.Load() != 2 || !slices.Equal(placedOn(t, db, web.Ref), []string{"srv_C"}) {
		t.Fatalf("started %d", starts.Load())
	}
}
