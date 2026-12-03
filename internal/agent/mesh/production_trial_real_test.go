// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func meshTrialCommand(ctx context.Context, t *testing.T, ns string, args ...string) []byte {
	t.Helper()
	cmd := append([]string{"netns", "exec", ns}, args...)
	out, err := exec.CommandContext(ctx, "ip", cmd...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", cmd, err, out)
	}
	return out
}

func trialHostSnapshot(ctx context.Context, t *testing.T, ns string) string {
	t.Helper()
	var snapshot strings.Builder
	for _, args := range [][]string{
		{"ip", "-o", "-d", "link", "show"},
		{"ip", "-o", "address", "show"},
		{"ip", "-o", "-4", "route", "show", "table", "all"},
		{"ip", "-o", "-6", "route", "show", "table", "all"},
		{"ss", "-H", "-l", "-u", "-n"},
		{"nft", "-nn", "-s", "list", "ruleset"},
	} {
		out := meshTrialCommand(ctx, t, ns, args...)
		if args[0] == "nft" {
			snapshot.Write(out)
		} else {
			rows := strings.Split(string(out), "\n")
			slices.Sort(rows)
			snapshot.WriteString(strings.Join(rows, "\n"))
		}
	}
	return snapshot.String()
}

type kernelTrialResult struct {
	Passed  bool
	Elapsed time.Duration
}

func trialEndpoints(ctx context.Context, t *testing.T, ns, exe, device string) []string {
	t.Helper()
	cmd := pathNamespaceHelper(ctx, t, ns, exe, pathNamespaceCase{Inspect: device})
	out, err := cmd.Output()
	var endpoints []string
	if err != nil {
		t.Fatalf("inspect %s: %v: %s", device, err, out)
	}
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&endpoints); err != nil {
		t.Fatalf("decode WireGuard endpoints: %v", err)
	}
	return endpoints
}

func restoreTrialFixture(t *testing.T, m *Manager, fixture pathNamespaceCase) {
	t.Helper()
	engine := dockertest.New(t)
	engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
	engine.AddNetwork(docker.Network{Name: "test", Driver: "bridge"})
	m.Dir, m.key, m.Docker = fixture.TrialCrash, fixture.Key, engine.Client()
	if m.checkChain(t.Context(), iptables, "filter", "DOCKER-USER") != nil {
		result, err := m.iptablesCommand(t.Context(), iptables, "-N", "DOCKER-USER")
		if err != nil || result.Code != 0 {
			t.Fatalf("create the namespace's Docker forwarding chain: %v %v", err, result)
		}
	}
	if err := m.Restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !m.running || !proto.Equal(m.desired, fixture.Desired) {
		t.Fatalf("restart did not recover the settled mesh: %v", m.desired)
	}
}

func makeTrial(active *agentv1.MeshDesired, peer *agentv1.MeshPeer, id, candidate, relay string, mtu uint32, initiate bool) *agentv1.MeshDesired {
	out := proto.CloneOf(active)
	for _, row := range out.GetPeers() {
		if row.GetServerId() == peer.GetServerId() {
			row.RouteMtu = mtu
		}
	}
	out.PathLease = &agentv1.MeshPathLease{
		Id: id, ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: active,
		TrialPeers: []*agentv1.MeshPathTrialPeer{{ServerId: peer.GetServerId(), Endpoint: candidate, RelayEndpoint: relay, Mtu: mtu, Initiate: initiate}},
	}
	return out
}

func TestMeshProductionTrialRestoresHostOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("private network namespaces need DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	ns, keys, _, active, exe := mixedUnderlays(ctx, t)
	candidates := []string{"198.51.100.11", "198.51.100.12"}
	for i, raw := range candidates {
		meshTrialCommand(ctx, t, ns[i], "ip", "address", "add", raw+"/24", "dev", "wan0")
		meshTrialCommand(ctx, t, ns[i], "ip", "route", "add", candidates[1-i]+"/32", "dev", "wan0", "src", raw)
		meshTrialCommand(ctx, t, ns[i], "ip", "route", "add", "blackhole", "203.0.113.2/32", "table", "10001")
		pub := keys[i].PublicKey()
		active[i].PublicKey = pub[:]
	}
	install := func(i int, desired, previous *agentv1.MeshDesired, echo uint16) {
		t.Helper()
		cmd := pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{Desired: desired, Previous: previous, Key: keys[i], EchoPort: echo})
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install production mesh: %v: %s", err, out)
		}
	}
	for i := range ns {
		install(i, active[i], nil, handoffEchoPort)
	}
	tcpDir := t.TempDir()
	var tcp []*exec.Cmd
	for i, role := range []string{"client", "server"} {
		cmd := pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{TCP: role, Self: tcpDir, Peer: strings.TrimSuffix(active[1].GetAddress(), "/32")})
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		tcp = append(tcp, cmd)
	}
	defer func() {
		cancel()
		for _, cmd := range tcp {
			_ = cmd.Wait()
		}
	}()
	progress := func() tcpProgress {
		var row tcpProgress
		if raw, err := os.ReadFile(filepath.Join(tcpDir, "count")); err == nil {
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
		}
		return row
	}
	awaitFrame := func(sent int) tcpProgress {
		t.Helper()
		for until := time.Now().Add(12 * time.Second); time.Now().Before(until); {
			if p := progress(); p.Received > sent {
				return p
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("the original TCP socket did not echo a new frame after %d", sent)
		return tcpProgress{}
	}
	awaitFrame(3)
	for _, test := range []struct {
		name string
		drop [2]bool
	}{{"passed and controller gone", [2]bool{}}, {"both directions", [2]bool{true, true}}, {"forward only", [2]bool{false, true}}, {"reverse only", [2]bool{true, false}}} {
		t.Run(test.name, func(t *testing.T) {
			var snapshots [2]string
			var trials [2]*agentv1.MeshDesired
			for i := range 2 {
				if test.drop[i] {
					pathNamespaceNFT(ctx, t, ns[i], fmt.Sprintf(`table inet trial_fixture {
						chain input { type filter hook prerouting priority -150; policy accept;
						ip daddr %s udp dport 51820 @th,64,32 != 0x44575032 drop }
					}`, candidates[i]))
				}
			}
			assertTrialOuterProof(ctx, t, ns[:2], exe, candidates)
			for i := range 2 {
				snapshots[i] = trialHostSnapshot(ctx, t, ns[i])
				trials[i] = makeTrial(active[i], active[i].GetPeers()[0], test.name,
					net.JoinHostPort(candidates[1-i], "51820"), "", fleet.TailscaleMTU, i == 0)
				install(i, trials[i], active[i], handoffEchoPort)
				route := meshTrialCommand(ctx, t, ns[i], "ip", "route", "show", active[i].GetPeers()[0].GetAddress())
				if !bytes.Contains(route, []byte("mtu 1220")) {
					t.Fatalf("route ceiling was not lowered before the move: %s", route)
				}
				trials[i].PathLease.TrialStart = true
			}
			for _, result := range runTrialKernelPair(ctx, t, ns[:2], exe, trials, keys, handoffEchoPort) {
				if result.Passed != (test.drop == [2]bool{}) {
					t.Fatalf("trial under this packet filter returned %v", result)
				}
			}
			for i := range 2 {
				if got := trialHostSnapshot(ctx, t, ns[i]); got != snapshots[i] {
					t.Fatalf("host changed after trial in %s\nbefore\n%s\nafter\n%s", ns[i], snapshots[i], got)
				}
				want := active[i].GetPeers()[0].GetEndpoint()
				if actual := trialEndpoints(ctx, t, ns[i], exe, fleet.Interface); !slices.Contains(actual, want) {
					t.Fatalf("the production endpoint in %s did not return to %s: %s", ns[i], want, actual)
				}
				if test.drop[i] {
					pathNamespaceNFT(ctx, t, ns[i], "delete table inet trial_fixture")
				}
			}
			if p := awaitFrame(progress().Sent); test.drop == [2]bool{} && p.MaxStall >= time.Second {
				t.Fatalf("healthy recovery stalled %s", p.MaxStall)
			}
		})
	}
	// The crash snapshot has no fixture TCP rules. Restart uses production Restore.
	crashDir := t.TempDir()
	raw, err := proto.Marshal(active[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(crashDir, "desired.pb"), raw); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		t.Helper()
		cmd := pathNamespaceHelper(ctx, t, ns[0], exe, pathNamespaceCase{Desired: active[0], Key: keys[0], TrialCrash: crashDir})
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restore the trial fixture: %v: %s", err, out)
		}
	}
	restore()
	crashSnapshot := trialHostSnapshot(ctx, t, ns[0])
	install(1, active[1], nil, 0)
	remoteSnapshot := trialHostSnapshot(ctx, t, ns[1])
	trial := makeTrial(active[0], active[0].GetPeers()[0], "crash",
		net.JoinHostPort(candidates[1], "51820"), "", fleet.TailscaleMTU, true)
	install(0, trial, active[0], 0)
	trial.PathLease.TrialStart = true
	follower := makeTrial(active[1], active[1].GetPeers()[0], "crash",
		net.JoinHostPort(candidates[0], "51820"), "", fleet.TailscaleMTU, false)
	install(1, follower, active[1], 0)
	follower.PathLease.TrialStart = true
	remote := pathNamespaceHelper(ctx, t, ns[1], exe, pathNamespaceCase{Desired: follower, Key: keys[1]})
	var remoteOutput bytes.Buffer
	remote.Stdout, remote.Stderr = &remoteOutput, &remoteOutput
	if err := remote.Start(); err != nil {
		t.Fatal(err)
	}
	crashed := pathNamespaceHelper(ctx, t, ns[0], exe, pathNamespaceCase{Desired: trial, Key: keys[0], TrialCrash: crashDir})
	if err := crashed.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(crashDir, "moved")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = crashed.Process.Kill()
			_ = crashed.Wait()
			t.Fatal("the crash fixture never reached its candidate")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := crashed.Process.Signal(unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = crashed.Wait()
	restore()
	if got := trialHostSnapshot(ctx, t, ns[0]); got != crashSnapshot {
		t.Fatalf("host changed after trial crash\nbefore\n%s\nafter\n%s", crashSnapshot, got)
	}
	want := active[0].GetPeers()[0].GetEndpoint()
	if endpoints := trialEndpoints(ctx, t, ns[0], exe, fleet.Interface); !slices.Contains(endpoints, want) {
		t.Fatalf("crash recovery did not restore endpoint %s: %s", want, endpoints)
	}
	if err := remote.Wait(); err != nil {
		t.Fatalf("the other end did not settle after the crash: %v: %s", err, &remoteOutput)
	}
	if got := trialHostSnapshot(ctx, t, ns[1]); got != remoteSnapshot ||
		!slices.Contains(trialEndpoints(ctx, t, ns[1], exe, fleet.Interface), active[1].GetPeers()[0].GetEndpoint()) {
		t.Fatal("the other end kept state from the crashed trial")
	}

	// A removal supersedes even a prepared lease. The unrelated peer stays.
	trial.PathLease.TrialStart = false
	install(0, trial, active[0], 0)
	removed := proto.CloneOf(active[0])
	peer := removed.GetPeers()[0]
	removed.Peers = removed.Peers[1:]
	install(0, removed, trial, 0)
	route := meshTrialCommand(ctx, t, ns[0], "ip", "route", "show", peer.GetAddress())
	if len(route) != 0 || bytes.Contains(meshTrialCommand(ctx, t, ns[0], "nft", "list", "ruleset"), []byte(peer.GetOuterAddress())) ||
		slices.Contains(trialEndpoints(ctx, t, ns[0], exe, fleet.Interface), peer.GetEndpoint()) {
		t.Fatal("removing a peer during prepare kept its route, admission or WireGuard endpoint")
	}
}

func assertTrialOuterProof(ctx context.Context, t *testing.T, ns []string, exe string, candidates []string) {
	t.Helper()
	keys := [2][]byte{bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)}
	config := make([]*agentv1.MeshPathProbeConfig, 2)
	reports := []*agentv1.MeshReport{{}, {}}
	var publish []func(*agentv1.MeshReport)
	for i := range config {
		config[i] = &agentv1.MeshPathProbeConfig{ExpiresUnix: time.Now().Add(time.Minute).Unix(), Peers: []*agentv1.MeshPathProbePeer{{
			ServerId: ns[1-i], SendKey: keys[i], ReceiveKey: keys[1-i], GrantId: "test",
			Endpoints: []*agentv1.MeshPathProbeEndpoint{{Kind: fleet.PathIPv4, Address: net.JoinHostPort(candidates[1-i], "51820"), Padded: true}},
		}}}
		publish = append(publish, func(report *agentv1.MeshReport) { reports[i] = report })
	}
	for range 2 {
		probeAndReport(ctx, t, exe, ns, config, reports, publish)
		for i, report := range reports {
			size := fleet.PathProbePayload(fleet.PathIPv4)
			if !slices.ContainsFunc(report.GetPathResults(), func(probe *agentv1.MeshPathProbeResult) bool {
				return probe.GetPayloadSize() == size && probe.GetOutcome() == fleet.ProbePassed
			}) || !slices.ContainsFunc(reports[1-i].GetPathReceipts(), func(receipt *agentv1.MeshPathReceipt) bool {
				return receipt.GetPayloadSize() == size
			}) {
				t.Fatalf("padded outer proof did not survive the fixture's WireGuard-only filter: %v", report)
			}
		}
	}
	for _, name := range ns {
		pathNamespaceNFT(ctx, t, name, "delete table inet dockwell_mesh_probe")
	}
}

func runTrialKernelPair(ctx context.Context, t *testing.T, ns []string, exe string, trials [2]*agentv1.MeshDesired, keys [3]wgtypes.Key, echo uint16) [2]kernelTrialResult {
	t.Helper()
	var commands [2]*exec.Cmd
	var output [2]bytes.Buffer
	var results [2]kernelTrialResult
	for i, desired := range trials {
		commands[i] = pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{Desired: desired, Key: keys[i], EchoPort: echo})
		commands[i].Stdout, commands[i].Stderr = &output[i], &output[i]
		if err := commands[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("trial in %s: %v: %s", ns[i], err, &output[i])
		}
		if err := json.NewDecoder(&output[i]).Decode(&results[i]); err != nil {
			t.Fatalf("decode the trial in %s: %v: %s", ns[i], err, &output[i])
		}
		if results[i].Elapsed > 3*time.Second {
			t.Fatalf("the production endpoint in %s took %s to revert", ns[i], results[i].Elapsed)
		}
	}
	return results
}

func TestMeshProductionRelayTrialRevertsOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("private network namespaces need DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	ns, keys, links, active, exe := mixedUnderlays(ctx, t)
	const candidate = "198.51.100.11"
	meshTrialCommand(ctx, t, ns[0], "ip", "address", "add", candidate+"/24", "dev", links[0].iface)
	meshTrialCommand(ctx, t, ns[0], "sysctl", "-qw", "net.ipv4.ip_forward=1")
	for _, i := range []int{0, 2} {
		meshTrialCommand(ctx, t, ns[i], "ip", "link", "set", links[1].iface, "mtu", "1500")
	}
	for _, endpoint := range []string{links[0].center, candidate} {
		meshTrialCommand(ctx, t, ns[2], "ip", "route", "add", endpoint+"/32", "via", links[1].center)
	}
	_, pool, err := fleet.Ranges(fleet.DefaultOverlay, fleet.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	var transit [3]string
	var public [3]wgtypes.Key
	for i := range ns {
		transit[i] = fleet.TransitAddress(pool, uint32(i+1)).String()
		key := transitKey(&keys[i])
		public[i] = key.PublicKey()
	}
	active[0].Peers = nil
	active[0].Transit = &agentv1.MeshTransit{Address: transit[0], Forward: transit[1:]}
	oldRelay, newRelay := net.JoinHostPort(links[0].center, "51821"), net.JoinHostPort(candidate, "51821")
	var trials [2]*agentv1.MeshDesired
	install := func(i int, desired *agentv1.MeshDesired) {
		t.Helper()
		cmd := pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{Desired: desired, Key: keys[i]})
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install relay fixture: %v: %s", err, out)
		}
	}
	for i := 1; i <= 2; i++ {
		other := 3 - i
		key := keys[other].PublicKey()
		remote := net.JoinHostPort(strings.TrimSuffix(transit[other], "/32"), "51820")
		peer := &agentv1.MeshPeer{
			ServerId: ns[other], Endpoint: remote, OuterAddress: strings.TrimSuffix(transit[other], "/32"),
			Address: active[other].GetAddress(), ContainerBlock: active[other].GetContainerBlock(),
			PublicKey: key[:], RouteMtu: fleet.PathMTURelay, KeepAlive: true,
		}
		active[i].Peers = []*agentv1.MeshPeer{peer}
		active[i].Transit = &agentv1.MeshTransit{Address: transit[i], Forward: []string{transit[other]}, Peers: []*agentv1.MeshPeer{{
			ServerId: ns[0], Address: transit[0], PublicKey: public[0][:],
			Endpoint: oldRelay, OuterAddress: links[0].center, KeepAlive: true,
		}}}
		active[0].Transit.Peers = append(active[0].Transit.Peers, &agentv1.MeshPeer{
			ServerId: ns[i], Address: transit[i], PublicKey: public[i][:], Roaming: true,
		})
		trials[i-1] = makeTrial(active[i], peer, "blocked-relay", remote, newRelay, fleet.PathMTURelay, false)
	}
	for i := range ns {
		install(i, active[i])
	}
	meshTrialCommand(ctx, t, ns[1], "ping", "-c", "1", "-W", "3", strings.TrimSuffix(active[2].GetAddress(), "/32"))
	pathNamespaceNFT(ctx, t, ns[0], fmt.Sprintf(`table inet blocked_relay_fixture {
		chain input { type filter hook prerouting priority -150; policy accept;
		iifname "tailscale0" ip daddr %s udp dport 51821 @th,64,32 != 0x44575032 drop }
	}`, candidate))
	for i, trial := range trials {
		install(i+1, trial)
		trial.PathLease.TrialStart = true
	}
	results := runTrialKernelPair(ctx, t, ns[1:], exe, trials, [3]wgtypes.Key{keys[1], keys[2]}, 0)
	if results[1].Passed {
		t.Fatal("a client proved its blocked candidate relay leg")
	}
	for _, name := range ns[1:] {
		if got := trialEndpoints(ctx, t, name, exe, fleet.TransitInterface); !slices.Equal(got, []string{oldRelay}) {
			t.Fatalf("the old relay endpoint was not restored in %s: %v", name, got)
		}
	}
	meshTrialCommand(ctx, t, ns[1], "ping", "-c", "1", "-W", "3", strings.TrimSuffix(active[2].GetAddress(), "/32"))
}
