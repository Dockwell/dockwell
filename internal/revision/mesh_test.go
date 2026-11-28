// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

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
