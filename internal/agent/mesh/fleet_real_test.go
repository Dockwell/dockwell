// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress/fleetaddr"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Fleet ingress over the private network on two real Docker hosts with kernel
// WireGuard (ADR 0120, the review's M8): real Caddy on server A, in a cgroup of its
// own as its container is, sends a domain's requests to two replicas on server B
// over the paths the agent opens. Nothing else of A can use those paths: a process on
// A's own network, a container on A of another environment, a `network_mode: host`
// container with Docker's default capabilities that marks its socket as the probes
// once were (N8), A's Caddy to another port or another environment's container on
// B. The agent's probe, from the agent's cgroup, can. Caddy's cgroup made again
// under its name is let through once the rules load again (N9). A replica drained
// from Caddy under load, then stopped, fails no request, and taking the paths away
// closes them.
// cgroupRoot is where cgroup v2 is mounted.
const cgroupRoot = "/sys/fs/cgroup"

// markDial sets a mark on a TCP socket, as CAP_NET_RAW lets a container since Linux
// 5.17, and dials. It says whether each worked.
const markDial = `package main

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"time"
)

func main() {
	marked := "denied"
	d := net.Dialer{Timeout: 2 * time.Second, Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) {
			if syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_MARK, 0x400) == nil {
				marked = "ok"
			}
		})
	}}
	dialed := "ok"
	if conn, err := d.Dial("tcp", os.Args[1]); err != nil {
		dialed = "failed"
	} else {
		_ = conn.Close()
	}
	fmt.Printf("mark=%s dial=%s\n", marked, dialed)
}
`

func TestFleetIngressPathsOnRealDocker(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run in Docker with NET_ADMIN")
	}
	caddyBin := os.Getenv("DOCKWELL_TEST_CADDY")
	if caddyBin == "" {
		t.Skip("set DOCKWELL_TEST_CADDY to a Caddy binary; scripts/ingress-tools.sh fetches one")
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	in := func(pid string, args ...string) string {
		t.Helper()
		return run("nsenter", append([]string{"-t", pid, "-n", "--"}, args...)...)
	}
	tryIn := func(pid string, args ...string) error {
		return exec.CommandContext(t.Context(), "nsenter", append([]string{"-t", pid, "-n", "--"}, args...)...).Run()
	}
	d := func(args ...string) string {
		t.Helper()
		return run("docker", args...)
	}
	wan := d("network", "create", "--subnet", "203.0.113.0/24", "dockwell-fleet-ingress-test")
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", wan).Run() })
	node := func(ip string) dockerNode {
		t.Helper()
		top := t.TempDir()
		c := d("run", "-d", "--network", wan, "--ip", ip, "--privileged", "--cgroupns=private",
			"--sysctl", "net.ipv4.ip_forward=1", "--entrypoint", "", "-v", top+":/dw", dockerFixtureImage, "sleep", "infinity")
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", c).Run() })
		d("exec", c, "sh", "-ec", "ln -sf \"$(command -v iptables-nft)\" /usr/local/bin/iptables")
		return dockerNode{id: c, pid: d("inspect", "-f", "{{.State.Pid}}", c), dir: filepath.Join(top, "agent"), socket: filepath.Join(top, "docker.sock")}
	}
	a, b := node("203.0.113.10"), node("203.0.113.11")
	daemon := func(n dockerNode) *docker.Client {
		t.Helper()
		d("exec", "-d", n.id, "sh", "-ec",
			"exec /usr/local/bin/dind dockerd --host=unix:///dw/docker.sock --pidfile=/dw/dockerd.pid --storage-driver=vfs >/dw/dockerd.log 2>&1")
		client := docker.New(n.socket)
		for until := time.Now().Add(30 * time.Second); client.Ping(t.Context()) != nil; {
			if time.Now().After(until) {
				logs, _ := os.ReadFile(filepath.Join(filepath.Dir(n.socket), "dockerd.log"))
				t.Fatalf("nested Docker did not start\n%s", logs)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return client
	}
	ca, cb := daemon(a), daemon(b)
	image := filepath.Join(t.TempDir(), "busybox.tar")
	d("save", "-o", image, "busybox:1.37")
	for _, n := range []dockerNode{a, b} {
		d("--host=unix://"+n.socket, "load", "-i", image)
	}

	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 2)
	hostRange, pool, _ := fleet.Ranges(fleet.DefaultOverlay, fleet.DefaultPool)
	var keys [2][]byte
	for i, n := range []*dockerNode{&a, &b} {
		local, block := fleet.Server(hostRange, pool, uint32(i+1))
		m := Manager{Dir: n.dir}
		if err := m.loadKey(); err != nil {
			t.Fatal(err)
		}
		pub := m.key.PublicKey()
		keys[i] = pub[:]
		n.d = &agentv1.MeshDesired{
			Address: local.String(), ContainerBlock: block.String(),
			OverlayRange: hostRange.String(), ContainerPool: pool.String(), ListenPort: fleet.Port, PublicKey: keys[i], Generation: 1,
		}
	}
	makeNetwork := func(n dockerNode, client *docker.Client, scope string) (string, *agentv1.MeshNetwork) {
		t.Helper()
		m := &Manager{Dir: n.dir, Docker: client, running: true, desired: n.d}
		req := &docker.NetworkCreate{Name: docker.Project(scope) + "_default", Driver: "bridge"}
		if err := m.ConfigureNetwork(t.Context(), req, docker.Project(scope)); err != nil {
			t.Fatal(err)
		}
		if _, err := client.CreateNetwork(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		return req.Name, &agentv1.MeshNetwork{Scope: scope, Subnet: req.Labels[labelSubnet]}
	}
	na, pa := makeNetwork(a, ca, env[0])
	naOther, paOther := makeNetwork(a, ca, env[1])
	nb, pb := makeNetwork(b, cb, env[0])
	nbOther, pbOther := makeNetwork(b, cb, env[1])
	workload := func(n dockerNode, name, nw, ip string, extraPorts ...uint16) {
		t.Helper()
		var script strings.Builder
		fmt.Fprintf(&script, "mkdir -p /www/cgi-bin; echo %s >/www/index.html; ", name)
		fmt.Fprintf(&script, "printf '#!/bin/sh\\nprintf \"Content-Type: text/plain\\\\r\\\\n\\\\r\\\\n%%s\\\\n\"\\n' '%s' >/www/cgi-bin/replica; ", name)
		script.WriteString("chmod +x /www/cgi-bin/replica; httpd -p 8081 -h /www; ")
		for _, port := range extraPorts {
			if port == 8081 {
				continue
			}
			fmt.Fprintf(&script, "httpd -p %d -h /www; ", port)
		}
		d("--host=unix://"+n.socket, "run", "-d", "--name", name, "--network", nw, "--ip", ip,
			"--label", docker.LabelProject+"="+docker.Project(env[0]), "--label", docker.LabelService+"="+name,
			"--label", docker.LabelNumber+"=1", "busybox:1.37", "sh", "-ec",
			script.String()+"exec httpd -f -p 8080 -h /www")
	}
	const replica1, replica2, otherB, sameA, otherA = "10.112.16.10", "10.112.16.11", "10.112.16.70", "10.112.0.10", "10.112.0.70"
	workload(b, "replica-1", nb, replica1)
	workload(b, "replica-2", nb, replica2)
	workload(b, "other-b", nbOther, otherB)
	workload(a, "same-a", na, sameA)
	workload(a, "other-a", naOther, otherA)
	aAddress := strings.TrimSuffix(a.d.GetAddress(), "/32")
	paths := []*agentv1.MeshIngress{{From: aAddress, To: replica1, Port: 8080}, {From: aAddress, To: replica2, Port: 8080}}
	a.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "b", PublicKey: keys[1], Address: b.d.GetAddress(), ContainerBlock: b.d.GetContainerBlock(),
		Endpoint: "203.0.113.11:51820", OuterAddress: "203.0.113.11", RouteMtu: fleet.TailscaleMTU, Networks: []*agentv1.MeshNetwork{pb, pbOther},
	}}
	b.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "a", PublicKey: keys[0], Address: a.d.GetAddress(), ContainerBlock: a.d.GetContainerBlock(),
		Endpoint: "203.0.113.10:51820", OuterAddress: "203.0.113.10", RouteMtu: fleet.TailscaleMTU, Networks: []*agentv1.MeshNetwork{pa, paOther},
	}}
	a.d.Ingress, b.d.Ingress = paths, paths

	// Caddy runs in a cgroup of its own, as its container does on a server.
	cgroup := "dockwell-fleet-ingress-" + strconv.Itoa(os.Getpid())
	if err := os.Mkdir(filepath.Join(cgroupRoot, cgroup), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(cgroupRoot, cgroup)) })
	// The agent's probes come from the agent's cgroup, another of its own here, so
	// this test's own processes aren't the agent's.
	agentCgroup := "dockwell-fleet-agent-" + strconv.Itoa(os.Getpid())
	if err := os.Mkdir(filepath.Join(cgroupRoot, agentCgroup), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(cgroupRoot, agentCgroup)) })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	apply := func(n dockerNode, action, target string) error {
		raw, err := json.Marshal(wireCase{Dir: n.dir, Socket: n.socket, Desired: n.d, Action: action, IngressCgroup: "/" + cgroup, AgentCgroup: "/" + agentCgroup, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		return exec.CommandContext(t.Context(), "nsenter", "-t", n.pid, "-n", "--", "env", "DOCKWELL_MESH_NAMESPACE="+string(raw), exe, "-test.run=^TestMeshNamespaceHelper$").Run()
	}
	base, err := (nftables.Table{DenyRest: true}).Script()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []dockerNode{a, b} {
		cmd := exec.CommandContext(t.Context(), "nsenter", "-t", n.pid, "-n", "--", "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(base)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("load Dockwell's standard firewall: %v %s", err, out)
		}
		if err := apply(n, "", ""); err != nil {
			t.Fatalf("configure the private network: %v", err)
		}
	}
	// What runs in Caddy's cgroup, as Caddy does.
	proxyGroup := cgroup
	asCaddy := func(args ...string) *exec.Cmd {
		script := "echo $$ > " + filepath.Join(cgroupRoot, proxyGroup, "cgroup.procs") + "; exec \"$@\""
		return exec.CommandContext(t.Context(), "nsenter", append([]string{"-t", a.pid, "-n", "--", "sh", "-c", script, "sh"}, args...)...)
	}
	fromCaddy := func(url string) error {
		return asCaddy("curl", "--max-time", "2", "--fail", "--silent", url).Run()
	}
	for until := time.Now().Add(15 * time.Second); fromCaddy("http://"+replica1+":8080/") != nil; {
		if time.Now().After(until) {
			t.Fatal("Caddy's cgroup on A never reached the replica on B over its path")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Observe both TCP paths after the mesh forwarding hook has clamped MSS.
	// The existing Docker bridges deliberately keep their larger MTU.
	in(b.pid, "nft", "add", "table", "inet", "test_mesh_mss")
	in(b.pid, "nft", "add", "chain", "inet", "test_mesh_mss", "forward", "{ type filter hook forward priority -150; policy accept; }")
	for _, source := range []string{aAddress, sameA} {
		in(b.pid, "nft", "add", "rule", "inet", "test_mesh_mss", "forward", "ip", "saddr", source,
			"ip", "daddr", replica1, "tcp", "flags", "&", "syn", "==", "syn",
			"tcp", "option", "maxseg", "size", "1180", "counter")
	}
	if err := fromCaddy("http://" + replica1 + ":8080/"); err != nil {
		t.Fatalf("fleet proxy could not dial with the Tailscale-sized route: %v", err)
	}
	d("--host=unix://"+a.socket, "exec", "same-a", "wget", "-T", "5", "-qO-", "http://"+replica1+":8080/")
	mss := in(b.pid, "nft", "list", "chain", "inet", "test_mesh_mss", "forward")
	if strings.Count(mss, "counter packets ") != 2 || strings.Contains(mss, "counter packets 0 ") {
		t.Fatalf("expected MSS 1180 from the fleet proxy and Docker bridge: %s", mss)
	}
	for what, err := range map[string]error{
		"a process on A's own network":            tryIn(a.pid, "curl", "--max-time", "2", "--fail", "--silent", "http://"+replica1+":8080/"),
		"Caddy to the replica's other port":       fromCaddy("http://" + replica1 + ":8081/"),
		"Caddy to another environment on B":       fromCaddy("http://" + otherB + ":8080/"),
		"a container of another environment on A": exec.CommandContext(t.Context(), "docker", "--host=unix://"+a.socket, "exec", "other-a", "wget", "-T", "2", "-qO-", "http://"+replica1+":8080/").Run(),
	} {
		if err == nil {
			t.Errorf("%s reached B's replica over the fleet ingress path", what)
		}
	}
	if err := apply(a, "dial-as-agent", replica2+":8080"); err != nil {
		t.Errorf("the agent's probe, from its cgroup, didn't reach the replica: %v", err)
	}

	// N8: a container of any project on A's own network, with Docker's default
	// capabilities, CAP_NET_RAW among them, marks its socket and gets nothing.
	helperDir := filepath.Join(filepath.Dir(a.socket), "markdial")
	if err := os.MkdirAll(helperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"main.go": markDial, "go.mod": "module markdial\n\ngo 1.22\n"} {
		if err := os.WriteFile(filepath.Join(helperDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", "markdial", ".")
	build.Dir = helperDir
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the marking dialer: %v\n%s", err, out)
	}
	said := d("--host=unix://"+a.socket, "run", "--rm", "--network", "host", "-v", "/dw/markdial:/h:ro", "busybox:1.37", "/h/markdial", replica1+":8080")
	switch {
	case strings.Contains(said, "dial=ok"):
		t.Errorf("a host-network container reached B's replica over the fleet ingress path: %s", said)
	case !strings.Contains(said, "mark=ok"):
		t.Logf("this kernel doesn't let CAP_NET_RAW set a socket's mark (before Linux 5.17), so the container dialed unmarked: %s", said)
	}

	// N9: Caddy's cgroup made again under its name has another ID. The agent's
	// check loads the rules again for it, and Caddy reaches the replica from it.
	if err := apply(a, "recreate-proxy", ""); err != nil {
		t.Fatalf("the paths didn't follow Caddy's cgroup made again: %v", err)
	}
	if err := fromCaddy("http://" + replica1 + ":8080/"); err != nil {
		t.Errorf("Caddy's cgroup made again didn't reach the replica: %v", err)
	}

	t.Run("kernel address and Caddy health files", func(t *testing.T) {
		// Reserve addresses away from the Docker endpoints. The production policy
		// will reserve a separate /26. This fixture isolates the kernel behavior
		// using the existing mesh firewall's Docker subnet mapping.
		const vipOne, vipTwo = "10.112.16.50", "10.112.16.51"
		bridgeID := d("--host=unix://"+b.socket, "network", "inspect", "-f", "{{.Id}}", nb)
		bridge := "br-" + bridgeID[:12]
		stamp := func(name, vip string) string {
			t.Helper()
			pid := d("--host=unix://"+b.socket, "inspect", "-f", "{{.State.Pid}}", name)
			mac := d("--host=unix://"+b.socket, "inspect", "-f",
				"{{range .NetworkSettings.Networks}}{{.MacAddress}}{{end}}", name)
			ns := "/proc/" + b.pid + "/root/proc/" + pid + "/ns/net"
			run("nsenter", "--net="+ns, "--", "ip", "address", "add", vip+"/32", "dev", "lo")
			in(b.pid, "ip", "route", "replace", vip+"/32", "dev", bridge)
			in(b.pid, "ip", "neigh", "replace", vip, "lladdr", mac, "nud", "permanent", "dev", bridge)
			return ns
		}
		nsOne, nsTwo := stamp("replica-1", vipOne), stamp("replica-2", vipTwo)
		listen := func(ns, vip, name string) {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), "nsenter", "--net="+ns, "--", exe, "-test.run=^TestFleetSpikeHTTPHelper$")
			cmd.Env = append(os.Environ(), "DOCKWELL_FLEET_SPIKE_ADDR="+vip, "DOCKWELL_FLEET_SPIKE_NAME="+name)
			ownFleetSpikeProcess(t, cmd)
		}
		listen(nsOne, vipOne, "one")
		listen(nsTwo, vipTwo, "two")
		a.d.Ingress = append(a.d.Ingress, &agentv1.MeshIngress{From: aAddress, To: vipOne, Port: 8082}, &agentv1.MeshIngress{From: aAddress, To: vipTwo, Port: 8082})
		b.d.Ingress = a.d.Ingress
		for _, n := range []dockerNode{a, b} {
			if err := apply(n, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		one, two := vipOne+":8082", vipTwo+":8082"
		for _, u := range []string{one, two} {
			for until := time.Now().Add(10 * time.Second); fromCaddy("http://"+u+"/") != nil; {
				if time.Now().After(until) {
					t.Fatalf("the mesh did not reach the replica address %s on its app port", u)
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		t.Log("both namespace loopback addresses answered over WireGuard")

		dir := t.TempDir()
		serve := func(upstream string) {
			t.Helper()
			file := filepath.Join(dir, "serving", "route", upstream)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		serve(one)
		cfg := filepath.Join(dir, "caddy.json")
		if err := os.WriteFile(cfg, fleetSpikeCaddyJSON(dir, one, two), 0o600); err != nil {
			t.Fatal(err)
		}
		proxy := asCaddy(caddyBin, "run", "--config", cfg)
		proxy.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
		ownFleetSpikeProcess(t, proxy)
		in(a.pid, "nft", "insert", "rule", "inet", "dockwell", "input", "tcp", "dport", "18080", "accept")
		client := &http.Client{Timeout: 2 * time.Second}
		t.Cleanup(client.CloseIdleConnections)
		send := func() (string, error) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://203.0.113.10:18080/", io.NopCloser(strings.NewReader("x")))
			if err != nil {
				return "", err
			}
			req.ContentLength = 1
			res, err := client.Do(req)
			if err != nil {
				return "", err
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				return "", err
			}
			if res.StatusCode != http.StatusOK {
				return "", fmt.Errorf("the proxy answered %s", res.Status)
			}
			return string(body), nil
		}
		waitFor := func(want string) {
			t.Helper()
			for until := time.Now().Add(12 * time.Second); ; {
				body, err := send()
				if body == want && err == nil {
					return
				}
				if time.Now().After(until) {
					t.Fatalf("the health file did not select %s: last body %q, error %v", want, body, err)
				}
				time.Sleep(30 * time.Millisecond)
			}
		}
		waitFor("one")
		time.Sleep(700 * time.Millisecond)
		for range 20 {
			if got, err := send(); got != "one" || err != nil {
				t.Fatalf("Caddy selected an upstream without a serving file: %q %v", got, err)
			}
		}
		if out := in(a.pid, "ss", "-Htn", "state", "established", "dst", one); out == "" {
			t.Fatal("Caddy did not keep an idle app connection after the POST")
		}
		serve(two)
		time.Sleep(1100 * time.Millisecond)
		if err := os.Remove(filepath.Join(dir, "serving", "route", one)); err != nil {
			t.Fatal(err)
		}
		withdrawn := time.Now()
		// A response from two alone cannot prove that one was withdrawn.
		// Give Caddy one full check interval before enforcing the new set.
		time.Sleep(700 * time.Millisecond)
		waitFor("two")
		for elapsed := time.Duration(0); elapsed < 4*time.Second; elapsed = time.Since(withdrawn) {
			if got, err := send(); got != "two" || err != nil {
				t.Fatalf("a POST after the file flip got %q, %v", got, err)
			}
			if elapsed >= 3500*time.Millisecond && in(a.pid, "ss", "-Htn", "state", "established", "dst", one) == "" {
				t.Log("the withdrawn app's idle connection expired while the other app served POSTs")
				t.Run("upstream keep alive under WAN delay", func(t *testing.T) {
					netem := func(delay time.Duration) {
						for _, n := range []dockerNode{a, b} {
							in(n.pid, "tc", "qdisc", "replace", "dev", fleet.Interface, "root", "netem", "delay", delay.String())
						}
					}
					defer func() {
						for _, n := range []dockerNode{a, b} {
							in(n.pid, "tc", "qdisc", "del", "dev", fleet.Interface, "root")
						}
					}()
					stats := func() uint64 {
						out, err := asCaddy("curl", "--max-time", "2", "--fail", "--silent", "http://"+one+"/connections").Output()
						if err != nil {
							t.Fatal(err)
						}
						count, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
						if err != nil {
							t.Fatal(err)
						}
						return count
					}
					for _, rtt := range []time.Duration{5 * time.Millisecond, 30 * time.Millisecond} {
						netem(rtt / 2)
						fleetMeasureCaddy(t, rtt, one, asCaddy, stats, func() {
							in(a.pid, "nft", "insert", "rule", "inet", "dockwell", "input", "tcp", "dport", "18082", "accept")
						})
					}
				})
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("Caddy kept the withdrawn app connection past its 3 s idle timeout")
	})
	t.Run("reserved address refuses Docker address reuse", func(t *testing.T) {
		block, err := netip.ParsePrefix(b.d.GetContainerBlock())
		if err != nil {
			t.Fatal(err)
		}
		vip := fleet.FleetAddress(fleet.FleetRange(block), 1).String()
		target := fleetaddr.Target{
			Address: vip, Environment: env[0], Service: "replica-1", Ports: []uint32{8080, 8081},
			DockerAddress: replica1, Container: d("--host=unix://"+b.socket, "inspect", "-f", "{{.Id}}", "replica-1"),
		}
		kernelDir := t.TempDir()
		fixture, err := json.Marshal(fleetKernelCase{Dir: kernelDir, Docker: b.socket, MeshDir: b.dir, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		stamp := func() {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), "nsenter", "-t", b.pid, "-n", "-p", "--", "unshare", "--mount", "--mount-proc",
				exe, "-test.run=^TestFleetKernelNamespaceHelper$")
			cmd.Env = append(os.Environ(), "DOCKWELL_FLEET_KERNEL_FIXTURE="+string(fixture))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the agent did not stamp the fleet address: %v\n%s", err, out)
			}
		}
		rangeAt := fleet.FleetRange(block)
		covering := netip.PrefixFrom(rangeAt.Addr(), rangeAt.Bits()-1).Masked()
		isis := "198.51.100.64/26"
		in(b.pid, "ip", "route", "add", "unreachable", isis, "proto", "187")
		conflict := fleetKernelCase{Dir: kernelDir, Docker: b.socket, MeshDir: b.dir, Target: target}
		for _, args := range [][]string{
			{"route", "add", "blackhole", covering.String()},
			{"route", "add", "unreachable", rangeAt.String(), "table", "52"},
			{"rule", "add", "pref", "6000", "to", rangeAt.String(), "lookup", "52"},
			{"rule", "add", "pref", "32764", "to", rangeAt.String(), "prohibit"},
			{"rule", "add", "pref", "33000", "to", rangeAt.String(), "prohibit"},
		} {
			in(b.pid, append([]string{"ip"}, args...)...)
			if _, err := sampleFleetKernel(t, exe, b.pid, conflict); err == nil || !strings.Contains(err.Error(), "conflicts with") {
				t.Fatalf("the fleet range was claimed despite %v: %v", args, err)
			}
			args[1] = "del"
			in(b.pid, append([]string{"ip"}, args...)...)
		}
		in(b.pid, "ip", "rule", "add", "pref", "32765", "to", isis, "lookup", "main")
		stamp()
		if rules := in(b.pid, "ip", "rule", "show"); !strings.Contains(rules, "32765:\tfrom all to "+isis) || !strings.Contains(rules, "32764:\tfrom all to "+rangeAt.String()) {
			t.Fatalf("fleet failed to leave the administrator priority untouched: %s", rules)
		}
		if routes := in(b.pid, "ip", "route", "show", "proto", "187"); !strings.Contains(routes, isis) {
			t.Fatalf("fleet reservation removed an unrelated IS-IS route: %q", routes)
		}
		a.d.Ingress = nil
		for _, port := range target.Ports {
			a.d.Ingress = append(a.d.Ingress, &agentv1.MeshIngress{
				From: aAddress, To: vip, Port: port, DockerAddress: replica1,
			})
		}
		b.d.Ingress = a.d.Ingress
		for _, n := range []dockerNode{a, b} {
			if err := apply(n, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		want := func() {
			t.Helper()
			for _, port := range target.Ports {
				url := fmt.Sprintf("http://%s:%d/", vip, port)
				for until := time.Now().Add(10 * time.Second); ; {
					body, err := asCaddy("curl", "--max-time", "1", "--fail", "--silent", url).Output()
					if err == nil && strings.TrimSpace(string(body)) == "replica-1" {
						break
					}
					if time.Now().After(until) {
						t.Fatalf("the stamped replica did not answer on the application port %d: %q %v", port, body, err)
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
		}
		want()
		t.Run("keeps policy on unknown inventory and releases it on conflict", func(t *testing.T) {
			rules := in(b.pid, "ip", "rule", "show")
			routes := in(b.pid, "ip", "route", "show", "table", "24629")
			fence := in(b.pid, "nft", "list", "table", "inet", "dockwell_fleet")
			outage := conflict
			outage.Docker = filepath.Join(t.TempDir(), "absent.sock")
			if _, err := sampleFleetKernel(t, exe, b.pid, outage); err == nil || !strings.Contains(err.Error(), "could not read Docker IPAM") {
				t.Fatalf("the agent did not report the unknown Docker inventory: %v", err)
			}
			if in(b.pid, "ip", "rule", "show") != rules ||
				in(b.pid, "ip", "route", "show", "table", "24629") != routes ||
				in(b.pid, "nft", "list", "table", "inet", "dockwell_fleet") != fence {
				t.Fatal("an unavailable inventory changed the installed policy")
			}
			want()
			in(b.pid, "ip", "route", "add", "blackhole", rangeAt.String())
			if _, err := sampleFleetKernel(t, exe, b.pid, conflict); err == nil || !strings.Contains(err.Error(), "conflicts with host route") {
				t.Fatalf("the agent did not report the late route conflict: %v", err)
			}
			if got := in(b.pid, "ip", "rule", "show"); strings.Contains(got, "lookup 24629") ||
				!strings.Contains(got, isis) {
				t.Fatalf("the confirmed collision did not release only the fleet lookup: %s", got)
			}
			if fromCaddy("http://"+vip+":8080/") == nil {
				t.Fatal("the conflicting route still allowed new fleet traffic")
			}
			in(b.pid, "ip", "route", "del", "blackhole", rangeAt.String())
			stamp()
			want()
		})
		t.Run("a legacy WebSocket counts after cutover", func(t *testing.T) {
			dir := t.TempDir()
			legacy, direct := replica1+":8082", vip+":8082"
			paths := slices.Clone(a.d.Ingress)
			a.d.Ingress = append(a.d.Ingress,
				&agentv1.MeshIngress{From: aAddress, To: replica1, Port: 8082},
				&agentv1.MeshIngress{From: aAddress, To: vip, Port: 8082, DockerAddress: replica1})
			b.d.Ingress = a.d.Ingress
			for _, n := range []dockerNode{a, b} {
				if err := apply(n, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			insidePID := d("--host=unix://"+b.socket, "inspect", "-f", "{{.State.Pid}}", "replica-1")
			ns := "/proc/" + b.pid + "/root/proc/" + insidePID + "/ns/net"
			app := exec.CommandContext(t.Context(), "nsenter", "--net="+ns, "--", exe, "-test.run=^TestFleetSpikeHTTPHelper$")
			app.Env = append(os.Environ(), "DOCKWELL_FLEET_SPIKE_ADDR="+replica1, "DOCKWELL_FLEET_SPIKE_NAME=legacy")
			ownFleetSpikeProcess(t, app)
			const ordinary = "172.29.125.10:8082"
			extra := d("--host=unix://"+b.socket, "network", "create", "--subnet", "172.29.125.0/24", "fleet-ordinary")
			d("--host=unix://"+b.socket, "network", "connect", "--gw-priority=-1", "--ip", "172.29.125.10", extra, "replica-1")
			t.Cleanup(func() {
				d("--host=unix://"+b.socket, "network", "disconnect", extra, "replica-1")
				d("--host=unix://"+b.socket, "network", "rm", extra)
			})
			notify := filepath.Join(dir, "ordinary-upload")
			ordinaryApp := exec.CommandContext(t.Context(), "nsenter", "--net="+ns, "--", exe, "-test.run=^TestFleetSpikeHTTPHelper$")
			ordinaryApp.Env = append(os.Environ(), "DOCKWELL_FLEET_SPIKE_ADDR=172.29.125.10", "DOCKWELL_FLEET_SPIKE_NAME=ordinary", "DOCKWELL_FLEET_SPIKE_NOTIFY="+notify)
			ownFleetSpikeProcess(t, ordinaryApp)
			for until := time.Now().Add(5 * time.Second); tryIn(b.pid, "curl", "--fail", "--silent", "http://"+ordinary+"/") != nil; {
				if time.Now().After(until) {
					t.Fatal("ordinary client could not reach the second bridge")
				}
				time.Sleep(50 * time.Millisecond)
			}
			reader, body := io.Pipe()
			defer reader.Close()
			defer body.Close()
			upload := exec.CommandContext(t.Context(), "nsenter", "-t", b.pid, "-n", "--",
				"curl", "--fail", "--silent", "--max-time", "25", "-H", "Expect:", "--upload-file", "-", "http://"+ordinary+"/slow")
			upload.Stdin = reader
			ownFleetSpikeProcess(t, upload)
			wrote := make(chan error, 1)
			go func() {
				_, err := body.Write([]byte("ordinary in flight"))
				wrote <- err
			}()
			for until := time.Now().Add(5 * time.Second); ; {
				if _, err := os.Stat(notify); err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatal("ordinary upload did not start")
				}
				time.Sleep(50 * time.Millisecond)
			}
			config := filepath.Join(dir, "caddy.json")
			marker := filepath.Join(dir, "serving", "route", legacy)
			if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(config, fleetSpikeCaddyJSON(dir, legacy), 0o600); err != nil {
				t.Fatal(err)
			}
			proxy := asCaddy(caddyBin, "run", "--config", config)
			proxy.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
			ownFleetSpikeProcess(t, proxy)
			// Seed an unrelated conntrack bit before Dockwell admits the socket.
			in(a.pid, "nft", "add", "table", "inet", "admin_test")
			in(a.pid, "nft", "add", "chain", "inet", "admin_test", "output", "{ type filter hook output priority -170; policy accept; }")
			in(a.pid, "nft", "add", "rule", "inet", "admin_test", "output", "ip", "daddr", replica1, "tcp", "dport", "8082", "ct", "mark", "set", "ct", "mark", "|", "0x80000000")
			t.Cleanup(func() { in(a.pid, "nft", "delete", "table", "inet", "admin_test") })
			in(a.pid, "nft", "insert", "rule", "inet", "dockwell", "input", "tcp", "dport", "18080", "accept")
			url := "http://203.0.113.10:18080"
			ws, err := websocket.NewConfig("ws://203.0.113.10:18080/ws", url)
			if err != nil {
				t.Fatal(err)
			}
			var stream *websocket.Conn
			for until := time.Now().Add(8 * time.Second); ; {
				stream, err = ws.DialContext(t.Context())
				if err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatal(err)
				}
				time.Sleep(100 * time.Millisecond)
			}
			defer stream.Close()
			mark := "mark=" + strconv.FormatUint(uint64(0x80000000|nftables.FleetConnProxy), 10)
			if got := in(a.pid, "conntrack", "-L", "-p", "tcp", "--orig-dst", replica1, "--dport", "8082", "-o", "extended"); !strings.Contains(got, mark) {
				t.Fatalf("fleet admission lost another firewall's conntrack bit: %s", got)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			drain := conflict
			drain.Target.Draining, drain.Target.Ports = true, []uint32{8082}
			sample := func() fleetaddr.Status {
				t.Helper()
				st, err := sampleFleetKernel(t, exe, b.pid, drain)
				if err != nil || !st.Target.Draining || st.Fence == "" {
					t.Fatalf("legacy drain has no live proof: %+v %v", st, err)
				}
				return st
			}
			if st := sample(); st.Open != 1 {
				t.Fatalf("the live legacy WebSocket was missing from the proof: %+v", st)
			}
			if fromCaddy("http://"+legacy+"/") == nil {
				t.Fatal("the legacy destination still accepted new traffic during the mesh linger")
			}
			if err := tryIn(b.pid, "curl", "--max-time", "2", "--fail", "--silent", "http://"+ordinary+"/"); err != nil {
				t.Fatalf("the legacy fence reset ordinary traffic to the second bridge: %v", err)
			}
			a.d.Ingress = append(slices.Clone(paths), &agentv1.MeshIngress{From: aAddress, To: vip, Port: 8082, DockerAddress: replica1})
			b.d.Ingress = a.d.Ingress
			for _, n := range []dockerNode{a, b} {
				if err := apply(n, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := stream.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := websocket.Message.Send(stream, "still live"); err != nil {
				t.Fatal(err)
			}
			var echo string
			if err := websocket.Message.Receive(stream, &echo); err != nil || echo != "still live" {
				t.Fatalf("legacy stream stopped during the switch to %s: %q %v", direct, echo, err)
			}
			if st := sample(); st.Open != 1 {
				t.Fatalf("the retired legacy destination no longer counted: %+v", st)
			}
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
			for until := time.Now().Add(5 * time.Second); ; {
				if st := sample(); st.Open == 0 {
					time.Sleep(100 * time.Millisecond)
					if fresh := sample(); fresh.Open == 0 && st.Fence == fresh.Fence {
						break
					}
				}
				if time.Now().After(until) {
					t.Fatal("the fence never reported two empty samples after the stream closed")
				}
				time.Sleep(100 * time.Millisecond)
			}
			if err := body.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-wrote; err != nil {
				t.Fatal(err)
			}
			if err := upload.Wait(); err != nil {
				t.Fatalf("the ordinary upload stopped while the legacy stream drained: %v", err)
			}
			a.d.Ingress, b.d.Ingress = paths, paths
			for _, n := range []dockerNode{a, b} {
				if err := apply(n, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			stamp()
		})

		t.Run("agents stop and die under traffic", func(t *testing.T) {
			dir := t.TempDir()
			addr := vip + ":8082"
			marker := filepath.Join(dir, "serving", "route", addr)
			if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
				t.Fatal(err)
			}
			localBlock, err := netip.ParsePrefix(a.d.GetContainerBlock())
			if err != nil {
				t.Fatal(err)
			}
			source := fleetKernelCase{
				Dir: t.TempDir(), Docker: a.socket, Marker: marker, Group: "/" + cgroup,
				Target: fleetaddr.Target{
					Address:     fleet.FleetAddress(fleet.FleetRange(localBlock), 1).String(),
					Environment: env[0], Service: "same-a", Ports: []uint32{8080, 8082}, DockerAddress: sameA,
				},
			}
			dest := fleetKernelCase{Dir: kernelDir, Docker: b.socket, MeshDir: b.dir, Target: target}
			sourcePID := fleetFixtureAgent(t, exe, a.pid, &source)
			destPID := fleetFixtureAgent(t, exe, b.pid, &dest)
			a.d.Ingress = append(a.d.Ingress, &agentv1.MeshIngress{From: aAddress, To: vip, Port: 8082, DockerAddress: replica1})
			b.d.Ingress = a.d.Ingress
			for _, n := range []dockerNode{a, b} {
				if err := apply(n, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			insidePID := d("--host=unix://"+b.socket, "inspect", "-f", "{{.State.Pid}}", "replica-1")
			ns := "/proc/" + b.pid + "/root/proc/" + insidePID + "/ns/net"
			notify := filepath.Join(dir, "upload-started")
			app := exec.CommandContext(t.Context(), "nsenter", "--net="+ns, "--", exe, "-test.run=^TestFleetSpikeHTTPHelper$")
			app.Env = append(os.Environ(), "DOCKWELL_FLEET_SPIKE_ADDR="+vip, "DOCKWELL_FLEET_SPIKE_NAME=replica-1", "DOCKWELL_FLEET_SPIKE_NOTIFY="+notify)
			ownFleetSpikeProcess(t, app)
			alternate := source.Target.Address + ":8082"
			appPID := d("--host=unix://"+a.socket, "inspect", "-f", "{{.State.Pid}}", "same-a")
			appNS := "/proc/" + a.pid + "/root/proc/" + appPID + "/ns/net"
			backup := exec.CommandContext(t.Context(), "nsenter", "--net="+appNS, "--", exe, "-test.run=^TestFleetSpikeHTTPHelper$")
			backup.Env = append(os.Environ(), "DOCKWELL_FLEET_SPIKE_ADDR="+source.Target.Address, "DOCKWELL_FLEET_SPIKE_NAME=replica-1")
			ownFleetSpikeProcess(t, backup)
			path := filepath.Join(dir, "caddy.json")
			config := fleetSpikeCaddyJSON(dir, addr, alternate)
			if err := os.WriteFile(path, config, 0o600); err != nil {
				t.Fatal(err)
			}
			layer := func(name string) {
				t.Helper()
				proxyGroup = filepath.Join(cgroup, name)
				dir := filepath.Join(cgroupRoot, proxyGroup)
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(dir) })
			}
			layer("first-container")
			defer func() { proxyGroup = cgroup }()
			proxy := asCaddy(caddyBin, "run", "--config", path)
			proxy.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
			ownFleetSpikeProcess(t, proxy)
			in(a.pid, "nft", "insert", "rule", "inet", "dockwell", "input", "tcp", "dport", "18080", "accept")
			for until := time.Now().Add(10 * time.Second); tryIn(a.pid, "curl", "--max-time", "1", "--fail", "--silent", "http://127.0.0.1:18080/") != nil; {
				if time.Now().After(until) {
					t.Fatal("Caddy did not begin serving the stamped endpoint")
				}
				time.Sleep(100 * time.Millisecond)
			}
			time.Sleep(700 * time.Millisecond)
			fleetAgentDisruptions(t, "http://203.0.113.10:18080", notify, func() {
				for _, p := range []struct {
					node dockerNode
					pid  int
				}{{a, sourcePID}, {b, destPID}} {
					process := strconv.Itoa(p.pid)
					func() {
						d("exec", p.node.id, "kill", "-STOP", process)
						defer d("exec", p.node.id, "kill", "-CONT", process)
						time.Sleep(300 * time.Millisecond)
					}()
					d("exec", p.node.id, "kill", "-KILL", process)
					time.Sleep(300 * time.Millisecond)
				}
			})

			if err := proxy.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = proxy.Wait()
			layer("replacement-container")
			proxy = asCaddy(caddyBin, "run", "--config", path)
			proxy.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
			ownFleetSpikeProcess(t, proxy)
			url := "http://203.0.113.10:18080"
			for until := time.Now().Add(10 * time.Second); ; {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/", http.NoBody)
				if err != nil {
					t.Fatal(err)
				}
				res, err := (&http.Client{Timeout: time.Second}).Do(req)
				if err == nil {
					body, _ := io.ReadAll(res.Body)
					res.Body.Close()
					if res.StatusCode == http.StatusOK && string(body) == "replica-1" {
						break
					}
				}
				if time.Now().After(until) {
					t.Fatal("the restarted Caddy did not resume remote traffic from its files and ancestor cgroup")
				}
				time.Sleep(100 * time.Millisecond)
			}

			t.Run("health withdrawal keeps the admitted WebSocket", func(t *testing.T) {
				ws, err := websocket.NewConfig("ws://203.0.113.10:18080/ws", url)
				if err != nil {
					t.Fatal(err)
				}
				stream, err := ws.DialContext(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				echo := func() {
					t.Helper()
					if err := stream.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
						t.Fatal(err)
					}
					if err := websocket.Message.Send(stream, "echo"); err != nil {
						t.Fatal(err)
					}
					var got string
					if err := websocket.Message.Receive(stream, &got); err != nil || got != "echo" {
						t.Fatalf("the admitted stream stopped: %q %v", got, err)
					}
				}
				echo()
				paths := slices.Clone(a.d.Ingress)
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
				a.d.Ingress = slices.DeleteFunc(a.d.Ingress, func(p *agentv1.MeshIngress) bool { return p.GetTo() == vip && p.GetPort() == 8082 })
				b.d.Ingress = a.d.Ingress
				for _, n := range []dockerNode{a, b} {
					if err := apply(n, "", ""); err != nil {
						t.Fatal(err)
					}
				}
				if err := fromCaddy("http://" + addr + "/"); err == nil {
					t.Fatal("a new connection used the withdrawn mesh path")
				}
				for end := time.Now().Add(fleetingress.LingerFor + time.Second); time.Now().Before(end); {
					echo()
					time.Sleep(200 * time.Millisecond)
				}
				// Start a fresh agent with a withdrawn policy and its old
				// journal. Its first empty sync must keep this live socket.
				cold := dest
				cold.Cold, cold.Wait = true, false
				raw, err := json.Marshal(cold)
				if err != nil {
					t.Fatal(err)
				}
				coldAgent := exec.CommandContext(t.Context(), "nsenter", "-t", b.pid, "-n", "-p", "--", "unshare", "--mount", "--mount-proc",
					exe, "-test.run=^TestFleetKernelNamespaceHelper$")
				coldAgent.Env = append(os.Environ(), "DOCKWELL_FLEET_KERNEL_FIXTURE="+string(raw), "GORACE=atexit_sleep_ms=0")
				ownFleetSpikeProcess(t, coldAgent)
				for until := time.Now().Add(5 * time.Second); ; {
					rules := in(b.pid, "nft", "list", "set", "inet", "dockwell_fleet", "withdrawn")
					if strings.Contains(rules, vip) {
						break
					}
					if time.Now().After(until) {
						t.Fatal("the cold agent never fenced the withdrawn address")
					}
					time.Sleep(100 * time.Millisecond)
				}
				echo()
				// A late administrator rule must revoke the lookup even though
				// the address is absent from desired state and its socket holds it.
				in(b.pid, "ip", "rule", "add", "pref", "33000", "to", rangeAt.String(), "prohibit")
				withdrawn := conflict
				withdrawn.Clear = true
				if _, err := sampleFleetKernel(t, exe, b.pid, withdrawn); err == nil || !strings.Contains(err.Error(), "conflicts with") {
					t.Fatalf("the withdrawn lookup ignored late administrator policy: %v", err)
				}
				if rules := in(b.pid, "ip", "rule", "show"); strings.Contains(rules, "lookup 24629") || !strings.Contains(rules, rangeAt.String()+" prohibit") {
					t.Fatalf("withdrawal kept the fleet lookup or removed the administrator rule: %s", rules)
				}
				in(b.pid, "ip", "rule", "del", "pref", "33000", "to", rangeAt.String(), "prohibit")
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}
				if err := coldAgent.Wait(); err != nil {
					t.Fatalf("the cold agent did not release the withdrawn stamp: %v", err)
				}
				if got := in(b.pid, "ip", "rule", "show"); strings.Contains(got, "lookup 24629") {
					t.Fatalf("the cold agent left the fleet lookup behind: %s", got)
				}
				stamp()

				a.d.Ingress, b.d.Ingress = paths, paths
				for _, n := range []dockerNode{a, b} {
					if err := apply(n, "", ""); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(marker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			})
			time.Sleep(time.Second)

			// The keeper receives live readings from the destination namespace.
			// Withdraw the serving file before stopping the ingress agent.
			if err := os.Remove(notify); err != nil {
				t.Fatal(err)
			}
			sourcePID = fleetFixtureAgent(t, exe, a.pid, &source)
			aIP, _ := netip.ParsePrefix(a.d.GetAddress())
			bIP, _ := netip.ParsePrefix(b.d.GetAddress())
			samples := make(chan fleetaddr.Status, 32)
			targetAgent := &directDrainAgent{
				send: func(call *agentv1.PutFleetCall) error {
					for _, f := range call.GetTargets() {
						if !f.GetDraining() {
							continue
						}
						caseAt := dest
						caseAt.Wait = false
						caseAt.Target.Draining = true
						caseAt.Target.Ports = f.GetPorts()
						if _, err := sampleFleetKernel(t, exe, b.pid, caseAt); err != nil {
							return err
						}
					}
					return nil
				},
				sample: func(f fleetaddr.Target) (fleetaddr.Status, error) {
					caseAt := dest
					caseAt.Wait = false
					caseAt.Target = f
					status, err := sampleFleetKernel(t, exe, b.pid, caseAt)
					if err == nil {
						samples <- status
					}
					return status, err
				},
			}
			agents := &dockerDrainAgents{from: &directDrainAgent{}, to: targetAgent}
			keeper := &fleetingress.Keeper{
				Agents: agents,
				Mesh: dockerDrainMesh{nodes: map[string]fleetingress.Member{
					"from": {Address: aIP.Addr(), Block: localBlock, Running: true},
					"to":   {Address: bIP.Addr(), Block: block, Running: true},
				}},
				Routes: func(context.Context) ([]fleetingress.Route, error) {
					return []fleetingress.Route{{
						Environment: env[0], Name: "route", Service: "replica-1", Port: 8082,
						Ingress: []string{"from"}, Replicas: []string{"from", "to"}, Slot: 1, Protected: true,
					}}, nil
				},
				Health: dockerDrainHealth{
					"from": {Address: sameA, Container: d("--host=unix://"+a.socket, "inspect", "-f", "{{.Id}}", "same-a")},
					"to":   {Address: replica1, Container: target.Container},
				},
				DrainBound: 12 * time.Second,
			}
			if err := keeper.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			type drainResult struct {
				release func(bool)
				err     error
			}
			drained := make(chan drainResult, 1)
			fleetAgentDisruptions(t, "http://203.0.113.10:18080", notify, func() {
				if err := os.WriteFile(filepath.Join(dir, "serving", "route", alternate), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				process := strconv.Itoa(sourcePID)
				d("exec", a.id, "kill", "-STOP", process)
				agents.offline = true
				go func() {
					release, err := keeper.Drain(t.Context(), resource.Ref{Kind: "service", Scope: env[0], Name: "replica-1"}, "to", false, false)
					drained <- drainResult{release, err}
				}()
				select {
				case first := <-samples:
					if !first.Target.Draining || first.Open < 2 {
						t.Fatalf("the fenced namespace reported %d streams; wanted the upload and WebSocket", first.Open)
					}
					if !slices.Contains(first.PeerAddresses, aIP.Addr().String()) {
						t.Fatalf("the fenced namespace did not identify the ingress holding those streams: %v", first.PeerAddresses)
					}
				case <-time.After(8 * time.Second):
					t.Fatal("the keeper did not fence the replica while the ingress agent was stopped")
				}
			})
			select {
			case got := <-drained:
				if got.err != nil {
					t.Fatal(got.err)
				}
				defer got.release(true)
			case <-time.After(12 * time.Second):
				t.Fatal("the keeper did not release the fenced replica after its streams finished")
			}
			var lastTwo []int
			for len(samples) > 0 {
				lastTwo = append(lastTwo, (<-samples).Open)
			}
			if len(lastTwo) < 2 || lastTwo[len(lastTwo)-1] != 0 || lastTwo[len(lastTwo)-2] != 0 {
				t.Fatalf("the keeper stopped the drain without two empty live results: %v", lastTwo)
			}
			// A later test still needs the original port, so remove this test fence.
			dest.Target.Draining = true
			dest.Target.Ports = []uint32{8082}
			dest.Wait, dest.CheckFence = false, true
			if _, err := sampleFleetKernel(t, exe, b.pid, dest); err != nil {
				t.Fatal(err)
			}
			dest.Target.Draining, dest.CheckFence = false, false
			if _, err := sampleFleetKernel(t, exe, b.pid, dest); err != nil {
				t.Fatal(err)
			}
		})

		want()
		d("--host=unix://"+b.socket, "restart", "replica-1")
		if err := fromCaddy("http://" + vip + ":8080/"); err == nil {
			t.Fatal("the restarted namespace served before its fleet address was restored")
		}
		stamp()
		want()
		d("--host=unix://"+b.socket, "rm", "-f", "replica-1")
		workload(b, "unrelated", nb, replica1)
		if err := fromCaddy("http://" + vip + ":8080/"); err == nil {
			t.Fatal("a sibling container answered at the fleet address")
		}
		workload(b, "replica-1", nb, "10.112.16.53")
		if err := fromCaddy("http://" + vip + ":8080/"); err == nil {
			t.Fatal("the replacement served before the agent stamped it")
		}
		stamp()
		want()
		t.Run("uninstall removes the owned kernel state", func(t *testing.T) {
			uninstall := conflict
			uninstall.Uninstall, uninstall.MeshCleanup = true, true
			paths := slices.Clone(a.d.Ingress)
			const legacy = "10.112.16.53"
			a.d.Ingress = append(a.d.Ingress, &agentv1.MeshIngress{From: aAddress, To: legacy, Port: 8080})
			b.d.Ingress = a.d.Ingress
			for _, n := range []dockerNode{a, b} {
				if err := apply(n, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := fromCaddy("http://" + legacy + ":8080/"); err != nil {
				t.Fatalf("the legacy path did not work before uninstall: %v", err)
			}
			id := d("--host=unix://"+b.socket, "network", "inspect", "-f", "{{.Id}}", nb)
			bridge := "br-" + id[:12]
			pid := d("--host=unix://"+b.socket, "inspect", "-f", "{{.State.Pid}}", "replica-1")
			ns := "/proc/" + b.pid + "/root/proc/" + pid + "/ns/net"
			foreign := "198.51.100.128/26"
			in(b.pid, "ip", "route", "add", "unreachable", foreign, "table", "24629", "proto", "static")

			if _, err := sampleFleetKernel(t, exe, b.pid, uninstall); err != nil {
				t.Fatal(err)
			}
			if got := in(b.pid, "ip", "rule", "show"); strings.Contains(got, "lookup 24629") || !strings.Contains(got, isis) {
				t.Fatalf("uninstall left a fleet rule or removed another rule: %s", got)
			}
			if got := in(b.pid, "ip", "-4", "route", "show", "table", "all", "proto", "242"); got != "" {
				t.Fatalf("uninstall left fleet routes: %s", got)
			}
			if got := in(b.pid, "ip", "route", "show", "table", "24629"); !strings.Contains(got, foreign) {
				t.Fatalf("uninstall removed the foreign route from the fleet table: %s", got)
			}
			in(b.pid, "ip", "route", "del", "unreachable", foreign, "table", "24629", "proto", "static")
			if err := tryIn(b.pid, "nft", "list", "table", "inet", "dockwell_fleet"); err == nil {
				t.Fatal("uninstall left the fleet firewall")
			}
			if got := in(b.pid, "ip", "neigh", "show", "to", vip, "dev", bridge); got != "" {
				t.Fatalf("uninstall left the fleet neighbor: %s", got)
			}
			if got := run("nsenter", "--net="+ns, "--", "ip", "-4", "address", "show", "dev", "lo"); strings.Contains(got, vip) {
				t.Fatalf("uninstall left the namespace address: %s", got)
			}
			if err := fromCaddy("http://" + legacy + ":8080/"); err == nil {
				t.Fatal("uninstall left the live legacy mesh admission")
			}
			if err := exec.CommandContext(t.Context(), "docker", "--host=unix://"+a.socket, "exec", "same-a", "wget", "-T", "2", "-qO-", "http://"+legacy+":8080/").Run(); err != nil {
				t.Fatalf("uninstall removed ordinary service forwarding: %v", err)
			}
			a.d.Ingress, b.d.Ingress = paths, paths
			for _, n := range []dockerNode{a, b} {
				if err := apply(n, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			stamp()
		})

		t.Run("bridge handoff and pending journal cleanup", func(t *testing.T) {
			oldID := d("--host=unix://"+b.socket, "network", "inspect", "-f", "{{.Id}}", nb)
			moved := d("--host=unix://"+b.socket, "network", "create", "--subnet", "172.29.124.0/24", "fleet-moved")
			movedBridge := "br-" + moved[:12]
			d("--host=unix://"+b.socket, "network", "connect", "--ip", "172.29.124.10", moved, "replica-1")
			next := fleetKernelCase{Dir: kernelDir, Docker: b.socket, MeshDir: b.dir, Target: target}
			next.Target.DockerAddress = "172.29.124.10"
			if _, err := sampleFleetKernel(t, exe, b.pid, next); err != nil {
				t.Fatal(err)
			}
			if got := in(b.pid, "ip", "neigh", "show", "to", vip, "dev", "br-"+oldID[:12]); got != "" {
				t.Fatalf("the old bridge still has the permanent neighbor: %s", got)
			}
			if got := in(b.pid, "ip", "route", "get", vip, "mark", fmt.Sprintf("%#x", nftables.FleetRouteMark)); !strings.Contains(got, "dev "+movedBridge) {
				t.Fatalf("the fleet address did not follow its new bridge: %s", got)
			}

			// Recover the persisted, partially applied state of an install
			// that exited after writing its address and neighbor.
			checkpoint := filepath.Join(kernelDir, "fleet-stamps.json")
			raw, err := os.ReadFile(checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			var journal map[string]json.RawMessage
			if err := json.Unmarshal(raw, &journal); err != nil {
				t.Fatal(err)
			}
			journal["Applied"], journal["Pending"] = json.RawMessage(`{}`), journal["Applied"]
			raw, err = json.Marshal(journal)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(checkpoint, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			in(b.pid, "ip", "route", "del", vip+"/32", "dev", movedBridge, "table", "24629")
			next.Clear = true
			if _, err := sampleFleetKernel(t, exe, b.pid, next); err != nil {
				t.Fatal(err)
			}
			if got := in(b.pid, "ip", "neigh", "show", "to", vip, "dev", movedBridge); got != "" {
				t.Fatalf("recovery left a pending neighbor: %s", got)
			}
			if routes := in(b.pid, "ip", "route", "show", "proto", "187"); !strings.Contains(routes, isis) {
				t.Fatalf("fleet cleanup removed an unrelated IS-IS route: %q", routes)
			}
		})
	})
}

func fleetMeasureCaddy(t *testing.T, rtt time.Duration, upstream string, proxyCommand func(...string) *exec.Cmd, stats func() uint64, openPort func()) {
	t.Helper()
	bin := os.Getenv("DOCKWELL_TEST_CADDY")
	dir := t.TempDir()
	marker := filepath.Join(dir, "serving", "route", upstream)
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	openPort()
	url := "http://203.0.113.10:18082/"
	const work = 8
	measure := func(keepalive string) float64 {
		t.Helper()
		config := strings.NewReplacer(":18080", ":18082", "127.0.0.1:1054", "127.0.0.1:1056", `"idle_timeout":"3s"`, keepalive).Replace(string(fleetSpikeCaddyJSON(dir, upstream)))
		path := filepath.Join(dir, "caddy.json")
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := proxyCommand(bin, "run", "--config", path)
		cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
		ownFleetSpikeProcess(t, cmd)
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: work}}
		defer client.CloseIdleConnections()
		send := func() error {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, io.NopCloser(strings.NewReader("x")))
			if err != nil {
				return err
			}
			res, err := client.Do(req)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				return fmt.Errorf("the test Caddy answered %s", res.Status)
			}
			_, err = io.Copy(io.Discard, res.Body)
			return err
		}
		for end := time.Now().Add(5 * time.Second); ; {
			if err := send(); err == nil {
				break
			} else if time.Now().After(end) {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		before := stats()
		start := time.Now()
		end := start.Add(3 * time.Second)
		var all [work][]time.Duration
		var wg sync.WaitGroup
		for i := range all {
			wg.Go(func() {
				for time.Now().Before(end) {
					sent := time.Now()
					if err := send(); err != nil {
						t.Error(err)
						return
					}
					all[i] = append(all[i], time.Since(sent))
				}
			})
		}
		wg.Wait()
		elapsed := time.Since(start)
		opened := stats() - before - 1 // the direct stats read opens one connection
		var times []time.Duration
		for _, samples := range all {
			times = append(times, samples...)
		}
		slices.SortFunc(times, cmp.Compare[time.Duration])
		if len(times) == 0 {
			t.Fatal("no requests completed")
		}
		connectionsPerSecond := float64(opened) / elapsed.Seconds()
		t.Logf("mesh RTT %s, %s: %d POSTs, p95 %s, p99 %s, %.1f new upstream connections/s",
			rtt, keepalive, len(times), times[len(times)*95/100], times[len(times)*99/100], connectionsPerSecond)
		return connectionsPerSecond
	}
	baseline := measure(`"idle_timeout":"2s"`)
	short := measure(`"idle_timeout":"3s"`)
	disabled := measure(`"enabled":false`)
	if disabled <= 5*max(short, baseline) {
		t.Fatalf("the short timeout lost steady-load connection reuse: baseline %.1f/s, short %.1f/s, disabled %.1f/s", baseline, short, disabled)
	}
}
