// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestMeasuredMeshPathsRecordAndCommitTogether(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(fleetmesh.Type{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		ctx := t.Context()
		var org store.Organization
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			org, err = tx.Organization(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		ref := resource.Ref{Kind: fleetmesh.Kind, Scope: org.ID, Name: fleetmesh.Name}
		const endpoint = "192.0.2.1:51820"
		before := &spec.FleetMesh{
			Overlay: mesh.DefaultOverlay, ContainerPool: mesh.DefaultPool, ReviewedPaths: true,
			Members: []*spec.FleetMeshMember{
				{ServerId: "srv_A", Slot: 1, PublicKey: bytes.Repeat([]byte{1}, 32)},
				{ServerId: "srv_B", Slot: 2, PublicKey: bytes.Repeat([]byte{2}, 32)},
			},
			Candidates: []*spec.FleetMeshCandidate{{ServerId: "srv_A", Kind: mesh.PathIPv4, Endpoint: endpoint}},
		}
		approval := propose(t, e, "Approve private network members", Edit{Ref: ref, Spec: before})
		apply(t, e, approval)
		next := proto.CloneOf(before)
		next.Paths = []*spec.FleetMeshPath{{FirstServer: "srv_A", SecondServer: "srv_B", Kind: mesh.PathIPv4, FirstEndpoint: endpoint}}
		notes := []Note{{Reason: "mesh_path_changed", Message: "srv_A and srv_B connected"}}
		interrupted := errors.New("stopped after recording the automatic plan")
		e.SetMeshPathCheck(func(*spec.FleetMesh, *spec.FleetMesh) error { return interrupted })
		if err := e.ApplyMeasuredMeshPaths(ctx, ref, 1, next, notes); !errors.Is(err, interrupted) {
			t.Fatalf("the interrupted commit returned %v", err)
		}
		read := func(want int) []store.Change {
			t.Helper()
			var changes []store.Change
			if err := db.View(ctx, func(tx *store.Tx) error {
				var err error
				changes, err = tx.ListChanges(ctx, store.ChangePage{}, 10)
				if err != nil {
					return err
				}
				if index := slices.IndexFunc(changes, func(c store.Change) bool { return c.ID == approval.Change }); index >= 0 {
					changes = changes[:index+1]
				}
				revisions, err := tx.RevisionsIn(ctx, org.ID, string(fleetmesh.Kind))
				if err == nil && (len(revisions) != want || revisions[want-1].Revision != want) {
					t.Fatalf("expected mesh revision %d, got %v", want, revisions)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(changes) != want {
				t.Fatalf("expected %d Activity changes since approval, got %d", want, len(changes))
			}
			return changes
		}
		read(1)
		restarted := New(db, e.kinds, e.agents, e.sealer, e.logger)
		restarted.SetMeshPathCheck(func(*spec.FleetMesh, *spec.FleetMesh) error { return nil })
		if err := restarted.ApplyMeasuredMeshPaths(ctx, ref, 1, next, notes); err != nil {
			t.Fatal(err)
		}
		changes := read(2)
		got, err := restarted.Change(ctx, changes[0].ID)
		if err != nil || changes[0].AppliedVia != ViaAutomatic || !hasNote(got.Plan, notes[0].Reason, notes[0].Message) {
			t.Fatalf("the retry must leave one automatic Activity entry and its evidence: %v, %v", got, err)
		}
	})
}

func TestMeshDeploymentPlansDescribeImplicitBridgesAndWithdrawal(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(fleetmesh.Type{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		ctx := t.Context()
		var org store.Organization
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			org, err = tx.Organization(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		config := &spec.FleetMesh{Overlay: mesh.DefaultOverlay, ContainerPool: mesh.DefaultPool, Members: []*spec.FleetMeshMember{
			{ServerId: "srv_A", Slot: 1, PublicKey: bytes.Repeat([]byte{1}, 32), Endpoint: "192.0.2.1:51820", OuterAddress: "192.0.2.1"},
			{ServerId: "srv_B", Slot: 2, PublicKey: bytes.Repeat([]byte{2}, 32)},
		}}
		apply(t, e, propose(t, e, "Enable mesh", Edit{
			Ref: resource.Ref{Kind: fleetmesh.Kind, Scope: org.ID, Name: fleetmesh.Name}, Spec: config,
		}))
		env := production(t, db)
		web := app(env, "nginx:1.27", "srv_A")
		deploy := propose(t, e, "Create a service", web)
		if !hasNote(deploy, "mesh_default_bridge", "web will use its environment bridge on srv_A") {
			t.Fatalf("the create plan doesn't describe the bridge: %v", deploy.Notes)
		}
		apply(t, e, deploy)
		if err := db.View(ctx, func(tx *store.Tx) error {
			services, err := e.MeshImplicitServices(ctx, tx, "srv_A")
			if err == nil && (len(services) != 1 || services[0] != web.Ref) {
				t.Fatalf("the sealed service's implicit bridge wasn't recognized: %v", services)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		update := app(env, "nginx:1.28", "srv_A")
		redeploy := propose(t, e, "Replace a service", update)
		if !hasNote(redeploy, "mesh_default_bridge", "web will use its environment bridge on srv_A") {
			t.Fatalf("the replacement plan doesn't describe the bridge: %v", redeploy.Notes)
		}
		leave := propose(t, e, "Remove the last service", Edit{Ref: web.Ref})
		if !hasNote(leave, "mesh_withdraw_subnets", "mesh subnets on srv_A will be withdrawn") {
			t.Fatalf("the last service's removal doesn't describe withdrawal: %v", leave.Notes)
		}
	})
}
