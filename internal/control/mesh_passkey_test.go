// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"bytes"
	"log/slog"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestMeshPasskeyAtPublicApply(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		ctx := t.Context()
		browser := signedIn(t, f)
		client := changeClient(browser, browser.origin)
		a, b := f.addNamedServer(t, "a", true).id.ServerID, f.addNamedServer(t, "b", true).id.ServerID
		var org string
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			organization, err := tx.Organization(ctx)
			org = organization.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		ref := resource.Ref{Kind: fleetmesh.Kind, Scope: org, Name: fleetmesh.Name}
		start := &spec.FleetMesh{Overlay: mesh.DefaultOverlay, ContainerPool: mesh.DefaultPool, Members: []*spec.FleetMeshMember{
			{ServerId: a, Slot: 1, PublicKey: bytes.Repeat([]byte{1}, 32), TransitPublicKey: bytes.Repeat([]byte{3}, 32), Endpoint: "198.51.100.1:51820", OuterAddress: "198.51.100.1"},
			{ServerId: b, Slot: 2, PublicKey: bytes.Repeat([]byte{2}, 32), TransitPublicKey: bytes.Repeat([]byte{4}, 32)},
		}, Candidates: []*spec.FleetMeshCandidate{{ServerId: a, Kind: mesh.PathTailscale, Endpoint: "100.64.0.1:51820"}}}
		propose := func(t *testing.T, engine *revision.Engine, cfg *spec.FleetMesh, base int) *revision.Plan {
			t.Helper()
			p, err := engine.Propose(ctx, revision.Proposal{
				Summary: "Review mesh paths", Actor: revision.SystemActor,
				Edits: []revision.Edit{{Ref: ref, Base: base, Spec: cfg}},
			})
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		legacy := revision.New(f.store, f.kinds, nil, f.keeper, slog.New(slog.DiscardHandler))
		draft := propose(t, legacy, start, 0)
		shown, err := client.GetChange(ctx, connect.NewRequest(&v1.GetChangeRequest{Id: draft.Change}))
		if err != nil || !shown.Msg.GetChange().GetStaleMeshDraft() {
			t.Fatalf("old public draft was not marked stale: %v", err)
		}
		if _, err := client.ApplyChange(ctx, connect.NewRequest(&v1.ApplyChangeRequest{Id: draft.Change})); reasonOf(err) != "plan_stale" {
			t.Fatalf("old public draft was not refused before step-up: %v", err)
		}
		// Seed the equivalent already-applied policy through the pre-upgrade engine.
		if err := legacy.Apply(ctx, draft.Change); err != nil {
			t.Fatal(err)
		}
		reportA := f.server.mesh.Connect(ctx, a, func(*agentv1.MeshDesired) error { return nil })
		type probe struct {
			endpoint *agentv1.MeshPathProbeEndpoint
			grantID  string
		}
		grant := make(chan probe, 1)
		reportB := f.server.mesh.Connect(ctx, b, func(d *agentv1.MeshDesired) error {
			for _, peer := range d.GetPathProbes().GetPeers() {
				if i := slices.IndexFunc(peer.GetEndpoints(), func(ep *agentv1.MeshPathProbeEndpoint) bool {
					return peer.GetServerId() == a && ep.GetKind() == mesh.PathTailscale
				}); i >= 0 {
					select {
					case grant <- probe{peer.GetEndpoints()[i], peer.GetGrantId()}:
					default:
					}
				}
			}
			return nil
		})
		reportA(&agentv1.MeshReport{PublicKey: start.Members[0].GetPublicKey(), SupportsPathProbes: true, TailscaleAddresses: []string{"100.64.0.1"}})
		bReport := &agentv1.MeshReport{PublicKey: start.Members[1].GetPublicKey(), SupportsPathProbes: true, TailscaleAddresses: []string{"100.64.0.2"}}
		reportB(bReport)
		select {
		case chosen := <-grant:
			bReport = proto.CloneOf(bReport)
			bReport.PathResults = []*agentv1.MeshPathProbeResult{{
				ServerId: a, Endpoint: chosen.endpoint, Outcome: mesh.ProbePassed, GrantId: chosen.grantID,
				CheckedUnix: time.Now().Unix(), RttMicros: 1000, ObservedSource: "100.64.0.2",
			}}
			reportB(bReport)
		case <-time.After(10 * time.Second):
			t.Fatal("the control server did not issue the reviewed Tailscale probe grant")
		}
		for _, mode := range []string{"primary", "transit", "path"} {
			t.Run(mode, func(t *testing.T) {
				cfg := proto.CloneOf(start)
				cfg.ReviewedPaths = true
				p := &spec.FleetMeshPath{FirstServer: a, SecondServer: b, FirstEndpoint: "100.64.0.1:51820", Kind: mesh.PathTailscale}
				if a > b {
					p.FirstServer, p.SecondServer = b, a
					p.FirstEndpoint, p.SecondEndpoint = "", p.GetFirstEndpoint()
				}
				cfg.Paths = []*spec.FleetMeshPath{p}
				switch mode {
				case "primary":
					cfg.Members[1].PublicKey = bytes.Repeat([]byte{5}, 32)
				case "transit":
					cfg.Members[1].TransitPublicKey = bytes.Repeat([]byte{6}, 32)
				}
				plan := propose(t, f.engine, cfg, 1)
				display, err := client.GetChange(ctx, connect.NewRequest(&v1.GetChangeRequest{Id: plan.Change}))
				if err != nil {
					t.Fatal(err)
				}
				shown := display.Msg.GetChange().GetPlan()
				if shown.MeshNeedsPasskey == nil || shown.GetMeshNeedsPasskey() != (mode != "path") {
					t.Fatalf("wrong public passkey decision: %v", shown)
				}
				_, err = client.ApplyChange(ctx, connect.NewRequest(&v1.ApplyChangeRequest{Id: plan.Change}))
				if mode == "path" && err != nil || mode != "path" && reasonOf(err) != authapi.ReasonNeedsStepUp {
					t.Fatalf("apply with no passkey for %s: %v", mode, err)
				}
			})
		}
	})
}
