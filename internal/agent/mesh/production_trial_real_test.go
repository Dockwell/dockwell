// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func meshTrialCommand(ctx context.Context, t *testing.T, ns string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if ns != "" {
		cmd = exec.CommandContext(ctx, "ip", append([]string{"netns", "exec", ns}, args...)...)
	}
	out, err := cmd.CombinedOutput()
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
		{"ip", "-o", "-4", "rule", "show"},
		{"ip", "-o", "-6", "rule", "show"},
		{"ss", "-H", "-l", "-u", "-n"},
		{"nft", "-nn", "-s", "list", "ruleset"},
		{"iptables-legacy", "-t", "raw", "-S"},
		{"iptables-legacy", "-t", "mangle", "-S"},
		{"iptables-legacy", "-t", "filter", "-S"},
		{"iptables", "-t", "filter", "-S"},
	} {
		out := meshTrialCommand(ctx, t, ns, args...)
		switch args[0] {
		case "nft":
			// An atomic replacement moves the mesh table in the listing.
			// Preserve all contents and ordering inside each table.
			tables := strings.Split("\n"+string(out), "\ntable ")
			for i := range tables[1:] {
				tables[i+1] = strings.TrimRight(tables[i+1], "\n")
			}
			slices.Sort(tables[1:])
			snapshot.WriteString(strings.Join(tables, "\ntable ")[1:])
			snapshot.WriteByte('\n')
		case "iptables", "iptables-legacy":
			snapshot.Write(out)
		default:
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
							ip daddr %s udp dport 51820 @th,64,32 != 0x44575032 drop
						}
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
				if !bytes.Contains(route, []byte("mtu 1220")) || !bytes.Contains(route, []byte("advmss 1180")) {
					t.Fatalf("route MTU and advertised MSS were not lowered before the move: %s", route)
				}
				forward := meshTrialCommand(ctx, t, ns[i], "nft", "list", "chain", "inet", "dockwell_mesh", "forward")
				if !bytes.Contains(forward, []byte("tcp option maxseg size set 1180")) {
					t.Fatalf("forwarded MSS was not lowered before the move: %s", forward)
				}
				trials[i].PathLease.TrialStart = true
			}
			for _, result := range runTrialKernelPair(ctx, t, ns[:2], exe, trials, keys, handoffEchoPort) {
				if result.Passed != (test.drop == [2]bool{}) {
					t.Fatalf("trial under this packet filter returned %v", result)
				}
			}
			for i := range 2 {
				blocked := meshTrialCommand(ctx, t, ns[i], "nft", "list", "set", "inet", "dockwell_mesh", "trial_block4")
				if !bytes.Contains(blocked, []byte(candidates[1-i])) || !bytes.Contains(blocked, []byte("expires")) {
					t.Fatalf("the restoring participant did not quarantine its candidate ingress: %s", blocked)
				}
			}
			if test.drop == [2]bool{} {
				checkLateTrialPacket(ctx, t, ns[:2], exe, tcp, active, candidates)
			}
			if p := awaitFrame(progress().Sent); test.drop == [2]bool{} && p.MaxStall >= time.Second {
				t.Fatalf("healthy recovery stalled %s", p.MaxStall)
			}
			time.Sleep(trialDropTime)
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
	// The follower never receives activation. Its kernel keepalive is the
	// only packet that can roam the killed initiator back to the settled path.
	// Hold that packet until the initiator has been killed on the candidate.
	settledRemote := active[1].GetPeers()[0].GetOuterAddress()
	pathNamespaceNFT(ctx, t, ns[1], fmt.Sprintf(`table inet crash_fixture {
		chain input { type filter hook prerouting priority -150; policy accept;
			ip daddr %s udp dport 51820 drop
		}
		chain hold_keepalive { type filter hook output priority -150; policy accept;
			ip daddr %s udp sport 51820 udp dport 51820 drop
		}
	}`, candidates[1], settledRemote))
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
	if endpoints := trialEndpoints(ctx, t, ns[0], exe, fleet.Interface); !slices.Contains(endpoints, trial.GetPathLease().GetTrialPeers()[0].GetEndpoint()) {
		_ = crashed.Process.Kill()
		_ = crashed.Wait()
		t.Fatalf("the initiator was no longer on the candidate before SIGKILL: %v", endpoints)
	}
	if err := crashed.Process.Signal(unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = crashed.Wait()
	pathNamespaceNFT(ctx, t, ns[1], "flush chain inet crash_fixture hold_keepalive")
	moved, err := os.Stat(filepath.Join(crashDir, "moved"))
	if err != nil {
		t.Fatal(err)
	}
	want := active[0].GetPeers()[0].GetEndpoint()
	for time.Since(moved.ModTime()) < 3*time.Second {
		time.Sleep(10 * time.Millisecond)
	}
	if endpoints := trialEndpoints(ctx, t, ns[0], exe, fleet.Interface); !slices.Contains(endpoints, want) {
		t.Fatalf("the killed agent's kernel stayed away from %s at the trial bound: %v", want, endpoints)
	}
	admission := meshTrialCommand(ctx, t, ns[0], "nft", "list", "set", "inet", "dockwell_mesh", "trial_allow4")
	if bytes.Contains(admission, []byte(candidates[1])) {
		t.Fatalf("candidate ingress survived the killed agent's timeout: %s", admission)
	}
	restore()
	if got := trialHostSnapshot(ctx, t, ns[0]); got != crashSnapshot {
		t.Fatalf("host changed after trial crash\nbefore\n%s\nafter\n%s", crashSnapshot, got)
	}
	pathNamespaceNFT(ctx, t, ns[1], "delete table inet crash_fixture")
	install(1, active[1], follower, 0)
	if got := trialHostSnapshot(ctx, t, ns[1]); got != remoteSnapshot {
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

func checkLateTrialPacket(ctx context.Context, t *testing.T, ns []string, exe string, tcp []*exec.Cmd, settled []*agentv1.MeshDesired, candidates []string) {
	t.Helper()
	defer func() {
		for _, cmd := range tcp {
			_ = cmd.Process.Signal(unix.SIGCONT)
		}
	}()
	for _, cmd := range tcp {
		if err := cmd.Process.Signal(unix.SIGSTOP); err != nil {
			t.Fatal(err)
		}
	}
	pathNamespaceNFT(ctx, t, ns[0], fmt.Sprintf(`table inet late_trial_fixture {
		chain input { type filter hook prerouting priority -150; policy accept;
			ip saddr %s ip daddr %s udp sport 51820 udp dport 51820 counter
		}
	}`, candidates[1], candidates[0]))
	candidate := net.JoinHostPort(candidates[0], "51820")
	cmd := pathNamespaceHelper(ctx, t, ns[1], exe, pathNamespaceCase{Desired: settled[1], LateCandidate: candidate})
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("send authenticated late candidate traffic: %v: %s", err, out)
	}
	input := meshTrialCommand(ctx, t, ns[0], "nft", "list", "chain", "inet", "late_trial_fixture", "input")
	if bytes.Contains(input, []byte("counter packets 0 ")) {
		t.Fatalf("late WireGuard traffic did not reach the restored receiver: %s", input)
	}
	if endpoints := trialEndpoints(ctx, t, ns[0], exe, fleet.Interface); !slices.Contains(endpoints, settled[0].GetPeers()[0].GetEndpoint()) {
		t.Fatalf("the restored receiver roamed to the late sender: %v", endpoints)
	}
	pathNamespaceNFT(ctx, t, ns[0], "delete table inet late_trial_fixture")
}

func sendLateTrialPacket(t *testing.T, desired *agentv1.MeshDesired, candidate string) {
	t.Helper()
	c, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	peer := desired.GetPeers()[0]
	local, err := netip.ParsePrefix(desired.GetAddress())
	if err != nil {
		t.Fatal(err)
	}
	remote, err := netip.ParsePrefix(peer.GetAddress())
	if err != nil {
		t.Fatal(err)
	}
	endpoint := trialEndpoint{link: fleet.Interface, key: peer.GetPublicKey()}
	if err := endpoint.set(c, candidate); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := endpoint.set(c, peer.GetEndpoint()); err != nil {
			t.Error(err)
		}
	}()
	probeEchoes(local.Addr(), time.Now().Add(160*time.Millisecond), map[netip.Addr]int{remote.Addr(): 56}, func(netip.Addr) {
		t.Error("a late candidate packet crossed the restored path")
	})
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
		probeAndReport(ctx, t, exe, ns, config, reports, publish, nil)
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
		if i == 1 {
			time.Sleep(120 * time.Millisecond) // The two activations arrive independently.
		}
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
			iifname "tailscale0" ip daddr %s udp dport 51821 @th,64,32 != 0x44575032 drop
		}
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

func checkFirstTransitPrepare(t *testing.T, m *Manager, fixture pathNamespaceCase) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	engine := dockertest.New(t)
	engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
	engine.AddNetwork(docker.Network{Name: "test", Driver: "bridge"})
	m.Dir, m.Docker, m.key = dir, engine.Client(), fixture.Key
	meshTrialCommand(ctx, t, "", "iptables", "-N", "DOCKER-USER")
	settled := fixture.Desired
	pub := fixture.Key.PublicKey()
	settled.PublicKey = pub[:]
	if err := m.Apply(ctx, settled); err != nil {
		t.Fatal(err)
	}
	// Normal reports stage a future key. Include those files in every snapshot.
	if err := m.stageKey(); err != nil {
		t.Fatal(err)
	}
	newPolicy := func(id string) *agentv1.MeshDesired {
		staged := proto.CloneOf(settled)
		staged.Transit = &agentv1.MeshTransit{
			Address: "10.127.160.1/32", Forward: []string{"10.127.160.3/32"},
			Peers: []*agentv1.MeshPeer{{PublicKey: settled.GetPeers()[0].GetPublicKey(), Address: "10.127.160.2/32", Endpoint: "198.51.100.2:51821", OuterAddress: "198.51.100.2", KeepAlive: true}},
		}
		staged.PathLease = &agentv1.MeshPathLease{Id: id, Settled: settled, ExpiresUnix: time.Now().Add(time.Minute).Unix()}
		return staged
	}
	snapshot := func() string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return trialHostSnapshot(ctx, t, "") + "managed files\n" + strings.Join(names, "\n")
	}
	open, err := net.ListenUDP("udp4", &net.UDPAddr{Port: fleet.TransitPort})
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot()
	if err := m.Apply(ctx, newPolicy("occupied-port")); err == nil {
		t.Fatal("transit prepare took over the incumbent listener")
	}
	if got := snapshot(); got != before {
		t.Fatalf("occupied-port prepare changed the host\nbefore\n%s\nafter\n%s", before, got)
	}
	withdrawal := newPolicy("occupied-port-with-withdrawal")
	revoked := withdrawal.GetPeers()[1]
	withdrawal.Peers = withdrawal.Peers[:1]
	withdrawal.Generation++
	withdrawal.PathLease.Settled = proto.CloneOf(withdrawal)
	withdrawal.PathLease.Settled.PathLease, withdrawal.PathLease.Settled.Transit = nil, nil
	if err := m.Apply(ctx, withdrawal); err == nil || !m.running || !proto.Equal(m.desired, withdrawal.GetPathLease().GetSettled()) {
		t.Fatalf("the blocked port prevented the production withdrawal from settling: %v, %v", m.desired, err)
	}
	if route := meshTrialCommand(ctx, t, "", "ip", "route", "show", revoked.GetAddress()); len(route) != 0 {
		t.Fatalf("the withdrawn peer kept its route: %s", route)
	}
	if rules := meshTrialCommand(ctx, t, "", "nft", "list", "ruleset"); bytes.Contains(rules, []byte(revoked.GetOuterAddress())) {
		t.Fatal("the withdrawn peer kept its outer admission")
	}
	if err := m.Apply(ctx, settled); err != nil {
		t.Fatal(err)
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	meshTrialCommand(ctx, t, "", "ip", "link", "add", fleet.TransitInterface, "type", "dummy")
	before = snapshot()
	if err := m.Apply(ctx, newPolicy("foreign-link")); err == nil {
		t.Fatal("transit prepare adopted an unrelated interface")
	}
	if got := snapshot(); got != before {
		t.Fatalf("foreign-interface prepare changed the host\nbefore\n%s\nafter\n%s", before, got)
	}
	meshTrialCommand(ctx, t, "", "ip", "link", "delete", fleet.TransitInterface)
	const source = "198.51.100.21"
	const relay = source + ":51821"
	meshTrialCommand(ctx, t, "", "ip", "address", "add", source+"/32", "dev", "lo")
	before = snapshot()
	tools := m.Tools
	m.Tools = transitFaultTools(t, tools, false)
	if err := m.Apply(ctx, newPolicy("both-installers-fail")); err == nil ||
		!strings.Contains(err.Error(), "fixture transit install failure") || !strings.Contains(err.Error(), "fixture primary restore failure") ||
		!strings.Contains(err.Error(), "fixture standalone nft restore failure") {
		t.Fatalf("did not exercise all failures after binding transit: %v", err)
	}
	if got := meshTrialCommand(ctx, t, "", "nft", "list", "table", "inet", "dockwell_mesh"); !bytes.Contains(got, []byte("udp dport 51821")) {
		t.Fatalf("the failed nft restore didn't retain the transit filter: %s", got)
	}
	if listener, err := net.ListenUDP("udp4", &net.UDPAddr{Port: fleet.TransitPort}); err == nil {
		_ = listener.Close()
		t.Fatal("the port was released while the staged filter was still active")
	}
	m.Tools = tools
	m.repair(ctx)
	checkForeignTransitListener(t, m, netip.MustParseAddr(source))
	if got := snapshot(); got != before {
		t.Fatalf("failed prepare or restore retained transit resources\nbefore\n%s\nafter\n%s", before, got)
	}
	meshTrialCommand(ctx, t, "", "ping", "-c", "1", "-W", "3", strings.TrimSuffix(settled.GetPeers()[0].GetAddress(), "/32"))

	staged := newPolicy("abort")
	staged.Transit.Peers[0].Endpoint, staged.Transit.Peers[0].OuterAddress = relay, source
	staged.PathLease.TrialPeers = []*agentv1.MeshPathTrialPeer{{
		ServerId: staged.GetPeers()[0].GetServerId(), Endpoint: "10.127.160.3:51820", RelayEndpoint: relay,
		Mtu: fleet.TailscaleMTU, Initiate: true,
	}}
	staged.Peers[0].RouteMtu = fleet.TailscaleMTU
	healthy := proto.CloneOf(staged)
	healthy.PathLease.Id = "recovered-before-activation"
	if err := m.Apply(ctx, healthy); err != nil {
		t.Fatal(err)
	}
	healthy = proto.CloneOf(healthy)
	healthy.PathLease.TrialStart = true
	err = m.Apply(ctx, healthy)
	m.mu.Lock()
	report, _ := m.readReportLocked(ctx)
	m.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "answered a pinned echo") ||
		report.GetTrialFailedLease() != healthy.GetPathLease().GetId() || !proto.Equal(m.desired, settled) {
		t.Fatalf("activation was not refused and reported after the installed path answered: %v", err)
	}
	oldEndpoint := netip.MustParseAddrPort(settled.GetPeers()[0].GetEndpoint())
	pathNamespaceNFT(ctx, t, "", fmt.Sprintf(`table inet first_use_fixture {
		chain output { type filter hook output priority -150; policy accept;
			ip daddr %s udp dport %d drop
		}
	}`, oldEndpoint.Addr(), oldEndpoint.Port()))
	if err := m.Apply(ctx, staged); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); !strings.Contains(got, "--comment dockwell-mesh-transit") ||
		!strings.Contains(got, "-A DOCKER-USER -i "+fleet.TransitInterface+" ") {
		t.Fatalf("fixture never installed first-use transit policy: %s", got)
	}
	activated := proto.CloneOf(staged)
	activated.PathLease.TrialStart = true
	if err := m.Apply(ctx, activated); err != nil {
		t.Fatal(err)
	}
	if m.trialPassed || !proto.Equal(m.desired, settled) || slices.ContainsFunc(m.trialDrops, func(d trialSource) bool { return d.port == fleet.TransitPort }) {
		t.Fatal("the failed trial did not release its transit listener and pending source drop")
	}
	pathNamespaceNFT(ctx, t, "", "delete table inet first_use_fixture")
	checkForeignTransitListener(t, m, netip.MustParseAddr(source))
	// Let the remaining primary candidate quarantine expire before comparing.
	time.Sleep(time.Until(m.trialDropUntil))
	if got := snapshot(); got != before {
		t.Fatalf("expired prepare left transit state\nbefore\n%s\nafter\n%s", before, got)
	}
	if err := m.Apply(ctx, newPolicy("crash")); err != nil {
		t.Fatal(err)
	}
	restarted := &Manager{Dir: dir, Docker: m.Docker, Tools: m.Tools, key: fixture.Key}
	if err := restarted.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); got != before {
		t.Fatalf("restart left transit state\nbefore\n%s\nafter\n%s", before, got)
	}
	overlap := newPolicy("")
	overlap.Transit.Peers[0].Endpoint, overlap.Transit.Peers[0].OuterAddress = "", ""
	overlap.Transit.Peers[0].KeepAlive, overlap.Transit.Peers[0].Roaming = false, true
	overlap.PathLease.ExpiresUnix = time.Now().Add(3 * time.Second).Unix()
	if err := restarted.Apply(ctx, overlap); err != nil {
		t.Fatal(err)
	}
	if got := meshTrialCommand(ctx, t, "", "nft", "list", "table", "inet", "dockwell_mesh"); !bytes.Contains(got, []byte("udp dport 51821")) {
		t.Fatalf("reviewed overlap didn't install transit ingress: %s", got)
	}
	wg, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer wg.Close()
	if device, err := wg.Device(fleet.TransitInterface); err != nil || len(device.Peers) != 1 {
		t.Fatalf("reviewed overlap didn't install its transit peer: %v, %v", device, err)
	}
	restarted.Tools = transitFaultTools(t, tools, true)
	checked := false
	restarted.IngressLoaded = func() {
		checked = true
		device, err := wg.Device(fleet.TransitInterface)
		if err != nil || len(device.Peers) != 0 || device.ListenPort != fleet.TransitPort || !restarted.guardPresent(ctx) {
			t.Fatalf("nft withdrawal did not leave a guarded, peerless transit listener: %v, %v", device, err)
		}
		if listener, err := net.ListenUDP("udp4", &net.UDPAddr{Port: fleet.TransitPort}); err == nil {
			_ = listener.Close()
			t.Fatal("nft withdrawal released the port before guard cleanup")
		}
	}
	// Without another controller delivery, maintenance must enforce the saved deadline.
	time.Sleep(time.Until(time.Unix(overlap.GetPathLease().GetExpiresUnix(), 0)))
	restarted.repair(ctx)
	if !checked || !strings.Contains(restarted.probeProblem, "fixture transit guard cleanup failure") {
		t.Fatalf("did not exercise guard cleanup after nft withdrawal: %q", restarted.probeProblem)
	}
	if device, err := wg.Device(fleet.TransitInterface); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed legacy guard removal left the transit device behind: %v, %v", device, err)
	}
	restarted.IngressLoaded = nil
	checkForeignTransitListener(t, restarted, netip.MustParseAddr(source))
	restarted.Tools = tools
	restarted.repair(ctx)
	if !proto.Equal(restarted.desired, settled) {
		t.Fatal("local expiry didn't withdraw the reviewed transit grant")
	}
	checkForeignTransitListener(t, restarted, netip.MustParseAddr(source))
	if got := snapshot(); got != before {
		t.Fatalf("local expiry left review overlap resources\nbefore\n%s\nafter\n%s", before, got)
	}
}

func transitFaultTools(t *testing.T, host *hosttool.Runner, failGuardCleanup bool) *hosttool.Runner {
	t.Helper()
	root := t.TempDir()
	marker := filepath.Join(root, "failed")
	for _, tool := range []hosttool.Tool{iptables, iptablesLegacy, nftables.Tool} {
		path, ok := host.Find(tool)
		if !ok {
			t.Fatalf("fixture is missing %s", tool.Name)
		}
		fixture := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fixture), 0o700); err != nil {
			t.Fatal(err)
		}
		var checks string
		switch tool.Name {
		case iptables.Name:
			checks = fmt.Sprintf(`
case " $* " in
  *" -I DOCKER-USER -i %s "*) : > %q; echo "fixture transit install failure" >&2; exit 2 ;;
esac
`, fleet.TransitInterface, marker)
		case iptablesLegacy.Name:
			checks = fmt.Sprintf(`
case " $* " in
  *" -C "*" -i %s "*) if [ -e %q ]; then echo "fixture primary restore failure" >&2; exit 2; fi ;;
esac
`, fleet.Interface, marker)
			if failGuardCleanup {
				checks += `
case " $* " in
  *" -D "*" --comment dockwell-mesh-transit "*) echo "fixture transit guard cleanup failure" >&2; exit 2 ;;
esac
`
			}
		case nftables.Tool.Name:
			checks = fmt.Sprintf(`
if [ "$*" = "-f -" ] && [ -e %q ]; then
  echo "fixture standalone nft restore failure" >&2
  exit 2
fi
`, marker)
		}
		script := fmt.Sprintf("#!/bin/sh\n%sexec %q \"$@\"\n", checks, path)
		if err := os.WriteFile(fixture, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &hosttool.Runner{Root: root}
}

func checkForeignTransitListener(t *testing.T, m *Manager, source netip.Addr) {
	t.Helper()
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: fleet.TransitPort})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// Even a pending drop from a previous listener is unrelated to this socket.
	m.trialDrops = append(m.trialDrops, trialSource{source, fleet.TransitPort})
	m.trialDropUntil = time.Now().Add(trialDropTime)
	if err := m.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: source.AsSlice()})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if _, err := sender.WriteToUDP([]byte("foreign service"), listener.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	if err := listener.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var buffer [64]byte
	if n, _, err := listener.ReadFromUDP(buffer[:]); err != nil || string(buffer[:n]) != "foreign service" {
		t.Fatalf("the mesh reload blocked the foreign UDP listener: %q, %v", buffer[:n], err)
	}
}

func TestMeshFirstTransitPreparePreservesForeignHostStateOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("private network namespaces need DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	ns, keys, _, desired, executable := mixedUnderlays(ctx, t)
	peer := pathNamespaceHelper(ctx, t, ns[1], executable, pathNamespaceCase{Desired: desired[1], Key: keys[1]})
	if out, err := peer.CombinedOutput(); err != nil {
		t.Fatalf("install the settled peer: %v: %s", err, out)
	}
	cmd := pathNamespaceHelper(ctx, t, ns[0], executable, pathNamespaceCase{TransitCheck: true, Desired: desired[0], Key: keys[0]})
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("first-use transit prepare: %v: %s", err, out)
	}
}
