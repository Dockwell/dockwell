// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

const dockerFixtureImage = "docker:28.2.2-dind"

type wireCase struct {
	Desired      *agentv1.MeshDesired
	Dir          string
	Socket       string
	Action       string
	FirewallHash [32]byte
	// IngressCgroup is the ingress proxy's cgroup and AgentCgroup the agent's, each
	// as /proc says it, and Target what dial-as-agent dials (ADR 0120).
	IngressCgroup string
	AgentCgroup   string
	Target        string
}

// TestMeshNamespaceHelper runs the agent's real kernel path in the selected
// Docker host namespace. The test binary and tooling come from the runner.
func TestMeshNamespaceHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_MESH_NAMESPACE")
	if raw == "" {
		t.Skip("this helper runs in the Docker mesh test")
	}
	var c wireCase
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Dir: c.Dir, Docker: docker.New(c.Socket), Tools: &hosttool.Runner{}, AgentCgroup: c.AgentCgroup}
	if c.IngressCgroup != "" {
		m.IngressCgroup = func(context.Context) string { return c.IngressCgroup }
	}
	if c.Action == "dial-as-agent" {
		// The agent's own probe, from the agent's cgroup, with nothing set on it.
		if err := os.WriteFile(filepath.Join(nftCgroupRoot, c.AgentCgroup, "cgroup.procs"), []byte("0"), 0o600); err != nil {
			t.Fatal(err)
		}
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(t.Context(), "tcp", c.Target)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		return
	}
	if c.Action == "recreate-proxy" {
		// N9: the proxy's cgroup is made again under its name, as when Docker
		// restarts its container. The rules named the old one's ID: the paths aren't
		// ready until the check the five-second repair makes loads them again.
		if err := m.Apply(t.Context(), c.Desired); err != nil {
			t.Fatal(err)
		}
		if !m.IngressReady() {
			t.Fatal("with both cgroups named, the paths read as not ready")
		}
		dir := filepath.Join(nftCgroupRoot, c.IngressCgroup)
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if m.IngressReady() {
			t.Fatal("with the proxy's cgroup made again, the paths still read as ready")
		}
		m.mu.Lock()
		err := m.updateFirewall(t.Context())
		m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if !m.IngressReady() {
			t.Fatal("the rules didn't load again for the proxy's new cgroup")
		}
		return
	}
	if c.Action == "repair" || c.Action == "repair-paused" {
		m.desired, m.running, m.firewallHash = c.Desired, true, c.FirewallHash
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		changed := m.Changed()
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.Maintain(ctx)
		}()
		select {
		case <-ctx.Done():
			t.Fatal("the periodic mesh check did not restore policy")
		case <-changed:
			cancel()
		}
		<-done
		if c.Action == "repair-paused" {
			if m.running || !strings.Contains(m.probeProblem, "DOCKER-USER") {
				t.Fatalf("the mesh did not pause for missing Docker rules: %s", m.probeProblem)
			}
			if _, err := m.firewallState(t.Context()); err != nil {
				t.Fatalf("the mesh table did not return while waiting for Docker: %v", err)
			}
		} else if !m.running || !m.guardPresent(t.Context()) {
			t.Fatalf("the mesh firewall and guard did not recover: %s", m.probeProblem)
		}
		return
	}
	if c.Action == "probe" {
		if err := m.Restore(t.Context()); err != nil {
			t.Fatal(err)
		}
		report := m.Report(t.Context())
		if p := report.GetPeers(); len(p) != 1 || p[0].GetLastHandshakeUnix() == 0 || !p[0].GetProbePassed() {
			t.Fatalf("a verified WireGuard probe was expected: %v", report)
		}
		return
	}
	if err := m.Apply(t.Context(), c.Desired); err != nil {
		t.Fatal(err)
	}
	if c.Desired.GetListenPort() == 0 {
		if _, err := m.firewallState(t.Context()); err == nil {
			t.Fatal("the mesh nftables table survived teardown")
		}
		res, err := m.iptablesCommand(t.Context(), iptables, append([]string{"-C", "DOCKER-USER"}, dockerForwardRule().args...)...)
		if err != nil || res.Code != 1 {
			t.Fatalf("the Docker forwarding rule survived teardown: %v, %v", res, err)
		}
		for _, rule := range meshGuardRules() {
			res, err := m.iptablesCommand(t.Context(), iptablesLegacy, append([]string{"-t", rule.table, "-C", rule.chain}, rule.args...)...)
			if err != nil || res.Code != 1 {
				t.Fatalf("an independent guard rule survived teardown: %v, %v", res, err)
			}
		}
		return
	}
	if c.Action == "bypass-sender" {
		// Deliberately bypass the sender's scope check. The next host must
		// still reject the packet, either by its policy or WireGuard AllowedIPs.
		script := fmt.Sprintf("insert rule %s forward oifname %q meta mark set meta mark | %#x accept\n"+
			"insert rule %s output oifname %q meta mark set meta mark | %#x accept\n",
			table, fleet.Interface, nftables.MeshForwardMark, table, fleet.Interface, nftables.MeshIngressMark)
		if err := m.runNft(t.Context(), script, false); err != nil {
			t.Fatal(err)
		}
	}
	w, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	actual, err := w.Device(fleet.Interface)
	if err != nil || len(actual.Peers) != len(c.Desired.GetPeers()) {
		t.Fatalf("kernel peers differ from the approved set: %v", err)
	}
}

type dockerNode struct {
	id, pid, dir, socket string
	d                    *agentv1.MeshDesired
}

func TestMeshIsolationAndNATOnRealDocker(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run in Docker with NET_ADMIN")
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
		t.Helper()
		return exec.CommandContext(t.Context(), "nsenter", append([]string{"-t", pid, "-n", "--"}, args...)...).Run()
	}
	curl := func(pid, url string) error {
		t.Helper()
		return tryIn(pid, "curl", "--max-time", "2", "--fail", "--silent", url)
	}
	d := func(args ...string) string {
		t.Helper()
		return run("docker", args...)
	}
	wan := d("network", "create", "--subnet", "198.51.100.0/24", "dockwell-mesh-test")
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", wan).Run() })
	start := func(network, image string, opts ...string) (container, pid string) {
		t.Helper()
		args := append([]string{"run", "-d", "--network", network}, opts...)
		c := d(append(args, image, "sleep", "infinity")...)
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", c).Run() })
		return c, d("inspect", "-f", "{{.State.Pid}}", c)
	}
	node := func(network string, opts ...string) dockerNode {
		t.Helper()
		top := t.TempDir()
		socket := filepath.Join(top, "docker.sock")
		opts = append(opts, "--privileged", "--cgroupns=private", "--sysctl", "net.ipv4.ip_forward=1", "--entrypoint", "", "-v", top+":/dw")
		container, pid := start(network, dockerFixtureImage, opts...)
		keyDir := filepath.Join(top, "agent")
		return dockerNode{id: container, pid: pid, dir: keyDir, socket: socket}
	}
	a := node(wan, "--ip", "198.51.100.10")
	_, router := start(wan, "busybox:1.37", "--ip", "198.51.100.20", "--cap-add", "NET_ADMIN", "--sysctl", "net.ipv4.ip_forward=1")
	_, outsider := start(wan, "busybox:1.37", "--ip", "198.51.100.30", "--cap-add", "NET_ADMIN")
	b := node("none")
	run("ip", "link", "add", "dw-mesh-lan", "type", "veth", "peer", "name", "dw-mesh-nat")
	run("ip", "link", "set", "dw-mesh-lan", "netns", router)
	run("ip", "link", "set", "dw-mesh-nat", "netns", b.pid)
	in(router, "ip", "link", "set", "dw-mesh-lan", "up")
	in(b.pid, "ip", "link", "set", "dw-mesh-nat", "up")
	in(router, "ip", "addr", "add", "192.0.2.1/30", "dev", "dw-mesh-lan")
	in(b.pid, "ip", "addr", "add", "192.0.2.2/30", "dev", "dw-mesh-nat")
	in(b.pid, "ip", "route", "add", "default", "via", "192.0.2.1")
	in(router, "nft", "add", "table", "ip", "wire_nat")
	in(router, "nft", "add", "chain", "ip", "wire_nat", "post", "{ type nat hook postrouting priority srcnat; policy accept; }")
	in(router, "nft", "add", "rule", "ip", "wire_nat", "post", "oifname", "eth0", "masquerade")

	// Both nested daemons use the nft-backed iptables tool, just as the
	// agents running from the Ubuntu host do.
	for _, n := range []dockerNode{a, b} {
		d("exec", n.id, "sh", "-ec", "command -v iptables-nft; ln -sf \"$(command -v iptables-nft)\" /usr/local/bin/iptables")
	}
	daemon := func(n dockerNode) *docker.Client {
		t.Helper()
		d("exec", "-d", n.id, "sh", "-ec",
			"exec /usr/local/bin/dind dockerd --host=unix:///dw/docker.sock --pidfile=/dw/dockerd.pid --storage-driver=vfs >/dw/dockerd.log 2>&1")
		client := docker.New(n.socket)
		for until := time.Now().Add(30 * time.Second); ; {
			if err := client.Ping(t.Context()); err == nil {
				break
			} else if time.Now().After(until) {
				logs, _ := os.ReadFile(filepath.Join(filepath.Dir(n.socket), "dockerd.log"))
				t.Fatalf("nested Docker did not start: %v\n%s", err, logs)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return client
	}
	restartDocker := func(n dockerNode) {
		t.Helper()
		pidFile := filepath.Join(filepath.Dir(n.socket), "dockerd.pid")
		pid, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		d("exec", n.id, "kill", "-TERM", string(bytes.TrimSpace(pid)))
		for until := time.Now().Add(30 * time.Second); ; {
			if _, err := os.Stat(pidFile); os.IsNotExist(err) {
				break
			}
			if time.Now().After(until) {
				t.Fatal("the nested Docker daemon did not stop")
			}
			time.Sleep(100 * time.Millisecond)
		}
		_ = daemon(n)
	}
	ca, cb := daemon(a), daemon(b)
	in(a.pid, "sysctl", "-qw", "net.ipv4.conf.all.rp_filter=0", "net.ipv4.conf.default.rp_filter=0")
	image := filepath.Join(t.TempDir(), "busybox.tar")
	d("save", "-o", image, "busybox:1.37")
	for _, n := range []dockerNode{a, b} {
		d("--host=unix://"+n.socket, "load", "-i", image)
	}

	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 2)
	hostRange, pool, _ := fleet.Ranges(fleet.DefaultOverlay, fleet.DefaultPool)
	var keys [2]wgtypes.Key
	for i, n := range []*dockerNode{&a, &b} {
		local, block := fleet.Server(hostRange, pool, uint32(i+1))
		m := Manager{Dir: n.dir}
		if err := m.loadKey(); err != nil {
			t.Fatal(err)
		}
		keys[i] = m.key.PublicKey()
		n.d = &agentv1.MeshDesired{
			Address: local.String(), ContainerBlock: block.String(),
			OverlayRange: hostRange.String(), ContainerPool: pool.String(), ListenPort: fleet.Port, PublicKey: keys[i][:], Generation: 1,
		}
	}
	makeNetwork := func(n dockerNode, client *docker.Client, scope, suffix string) (string, *agentv1.MeshNetwork) {
		t.Helper()
		m := &Manager{Dir: n.dir, Docker: client, running: true, desired: n.d}
		req := &docker.NetworkCreate{Name: docker.Project(scope) + "_" + suffix, Driver: "bridge"}
		if err := m.ConfigureNetwork(t.Context(), req, docker.Project(scope)); err != nil {
			t.Fatal(err)
		}
		if _, err := client.CreateNetwork(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		held, err := client.NetworkNamed(t.Context(), req.Name)
		if err != nil || held.Options["com.docker.network.bridge.gateway_mode_ipv4"] != "nat" ||
			held.Options["com.docker.network.bridge.trusted_host_interfaces"] != fleet.Interface || held.Labels[labelScope] != scope {
			t.Fatalf("nested Docker did not preserve protected options and scope: %v", err)
		}
		return req.Name, &agentv1.MeshNetwork{Scope: scope, Subnet: req.Labels[labelSubnet]}
	}
	na, pa := makeNetwork(a, ca, env[0], "default")
	nb, pb := makeNetwork(b, cb, env[0], "default")
	nOther, pOther := makeNetwork(b, cb, env[1], "default")
	workload := func(n dockerNode, name, nw, ip, publish string) string {
		t.Helper()
		args := []string{
			"--host=unix://" + n.socket, "run", "-d", "--restart=always", "--cap-add", "NET_ADMIN",
			"--name", name, "--network", nw, "--ip", ip,
		}
		if publish != "" {
			args = append(args, "-p", publish)
		}
		return d(append(args, "busybox:1.37", "sh", "-ec",
			"mkdir -p /www; echo okay >/www/index.html; httpd -p 8080 -h /www; exec httpd -f -p 8081 -h /www")...)
	}
	const ipA, ipB, ipOther = "10.112.0.10", "10.112.16.10", "10.112.16.70"
	appA := workload(a, "app-a", na, ipA, "18080:8080")
	appB := workload(b, "app-b", nb, ipB, "")
	_ = workload(b, "other", nOther, ipOther, "127.0.0.1:18082:8080")
	a.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "b", PublicKey: keys[1][:], Address: b.d.GetAddress(), ContainerBlock: b.d.GetContainerBlock(),
		OuterAddress: "198.51.100.20", Networks: []*agentv1.MeshNetwork{pb, pOther},
	}}
	b.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "a", PublicKey: keys[0][:], Address: a.d.GetAddress(), ContainerBlock: a.d.GetContainerBlock(),
		Endpoint: "198.51.100.10:51820", OuterAddress: "198.51.100.10", KeepAlive: true, Networks: []*agentv1.MeshNetwork{pa},
	}}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runCase := func(n dockerNode, action string, hash [32]byte) {
		t.Helper()
		raw, err := json.Marshal(wireCase{Dir: n.dir, Socket: n.socket, Desired: n.d, Action: action, FirewallHash: hash})
		if err != nil {
			t.Fatal(err)
		}
		in(n.pid, "env", "DOCKWELL_MESH_NAMESPACE="+string(raw), exe, "-test.run=^TestMeshNamespaceHelper$")
	}
	configure := func(n dockerNode, action string) {
		t.Helper()
		runCase(n, action, [32]byte{})
	}
	base, err := (nftables.Table{DenyRest: true}).Script()
	if err != nil {
		t.Fatal(err)
	}
	loadBase := func(n dockerNode) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "nsenter", "-t", n.pid, "-n", "--", "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(base)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("load Dockwell's standard firewall: %v %s", err, out)
		}
	}
	loadBase(a)
	loadBase(b)
	configure(a, "")
	configure(b, "")

	ping := func(n dockerNode, app, target string, extra ...string) error {
		args := []string{"--host=unix://" + n.socket, "exec", app, "ping", "-c", "1", "-W", "1"}
		return exec.CommandContext(t.Context(), "docker", append(append(args, extra...), target)...).Run()
	}
	reaches := func(whom string) {
		t.Helper()
		for until := time.Now().Add(12 * time.Second); ; {
			if ping(b, appB, ipA) == nil && ping(a, appA, ipB) == nil {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("same environment couldn't connect through NAT before %s", whom)
			}
		}
	}
	reaches("isolation checks")
	fetch := func(n dockerNode, app, url string) error {
		t.Helper()
		return exec.CommandContext(t.Context(), "docker", "--host=unix://"+n.socket, "exec", app, "wget", "-T", "2", "-qO-", url).Run()
	}
	in(b.pid, "nft", "add", "table", "inet", "mesh_test")
	in(b.pid, "nft", "add", "chain", "inet", "mesh_test", "source", "{ type filter hook forward priority -159; policy accept; }")
	checkSource := func(app, source, counter string) {
		t.Helper()
		in(b.pid, "nft", "add", "counter", "inet", "mesh_test", counter)
		in(b.pid, "nft", "add", "rule", "inet", "mesh_test", "source", "iifname", fleet.Interface,
			"ip", "saddr", source, "ip", "daddr", ipB, "tcp", "dport", "8081", "counter", "name", counter)
		if err := fetch(a, app, "http://"+ipB+":8081/"); err != nil {
			t.Fatalf("the authorized unpublished service did not respond from %s: %v", source, err)
		}
		if state := in(b.pid, "nft", "list", "counter", "inet", "mesh_test", counter); strings.Contains(state, "packets 0") {
			t.Fatalf("the receiver never saw the original source %s: %s", source, state)
		}
	}
	checkSource(appA, ipA, "before")

	// Docker installs another MASQUERADE rule when a bridge is created
	// after activation. The receiving host must still see its container IP.
	late, advertised := makeNetwork(a, ca, env[0], "late")
	const lateIP = "10.112.0.74"
	appLate := workload(a, "app-late", late, lateIP, "")
	b.d.Peers[0].Networks = append(b.d.Peers[0].Networks, advertised)
	configure(a, "")
	configure(b, "")
	checkSource(appLate, lateIP, "after")
	configure(a, "probe")
	// Count packets that clear the mesh input hook. Both WAN sources have
	// identical routes to the Docker host, but only the NAT router is allowed.
	in(a.pid, "nft", "add", "table", "inet", "mesh_test")
	in(a.pid, "nft", "add", "chain", "inet", "mesh_test", "wan_udp", "{ type filter hook input priority -9; policy accept; }")
	for _, src := range []string{"198.51.100.20", "198.51.100.30"} {
		in(a.pid, "nft", "add", "rule", "inet", "mesh_test", "wan_udp", "ip", "saddr", src, "udp", "dport", "51820", "counter")
	}
	in(router, "bash", "-c", "echo check >/dev/udp/198.51.100.10/51820")
	in(outsider, "bash", "-c", "echo check >/dev/udp/198.51.100.10/51820")
	counts := in(a.pid, "nft", "list", "chain", "inet", "mesh_test", "wan_udp")
	if strings.Contains(counts, "198.51.100.20 udp dport 51820 counter packets 0 ") ||
		!strings.Contains(counts, "198.51.100.30 udp dport 51820 counter packets 0 ") {
		t.Fatalf("the UDP allow list counted the wrong traffic: %s", counts)
	}
	if err := ping(a, appA, ipOther); err == nil {
		t.Fatal("a different environment crossed the mesh")
	}
	// The other environment publishes only on localhost. Docker nevertheless
	// allows direct access via its trusted WireGuard interface. Prove the
	// direct path with a reviewed link before removing the receiver's approval.
	a.d.Peers[0].Links = []*agentv1.MeshLink{{LocalSubnet: pa.Subnet, LocalScope: env[0], RemoteSubnet: pOther.Subnet, RemoteScope: env[1]}}
	b.d.Peers[0].Links = []*agentv1.MeshLink{{RemoteSubnet: pa.Subnet, RemoteScope: env[0], LocalSubnet: pOther.Subnet, LocalScope: env[1]}}
	configure(a, "")
	configure(b, "")
	published := "http://" + ipOther + ":8080/"
	// Use Docker's published-port rule for this positive control. The
	// mesh exception for unpublished ports would otherwise mask that path.
	in(b.pid, append([]string{"iptables", "-D", "DOCKER-USER"}, dockerForwardRule().args...)...)
	if err := fetch(a, appA, published); err != nil {
		t.Fatalf("the linked peer couldn't reach the localhost-published port directly: %v", err)
	}
	a.d.Peers[0].Links, b.d.Peers[0].Links = nil, nil
	configure(a, "bypass-sender")
	configure(b, "")
	reaches("receiving-side check")
	if err := fetch(a, appA, published); err == nil {
		t.Fatal("the receiver exposed another environment's published port when the sender bypassed its rules")
	}

	// Start with the healthy table hash and remove one of the independent
	// guards. The next maintenance check has to repair it even though the
	// nftables table, Docker rule and link are unchanged.
	state, err := exec.CommandContext(t.Context(), "nsenter", "-t", b.pid, "-n", "--",
		"nft", "-nn", "list", "table", "inet", "dockwell_mesh").Output()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(state)
	guard := meshGuardRules()[0]
	in(b.pid, append([]string{"iptables-legacy", "-t", guard.table, "-D", guard.chain}, guard.args...)...)
	runCase(b, "repair", hash)
	reaches("restored independent guard")

	// Flush the receiver's entire nftables ruleset, including Docker's
	// chains. The independent guard still drops tunnel packets.
	in(b.pid, "nft", "flush", "ruleset")
	if err := fetch(a, appA, published); err == nil {
		t.Fatal("flushing the nftables ruleset exposed another environment's published port")
	}
	if err := ping(a, appA, ipB); err == nil {
		t.Fatal("the tunnel forwarded traffic with the nftables ruleset absent")
	}
	runCase(b, "repair-paused", hash)
	if err := tryIn(b.pid, "ip", "link", "show", "dev", fleet.Interface); err == nil {
		t.Fatal("the tunnel stayed up while Docker's forwarding chains were missing")
	}
	restartDocker(b)
	loadBase(b)
	runCase(b, "repair", hash)
	reaches("restored receiver rules")
	if err := fetch(a, appA, published); err == nil {
		t.Fatal("restoring the receiver's rules exposed another environment")
	}
	d("--host=unix://"+a.socket, "exec", appA, "ip", "addr", "add", "10.112.16.75/32", "dev", "eth0")
	in(a.pid, "nft", "add", "chain", "inet", "mesh_test", "spoof", "{ type filter hook forward priority -9; policy accept; }")
	in(a.pid, "nft", "add", "rule", "inet", "mesh_test", "spoof", "oifname", fleet.Interface, "ip", "saddr", "10.112.16.75", "counter")
	reaches("spoof check")
	if err := ping(a, appA, ipB, "-I", "10.112.16.75"); err == nil {
		t.Fatal("the receiver accepted a source outside the sender's assigned block")
	}
	if got := in(a.pid, "nft", "list", "chain", "inet", "mesh_test", "spoof"); strings.Contains(got, "counter packets 0 ") {
		t.Fatalf("the forged source did not reach the sender's WireGuard egress: %s", got)
	}
	d("--host=unix://"+a.socket, "exec", appA, "ip", "addr", "del", "10.112.16.75/32", "dev", "eth0")

	// The host port is reachable on B's LAN. Alternate the sender bypass
	// so a drop on B cannot be mistaken for A's own output protection.
	// The Docker host image's busybox has no httpd, so serve from a busybox
	// container that shares the host container's network namespace.
	d("run", "-d", "--rm", "--network", "container:"+b.id, "busybox:1.37", "sh", "-ec",
		"mkdir -p /www; echo okay >/www/index.html; exec httpd -f -p 18081 -h /www")
	in(b.pid, "nft", "insert", "rule", "inet", "dockwell", "input", "tcp", "dport", "18081", "accept")
	configure(a, "bypass-sender")
	reaches("host-port check")
	if err := curl(router, "http://192.0.2.2:18081/"); err != nil {
		t.Fatalf("the host port's LAN control did not respond: %v", err)
	}
	if err := curl(a.pid, "http://"+strings.TrimSuffix(b.d.GetAddress(), "/32")+":18081/"); err == nil {
		t.Fatal("the receiving host exposed a TCP port over the mesh")
	}
	in(a.pid, "ip", "-6", "addr", "add", "fd56::1/128", "dev", fleet.Interface, "nodad")
	in(b.pid, "ip", "-6", "addr", "add", "fd56::2/128", "dev", fleet.Interface, "nodad")
	in(a.pid, "ip", "-6", "route", "add", "fd56::2/128", "dev", fleet.Interface)
	reaches("IPv6 check")
	if err := tryIn(a.pid, "ping", "-6", "-c", "1", "-W", "1", "fd56::2"); err == nil {
		t.Fatal("the IPv4 mesh accepted IPv6 traffic")
	}

	a.d.Peers = nil
	configure(a, "")
	if err := ping(b, appB, ipA); err == nil {
		t.Fatal("the removed peer still reached a container")
	}

	// Remove the agent's kernel state, then restart the Docker daemon alone.
	// Docker must still protect listening but unpublished container ports.
	a.d = &agentv1.MeshDesired{Generation: 2}
	configure(a, "")
	in(a.pid, "nft", "delete", "table", "inet", "dockwell")
	restartDocker(a)
	in(outsider, "ip", "route", "add", ipA+"/32", "via", "198.51.100.10")
	for until := time.Now().Add(12 * time.Second); ; {
		if curl(outsider, "http://198.51.100.10:18080/") == nil && curl(a.pid, "http://"+ipA+":8081/") == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("after Docker restart the positive controls did not respond")
		}
	}
	if err := curl(outsider, "http://"+ipA+":8081/"); err == nil {
		t.Fatal("Docker exposed an unpublished container port without Dockwell's rules loaded")
	}
}
