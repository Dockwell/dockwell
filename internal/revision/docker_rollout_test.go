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
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/route"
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

func (b *rolloutHost) LiveRestore(context.Context) bool { return b.keepsRunning }

func (*rolloutHost) Left(_ context.Context, _ string, ps []resource.InstallPackage) ([]resource.InstallPackage, bool, error) {
	return ps, false, nil
}

func (b *rolloutHost) Install(context.Context, string, []resource.InstallPackage, func(string)) error {
	b.starts.Add(1)
	return nil
}
func (b *rolloutHost) Reboot(context.Context, string) error { b.starts.Add(1); return nil }

func (b *rolloutHost) PlanUnit(_ context.Context, name string, action resource.UnitAction) (*resource.Unit, bool, error) {
	return &resource.Unit{Name: name, Action: action, DockerRestarts: name == "docker.service" && action == resource.UnitRestart}, true, nil
}

func (b *rolloutHost) ApplyUnit(context.Context, resource.Unit, func(string)) error {
	b.starts.Add(1)
	return nil
}

func rolloutBackend(s *server, keepsRunning bool) *rolloutHost {
	b := &rolloutHost{keepsRunning: keepsRunning}
	a := s.agent.(asServer)
	l := a.Agent.(resource.Local)
	l.Drivers = l.Drivers.With(&host.Driver{Backend: b, Units: b})
	a.Agent = l
	s.agent = a
	return b
}

func rolloutAction(server, action string) Edit {
	ed := upgradeEdit(server)
	switch action {
	case "stop":
		return Edit{Ref: ed.Ref, Unit: &resource.UnitAsked{Name: "docker.socket", Action: resource.UnitStop}}
	case "unit":
		return Edit{Ref: ed.Ref, Unit: &resource.UnitAsked{Name: "docker.service", Action: resource.UnitRestart}}
	case "reboot":
		return Edit{Ref: ed.Ref, Reboot: true}
	case "install":
		return Edit{Ref: ed.Ref, Install: &resource.InstallAsked{All: true}}
	default:
		return ed
	}
}

func TestDisruptiveRolloutsSharePoolRules(t *testing.T) {
	for _, action := range []string{"upgrade", "install", "reboot", "unit", "stop"} {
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
			if action == "install" || action == "reboot" {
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
	for _, action := range []string{"install", "reboot", "unit", "stop"} {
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
			if len(p.Servers[0].Availability) != 1 || p.Servers[0].Availability[0].Reason != "docker_replica_wait" {
				t.Fatalf("missing health warning: %v", p.Servers[0].Availability)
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
			if action != "reboot" && (backend.starts.Load() != 1 || c.State != store.ChangeApplied) || action == "reboot" && (backend.starts.Load() != 0 || c.State != store.ChangeFailed) {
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

func TestStopDrainedRebootRollsBack(t *testing.T) {
	for _, mode := range []string{"connected", "canceled", "offline"} {
		t.Run(mode, func(t *testing.T) { stopDrainedReboot(t, mode) })
	}
}

func stopDrainedReboot(t *testing.T, mode string) {
	ctx := t.Context()
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
	env := production(t, db)
	web := scaled(env, 2, "")
	api := named("api", env, "api:1", "srv_A", "srv_B")
	backend := rolloutBackend(f["srv_A"], false)
	apply(t, e, propose(t, e, "Serve", web, api))
	ids := []string{"srv_A"}
	var moves []Edit
	if err := db.View(ctx, func(tx *store.Tx) (err error) { moves, _, err = e.DrainEdits(ctx, tx, ids, true); return err }); err != nil {
		t.Fatal(err)
	}
	e.gateWait = time.Millisecond
	e.SetReplicaHealth(func(ref resource.Ref, s string) (ReplicaState, time.Time) {
		if ref == api.Ref && s == "srv_B" {
			return ReplicaState(0), time.Now()
		}
		return ReplicaHealthy, time.Now()
	})
	p, err := e.Propose(ctx, Proposal{Summary: "Drain and reboot", Actor: "usr_test", Edits: append(moves, rolloutAction("srv_A", "reboot")), Drains: ids})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPending) {
		t.Fatalf("gate: %v", err)
	}
	if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_B", "srv_C"}) {
		t.Fatalf("drained placement %v", got)
	}
	checkDeployments := func(beforeStop bool) {
		t.Helper()
		if err := db.View(ctx, func(tx *store.Tx) error {
			r, err := tx.GetResource(ctx, "service", env, "web")
			if err != nil {
				return err
			}
			deps, err := tx.Deployments(ctx, r.ID, 2)
			if beforeStop && !slices.ContainsFunc(deps, func(d store.Deployment) bool { return d.Server == "srv_B" && d.State == store.DeploymentLive }) {
				t.Errorf("unchanged replica while waiting: %v", deps)
			}
			for i := range deps {
				if deps[i].State == store.DeploymentPending {
					t.Errorf("web rev 2 on %s: pending", deps[i].Server)
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkDeployments(true)
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	a := f["srv_A"]
	switch mode {
	case "canceled":
		a.agent = hooked{Agent: a.agent, before: func(step resource.Step) {
			if step.Ref == web.Ref {
				cancel()
			}
		}}
	case "offline":
		a.online.Store(false)
	}
	if err := e.ManageDockerUpgrade(request, p.Change, "srv_A", "stop"); err != nil {
		t.Fatal(err)
	}
	if mode == "canceled" && request.Err() == nil {
		t.Fatal("rollback never reached the agent")
	}
	if mode == "offline" {
		stopped, err := e.Change(ctx, p.Change)
		if err != nil || stopped.State != store.ChangeFailed || stopped.Rollback == nil || stopped.Rollback.State != RollbackWaiting || len(stopped.Rollback.WaitingFor) != 1 {
			t.Fatalf("expected a stopped change waiting to roll back: %+v, %v", stopped, err)
		}
		a.online.Store(true)
		if err := e.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		e.Wait()
	}
	stopped, err := e.Change(ctx, p.Change)
	if err != nil || stopped.Rollback == nil || stopped.Rollback.State != RollbackApplied {
		t.Fatalf("expected completed rollback: %+v, %v", stopped, err)
	}
	checkDeployments(false)
	if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) || backend.starts.Load() != 0 || stored(t, db, p.Change).State != store.ChangeFailed {
		t.Fatalf("after Stop: %v, starts %d", got, backend.starts.Load())
	}
}

func TestInstallRequiresReviewedLiveRestore(t *testing.T) {
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9})
	b := rolloutBackend(f["srv_A"], true)
	p := propose(t, e, "Install", rolloutAction("srv_A", "install"))
	b.keepsRunning = false
	err := e.Apply(t.Context(), p.Change)
	if !errors.Is(err, ErrPlanChanged) || !strings.Contains(err.Error(), "live-restore") || b.starts.Load() != 0 || stored(t, db, p.Change).State != store.ChangePlanned {
		t.Fatalf("lost live-restore: %v, starts %d", err, b.starts.Load())
	}
}

type oldInstallAgent struct{ resource.Agent }

func (oldInstallAgent) ChecksInstallLiveRestore() bool { return false }

func TestInstallRequiresNewAgent(t *testing.T) {
	e, f, _ := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9})
	b := rolloutBackend(f["srv_A"], true)
	p := propose(t, e, "Install", rolloutAction("srv_A", "install"))
	b.keepsRunning = false
	f["srv_A"].agent = oldInstallAgent{f["srv_A"].agent}
	err := e.Apply(t.Context(), p.Change)
	if !errors.Is(err, ErrPlanChanged) || !strings.Contains(err.Error(), "Upgrade the agent on "+p.Servers[0].Name+" to apply this") || b.starts.Load() != 0 {
		t.Fatalf("older agent: %v, starts %d", err, b.starts.Load())
	}
}

func TestInstallRechecksLiveRestoreAtStep(t *testing.T) {
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8})
	a, b := rolloutBackend(f["srv_A"], true), rolloutBackend(f["srv_B"], true)
	p := rollOut(t, e, 1, []string{"srv_A", "srv_B"}, rolloutAction("srv_A", "install"), rolloutAction("srv_B", "install"))
	f["srv_A"].agent = hooked{Agent: f["srv_A"].agent, before: func(resource.Step) { b.keepsRunning = false }}
	err := e.Apply(t.Context(), p.Change)
	c := stored(t, db, p.Change)
	if err == nil || !strings.Contains(err.Error(), "live-restore") || a.starts.Load() != 1 || b.starts.Load() != 0 || c.State != store.ChangeFailed {
		t.Fatalf("second wave: %v, starts %d and %d, %s", err, a.starts.Load(), b.starts.Load(), c.State)
	}
}

func TestSingleIngressDowntimeNeedsNewPlan(t *testing.T) {
	ctx := t.Context()
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8})
	backend := rolloutBackend(f["srv_A"], false)
	e.kinds = e.kinds.With(&route.Driver{})
	env := production(t, db)
	apply(t, e, propose(t, e, "Serve", scaled(env, 2, "")))
	e.SetReplicaHealth(func(resource.Ref, string) (ReplicaState, time.Time) { return ReplicaHealthy, time.Now() })
	const domain = "shop.example.com"
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		now := time.Now()
		raw, err := resource.Encode(&spec.Route{Domain: domain, Service: "web", Port: 80, Fleet: &spec.RouteFleet{}})
		if err != nil {
			return err
		}
		sealed, err := e.sealer.Seal(ctx, tx.Tx, store.InRevision("rte_shop", "route", 1), raw)
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_shop", Summary: "Route", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{ID: "rte_shop", Kind: "route", Name: "shop", Scope: env, Spec: sealed, Change: "chg_shop", Position: 1, At: now}); err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, "rte_shop", 1, []string{"srv_A"}, now)
	}); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"reboot", "install"} {
		ed := rolloutAction("srv_A", action)
		p := propose(t, e, "Restart", ed)
		notes := p.Servers[0].Availability
		if len(notes) != 2 || !slices.ContainsFunc(notes, func(n *v1.PlanNote) bool { return n.Reason == "docker_ingress_wait" }) || !slices.ContainsFunc(notes, func(n *v1.PlanNote) bool { return n.Reason == "docker_serving" }) {
			t.Fatalf("availability: %v", notes)
		}
		if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPlanChanged) || !strings.Contains(err.Error(), domain) {
			t.Fatalf("unaccepted: %v", err)
		}
		accepted, err := e.Propose(ctx, Proposal{Summary: "Accept downtime", Actor: "usr_test", Edits: []Edit{ed}, Rollout: &Rollout{Servers: []string{"srv_A"}, AcceptDowntime: []string{domain}}})
		if err != nil {
			t.Fatal(err)
		}
		if accepted.Fingerprint == p.Fingerprint || !slices.ContainsFunc(accepted.Servers[0].Availability, func(n *v1.PlanNote) bool { return n.Reason == "docker_ingress_accepted" }) {
			t.Fatalf("acceptance missing: %v", accepted.Servers)
		}
		if err := e.dockerGate(ctx, accepted, "srv_A"); err != nil {
			t.Fatal(err)
		}
		if action == "install" {
			apply(t, e, accepted)
			c := stored(t, db, accepted.Change)
			b, err := brief(c.Plan)
			if err != nil || !slices.Equal(b.AcceptedDowntime, []string{domain}) {
				t.Fatalf("Activity domains: %v, %v", b.AcceptedDowntime, err)
			}
			if err := db.View(ctx, func(tx *store.Tx) error {
				events, err := tx.ListEvents(ctx, 50)
				for _, event := range []string{"change.planned", "change.applied"} {
					if !slices.ContainsFunc(events, func(ev store.Event) bool {
						return ev.Subject == c.ID && ev.Action == event && ev.Detail == c.Summary+" · Downtime accepted for "+domain
					}) {
						t.Errorf("missing acceptance in %s: %v", event, events)
					}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if backend.starts.Load() != 1 {
		t.Fatalf("starts: %d", backend.starts.Load())
	}
}

func TestStopDistinguishesStartedReboot(t *testing.T) {
	ctx := t.Context()
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .9, "srv_B": .8, "srv_C": .7})
	rolloutBackend(f["srv_A"], false)
	rolloutBackend(f["srv_C"], false)
	apply(t, e, propose(t, e, "Serve", scaled(production(t, db), 2, "")))
	e.gateWait = time.Millisecond
	p := rollOut(t, e, 2, []string{"srv_A", "srv_C"}, rolloutAction("srv_A", "reboot"), rolloutAction("srv_C", "reboot"))
	if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	// The peer in the wave has already been asked to reboot.
	progress, err := decodeProgress(stored(t, db, p.Change).Progress)
	if err != nil {
		t.Fatal(err)
	}
	progress.Steps[1].Started = time.Now()
	progress.Steps[1].State = StepWaiting
	raw, err := json.Marshal(progress)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error { return tx.SetChangeProgress(ctx, p.Change, raw) }); err != nil {
		t.Fatal(err)
	}
	if err := e.ManageDockerUpgrade(ctx, p.Change, "srv_A", "stop"); err != nil {
		t.Fatal(err)
	}
	after, err := decodeProgress(stored(t, db, p.Change).Progress)
	if err != nil || after.Steps[0].State != StepSkipped || after.Steps[1].State != StepFailed || !strings.Contains(after.Steps[1].Message, "started") {
		t.Fatalf("%v: %+v", err, after)
	}
}
