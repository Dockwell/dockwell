// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/dockwell/dockwell/internal/netif"
)

const shadowTestMTU = 1420

// shadowTestHost is a network namespace standing in for one server's host.
type shadowTestHost struct {
	name, underlay, dataDir string
	address                 netip.Addr
	// ports is the host's ip_local_port_range. Each host gets its own, so a
	// port inside it shows which namespace bound the socket.
	ports [2]int
	fd    int
}

func TestShadowTunnelLeavesHostUntouchedOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 and run as root with network administration access")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	t.Logf("kernel %s", strings.TrimSpace(string(meshTrialCommand(ctx, t, "", "uname", "-r"))))

	watchShadowLinks(t, "the test's own namespace", -1, func(l netlink.Link) bool {
		return l.Type() != "wireguard" && !strings.HasPrefix(l.Attrs().Name, shadowInterface)
	})
	a, b := shadowTestHosts(ctx, t)
	for _, h := range []shadowTestHost{a, b} {
		watchShadowLinks(t, h.name, h.fd, func(l netlink.Link) bool {
			name := l.Attrs().Name
			return name == "lo" || name == "wan0"
		})
	}
	beforeA, beforeB := a.snapshot(ctx, t), b.snapshot(ctx, t)

	t.Run("two shadows", func(t *testing.T) {
		x, xkey := a.open(t)
		y, ykey := b.open(t)
		a.checkListener(ctx, t, x.ListenPort(), os.Getpid(), x.Thread())
		b.checkListener(ctx, t, y.ListenPort(), os.Getpid(), y.Thread())
		t.Logf("inside %s's shadow: %s", a.name, meshTrialCommand(ctx, t, "", "nsenter", shadowNamespaceArg(os.Getpid(), x.Thread()),
			"--", "ip", "-d", "address", "show"))
		a.connect(t, x, b, y.ListenPort(), ykey)
		b.connect(t, y, a, x.ListenPort(), xkey)
		for _, leg := range []struct {
			from, to shadowTestHost
			tunnel   *shadowTunnel
		}{{a, b, x}, {b, a, y}} {
			// 1392 bytes of ICMP data, 8 of ICMP and 20 of IPv4 header fill
			// the 1420-byte MTU exactly, with DF set.
			out := meshTrialCommand(ctx, t, "", "nsenter", shadowNamespaceArg(os.Getpid(), leg.tunnel.Thread()),
				"--", "ping", "-4", "-n", "-M", "do", "-s", "1392", "-c", "1", "-W", "3", leg.to.address.String())
			t.Logf("%s to %s, 1420 IPv4 bytes with DF: %s", leg.from.name, leg.to.name, out)
			leg.from.checkHandshake(t, leg.tunnel)
		}
		if err := errors.Join(x.Close(), y.Close()); err != nil {
			t.Fatal(err)
		}
		a.requirePortGone(ctx, t, x.ListenPort(), time.Now())
		b.requirePortGone(ctx, t, y.ListenPort(), time.Now())
		a.checkSnapshot(ctx, t, beforeA)
		b.checkSnapshot(ctx, t, beforeB)
	})

	t.Run("agent killed", func(t *testing.T) {
		proc := a.startAgent(ctx, t)
		a.checkListener(ctx, t, proc.port, proc.cmd.Process.Pid, proc.tid)
		a.checkDataFiles(t, proc.cmd.Process.Pid)
		killed := proc.kill(t)
		a.requirePortGone(ctx, t, proc.port, killed)
		a.checkSnapshot(ctx, t, beforeA)
		b.checkSnapshot(ctx, t, beforeB)
	})

	t.Run("agent killed during fork", func(t *testing.T) {
		a.checkPreExecChild(ctx, t)
		a.checkSnapshot(ctx, t, beforeA)
		b.checkSnapshot(ctx, t, beforeB)
	})
}

func shadowTestHosts(ctx context.Context, t *testing.T) (shadowTestHost, shadowTestHost) {
	t.Helper()
	a := shadowTestHost{
		name: fmt.Sprintf("dw-shadow-a-%d", os.Getpid()), dataDir: t.TempDir(), ports: [2]int{41000, 41099},
		underlay: "198.51.100.1", address: netip.MustParseAddr("192.0.2.1"),
	}
	b := shadowTestHost{
		name: fmt.Sprintf("dw-shadow-b-%d", os.Getpid()), dataDir: t.TempDir(), ports: [2]int{42000, 42099},
		underlay: "198.51.100.2", address: netip.MustParseAddr("192.0.2.2"),
	}
	for _, host := range []*shadowTestHost{&a, &b} {
		meshTrialCommand(ctx, t, "", "ip", "netns", "add", host.name)
		t.Cleanup(func() {
			out, err := exec.Command("ip", "netns", "delete", host.name).CombinedOutput()
			if err != nil {
				t.Errorf("delete test namespace %s: %v: %s", host.name, err, out)
			}
		})
		fd, err := unix.Open("/run/netns/"+host.name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		host.fd = fd
		t.Cleanup(func() { _ = unix.Close(fd) })
	}
	// The two hosts are separate namespaces, so the outer packets really
	// cross the veth instead of being delivered locally.
	meshTrialCommand(ctx, t, "", "ip", "link", "add", "wan0", "netns", a.name,
		"type", "veth", "peer", "name", "wan0", "netns", b.name)
	for _, host := range []shadowTestHost{a, b} {
		meshTrialCommand(ctx, t, host.name, "sysctl", "-q", "-w",
			fmt.Sprintf("net.ipv4.ip_local_port_range=%d %d", host.ports[0], host.ports[1]))
		meshTrialCommand(ctx, t, host.name, "ip", "link", "set", "lo", "up")
		meshTrialCommand(ctx, t, host.name, "ip", "link", "set", "wan0", "addrgenmode", "none")
		meshTrialCommand(ctx, t, host.name, "ip", "address", "add", host.underlay+"/30", "dev", "wan0")
		meshTrialCommand(ctx, t, host.name, "ip", "link", "set", "wan0", "up")
	}
	// A veth end reports NO-CARRIER until its peer is up, and linkwatch can
	// take up to a second to move operstate after that. Snapshots taken
	// earlier would differ from every later one.
	for _, host := range []shadowTestHost{a, b} {
		host.waitCarrier(ctx, t)
	}
	return a, b
}

func (h shadowTestHost) waitCarrier(ctx context.Context, t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		line := string(meshTrialCommand(ctx, t, h.name, "ip", "-o", "link", "show", "wan0"))
		if strings.Contains(line, "LOWER_UP") && !strings.Contains(line, "NO-CARRIER") && strings.Contains(line, " state UP ") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("wan0 in %s has no carrier after 10s: %s", h.name, line)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (h shadowTestHost) open(t *testing.T) (*shadowTunnel, wgtypes.Key) {
	t.Helper()
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key[:])
	// Open from the stand-in host namespace, as the agent opens from its own.
	tunnel, err := netif.InNetwork(h.fd, func() (*shadowTunnel, error) {
		return openShadow(h.address, shadowTestMTU, &key)
	})
	if err != nil {
		t.Fatalf("open a shadow from %s: %v", h.name, err)
	}
	t.Cleanup(func() { _ = tunnel.Close() })
	return tunnel, key.PublicKey()
}

// connect adds the peer and its /32 route inside the shadow. The test wires
// the shadows directly; steering is left out.
func (h shadowTestHost) connect(t *testing.T, tunnel *shadowTunnel, peer shadowTestHost, port int, key wgtypes.Key) {
	t.Helper()
	_, err := shadowDo(tunnel, func() (struct{}, error) {
		var done struct{}
		link, err := netlink.LinkByName(shadowInterface)
		if err != nil {
			return done, err
		}
		dst := &net.IPNet{IP: net.IP(peer.address.AsSlice()), Mask: net.CIDRMask(32, 32)}
		client, err := wgctrl.New()
		if err != nil {
			return done, err
		}
		defer client.Close()
		err = client.ConfigureDevice(shadowInterface, wgtypes.Config{
			Peers: []wgtypes.PeerConfig{{
				PublicKey:  key,
				Endpoint:   &net.UDPAddr{IP: net.ParseIP(peer.underlay), Port: port},
				AllowedIPs: []net.IPNet{*dst},
			}},
		})
		if err != nil {
			return done, err
		}
		return done, netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: dst, Scope: netlink.SCOPE_LINK})
	})
	if err != nil {
		t.Fatalf("connect the shadow from %s to %s: %v", h.name, peer.name, err)
	}
}

func (h shadowTestHost) checkHandshake(t *testing.T, tunnel *shadowTunnel) {
	t.Helper()
	device, err := shadowDo(tunnel, func() (*wgtypes.Device, error) {
		client, err := wgctrl.New()
		if err != nil {
			return nil, err
		}
		defer client.Close()
		return client.Device(shadowInterface)
	})
	if err != nil {
		t.Fatalf("read WireGuard peers in %s's shadow: %v", h.name, err)
	}
	peers := device.Peers
	if len(peers) != 1 || peers[0].LastHandshakeTime.IsZero() || peers[0].TransmitBytes == 0 || peers[0].ReceiveBytes == 0 {
		t.Fatalf("%s's shadow did not report a WireGuard handshake and traffic: port %d, peers %+v", h.name, device.ListenPort, peers)
	}
	t.Logf("%s's shadow handshook at %s and carried %d bytes out, %d in", h.name,
		peers[0].LastHandshakeTime.Format(time.RFC3339Nano), peers[0].TransmitBytes, peers[0].ReceiveBytes)
}

// shadowNamespaceArg names the namespace through the thread that holds it.
func shadowNamespaceArg(pid, thread int) string {
	return "--net=" + shadowNamespacePath(pid, thread)
}

func shadowNamespacePath(pid, thread int) string {
	return fmt.Sprintf("/proc/%d/task/%d/ns/net", pid, thread)
}

// checkListener proves the UDP socket is in the host namespace, not the
// shadow, and that the host's own port range chose it.
func (h shadowTestHost) checkListener(ctx context.Context, t *testing.T, port, pid, thread int) {
	t.Helper()
	hostUDP := meshTrialCommand(ctx, t, h.name, "ss", "-H", "-u", "-a", "-n")
	if !shadowHasPort(hostUDP, port) {
		t.Fatalf("%s has no UDP socket on the WireGuard port %d; its sockets:\n%s", h.name, port, hostUDP)
	}
	if port < h.ports[0] || port > h.ports[1] {
		t.Errorf("UDP %d is outside %s's port range %d-%d; another namespace chose it", port, h.name, h.ports[0], h.ports[1])
	}
	ns := shadowNamespaceArg(pid, thread)
	if out := meshTrialCommand(ctx, t, "", "nsenter", ns, "--", "ss", "-H", "-u", "-a", "-n"); strings.TrimSpace(string(out)) != "" {
		t.Fatalf("the shadow namespace has UDP sockets of its own:\n%s", out)
	}
	t.Logf("%s holds the kernel-chosen UDP port %d:\n%s", h.name, port, hostUDP)
}

func (h shadowTestHost) hasPort(ctx context.Context, t *testing.T, port int) bool {
	t.Helper()
	return shadowHasPort(meshTrialCommand(ctx, t, h.name, "ss", "-H", "-u", "-a", "-n"), port)
}

func shadowHasPort(out []byte, port int) bool {
	want := strconv.Itoa(port)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 {
			if _, local, err := net.SplitHostPort(fields[3]); err == nil && local == want {
				return true
			}
		}
	}
	return false
}

// waitPortGone reports whether the port closed within a second of since.
func (h shadowTestHost) waitPortGone(ctx context.Context, t *testing.T, port int, since time.Time) (time.Duration, bool) {
	t.Helper()
	for h.hasPort(ctx, t, port) {
		if time.Since(since) > time.Second {
			return time.Since(since), false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return time.Since(since), true
}

func (h shadowTestHost) requirePortGone(ctx context.Context, t *testing.T, port int, since time.Time) {
	t.Helper()
	took, gone := h.waitPortGone(ctx, t, port, since)
	if !gone {
		t.Fatalf("%s still has UDP %d %s after release:\n%s", h.name, port, took,
			meshTrialCommand(ctx, t, h.name, "ss", "-H", "-u", "-a", "-n"))
	}
	t.Logf("%s's UDP %d closed within %s", h.name, port, took)
}

// iptablesCounters are the [packets:bytes] on chain policy lines, which move
// with the tunnel's outer traffic even when no rule changes.
var iptablesCounters = regexp.MustCompile(`\[\d+:\d+\]`)

func (h shadowTestHost) snapshot(ctx context.Context, t *testing.T) map[string]string {
	t.Helper()
	snapshot := map[string]string{"links, addresses, routes, rules, UDP listeners, nft and iptables": trialHostSnapshot(ctx, t, h.name)}
	for _, cmd := range []string{"iptables-legacy-save", "ip6tables-legacy-save"} {
		raw := meshTrialCommand(ctx, t, h.name, cmd)
		var rules strings.Builder
		for line := range strings.SplitSeq(string(raw), "\n") {
			// The save commands stamp the time even when nothing changed.
			if !strings.HasPrefix(line, "# Generated by ") && !strings.HasPrefix(line, "# Completed on ") {
				rules.WriteString(iptablesCounters.ReplaceAllString(line, "") + "\n")
			}
		}
		snapshot[cmd] = rules.String()
	}
	var entries []string
	if err := filepath.WalkDir(h.dataDir, func(path string, _ fs.DirEntry, err error) error {
		entries = append(entries, path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snapshot["data folder entries"] = strings.Join(entries, "\n")
	h.checkDataFiles(t, os.Getpid())
	return snapshot
}

func (h shadowTestHost) checkDataFiles(t *testing.T, pid int) {
	t.Helper()
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	fds, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join(dir, fd.Name()))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if target == h.dataDir || strings.HasPrefix(target, h.dataDir+string(os.PathSeparator)) {
			t.Errorf("process %d has a file in the data folder open on fd %s: %s", pid, fd.Name(), target)
		}
	}
}

func (h shadowTestHost) checkSnapshot(ctx context.Context, t *testing.T, before map[string]string) {
	t.Helper()
	after := h.snapshot(ctx, t)
	for _, section := range slices.Sorted(maps.Keys(before)) {
		if before[section] != after[section] {
			t.Errorf("%s changed its %s\nbefore:\n%s\nafter:\n%s", h.name, section, before[section], after[section])
		}
	}
}

// watchShadowLinks reports every link that appears in or leaves a namespace
// for the whole test, unless allowed. fd -1 watches the test's own namespace.
// At the end it sends a dump on the same socket and reads up to its DONE,
// so events queued just before the end are seen too.
func watchShadowLinks(t *testing.T, label string, fd int, allowed func(netlink.Link) bool) {
	t.Helper()
	subscribe := func() (*nl.NetlinkSocket, error) { return nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_LINK) }
	var sock *nl.NetlinkSocket
	var err error
	if fd < 0 {
		sock, err = subscribe()
	} else {
		sock, err = netif.InNetwork(fd, subscribe)
	}
	if err != nil {
		t.Fatalf("subscribe to link changes in %s: %v", label, err)
	}
	t.Cleanup(sock.Close)
	timeout := unix.NsecToTimeval(int64(2 * time.Second))
	if err := sock.SetReceiveTimeout(&timeout); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		req := nl.NewNetlinkRequest(unix.RTM_GETLINK, unix.NLM_F_DUMP)
		req.AddData(nl.NewIfInfomsg(unix.AF_UNSPEC))
		if err := sock.Send(req); err != nil {
			t.Errorf("send the link barrier in %s: %v", label, err)
			return
		}
		events := 0
		for {
			messages, from, err := sock.Receive()
			if err != nil {
				t.Errorf("read link changes in %s after %d events: %v", label, events, err)
				return
			}
			if from.Pid != nl.PidKernel {
				continue
			}
			for _, msg := range messages {
				switch {
				case msg.Header.Type == unix.NLMSG_ERROR || msg.Header.Type == unix.NLMSG_OVERRUN:
					t.Errorf("the link monitor in %s lost events: %+v", label, msg.Header)
					return
				case msg.Header.Type == unix.NLMSG_DONE && msg.Header.Seq == req.Seq:
					t.Logf("link monitor in %s: %d changes, none unexpected unless reported above", label, events)
					return
				case msg.Header.Seq == req.Seq:
					// The dump itself lists what exists now, not what appeared.
					continue
				case msg.Header.Type != unix.RTM_NEWLINK && msg.Header.Type != unix.RTM_DELLINK:
					continue
				}
				events++
				header := unix.NlMsghdr(msg.Header)
				link, err := netlink.LinkDeserialize(&header, msg.Data)
				if err != nil {
					t.Errorf("decode a link change in %s: %v", label, err)
					continue
				}
				if !allowed(link) {
					t.Errorf("link %s (index %d, kind %s) appeared in %s, netlink message %d", link.Attrs().Name,
						link.Attrs().Index, link.Type(), label, msg.Header.Type)
				}
			}
		}
	})
}
