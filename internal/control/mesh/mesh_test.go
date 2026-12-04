// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/id"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestMeshPlansKeepAndReleaseAddresses(t *testing.T) {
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
		reporters := map[string]func(*agentv1.MeshReport){}
		add := func(id string, k byte, outer string, public bool) {
			t.Helper()
			srv := store.Server{ID: id, Name: id, CertSerial: id}
			if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, srv) }); err != nil {
				t.Fatal(err)
			}
			hub.Joined(srv)
			if public {
				detach, err := hub.Attach(ctx, srv, &v1.ServerInventory{Addresses: []string{outer}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(detach)
			} else {
				hub.SeenConnecting(id, outer+":12345")
			}
			reporters[id] = m.Connect(ctx, id, func(*agentv1.MeshDesired) error { return nil })
			reporters[id](&agentv1.MeshReport{PublicKey: bytes.Repeat([]byte{k}, 32), SupportsPathProbes: true})
		}
		add("srv_a", 1, "198.51.100.1", true)
		if err := m.reconcile(ctx); err != nil || m.pending != "" {
			t.Fatalf("one server got a plan, %s: %v", m.pending, err)
		}
		add("srv_b", 2, "203.0.113.2", false)
		reportPathTests(t, m, reporters, passPaths)
		if err := m.reconcile(ctx); err != nil || m.pending == "" {
			t.Fatalf("two servers did not get a plan: %v", err)
		}
		applyPlan := func(id string) {
			t.Helper()
			if err := engine.Apply(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		p, err := engine.Change(ctx, m.pending)
		if err != nil || !engine.TouchesAccess(p.Plan) || len(p.Plan.Notes) < 3 {
			t.Fatalf("reviewed plan lacks hosts or passkey gate: %+v, %v", p, err)
		}
		discarded := m.pending
		if err := engine.Discard(ctx, discarded, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}); err != nil {
			t.Fatal(err)
		}
		fresh := New(db, engine, hub, log)
		freshReports := map[string]func(*agentv1.MeshReport){}
		for id, report := range m.reports {
			freshReports[id] = fresh.Connect(ctx, id, func(*agentv1.MeshDesired) error { return nil })
			freshReports[id](report)
		}
		reportPathTests(t, fresh, freshReports, passPaths)
		if err := fresh.reconcile(ctx); err != nil || fresh.pending != "" {
			t.Fatalf("a discarded automatic proposal came back after restart: %s, %v", fresh.pending, err)
		}
		reviewed, err := m.Plan(ctx, &v1.PlanServerMeshRequest{}, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic})
		if err != nil {
			t.Fatal(err)
		}
		applyPlan(reviewed.Change)
		get := func() snapshot {
			t.Helper()
			s, err := m.load(ctx, hub.List())
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		s := get()
		a, b := s.membersInFleet()["srv_a"], s.membersInFleet()["srv_b"]
		if a.GetSlot() == 0 || b.GetSlot() == 0 || a.GetSlot() == b.GetSlot() || a.GetEndpoint() == "" || b.GetEndpoint() != "" {
			t.Fatalf("bad address allocation: %v, %v", a, b)
		}
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		d := m.streams["srv_b"].last
		if len(d.GetPeers()) != 1 || !d.GetPeers()[0].GetKeepAlive() {
			t.Fatalf("NAT peer has no persistent keepalive: %v", d)
		}
		const warning = "Private DNS has no host nameservers."
		reporters["srv_a"](&agentv1.MeshReport{
			PublicKey: a.GetPublicKey(), Running: true, DnsProblem: warning, SupportsPathProbes: true,
			Peers: []*agentv1.MeshHandshake{{ServerId: "srv_b", LastHandshakeUnix: time.Now().Unix(), ProbePassed: true}},
		})
		status, err := m.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		row := slices.IndexFunc(status.GetServers(), func(row *v1.ServerMesh) bool { return row.GetServerId() == "srv_a" })
		if row < 0 || status.Servers[row].GetProblem() != warning || status.Servers[row].GetState() != "running" {
			t.Fatalf("the DNS warning hid the running tunnel or was lost: %v", status.GetServers())
		}
		restarted := New(db, engine, hub, log)
		stored, err := restarted.load(ctx, hub.List())
		if err != nil || stored.membersInFleet()["srv_b"].GetSlot() != b.GetSlot() {
			t.Fatalf("agent allocation lost across control restart: %v", err)
		}
		remove, err := engine.RemoveServer(ctx, revision.RemoveServer{Server: "srv_b", Compromised: true},
			revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic})
		if err != nil {
			t.Fatal(err)
		}
		applyPlan(remove.Change)
		hub.Removed("srv_b")
		m.Removed("srv_b")
		if err := m.reconcile(ctx); err != nil || m.streams["srv_a"].last.GetListenPort() != 0 {
			t.Fatalf("revoked peer survived: %v", err)
		}
		withdrawal := m.streams["srv_a"].last
		if withdrawal.GetGeneration() == 0 || len(get().config.GetRetired()) != 1 {
			t.Fatal("the retirement was not persisted or sent")
		}
		add("srv_c", 3, "203.0.113.3", false)
		delete(reporters, "srv_b")
		reportPathTests(t, m, reporters, passPaths)
		if err := m.reconcile(ctx); err != nil || m.pending == "" {
			t.Fatalf("no replacement plan: %v", err)
		}
		beforeAck := m.pending
		pending, _, err := get().candidate(&v1.PlanServerMeshRequest{}, false)
		if err != nil || pending.GetMembers()[1].GetSlot() == b.GetSlot() {
			t.Fatalf("the held slot was reused with a peer away: %v, %v", pending, err)
		}
		reporters["srv_a"](&agentv1.MeshReport{PublicKey: a.GetPublicKey(), SupportsPathProbes: true, Generation: withdrawal.GetGeneration(), Applied: bytes.Repeat([]byte{1}, 32)})
		if err := m.reconcile(ctx); err != nil || m.pending != beforeAck {
			t.Fatalf("the generation alone released the held slot: %v", err)
		}
		reporters["srv_a"](&agentv1.MeshReport{PublicKey: a.GetPublicKey(), SupportsPathProbes: true, Generation: withdrawal.GetGeneration(), Applied: addresses.PolicyDigest(withdrawal)})
		if err := m.reconcile(ctx); err != nil || m.pending == beforeAck {
			t.Fatalf("the acknowledged withdrawal did not release the slot: %v", err)
		}
		applyPlan(m.pending)
		s = get()
		if s.membersInFleet()["srv_c"].GetSlot() != b.GetSlot() || s.membersInFleet()["srv_a"].GetSlot() != a.GetSlot() {
			t.Fatalf("the replacement didn't reuse only the vacancy: %v", s.config)
		}
	})
}

func TestMeshRunningRequiresAHandshakeAndAProbe(t *testing.T) {
	peer := &spec.FleetMeshMember{ServerId: "peer", PublicKey: bytes.Repeat([]byte{1}, 32)}
	s := snapshot{servers: []*v1.Server{{Id: "peer"}}}
	observed := &agentv1.MeshHandshake{ServerId: "peer", LastHandshakeUnix: time.Now().Unix()}
	report := &agentv1.MeshReport{Running: true, Peers: []*agentv1.MeshHandshake{observed}}
	if status := s.peerStatus(peer, peer.GetEndpoint(), report); status.GetRunning() || !strings.Contains(status.GetProblem(), "probe did not cross") {
		t.Fatalf("a handshake alone showed the tunnel as running: %v", status)
	}
	observed.ProbePassed = true
	if status := s.peerStatus(peer, peer.GetEndpoint(), report); !status.GetRunning() || status.GetProblem() != "" {
		t.Fatalf("a handshake and a probe did not show the tunnel as running: %v", status)
	}
	observed.LastHandshakeUnix = 0
	if status := s.peerStatus(peer, peer.GetEndpoint(), report); status.GetRunning() {
		t.Fatalf("a probe alone showed the tunnel as running: %v", status)
	}
}

func TestMeshSubnetsWaitForWithdrawalAndPendingPlacements(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 1)[0]
	allocation := &agentv1.MeshNetwork{Scope: env, Subnet: "10.112.0.0/26"}
	block := netip.MustParsePrefix("10.112.0.0/20")
	m := New(db, nil, nil, nil)
	s := snapshot{
		config:  &spec.FleetMesh{Members: []*spec.FleetMeshMember{{ServerId: "owner"}, {ServerId: "peer"}}},
		servers: []*v1.Server{{Id: "owner"}, {Id: "peer"}},
		reports: map[string]*agentv1.MeshReport{"owner": {Allocations: []*agentv1.MeshNetwork{allocation}}, "peer": {}},
	}
	if released := m.releasedAllocations(s, "owner", block); len(released) != 0 {
		t.Fatalf("released while the remote member was away: %v", released)
	}
	old := &agentv1.MeshDesired{Peers: []*agentv1.MeshPeer{{ServerId: "owner", Networks: []*agentv1.MeshNetwork{allocation}}}}
	m.streams["peer"] = &stream{last: old}
	s.reports["peer"].Applied = addresses.PolicyDigest(old)
	if released := m.releasedAllocations(s, "owner", block); len(released) != 0 {
		t.Fatalf("released while the remote member still routed to the subnet: %v", released)
	}
	current := &agentv1.MeshDesired{Peers: []*agentv1.MeshPeer{{ServerId: "owner"}}}
	m.streams["peer"].last = current
	if released := m.releasedAllocations(s, "owner", block); len(released) != 0 {
		t.Fatalf("released before the replacement policy was confirmed: %v", released)
	}
	s.reports["peer"].Applied = addresses.PolicyDigest(current)
	s.placed = map[string]map[string]bool{"owner": {env: true}}
	if released := m.releasedAllocations(s, "owner", block); len(released) != 0 {
		t.Fatalf("released despite a pending placement: %v", released)
	}
	s.placed = nil
	if released := m.releasedAllocations(s, "owner", block); len(released) != 1 || released[0] != allocation {
		t.Fatalf("the acknowledged withdrawal did not release the lease: %v", released)
	}
}

func TestMeshPublicEndpointFollowsProvenAddressAndPinsOverrides(t *testing.T) {
	approved := &spec.FleetMeshMember{ServerId: "public", Endpoint: "192.0.2.10:51820", OuterAddress: "192.0.2.10"}
	private := &spec.FleetMeshMember{ServerId: "private"}
	approved.PublicKey, private.PublicKey = bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	fleetServer := &v1.Server{Id: "public", Network: &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: "192.0.2.12"}}}
	s := snapshot{
		servers: []*v1.Server{fleetServer, {Id: "private"}},
		config:  &spec.FleetMesh{Members: []*spec.FleetMeshMember{approved, private}},
	}
	if got := s.effectiveMembers()["public"]; got.GetEndpoint() != "192.0.2.12:51820" ||
		!bytes.Equal(got.GetPublicKey(), approved.GetPublicKey()) || !canPair(got, private) {
		t.Fatalf("the public endpoint didn't follow its proven address for the private-path peer: %v", got)
	}
	fleetServer.Network.Ipv4.Unproven = true
	if got := s.effectiveMembers()["public"]; got.GetEndpoint() != approved.GetEndpoint() {
		t.Fatalf("an unproven endpoint replaced the approved one: %v", got)
	}
	fleetServer.Network.Ipv4.Unproven = false
	approved.Override = approved.Endpoint
	if got := s.effectiveMembers()["public"]; got.GetEndpoint() != approved.GetEndpoint() {
		t.Fatalf("the override did not remain pinned: %v", got)
	}
}

func TestMeshApprovesOutboundOnlyMembersWithoutPathsAndRefusesOverlappingRoutes(t *testing.T) {
	nat := func(outer string) *v1.ServerNetwork {
		return &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: outer, Unproven: true}}
	}
	s := snapshot{
		config:  &spec.FleetMesh{Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool},
		servers: []*v1.Server{{Id: "a", Name: "a", Network: nat("198.51.100.1")}, {Id: "b", Name: "b", Network: nat("203.0.113.2")}},
		reports: map[string]*agentv1.MeshReport{
			"a": {PublicKey: bytes.Repeat([]byte{1}, 32), SupportsPathProbes: true},
			"b": {PublicKey: bytes.Repeat([]byte{2}, 32), SupportsPathProbes: true},
		},
		paths: pathInventory{connected: map[string]bool{"a": true, "b": true}},
	}
	test := func(req *v1.PlanServerMeshRequest, members int, words string) {
		t.Helper()
		got, notes, err := s.candidate(req, true)
		if err != nil || len(got.GetMembers()) != members || len(got.GetPaths()) != 0 || !slices.ContainsFunc(notes, func(n revision.Note) bool {
			return strings.Contains(n.Message, words)
		}) {
			t.Fatalf("members = %v, notes = %v: %v", got, notes, err)
		}
	}
	test(&v1.PlanServerMeshRequest{}, 2, "tests the approved endpoints")
	override := &v1.PlanServerMeshRequest{ServerId: "a", EndpointOverride: "198.51.100.1:59999"}
	test(override, 2, "Allow private network tests to a at 198.51.100.1:59999")
	s.reports["a"].Occupied = []string{"10.113.48.0/20"}
	test(override, 0, "10.113.48.0/20 overlaps the mesh range 10.112.0.0/12. Choose unused mesh ranges")
	override.ContainerPool = "10.80.0.0/12"
	test(override, 2, "tests the approved endpoints")
}

func TestMeshPlanAcceptsEitherFirewallGuardAndKeepsTheFix(t *testing.T) {
	const fix = "the kernel doesn't support BPF netfilter links. Boot Linux 6.4 or newer, or a distribution kernel that backports them, or install iptables-legacy"
	s := snapshot{
		config: &spec.FleetMesh{Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool},
		servers: []*v1.Server{
			{Id: "legacy", Name: "Legacy", Connection: v1.Connection_CONNECTION_CONNECTED},
			{Id: "bpf", Name: "BPF", Connection: v1.Connection_CONNECTION_CONNECTED},
			{Id: "neither", Name: "Neither", Connection: v1.Connection_CONNECTION_CONNECTED},
		},
		reports: map[string]*agentv1.MeshReport{
			"legacy":  {Running: true, PublicKey: bytes.Repeat([]byte{1}, 32), SupportsPathProbes: true, FirewallGuard: "iptables-legacy"},
			"bpf":     {Running: true, PublicKey: bytes.Repeat([]byte{2}, 32), SupportsPathProbes: true, FirewallGuard: "bpf-netfilter"},
			"neither": {Unavailable: fix},
		},
		paths: pathInventory{connected: map[string]bool{"legacy": true, "bpf": true, "neither": true}},
	}
	plan, notes, err := s.candidate(&v1.PlanServerMeshRequest{}, false)
	if err != nil || len(plan.GetMembers()) != 2 || plan.GetMembers()[0].GetServerId() != "bpf" || plan.GetMembers()[1].GetServerId() != "legacy" {
		t.Fatalf("expected a plan with the BPF and legacy servers: %v, %v", plan, err)
	}
	var skipped []revision.Note
	for _, note := range notes {
		if note.Reason == "mesh_skipped" {
			skipped = append(skipped, note)
		}
	}
	if len(skipped) != 1 || skipped[0].Ref.Scope != "neither" || !strings.Contains(skipped[0].Message, fix) {
		t.Fatalf("expected the guard fix for the excluded server: %v", notes)
	}
	for _, server := range s.servers {
		row := s.serverStatus(server, nil, nil, "", notes, netip.Prefix{}, netip.Prefix{}, "")
		if got, want := row.GetFirewallGuard(), s.reports[server.GetId()].GetFirewallGuard(); got != want {
			t.Fatalf("%s reports guard %q, want %q", server.GetName(), got, want)
		}
	}
	s.reports["bpf"].Running = false
	row := s.serverStatus(s.servers[1], nil, nil, "", notes, netip.Prefix{}, netip.Prefix{}, "")
	if row.GetFirewallGuard() != "" {
		t.Fatalf("an inactive server reported an active guard: %v", row)
	}
}

func TestMeshLinkBindsBothSubnetsToTheirServerAndEnvironment(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 3)
	a := &spec.FleetMeshMember{ServerId: "srv_a", Slot: 1, PublicKey: bytes.Repeat([]byte{1}, 32), OuterAddress: "192.0.2.1", Endpoint: "192.0.2.1:51820"}
	b := &spec.FleetMeshMember{ServerId: "srv_b", Slot: 2, PublicKey: bytes.Repeat([]byte{2}, 32), OuterAddress: "192.0.2.2"}
	s := snapshot{
		config:  &spec.FleetMesh{Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool, Members: []*spec.FleetMeshMember{a, b}},
		servers: []*v1.Server{{Id: a.ServerId}, {Id: b.ServerId}},
		networks: map[string][]*agentv1.MeshNetwork{
			"srv_a": {{Scope: env[0], Subnet: "10.112.0.0/26"}},
			"srv_b": {{Scope: env[1], Subnet: "10.112.16.0/26"}},
		},
	}
	links, _, err := s.editLink(&v1.PlanServerMeshRequest{LinkFrom: "10.112.0.0/26", LinkTo: "10.112.16.0/26"})
	if err != nil || len(links) != 1 {
		t.Fatalf("link refused: %v, %v", links, err)
	}
	s.config.Links = links
	if err := (fleetmesh.Type{}).Validate(s.config); err != nil {
		t.Fatal(err)
	}
	if l := s.peerLinks(b.ServerId, a.ServerId); len(l) != 1 || l[0].GetLocalScope() != env[1] {
		t.Fatalf("reverse policy: %v", l)
	}
	s.networks[b.ServerId][0].Scope = env[2]
	if sameAddress := s.peerLinks(a.ServerId, b.ServerId); len(sameAddress) != 0 {
		t.Fatalf("the link crossed into another environment: %v", sameAddress)
	}
}

func TestMeshNetworkClaimsSurviveControlRestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.CreateServer(ctx, store.Server{ID: "srv_a", Name: "a", CertSerial: "a"})
		}); err != nil {
			t.Fatal(err)
		}
		env := meshtest.Environments(t, db, 2)
		place(t, db, "srv_a", env[0])
		public := bytes.Repeat([]byte{1}, 32)
		s := snapshot{
			config: &spec.FleetMesh{
				Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool,
				Members: []*spec.FleetMeshMember{{ServerId: "srv_a", Slot: 1, PublicKey: public}},
			},
			servers: []*v1.Server{{Id: "srv_a"}},
			reports: map[string]*agentv1.MeshReport{"srv_a": {PublicKey: public, Networks: []*agentv1.MeshNetwork{
				{Scope: docker.Project(env[0]), Subnet: "10.112.0.0/26"},
				{Scope: docker.Project(env[1]), Subnet: "10.112.0.64/26"},
				{Scope: docker.Project(env[0]), Subnet: "10.112.16.0/26"},
			}}},
		}
		m := New(db, nil, nil, nil)
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			s.scopes, s.placed, err = tx.MeshScopes(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !s.scopes["srv_a"][env[0]] || docker.Project(env[0]) == env[0] {
			t.Fatal("the test needs a real, mixed-case environment ID and a live deployment")
		}
		if err := m.collectNetworks(ctx, &s, true); err != nil {
			t.Fatal(err)
		}
		s.reports = nil
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			s.stored, err = tx.MeshNetworks(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.collectNetworks(ctx, &s, false); err != nil {
			t.Fatal(err)
		}
		if rows := s.networks["srv_a"]; len(rows) != 1 || rows[0].GetSubnet() != "10.112.0.0/26" || rows[0].GetScope() != env[0] {
			t.Fatalf("stored networks: %v", rows)
		}
	})
}

func TestMeshCounterHeartbeatsDoNotRecomputeFiftyPeers(t *testing.T) {
	m := New(nil, nil, nil, nil)
	var fns []func(*agentv1.MeshReport)
	pub := bytes.Repeat([]byte{1}, 32)
	for i := range 50 {
		fn := m.Connect(t.Context(), strconv.Itoa(i), func(*agentv1.MeshDesired) error { return nil })
		fn(&agentv1.MeshReport{PublicKey: pub, Running: true})
		fns = append(fns, fn)
	}
	<-m.wake
	start := time.Now()
	for i := range 100 {
		for _, fn := range fns {
			fn(&agentv1.MeshReport{PublicKey: pub, Running: true, Peers: []*agentv1.MeshHandshake{{ReceivedBytes: uint64(i)}}})
			select {
			case <-m.wake:
				t.Fatal("a transfer sample invalidated the topology")
			default:
			}
		}
	}
	t.Logf("5000 observations from 50 agents in %s, no topology recalculations", time.Since(start))
	fns[0](&agentv1.MeshReport{PublicKey: pub, Running: false})
	select {
	case <-m.wake:
	default:
		t.Fatal("loss of readiness must wake the controller")
	}
}

// place records a live workload so scope checks exercise actual deployment rows.
func place(t *testing.T, db *store.DB, server, environment string) {
	t.Helper()
	ctx, now := t.Context(), time.Now()
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		change := id.New(id.Change)
		if err := tx.CreateChange(ctx, store.Change{ID: change, Summary: "Place mesh test workload", Actor: revision.SystemActor, State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		raw, err := resource.Encode(&spec.Service{})
		if err != nil {
			return err
		}
		workload, err := tx.AddRevision(ctx, store.NewRevision{Kind: "service", Scope: environment, Name: "mesh-test", ID: id.New(id.Service), Spec: raw, Change: change, At: now})
		if err != nil {
			return err
		}
		if err := tx.PlaceRevision(ctx, workload.ID, workload.Revision, []string{server}, now); err != nil {
			return err
		}
		return tx.SetDeploymentState(ctx, store.Deployment{ResourceID: workload.ID, Revision: workload.Revision, Server: server, State: store.DeploymentLive, UpdatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
}

// N6: the paths a server holds are those of the last policy it reported applied. A
// newer one on its way doesn't take them back, and just after the control plane
// starts, a report of the policy it would send counts before it's sent.
func TestAppliedPathsHoldWhileANewPolicyIsOnItsWay(t *testing.T) {
	m := New(nil, nil, nil, nil)
	report := m.Connect(t.Context(), "srv_a", func(*agentv1.MeshDesired) error { return nil })
	old := &agentv1.MeshDesired{Address: "10.111.255.1/32", Generation: 3, Ingress: []*agentv1.MeshIngress{{From: "10.111.255.1", To: "10.112.16.5", Port: 8080}}}
	next := proto.CloneOf(old)
	next.Generation = 4
	next.Ingress = append(next.Ingress, &agentv1.MeshIngress{From: "10.111.255.1", To: "10.112.16.6", Port: 8080})
	send := func(d *agentv1.MeshDesired) {
		m.mu.Lock()
		m.streams["srv_a"].replace(d)
		m.mu.Unlock()
	}
	paths := func() int {
		p, known := m.Applied("srv_a")
		if !known {
			return -1
		}
		return len(p)
	}

	if paths() != -1 {
		t.Fatal("before anything is sent or said, what the agent holds reads as known")
	}
	if m.Heard("srv_a") {
		t.Fatal("an agent that hasn't reported reads as heard from")
	}
	send(old)
	if paths() != 0 {
		t.Fatal("paths read as held before the agent said so")
	}
	report(&agentv1.MeshReport{Generation: 3, Applied: addresses.PolicyDigest(old)})
	if paths() != 1 {
		t.Fatalf("the reported policy holds %d paths", paths())
	}
	if !m.Heard("srv_a") {
		t.Fatal("an agent that reported doesn't read as heard from")
	}
	send(next)
	if paths() != 1 {
		t.Fatalf("with a new policy on its way, the held paths read %d", paths())
	}
	report(&agentv1.MeshReport{Generation: 3, Applied: addresses.PolicyDigest(old)})
	if paths() != 1 {
		t.Fatal("a report of the policy it still holds dropped its paths")
	}
	report(&agentv1.MeshReport{Generation: 4, Applied: addresses.PolicyDigest(next)})
	if paths() != 2 {
		t.Fatalf("the new policy, reported, holds %d paths", paths())
	}
	report(&agentv1.MeshReport{})
	if paths() != 0 {
		t.Fatal("an agent that holds no policy still holds its paths")
	}

	// The control plane starts again: nothing is sent yet, and the agent says what it
	// holds. It's taken once distribute finds that's what it would send.
	again := New(nil, nil, nil, nil)
	report = again.Connect(t.Context(), "srv_a", func(*agentv1.MeshDesired) error { return nil })
	report(&agentv1.MeshReport{Generation: 4, Applied: addresses.PolicyDigest(next)})
	if p, known := again.Applied("srv_a"); len(p) != 0 || known {
		t.Fatal("a policy this control plane doesn't know was taken as held")
	}
	again.mu.Lock()
	again.streams["srv_a"].adopt(old) // distribute would send another
	again.streams["srv_a"].adopt(next)
	again.mu.Unlock()
	if p, known := again.Applied("srv_a"); len(p) != 2 || !known {
		t.Fatal("after a start, the policy the agent holds and the control plane would send wasn't taken")
	}
}

func TestRemovedRelayClientCannotBeRestoredByStaleDistribution(t *testing.T) {
	path := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: addresses.PathRelay, RelayEndpoint: "192.0.2.1:51821"}
	members := []*spec.FleetMeshMember{
		{ServerId: "a", Slot: 1, TransitPublicKey: bytes.Repeat([]byte{1}, 32)},
		{ServerId: "b", Slot: 2, TransitPublicKey: bytes.Repeat([]byte{2}, 32)},
		{ServerId: "relay", Slot: 3, Endpoint: "192.0.2.1:51820"},
	}
	relayReport := &agentv1.MeshReport{SupportsMeshTransit: true, SupportsMeshRestrictedPeers: true}
	s := snapshot{
		config: &spec.FleetMesh{
			ReviewedPaths: true, Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool,
			RelayServer: "relay", Members: members, Paths: []*spec.FleetMeshPath{path},
		},
		servers: []*v1.Server{{Id: "a"}, {Id: "b"}, {Id: "relay"}},
		reports: map[string]*agentv1.MeshReport{"relay": relayReport},
		paths:   pathInventory{connected: map[string]bool{"relay": true}, approved: map[pathPair]*spec.FleetMeshPath{pairOf("a", "b"): path}},
	}
	_, pool, err := addresses.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
	if err != nil {
		t.Fatal(err)
	}
	old := &agentv1.MeshDesired{ListenPort: addresses.Port, Transit: s.transit(members[2], members[2], s.membersInFleet(), pool)}
	if len(old.GetTransit().GetPeers()) != 2 || len(old.GetTransit().GetForward()) != 2 {
		t.Fatalf("fixture has no live forwarding for the departing peer: %v", old.GetTransit())
	}
	st := &stream{last: old, heardAny: true, send: make(chan *agentv1.MeshDesired, 1)}
	m := &Manager{removed: map[string]bool{}, streams: map[string]*stream{"relay": st}, reports: map[string]*agentv1.MeshReport{"relay": relayReport}}
	start, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m.SetIngress(func(id string) []*agentv1.MeshIngress {
		if id == "relay" {
			close(start)
			<-resume
		}
		return nil
	})
	go func() {
		m.distribute(s)
		close(done)
	}()
	select {
	case <-start:
	case <-time.After(time.Second):
		t.Fatal("stale reconciliation did not enter ingress")
	}
	m.Removed("b")
	select {
	case clean := <-st.send:
		if len(clean.GetTransit().GetPeers()) != 1 || len(clean.GetTransit().GetForward()) != 1 || clean.GetTransit().GetPeers()[0].GetServerId() != "a" {
			t.Errorf("immediate withdrawal left transit for b: %v", clean)
		}
	case <-time.After(time.Second):
		t.Error("removal did not send the withdrawn policy")
	}
	close(resume)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stale reconciliation did not finish")
	}
	select {
	case got := <-st.send:
		t.Fatalf("stale reconciliation queued a policy after the removal: %v", got)
	default:
	}
}

func TestMeshConfirmationCheckpointIsInvisibleToOldNetworkReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		log := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(ctx, db, log); err != nil {
			t.Fatal(err)
		}
		keyA, keyB := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
		for _, server := range []string{"a", "b"} {
			if err := db.Update(ctx, func(tx *store.Tx) error {
				return tx.CreateServer(ctx, store.Server{ID: server, Name: server, CertSerial: server})
			}); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now()
		a, b := &spec.FleetMeshMember{ServerId: "a", Slot: 1, PublicKey: keyA}, &spec.FleetMeshMember{ServerId: "b", Slot: 2, PublicKey: keyB}
		path := &spec.FleetMeshPath{
			FirstServer: "a", SecondServer: "b", Kind: addresses.PathIPv4,
			FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820", SwitchedUnix: now.Add(-time.Minute).Unix(),
			Previous: &spec.FleetMeshPath{Kind: addresses.PathTailscale},
		}
		s := snapshot{
			config:  &spec.FleetMesh{Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool, Members: []*spec.FleetMeshMember{a, b}, Paths: []*spec.FleetMeshPath{path}},
			servers: []*v1.Server{{Id: "a"}, {Id: "b"}}, acked: map[string]uint64{"a": 12},
			paths:  pathInventory{echoes: map[string]map[string]echoHistory{"a": {}}},
			stored: map[string]string{},
		}
		s.paths.echoes["a"]["b"] = echoHistory{selection: s.echoSelection(path, a, b, nil), verified: now}
		m := New(db, nil, nil, log)
		if err := m.collectNetworks(ctx, &s, true); err != nil {
			t.Fatal(err)
		}
		var checkpoint map[string][][]byte
		if err := db.Update(ctx, func(tx *store.Tx) error {
			networks, err := tx.MeshNetworks(ctx)
			if err != nil {
				return err
			}
			var old agentv1.MeshReport
			if err := protojson.Unmarshal([]byte(networks["a"]), &old); err != nil {
				return err
			}
			if old.GetGeneration() != 12 {
				t.Fatalf("the old network reader lost its checkpoint: %v", &old)
			}
			raw, err := tx.GetSetting(ctx, pathConfirmationsSetting)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &checkpoint); err != nil {
				return err
			}
			// The old controller can still write a subsequent policy acknowledgement.
			return tx.RecordMeshNetworks(ctx, "a", `{"generation":"13"}`)
		}); err != nil {
			t.Fatal(err)
		}
		if len(checkpoint["a"]) != 1 || len(checkpoint["a"][0]) != 32 {
			t.Fatalf("full-size confirmation was not durably written: %v", checkpoint)
		}
	})
}

func TestReviewedRelayMoveRestoresGroupWhenOneClientFails(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		const old, candidate = "198.51.100.1:51821", "198.51.100.2:51821"
		config := &spec.FleetMesh{
			RelayServer: "relay", EndpointOverrides: map[string]string{"relay": "198.51.100.2:51820"},
			Paths: []*spec.FleetMeshPath{
				{FirstServer: "a", SecondServer: "b", Kind: addresses.PathRelay, RelayEndpoint: old},
				{FirstServer: "b", SecondServer: "c", Kind: addresses.PathRelay, RelayEndpoint: old},
			},
		}
		m, engine, reporters := reviewedPathFixture(t, backend, config)
		ctx := t.Context()
		passRelayProbes := func(_ string, ep *agentv1.MeshPathProbeEndpoint) string {
			if ep.GetKind() == addresses.PathRelay {
				return addresses.ProbePassed
			}
			return addresses.ProbeNoAnswer
		}
		reportReviewedPathTests(t, m, reporters, passRelayProbes)
		load := func() snapshot {
			t.Helper()
			s, err := m.load(ctx, m.fleet.List())
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		setRelayEchoes := func(s snapshot, failed string) {
			members := s.membersInFleet()
			m.mu.Lock()
			defer m.mu.Unlock()
			for _, ends := range [][2]string{{"a", "b"}, {"b", "a"}, {"b", "c"}, {"c", "b"}} {
				a, b := ends[0], ends[1]
				p := addresses.ReviewedPath(s.config, a, b)
				h := echoHistory{selection: s.echoSelection(p, members[a], members[b], members["relay"]), at: time.Now(), passed: true, passedAt: time.Now()}
				if a == failed || b == failed {
					h.misses, h.passed = pathMisses, false
				}
				if m.streams[a].echoes == nil {
					m.streams[a].echoes = make(map[string]echoHistory)
				}
				m.streams[a].echoes[b] = h
			}
		}
		forgetHealthyPair := func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.streams["b"].echoes, "c")
			delete(m.streams["c"].echoes, "b")
		}
		setRelayEchoes(load(), "")
		forgetHealthyPair()
		by := revision.By{Actor: "user:mesh-review", Via: revision.ViaPanel}
		request := &v1.PlanServerMeshRequest{PathSwitch: &v1.ServerMeshPathSwitch{
			FirstServerId: "a", SecondServerId: "b", Kind: addresses.PathRelay,
		}}
		if got := reviewedPairStatus(t, m, "a", "b"); got.GetPathSwitch() != nil || got.GetReason().GetCode() != "relay_move_wait" {
			t.Fatalf("status offered a move before the healthy pair had rollback evidence: %v", got)
		}
		if _, err := m.Plan(ctx, request, by); err == nil || !strings.Contains(err.Error(), "next path check") {
			t.Fatalf("plan accepted a group without evidence for one healthy pair: %v", err)
		}
		setRelayEchoes(load(), "")
		request.PathSwitch = reviewedPathChoice(t, m, "a", "b")
		plan, err := m.Plan(ctx, request, by)
		if request.PathSwitch.GetKind() != addresses.PathRelay || err != nil || !engine.TouchesAccess(plan) {
			t.Fatalf("the measured group move lacked a public passkey review: %v, %v, %v", request, plan, err)
		}
		forgetHealthyPair()
		if err := engine.ApplyBy(ctx, plan.Change, by); err == nil {
			t.Fatal("apply accepted a reviewed move after one healthy pair lost its rollback evidence")
		}
		// Refresh discovery before the final review, then record one missed
		// data-path echo from C on the installed relay address.
		time.Sleep(time.Until(time.Unix(time.Now().Unix()+1, 0)))
		publishReviewedPathTests(m, reporters, passRelayProbes)
		setRelayEchoes(load(), "")
		m.mu.Lock()
		installed := m.streams["c"].last
		report := proto.CloneOf(m.reports["c"])
		m.mu.Unlock()
		index := slices.IndexFunc(installed.GetPeers(), func(peer *agentv1.MeshPeer) bool { return peer.GetServerId() == "b" })
		if index < 0 {
			t.Fatalf("C did not receive the installed relay policy: %v", installed)
		}
		report.Generation, report.Applied = installed.GetGeneration(), addresses.PolicyDigest(installed)
		report.Peers = []*agentv1.MeshHandshake{{
			ServerId: "b", ProbeGeneration: installed.GetGeneration(),
			ProbeEndpoint: installed.GetPeers()[index].GetEndpoint(), ProbeRelayEndpoint: old,
		}}
		pass := proto.CloneOf(report)
		pass.Peers[0].ProbePassed = true
		missC := func() {
			t.Helper()
			reporters["c"](pass)
			reporters["c"](report)
			m.mu.Lock()
			h := m.streams["c"].echoes["b"]
			m.mu.Unlock()
			if h.passed || h.misses != 1 || !h.answering(time.Now()) {
				t.Fatalf("C should still be answering after one recent miss: %+v", h)
			}
		}
		missC()
		plan, err = m.Plan(ctx, request, by)
		if err != nil {
			t.Fatalf("plan refused an answering relay group after one client miss: %v", err)
		}
		missC()
		if err := engine.ApplyBy(ctx, plan.Change, by); err != nil {
			t.Fatalf("apply refused an answering relay group after one client miss: %v", err)
		}
		moved := load()
		for _, p := range moved.config.GetPaths() {
			if p.GetRelayEndpoint() != candidate || p.GetPrevious().GetRelayEndpoint() != old {
				t.Fatalf("the public plan lost the previous address or did not move every pair: %v", p)
			}
		}
		if got := reviewedPairStatus(t, m, "a", "b").GetSwitchState(); got != "reviewed" {
			t.Fatalf("status described the selection as %q before full-size confirmation", got)
		}
		if moved.pathConfirmed(pathSelection(moved.config.GetPaths()[0]), nil, nil, nil) {
			t.Fatal("losing the previous path was mistaken for full-size confirmation")
		}
		setRelayEchoes(moved, "a")
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if got := load().revision; got != moved.revision {
			t.Fatal("old-address probes from before apply restored the group")
		}
		if got := reviewedPairStatus(t, m, "a", "b"); got.GetReason().GetCode() != "relay_move_failed" {
			t.Fatalf("status hid the failed pair while waiting for post-apply probes: %v", got)
		}
		setRelayEchoes(moved, "")
		m.mu.Lock()
		for _, ends := range [][2]string{{"a", "b"}, {"b", "a"}} {
			h := m.streams[ends[0]].echoes[ends[1]]
			h.verified = h.at
			m.streams[ends[0]].echoes[ends[1]] = h
		}
		m.mu.Unlock()
		if got := reviewedPairStatus(t, m, "a", "b").GetSwitchState(); got != "confirmed" {
			t.Fatalf("status lost full-size confirmation: %q", got)
		}
		probeAt := moved.config.GetPaths()[0].GetSwitchedUnix() + 1
		reportOld := func(noAnswer string) {
			time.Sleep(time.Until(time.Unix(probeAt, 0)))
			reportReviewedPathTests(t, m, reporters, func(id string, ep *agentv1.MeshPathProbeEndpoint) string {
				if ep.GetKind() == addresses.PathRelay && (ep.GetAddress() != old || id != noAnswer) {
					return addresses.ProbePassed
				}
				return addresses.ProbeNoAnswer
			})
			probeAt = time.Now().Unix() + 1
		}
		reportOld("")
		// B–C continues answering while the new relay address drops A's data.
		setRelayEchoes(moved, "a")
		m.mu.Lock()
		h := m.streams["b"].echoes["a"]
		h.misses, h.passed = 0, true
		m.streams["b"].echoes["a"] = h
		m.mu.Unlock()
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if got := load().revision; got != moved.revision {
			t.Fatal("one client's misses restored the whole group despite a passing peer")
		}
		if got := reviewedPairStatus(t, m, "a", "b"); got.GetReason().GetCode() != "relay_move_failed" {
			t.Fatalf("status hid the misses while holding the group: %v", got)
		}
		reportOld("c")
		setRelayEchoes(moved, "a")
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if got := load().revision; got != moved.revision {
			t.Fatal("a healthy pair was restored without a fresh pass to the old address")
		}
		reportOld("")
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		restored := load()
		if restored.revision != moved.revision+1 || m.pathTrial != nil {
			t.Fatalf("the controller did not restore both pairs in one revision without a live trial: %d -> %d", moved.revision, restored.revision)
		}
		for _, p := range restored.config.GetPaths() {
			if p.GetRelayEndpoint() != old || p.GetRejected().GetRelayEndpoint() != candidate ||
				restored.retainedIngress(p, restored.membersInFleet()["relay"]) != nil {
				t.Fatalf("group restore did not put all clients back and withdraw the failed ingress: %v", p)
			}
		}
		if got := reviewedPairStatus(t, m, "a", "b").GetSwitchState(); got != "restored" {
			t.Fatalf("status described the restoration as %q", got)
		}
	})
}

func TestFailedWildcardPairOffersReviewedRelayFallback(t *testing.T) {
	const left, right = "203.0.113.11:51820", "203.0.113.12:51820"
	config := &spec.FleetMesh{RelayServer: "relay", Paths: []*spec.FleetMeshPath{
		{FirstServer: "a", SecondServer: "b", Kind: addresses.PathIPv4, FirstEndpoint: left, SecondEndpoint: right},
		{FirstServer: "a", SecondServer: "c", Kind: addresses.PathIPv4, FirstEndpoint: left},
	}}
	m, engine, reporters := reviewedPathFixture(t, store.SQLite, config)
	reportReviewedPathTests(t, m, reporters, func(_ string, ep *agentv1.MeshPathProbeEndpoint) string {
		if ep.GetKind() == addresses.PathRelay {
			return addresses.ProbePassed
		}
		return addresses.ProbeNoAnswer
	})
	ctx := t.Context()
	s, err := m.load(ctx, m.fleet.List())
	if err != nil {
		t.Fatal(err)
	}
	pair := pairOf("a", "b")
	members := s.membersInFleet()
	live := s.paths.approved[pair]
	if got := s.trialProblem(live, &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: addresses.PathRelay}, members["relay"]); got != trialSharedIngress {
		t.Fatalf("fixture did not contain an unrelated wildcard: %s", got)
	}
	choice := reviewedPathChoice(t, m, "a", "b")
	by := revision.By{Actor: "user:mesh-review", Via: revision.ViaPanel}
	plan, err := m.Plan(ctx, &v1.PlanServerMeshRequest{PathSwitch: choice}, by)
	if choice.GetKind() != addresses.PathRelay || err != nil || !engine.TouchesAccess(plan) {
		t.Fatalf("status and the public plan disagreed on the relay-only fallback: %v, %v", choice, err)
	}
	if err := engine.ApplyBy(ctx, plan.Change, by); err != nil {
		t.Fatal(err)
	}
	after, err := m.load(ctx, m.fleet.List())
	if err != nil || after.paths.approved[pair].GetKind() != addresses.PathRelay ||
		!proto.Equal(after.paths.approved[pairOf("a", "c")], s.paths.approved[pairOf("a", "c")]) {
		t.Fatalf("review did not select only the offered peer pair: %v, %v", after.config, err)
	}
}

func reviewedPathFixture(t *testing.T, backend store.Backend, config *spec.FleetMesh) (*Manager, *revision.Engine, map[string]func(*agentv1.MeshReport)) {
	t.Helper()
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
	config.Overlay, config.ContainerPool, config.ReviewedPaths = addresses.DefaultOverlay, addresses.DefaultPool, true
	addressesByServer := []string{"203.0.113.11", "203.0.113.12", "203.0.113.13", "198.51.100.1"}
	reporters := make(map[string]func(*agentv1.MeshReport))
	for i, id := range []string{"a", "b", "c", "relay"} {
		server := store.Server{ID: id, Name: id, CertSerial: id}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, server) }); err != nil {
			t.Fatal(err)
		}
		hub.Joined(server)
		detach, err := hub.Attach(ctx, server, &v1.ServerInventory{Addresses: []string{addressesByServer[i]}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
		member := &spec.FleetMeshMember{
			ServerId: id, Slot: uint32(i + 1), PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32),
			TransitPublicKey: bytes.Repeat([]byte{byte(i + 11)}, 32),
		}
		if id == "relay" {
			member.Endpoint, member.OuterAddress = "198.51.100.1:51820", "198.51.100.1"
			for _, endpoint := range []string{"198.51.100.1:51821", "198.51.100.2:51821"} {
				config.Candidates = append(config.Candidates, &spec.FleetMeshCandidate{Kind: addresses.PathRelay, ServerId: id, Endpoint: endpoint})
			}
		}
		config.Members = append(config.Members, member)
		reporters[id] = m.Connect(ctx, id, func(*agentv1.MeshDesired) error { return nil })
		reporters[id](&agentv1.MeshReport{
			PublicKey: member.GetPublicKey(), TransitPublicKey: member.GetTransitPublicKey(), Running: true,
			SupportsPathProbes: true, SupportsPathHandoff: true, SupportsPaddedPathProbes: true,
			SupportsMeshTransit: true, SupportsMeshRestrictedPeers: true,
		})
	}
	s, err := m.load(ctx, m.fleet.List())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := engine.Propose(ctx, revision.Proposal{
		Actor: revision.SystemActor, Summary: "Install the starting mesh",
		Edits: []revision.Edit{{Ref: s.ref, Spec: config}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Apply(ctx, plan.Change); err != nil {
		t.Fatal(err)
	}
	engine.SetMeshPathCheck(m.CheckPaths)
	return m, engine, reporters
}

func reportReviewedPathTests(t *testing.T, m *Manager, reporters map[string]func(*agentv1.MeshReport), outcome func(string, *agentv1.MeshPathProbeEndpoint) string) {
	t.Helper()
	if err := m.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	publishReviewedPathTests(m, reporters, outcome)
}

func publishReviewedPathTests(m *Manager, reporters map[string]func(*agentv1.MeshReport), outcome func(string, *agentv1.MeshPathProbeEndpoint) string) {
	for id, report := range reporters {
		r := proto.CloneOf(m.reports[id])
		r.PathResults = nil
		for _, grant := range m.streams[id].probes.GetPeers() {
			for _, ep := range grant.GetEndpoints() {
				r.PathResults = append(r.PathResults, &agentv1.MeshPathProbeResult{
					ServerId: grant.GetServerId(), Endpoint: ep,
					GrantId: grant.GetGrantId(), CheckedUnix: time.Now().Unix(), Outcome: outcome(id, ep), RttMicros: 2500,
				})
			}
		}
		report(r)
	}
}

func reviewedPathChoice(t *testing.T, m *Manager, first, second string) *v1.ServerMeshPathSwitch {
	t.Helper()
	peer := reviewedPairStatus(t, m, first, second)
	if peer.GetPathSwitch() == nil {
		t.Fatalf("pair status had no reviewed path choice: %v", peer)
	}
	return peer.GetPathSwitch()
}

func reviewedPairStatus(t *testing.T, m *Manager, first, second string) *v1.ServerMeshPeer {
	t.Helper()
	status, err := m.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range status.GetServers() {
		if s.GetServerId() != first {
			continue
		}
		for _, p := range s.GetPeers() {
			if p.GetServerId() == second {
				return p
			}
		}
	}
	t.Fatalf("status had no pair %s to %s", first, second)
	return nil
}
