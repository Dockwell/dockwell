// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
)

func TestDockerPartition(t *testing.T) {
	rules := []*v1.WaveConstraint{
		{Kind: "service", Name: "api", Servers: []string{"a", "b", "c"}},
		{Kind: "pair", Name: "db", Servers: []string{"b", "d"}},
		{Kind: "fleet", Name: "example.test", Servers: []string{"c", "e"}},
	}
	r := &Rollout{Servers: []string{"a", "b", "c", "d", "e", "cp"}, Canary: true, Batch: 3, KeepGoing: true}
	w := dockerPartition(r, "cp", rules, nil)
	want := [][]string{{"a"}, {"b", "e"}, {"c", "d"}, {"cp"}}
	if w.KeepGoing || !reflect.DeepEqual(w.Order, want) || len(w.Held) != 2 {
		t.Fatalf("partition: %+v", w)
	}
	for size := 0; size <= len(r.Servers); size++ {
		r.Batch = size
		a := dockerPartition(r, "cp", rules, nil)
		if !reflect.DeepEqual(a, dockerPartition(r, "cp", rules, nil)) || len(a.Order) > len(r.Servers) {
			t.Fatal(a)
		}
		for _, wave := range a.Order {
			if len(wave) == 0 || size > 0 && len(wave) > size {
				t.Fatal(wave)
			}
			for _, rule := range rules {
				count := 0
				for _, server := range wave {
					if slices.Contains(rule.Servers, server) {
						count++
					}
				}
				if count > 1 {
					t.Fatalf("conflict %s in %v", rule.Name, wave)
				}
			}
		}
	}
}

func TestDockerAvailabilityAndDrain(t *testing.T) {
	e := &Engine{now: time.Now}
	healthy, serving := false, false
	e.SetReplicaHealth(func(_ resource.Ref, s string) (ReplicaState, time.Time) {
		if s == "b" && healthy {
			return ReplicaHealthy, time.Now().Add(-31 * time.Second)
		}
		return ReplicaState(0), time.Now()
	})
	e.SetDockerChecks(func(_ context.Context, s, domain string, paths []string) bool {
		return serving && s == "b" && domain == "shop.example" && paths[0] == "/"
	}, nil)
	rules := []*v1.WaveConstraint{{Kind: "service", Name: "api", Servers: []string{"a", "b"}}, {Kind: "fleet", Name: "shop.example", Path: "/", Servers: []string{"a", "b"}}}
	gate := func(want string) {
		t.Helper()
		err := e.availableForDocker(t.Context(), rules, "a")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
	gate("api")
	healthy = true
	gate("shop.example")
	serving = true
	gate("")
	rules[1].AcceptedDowntime = true
	serving = false
	gate("shop.example") // A second ingress must still be verified.
	rules[1].Servers = []string{"a"}
	gate("")
	rules[1].AcceptedDowntime = false
	gate("shop.example")
	rules[1].Kind = "route"
	gate("")
	e.SetReplicaDrain(func(_ context.Context, _ resource.Ref, _ string, rollback, preserve bool) (func(bool), error) {
		if rollback || !preserve {
			t.Error("drain must preserve coverage")
		}
		return nil, errors.New("open connections")
	})
	if _, err := e.dockerDrain(t.Context(), rules, "a"); err == nil || !strings.Contains(err.Error(), "open connections") {
		t.Fatal(err)
	}
}

type upgradeAgent struct {
	resource.Agent
	run func(context.Context, *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error)
}

func (a upgradeAgent) DockerUpgrade(ctx context.Context, _ resource.Ref, ask *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
	return a.run(ctx, ask)
}

func upgradeEdit(server string) Edit {
	return Edit{Ref: resource.Ref{Kind: host.Kind, Name: host.Name, Scope: server}, DockerUpgrade: &v1.HostDockerUpgrade{From: "27.3.1", To: "27.5.1", Transaction: &v1.PackageInstall{Packages: []*v1.PackageUpdate{{Name: "docker-ce", Installed: "27.3.1", Available: "27.5.1"}}}}}
}

func TestDockerResumeUsesReceipt(t *testing.T) {
	e, again, db, _ := onHosts(t, &hostsDo{}, "srv_A")
	f := e.agents.(fleet)
	var starts atomic.Int32
	started := make(chan struct{}, 1)
	var ready atomic.Bool
	f["srv_A"].agent = upgradeAgent{Agent: f["srv_A"].agent, run: func(ctx context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
		switch q.Operation {
		case "start":
			starts.Add(1)
			started <- struct{}{}
		case "status":
			if !ready.Load() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &v1.HostDockerUpgrade{Progress: &v1.DockerUpgradeProgress{Phase: "ready", EngineReady: time.Now().Unix()}}, nil
		}
		return nil, nil
	}}
	p := rollOut(t, e, 1, []string{"srv_A"}, upgradeEdit("srv_A"))
	done := make(chan error, 1)
	go func() { done <- e.Apply(t.Context(), p.Change) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("before dispatch: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no dispatch")
	}
	grace, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	_ = e.Stop(grace)
	if err := <-done; err == nil {
		t.Fatal("interrupted upgrade reported success")
	}
	ready.Store(true)
	if err := again().Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c := stored(t, db, p.Change); c.State != store.ChangeApplied || starts.Load() != 1 {
		t.Fatalf("state %s (%s), dispatched %d times", c.State, c.Error, starts.Load())
	}
}

func TestDockerTimeoutKeepsHoldAndStopsKeepGoing(t *testing.T) {
	ctx := t.Context()
	e, _, db, _ := onHosts(t, &hostsDo{}, "srv_A", "srv_B")
	p, err := e.Propose(ctx, Proposal{Summary: "Upgrade", Actor: "usr_test", Edits: []Edit{upgradeEdit("srv_A"), upgradeEdit("srv_B")}, Rollout: &Rollout{Servers: []string{"srv_A", "srv_B"}, Batch: 1, KeepGoing: true}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.commit(ctx, p.Change, system)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.saveEngineStep(ctx, p.Change, 0, StepRunning, "Installing Docker", &v1.DockerUpgradeProgress{Held: true, Active: true, Phase: "installing"}); err != nil {
		t.Fatal(err)
	}
	e.SetClock(func() time.Time { return time.Now().Add(RebootLimit + time.Minute) })
	if err := e.run(ctx, r); err == nil {
		t.Fatal("timed-out upgrade succeeded")
	}
	result := stored(t, db, p.Change)
	progress, err := decodeProgress(result.Progress)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != store.ChangeFailed || !progress.Steps[0].DockerUpgrade.GetHeld() || !progress.Steps[0].DockerUpgrade.GetFatal() || progress.Steps[1].State != StepSkipped {
		t.Fatalf("%s: %+v", result.State, progress.Steps)
	}
	if err := e.ManageDockerUpgrade(ctx, p.Change, "srv_A", "release"); err == nil {
		t.Fatal("released with an unverified engine")
	}
	if err := db.View(ctx, func(tx *store.Tx) error { return checkEngineHolds(ctx, tx, "chg_other", p) }); !errors.Is(err, ErrBusy) {
		t.Fatalf("server available after timeout: %v", err)
	}
}

func TestDockerStaleRulesAndPlacement(t *testing.T) {
	e, _, db, _ := onHosts(t, &hostsDo{}, "srv_A")
	p := rollOut(t, e, 1, []string{"srv_A"}, upgradeEdit("srv_A"))
	original := stored(t, db, p.Change)
	if p.Revisions != 0 {
		t.Fatalf("the upgrade writes %d revisions", p.Revisions)
	}
	asked := readPlan(original)
	asked.plan.WaveRules++
	if _, err := e.commitOwned(t.Context(), original, asked, nil, system, nil); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("old rules: %v", err)
	}
	ctx := t.Context()
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		now := time.Now()
		const service = "svc_late"
		raw, err := resource.Encode(&spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx"}}})
		if err != nil {
			return err
		}
		sealed, err := e.sealer.Seal(ctx, tx.Tx, store.InRevision(service, "service", 1), raw)
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_late", Summary: "Place service", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{ID: service, Kind: "service", Name: "late", Scope: "env_demo", Spec: sealed, Change: "chg_late", Position: 1, At: now}); err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, service, 1, []string{"srv_A"}, now)
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPlanChanged) || stored(t, db, p.Change).State != store.ChangePlanned {
		t.Fatalf("placement changed before apply: %v", err)
	}
	if err := e.dockerGate(t.Context(), p, "srv_A"); err == nil || !strings.Contains(err.Error(), "placement changed") {
		t.Fatalf("changed pair: %v", err)
	}
}

func TestDockerFinalCheckStopsKeepGoing(t *testing.T) {
	e, _, db, _ := onHosts(t, &hostsDo{}, "srv_A", "srv_B")
	f := e.agents.(fleet)
	var starts atomic.Int32
	for _, s := range f {
		s.agent = upgradeAgent{Agent: s.agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
			switch q.Operation {
			case "start":
				starts.Add(1)
			case "status":
				return &v1.HostDockerUpgrade{Progress: &v1.DockerUpgradeProgress{Held: true, Phase: "ready", EngineReady: time.Now().Unix()}}, nil
			case "release":
				return nil, errors.New("storage changed")
			}
			return nil, nil
		}}
	}
	p, err := e.Propose(t.Context(), Proposal{Summary: "Upgrade", Actor: "usr_test", Edits: []Edit{upgradeEdit("srv_A"), upgradeEdit("srv_B")}, Rollout: &Rollout{Servers: []string{"srv_A", "srv_B"}, Batch: 1, KeepGoing: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Apply(t.Context(), p.Change); err == nil {
		t.Fatal("accepted storage change")
	}
	result := stored(t, db, p.Change)
	if result.State != store.ChangeFailed || starts.Load() != 1 || !strings.Contains(result.Error, "storage changed") {
		t.Fatalf("started %d servers, %s: %s", starts.Load(), result.State, result.Error)
	}
	ctx := t.Context()
	if err := db.View(ctx, func(tx *store.Tx) error { return checkEngineHolds(ctx, tx, "other", p) }); !errors.Is(err, ErrBusy) {
		t.Fatalf("storage failure lost hold: %v", err)
	}
	f["srv_A"].agent = upgradeAgent{Agent: f["srv_A"].agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
		if q.Operation != "verify" && q.Operation != "release" {
			t.Error(q.Operation)
		}
		return &v1.HostDockerUpgrade{Containers: []*v1.DockerUpgradeContainer{{Managed: true, Service: "broken", Environment: "env_bad", State: "running"}}}, nil
	}}
	if err := e.ManageDockerUpgrade(ctx, p.Change, "srv_A", "release"); err != nil {
		t.Fatalf("app blocked release: %v", err)
	}
	released, err := decodeProgress(stored(t, db, p.Change).Progress)
	if err != nil || !strings.Contains(released.Steps[0].Message, "version, storage and container IDs") {
		t.Fatal(released, err)
	}
	if err := db.View(ctx, func(tx *store.Tx) error { return checkEngineHolds(ctx, tx, "other", p) }); err != nil {
		t.Fatal(err)
	}
}

func TestDockerAppFailureAllowsFixingDeploy(t *testing.T) {
	ctx := t.Context()
	_, f, db := setup(t, store.SQLite, "srv_A", "srv_B")
	kinds := testKinds().With(&host.Driver{}, &route.Driver{})
	local := f["srv_A"].agent.(resource.Local)
	local.Drivers = local.Drivers.With(&route.Driver{Ingress: &memIngress{routes: map[resource.Ref]*spec.Route{}}})
	f["srv_A"].agent = local
	e := New(db, kinds, f, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler))
	t.Cleanup(e.Wait)
	env := production(t, db)
	apply(t, e, propose(t, e, "Deploy web", app(env, "nginx:1.27", "srv_A")))
	plain := plainRouteIn(env, "front", "plain.example.com", "/")
	plain.Servers = []string{"srv_A"}
	apply(t, e, propose(t, e, "Add an HTTP route", plain))
	e.dockerHealthWait = 20 * time.Millisecond
	e.SetDockerChecks(func(context.Context, string, string, []string) bool { t.Error("probed HTTP route"); return false }, nil)
	var started, released atomic.Bool
	e.SetReplicaHealth(func(ref resource.Ref, _ string) (ReplicaState, time.Time) {
		if ref.Name == "web" && !started.Load() {
			return ReplicaHealthy, time.Now()
		}
		return ReplicaUnhealthy, time.Now()
	})
	f["srv_A"].agent = upgradeAgent{Agent: f["srv_A"].agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
		switch q.Operation {
		case "start":
			started.Store(true)
		case "status":
			return &v1.HostDockerUpgrade{Progress: &v1.DockerUpgradeProgress{Held: true, Phase: "ready", EngineReady: time.Now().Add(-6 * time.Minute).Unix()}}, nil
		case "release":
			if !strings.Contains(q.HealthProblem, "web") {
				t.Error("missing failure on release", q)
			}
			released.Store(true)
		}
		return nil, nil
	}}
	first := upgradeEdit("srv_A")
	for _, name := range []string{"web", "already-down"} {
		first.DockerUpgrade.Containers = append(first.DockerUpgrade.Containers, &v1.DockerUpgradeContainer{Service: name, Managed: true, Environment: env, State: "running"})
	}
	p, err := e.Propose(ctx, Proposal{Summary: "Upgrade", Actor: "usr_test", Edits: []Edit{first, upgradeEdit("srv_B")}, Rollout: &Rollout{Servers: []string{"srv_A", "srv_B"}, Batch: 1, KeepGoing: true}})
	if err != nil {
		t.Fatal(err)
	}
	preview := p.step("srv_A", first.Ref).DockerUpgrade
	if !slices.ContainsFunc(preview.DowntimeNotes, func(note *v1.PlanNote) bool {
		return note.Reason == "docker_skip_app" && note.Names[0] == "already-down"
	}) || !slices.ContainsFunc(preview.DowntimeNotes, func(note *v1.PlanNote) bool {
		return note.Reason == "docker_skip_http" && note.Names[0] == "plain.example.com/"
	}) {
		t.Fatalf("missing preflight exclusion: %v", preview.DowntimeNotes)
	}
	applyErr := e.Apply(ctx, p.Change)
	if applyErr == nil {
		t.Fatal("accepted a new app health failure")
	}
	c := stored(t, db, p.Change)
	progress, err := decodeProgress(c.Progress)
	if err != nil {
		t.Fatal(err)
	}
	if len(progress.Steps) != 2 {
		t.Fatalf("apply: %v, state %s", applyErr, c.State)
	}
	st := progress.Steps[0]
	if c.State != store.ChangeFailed || !released.Load() || st.State != StepFailed || st.DockerUpgrade.GetHeld() || !strings.Contains(st.Message, "web") || strings.Contains(st.Message, "already-down") || progress.Steps[1].State != StepSkipped {
		t.Fatalf("%s: %+v", c.Error, progress.Steps)
	}
	apply(t, e, propose(t, e, "Repair web", app(env, "nginx:1.28", "srv_A")))
}

func TestDockerRouteSnapshotAndFailure(t *testing.T) {
	e, _, _, _ := onHosts(t, &hostsDo{}, "srv_A")
	rules := []*v1.WaveConstraint{
		{Kind: "route", Servers: []string{"srv_A"}, Name: "tunnel.example", Path: "/", Tunnel: true},
		{Kind: "route", Servers: []string{"srv_A"}, Name: "no-cert.example", Path: "/"},
		{Kind: "route", Servers: []string{"srv_A"}, Name: "public.example", Path: "/app"},
	}
	serving := true
	e.SetDockerChecks(func(_ context.Context, _, name string, _ []string) bool {
		if name == "tunnel.example" {
			t.Error("direct check bypassed tunnel")
		}
		return serving && name == "public.example"
	}, nil)
	served := e.dockerRouteChecks(t.Context(), rules, []string{"srv_A"})
	snapshot := e.dockerSnapshot(t.Context(), rules, "srv_A", upgradeEdit("srv_A").DockerUpgrade, served)
	if len(snapshot.Checks) != 1 || len(snapshot.SkippedChecks) != 2 || snapshot.SkippedChecks[0].Reason != "docker_skip_tunnel" {
		t.Fatal(snapshot)
	}
	serving = false
	f := e.agents.(fleet)
	f["srv_A"].agent = upgradeAgent{Agent: f["srv_A"].agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
		return &v1.HostDockerUpgrade{Progress: &v1.DockerUpgradeProgress{Held: true, Phase: "ready", EngineReady: time.Now().Add(-6 * time.Minute).Unix()}}, nil
	}}
	e.dockerHealthWait = 20 * time.Millisecond
	ready := &v1.DockerUpgradeProgress{Held: true, Phase: "ready", EngineReady: time.Now().Unix()}
	d, err := e.finishEngine(t.Context(), "chg_route", StepProgress{Server: "srv_A", DockerUpgrade: snapshot}, ready, nil)
	if err == nil || d.Held || !d.Fatal || !strings.Contains(err.Error(), "public.example/app") || strings.Contains(err.Error(), "no-cert") {
		t.Fatal(d, err)
	}
}

func TestDockerResumeDrain(t *testing.T) {
	for _, phase := range []string{"ready", "released"} {
		t.Run(phase, func(t *testing.T) { testDockerResumeDrain(t, phase) })
	}
}

func testDockerResumeDrain(t *testing.T, phase string) {
	ctx := t.Context()
	_, f, db := setup(t, store.SQLite, "srv_A", "srv_B")
	kinds := testKinds().With(&host.Driver{})
	e := New(db, kinds, f, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler))
	t.Cleanup(e.Wait)
	env := production(t, db)
	apply(t, e, propose(t, e, "Deploy two replicas", app(env, "nginx:1.27", "srv_A", "srv_B")))
	p := rollOut(t, e, 1, []string{"srv_A"}, upgradeEdit("srv_A"))
	r, err := e.commit(ctx, p.Change, system)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.saveEngineStep(ctx, p.Change, 0, StepRunning, "Installing Docker", &v1.DockerUpgradeProgress{Held: true, Active: true, Phase: "dispatch"}); err != nil {
		t.Fatal(err)
	}
	var drains, releases atomic.Int32
	e.SetReplicaDrain(func(_ context.Context, _ resource.Ref, _ string, _, _ bool) (func(bool), error) {
		drains.Add(1)
		return func(bool) { releases.Add(1) }, nil
	})
	f["srv_A"].agent = upgradeAgent{Agent: f["srv_A"].agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
		if q.Operation == "release" && phase == "ready" {
			if drains.Load() != 1 || releases.Load() != 1 {
				t.Error("drain was not restored and released")
			}
			return nil, nil
		}
		if q.Operation != "status" {
			t.Error(q.Operation)
		}
		d := &v1.DockerUpgradeProgress{Held: phase != "released", Phase: phase, EngineReady: time.Now().Unix()}
		if phase == "released" {
			d.Fatal, d.Problem = true, "web failed its check"
		}
		return &v1.HostDockerUpgrade{Progress: d}, nil
	}}
	err = e.run(ctx, r)
	if phase == "released" {
		if err == nil || !strings.Contains(stored(t, db, p.Change).Error, "web failed its check") || drains.Load() != 0 {
			t.Fatalf("lost released verdict or drained again: %d drains, %v", drains.Load(), err)
		}
	} else if err != nil || drains.Load() != 1 || releases.Load() != 1 {
		t.Fatalf("drains %d, releases %d: %v", drains.Load(), releases.Load(), err)
	}
}

func TestDockerSlowRecoveryHasHealthWindow(t *testing.T) {
	e, _, _, _ := onHosts(t, &hostsDo{}, "srv_A")
	f := e.agents.(fleet)
	f["srv_A"].agent = upgradeAgent{Agent: f["srv_A"].agent, run: func(_ context.Context, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
		if q.Operation != "release" {
			t.Error(q.Operation)
		}
		return nil, nil
	}}
	var probes int
	e.SetDockerChecks(func(ctx context.Context, _, _ string, _ []string) bool {
		probes++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 119*time.Second {
			t.Errorf("no fresh window: %v", deadline)
		}
		return true
	}, nil)
	s := StepProgress{Server: "srv_A", DockerUpgrade: &v1.DockerUpgradeProgress{Checks: []*v1.WaveConstraint{{Kind: "route", Name: "app.example"}}}}
	d := &v1.DockerUpgradeProgress{Phase: "ready", Held: true, EngineReady: time.Now().Add(-6 * time.Minute).Unix()}
	got, err := e.finishEngine(t.Context(), "chg_slow", s, d, nil)
	if err != nil || got.Held || probes != 1 {
		t.Fatal(got, err, probes)
	}
	if _, err := e.finishEngine(t.Context(), "chg_slow", s, got, func() { t.Error("drained again") }); err != nil || probes != 1 {
		t.Fatal(err, probes)
	}
}

func TestDockerRouteProbesShareBudget(t *testing.T) {
	e := &Engine{}
	var rules []*v1.WaveConstraint
	for i := range 12 {
		rules = append(rules, &v1.WaveConstraint{Kind: "route", Name: fmt.Sprintf("route-%d", i), Servers: []string{"a", "b"}})
	}
	var active atomic.Int32
	eight := make(chan struct{}, 1)
	e.SetDockerChecks(func(ctx context.Context, _, name string, _ []string) bool {
		count := active.Add(1)
		defer active.Add(-1)
		if count > 8 {
			t.Errorf("too many concurrent probes: %d", count)
		}
		if count == 8 {
			select {
			case eight <- struct{}{}:
			default:
			}
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 10*time.Second {
			t.Error("no shared timeout")
		}
		<-ctx.Done()
		return false
	}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan map[dockerRoute]bool, 1)
	go func() { done <- e.dockerRouteChecks(ctx, rules, []string{"a", "b"}) }()
	select {
	case <-eight:
	case <-time.After(3 * time.Second):
		t.Error("route checks did not run concurrently")
	}
	cancel()
	served := <-done
	snapshot := e.dockerSnapshot(t.Context(), rules, "a", &v1.HostDockerUpgrade{}, served)
	if len(snapshot.SkippedChecks) != len(rules) || active.Load() != 0 {
		t.Fatal(snapshot, active.Load())
	}
	for i, note := range snapshot.SkippedChecks {
		if note.Names[0] != rules[i].Name {
			t.Fatal("unstable probe order", note)
		}
	}
}

func TestDockerGateWaitsForFreshReport(t *testing.T) {
	_, f, db := setup(t, store.SQLite, "srv_A", "srv_B")
	kinds := testKinds().With(&host.Driver{})
	e := New(db, kinds, f, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler))
	t.Cleanup(e.Wait)
	env := production(t, db)
	apply(t, e, propose(t, e, "Deploy two replicas", app(env, "nginx:1.27", "srv_A", "srv_B")))
	p := rollOut(t, e, 1, []string{"srv_A"}, upgradeEdit("srv_A"))
	calls := 0
	e.SetReplicaHealth(func(resource.Ref, string) (ReplicaState, time.Time) {
		calls++
		if calls == 1 {
			return ReplicaHealthy, time.Now().Add(-dockerFresh - time.Second)
		}
		return ReplicaHealthy, time.Now().Add(-31 * time.Second)
	})
	e.gateWait = 3 * time.Second
	if err := e.dockerGate(t.Context(), p, "srv_A"); err != nil || calls != 2 {
		t.Fatalf("%d checks: %v", calls, err)
	}
	e.gateWait = 10 * time.Millisecond
	e.SetReplicaHealth(func(resource.Ref, string) (ReplicaState, time.Time) { return ReplicaUnhealthy, time.Now() })
	var reason *dockerGateError
	if err := e.dockerGate(t.Context(), p, "srv_A"); !errors.As(err, &reason) || reason.note.Resource.GetScope() != env || reason.note.Reason != "docker_replica_gate" {
		t.Fatalf("no link to the failed gate: %v", err)
	}
}
