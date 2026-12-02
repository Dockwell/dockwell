// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const pathRulesFixtureEnv = "DOCKWELL_PATH_RULES_FIXTURE"

type pathRulesFixture struct {
	Mode string
	Dir  string
}

func TestMeshPathRulesHelper(t *testing.T) {
	raw := os.Getenv(pathRulesFixtureEnv)
	if raw == "" {
		t.Skip("this helper runs inside a private network namespace")
	}
	var f pathRulesFixture
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Dir: f.Dir, Tools: &hosttool.Runner{}}
	switch f.Mode {
	case "server":
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cfgs := make(chan *agentv1.MeshPathProbeConfig, 1)
		cfgs <- &agentv1.MeshPathProbeConfig{
			ExpiresUnix: time.Now().Add(time.Minute).Unix(),
			Peers: []*agentv1.MeshPathProbePeer{
				{ServerId: "a", ReceiveKey: bytes.Repeat([]byte{1}, 32)},
				{ServerId: "b", ReceiveKey: bytes.Repeat([]byte{2}, 32)},
			},
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.RunPathProbes(ctx, cfgs)
		}()
		defer func() { cancel(); <-done }()
		defer pathEchoSocket(t, "udp4", fleet.Port)()
		defer pathEchoSocket(t, "udp6", fleet.Port)()
		for till := time.Now().Add(4 * time.Second); ; {
			if err := exec.CommandContext(t.Context(), "nft", "list", "table", "inet", "dockwell_mesh_probe").Run(); err == nil {
				break
			}
			if time.Now().After(till) {
				t.Fatal("the responder did not install its probe rules")
			}
			time.Sleep(20 * time.Millisecond)
		}
		pathMarkReady(t, f.Dir)
		pathWaitStop(t, f.Dir)
	case "client":
		tupleProbeChecks(t)
	case "other_service":
		defer pathEchoSocket(t, "udp4", fleet.ProbePort)()
		pathMarkReady(t, f.Dir)
		pathWaitStop(t, f.Dir)
	case "lease_client":
		d := pathTestSocket(t, "udp4", "198.51.100.1", "198.51.100.2", 0, fleet.ProbePort)
		defer d.Close()
		body := []byte("other service")
		if _, err := exchangePathPacket(d, body, 200*time.Millisecond); err == nil {
			t.Fatal("the abandoned listener port opened before its lease expired")
		}
		for till := time.Now().Add(7 * time.Second); ; {
			if reply, err := exchangePathPacket(d, body, 200*time.Millisecond); err == nil && bytes.Equal(reply, body) {
				break
			}
			if time.Now().After(till) {
				t.Fatal("the abandoned input rule still blocked another service")
			}
		}
	case "restore":
		if err := m.Restore(t.Context()); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown namespace mode %q", f.Mode)
	}
}

func pathMarkReady(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func pathWaitStop(t *testing.T, dir string) {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
			return
		}
		if time.Now().After(until) {
			t.Fatal("the namespace test did not stop the helper")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func pathEchoSocket(t *testing.T, family string, port int) func() {
	t.Helper()
	socket, err := net.ListenUDP(family, &net.UDPAddr{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		var buf [1500]byte
		for {
			n, from, err := socket.ReadFromUDPAddrPort(buf[:])
			if err != nil {
				return
			}
			_, _ = socket.WriteToUDPAddrPort(buf[:n], from)
		}
	}()
	return func() { _ = socket.Close() }
}

func pathTestSocket(t *testing.T, family, from, to string, src, dst uint16) *net.UDPConn {
	t.Helper()
	x := netip.AddrPortFrom(netip.MustParseAddr(from), src)
	y := netip.AddrPortFrom(netip.MustParseAddr(to), dst)
	conn, err := net.DialUDP(family, net.UDPAddrFromAddrPort(x), net.UDPAddrFromAddrPort(y))
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func exchangePathPacket(conn *net.UDPConn, body []byte, timeout time.Duration) ([]byte, error) {
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	if _, err := conn.Write(body); err != nil {
		return nil, err
	}
	data := make([]byte, 1500)
	n, err := conn.Read(data)
	return data[:n], err
}

func tupleProbeChecks(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	other := bytes.Repeat([]byte{2}, 32)
	for _, tc := range []struct{ family, initial, alternative, destination string }{
		{"udp4", "198.51.100.1", "198.51.100.3", "198.51.100.2"},
		{"udp6", "2001:db8:1::1", "2001:db8:2::1", "2001:db8:1::2"},
	} {
		for i, src := range []uint16{fleet.Port, fleet.TransitPort} {
			conn := pathTestSocket(t, tc.family, tc.initial, tc.destination, src, fleet.Port)
			// A WireGuard initiation has message type 1 and a 148-byte payload.
			wireguard := make([]byte, 148)
			wireguard[0] = 1
			req := pathRequest(key)
			order := [][]byte{wireguard, req[:]}
			if i == 1 {
				order[0], order[1] = order[1], order[0]
			}
			for _, packet := range order {
				reply, err := exchangePathPacket(conn, packet, time.Second)
				if err != nil {
					t.Fatalf("%s reused tuple, source port %d: %v", tc.family, src, err)
				}
				if bytes.Equal(packet, wireguard) {
					if !bytes.Equal(reply, wireguard) {
						t.Fatal("the probe stole a WireGuard packet")
					}
				} else if source := readPathReply(req[:], reply, key); !source.IsValid() {
					t.Fatal("an existing WireGuard flow stole the authenticated probe")
				}
			}
			_ = conn.Close()
		}
		flood := pathTestSocket(t, tc.family, tc.initial, tc.destination, 0, fleet.Port)
		forged := pathRequest(bytes.Repeat([]byte{3}, 32))
		for range 400 {
			if _, err := flood.Write(forged[:]); err != nil {
				t.Fatal(err)
			}
		}
		_ = flood.Close()
		valid := pathTestSocket(t, tc.family, tc.alternative, tc.destination, 0, fleet.Port)
		req := pathRequest(other)
		reply, err := exchangePathPacket(valid, req[:], time.Second)
		_ = valid.Close()
		if err != nil || !readPathReply(req[:], reply, other).IsValid() {
			t.Fatalf("%s: one source exhausted another source's probe budget: %v", tc.family, err)
		}
	}
}

func TestMeshProbeRulesIsolateTuplesAndExpire(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 and run with root and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ip := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ip %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	a, b := fmt.Sprintf("dw-path-rule-a-%d", os.Getpid()), fmt.Sprintf("dw-path-rule-b-%d", os.Getpid())
	for _, ns := range []string{a, b} {
		ip("netns", "add", ns)
		t.Cleanup(func() {
			if out, err := exec.Command("ip", "netns", "delete", ns).CombinedOutput(); err != nil {
				t.Errorf("remove namespace: %v: %s", err, out)
			}
		})
	}
	ip("link", "add", "probe0", "netns", a, "type", "veth", "peer", "name", "probe0", "netns", b)
	for i, ns := range []string{a, b} {
		ip("-n", ns, "link", "set", "probe0", "up")
		ip("-n", ns, "addr", "add", fmt.Sprintf("198.51.100.%d/24", i+1), "dev", "probe0")
		ip("-n", ns, "-6", "addr", "add", fmt.Sprintf("2001:db8:1::%d/64", i+1), "dev", "probe0", "nodad")
		ip("-n", ns, "-6", "addr", "add", fmt.Sprintf("2001:db8:2::%d/64", i+1), "dev", "probe0", "nodad")
	}
	ip("-n", a, "addr", "add", "198.51.100.3/24", "dev", "probe0")
	child := func(ns, mode, dir string) *exec.Cmd {
		t.Helper()
		raw, err := json.Marshal(pathRulesFixture{Mode: mode, Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, exe, "-test.run=^TestMeshPathRulesHelper$")
		cmd.Env = append(os.Environ(), pathRulesFixtureEnv+"="+string(raw))
		return cmd
	}
	start := func(mode string) func(bool) {
		t.Helper()
		dir := t.TempDir()
		cmd := child(b, mode, dir)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		for deadline := time.Now().Add(6 * time.Second); deadline.After(time.Now()); {
			if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
				return func(crash bool) {
					t.Helper()
					if crash {
						if err := cmd.Process.Kill(); err != nil {
							t.Fatalf("kill %s: %v", mode, err)
						}
						if err := <-done; err == nil {
							t.Fatalf("%s exited before the abrupt stop", mode)
						}
					} else {
						if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
							t.Fatal(err)
						}
						if err := <-done; err != nil {
							t.Fatalf("%s exited: %v: %s", mode, err, &output)
						}
					}
				}
			}
			select {
			case err := <-done:
				t.Fatalf("%s exited before readiness: %v: %s", mode, err, &output)
			case <-time.After(20 * time.Millisecond):
			}
		}
		t.Fatalf("%s failed to start", mode)
		return nil
	}
	run := func(ns, mode, dir string) {
		t.Helper()
		if out, err := child(ns, mode, dir).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", mode, err, out)
		}
	}
	assertNoTable := func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", b, "nft", "list", "table", "inet", "dockwell_mesh_probe")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "No such file") {
			t.Fatalf("stale table was not removed: %v: %s", err, out)
		}
	}

	stop := start("server")
	pathNamespaceNFT(ctx, t, a, pathRules([]string{"ipv4", "ipv6"}, pathLease))
	run(a, "client", t.TempDir())
	chain := ip("netns", "exec", b, "nft", "list", "chain", "inet", "dockwell_mesh_probe", "input")
	for _, set := range []string{"sources4", "sources6"} {
		if !regexp.MustCompile("@" + set + ".*counter packets [1-9]").MatchString(chain) {
			t.Fatalf("the source bucket did not drop traffic: %s", chain)
		}
	}

	pathNamespaceNFT(ctx, t, b, pathRules([]string{"ipv4", "ipv6"}, 4*time.Second))
	stop(true)
	stopService := start("other_service")
	run(a, "lease_client", t.TempDir())
	stopService(false)
	run(b, "restore", t.TempDir())
	assertNoTable()

	stop = start("server")
	stop(false)
	assertNoTable()
}
