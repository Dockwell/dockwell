// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func reviewCacheMove(t *testing.T, e *Engine, x *fleetMoveBench) *Plan {
	t.Helper()
	p, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func cacheMoveChange(t *testing.T, e *Engine, id string) (store.Change, Progress) {
	t.Helper()
	var c store.Change
	if err := e.db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		c, err = tx.GetChange(t.Context(), id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p, err := decodeProgress(c.Progress)
	if err != nil {
		t.Fatal(err)
	}
	return c, p
}

func interruptCacheMove(e *Engine) error {
	e.life.Lock()
	e.stopping = true
	e.life.Unlock()
	return context.Canceled
}

func restartCacheMoveEngine(t *testing.T, e *Engine) *Engine {
	t.Helper()
	next := New(e.db, e.kinds, e.agents, e.sealer, e.logger)
	next.SetMeshPeerPath(e.meshPeerPath)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := next.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	return next
}

func TestFleetMoveCacheLinkPublicationFailureLetsSourceReadersSwitch(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x, states, env := fleetCacheFixture(t, b, true)
		ctx := t.Context()
		net := resource.Ref{Kind: network.Kind, Scope: env, Name: "second-link"}
		netName := network.TargetOf(net).Name
		reader := named("first", x.service.Scope, "nginx:1.27").Ref
		client := x.engines["srv_A"].Client()
		before, err := client.ServiceContainer(ctx, docker.Project(reader.Scope), reader.Name)
		if err != nil {
			t.Fatal(err)
		}
		var failPublish atomic.Bool
		failPublish.Store(true)
		var publishes atomic.Int32
		x.beforeApply = func(ctx context.Context, server string, step resource.Step) error {
			if server != "srv_B" {
				return nil
			}
			stage := resource.FleetCacheStageOf(ctx)
			switch {
			case step.Ref == x.service && step.Action == resource.ActionCreate:
				if !slices.Equal(stage.LinkNetworks, []string{netName}) {
					return fmt.Errorf("staged cache must hold %s, got %v", netName, stage.LinkNetworks)
				}
			case step.Ref.Kind == database.UserKind && step.Action == resource.ActionCreate:
				if !slices.Equal(stage.Users, []string{"first", "second"}) {
					return fmt.Errorf("staged ACL %s got reviewed users %v", step.Ref.Name, stage.Users)
				}
			case step.Ref == net && step.Action == resource.ActionUpdate:
				publishes.Add(1)
				if failPublish.Load() {
					return errors.New("cannot reconnect the cache link")
				}
			}
			return nil
		}
		x.cacheCheck = func(server string, check *agentv1.CheckFleetCacheCall, _ resource.Ref, _ *spec.DatabaseUser) error {
			if server == "srv_B" && check.GetLinkNetwork() != net.Name {
				return fmt.Errorf("local reader uses %q, want %q", check.GetLinkNetwork(), net.Name)
			}
			return nil
		}
		move := reviewCacheMove(t, e, x)
		if err := e.Apply(ctx, move.Change); !errors.Is(err, ErrPending) {
			t.Fatalf("move should wait on cache link publication: %v", err)
		}
		if got := publishes.Load(); got != 1 {
			t.Fatalf("publication attempts in the first run = %d", got)
		}
		after, err := client.ServiceContainer(ctx, docker.Project(reader.Scope), reader.Name)
		if err != nil || after.ID == before.ID || !after.State.Running || len(states["srv_A"]) != 0 {
			t.Fatalf("source reader or ACL cleanup was held back: %v, source users %d", err, len(states["srv_A"]))
		}
		c, p := cacheMoveChange(t, e, move.Change)
		if c.State != store.ChangeApplying || !p.FleetCacheCutover {
			t.Fatalf("cutover must be recorded during cleanup: %s, %+v", c.State, p)
		}
		if !slices.ContainsFunc(p.Steps, func(step StepProgress) bool {
			return step.Server == "srv_B" && step.Ref == named("second", env, "").Ref &&
				step.State == StepWaiting && strings.Contains(step.Message, "cannot reconnect the cache link")
		}) {
			t.Fatal("the destination reader should wait with the publication failure")
		}
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			alerts, err := tx.OpenAlerts(ctx)
			if err == nil && (len(alerts) != 1 || alerts[0].ServerID != "srv_B" ||
				!strings.Contains(alerts[0].Detail, "cannot reconnect the cache link") || !strings.Contains(alerts[0].Detail, "Retry cleanup")) {
				return fmt.Errorf("cleanup should wait only on srv_B: %v", alerts)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		failPublish.Store(false)
		if err := e.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		c, _ = cacheMoveChange(t, e, move.Change)
		if c.State != store.ChangeApplied || publishes.Load() < 2 {
			t.Fatalf("retry did not publish the link: %s, %d attempts", c.State, publishes.Load())
		}
		target, err := x.engines["srv_B"].Client().ServiceContainer(ctx, docker.Project(x.service.Scope), x.service.Name)
		if err != nil {
			t.Fatal(err)
		}
		if endpoint := target.NetworkEndpoint(netName, ""); endpoint == nil || len(endpoint.Aliases) == 0 {
			t.Fatalf("cache did not gain a link alias at cutover: %v", endpoint)
		}
	})
}

func TestFleetMoveCacheRechecksReviewAtCommit(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, change := range []string{"user added", "reader added", "reader deleted"} {
			t.Run(change, func(t *testing.T) {
				e, x, states, env := fleetCacheFixture(t, b, change != "user added")
				ctx := t.Context()
				move := reviewCacheMove(t, e, x)
				var edit Edit
				switch change {
				case "user added":
					edit = Edit{
						Ref: resource.Ref{Kind: database.UserKind, Scope: env, Name: "third"}, Servers: []string{"srv_A"},
						Spec: &spec.DatabaseUser{Service: x.service.Name, Password: "PASSWORD_first", Shared: true, KeyPrefix: "third:"},
					}
				case "reader added":
					edit = named("third", env, "nginx:1.27", "srv_B")
					edit.Spec.(*spec.Service).Variables = map[string]string{"DB_HOST": "HOST_second"}
				case "reader deleted":
					edit = Edit{Ref: named("second", env, "").Ref}
				}
				other := restartCacheMoveEngine(t, e)
				p := propose(t, other, "Change the cache's users or readers after review", edit)
				if change == "reader deleted" {
					apply(t, other, p)
					err := e.db.View(ctx, func(tx *store.Tx) error {
						_, err := e.holdsToo(ctx, tx, nil, move.FleetMove)
						return err
					})
					if !errors.Is(err, ErrPlanChanged) || !strings.Contains(err.Error(), "the cache's readers changed") {
						t.Fatalf("deleted reader must ask for a new review: %v", err)
					}
					return
				}
				// Commit the concurrent edit after the move's general replan.
				// Only the transactional review can see the updated user or reader.
				x.onRoom = func() error {
					x.onRoom = nil
					return other.Apply(ctx, p.Change)
				}
				err := e.Apply(ctx, move.Change)
				if !errors.Is(err, ErrPlanChanged) || !strings.Contains(err.Error(), "Review the move again") {
					t.Fatalf("stale cache move must ask for a new review: %v", err)
				}
				if !x.running(ctx, "srv_A") || x.running(ctx, "srv_B") || len(states["srv_B"]) != 0 {
					t.Fatal("stale plan made changes on the agents")
				}
			})
		}
	})
}

func TestFleetMoveCacheReviewHoldsTheReaderAndItsLink(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x, _, env := fleetCacheFixture(t, b, true)
		move := reviewCacheMove(t, e, x)
		ctx := t.Context()
		reader := named("second", env, "").Ref
		refs := []resource.Ref{reader, {Kind: link.Kind, Scope: env, Name: "second"}}
		var ids []string
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			for _, ref := range refs {
				row, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
				if err != nil {
					return err
				}
				ids = append(ids, row.ID)
			}
			held, err := e.holdsToo(ctx, tx, nil, move.FleetMove)
			if err != nil {
				return err
			}
			for i, ref := range refs {
				if !slices.ContainsFunc(held, func(it item) bool { return it.ref == ref && it.id == ids[i] }) {
					return fmt.Errorf("the probe set does not hold %s", ref)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		x.cacheCheck = func(string, *agentv1.CheckFleetCacheCall, resource.Ref, *spec.DatabaseUser) error {
			e.pmu.Lock()
			defer e.pmu.Unlock()
			for i, id := range ids {
				if e.busy[id] != move.Change {
					return fmt.Errorf("%s is open to concurrent changes during the check", refs[i])
				}
			}
			return nil
		}
		if err := e.Apply(ctx, move.Change); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFleetMoveCacheRequiresReaderAgentAtReviewAndCutover(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x, states, _ := fleetCacheFixture(t, b, false)
		ctx := t.Context()
		x.oldReader = "srv_A"
		_, err := e.PlanFleetMove(ctx, x.service, "srv_B", "", restoreBy())
		var outdated *FleetCacheAgentError
		if !errors.As(err, &outdated) || outdated.Server != "srv_A" || !strings.Contains(err.Error(), "agent on srv_A") {
			t.Fatalf("review with an old reader agent: %v", err)
		}
		x.oldReader = ""
		move := reviewCacheMove(t, e, x)
		x.beforeApply = func(_ context.Context, server string, step resource.Step) error {
			if server == "srv_B" && step.Ref.Kind == database.UserKind && step.Action == resource.ActionCreate {
				x.oldReader = "srv_A"
			}
			return nil
		}
		if err := e.Apply(ctx, move.Change); !errors.As(err, &outdated) {
			t.Fatalf("reader must support the check when the move reaches cutover: %v", err)
		}
		if !x.running(ctx, "srv_A") || x.running(ctx, "srv_B") || len(states["srv_A"]) != 2 {
			t.Fatal("a reader with an old agent caused a cutover")
		}
	})
}

func TestFleetMoveCacheResumeBeforeCutover(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, failed := range []bool{false, true} {
			name := "check again"
			if failed {
				name = "finish rollback"
			}
			t.Run(name, func(t *testing.T) {
				e, x, states, _ := fleetCacheFixture(t, b, false)
				ctx := t.Context()
				move := reviewCacheMove(t, e, x)
				x.cacheCheck = func(string, *agentv1.CheckFleetCacheCall, resource.Ref, *spec.DatabaseUser) error {
					return interruptCacheMove(e)
				}
				if err := e.Apply(ctx, move.Change); !errors.Is(err, ErrInterrupted) {
					t.Fatalf("interruption at the authentication gate: %v", err)
				}
				c, p := cacheMoveChange(t, e, move.Change)
				if c.State != store.ChangeApplying || p.FleetCacheCutover || !x.running(ctx, "srv_B") || len(states["srv_A"]) != 2 {
					t.Fatalf("the interrupted move must still be staged: %s, cutover=%t", c.State, p.FleetCacheCutover)
				}
				if failed {
					for i := range p.Steps {
						step := &p.Steps[i]
						if step.Server == "srv_B" && step.Ref == x.service {
							step.State, step.Message = StepFailed, "interrupted after recording failed authentication"
						}
					}
					if err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
						return writeProgress(ctx, tx, move.Change, &p, e.now())
					}); err != nil {
						t.Fatal(err)
					}
				}
				var checked []string
				x.cacheCheck = func(_ string, check *agentv1.CheckFleetCacheCall, _ resource.Ref, _ *spec.DatabaseUser) error {
					checked = append(checked, check.GetReader())
					return nil
				}
				next := restartCacheMoveEngine(t, e)
				err := next.Resume(ctx)
				c, p = cacheMoveChange(t, next, move.Change)
				if failed {
					if err == nil || !strings.Contains(err.Error(), "failed authentication") || c.State != store.ChangeFailed ||
						len(checked) != 0 || !x.running(ctx, "srv_A") || x.running(ctx, "srv_B") || len(states["srv_A"]) != 2 {
						t.Fatalf("recorded failure must roll back after restart: %v, state %s, checked %v", err, c.State, checked)
					}
				} else if err != nil || !slices.Equal(checked, []string{"first", "second"}) || c.State != store.ChangeApplied || !p.FleetCacheCutover {
					t.Fatalf("resume must check both readers before cutover: %v, state %s, checked %v", err, c.State, checked)
				}
			})
		}
	})
}

func TestFleetMoveCacheRollbackRestoresACLsAfterSourceStart(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, restart := range []bool{false, true} {
			name := "same run"
			if restart {
				name = "after restart"
			}
			t.Run(name, func(t *testing.T) {
				e, x, states, _ := fleetCacheFixture(t, b, false)
				ctx := t.Context()
				move := reviewCacheMove(t, e, x)
				// A new source container starts with no ACLs. The user's restart
				// recipe lives in the agent separately and Observe can still read it.
				live := map[string]bool{"first": true, "second": true}
				interrupt := restart
				x.beforeApply = func(ctx context.Context, server string, step resource.Step) error {
					if server != "srv_A" {
						return nil
					}
					if step.Ref == x.service && step.Action == resource.ActionDelete {
						clear(live)
					}
					if step.Ref.Kind != database.UserKind || step.Action != resource.ActionUpdate {
						return nil
					}
					if !x.running(ctx, "srv_A") || !slices.Equal(resource.FleetCacheStageOf(ctx).Users, []string{"first", "second"}) {
						return errors.New("restoring ACLs requires the started cache and the reviewed peers")
					}
					if interrupt {
						interrupt = false
						return interruptCacheMove(e)
					}
					live[step.Ref.Name] = true
					return nil
				}
				x.cacheCheck = func(string, *agentv1.CheckFleetCacheCall, resource.Ref, *spec.DatabaseUser) error {
					return errors.New("reader login refused")
				}
				err := e.Apply(ctx, move.Change)
				var failure *FailedError
				if !errors.As(err, &failure) || failure.Rollback == "" {
					t.Fatalf("the move must roll back after a refused check: %v", err)
				}
				if restart {
					if !errors.Is(failure.RollbackErr, ErrInterrupted) || len(live) != 0 || !x.running(ctx, "srv_A") {
						t.Fatalf("should stop after restarting the cache and before restoring the ACLs: %+v, live %v", failure, live)
					}
					e = restartCacheMoveEngine(t, e)
					if err := e.Resume(ctx); err != nil {
						t.Fatal(err)
					}
				}
				rollback, _ := cacheMoveChange(t, e, failure.Rollback)
				if rollback.State != store.ChangeApplied || !live["first"] || !live["second"] || len(states["srv_A"]) != 2 || len(states["srv_B"]) != 0 {
					t.Fatalf("rollback did not restore both ACLs and remove the target: %s, live %v, target recipes %d", rollback.State, live, len(states["srv_B"]))
				}
			})
		}
	})
}

func TestFleetMoveCacheCleansUpUnobservedACLRecords(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, rollback := range []bool{false, true} {
			name, retired := "source", "srv_A"
			if rollback {
				name, retired = "rollback destination", "srv_B"
			}
			t.Run(name, func(t *testing.T) {
				e, x, states, _ := fleetCacheFixture(t, b, false)
				hideRetired := func(server string, _ resource.Ref) bool { return server == retired }
				if rollback {
					x.cacheCheck = func(string, *agentv1.CheckFleetCacheCall, resource.Ref, *spec.DatabaseUser) error {
						x.hideACLs = hideRetired
						return errors.New("reader login refused")
					}
				} else {
					x.hideACLs = hideRetired
				}
				move := reviewCacheMove(t, e, x)
				err := e.Apply(t.Context(), move.Change)
				if rollback && (err == nil || !strings.Contains(err.Error(), "reader login refused")) || !rollback && err != nil {
					t.Fatalf("moving cache: %v", err)
				}
				if len(states[retired]) != 0 {
					t.Fatalf("%s kept %d restart recipes with no observed ACL", retired, len(states[retired]))
				}
			})
		}
	})
}

func TestFleetMoveCacheUndoReviewsEndpointAndReaders(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, name := range []string{"new remote reader", "existing reader moved", "original pin unavailable"} {
			t.Run(name, func(t *testing.T) {
				e, x, _, _ := fleetCacheFixture(t, b, name == "original pin unavailable")
				ctx, env := t.Context(), x.service.Scope
				move := reviewCacheMove(t, e, x)
				apply(t, e, move)
				switch name {
				case "original pin unavailable":
					x.endpoint = "10.112.16.63"
				case "new remote reader":
					reader := named("third", env, "nginx:1.27", "srv_B")
					reader.Spec.(*spec.Service).Variables = map[string]string{"DB_HOST": "HOST_first"}
					apply(t, e, propose(t, e, "Put another reader beside the moved cache", reader))
				case "existing reader moved":
					reader := named("first", env, "nginx:1.27", "srv_B")
					reader.Spec.(*spec.Service).Variables = map[string]string{"DB_HOST": "HOST_first"}
					apply(t, e, propose(t, e, "Place the existing reader beside its moved cache", reader))
				}
				_, err := e.Undo(ctx, move.Change, restoreBy())
				var newMove *FleetCacheReturnError
				if !errors.As(err, &newMove) || newMove.Target != "srv_A" || newMove.Name != "srv_A" {
					t.Fatalf("undo should offer a fresh move to the original server: %v", err)
				}
			})
		}
	})
}
