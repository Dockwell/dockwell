// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/identity"
	paths "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/testport"
)

// Requests understood by TestMeshPathNamespaceHelper in the agent mesh binary.
type relayNamespaceRequest struct {
	Self, Inspect string
	RelayAgent    bool
	InspectPeers  bool
}

func TestMeshReviewedRelayGroupRestoresOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("private network namespaces need DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	exe := os.Getenv("DOCKWELL_TEST_MESH_HELPER")
	if exe == "" {
		t.Fatal("set DOCKWELL_TEST_MESH_HELPER to the agent mesh test binary")
	}
	t.Run("restore", func(t *testing.T) { testReviewedRelayGroup(t, exe, true) })
	t.Run("expire_disconnected", func(t *testing.T) { testReviewedRelayGroup(t, exe, false) })
}

func testReviewedRelayGroup(t *testing.T, exe string, failLeg bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	const oldIP, newIP = "198.51.100.1", "198.51.100.2"
	const relay = "relay"
	old := net.JoinHostPort(oldIP, "51821")
	candidate := net.JoinHostPort(newIP, "51821")
	ids := []string{relay, "a", "b", "c"}
	type node struct {
		server    store.Server
		ns, dir   string
		send      *json.Encoder
		receive   *json.Decoder
		policies  chan *agentv1.MeshDesired
		publish   func(*agentv1.MeshReport)
		report    *agentv1.MeshReport
		delivered *agentv1.MeshDesired
		discovery map[string]*agentv1.MeshPathProbeResult
	}
	nodes := make(map[string]*node, len(ids))
	command := func(ns, input string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		if ns != "" {
			cmd = exec.CommandContext(ctx, "ip", append([]string{"netns", "exec", ns}, args...)...)
		}
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", cmd, err, out)
		}
		return out
	}
	ip := func(args ...string) { command("", "", append([]string{"ip"}, args...)...) }
	nft := func(ns, script string) {
		t.Helper()
		command(ns, script, "nft", "-c", "-f", "-")
		command(ns, script, "nft", "-f", "-")
	}
	namespaceHelper := func(ns string, input relayNamespaceRequest) *exec.Cmd {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, exe, "-test.run=^TestMeshPathNamespaceHelper$")
		cmd.Env = append(os.Environ(), "DOCKWELL_PATH_NAMESPACE="+string(raw), "GORACE=atexit_sleep_ms=0")
		return cmd
	}
	for i, id := range ids {
		n := &node{
			server: store.Server{ID: id, Name: id, CertSerial: id}, ns: fmt.Sprintf("dockwell-relay-%s-%d", id, os.Getpid()),
			dir: t.TempDir(), discovery: make(map[string]*agentv1.MeshPathProbeResult),
		}
		nodes[id] = n
		ip("netns", "add", n.ns)
		t.Cleanup(func() {
			if out, err := exec.Command("ip", "netns", "delete", n.ns).CombinedOutput(); err != nil {
				t.Errorf("remove namespace %s: %v: %s", n.ns, err, out)
			}
		})
		ip("-n", n.ns, "link", "set", "lo", "up")
		command(n.ns, "", "sysctl", "-qw", "net.ipv4.ip_forward=1")
		if id == relay {
			ip("-n", n.ns, "link", "add", "wan0", "type", "bridge")
			for _, address := range []string{oldIP, newIP} {
				ip("-n", n.ns, "addr", "add", address+"/24", "dev", "wan0")
			}
		} else {
			hub := nodes[relay].ns
			port := "edge-" + id
			ip("link", "add", port, "netns", hub, "type", "veth", "peer", "name", "wan0", "netns", n.ns)
			ip("-n", hub, "link", "set", port, "master", "wan0")
			ip("-n", hub, "link", "set", port, "up")
			ip("-n", n.ns, "addr", "add", fmt.Sprintf("198.51.100.%d/24", 10+i), "dev", "wan0")
		}
		ip("-n", n.ns, "link", "set", "wan0", "up")

		cmd := namespaceHelper(n.ns, relayNamespaceRequest{RelayAgent: true, Self: n.dir})
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = in.Close()
			_ = cmd.Wait()
		})
		n.send, n.receive = json.NewEncoder(in), json.NewDecoder(out)
	}
	// Block direct discovery to the relay's underlay addresses. Decapsulated
	// client packets also use UDP 51820 and must cross prerouting to be relayed.
	nft(nodes[relay].ns, fmt.Sprintf(`table inet relay_fixture {
		chain direct { type filter hook prerouting priority -150; policy accept; ip daddr { %s, %s } udp dport 51820 drop; }
		chain old_data { type filter hook prerouting priority -150; policy accept; }
		chain failed_client { type filter hook prerouting priority -150; policy accept; }
	}`, oldIP, newIP))

	sample := func(id string, desired *agentv1.MeshDesired) {
		t.Helper()
		n := nodes[id]
		if err := n.send.Encode(desired); err != nil {
			t.Fatalf("send policy to %s: %v", id, err)
		}
		n.report = nil
		if err := n.receive.Decode(&n.report); err != nil {
			buf, _ := io.ReadAll(n.receive.Buffered())
			t.Fatalf("read agent report from %s: %v: %s", id, err, buf)
		}
		if n.report == nil || n.report.GetUnavailable() != "" {
			t.Fatalf("agent %s could not report: %v", id, n.report)
		}
		// Reports contain only the new discovery results since the last sample.
		for _, row := range n.report.GetPathResults() {
			if row.GetServerId() == relay && row.GetEndpoint().GetKind() == paths.PathRelay && row.GetPayloadSize() == 0 {
				n.discovery[row.GetEndpoint().GetAddress()] = row
			}
		}
	}
	for _, id := range ids {
		sample(id, &agentv1.MeshDesired{Probe: true})
	}

	log := slog.New(slog.DiscardHandler)
	dir := t.TempDir()
	key, err := seal.LoadOrCreate(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	dbFile := filepath.Join(dir, "state.db")
	db, err := store.Open(ctx, dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := revision.Setup(ctx, db, log); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		for _, id := range ids {
			if err := tx.CreateServer(ctx, nodes[id].server); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var owner *browser
	var changes dockwellv1connect.ChangeServiceClient
	var servers dockwellv1connect.ServerServiceClient
	startControl := func() func() {
		t.Helper()
		f, local := startReviewedRelayControl(ctx, t, db, key)
		hub := f.config.Fleet
		for _, id := range ids {
			n := nodes[id]
			inventory := &v1.ServerInventory{}
			if id == relay {
				inventory.Addresses = []string{oldIP}
			}
			detach, err := hub.Attach(local, n.server, inventory, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(detach)
			policies := make(chan *agentv1.MeshDesired, 1)
			n.policies, n.delivered = policies, nil
			n.publish = f.server.mesh.Connect(local, id, func(d *agentv1.MeshDesired) error {
				select {
				case <-policies:
				default:
				}
				policies <- d
				return nil
			})
			n.publish(n.report)
		}
		if owner == nil {
			owner = signedIn(t, f)
		} else {
			previous := owner
			_, port, _ := net.SplitHostPort(f.api)
			owner = newBrowser(t, "http://localhost:"+port, f.api, nil)
			owner.auth = previous.auth
			owner.signIn(t)
		}
		changes = changeClient(owner, owner.origin)
		servers = dockwellv1connect.NewServerServiceClient(owner, owner.origin)
		return func() {
			if err := f.stop(); err != nil {
				t.Fatalf("stop control server: %v", err)
			}
		}
	}
	stop := startControl()
	defer stop()

	apply := func(req *v1.PlanServerMeshRequest) {
		t.Helper()
		res, err := changes.PlanServerMesh(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		change := res.Msg.GetChange()
		if !change.GetPlan().GetMeshNeedsPasskey() {
			t.Fatalf("public plan lacked a private network access review: %v", change)
		}
		if done := applyWithPasskey(t, changes, change); done.GetState() != v1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("public apply ended %v: %v", done.GetState(), done.GetError())
		}
	}
	load := func() (*spec.FleetMesh, uint64) {
		t.Helper()
		var config spec.FleetMesh
		var generation uint64
		if err := db.View(ctx, func(tx *store.Tx) error {
			org, err := tx.Organization(ctx)
			if err != nil {
				return err
			}
			row, err := tx.GetResource(ctx, string(fleetmesh.Kind), org.ID, fleetmesh.Name)
			if err != nil {
				return err
			}
			generation = uint64(row.Revision)
			return proto.Unmarshal(row.Spec, &config)
		}); err != nil {
			t.Fatal(err)
		}
		return &config, generation
	}
	wait := func(phase string, deadline time.Time, ready func() bool) {
		t.Helper()
		for ctx.Err() == nil && time.Now().Before(deadline) {
			for _, id := range ids {
				n := nodes[id]
				var desired *agentv1.MeshDesired
				select {
				case desired = <-n.policies:
					n.delivered = desired
				default:
				}
				sample(id, desired)
				n.publish(n.report)
			}
			if ready() {
				return
			}
			time.Sleep(600 * time.Millisecond)
		}
		for _, id := range ids {
			n := nodes[id]
			t.Logf("%s generation %d, primary peers %v", id, n.report.GetGeneration(), n.report.GetPeers())
			if id != relay {
				if len(n.discovery) == 0 {
					t.Logf("%s reported no relay discovery results", id)
				}
				for _, endpoint := range slices.Sorted(maps.Keys(n.discovery)) {
					row := n.discovery[endpoint]
					t.Logf("%s discovery to %s: %s (observed source %q, RTT %d µs)", id, endpoint, row.GetOutcome(), row.GetObservedSource(), row.GetRttMicros())
				}
			}
		}
		t.Logf("relay delivered transit policy: %v", nodes[relay].delivered.GetTransit())
		out, err := namespaceHelper(nodes[relay].ns, relayNamespaceRequest{Inspect: paths.TransitInterface, InspectPeers: true}).CombinedOutput()
		t.Logf("relay kernel transit state (error %v):\n%s", err, out)
		status, err := servers.GetServerMesh(ctx, connect.NewRequest(&v1.GetServerMeshRequest{}))
		t.Fatalf("%s did not converge before its deadline: %v, %v", phase, status, err)
	}
	pairPassed := func(from, to, endpoint string) bool {
		return slices.ContainsFunc(nodes[from].report.GetPeers(), func(row *agentv1.MeshHandshake) bool {
			return row.GetServerId() == to && row.GetProbePassed() && row.GetProbeRelayEndpoint() == endpoint
		})
	}
	clients := ids[1:]
	groupPassed := func(endpoint string) bool {
		for _, from := range clients {
			for _, to := range clients {
				if from != to && !pairPassed(from, to, endpoint) {
					return false
				}
			}
		}
		return true
	}
	checkpoint := func(id string) *agentv1.MeshDesired {
		t.Helper()
		// The agent writes this checkpoint before changing the kernel.
		raw, err := os.ReadFile(filepath.Join(nodes[id].dir, "desired.pb"))
		if err != nil {
			t.Fatal(err)
		}
		var desired agentv1.MeshDesired
		if err := proto.Unmarshal(raw, &desired); err != nil {
			t.Fatal(err)
		}
		return &desired
	}
	checkKernels := func(endpoint string, priorIP string, generation uint64, deadline int64) {
		t.Helper()
		for _, id := range clients {
			n := nodes[id]
			d := checkpoint(id)
			out, err := namespaceHelper(n.ns, relayNamespaceRequest{Inspect: paths.TransitInterface}).CombinedOutput()
			var endpoints []string
			if err != nil {
				t.Fatalf("inspect transit in %s: %v: %s", n.ns, err, out)
			}
			if err := json.NewDecoder(bytes.NewReader(out)).Decode(&endpoints); err != nil {
				t.Fatalf("decode transit endpoints in %s: %v: %s", n.ns, err, out)
			}
			if d.GetGeneration() != generation || d.GetPathLease().GetExpiresUnix() != deadline ||
				deadline != 0 && n.delivered.GetPathLease().GetExpiresUnix() != deadline ||
				!slices.Equal(endpoints, []string{endpoint}) {
				t.Fatalf("%s did not hold generation %d, relay %s and overlap deadline %d: %v", id, generation, endpoint, deadline, d)
			}
			rules := command(n.ns, "", "nft", "-nn", "list", "chain", "inet", "dockwell_mesh", "input")
			currentIP, _, err := net.SplitHostPort(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			admitted := func(ip string) bool {
				return strings.Contains(string(rules), "ip saddr "+ip+" udp dport 51821")
			}
			if !admitted(currentIP) || admitted(priorIP) != (deadline != 0) {
				t.Fatalf("%s relay ingress did not match overlap deadline %d: %s", id, deadline, rules)
			}
		}
	}

	apply(&v1.PlanServerMeshRequest{RelayServerId: relay})
	wait("initial relay", time.Now().Add(45*time.Second), func() bool { return groupPassed(old) })
	apply(&v1.PlanServerMeshRequest{ServerId: relay, EndpointOverride: net.JoinHostPort(newIP, "51820")})
	var choice *v1.ServerMeshPathSwitch
	wait("measured relay move", time.Now().Add(45*time.Second), func() bool {
		status, err := servers.GetServerMesh(ctx, connect.NewRequest(&v1.GetServerMeshRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, server := range status.Msg.GetServers() {
			if server.GetServerId() == "a" {
				for _, peer := range server.GetPeers() {
					if peer.GetServerId() == "b" {
						choice = peer.GetPathSwitch()
					}
				}
			}
		}
		return choice.GetKind() == paths.PathRelay
	})
	apply(&v1.PlanServerMeshRequest{PathSwitch: choice})
	moved, generation := load()
	if len(moved.GetPaths()) != 3 {
		t.Fatalf("expected three pairs sharing the relay: %v", moved)
	}
	deadline := time.Unix(moved.GetPaths()[0].GetSwitchedUnix(), 0).Add(90 * time.Second)
	for _, p := range moved.GetPaths() {
		if p.GetRelayEndpoint() != candidate || p.GetPrevious().GetRelayEndpoint() != old || p.GetSwitchedUnix() != deadline.Add(-90*time.Second).Unix() {
			t.Fatalf("the move did not persist the same overlap for every pair: %v", p)
		}
	}
	// Prevent WireGuard from roaming back via the prior address while
	// leaving discovery on that address open for the rollback evidence.
	nft(nodes[relay].ns, fmt.Sprintf("add rule inet relay_fixture old_data ip daddr %s udp dport 51821 @th,64,32 != 0x44575032 drop\n", oldIP))
	wait("moved group", deadline, func() bool { return groupPassed(candidate) })
	checkKernels(candidate, oldIP, generation, deadline.Unix())

	stop()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopenedDB, err := store.OpenExisting(ctx, dbFile)
	if err != nil {
		t.Fatal(err)
	}
	db = reopenedDB
	persisted, reopened := load()
	if reopened != generation || !proto.Equal(persisted, moved) {
		t.Fatalf("control restart changed the persisted group: %v", persisted)
	}
	stop = startControl()
	defer stop()
	wait("restarted control", deadline, func() bool {
		for _, id := range clients {
			if nodes[id].delivered.GetGeneration() != generation {
				return false
			}
		}
		return groupPassed(candidate)
	})
	checkKernels(candidate, oldIP, generation, deadline.Unix())

	if !failLeg {
		stop()
		// Leave the agents running and read only their local state. Their
		// maintenance loops must expire the installed overlap on their own.
		expired := false
		for until := deadline.Add(20 * time.Second); time.Now().Before(until); {
			if time.Now().After(deadline) && !slices.ContainsFunc(clients, func(id string) bool {
				return checkpoint(id).GetPathLease() != nil
			}) {
				expired = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !expired {
			t.Fatal("the disconnected agents kept the reviewed overlap beyond the maintenance tick")
		}
		for _, id := range clients {
			sample(id, nil)
		}
		if !groupPassed(candidate) {
			t.Fatal("the selected relay stopped passing when local maintenance withdrew prior ingress")
		}
		checkKernels(candidate, oldIP, generation, 0)
		after, current := load()
		if current != generation || !proto.Equal(after, moved) {
			t.Fatalf("local lease expiry changed the controller's stored selection: %v", after)
		}
		return
	}

	// A can still discover both addresses but can no longer send WireGuard
	// data to the candidate. B and C keep their working path.
	nft(nodes[relay].ns, fmt.Sprintf("add rule inet relay_fixture failed_client ip saddr 198.51.100.11 ip daddr %s udp dport 51821 @th,64,32 != 0x44575032 drop\n", newIP))
	var restoredGeneration uint64
	sawFailedPair := false
	wait("group restore", deadline, func() bool {
		sawFailedPair = sawFailedPair ||
			!pairPassed("a", "b", candidate) && !pairPassed("b", "a", candidate) &&
				pairPassed("b", "c", candidate) && pairPassed("c", "b", candidate)
		config, current := load()
		if current == generation {
			return false
		}
		if current != generation+1 || len(config.GetPaths()) != len(moved.GetPaths()) {
			t.Fatalf("the group was not restored in a single revision: %v", config)
		}
		for _, p := range config.GetPaths() {
			if p.GetRelayEndpoint() != old || p.GetSwitchReason() != paths.PathRestored || p.GetRejected().GetRelayEndpoint() != candidate ||
				p.GetRetryAfterUnix() <= deadline.Unix() || p.GetRetryAfterUnix() != config.GetPaths()[0].GetRetryAfterUnix() {
				t.Fatalf("the restored pair lost its selection or shared retry deadline: %v", p)
			}
		}
		restoredGeneration = current
		return true
	})
	if !sawFailedPair {
		t.Fatal("the agents never reported the failed pair alongside the healthy pair on the candidate")
	}
	nft(nodes[relay].ns, "flush chain inet relay_fixture old_data\n")
	wait("restored kernels", time.Now().Add(20*time.Second), func() bool { return groupPassed(old) })
	checkKernels(old, newIP, restoredGeneration, 0)
}

func startReviewedRelayControl(ctx context.Context, t *testing.T, db *store.DB, key *seal.Key) (*fullServer, context.Context) {
	t.Helper()
	local, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	log := slog.New(slog.DiscardHandler)
	ident, err := identity.Bootstrap(local, db, key, log)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := fleet.New(local, db, log)
	if err != nil {
		t.Fatal(err)
	}
	asks := &heldAsks{}
	people, err := auth.New(auth.Config{DB: db, Key: key, Logger: log, AskWait: askWait, AfterFunc: asks.after})
	if err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(fleetmesh.Type{})
	agents := agentapi.NewAgents(kinds, log)
	engine := revision.New(db, kinds, agents, nil, log)
	config := Config{
		Store: db, Fleet: hub, Changes: engine, Auth: people, Agents: agents, Identity: ident, Logger: log, Panel: testPanel, Build: testBuild,
	}
	srv, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	ln := testport.Listen(t, "127.0.0.1")
	done := make(chan error, 1)
	go func() { done <- srv.Serve(local, ln) }()
	meshDone := make(chan struct{})
	go func() {
		defer close(meshDone)
		srv.mesh.Run(local)
	}()
	stop := sync.OnceValue(func() error {
		cancel()
		<-meshDone
		engine.Wait()
		return <-done
	})
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Errorf("stop control server: %v", err)
		}
	})
	return &fullServer{auth: people, api: ln.Addr().String(), config: config, server: srv, stop: stop}, local
}
