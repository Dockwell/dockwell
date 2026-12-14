// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type fleetMoveFake struct {
	resource.Agent
	id    string
	bench *fleetMoveBench
}

type scriptedVolumeAgent struct {
	resource.Agent
	call func(*agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error)
}

func (a scriptedVolumeAgent) FleetVolume(_ context.Context, req *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
	return a.call(req)
}

func TestFleetTransferResumesCallsAndChecksThePublication(t *testing.T) {
	t.Parallel()

	for _, changed := range []bool{false, true} {
		name := "unchanged archive"
		if changed {
			name = "changed archive"
		}
		t.Run(name, func(t *testing.T) {
			var publish, receive, imports int
			receipt := &agentv1.FleetVolumeResult{ArchiveBytes: 100, Checksum: []byte("reviewed archive")}
			source := scriptedVolumeAgent{call: func(req *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
				if req.GetOperation() == agentv1.FleetVolumeCall_OPERATION_CLOSE {
					return &agentv1.FleetVolumeResult{}, nil
				}
				publish++
				switch publish {
				case 1:
					return &agentv1.FleetVolumeResult{Preparing: true}, nil
				case 2:
					return nil, ErrOffline
				case 4:
					return nil, resource.ErrNotConnected
				case 5:
					if changed {
						return &agentv1.FleetVolumeResult{ArchiveBytes: 100, Checksum: []byte("changed archive")}, nil
					}
				}
				return receipt, nil
			}}
			target := scriptedVolumeAgent{call: func(req *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
				switch req.GetOperation() {
				case agentv1.FleetVolumeCall_OPERATION_RECEIVE:
					receive++
					switch receive {
					case 1:
						return nil, resource.ErrLost
					case 2:
						return &agentv1.FleetVolumeResult{Offset: 30}, nil
					case 3:
						return &agentv1.FleetVolumeResult{Offset: 70}, nil
					default:
						return &agentv1.FleetVolumeResult{Offset: 100, Checksum: receipt.Checksum}, nil
					}
				case agentv1.FleetVolumeCall_OPERATION_IMPORT:
					imports++
					switch imports {
					case 1:
						return nil, resource.ErrLost
					case 2:
						return &agentv1.FleetVolumeResult{Preparing: true}, nil
					default:
						return &agentv1.FleetVolumeResult{Checksum: receipt.Checksum}, nil
					}
				case agentv1.FleetVolumeCall_OPERATION_CLOSE:
					return &agentv1.FleetVolumeResult{}, nil
				default:
					t.Fatalf("unexpected target call: %s", req.GetOperation())
					return nil, nil
				}
			}}
			e := &Engine{agents: onDocker{"source": source, "target": target}}
			move := &FleetMove{Source: "source", Target: "target"}
			_, err := e.transferFleetArchive(t.Context(), move, resource.Ref{}, "transfer", nil, true, false)
			if changed {
				if err == nil || !strings.Contains(err.Error(), "archive changed") || imports != 0 {
					t.Fatalf("changed archive was not refused: %v, %d import calls", err, imports)
				}
			} else if err != nil || publish != 6 || receive != 4 || imports != 3 {
				t.Fatalf("resumption failed: %v (publish %d, receive %d, import %d)", err, publish, receive, imports)
			}
		})
	}
}

type fleetMoveBench struct {
	engines     map[string]*dockertest.Engine
	service     resource.Ref
	volume      resource.Ref
	linked      resource.Ref
	bytes       []byte
	fault       atomic.Pointer[string]
	room        int64
	onRoom      func() error
	retries     int
	targetAway  atomic.Bool
	sourceAway  atomic.Bool
	beforeApply func(context.Context, string, resource.Step) error
	hideACLs    func(string, resource.Ref) bool
	oldReader   string
	endpoint    string
	cacheCheck  func(string, *agentv1.CheckFleetCacheCall, resource.Ref, *spec.DatabaseUser) error
}

func (f fleetMoveFake) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if f.bench.beforeApply != nil {
		if err := f.bench.beforeApply(ctx, f.id, step); err != nil {
			return err
		}
	}
	if step.Ref == f.bench.linked {
		ctx = resource.WithValues(ctx, map[string]string{"DB_HOST": f.bench.service.Name})
	}
	fault := f.bench.faultName()
	switch {
	case fault == "linked restart" && f.id == "srv_A" && step.Ref == f.bench.linked:
		if err := os.WriteFile(f.bench.data("srv_B"), []byte("accepted before linked restart"), 0o600); err != nil {
			return err
		}
		return errors.New("test linked app restart failed")
	case (fault == "retire source" || fault == "source drops" || fault == "copy back also fails") && f.id == "srv_A" && step.Ref == f.bench.volume && step.Action == resource.ActionDelete:
		if err := os.WriteFile(f.bench.data("srv_B"), []byte("accepted after cutover"), 0o600); err != nil {
			return err
		}
		if fault == "source drops" {
			f.bench.sourceAway.Store(true)
			return resource.ErrNotConnected
		}
		return errors.New("test source volume retirement failed")
	case fault == "source stop" && f.id == "srv_A" && step.Ref == f.bench.service && step.Action == resource.ActionDelete:
		return errors.New("test source stop failed")
	case (fault == "target health" || fault == "target disconnected") && f.id == "srv_B" && step.Ref == f.bench.service && step.Action == resource.ActionCreate:
		if err := f.Agent.Apply(ctx, step, desired); err != nil {
			return err
		}
		if fault == "target disconnected" {
			f.bench.targetAway.Store(true)
		}
		return errors.New("test target health failed")
	}
	return f.Agent.Apply(ctx, step, desired)
}

func (f fleetMoveFake) ChecksFleetCache() bool {
	return f.bench.cacheCheck != nil && f.bench.oldReader != f.id
}

func (f fleetMoveFake) CheckFleetCache(_ context.Context, check *agentv1.CheckFleetCacheCall, _ string, ref resource.Ref, user *spec.DatabaseUser) error {
	return f.bench.cacheCheck(f.id, check, ref, user)
}

func (f fleetMoveFake) FleetVolume(ctx context.Context, ask *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
	x := f.bench
	switch ask.GetOperation() {
	case agentv1.FleetVolumeCall_OPERATION_ROOM:
		if x.onRoom != nil {
			if err := x.onRoom(); err != nil {
				return nil, err
			}
		}
		return &agentv1.FleetVolumeResult{FreeBytes: x.room}, nil
	case agentv1.FleetVolumeCall_OPERATION_MEASURE:
		return &agentv1.FleetVolumeResult{DataBytes: 10}, nil
	case agentv1.FleetVolumeCall_OPERATION_PUBLISH:
		if ask.GetMeasureLink() {
			return &agentv1.FleetVolumeResult{ArchiveBytes: 2 << 20, Checksum: []byte("sample")}, nil
		}
		if x.faultName() == "copy back also fails" && f.id == "srv_B" {
			return nil, errors.New("test reverse transfer is unavailable")
		}
		running := x.running(ctx, f.id)
		if running == ask.GetFinalCopy() {
			return nil, fmt.Errorf("source running %t during final copy %t", running, ask.GetFinalCopy())
		}
		if x.faultName() == "initial copy" && !ask.GetFinalCopy() || x.faultName() == "final copy" && ask.GetFinalCopy() {
			return nil, errors.New("test copy failed")
		}
		var err error
		x.bytes, err = os.ReadFile(x.data(f.id))
		return &agentv1.FleetVolumeResult{ArchiveBytes: int64(len(x.bytes)), Checksum: x.bytes}, err
	case agentv1.FleetVolumeCall_OPERATION_RECEIVE, agentv1.FleetVolumeCall_OPERATION_IMPORT:
		if !ask.GetMeasureLink() && ask.GetFinalCopy() {
			if x.retries > 0 {
				x.retries--
				return nil, resource.ErrLost
			}
			if x.faultName() == "verify" {
				return &agentv1.FleetVolumeResult{Checksum: []byte("wrong")}, nil
			}
			if ask.GetOperation() == agentv1.FleetVolumeCall_OPERATION_IMPORT {
				if err := os.WriteFile(x.data(f.id), x.bytes, 0o600); err != nil {
					return nil, err
				}
			}
		}
		return &agentv1.FleetVolumeResult{Checksum: ask.GetChecksum()}, nil
	case agentv1.FleetVolumeCall_OPERATION_ENDPOINT:
		if x.endpoint != "" {
			return &agentv1.FleetVolumeResult{Endpoint: x.endpoint}, nil
		}
		return &agentv1.FleetVolumeResult{Endpoint: "10.112.16.62"}, nil
	case agentv1.FleetVolumeCall_OPERATION_UNSPECIFIED, agentv1.FleetVolumeCall_OPERATION_CLOSE:
	}
	return &agentv1.FleetVolumeResult{}, nil
}

func (x *fleetMoveBench) setFault(fault string) { x.fault.Store(&fault) }

func (x *fleetMoveBench) faultName() string {
	if fault := x.fault.Load(); fault != nil {
		return *fault
	}
	return ""
}

func (x *fleetMoveBench) data(server string) string {
	return filepath.Join(x.engines[server].VolumeDir(volume.TargetOf(x.volume).Name), "orders")
}

func (x *fleetMoveBench) running(ctx context.Context, server string) bool {
	c, err := x.engines[server].Client().ServiceContainer(ctx, docker.Project(x.service.Scope), x.service.Name)
	return err == nil && c.State.Running
}

func fleetMoveFixture(t *testing.T, b store.Backend) (*Engine, *fleetMoveBench) {
	t.Helper()
	e, engines, db := setupDocker(t, b, "srv_A", "srv_B")
	env := production(t, db)
	for _, eng := range engines {
		eng.Mountpoints = true
	}
	withData(t, e, env)
	x := &fleetMoveBench{service: uses2(env).Ref, volume: data(env).Ref, engines: engines, room: 1 << 30}
	agents := onDocker{}
	for _, id := range []string{"srv_A", "srv_B"} {
		a, _ := e.agents.Agent(id)
		agents[id] = fleetMoveFake{Agent: a, id: id, bench: x}
	}
	e.agents = &fleetMoveAgents{agents, x}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := os.WriteFile(x.data("srv_A"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	return e, x
}

type fleetMoveAgents struct {
	onDocker
	bench *fleetMoveBench
}

func (a *fleetMoveAgents) Agent(id string) (resource.Agent, bool) {
	if id == "srv_B" && a.bench.targetAway.Load() || id == "srv_A" && a.bench.sourceAway.Load() {
		return nil, false
	}
	return a.onDocker.Agent(id)
}

func TestFleetMoveRollbackWaitsForPossiblyRunningTarget(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x := fleetMoveFixture(t, b)
		p, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		x.setFault("target disconnected")
		if err := e.Apply(t.Context(), p.Change); err == nil {
			t.Fatal("the injected failure was not returned")
		}
		if x.running(t.Context(), "srv_A") || !x.running(t.Context(), "srv_B") {
			t.Fatal("rollback started the source while the target might still be running")
		}
		x.targetAway.Store(false)
		if err := e.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !x.running(t.Context(), "srv_A") || x.running(t.Context(), "srv_B") {
			t.Fatal("rollback did not remove the target and put the source back")
		}
	})
}

func TestFleetMoveAndMoveBack(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x := fleetMoveFixture(t, b)
		p, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		if !p.HasFleetMove() || noteOf(p, "fleet_move_estimate") == "" || noteOf(p, "fleet_move_return") == "" {
			t.Fatalf("incomplete plan: %+v", p)
		}
		var withdrawals []string
		e.SetMeshDNSDrain(func(ctx context.Context, ref resource.Ref, server string) (func(bool), error) {
			if ref != x.service {
				return func(bool) {}, nil
			}
			data, err := os.ReadFile(x.data(server))
			if err != nil {
				return nil, err
			}
			if !x.running(ctx, server) || !bytes.Equal(x.bytes, data) {
				return nil, errors.New("the live copy needs to finish before withdrawing source DNS")
			}
			return func(stopped bool) {
				if stopped {
					withdrawals = append(withdrawals, server)
				}
			}, nil
		})
		x.retries = 1
		apply(t, e, p)
		if x.running(t.Context(), "srv_A") || !x.running(t.Context(), "srv_B") || x.retries != 0 {
			t.Fatal("the move did not cut over and retry on the target")
		}
		if got, _ := os.ReadFile(x.data("srv_B")); string(got) != "original" {
			t.Fatalf("target data = %q", got)
		}
		if err := os.WriteFile(x.data("srv_B"), []byte("updated"), 0o600); err != nil {
			t.Fatal(err)
		}
		back, err := e.Undo(t.Context(), p.Change, restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, back)
		if !x.running(t.Context(), "srv_A") || x.running(t.Context(), "srv_B") {
			t.Fatal("the service did not move back")
		}
		if got, _ := os.ReadFile(x.data("srv_A")); string(got) != "updated" {
			t.Fatalf("returned data = %q", got)
		}
		if !slices.Equal(withdrawals, []string{"srv_A", "srv_B"}) {
			t.Fatalf("private DNS withdrawals = %v", withdrawals)
		}
		e.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
		if _, err := e.Undo(t.Context(), back.Change, restoreBy()); !errors.Is(err, ErrCantUndo) {
			t.Fatalf("move back after expiry: %v", err)
		}
	})
}

func TestFleetMoveFailureReturnsServiceToSource(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, phase := range []string{"initial copy", "source stop", "final copy", "verify", "target health"} {
			t.Run(phase, func(t *testing.T) {
				e, x := fleetMoveFixture(t, b)
				p, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy())
				if err != nil {
					t.Fatal(err)
				}
				x.setFault(phase)
				if err := e.Apply(t.Context(), p.Change); err == nil {
					t.Fatal("the injected failure was not returned")
				}
				if !x.running(t.Context(), "srv_A") || x.running(t.Context(), "srv_B") {
					t.Fatal("the source service was not restored")
				}
				if got, _ := os.ReadFile(x.data("srv_A")); string(got) != "original" {
					t.Fatalf("source data = %q", got)
				}
			})
		}
	})
}

func TestFleetMoveKeepsHealthyDestinationWhileCleanupWaits(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, phase := range []string{"retire source", "source drops", "copy back also fails"} {
			t.Run(phase, func(t *testing.T) {
				e, x := fleetMoveFixture(t, b)
				ctx := t.Context()
				p, err := e.PlanFleetMove(ctx, x.service, "srv_B", "", restoreBy())
				if err != nil {
					t.Fatal(err)
				}
				x.setFault(phase)
				if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPending) {
					t.Fatalf("cleanup did not wait: %v", err)
				}
				check := func() {
					t.Helper()
					if x.running(ctx, "srv_A") || !x.running(ctx, "srv_B") {
						t.Fatal("the service left its healthy destination")
					}
					if got, _ := os.ReadFile(x.data("srv_B")); string(got) != "accepted after cutover" {
						t.Fatalf("target data = %q", got)
					}
				}
				check()
				if err := e.db.View(ctx, func(tx *store.Tx) error {
					alerts, err := tx.OpenAlerts(ctx)
					if err == nil && (len(alerts) != 1 || alerts[0].RuleID != store.FleetMoveAlertRule) {
						t.Fatalf("missing cleanup alert: %v", alerts)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				x.setFault("")
				x.sourceAway.Store(false)
				if err := e.Resume(ctx); err != nil {
					t.Fatal(err)
				}
				check()
				if err := e.db.View(ctx, func(tx *store.Tx) error {
					c, err := tx.GetChange(ctx, p.Change)
					if err == nil && c.State != store.ChangeApplied {
						t.Fatalf("cleanup stayed pending: %s", c.State)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func TestFleetMoveRefusesMissingDiskSpace(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x := fleetMoveFixture(t, b)
		x.room = 5
		if _, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy()); !errors.Is(err, ErrInvalid) {
			t.Fatalf("move with insufficient space: %v", err)
		}
		if !x.running(t.Context(), "srv_A") {
			t.Fatal("planning stopped the source")
		}
	})
}

func TestFleetMoveRetriesConnectedCleanup(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x := fleetMoveFixture(t, b)
		ctx := t.Context()
		p, err := e.PlanFleetMove(ctx, x.service, "srv_B", "", restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		if err := e.RetryFleetMoveCleanup(ctx, p.Change); !errors.Is(err, ErrInvalid) {
			t.Fatalf("retry before cutover: %v", err)
		}
		x.setFault("retire source")
		if err := e.Apply(ctx, p.Change); !errors.Is(err, ErrPending) {
			t.Fatalf("move should be waiting for cleanup: %v", err)
		}
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			open, err := tx.OpenAlerts(ctx)
			if err != nil {
				return err
			}
			if len(open) != 1 || open[0].Condition != int32(spec.AlertRule_CONDITION_CHANGE_FAILED) ||
				open[0].SubjectID != p.Change || !strings.Contains(open[0].Detail, "test source volume retirement failed") {
				t.Fatalf("wrong alert for a connected server: %+v", open)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		x.setFault("")
		deadline := time.Now().Add(10 * time.Second)
		for {
			c, err := e.Change(ctx, p.Change)
			if err != nil {
				t.Fatal(err)
			}
			if c.State == store.ChangeApplied {
				break
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("automatic cleanup left the move at %s", c.State)
			}
			time.Sleep(25 * time.Millisecond)
		}
		if x.running(ctx, "srv_A") || !x.running(ctx, "srv_B") {
			t.Fatal("retry disturbed the cutover")
		}
		if got, err := os.ReadFile(x.data("srv_B")); err != nil || string(got) != "accepted after cutover" {
			t.Fatalf("retry disturbed target data: %q, %v", got, err)
		}
	})
}

func TestPreviewFleetLossUsesDrainPlacementAndLeavesPinnedServices(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.7, "srv_C": 0.4})
		env := production(t, db)
		apply(t, e, propose(t, e, "Start the service", scaled(env, 1, "")))
		pinned := app(env, "web:1")
		pinned.Ref.Name, pinned.Servers = "pinned", []string{"srv_A"}
		apply(t, e, propose(t, e, "Start a pinned service", pinned))
		rows, err := e.PreviewFleetLoss(t.Context(), "srv_A")
		if err != nil || len(rows) != 2 {
			t.Fatalf("loss preview: %+v, %v", rows, err)
		}
		for _, row := range rows {
			if row.Name == "pinned" && !row.Pinned {
				t.Errorf("the preview offered to move the pinned replica: %+v", row)
			}
			if row.Name == "web" && (len(row.Targets) != 1 || row.Targets[0].Server != "srv_B" || row.Targets[0].Reason == "") {
				t.Errorf("the preview picked the wrong replacement: %+v", row)
			}
		}
		if got := placedOn(t, db, scaled(env, 1, "").Ref); len(got) != 1 || got[0] != "srv_A" {
			t.Fatalf("preview changed placement: %v", got)
		}
	})
}

func TestFleetMoveOnlyRefusesMongoDiscoveryWhenReadersEndUpAway(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x := fleetMoveFixture(t, b)
		e.kinds = e.kinds.With(link.Type{}, variable.Type{})
		e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
		e.SetMeshPeerPath(func(string, string) bool { return true })
		env := x.service.Scope
		for _, engine := range x.engines {
			engine.AddLocalImage("mongo:8.0", dockertest.Image{})
		}
		mongo := webSpecOf(t, e, e.db, env, x.service.Name)
		mongo.GetApp().Image = "mongo:8.0"
		mongo.GetApp().Command = []string{"mongod", "--replSet", "rs0"}
		apply(t, e, propose(t, e, "Run MongoDB", Edit{Ref: x.service, Spec: mongo}))
		reader := named("reader", env, "nginx:1.27", "srv_A")
		x.linked = reader.Ref
		reader.Spec.(*spec.Service).Variables = map[string]string{"DB_HOST": "DB_HOST"}
		l := &spec.Link{
			Label: "Database", Engine: spec.LinkEngine_LINK_ENGINE_MONGODB, Service: x.service.Name,
			Accepts: []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_MONGODB}},
			Sets:    []*spec.LinkSet{{Name: "DB_HOST", Part: spec.LinkPart_LINK_PART_HOST}},
		}
		apply(t, e, propose(t, e, "Run the linked reader beside MongoDB", reader,
			Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &spec.Variable{Value: x.service.Name}},
			Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: l},
		))
		if _, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy()); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "uses MongoDB discovery") {
			t.Fatalf("moving MongoDB away from its reader: %v", err)
		}

		// Record a reader already running at the destination, as it might after
		// topology changed out of band. The move brings the link back together.
		reader.SetsPlacement, reader.Servers = true, []string{"srv_B"}
		apply(t, e, propose(t, e, "Temporarily keep the reader disconnected", Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}}, reader))
		apply(t, e, propose(t, e, "Record the link at the destination", Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: l}))
		if _, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy()); err != nil {
			t.Fatalf("moving MongoDB beside its reader: %v", err)
		}
	})
}

func fleetCacheFixture(t *testing.T, b store.Backend, across bool) (*Engine, *fleetMoveBench, map[string]map[resource.Ref]proto.Message, string) {
	t.Helper()
	e, x := fleetMoveFixture(t, b)
	driver := &database.UserDriver{}
	e.kinds = e.kinds.With(link.Type{}, variable.Type{}, variable.SecretType{}, driver)
	e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
	e.SetMeshPeerPath(func(string, string) bool { return true })
	userStates := map[string]map[resource.Ref]proto.Message{}
	agents := e.agents.(*fleetMoveAgents).onDocker
	for server, agent := range agents {
		fake := agent.(fleetMoveFake)
		local := fake.Agent.(resource.Local)
		state := map[resource.Ref]proto.Message{}
		userStates[server] = state
		local.Drivers = local.Drivers.With(fleetUserDriver{fakeKindDriver: fakeKindDriver{Type: driver, state: state}, bench: x, server: server})
		local.Values = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
		local.Server = server
		kind, err := local.Drivers.Driver(container.Kind)
		if err != nil {
			t.Fatal(err)
		}
		runtime := kind.(*container.Driver).Runtime.(*container.Docker)
		bridge := docker.ScopedName(docker.Project(x.service.Scope), "mesh")
		x.engines[server].AddNetwork(docker.Network{ID: bridge, Name: bridge, Driver: "bridge"})
		runtime.MeshBridge = func(context.Context, string) (string, error) { return bridge, nil }
		runtime.MeshPortPaths = func(context.Context, []string) error { return nil }
		fake.Agent = local
		agents[server] = fake
		x.engines[server].AddLocalImage("redis:8", dockertest.Image{})
	}
	env := x.service.Scope
	e.SetMeshAddress(func(string, string, string) string { return "10.112.16.61" })
	readerEnv := env
	if across {
		project, _, err := tree(t, e.db).Resolve("", "")
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, propose(t, e, "Create a reader environment", environment(project.ID, "readers")))
		_, readers, err := tree(t, e.db).Resolve("", "readers")
		if err != nil {
			t.Fatal(err)
		}
		readerEnv = readers.ID
	}
	cache := webSpecOf(t, e, e.db, env, x.service.Name)
	cache.GetApp().Image = "redis:8"
	cache.GetApp().Command = []string{"--requirepass", "fixture-password"}
	apply(t, e, propose(t, e, "Run the cache", Edit{Ref: x.service, Spec: cache}))
	users := []string{"first", "second"}
	for _, name := range users {
		user := resource.Ref{Kind: database.UserKind, Scope: env, Name: name}
		appEnv, server, meets := env, "srv_A", ""
		if across && name == "second" {
			appEnv, server, meets = readerEnv, "srv_B", env
		}
		reader := named(name, appEnv, "nginx:1.27", server)
		host, password := "HOST_"+name, "PASSWORD_"+name
		reader.Spec.(*spec.Service).Variables = map[string]string{"DB_HOST": host}
		edits := []Edit{
			secretEdit(env, password, "password-for-"+name),
			{Ref: user, Servers: []string{"srv_A"}, Spec: &spec.DatabaseUser{
				Service: x.service.Name, Password: password, Shared: true, KeyPrefix: name + ":",
			}},
			reader,
			{Ref: resource.Ref{Kind: variable.VariableKind, Scope: appEnv, Name: host}, Spec: &spec.Variable{Value: x.service.Name}},
			{Ref: resource.Ref{Kind: link.Kind, Scope: appEnv, Name: name}, Spec: &spec.Link{
				Label: "Cache", MeetsEnvironment: meets, Engine: spec.LinkEngine_LINK_ENGINE_REDIS, Service: x.service.Name, User: name,
				Accepts: []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_REDIS}},
				Sets:    []*spec.LinkSet{{Name: host, Part: spec.LinkPart_LINK_PART_HOST}},
			}},
		}
		apply(t, e, propose(t, e, "Run a scoped cache user and reader", edits...))
	}
	x.cacheCheck = func(string, *agentv1.CheckFleetCacheCall, resource.Ref, *spec.DatabaseUser) error { return nil }
	return e, x, userStates, readerEnv
}

func TestFleetMoveManagedCacheUsers(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, phase := range []string{"move and undo", "reader fails", "ACL creation fails"} {
			t.Run(phase, func(t *testing.T) {
				e, x, userStates, _ := fleetCacheFixture(t, b, false)
				if phase == "ACL creation fails" {
					x.beforeApply = func(_ context.Context, server string, step resource.Step) error {
						if server == "srv_B" && step.Ref.Kind == database.UserKind && step.Ref.Name == "second" && step.Action == resource.ActionCreate {
							return errors.New("cache ACL creation failed")
						}
						return nil
					}
				}
				ctx, env := t.Context(), x.service.Scope
				users := []string{"first", "second"}
				var checked []string
				destination, source := "srv_B", "srv_A"
				x.cacheCheck = func(_ string, check *agentv1.CheckFleetCacheCall, ref resource.Ref, user *spec.DatabaseUser) error {
					for _, name := range users {
						r := resource.Ref{Kind: database.UserKind, Scope: env, Name: name}
						if userStates[source][r] == nil || userStates[destination][r] == nil {
							return fmt.Errorf("both ACL recipes must be intact while checking %s", name)
						}
					}
					if !proto.Equal(userStates[destination][ref], user) || check.GetUser() != ref.Name || user.GetPassword() != "PASSWORD_"+ref.Name || user.GetKeyPrefix() != ref.Name+":" {
						return fmt.Errorf("wrong ACL rule or password binding for %s", ref.Name)
					}
					if err := e.db.View(ctx, func(tx *store.Tx) error {
						live, err := tx.MeshServices(ctx)
						if slices.Contains(live, store.MeshService{Server: destination, Scope: env, Name: x.service.Name}) {
							return errors.New("destination is visible before reader authentication")
						}
						return err
					}); err != nil {
						return err
					}
					checked = append(checked, check.GetReader())
					if phase == "reader fails" && ref.Name == "second" {
						return errors.New("second reader cannot sign in")
					}
					return nil
				}
				move, err := e.PlanFleetMove(ctx, x.service, destination, "", restoreBy())
				if err != nil {
					t.Fatal(err)
				}
				if got := noteOf(move, "fleet_move_cache_accounts"); got != "Move cache users first and second and keep their passwords" {
					t.Errorf("ACL plan text = %q", got)
				}
				if got := noteOf(move, "fleet_move_cache_early_writes"); !strings.Contains(got, "lost if the move rolls back") {
					t.Errorf("unmanaged client warning = %q", got)
				}
				if noteOf(move, "cache_link_password") == "" {
					t.Error("missing clear-text note")
				}
				err = e.Apply(ctx, move.Change)
				if phase != "move and undo" {
					if err == nil || !strings.Contains(err.Error(), map[string]string{
						"reader fails": "second reader cannot sign in", "ACL creation fails": "cache ACL creation failed",
					}[phase]) || !x.running(ctx, source) || x.running(ctx, destination) ||
						len(userStates[source]) != 2 || len(userStates[destination]) != 0 {
						t.Fatalf("failed move did not restore the source: %v", err)
					}
					return
				}
				if err != nil || !slices.Equal(checked, users) || len(userStates[source]) != 0 || len(userStates[destination]) != 2 {
					t.Fatalf("move did not check both readers before cleaning up: %v, checked %v", err, checked)
				}
				checked = nil
				destination, source = source, destination
				back, err := e.Undo(ctx, move.Change, restoreBy())
				if err != nil {
					t.Fatal(err)
				}
				if noteOf(back, "cache_link_password") != "" {
					t.Error("clear-text note for local readers")
				}
				if err := e.Apply(ctx, back.Change); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(checked, users) || !x.running(ctx, destination) || x.running(ctx, source) ||
					len(userStates[destination]) != 2 || len(userStates[source]) != 0 {
					t.Fatalf("undo did not recreate the ACLs and check both readers: checked %v", checked)
				}
				if err := e.db.View(ctx, func(tx *store.Tx) error {
					for _, name := range users {
						row, err := tx.GetResource(ctx, string(variable.VariableKind), env, "HOST_"+name)
						if err != nil {
							return err
						}
						var value spec.Variable
						if err := proto.Unmarshal(row.Spec, &value); err != nil {
							return err
						}
						if value.GetValue() != x.service.Name {
							t.Errorf("undo left the moved endpoint: %v", &value)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

type fleetUserDriver struct {
	fakeKindDriver
	bench  *fleetMoveBench
	server string
}

func (d fleetUserDriver) Observe(ctx context.Context, ref resource.Ref) (proto.Message, error) {
	if d.bench.hideACLs != nil && d.bench.hideACLs(d.server, ref) {
		return nil, nil
	}
	return d.fakeKindDriver.Observe(ctx, ref)
}

func TestFleetMoveRefusesAdministratorReaderEvenWithManagedUsers(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x := fleetMoveFixture(t, b)
		driver := &database.UserDriver{}
		users := fakeKindDriver{Type: driver, state: map[resource.Ref]proto.Message{}}
		e.kinds = e.kinds.With(link.Type{}, variable.Type{}, variable.SecretType{}, driver)
		e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
		agents := e.agents.(*fleetMoveAgents).onDocker
		source := agents["srv_A"].(fleetMoveFake)
		local := source.Agent.(resource.Local)
		local.Drivers = local.Drivers.With(users)
		source.Agent = local
		agents["srv_A"] = source
		x.engines["srv_A"].AddLocalImage("redis:8", dockertest.Image{})
		env := x.service.Scope
		cache := webSpecOf(t, e, e.db, env, x.service.Name)
		cache.GetApp().Image = "redis:8"
		apply(t, e, propose(t, e, "Run a cache and its managed user", Edit{Ref: x.service, Spec: cache},
			secretEdit(env, "CACHE_PASSWORD", "cache-user-password"),
			Edit{
				Ref: resource.Ref{Kind: database.UserKind, Scope: env, Name: "cache_user"}, Servers: []string{"srv_A"},
				Spec: &spec.DatabaseUser{Service: x.service.Name, Password: "CACHE_PASSWORD", Shared: true, KeyPrefix: "cache_user:"},
			},
		))
		reader := named("reader", env, "nginx:1.27", "srv_A")
		x.linked = reader.Ref
		reader.Spec.(*spec.Service).Variables = map[string]string{"DB_HOST": "DB_HOST"}
		apply(t, e, propose(t, e, "Run a reader that signs in as the administrator", reader,
			Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &spec.Variable{Value: x.service.Name}},
			Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &spec.Link{
				Label: "Cache", Engine: spec.LinkEngine_LINK_ENGINE_REDIS, Service: x.service.Name,
				Accepts: []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_REDIS}},
				Sets:    []*spec.LinkSet{{Name: "DB_HOST", Part: spec.LinkPart_LINK_PART_HOST}},
			}},
		))
		if _, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy()); !errors.Is(err, ErrInvalid) ||
			!strings.Contains(err.Error(), "signs in to") {
			t.Fatalf("moving a cache while it has a managed user: %v", err)
		}
	})
}

func TestFleetMoveChecksCacheReadersAtTheirDestination(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, tc := range []struct {
			name, user, want string
			command          []string
			oldAgent         bool
		}{
			{name: "default user", want: "Move reader to srv_B first"},
			{name: "cluster mode", user: "reader", command: []string{"--cluster-enabled", "yes"}, want: "uses cluster discovery"},
			{name: "destination cannot end sessions", user: "reader", oldAgent: true, want: "the agent on srv_B can't end sessions"},
			{name: "standalone with a named user", user: "reader"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, x := fleetMoveFixture(t, b)
				e.kinds = e.kinds.With(link.Type{}, variable.Type{})
				e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
				e.SetMeshPeerPath(func(string, string) bool { return true })
				e.SetCacheSessionRevocation(func(server string) bool { return !tc.oldAgent || server != "srv_B" })
				env := x.service.Scope
				for _, engine := range x.engines {
					engine.AddLocalImage("redis:8", dockertest.Image{})
				}
				cache := webSpecOf(t, e, e.db, env, x.service.Name)
				cache.GetApp().Image = "redis:8"
				cache.GetApp().Command = append([]string{"--requirepass", "fixture-password", "--aclfile", "/data/users.acl"}, tc.command...)
				apply(t, e, propose(t, e, "Run a cache whose ACL file is on its volume", Edit{Ref: x.service, Spec: cache}))
				reader := named("reader", env, "nginx:1.27", "srv_A")
				x.linked = reader.Ref
				reader.Spec.(*spec.Service).Variables = map[string]string{"DB_HOST": "DB_HOST"}
				l := &spec.Link{
					Label: "Cache", Engine: spec.LinkEngine_LINK_ENGINE_REDIS, Service: x.service.Name, User: tc.user,
					Accepts: []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_REDIS}},
					Sets:    []*spec.LinkSet{{Name: "DB_HOST", Part: spec.LinkPart_LINK_PART_HOST}},
				}
				apply(t, e, propose(t, e, "Run the reader beside its cache", reader,
					Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &spec.Variable{Value: x.service.Name}},
					Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: l},
				))
				p, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy())
				if tc.want != "" {
					if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
						t.Fatalf("moving the cache away: %v, want %q", err, tc.want)
					}
					if tc.user == "" {
						var move *CacheMoveReaderError
						if !errors.As(err, &move) || move.Reader != reader.Ref.Name || move.ReaderID != serviceID(t, e.db, reader.Ref) ||
							move.Environment != env || move.TargetID != "srv_B" || move.Cache != x.service.Name {
							t.Fatalf("the refusal has no reader and destination for its placement action: %+v", move)
						}
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if noteOf(p, "cache_link_password") == "" {
					t.Fatalf("the move should disclose the cache password: %+v", p.Notes)
				}
			})
		}
	})
}
