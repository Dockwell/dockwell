// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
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
	"github.com/dockwell/dockwell/internal/store"
)

func TestDockerPartition(t *testing.T) {
	rules := []*v1.WaveConstraint{
		{Kind: "service", Name: "api", Servers: []string{"a", "b", "c"}},
		{Kind: "pair", Name: "db", Servers: []string{"b", "d"}},
		{Kind: "fleet", Name: "example.test", Servers: []string{"c", "e"}},
	}
	r := &Rollout{Servers: []string{"a", "b", "c", "d", "e", "cp"}, Canary: true, Batch: 3}
	w := dockerPartition(r, "cp", rules, nil)
	want := [][]string{{"a"}, {"b", "e"}, {"c", "d"}, {"cp"}}
	if !reflect.DeepEqual(w.Order, want) || len(w.Held) != 2 {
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
			return ReplicaHealthy, time.Now()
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
	rules[1].Servers = []string{"a"}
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
}
