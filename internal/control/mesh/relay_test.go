// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"log/slog"
	"net/netip"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleet"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestRelayAndRotationRequireAnAppliedMeshPlan(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		log := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(ctx, db, log); err != nil {
			t.Fatal(err)
		}
		hub, err := fleet.New(ctx, db, log)
		if err != nil {
			t.Fatal(err)
		}
		engine := revision.New(db, resource.NewRegistry(fleetmesh.Type{}), nil, nil, log)
		m := New(db, engine, hub, log)
		ids := []string{"nat-a", "nat-b", "public-a", "public-b"}
		reporters := make(map[string]func(*agentv1.MeshReport), len(ids))
		by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
		next := bytes.Repeat([]byte{20}, 32)
		for i, name := range ids {
			server := store.Server{ID: name, Name: name, CertSerial: name}
			if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, server) }); err != nil {
				t.Fatal(err)
			}
			hub.Joined(server)
			inventory := &v1.ServerInventory{}
			if i == 2 {
				inventory.Addresses = []string{"198.51.100.10"}
			}
			if i == 3 {
				inventory.Addresses = []string{"198.51.100.11"}
			}
			detach, err := hub.Attach(ctx, server, inventory, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(detach)
			report := &agentv1.MeshReport{
				PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32), SupportsMeshTransit: true, SupportsPathProbes: true,
				TransitPublicKey: bytes.Repeat([]byte{byte(i + 10)}, 32),
			}
			if i == 0 {
				report.NextPublicKey = next
				report.NextTransitPublicKey = bytes.Repeat([]byte{30}, 32)
			}
			reporters[name] = m.Connect(ctx, name, func(*agentv1.MeshDesired) error { return nil })
			reporters[name](report)
		}
		run := func() {
			t.Helper()
			if err := m.reconcile(ctx); err != nil {
				t.Fatal(err)
			}
		}
		state := func() snapshot {
			t.Helper()
			s, err := m.load(ctx, hub.List())
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		reportPathTests(t, m, reporters, passPaths)
		run()
		if m.pending == "" || state().config.GetRelayServer() != "" || m.streams["nat-a"].last.GetTransit() != nil {
			t.Fatal("relay setup did not wait for plan approval")
		}
		if err := engine.Apply(ctx, m.pending); err != nil {
			t.Fatal(err)
		}
		run()
		if got := state().config.GetRelayServer(); got != "public-a" {
			t.Fatalf("automatic relay choice = %q", got)
		}
		nat := m.streams["nat-a"].last
		if len(nat.GetTransit().GetPeers()) != 1 || nat.GetTransit().GetPeers()[0].GetEndpoint() != "198.51.100.10:51821" {
			t.Fatalf("unexpected NAT transport policy: %v", nat.GetTransit())
		}
		status, err := m.Status(ctx)
		if err != nil || status.GetServers()[0].GetPeers()[0].GetRelayServer() != "public-a" {
			t.Fatalf("no relay path in status: %v, %v", status, err)
		}
		for i, name := range ids[:2] {
			policy := m.streams[name].last
			report := proto.CloneOf(m.reports[name])
			report.Running, report.Generation, report.Applied = true, policy.GetGeneration(), addresses.PolicyDigest(policy)
			reporters[name](report)
			if got := m.HasPeerPath("nat-a", "nat-b"); got != (i == 1) {
				t.Fatalf("after %s acknowledged the relay, HasPeerPath = %t", name, got)
			}
		}
		change, err := m.Plan(ctx, &v1.PlanServerMeshRequest{RelayServerId: "public-b", RotateServerId: "nat-a"}, by)
		if err != nil || !engine.TouchesAccess(change) || change.Resources[0].NoUndo == "" {
			t.Fatalf("relay/rotation plan must require an admin's passkey: %v, %v", change, err)
		}
		if !strings.Contains(change.Notes[0].Message, "Rotate nat-a") || m.streams["nat-a"].last.GetTransit().GetPeers()[0].GetServerId() != "public-a" {
			t.Fatalf("rotation was not described or proposal changed the live path: %v", change.Notes)
		}
		if err := engine.Apply(ctx, change.Change); err != nil {
			t.Fatal(err)
		}
		run()
		s := state()
		if !bytes.Equal(s.membersInFleet()["nat-a"].GetPublicKey(), next) || s.config.GetRelayServer() != "public-b" {
			t.Fatalf("approved key and relay were not committed: %v", s.config)
		}
		peers := m.streams["nat-b"].last.GetPeers()
		relayPeer := m.streams["public-b"].last.GetTransit().GetPeers()[0]
		if !bytes.Equal(relayPeer.GetPublicKey(), bytes.Repeat([]byte{30}, 32)) {
			t.Fatalf("relay used the workload key during rotation: %v", relayPeer)
		}
		if _, err := engine.Undo(ctx, change.Change, by); err == nil {
			t.Fatal("undo would restore a retired WireGuard key")
		}
		if !bytes.Equal(peers[0].GetPublicKey(), next) || m.pending != "" {
			t.Fatalf("peers rediscovered the old key during convergence: %v %q", peers, m.pending)
		}
	})
}

func TestLegacyRelayReceivesOnlyAnEquivalentTopology(t *testing.T) {
	members := map[string]*spec.FleetMeshMember{}
	reports := map[string]*agentv1.MeshReport{}
	for i, id := range []string{"a", "b", "c", "relay"} {
		members[id] = &spec.FleetMeshMember{
			ServerId: id, Slot: uint32(i + 1), TransitPublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32),
		}
		reports[id] = &agentv1.MeshReport{SupportsMeshTransit: true}
	}
	relay := members["relay"]
	relay.Endpoint, relay.OuterAddress = "192.0.2.10:51820", "192.0.2.10"
	config := &spec.FleetMesh{
		ReviewedPaths: true, RelayServer: "relay",
		Members: []*spec.FleetMeshMember{members["a"], members["b"], members["c"], relay},
	}
	add := func(a, b, kind string) {
		config.Paths = append(config.Paths, &spec.FleetMeshPath{FirstServer: a, SecondServer: b, Kind: kind})
	}
	add("a", "b", addresses.PathRelay)
	add("b", "c", addresses.PathRelay)
	add("a", "c", addresses.PathIPv4)
	s := snapshot{config: config, reports: reports}
	pool := netip.MustParsePrefix(addresses.DefaultPool)
	if !s.relayNeedsUpdate(config, members) || s.transit(relay, relay, members, pool) != nil ||
		s.transit(members["a"], relay, members, pool) != nil {
		t.Fatal("an old relay was offered forwarding beyond the reviewed pairs")
	}
	reports["relay"].SupportsMeshTransitPairs = true
	if got := s.transit(relay, relay, members, pool); len(got.GetPairs()) != 2 {
		t.Fatalf("an updated relay lost its selected pairs: %v", got)
	}
	reports["relay"].SupportsMeshTransitPairs = false
	config.Paths[2].Kind = addresses.PathRelay
	if got := s.transit(relay, relay, members, pool); len(got.GetForward()) != 3 || len(got.GetPairs()) != 0 {
		t.Fatalf("a legacy relay did not get the equivalent full topology: %v", got)
	}
}
