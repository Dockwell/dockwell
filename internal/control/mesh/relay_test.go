// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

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
		for _, change := range []struct{ override, before, after string }{
			{"203.0.113.10:51820", "198.51.100.10:51821", "203.0.113.10:51821"},
		} {
			p, err := m.Plan(ctx, &v1.PlanServerMeshRequest{ServerId: "public-a", EndpointOverride: change.override}, by)
			if err != nil || !engine.TouchesAccess(p) {
				t.Fatalf("relay override did not require review: %v", err)
			}
			if err := engine.Apply(ctx, p.Change); err != nil {
				t.Fatal(err)
			}
			before := state()
			assertRelay := func(endpoint string) {
				t.Helper()
				transit := m.streams["nat-a"].last.GetTransit()
				if len(transit.GetPeers()) != 1 || transit.GetPeers()[0].GetEndpoint() != endpoint {
					t.Fatalf("relay endpoint = %v, want %s", transit, endpoint)
				}
			}
			run()
			assertRelay(change.before)
			reportPathTests(t, m, reporters, func(from string, ep *agentv1.MeshPathProbeEndpoint) string {
				if from == "nat-b" && ep.GetAddress() == change.after {
					return addresses.ProbeNoAnswer
				}
				return addresses.ProbePassed
			})
			run()
			assertRelay(change.before)
			reportPathTests(t, m, reporters, passPaths)
			run()
			run()
			assertRelay(change.before)
			after := state()
			if after.revision != before.revision || !proto.Equal(before.membersInFleet()["public-a"], after.membersInFleet()["public-a"]) {
				t.Fatal("discovery from an older agent changed the relay before verification")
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
	s := snapshot{config: config, reports: reports, paths: pathInventory{connected: map[string]bool{"relay": true}}}
	pool := netip.MustParsePrefix(addresses.DefaultPool)
	if !s.relayNeedsUpdate(config, members) || s.transit(relay, relay, members, pool) != nil ||
		s.transit(members["a"], relay, members, pool) != nil {
		t.Fatal("an old relay was offered forwarding beyond the reviewed pairs")
	}
	reports["relay"].SupportsMeshRestrictedPeers = true
	if got := s.transit(relay, relay, members, pool); len(got.GetPairs()) != 2 || len(got.GetRestrictedPeers()) != 3 ||
		len(got.GetPeers()) != 0 || len(got.GetForward()) != 0 {
		t.Fatalf("an updated relay lost its selected pairs: %v", got)
	}
	m := New(nil, nil, nil, slog.New(slog.DiscardHandler))
	m.reports = reports
	report := m.Connect(t.Context(), "relay", func(*agentv1.MeshDesired) error { return nil })
	m.readPathReports(&s)
	if s.relayNeedsUpdate(config, members) || !s.restrictedRelayUnavailable(config, members) || s.transit(relay, relay, members, pool) != nil {
		t.Fatal("a replacement stream inherited permission to receive restricted transit")
	}
	report(&agentv1.MeshReport{SupportsMeshTransit: true, SupportsMeshTransitPairs: true})
	m.readPathReports(&s)
	if !s.relayNeedsUpdate(config, members) || s.transit(relay, relay, members, pool) != nil {
		t.Fatal("a downgraded relay received restricted transit")
	}
	config.Paths[2].Kind = addresses.PathRelay
	if got := s.transit(relay, relay, members, pool); len(got.GetForward()) != 3 || len(got.GetPairs()) != 0 {
		t.Fatalf("a legacy relay did not get the equivalent full topology: %v", got)
	}
}

func TestAppliedPathsSurviveControlDisconnects(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		log := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(ctx, db, log); err != nil {
			t.Fatal(err)
		}
		var org store.Organization
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			org, err = tx.Organization(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		hub, err := fleet.New(ctx, db, log)
		if err != nil {
			t.Fatal(err)
		}
		engine := revision.New(db, resource.NewRegistry(fleetmesh.Type{}), nil, nil, log)
		config := &spec.FleetMesh{
			Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool, RelayServer: "relay", ReviewedPaths: true,
			Paths: []*spec.FleetMeshPath{
				{FirstServer: "a", SecondServer: "b", Kind: addresses.PathRelay, RelayEndpoint: "192.0.2.1:51821"},
				{FirstServer: "a", SecondServer: "c", Kind: addresses.PathIPv4, SecondEndpoint: "192.0.2.2:51820"},
				{FirstServer: "b", SecondServer: "c", Kind: addresses.PathRelay, RelayEndpoint: "192.0.2.1:51821"},
			},
		}
		ids := []string{"a", "b", "c", "relay"}
		for i, id := range ids {
			server := store.Server{ID: id, Name: id, CertSerial: id}
			if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, server) }); err != nil {
				t.Fatal(err)
			}
			hub.Joined(server)
			member := &spec.FleetMeshMember{
				ServerId: id, Slot: uint32(i + 1),
				PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32), TransitPublicKey: bytes.Repeat([]byte{byte(i + 5)}, 32),
			}
			if id == "relay" {
				member.Endpoint, member.OuterAddress = "192.0.2.1:51820", "192.0.2.1"
			}
			config.Members = append(config.Members, member)
		}
		p, err := engine.Propose(ctx, revision.Proposal{Actor: revision.SystemActor, Summary: "Reviewed mesh", Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: fleetmesh.Kind, Scope: org.ID, Name: fleetmesh.Name}, Spec: config,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Apply(ctx, p.Change); err != nil {
			t.Fatal(err)
		}
		m := New(db, engine, hub, log)
		reports := map[string]*agentv1.MeshReport{}
		for _, member := range config.GetMembers() {
			reports[member.GetServerId()] = &agentv1.MeshReport{
				PublicKey: member.GetPublicKey(), TransitPublicKey: member.GetTransitPublicKey(),
				SupportsMeshTransit: true, SupportsMeshRestrictedPeers: true,
			}
		}
		send := func(*agentv1.MeshDesired) error { return nil }
		run := func() {
			t.Helper()
			if err := m.reconcile(ctx); err != nil {
				t.Fatal(err)
			}
		}
		connect := func(streamCtx context.Context, id string) {
			m.Connect(streamCtx, id, send)(reports[id])
		}
		disconnect := func(cancel context.CancelFunc, id string) {
			t.Helper()
			cancel()
			timeout := time.NewTimer(5 * time.Second)
			defer timeout.Stop()
			for {
				m.mu.Lock()
				closed := m.streams[id] == nil
				m.mu.Unlock()
				if closed {
					return
				}
				select {
				case <-m.wake:
				case <-timeout.C:
					t.Fatalf("%s still had a control stream", id)
				}
			}
		}
		relayCtx, stopRelay := context.WithCancel(ctx)
		defer stopRelay()
		directCtx, stopDirect := context.WithCancel(ctx)
		defer stopDirect()
		connect(ctx, "a")
		connect(ctx, "b")
		connect(directCtx, "c")
		connect(relayCtx, "relay")
		run()
		installed := map[string]*agentv1.MeshDesired{}
		for _, id := range ids {
			installed[id] = m.streams[id].last
			if installed[id].GetListenPort() == 0 {
				t.Fatalf("%s had no installed policy", id)
			}
		}
		if len(installed["relay"].GetTransit().GetPairs()) != 2 || len(installed["a"].GetPeers()) != 2 {
			t.Fatalf("the fixture needs restricted transit and a direct peer: %v", installed)
		}
		unchanged := func(ids ...string) {
			t.Helper()
			for _, id := range ids {
				if got := m.streams[id].last; !proto.Equal(installed[id], got) {
					t.Fatalf("%s's policy changed when a control stream dropped: got %v, want %v", id, got, installed[id])
				}
			}
		}
		disconnect(stopRelay, "relay")
		run()
		unchanged("a", "b", "c")
		disconnect(stopDirect, "c")
		run()
		unchanged("a", "b")

		m = New(db, engine, hub, log)
		connect(ctx, "a")
		run()
		unchanged("a")
		for _, id := range ids[1:3] {
			connect(ctx, id)
		}
		run()
		unchanged("a", "b", "c")
		olderRelay := m.Connect(ctx, "relay", send)
		run()
		unchanged("a", "b", "c")
		if got := m.streams["relay"].last; !proto.Equal(got, &agentv1.MeshDesired{Probe: true}) {
			t.Fatalf("a relay without a current capability report must receive only an inventory request: %v", got)
		}
		old := proto.CloneOf(reports["relay"])
		old.SupportsMeshRestrictedPeers = false
		olderRelay(old)
		run()
		if got := m.streams["relay"].last.GetTransit(); got != nil {
			t.Fatalf("the older relay received incompatible forwarding: %v", got)
		}
		client := m.streams["a"].last
		if client.GetTransit() != nil || len(client.GetPeers()) != 1 || client.GetPeers()[0].GetServerId() != "c" {
			t.Fatalf("the downgrade failed to withhold restricted transit and keep the direct peer: %v", client)
		}
	})
}

func TestAutomaticRelayMoveRequiresEveryAffectedPairAndReviewedDestination(t *testing.T) {
	config := &spec.FleetMesh{ReviewedPaths: true, RelayServer: "relay"}
	s := snapshot{config: config, reports: map[string]*agentv1.MeshReport{}, paths: pathInventory{
		connected: map[string]bool{}, approved: map[pathPair]*spec.FleetMeshPath{}, results: map[pathProbeKey]*agentv1.MeshPathProbeResult{},
	}}
	for i, id := range []string{"a", "b", "c", "relay"} {
		member := &spec.FleetMeshMember{ServerId: id, PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32), TransitPublicKey: bytes.Repeat([]byte{byte(i + 10)}, 32)}
		config.Members = append(config.Members, member)
		s.servers = append(s.servers, &v1.Server{Id: id, Name: id})
		s.paths.connected[id] = true
		s.reports[id] = &agentv1.MeshReport{PublicKey: member.GetPublicKey(), SupportsPathProbes: true, SupportsMeshTransit: true, SupportsMeshRestrictedPeers: true}
	}
	config.Members[3].OuterAddress = "192.0.2.1"
	config.Members[0].Override = "198.51.100.10:51820"
	for _, p := range []*spec.FleetMeshPath{
		{FirstServer: "a", SecondServer: "b", Kind: addresses.PathRelay},
		{FirstServer: "b", SecondServer: "c", Kind: addresses.PathRelay},
		{FirstServer: "a", SecondServer: "c", Kind: addresses.PathIPv4, FirstEndpoint: "198.51.100.10:51820"},
	} {
		config.Paths = append(config.Paths, p)
		s.paths.approved[pairOf(p.GetFirstServer(), p.GetSecondServer())] = p
	}
	const replacement = "192.0.2.2:51821"
	s.paths.endpoints = map[string][]*agentv1.MeshPathProbeEndpoint{"relay": {{Kind: addresses.PathRelay, Address: replacement}}}
	for _, id := range []string{"a", "b"} {
		s.paths.results[pathProbeKey{id, "relay", addresses.PathRelay, replacement}] = &agentv1.MeshPathProbeResult{Outcome: addresses.ProbePassed}
	}
	config.Candidates = []*spec.FleetMeshCandidate{{ServerId: "relay", Kind: addresses.PathRelay, Endpoint: replacement}}
	if got := s.automaticPaths(); got != nil {
		t.Fatalf("moved the relay before its last affected pair passed: %v", got)
	}
	s.paths.results[pathProbeKey{"c", "relay", addresses.PathRelay, replacement}] = &agentv1.MeshPathProbeResult{Outcome: addresses.ProbePassed}
	if got := s.automaticPaths(); got != nil {
		t.Fatalf("discovery alone moved the relay: %v", got)
	}
	s.paths.stage = make(map[pathPair]*spec.FleetMeshPath)
	for _, before := range config.GetPaths() {
		if before.GetKind() == addresses.PathRelay {
			after := proto.CloneOf(before)
			after.RelayEndpoint = replacement
			s.paths.stage[pairOf(after.GetFirstServer(), after.GetSecondServer())] = after
		}
	}
	got := s.automaticPaths()
	if len(got.GetPaths()) != 3 || got.GetPaths()[0].GetRelayEndpoint() != replacement || got.GetPaths()[2].GetRelayEndpoint() != replacement {
		t.Fatalf("the replacement was not installed for both pairs: %v", got)
	}
	notes := s.describePathChanges(got)
	if len(notes) != 2 {
		t.Fatalf("wanted only the two changed pairs in Activity: %v", notes)
	}
	for i, pair := range []pathPair{{"a", "b"}, {"b", "c"}} {
		p := notes[i].MeshPath
		if p.GetFirstServer() != pair.first || p.GetSecondServer() != pair.second || p.GetPreviousKind() != addresses.PathRelay ||
			len(p.GetPreviousEndpoints()) != 1 || p.GetPreviousEndpoints()[0] != "192.0.2.1:51821" ||
			len(p.GetEndpoints()) != 1 || p.GetEndpoints()[0] != replacement || len(p.GetTests()) != 2 {
			t.Fatalf("missing old and new endpoints or evidence for %v: %v", pair, p)
		}
		for _, test := range p.GetTests() {
			if test.GetEndpoint() != replacement || test.GetOutcome() != addresses.ProbePassed {
				t.Fatalf("Activity evidence did not match the selected endpoint: %v", test)
			}
		}
	}
	s.paths.stage = nil
	s.paths.connected["relay"] = false
	if got := s.automaticPaths(); got != nil {
		t.Fatalf("a changed restricted path was selected without a current relay report: %v", got)
	}
	s.paths.connected["relay"] = true
	config.Candidates = nil
	if got := s.automaticPaths(); got != nil {
		t.Fatalf("an unreviewed address reached automatic selection: %v", got)
	}
}
