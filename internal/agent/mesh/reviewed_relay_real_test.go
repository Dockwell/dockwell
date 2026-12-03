// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleet"
	controlmesh "github.com/dockwell/dockwell/internal/control/mesh"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	paths "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func runReviewedRelayAgent(t *testing.T, m *Manager, dir string) {
	t.Helper()
	engine := dockertest.New(t)
	engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
	engine.AddNetwork(docker.Network{Name: "test", Driver: "bridge"})
	m.Dir, m.Docker = dir, engine.Client()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	meshTrialCommand(ctx, t, "", "iptables", "-N", "DOCKER-USER")
	go m.Maintain(ctx)
	configs := make(chan *agentv1.MeshPathProbeConfig, 1)
	go m.RunPathProbes(ctx, configs)
	var last *agentv1.MeshPathProbeConfig
	input, output := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var desired *agentv1.MeshDesired
		if err := input.Decode(&desired); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatal(err)
		}
		if desired != nil {
			if probes := desired.GetPathProbes(); !proto.Equal(last, probes) {
				select {
				case <-configs:
				default:
				}
				configs <- probes
				last = probes
			}
			if err := m.Apply(ctx, desired); err != nil {
				t.Fatal(err)
			}
		}
		if err := output.Encode(m.Report(ctx)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMeshReviewedRelayGroupRestoresOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("private network namespaces need DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	const oldIP, newIP = "198.51.100.1", "198.51.100.2"
	const relay = "relay"
	old := net.JoinHostPort(oldIP, "51821")
	candidate := net.JoinHostPort(newIP, "51821")
	ids := []string{relay, "a", "b", "c"}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	type node struct {
		server    store.Server
		ns, dir   string
		send      *json.Encoder
		receive   *json.Decoder
		policies  chan *agentv1.MeshDesired
		publish   func(*agentv1.MeshReport)
		report    *agentv1.MeshReport
		delivered *agentv1.MeshDesired
	}
	nodes := make(map[string]*node, len(ids))
	ip := func(args ...string) { meshTrialCommand(ctx, t, "", append([]string{"ip"}, args...)...) }
	for i, id := range ids {
		n := &node{server: store.Server{ID: id, Name: id, CertSerial: id}, ns: fmt.Sprintf("dockwell-relay-%s-%d", id, os.Getpid()), dir: t.TempDir()}
		nodes[id] = n
		ip("netns", "add", n.ns)
		t.Cleanup(func() {
			if out, err := exec.Command("ip", "netns", "delete", n.ns).CombinedOutput(); err != nil {
				t.Errorf("remove namespace %s: %v: %s", n.ns, err, out)
			}
		})
		ip("-n", n.ns, "link", "set", "lo", "up")
		meshTrialCommand(ctx, t, n.ns, "sysctl", "-qw", "net.ipv4.ip_forward=1")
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

		cmd := pathNamespaceHelper(ctx, t, n.ns, exe, pathNamespaceCase{RelayAgent: true, Self: n.dir})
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
	// The only working routes between clients use the transit listener.
	pathNamespaceNFT(ctx, t, nodes[relay].ns, `table inet relay_fixture {
		chain direct { type filter hook prerouting priority -150; policy accept; udp dport 51820 drop; }
		chain old_data { type filter hook prerouting priority -150; policy accept; }
		chain failed_client { type filter hook prerouting priority -150; policy accept; }
	}`)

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
	}
	for _, id := range ids {
		sample(id, &agentv1.MeshDesired{Probe: true})
	}

	log := slog.New(slog.DiscardHandler)
	dbFile := filepath.Join(t.TempDir(), "state.db")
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
	var control *controlmesh.Manager
	var engine *revision.Engine
	startControl := func() func() {
		t.Helper()
		local, stop := context.WithCancel(ctx)
		t.Cleanup(stop)
		hub, err := fleet.New(local, db, log)
		if err != nil {
			t.Fatal(err)
		}
		engine = revision.New(db, resource.NewRegistry(fleetmesh.Type{}), nil, nil, log)
		control = controlmesh.New(db, engine, hub, log)
		engine.SetMeshPathCheck(control.CheckPaths)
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
			n.publish = control.Connect(local, id, func(d *agentv1.MeshDesired) error {
				select {
				case <-policies:
				default:
				}
				policies <- d
				return nil
			})
			n.publish(n.report)
		}
		done := make(chan struct{})
		go func(manager *controlmesh.Manager) {
			defer close(done)
			manager.Run(local)
		}(control)
		return func() {
			stop()
			<-done
		}
	}
	stop := startControl()
	defer stop()

	by := revision.By{Actor: "user:mesh-review", Via: revision.ViaPanel}
	apply := func(req *v1.PlanServerMeshRequest) {
		t.Helper()
		plan, err := control.Plan(ctx, req, by)
		if err != nil || !engine.TouchesAccess(plan) {
			t.Fatalf("plan lacked a private network access review: %v, %v", plan, err)
		}
		if err := engine.ApplyBy(ctx, plan.Change, by); err != nil {
			t.Fatal(err)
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
			t.Logf("%s generation %d, peers %v", id, nodes[id].report.GetGeneration(), nodes[id].report.GetPeers())
		}
		status, err := control.Status(ctx)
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
			if d.GetGeneration() != generation || d.GetPathLease().GetExpiresUnix() != deadline ||
				n.delivered.GetPathLease().GetExpiresUnix() != deadline ||
				!slices.Equal(trialEndpoints(ctx, t, n.ns, exe, paths.TransitInterface), []string{endpoint}) {
				t.Fatalf("%s did not hold generation %d, relay %s and overlap deadline %d: %v", id, generation, endpoint, deadline, d)
			}
			rules := meshTrialCommand(ctx, t, n.ns, "nft", "-nn", "list", "chain", "inet", "dockwell_mesh", "input")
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
		status, err := control.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, server := range status.GetServers() {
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
	pathNamespaceNFT(ctx, t, nodes[relay].ns, fmt.Sprintf("add rule inet relay_fixture old_data ip daddr %s udp dport 51821 @th,64,32 != 0x%x drop\n", oldIP, pathMagic))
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

	// A can still discover both addresses but can no longer send WireGuard
	// data to the candidate. B and C keep their working path.
	pathNamespaceNFT(ctx, t, nodes[relay].ns, fmt.Sprintf("add rule inet relay_fixture failed_client ip saddr 198.51.100.11 ip daddr %s udp dport 51821 @th,64,32 != 0x%x drop\n", newIP, pathMagic))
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
	pathNamespaceNFT(ctx, t, nodes[relay].ns, "flush chain inet relay_fixture old_data\n")
	wait("restored kernels", time.Now().Add(20*time.Second), func() bool { return groupPassed(old) })
	checkKernels(old, newIP, restoredGeneration, 0)
}
