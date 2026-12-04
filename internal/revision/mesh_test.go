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
			Candidates: []*spec.FleetMeshCandidate{
				{ServerId: "srv_A", Kind: mesh.PathIPv4, Endpoint: endpoint},
				{ServerId: "srv_A", Kind: mesh.PathTailscale, Endpoint: "100.64.0.1:51820"},
			},
		}
		approval := propose(t, e, "Approve private network members", Edit{Ref: ref, Spec: before})
		e.SetMeshPathCheck(func(_, _ *spec.FleetMesh, reviewed bool) error {
			if !reviewed {
				t.Fatal("applying a stored mesh plan did not require review")
			}
			return nil
		})
		apply(t, e, approval)
		next := proto.CloneOf(before)
		next.Paths = []*spec.FleetMeshPath{{FirstServer: "srv_A", SecondServer: "srv_B", Kind: mesh.PathIPv4, FirstEndpoint: endpoint}}
		notes := []Note{{Reason: "mesh_path_changed", Message: "srv_A and srv_B connected"}}
		interrupted := errors.New("stopped after recording the automatic plan")
		e.SetMeshPathCheck(func(_, _ *spec.FleetMesh, reviewed bool) error {
			if reviewed {
				t.Fatal("an automatic measured change was treated as a reviewed plan")
			}
			return interrupted
		})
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
		restarted.SetMeshPathCheck(func(*spec.FleetMesh, *spec.FleetMesh, bool) error { return nil })
		if err := restarted.ApplyMeasuredMeshPaths(ctx, ref, 1, next, notes); err != nil {
			t.Fatal(err)
		}
		changes := read(2)
		got, err := restarted.Change(ctx, changes[0].ID)
		if err != nil || changes[0].AppliedVia != ViaAutomatic || !hasNote(got.Plan, notes[0].Reason, notes[0].Message) {
			t.Fatalf("the retry must leave one automatic Activity entry and its evidence: %v, %v", got, err)
		}
		fallback := proto.CloneOf(next)
		fallback.Paths[0] = &spec.FleetMeshPath{
			FirstServer: "srv_A", SecondServer: "srv_B", Kind: mesh.PathTailscale, FirstEndpoint: "100.64.0.1:51820",
			Previous: next.GetPaths()[0], SwitchedUnix: 1700000000, SwitchReason: mesh.PathFailed, SwitchBackoff: 1,
		}
		unleased := proto.CloneOf(fallback)
		unleased.Paths[0].Previous = nil
		if err := restarted.ApplyMeasuredMeshPaths(ctx, ref, 2, unleased, notes); !errors.Is(err, ErrInvalid) {
			t.Fatalf("an automatic move without a prior selection returned %v", err)
		}
		unapproved := proto.CloneOf(fallback)
		unapproved.Paths[0].FirstEndpoint = "100.64.0.9:51820"
		widened := proto.CloneOf(fallback)
		widened.Candidates = append(widened.Candidates, &spec.FleetMeshCandidate{ServerId: "srv_A", Kind: mesh.PathIPv4, Endpoint: "192.0.2.9:51820"})
		for _, change := range []*spec.FleetMesh{unapproved, widened} {
			if err := restarted.ApplyMeasuredMeshPaths(ctx, ref, 2, change, notes); !errors.Is(err, ErrInvalid) {
				t.Fatalf("automatic change escaped the applied review: %v", err)
			}
		}
		if err := restarted.ApplyMeasuredMeshPaths(ctx, ref, 2, fallback, notes); err != nil {
			t.Fatal(err)
		}
		// The fallback is the fleet's: Activity lists and counts it under Fleet, and
		// with every change, though Dockwell made it (ADR 0130).
		fell := read(3)[0]
		if fell.Fleet != store.FleetPrivateNetwork {
			t.Errorf("the automatic fallback's fleet scope is %q, want %q", fell.Fleet, store.FleetPrivateNetwork)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			for _, f := range []store.TimelineFilter{{Fleet: true}, {Changes: true}} {
				places, err := tx.TimelinePlaces(ctx, store.TimelineQuery{Filter: f})
				if err != nil {
					return err
				}
				if !slices.ContainsFunc(places, func(p store.TimelinePlace) bool { return p.ID == fell.ID }) {
					t.Errorf("the timeline under %+v leaves out the automatic fallback", f)
				}
				tally, err := tx.TimelineCounts(ctx, f)
				if err != nil {
					return err
				}
				if tally.Changes < 3 {
					t.Errorf("the timeline under %+v counts %d changes, want the three path changes at least", f, tally.Changes)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		again := New(db, e.kinds, e.agents, e.sealer, e.logger)
		recovery := proto.CloneOf(next)
		recovery.Paths[0].Previous = &spec.FleetMeshPath{FirstServer: "srv_A", SecondServer: "srv_B", Kind: mesh.PathTailscale, FirstEndpoint: "100.64.0.1:51820"}
		recovery.Paths[0].SwitchedUnix = 1700000150
		recovery.Paths[0].SwitchReason = mesh.PathRecovered
		if err := again.ApplyMeasuredMeshPaths(ctx, ref, 3, recovery, notes); err != nil {
			t.Fatal(err)
		}
		read(4)
		rejected := proto.CloneOf(recovery)
		rejected.Paths[0].Rejected = recovery.GetPaths()[0].GetPrevious()
		rejected.Paths[0].TrialRetrySeconds = 600
		rejected.Paths[0].RetryAfterUnix = 1700000750
		if err := again.ApplyMeasuredMeshPaths(ctx, ref, 4, rejected, []Note{{Reason: "mesh_trial_rejected", Message: "the pair kept its installed path"}}); err != nil {
			t.Fatal(err)
		}
		read(5)
		if err := db.View(ctx, func(tx *store.Tx) error {
			stored, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
			if err != nil {
				return err
			}
			var got spec.FleetMesh
			if err := proto.Unmarshal(stored.Spec, &got); err != nil {
				return err
			}
			if !proto.Equal(&got, rejected) {
				t.Fatalf("restart lost the committed handoff history: %v", &got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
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

func TestPreviousRelayExceptionRequiresTheReviewedIdentity(t *testing.T) {
	relayR := &spec.FleetMeshMember{ServerId: "r", TransitPublicKey: bytes.Repeat([]byte{1}, 32)}
	relayS := &spec.FleetMeshMember{ServerId: "s", TransitPublicKey: bytes.Repeat([]byte{2}, 32)}
	previous := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: mesh.PathRelay, RelayEndpoint: "192.0.2.1:51821"}
	current := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: mesh.PathIPv4, FirstEndpoint: "192.0.2.3:51820"}
	live := proto.CloneOf(current)
	live.Previous, live.PreviousRelayIdentity = previous, mesh.RelayIdentity(relayR)
	before := &spec.FleetMesh{
		RelayServer: "s", Members: []*spec.FleetMeshMember{relayR, relayS}, Paths: []*spec.FleetMeshPath{live},
		Candidates: []*spec.FleetMeshCandidate{{ServerId: "s", Kind: mesh.PathRelay, Endpoint: "192.0.2.2:51821"}},
	}
	for _, reason := range []string{mesh.PathFailed, mesh.PathRestored} {
		t.Run(reason, func(t *testing.T) {
			before := proto.CloneOf(before)
			after := proto.CloneOf(before)
			rollback := proto.CloneOf(previous)
			rollback.Previous, rollback.SwitchReason = current, reason
			after.Paths[0] = rollback
			if approvedMeshDestinations(before, after) {
				t.Fatal("S acquired R's previously authorized destination")
			}
			before.RelayServer, after.RelayServer = "r", "r"
			if !approvedMeshDestinations(before, after) {
				t.Fatal("the exact prior relay identity lost its rollback exception")
			}
			rollback.RelayEndpoint = "192.0.2.9:51821"
			if approvedMeshDestinations(before, after) {
				t.Fatal("the rollback exception admitted a different unapproved address")
			}
		})
	}
}
