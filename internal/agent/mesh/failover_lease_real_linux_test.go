// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package mesh

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/netif"
)

// TestDatabaseFailoverLeaseGuardOnRealKernel proves that Layer 2 nftables
// expiring lease sets pass real TCP traffic while a lease is active and drop
// both already-established TCP connections and new connections across routed
// (inet forward), same-bridge without br_netfilter (bridge forward), and host
// (inet output/input) paths once the kernel timeout expires or DropActive runs.
func TestDatabaseFailoverLeaseGuardOnRealKernel(t *testing.T) {
	if !enterGuardTestNamespace(t) {
		return
	}
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft binary not found")
	}
	if err := unix.Mount("tmpfs", "/run", "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	run("ip", "link", "set", "lo", "up")
	run("sysctl", "-qw", "net.ipv4.ip_forward=1",
		"net.ipv4.conf.all.rp_filter=0", "net.ipv4.conf.default.rp_filter=0")
	// Disable br_netfilter if loaded so the same-bridge client genuinely exercises
	// the bridge-family forward hook rather than inet forward.
	_ = exec.CommandContext(ctx, "sysctl", "-qw",
		"net.bridge.bridge-nf-call-iptables=0", "net.bridge.bridge-nf-call-arptables=0").Run()

	// Host bridge simulating Docker's environment bridge for the primary database.
	run("ip", "link", "add", "br-db", "type", "bridge")
	run("ip", "addr", "add", "10.112.1.1/26", "dev", "br-db")
	run("ip", "link", "set", "br-db", "up")

	openNS := func(name string) int {
		t.Helper()
		run("ip", "netns", "add", name)
		t.Cleanup(func() { _ = exec.Command("ip", "netns", "delete", name).Run() })
		run("ip", "-n", name, "link", "set", "lo", "up")
		fd, err := unix.Open("/run/netns/"+name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}

	addBridgedPeer := func(name, hostDev, cidr string) int {
		t.Helper()
		fd := openNS(name)
		run("ip", "link", "add", hostDev, "type", "veth", "peer", "name", "eth0", "netns", name)
		run("ip", "link", "set", hostDev, "master", "br-db", "up")
		run("ip", "-n", name, "addr", "add", cidr, "dev", "eth0")
		run("ip", "-n", name, "link", "set", "eth0", "up")
		run("ip", "-n", name, "route", "add", "default", "via", "10.112.1.1")
		return fd
	}

	const dbIP = "10.112.1.10"
	const dbPort = uint32(5432)
	const dbAddr = "10.112.1.10:5432"

	dbFD := addBridgedPeer("db", "veth-db", dbIP+"/26")
	sameBridgeFD := addBridgedPeer("samebridge", "veth-sb", "10.112.1.11/26")

	remoteFD := openNS("remote")
	run("ip", "link", "add", "veth-rem", "type", "veth", "peer", "name", "eth0", "netns", "remote")
	run("ip", "addr", "add", "192.0.2.1/30", "dev", "veth-rem")
	run("ip", "link", "set", "veth-rem", "up")
	run("ip", "-n", "remote", "addr", "add", "192.0.2.2/30", "dev", "eth0")
	run("ip", "-n", "remote", "link", "set", "eth0", "up")
	run("ip", "-n", "remote", "route", "add", "10.112.1.0/26", "via", "192.0.2.1")

	// Start an echo server inside the database container's namespace.
	ln, err := netif.InNetwork(dbFD, func() (net.Listener, error) {
		return net.Listen("tcp4", dbAddr)
	})
	if err != nil {
		t.Fatalf("listen in db netns: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if _, err := io.WriteString(conn, line); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	dialIn := func(fd int, timeout time.Duration) (net.Conn, error) {
		if fd < 0 {
			return net.DialTimeout("tcp4", dbAddr, timeout)
		}
		return netif.InNetwork(fd, func() (net.Conn, error) {
			return net.DialTimeout("tcp4", dbAddr, timeout)
		})
	}
	echo := func(c net.Conn, msg string, timeout time.Duration) error {
		if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
		if _, err := io.WriteString(c, msg+"\n"); err != nil {
			return err
		}
		buf := make([]byte, len(msg)+1)
		if _, err := io.ReadFull(c, buf); err != nil {
			return err
		}
		if string(buf) != msg+"\n" {
			return fmt.Errorf("got %q, want %q", string(buf), msg+"\n")
		}
		return nil
	}

	tools := &hosttool.Runner{}
	guard := &KernelLeaseGuard{Tools: tools}
	if err := guard.Probe(ctx); err != nil {
		t.Fatalf("guard.Probe: %v", err)
	}
	if err := guard.Guard(ctx, dbIP, dbPort, 2*time.Second); err != nil {
		t.Fatalf("guard.Guard: %v", err)
	}

	listTable := func(family string) string {
		t.Helper()
		res, err := tools.Run(ctx, nftables.Tool, 5*time.Second, nil, "list", "table", family, "dockwell_db_lease")
		if err != nil {
			t.Fatalf("nft list %s: %v", family, err)
		}
		if res.Code != 0 {
			t.Fatalf("nft list %s: %v", family, hosttool.Fail("nft", res))
		}
		return string(res.Out)
	}
	for _, fam := range []string{"inet", "bridge"} {
		if out := listTable(fam); !strings.Contains(out, "10.112.1.10 . 5432") {
			t.Fatalf("%s table missing guarded tuple:\n%s", fam, out)
		}
	}

	// 1. Active lease: routed (inet forward), same-bridge (bridge forward), and
	// host (inet output/input) TCP connections all succeed and exchange traffic.
	type clientPath struct {
		name string
		fd   int
		conn net.Conn
	}
	paths := []*clientPath{
		{name: "routed-inet", fd: remoteFD},
		{name: "same-bridge", fd: sameBridgeFD},
		{name: "host-output", fd: -1},
	}
	for _, p := range paths {
		c, err := dialIn(p.fd, 2*time.Second)
		if err != nil {
			t.Fatalf("%s dial under active lease failed: %v", p.name, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if err := echo(c, "active", time.Second); err != nil {
			t.Fatalf("%s echo under active lease failed: %v", p.name, err)
		}
		p.conn = c
	}

	// 2. Refresh resets the kernel timeout atomically without breaking established TCP connections.
	if err := guard.Refresh(ctx, dbIP, dbPort, 1500*time.Millisecond); err != nil {
		t.Fatalf("guard.Refresh: %v", err)
	}
	for _, p := range paths {
		if err := echo(p.conn, "refreshed", time.Second); err != nil {
			t.Fatalf("%s established connection broke across refresh: %v", p.name, err)
		}
	}

	// 3. Wait past 1.5 s without refreshing (simulates SIGKILLed agent): kernel
	// expires @active automatically and drops BOTH already-established and new TCP traffic!
	time.Sleep(2200 * time.Millisecond)
	for _, fam := range []string{"inet", "bridge"} {
		out := listTable(fam)
		activeIdx := strings.Index(out, "set active {")
		if activeIdx < 0 {
			t.Fatalf("%s table missing active set:\n%s", fam, out)
		}
		activeBlock := out[activeIdx:]
		if end := strings.Index(activeBlock, "}"); end > 0 {
			activeBlock = activeBlock[:end]
		}
		if strings.Contains(activeBlock, "10.112.1.10 . 5432") {
			t.Fatalf("%s active element did not expire:\n%s", fam, out)
		}
	}
	for _, p := range paths {
		if err := echo(p.conn, "must-drop-established", 400*time.Millisecond); err == nil {
			t.Fatalf("%s established TCP connection still passed packets after kernel lease expiry", p.name)
		}
		if c, err := dialIn(p.fd, 400*time.Millisecond); err == nil {
			_ = c.Close()
			t.Fatalf("%s new TCP connection succeeded after kernel lease expiry", p.name)
		}
	}

	// 4. Refreshing restores connectivity; DropActive cuts it immediately before TTL.
	if err := guard.Refresh(ctx, dbIP, dbPort, 5*time.Second); err != nil {
		t.Fatalf("guard.Refresh recovery: %v", err)
	}
	recovered := make([]net.Conn, 0, len(paths))
	for _, p := range paths {
		c, err := dialIn(p.fd, 2*time.Second)
		if err != nil {
			t.Fatalf("%s dial after recovery refresh failed: %v", p.name, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if err := echo(c, "recovered", time.Second); err != nil {
			t.Fatalf("%s echo after recovery refresh failed: %v", p.name, err)
		}
		recovered = append(recovered, c)
	}
	if err := guard.DropActive(ctx, dbIP, dbPort); err != nil {
		t.Fatalf("guard.DropActive: %v", err)
	}
	for i, p := range paths {
		if err := echo(recovered[i], "must-drop-immediate", 400*time.Millisecond); err == nil {
			t.Fatalf("%s established TCP connection still passed packets after DropActive", p.name)
		}
	}

	// 5. Unguard tears down tables and restores normal traffic.
	if err := guard.Unguard(ctx, dbIP, dbPort); err != nil {
		t.Fatalf("guard.Unguard: %v", err)
	}
	for _, p := range paths {
		c, err := dialIn(p.fd, 2*time.Second)
		if err != nil {
			t.Fatalf("%s dial after Unguard failed: %v", p.name, err)
		}
		if err := echo(c, "unguarded", time.Second); err != nil {
			_ = c.Close()
			t.Fatalf("%s echo after Unguard failed: %v", p.name, err)
		}
		_ = c.Close()
	}
}
