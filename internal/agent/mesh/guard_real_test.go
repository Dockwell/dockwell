// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netif"
)

func enterGuardTestNamespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run against the kernel as root")
	}
	const isolated = "DOCKWELL_TEST_BPF_GUARD_NAMESPACE"
	if os.Getenv(isolated) == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "unshare", "--net", "--mount", "--propagation", "private", "--",
			exe, "-test.v", "-test.run=^"+t.Name()+"$", "-test.timeout=45s")
		cmd.Env = append(os.Environ(), isolated+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the isolated BPF guard test failed: %v\n%s", err, out)
		} else {
			t.Log(string(out))
		}
		return false
	}
	for _, ns := range []string{"net", "mnt"} {
		own, err := os.Stat("/proc/self/ns/" + ns)
		if err != nil {
			t.Fatal(err)
		}
		parent, err := os.Stat(fmt.Sprintf("/proc/%d/ns/%s", os.Getppid(), ns))
		if err != nil || os.SameFile(own, parent) {
			t.Fatalf("the guard test must use a private %s namespace: %v", ns, err)
		}
	}
	return true
}

func TestMeshBPFProbeBudgetOnRealKernel(t *testing.T) {
	if !enterGuardTestNamespace(t) {
		return
	}
	debug.SetGCPercent(25)
	// Exercise the agent's mount handling, even if the parent has a bpffs.
	if err := unix.Unmount(guardBPFFS, 0); err != nil && !errors.Is(err, unix.EINVAL) {
		t.Fatal(err)
	}
	m := &Manager{}
	before := testPeakRSS(t)
	if err := m.probeGuardBPF(); err != nil {
		t.Fatal(err)
	}
	peak := testPeakRSS(t)
	t.Logf("BPF probe VmHWM before = %d KiB, peak = %d KiB", before, peak)
	if peak*1024 >= 40_000_000 || (peak-before)*1024 >= 6_000_000 {
		t.Fatal("BPF guard probe exceeded its RSS budget")
	}
	verdict := m.bpfProbe
	if err := m.probeGuardBPF(); err != nil || verdict == nil || m.bpfProbe != verdict {
		t.Fatalf("BPF probe verdict wasn't cached: %v", err)
	}
}

func testPeakRSS(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for row := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(row, "VmHWM:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 2 && fields[1] == "kB" {
				rss, err := strconv.Atoi(fields[0])
				if err == nil {
					return rss
				}
			}
		}
	}
	t.Fatal("VmHWM is unavailable")
	return 0
}

func TestMeshBPFGuardOnRealKernel(t *testing.T) {
	if !enterGuardTestNamespace(t) {
		return
	}
	// The bpffs pins and named network namespaces live on private mounts.
	if err := unix.Mount("bpf", guardBPFFS, "bpf", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("tmpfs", "/run", "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	namespace := func(name, hostDev, addr, peerAddr string) int {
		t.Helper()
		run("ip", "netns", "add", name)
		t.Cleanup(func() { _ = exec.Command("ip", "netns", "delete", name).Run() })
		run("ip", "link", "add", hostDev, "type", "veth", "peer", "name", "eth0", "netns", name)
		run("ip", "addr", "add", addr, "dev", hostDev)
		run("ip", "link", "set", hostDev, "up")
		run("ip", "-n", name, "addr", "add", peerAddr, "dev", "eth0")
		run("ip", "-n", name, "link", "set", "eth0", "up")
		fd, err := unix.Open("/run/netns/"+name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}
	peer := namespace("peer", "underlay", "198.51.100.1/30", "198.51.100.2/30")
	lan := namespace("lan", "inside", "203.0.113.1/30", "203.0.113.2/30")
	run("sysctl", "-w", "net.ipv4.ip_forward=1")
	run("ip", "-n", "lan", "route", "add", "192.0.2.0/30", "via", "203.0.113.1")

	// Supply no legacy tool, even on a CI host with legacy tables loaded.
	m := &Manager{Dir: t.TempDir(), Tools: &hosttool.Runner{Root: t.TempDir()}, probed: true}
	if err := m.installGuard(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := m.guard; got != guardBPF || m.Report(t.Context()).GetFirewallGuard() != "" {
		t.Fatalf("the agent didn't select and report BPF: %s", got)
	}
	t.Cleanup(func() { _ = removePinnedGuard() })
	if _, err := ensureMeshLink(fleet.Interface, fleet.InterfaceAlias, fleet.MTU); err != nil {
		t.Fatal(err)
	}
	run("ip", "-n", "peer", "link", "add", "wg-peer", "type", "wireguard")
	guardKey, peerKey := newGuardTestKey(t), newGuardTestKey(t)
	if err := configureGuardTestWireGuard(fleet.Interface, guardKey, peerKey.PublicKey(), 51820, "198.51.100.2:51820", "192.0.2.2/32"); err != nil {
		t.Fatal(err)
	}
	if _, err := netif.InNetwork(peer, func() (struct{}, error) {
		return struct{}{}, configureGuardTestWireGuard("wg-peer", peerKey, guardKey.PublicKey(), 51820, "198.51.100.1:51820", "192.0.2.1/32", "203.0.113.0/30")
	}); err != nil {
		t.Fatal(err)
	}
	run("ip", "addr", "add", "192.0.2.1/30", "dev", fleet.Interface)
	run("ip", "link", "set", fleet.Interface, "up")
	run("ip", "-n", "peer", "addr", "add", "192.0.2.2/30", "dev", "wg-peer")
	run("ip", "-n", "peer", "link", "set", "wg-peer", "up")
	run("ip", "-n", "peer", "route", "add", "203.0.113.0/30", "dev", "wg-peer")

	for _, name := range []string{fleet.Interface, fleet.TransitInterface} {
		t.Run(name, func(t *testing.T) {
			if name == fleet.TransitInterface {
				// Reopen both devices so the peer does not keep using session
				// keys the local interface discarded when it went down.
				run("ip", "-n", "peer", "link", "set", "wg-peer", "down")
				run("ip", "link", "set", fleet.Interface, "down")
				run("ip", "link", "set", fleet.Interface, "name", name)
				run("ip", "link", "set", name, "alias", fleet.TransitAlias)
				run("ip", "link", "set", name, "up")
				run("ip", "-n", "peer", "link", "set", "wg-peer", "up")
				run("ip", "-n", "peer", "route", "replace", "203.0.113.0/30", "dev", "wg-peer")
			}
			policy := fmt.Sprintf(`table inet dockwell_guard_test {
	chain input { type filter hook input priority -160; iifname %q meta mark set meta mark | %#x; }
	chain output { type filter hook output priority -160; oifname %q meta mark set meta mark | %#x; }
	chain forward { type filter hook forward priority -160; iifname %q meta mark set meta mark | %#x; oifname %q meta mark set meta mark | %#x; }
}`, name, nftables.MeshIngressMark, name, nftables.MeshIngressMark, name, nftables.MeshForwardMark, name, nftables.MeshForwardMark)
			nft := func(rules string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "nft", "-f", "-")
				cmd.Stdin = strings.NewReader(rules)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("can't load nftables: %v\n%s", err, out)
				}
			}
			nft(policy)
			traffic := []struct {
				name        string
				from, to    int
				destination string
			}{
				{"input", peer, -1, "192.0.2.1"},
				{"output", -1, peer, "192.0.2.2"},
				{"forward in", peer, lan, "203.0.113.2"},
				{"forward out", lan, peer, "192.0.2.2"},
			}
			for _, p := range traffic {
				assertGuardDatagram(t, p.name, p.from, p.to, p.destination, 0, true)
			}
			assertGuardDatagram(t, "premarked output", -1, peer, "192.0.2.2", nftables.MeshIngressMark, false)
			nft("flush ruleset\n")
			// Only the pins hold the hooks. A fresh manager must read back the
			// same links rather than taking the data plane down to reinstall.
			restarted := &Manager{guard: guardBPF}
			if err := restarted.installGuard(t.Context()); err != nil || restarted.bpfGuard.links != m.bpfGuard.links {
				t.Fatalf("the flush removed or changed the pinned guard: %v", err)
			}
			for _, p := range traffic {
				assertGuardDatagram(t, p.name, p.from, p.to, p.destination, 0, false)
			}
			assertGuardDatagram(t, "premarked output", -1, peer, "192.0.2.2", nftables.MeshIngressMark, false)
			assertGuardDatagram(t, "nonmesh traffic", lan, -1, "203.0.113.1", 0, true)
			nft(policy)
			assertGuardDatagram(t, "restored forwarding", peer, lan, "203.0.113.2", 0, true)
			nft("flush ruleset\n")
		})
	}
	run("ip", "link", "set", fleet.TransitInterface, "alias", "foreign")
	assertGuardDatagram(t, "foreign interface with a reserved name", peer, lan, "203.0.113.2", 0, true)
	run("ip", "link", "set", fleet.TransitInterface, "alias", fleet.TransitAlias)
	// The interface still passes packets when the guard is removed in this
	// isolated fixture. The previous drops did not come from a broken path.
	if err := removePinnedGuard(); err != nil {
		t.Fatal(err)
	}
	if m.guardPresent(t.Context()) {
		t.Fatal("the agent still sees the unpinned guard")
	}
	assertGuardDatagram(t, "without the guard", peer, lan, "203.0.113.2", 0, true)
	run("ip", "link", "del", fleet.TransitInterface)
	testGuardLifecycle(t, run, guardKey, peerKey.PublicKey())
}

func testGuardLifecycle(t *testing.T, run func(string, ...string) string, key, peer wgtypes.Key) {
	t.Helper()
	ctx := t.Context()
	run("ip", "link", "set", "lo", "up")
	engine := dockertest.New(t)
	engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
	dir := t.TempDir()
	tools := &hosttool.Runner{Root: t.TempDir()}
	sbin := filepath.Join(tools.Root, "usr", "sbin")
	if err := os.MkdirAll(sbin, 0o700); err != nil {
		t.Fatal(err)
	}
	enableTool := func(name string) {
		t.Helper()
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(sbin, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"nft", "iptables", "iptables-legacy"} {
		enableTool(tool)
	}
	newManager := func() *Manager {
		return &Manager{Dir: dir, Docker: engine.Client(), Tools: tools, key: key}
	}
	legacy := newManager()
	if result, err := legacy.iptablesCommand(ctx, iptables, "-N", "DOCKER-USER"); err != nil || result.Code != 0 {
		t.Fatalf("create the fixture DOCKER-USER chain: %v %v", result, err)
	}
	published := key.PublicKey()
	policy := &agentv1.MeshDesired{
		ListenPort: fleet.Port, Address: "192.0.2.1/32", PublicKey: published[:],
		Peers: []*agentv1.MeshPeer{
			{ServerId: "peer", Address: "192.0.2.2/32", PublicKey: peer[:], Endpoint: "198.51.100.2:51820", OuterAddress: "198.51.100.2"},
		},
	}
	hasLegacy, err := legacy.legacyGuardAvailable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if hasLegacy {
		if err := legacy.Apply(ctx, policy); err != nil || legacy.guard != guardLegacy || !legacy.guardPresent(ctx) {
			t.Fatalf("install through the legacy agent path: %v, guard %s", err, legacy.guard)
		}
		// Simulate restarting with the saved policy on a kernel without the legacy tables.
		run("iptables-legacy", "-t", "mangle", "-F")
		run("iptables-legacy", "-t", "raw", "-F")
	}
	if err := os.Remove(filepath.Join(sbin, "iptables-legacy")); err != nil {
		t.Fatal(err)
	}
	active := newManager()
	if reason := active.checkCapabilities(ctx); reason != "" {
		t.Fatalf("probe through the agent capability path: %s; nft check: %v", reason,
			active.runNft(ctx, firewall(nil, nil, false, ingressSockets{}, nil), true))
	}
	if hasLegacy {
		err = active.Restore(ctx)
	} else {
		err = active.Apply(ctx, policy)
	}
	if err != nil || active.guard != guardBPF || !active.running || !active.guardPresent(ctx) {
		t.Fatalf("install the mesh through the BPF agent path: %v, guard %s", err, active.guard)
	}
	ping := func() {
		t.Helper()
		// Reset the peer's session after the manager recreates its interface.
		run("ip", "-n", "peer", "link", "set", "wg-peer", "down")
		run("ip", "-n", "peer", "link", "set", "wg-peer", "up")
		run("ip", "netns", "exec", "peer", "ping", "-c", "1", "-W", "4", "192.0.2.1")
	}
	ping()
	checkRepair := func(label string, old [len(guardHooks)]guardLink, changed bool) {
		t.Helper()
		active.repair(ctx)
		if !active.running || !active.guardPresent(ctx) || (active.bpfGuard.links != old) != changed {
			t.Fatalf("%s: running %t, guard %s, reason %s", label, active.running, active.guard, active.probeProblem)
		}
		ping()
	}
	old := active.bpfGuard.links
	run("nft", "flush", "ruleset")
	active.repair(ctx)
	if active.running || !strings.Contains(active.probeProblem, "DOCKER-USER") {
		t.Fatalf("the mesh didn't pause for the missing Docker chain: %s", active.probeProblem)
	}
	if result, err := active.iptablesCommand(ctx, iptables, "-N", "DOCKER-USER"); err != nil || result.Code != 0 {
		t.Fatalf("restore the fixture DOCKER-USER chain: %v %v", result, err)
	}
	active.resetRetry()
	checkRepair("nft flush", old, false)

	output := guardHooks[0]
	pin := filepath.Join(active.bpfGuard.dir, output.name)
	detachGuardTestLink(t, pin)
	ref, err := output.check(active.bpfGuard.dir, nil)
	if err != nil || ref != old[0] || active.guardPresent(ctx) {
		t.Fatalf("a detached, still-pinned link was accepted: %v", err)
	}
	checkRepair("detached link", old, true)

	old = active.bpfGuard.links
	run("ip", "link", "set", fleet.Interface, "alias", "changed")
	checkRepair("changed ownership alias", old, false)
	if _, err := ownedLink(); err != nil {
		t.Fatalf("the agent left its WireGuard link with a foreign alias: %v", err)
	}

	if err := os.Remove(pin); err != nil {
		t.Fatal(err)
	}
	checkRepair("missing pin", old, true)

	old = active.bpfGuard.links
	detachGuardTestLink(t, pin)
	if err := os.Remove(pin); err != nil {
		t.Fatal(err)
	}
	if _, err := output.pin(active.bpfGuard.dir, guardProgram(asm.Instructions{asm.Mov.Imm(asm.R0, nfAccept), asm.Return()})); err != nil {
		t.Fatal(err)
	}
	updated := newManager()
	if err := updated.Restore(ctx); err != nil || !updated.running || updated.bpfGuard.links == old {
		t.Fatalf("restart with changed instructions: %v", err)
	}
	ping()
	// This is the mesh operation the uninstall command runs. Any still-live
	// private workloads must keep both layers of packet policy.
	uninstall := newManager()
	if err := uninstall.WithdrawFleetIngress(ctx); err != nil || !updated.guardPresent(ctx) {
		t.Fatalf("uninstall left the live mesh without its guard: %v", err)
	}
	ping()
	if err := updated.Apply(ctx, &agentv1.MeshDesired{}); err != nil {
		t.Fatalf("stop BPF mesh: %v", err)
	}
	pinDir := active.bpfGuard.dir
	assertNoGuardPins(t, pinDir)

	// An off checkpoint must also clean pins left by an interrupted stop.
	if _, err := installBPFGuard(); err != nil {
		t.Fatal(err)
	}
	if err := newManager().Restore(ctx); err != nil {
		t.Fatalf("restore an off mesh with stale pins: %v", err)
	}
	assertNoGuardPins(t, pinDir)

	if !hasLegacy {
		t.Log("this kernel has no legacy tables for the backend rollback case")
		return
	}
	if err := updated.Apply(ctx, policy); err != nil {
		t.Fatalf("start with BPF again: %v", err)
	}
	enableTool("iptables-legacy")
	downgraded := newManager()
	if err := downgraded.Restore(ctx); err != nil || downgraded.guard != guardLegacy || !downgraded.guardPresent(ctx) {
		t.Fatalf("switch back to legacy: %v, guard %s", err, downgraded.guard)
	}
	assertNoGuardPins(t, pinDir)
	ping()
	if err := downgraded.Apply(ctx, &agentv1.MeshDesired{}); err != nil {
		t.Fatalf("stop legacy mesh: %v", err)
	}
}

func assertNoGuardPins(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the guard pin directory to be gone: %v", err)
	}
}

func detachGuardTestLink(t *testing.T, pin string) {
	t.Helper()
	pinned, err := link.LoadPinnedLink(pin, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	if err := detachGuardLink(pinned); err != nil {
		t.Fatalf("detach fixture BPF link: %v", err)
	}
}

func newGuardTestKey(t *testing.T) wgtypes.Key {
	t.Helper()
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func configureGuardTestWireGuard(name string, key, peer wgtypes.Key, port int, endpoint string, ranges ...string) error {
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer client.Close()
	addr, err := net.ResolveUDPAddr("udp4", endpoint)
	if err != nil {
		return err
	}
	config := wgtypes.PeerConfig{PublicKey: peer, Endpoint: addr, ReplaceAllowedIPs: true}
	for _, subnet := range ranges {
		_, nw, err := net.ParseCIDR(subnet)
		if err != nil {
			return err
		}
		config.AllowedIPs = append(config.AllowedIPs, *nw)
	}
	return client.ConfigureDevice(name, wgtypes.Config{PrivateKey: &key, ListenPort: &port, ReplacePeers: true, Peers: []wgtypes.PeerConfig{config}})
}

func guardTestSocket(fd int, open func() (*net.UDPConn, error)) (*net.UDPConn, error) {
	if fd < 0 {
		return open()
	}
	return netif.InNetwork(fd, open)
}

func assertGuardDatagram(t *testing.T, label string, from, to int, destination string, mark uint32, pass bool) {
	t.Helper()
	listener, err := guardTestSocket(to, func() (*net.UDPConn, error) {
		addr := &net.UDPAddr{IP: net.ParseIP(destination)}
		return net.ListenUDP("udp4", addr)
	})
	if err != nil {
		t.Fatalf("listen for %s: %v", label, err)
	}
	defer listener.Close()
	sender, err := guardTestSocket(from, func() (*net.UDPConn, error) {
		var d net.Dialer
		if mark != 0 {
			d.Control = func(_, _ string, raw syscall.RawConn) error {
				var err error
				return errors.Join(raw.Control(func(fd uintptr) { err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(mark)) }), err)
			}
		}
		conn, err := d.DialContext(t.Context(), "udp4", listener.LocalAddr().String())
		if err != nil {
			return nil, err
		}
		return conn.(*net.UDPConn), nil
	})
	if err != nil {
		t.Fatalf("dial for %s: %v", label, err)
	}
	defer sender.Close()
	attempts := 1
	if pass {
		// A fresh WireGuard handshake or the deferred release of a BPF link
		// can outlast the first send. Keep sending until the path is open.
		attempts = 20
	}
	var buf [16]byte
	var n int
	for range attempts {
		if _, err := sender.Write([]byte("probe")); err != nil && !errors.Is(err, unix.EPERM) {
			t.Fatalf("send %s: %v", label, err)
		}
		if err := listener.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		n, _, err = listener.ReadFromUDP(buf[:])
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
	}
	if pass && (err != nil || string(buf[:n]) != "probe") || !pass && !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s (want delivery %t): read %q, %v", label, pass, buf[:n], err)
	}
}
