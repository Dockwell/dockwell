// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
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
	workload := func(n dockerNode, name, nw, ip string) {
		t.Helper()
		d("--host=unix://"+n.socket, "run", "-d", "--name", name, "--network", nw, "--ip", ip, "busybox:1.37", "sh", "-ec",
			"mkdir -p /www; echo "+name+" >/www/index.html; httpd -p 8081 -h /www; exec httpd -f -p 8080 -h /www")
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
		Endpoint: "203.0.113.11:51820", OuterAddress: "203.0.113.11", Networks: []*agentv1.MeshNetwork{pb, pbOther},
	}}
	b.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "a", PublicKey: keys[0], Address: a.d.GetAddress(), ContainerBlock: a.d.GetContainerBlock(),
		Endpoint: "203.0.113.10:51820", OuterAddress: "203.0.113.10", Networks: []*agentv1.MeshNetwork{pa, paOther},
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
	asCaddy := func(args ...string) *exec.Cmd {
		script := "echo $$ > " + filepath.Join(cgroupRoot, cgroup, "cgroup.procs") + "; exec \"$@\""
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

	// Caddy, balancing the domain's requests over both replicas, on a port of A.
	work := t.TempDir()
	admin := filepath.Join(work, "admin.sock")
	config := func(upstreams ...string) []byte {
		var ups []map[string]string
		for _, u := range upstreams {
			ups = append(ups, map[string]string{"dial": u})
		}
		b, _ := json.Marshal(map[string]any{
			"admin": map[string]any{"listen": "unix/" + admin},
			"apps": map[string]any{"http": map[string]any{"servers": map[string]any{"fleet": map[string]any{
				"listen": []string{":18080"}, "automatic_https": map[string]any{"disable": true},
				"routes": []any{map[string]any{"handle": []any{map[string]any{
					"handler": "reverse_proxy", "upstreams": ups,
					"load_balancing":     map[string]any{"selection_policy": map[string]string{"policy": "least_conn"}, "retries": 1, "try_duration": "3s", "try_interval": "250ms"},
					"transport":          map[string]any{"protocol": "http", "dial_timeout": "1s", "keep_alive": map[string]string{"idle_timeout": "2s"}},
					"stream_close_delay": "24h",
				}}}},
			}}}},
		})
		return b
	}
	cfgFile := filepath.Join(work, "caddy.json")
	if err := os.WriteFile(cfgFile, config(replica1+":8080", replica2+":8080"), 0o600); err != nil {
		t.Fatal(err)
	}
	caddy := asCaddy(caddyBin, "run", "--config", cfgFile)
	caddy.Env = append(os.Environ(), "HOME="+work, "XDG_DATA_HOME="+work, "XDG_CONFIG_HOME="+work)
	if err := caddy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = caddy.Process.Kill(); _, _ = caddy.Process.Wait() })
	in(a.pid, "nft", "insert", "rule", "inet", "dockwell", "input", "tcp", "dport", "18080", "accept")
	client := &http.Client{Timeout: 10 * time.Second}
	through := "http://203.0.113.10:18080/"
	seen := map[string]bool{}
	for until := time.Now().Add(15 * time.Second); len(seen) < 2; {
		if res, err := client.Get(through); err == nil {
			body, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				seen[strings.TrimSpace(string(body))] = true
			}
		}
		if time.Now().After(until) {
			t.Fatalf("A's Caddy reached %v of B's two replicas", seen)
		}
	}

	// Under load, replica-1 leaves Caddy's upstreams, its connections end, and only
	// then does it stop: no request fails.
	stop := make(chan struct{})
	var sent, failed, retried, retriedFresh atomic.Int64
	// Caddy closes idle keep-alive connections when it takes a new config, and a
	// connection it has accepted but not read from yet, so a request sent on one
	// at that instant reads EOF or a reset before Caddy saw it (#986). Browsers
	// resend an idempotent request then, so the load does the same, once, and
	// counts it by kind; any other error, a second failure or a status that isn't
	// 200 fails.
	get := func() (*http.Response, bool, error) {
		var reused bool
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, through, http.NoBody)
		if err != nil {
			return nil, false, err
		}
		res, err := client.Do(req)
		return res, reused, err
	}
	var why sync.Map
	var load sync.WaitGroup
	for range 6 {
		load.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				sent.Add(1)
				res, reused, err := get()
				if err != nil && (errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)) {
					retried.Add(1)
					if !reused {
						retriedFresh.Add(1)
					}
					res, _, err = get()
				}
				if err != nil || res.StatusCode != http.StatusOK {
					failed.Add(1)
					why.Store(fmt.Sprintf("%v %v", err, res), true)
				}
				if res != nil {
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
				}
			}
		})
	}
	time.Sleep(time.Second)
	adminClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", admin)
	}}}
	res, err := adminClient.Post("http://caddy/load", "application/json", strings.NewReader(string(config(replica2+":8080"))))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("Caddy didn't take the config that drains replica-1: %v %v", err, res)
	}
	_ = res.Body.Close()
	for until := time.Now().Add(30 * time.Second); ; {
		if out := in(a.pid, "ss", "-Htn", "state", "established", "dst", replica1+":8080"); out == "" {
			break
		}
		if time.Now().After(until) {
			t.Fatal("replica-1 still had connections from A 30 s after it was drained")
		}
		time.Sleep(100 * time.Millisecond)
	}
	d("--host=unix://"+b.socket, "stop", "-t", "1", "replica-1")
	time.Sleep(time.Second)
	close(stop)
	load.Wait()
	if n := failed.Load(); n != 0 {
		var said []string
		why.Range(func(k, _ any) bool { said = append(said, k.(string)); return true })
		t.Fatalf("%d of %d requests failed across the drain: %s", n, sent.Load(), strings.Join(said, "; "))
	}
	t.Logf("%d requests through A's Caddy across the drain of a replica on B, none failed (%d resent once after Caddy closed a connection on reload, %d of them on a new connection)", sent.Load(), retried.Load(), retriedFresh.Load())

	// The paths go: nothing of A reaches B's replica any more.
	a.d.Ingress, b.d.Ingress = nil, nil
	for _, n := range []dockerNode{a, b} {
		if err := apply(n, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := fromCaddy("http://" + replica2 + ":8080/"); err == nil {
		t.Error("with its path gone, Caddy's cgroup still reached the replica")
	}
}
