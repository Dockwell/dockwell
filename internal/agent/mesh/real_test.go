// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/backup"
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
	DNSNetworks   []string
	DNSUpstream   string
	Volume        *meshVolumeCase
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
	if c.Volume != nil {
		volumeNamespace(t, &c)
		return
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
	if c.Action == "force-old-inner-key" {
		data, err := os.ReadFile(filepath.Join(c.Dir, "test-old-key"))
		if err != nil {
			t.Fatal(err)
		}
		key, err := wgtypes.ParseKey(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		w, err := wgctrl.New()
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if err := w.ConfigureDevice(fleet.Interface, wgtypes.Config{PrivateKey: &key}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if c.Action == "wireguard-only" {
		if err := m.loadKey(); err != nil {
			t.Fatal(err)
		}
		if err := configureKernel(c.Desired, &m.key); err != nil {
			t.Fatal(err)
		}
		return
	}
	if c.Action == "bind-host-dns" {
		lc := net.ListenConfig{}
		udp, err := lc.ListenPacket(t.Context(), "udp4", "0.0.0.0:53")
		if err != nil {
			t.Fatal(err)
		}
		defer udp.Close()
		packet := ipv4.NewPacketConn(udp)
		if err := packet.SetControlMessage(ipv4.FlagDst, true); err != nil {
			t.Fatal(err)
		}
		tcp, err := lc.Listen(t.Context(), "tcp4", "0.0.0.0:53")
		if err != nil {
			t.Fatal(err)
		}
		defer tcp.Close()
		go func() {
			var raw [512]byte
			for {
				n, local, from, err := packet.ReadFrom(raw[:])
				if err != nil {
					return
				}
				var q dnsmessage.Message
				if q.Unpack(raw[:n]) != nil || len(q.Questions) != 1 {
					continue
				}
				name := q.Questions[0].Name.String()
				if name != "public.example." && name != "explicit.production.dockwell.internal." {
					continue
				}
				q.Response = true
				if q.Questions[0].Type == dnsmessage.TypeA {
					q.Answers = []dnsmessage.Resource{{
						Header: dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Class: dnsmessage.ClassINET},
						Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 53}},
					}}
				}
				if reply, err := q.Pack(); err == nil {
					// The wildcard also receives fallback queries DNATed to
					// loopback. Reply from the queried address so conntrack
					// can translate the answer back to the resolver alias.
					_, _ = packet.WriteTo(reply, &ipv4.ControlMessage{Src: local.Dst}, from)
				}
			}
		}()
		if err := writeFile(filepath.Join(c.Dir, "host-dns-ready"), nil); err != nil {
			t.Fatal(err)
		}
		<-t.Context().Done()
		return
	}
	if c.Action == "serve-dns" {
		if c.DNSUpstream != "" {
			ups := dnsUpstreams(nil, []byte("nameserver "+c.DNSUpstream))
			m.dns.upstreams.Store(&ups)
		}
		if err := m.Restore(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := m.refreshDNS(t.Context()); err != nil {
			t.Fatal(err)
		}
		addresses := map[string][]string{}
		for _, network := range c.DNSNetworks {
			req := &docker.CreateRequest{HostConfig: docker.HostConfig{NetworkMode: network}}
			if err := m.ConfigureDNS(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			addresses[network] = req.HostConfig.DNS
		}
		fmt.Fprintf(os.Stderr, "mesh DNS: injected=%v upstreams=%v status=%q\n", addresses, m.dns.upstreams.Load(), m.dnsStatus())
		raw, err := json.Marshal(addresses)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeFile(filepath.Join(c.Dir, "dns-ready"), raw); err != nil {
			t.Fatal(err)
		}
		<-t.Context().Done()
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

// logDockerDNSFailure reads both sides of the nested resolver path while the
// containers and the agent are still running. A failed probe leaves the rest
// of the diagnostic available.
func logDockerDNSFailure(t *testing.T, node dockerNode, app, name string) {
	t.Helper()
	probe := func(label, command string, args ...string) string {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, command, args...).CombinedOutput()
		t.Logf("Docker DNS %s (%v):\n%s", label, err, out)
		return strings.TrimSpace(string(out))
	}
	nested := "--host=unix://" + node.socket
	probe("resolv.conf", "docker", nested, "exec", app, "cat", "/etc/resolv.conf")
	pid := probe("workload PID", "docker", nested, "inspect", "--format", "{{.State.Pid}}", app)
	probe("workload resolver rules", "docker", "exec", node.id, "nsenter", "-t", pid, "-n", "--", "iptables-nft-save")
	probe("workload loopback", "docker", "exec", node.id, "nsenter", "-t", pid, "-n", "--", "ip", "addr", "show", "lo")
	for _, family := range []string{"A", "AAAA"} {
		probe(family, "docker", nested, "exec", app, "nslookup", "-type="+family, "-timeout=1", "-retry=1", name)
	}
	probe("host nftables ruleset", "nsenter", "-t", node.pid, "-n", "--", "nft", "list", "ruleset")
	probe("agent DNS log", "tail", "-n", "40", filepath.Join(node.dir, "dns.log"))
	probe("dockerd log", "tail", "-n", "60", filepath.Join(filepath.Dir(node.socket), "dockerd.log"))
}

func TestMeshIsolationAndNATOnRealDocker(t *testing.T) {
	testMeshOnRealDocker(t)
}

func testMeshOnRealDocker(t *testing.T) {
	t.Helper()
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
		// Volume inspect must report a path the namespace helper can stat from the host.
		opts = append(opts, "--privileged", "--cgroupns=private", "--sysctl", "net.ipv4.ip_forward=1",
			"--entrypoint", "", "-v", top+":/dw", "-v", top+":"+top)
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
			`exec /usr/local/bin/dind dockerd --host=unix:///dw/docker.sock --pidfile=/dw/dockerd.pid --storage-driver=vfs --data-root "$1" >/dw/dockerd.log 2>&1`,
			"sh", filepath.Join(filepath.Dir(n.socket), "docker-data"))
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
	var keys, relayKeys [2]wgtypes.Key
	for i, n := range []*dockerNode{&a, &b} {
		local, block := fleet.Server(hostRange, pool, uint32(i+1))
		m := Manager{Dir: n.dir}
		if err := m.loadKey(); err != nil {
			t.Fatal(err)
		}
		keys[i] = m.key.PublicKey()
		relayKeys[i] = transitKey(&m.key).PublicKey()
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
	loadBase := func(n dockerNode) {
		t.Helper()
		manager := &Manager{Docker: docker.New(n.socket)}
		networks, err := manager.localNetworks(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var bridges []string
		for _, network := range networks {
			bridges = append(bridges, network.bridge)
		}
		base, err := (nftables.Table{DenyRest: true, DockerInterfaces: bridges}).Script()
		if err != nil {
			t.Fatal(err)
		}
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
	t.Run("FleetVolumeMoves", func(t *testing.T) { moveMeshDockerVolume(t, exe, a, b, d) })

	t.Run("TestFleetBuildArrivesByDigestOnRealDocker", func(t *testing.T) {
		if os.Getenv("DOCKWELL_TEST_FLEET_IMAGE_HELPER") == "" {
			t.Skip("the fleet image test requires the agent test binary")
		}
		// Give the outsider its own authenticated WireGuard identity for this
		// fixture. It has a live tunnel but no planned image path through it.
		third := dockerNode{pid: outsider, dir: t.TempDir()}
		m := &Manager{Dir: third.dir}
		if err := m.loadKey(); err != nil {
			t.Fatal(err)
		}
		key := m.key.PublicKey()
		address, block := fleet.Server(hostRange, pool, 3)
		third.d = &agentv1.MeshDesired{Address: address.String(), ContainerBlock: block.String(), ListenPort: fleet.Port, Peers: []*agentv1.MeshPeer{
			{ServerId: "a", PublicKey: keys[0][:], Address: a.d.GetAddress(), ContainerBlock: a.d.GetContainerBlock(), Endpoint: "198.51.100.10:51820"},
		}}
		original := a.d
		a.d = proto.CloneOf(a.d)
		a.d.Peers = append(a.d.Peers, &agentv1.MeshPeer{ServerId: "c", PublicKey: key[:], Address: address.String(), ContainerBlock: block.String(), OuterAddress: "198.51.100.30"})
		t.Cleanup(func() {
			a.d = original
			configure(a, "")
			in(outsider, "ip", "link", "del", fleet.Interface)
		})
		configure(a, "")
		configure(third, "wireguard-only")
		fleetBuildFixture(t, a, b, third, d)
	})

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

	t.Run("nested relay, discovery and rotation", func(t *testing.T) {
		c := node("none")
		_, routerC := start(wan, "busybox:1.37", "--ip", "198.51.100.40", "--cap-add", "NET_ADMIN", "--sysctl", "net.ipv4.ip_forward=1")
		run("ip", "link", "add", "dw-relay-lan", "type", "veth", "peer", "name", "dw-relay-nat")
		run("ip", "link", "set", "dw-relay-lan", "netns", routerC)
		run("ip", "link", "set", "dw-relay-nat", "netns", c.pid)
		in(routerC, "ip", "link", "set", "dw-relay-lan", "up")
		in(c.pid, "ip", "link", "set", "dw-relay-nat", "up")
		in(routerC, "ip", "addr", "add", "192.0.2.5/30", "dev", "dw-relay-lan")
		in(c.pid, "ip", "addr", "add", "192.0.2.6/30", "dev", "dw-relay-nat")
		in(c.pid, "ip", "route", "add", "default", "via", "192.0.2.5")
		in(routerC, "nft", "add", "table", "ip", "wire_nat")
		in(routerC, "nft", "add", "chain", "ip", "wire_nat", "post", "{ type nat hook postrouting priority srcnat; policy accept; }")
		in(routerC, "nft", "add", "rule", "ip", "wire_nat", "post", "oifname", "eth0", "masquerade")
		d("exec", c.id, "sh", "-ec", `ln -sf "$(command -v iptables-nft)" /usr/local/bin/iptables`)
		cc := daemon(c)
		d("--host=unix://"+c.socket, "load", "-i", image)
		local, block := fleet.Server(hostRange, pool, 3)
		keyC := &Manager{Dir: c.dir}
		if err := keyC.loadKey(); err != nil {
			t.Fatal(err)
		}
		pubC := keyC.key.PublicKey()
		c.d = &agentv1.MeshDesired{
			Address: local.String(), ContainerBlock: block.String(),
			OverlayRange: hostRange.String(), ContainerPool: pool.String(), ListenPort: fleet.Port, PublicKey: pubC[:], Generation: 1,
		}
		nc, pc := makeNetwork(c, cc, env[0], "default")
		ncOther, pcOther := makeNetwork(c, cc, env[1], "default")
		const ipC = "10.112.32.10"
		const ipCOther = "10.112.32.70"
		privateName := fleet.DNSName("api", "production")
		ta, tb, tc := fleet.TransitAddress(pool, 1), fleet.TransitAddress(pool, 2), fleet.TransitAddress(pool, 3)
		relay := &agentv1.MeshPeer{
			ServerId: "a", PublicKey: relayKeys[0][:], Address: ta.String(),
			OuterAddress: "198.51.100.10", Endpoint: "198.51.100.10:51821", KeepAlive: true,
		}
		relayC := transitKey(&keyC.key).PublicKey()
		a.d.Transit = &agentv1.MeshTransit{
			Address: ta.String(), Forward: []string{tb.String(), tc.String()},
			Peers: []*agentv1.MeshPeer{
				{ServerId: "b", PublicKey: relayKeys[1][:], Address: tb.String(), Roaming: true},
				{ServerId: "c", PublicKey: relayC[:], Address: tc.String(), Roaming: true},
			},
		}
		// Keep the relay's primary device empty to prove this path is end-to-end.
		a.d.Peers = nil
		b.d.Transit = &agentv1.MeshTransit{Address: tb.String(), Peers: []*agentv1.MeshPeer{relay}, Forward: []string{tc.String()}}
		b.d.Peers = append(b.d.Peers, &agentv1.MeshPeer{
			ServerId: "c", PublicKey: pubC[:], Address: c.d.GetAddress(),
			ContainerBlock: c.d.GetContainerBlock(), Endpoint: fmt.Sprintf("%s:%d", tc.Addr(), fleet.Port),
			KeepAlive: true, Networks: []*agentv1.MeshNetwork{pc, pcOther},
		})
		c.d.Transit = &agentv1.MeshTransit{Address: tc.String(), Peers: []*agentv1.MeshPeer{relay}, Forward: []string{tb.String()}}
		c.d.Peers = []*agentv1.MeshPeer{
			{
				ServerId: "a", PublicKey: keys[0][:], Address: a.d.GetAddress(), ContainerBlock: a.d.GetContainerBlock(),
				OuterAddress: "198.51.100.10", Endpoint: "198.51.100.10:51820", KeepAlive: true, Networks: []*agentv1.MeshNetwork{pa, advertised},
			},
			{
				ServerId: "b", PublicKey: keys[1][:], Address: b.d.GetAddress(), ContainerBlock: b.d.GetContainerBlock(),
				Endpoint: fmt.Sprintf("%s:%d", tb.Addr(), fleet.Port), KeepAlive: true, Networks: []*agentv1.MeshNetwork{pb},
			},
		}
		c.d.DnsRecords = fleet.RecordsForReplica("b", "api", "production", "example", ipB, pb, []*agentv1.MeshNetwork{pc, pcOther}, nil)
		loadBase(c)
		hostRaw, err := json.Marshal(wireCase{Dir: c.dir, Action: "bind-host-dns"})
		if err != nil {
			t.Fatal(err)
		}
		hostDNS := exec.CommandContext(t.Context(), "nsenter", "-t", c.pid, "-n", "--", "env", "DOCKWELL_MESH_NAMESPACE="+string(hostRaw), exe, "-test.run=^TestMeshNamespaceHelper$")
		hostDNS.Stdout, hostDNS.Stderr = os.Stdout, os.Stderr
		if err := hostDNS.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = hostDNS.Process.Kill(); _ = hostDNS.Wait() })
		for until := time.Now().Add(10 * time.Second); ; {
			if _, err := os.Stat(filepath.Join(c.dir, "host-dns-ready")); err == nil {
				break
			}
			if time.Now().After(until) {
				t.Fatal("the wildcard host DNS fixture did not start")
			}
			time.Sleep(50 * time.Millisecond)
		}
		configure(a, "")
		configure(b, "")
		configure(c, "")

		startDNS := func() (map[string][]string, func()) {
			t.Helper()
			ready := filepath.Join(c.dir, "dns-ready")
			if err := os.Remove(ready); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			raw, err := json.Marshal(wireCase{Dir: c.dir, Socket: c.socket, Action: "serve-dns", DNSNetworks: []string{nc, ncOther}, DNSUpstream: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			dns := exec.CommandContext(t.Context(), "nsenter", "-t", c.pid, "-n", "--", "env", "DOCKWELL_MESH_NAMESPACE="+string(raw), exe, "-test.run=^TestMeshNamespaceHelper$")
			dnsLog, err := os.OpenFile(filepath.Join(c.dir, "dns.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dnsLog.Close() })
			dns.Stdout, dns.Stderr = dnsLog, dnsLog
			if err := dns.Start(); err != nil {
				t.Fatal(err)
			}
			stop := sync.OnceFunc(func() {
				_ = dns.Process.Kill()
				_ = dns.Wait()
			})
			t.Cleanup(stop)
			for until := time.Now().Add(10 * time.Second); ; {
				if data, err := os.ReadFile(ready); err == nil {
					var addresses map[string][]string
					if err := json.Unmarshal(data, &addresses); err != nil {
						t.Fatal(err)
					}
					return addresses, stop
				}
				if time.Now().After(until) {
					log, _ := os.ReadFile(dnsLog.Name())
					t.Fatalf("the restored DNS listeners did not become ready:\n%s", log)
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		dnsAddresses, stopDNS := startDNS()
		work := func(name, network, address string) string {
			if len(dnsAddresses[network]) != 2 {
				t.Fatalf("mesh did not configure a private resolver and host fallback for %s: %v", network, dnsAddresses)
			}
			return d("--host=unix://"+c.socket, "run", "-d", "--name", name, "--network", network, "--ip", address,
				"--dns", dnsAddresses[network][0], "--dns", dnsAddresses[network][1], "busybox:1.37", "sleep", "infinity")
		}
		appC := work("app-c", nc, ipC)
		appCOther := work("app-c-other", ncOther, ipCOther)
		nslookup := func(app, name string) string {
			// BusyBox may exit nonzero when its AAAA lookup has no answers.
			out, _ := exec.CommandContext(t.Context(), "docker", "--host=unix://"+c.socket, "exec", app, "nslookup", name).CombinedOutput()
			return string(out)
		}
		relayReady := func() {
			t.Helper()
			for until := time.Now().Add(35 * time.Second); ; {
				if fetch(c, appC, "http://"+privateName+":8081/") == nil && ping(b, appB, ipC) == nil {
					return
				}
				if time.Now().After(until) {
					t.Fatalf("the outbound-only tunnel did not recover: %s", nslookup(appC, privateName))
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		relayReady()
		if got := nslookup(appCOther, privateName); !strings.Contains(got, "NXDOMAIN") || strings.Contains(got, ipB) {
			t.Fatalf("another environment saw the private address: %s", got)
		}
		gateway := func(n *agentv1.MeshNetwork) string {
			return netip.MustParsePrefix(n.GetSubnet()).Addr().Next().String()
		}
		if got := d("--host=unix://"+c.socket, "exec", appC, "nslookup", "-type=A", "-port=1053", privateName, gateway(pc)); !strings.Contains(got, ipB) {
			t.Fatalf("the same-bridge direct lookup did not reach port 1053: %s", got)
		}
		for _, cross := range []struct{ app, target string }{{appCOther, gateway(pc)}, {appC, gateway(pcOther)}} {
			for _, port := range []int{53, fleet.DNSPort} {
				lookupCtx, stopLookup := context.WithTimeout(t.Context(), 3*time.Second)
				outsideBridge := exec.CommandContext(lookupCtx, "docker", "--host=unix://"+c.socket, "exec", cross.app,
					"nslookup", "-type=A", "-timeout=1", "-retry=1", fmt.Sprintf("-port=%d", port), privateName, cross.target)
				lookup, lookupErr := outsideBridge.CombinedOutput()
				stopLookup()
				if lookupErr == nil || strings.Contains(string(lookup), ipB) || strings.Contains(string(lookup), "NXDOMAIN") {
					t.Fatalf("another bridge could reach %s:%d directly: %s", cross.target, port, lookup)
				}
			}
		}
		// BusyBox appends search domains to one-label names even with Docker's
		// ndots:0. Query the absolute Docker alias so a CI search domain cannot
		// turn the check into an external lookup.
		const dockerName = "app-c."
		if got := nslookup(appC, dockerName); !strings.Contains(got, ipC) {
			logDockerDNSFailure(t, c, appC, dockerName)
			t.Fatalf("Docker's own names stopped working: %s", got)
		}
		if err := ping(c, appCOther, ipB); err == nil {
			t.Fatal("the relay bypassed environment isolation")
		}

		// An explicit gateway DNS still reaches the workload serving host port 53.
		explicit := d("--host=unix://"+c.socket, "run", "-d", "--name", "explicit-dns", "--network", nc,
			"--dns", gateway(pc), "busybox:1.37", "sleep", "infinity")
		if got := nslookup(explicit, "explicit.production.dockwell.internal."); !strings.Contains(got, "192.0.2.53") {
			logDockerDNSFailure(t, c, explicit, "explicit.production.dockwell.internal.")
			t.Fatalf("the host's explicit gateway resolver was intercepted: %s", got)
		}
		in(c.pid, "nft", "add", "table", "inet", "mesh_dns_block")
		in(c.pid, "nft", "add", "chain", "inet", "mesh_dns_block", "input", "{ type filter hook input priority 10; policy accept; }")
		in(c.pid, "nft", "add", "rule", "inet", "mesh_dns_block", "input", "meta", "l4proto", "{ tcp, udp }", "th", "dport", "1053", "drop")
		if got := nslookup(appC, "public.example."); !strings.Contains(got, "192.0.2.53") {
			logDockerDNSFailure(t, c, appC, "public.example.")
			t.Fatalf("public names failed with the private resolver blocked: %s", got)
		}
		in(c.pid, "nft", "delete", "table", "inet", "mesh_dns_block")

		// The wildcard host DNS socket could exist before discovery. Docker
		// must also be able to publish both transports after discovery starts.
		_ = hostDNS.Process.Kill()
		_ = hostDNS.Wait()
		d("--host=unix://"+c.socket, "run", "-d", "--name", "published-dns", "--network", ncOther,
			"-p", "53:8053/tcp", "-p", "53:8053/udp", "busybox:1.37", "sleep", "infinity")
		relayReady()

		captureCtx, stopCapture := context.WithTimeout(t.Context(), 15*time.Second)
		defer stopCapture()
		captureFile := filepath.Join(a.dir, "relay.pcap")
		// The fixture directory belongs to this root-run test.
		capture := exec.CommandContext(captureCtx, "nsenter", "-t", a.pid, "-n", "--", "tcpdump", "-i", fleet.TransitInterface,
			"-Z", "root", "-Q", "in", "-U", "-w", captureFile, "-c", "8")
		var captureLog bytes.Buffer
		capture.Stderr = &captureLog
		if err := capture.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = capture.Process.Kill(); _ = capture.Wait() }()
		for until := time.Now().Add(5 * time.Second); ; {
			if _, err := os.Stat(captureFile); err == nil {
				break
			}
			if time.Now().After(until) {
				t.Fatal("the relay packet capture did not start")
			}
			time.Sleep(50 * time.Millisecond)
		}
		const payload = "dockwell-plaintext-capture-marker"
		for range 4 {
			if err := fetch(c, appC, "http://"+privateName+":8081/?probe="+payload); err != nil {
				t.Fatalf("cannot send the capture fixture through the relay: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err := capture.Wait(); err != nil {
			t.Fatalf("capture on the relay: %v %s", err, captureLog.String())
		}
		captureBytes, err := os.ReadFile(captureFile)
		if err != nil {
			t.Fatal(err)
		}
		innerB, innerC := netip.MustParseAddr(ipB).As4(), netip.MustParseAddr(ipC).As4()
		if bytes.Contains(captureBytes, []byte(payload)) || bytes.Contains(captureBytes, innerB[:]) || bytes.Contains(captureBytes, innerC[:]) {
			t.Fatal("the transit capture contains an inner address or application payload")
		}
		packets := run("tcpdump", "-Z", "root", "-nn", "-tt", "-q", "-r", captureFile)
		var bToC, cToB bool
		bTransport, cTransport := tb.Addr().String()+".51820", tc.Addr().String()+".51820"
		for line := range strings.SplitSeq(packets, "\n") {
			if !strings.Contains(line, " IP ") && !strings.Contains(line, " IP6 ") {
				continue
			}
			switch {
			case strings.Contains(line, bTransport+" > "+cTransport+": UDP"):
				bToC = true
			case strings.Contains(line, cTransport+" > "+bTransport+": UDP"):
				cToB = true
			default:
				t.Fatalf("unexpected packet on the relay: %s", line)
			}
		}
		if !bToC || !cToB {
			t.Fatalf("the capture did not see both peer paths: %s", packets)
		}

		// Rotating C changes its primary and derived transit identities.
		keyC.mu.Lock()
		if err := keyC.stageKey(); err != nil {
			keyC.mu.Unlock()
			t.Fatal(err)
		}
		next := keyC.nextKey.PublicKey()
		keyC.mu.Unlock()
		c.d.PublicKey = next[:]
		c.d.Generation++
		nextRelay := transitKey(&keyC.nextKey).PublicKey()
		a.d.Transit.Peers[1].PublicKey = nextRelay[:]
		b.d.Peers[1].PublicKey = next[:]
		configure(a, "")
		configure(b, "")
		// The one-shot agent binds the same sockets during Apply. Stop the
		// fixture's DNS agent first, then restore DNS from the rotated policy.
		stopDNS()
		configure(c, "")
		_, stopDNS = startDNS()
		relayReady()
		oldKey := filepath.Join(c.dir, "test-old-key")
		if err := os.WriteFile(oldKey, []byte(keyC.key.String()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		configure(c, "force-old-inner-key")
		if err := fetch(c, appC, "http://"+privateName+":8081/"); err == nil {
			t.Fatal("the relay accepted the inner connection with the retired key")
		}
		stopDNS()
		configure(c, "")
		startDNS()
		relayReady()
	})

	a.d.Transit, b.d.Transit = nil, nil
	b.d.Peers = b.d.Peers[:1]
	configure(b, "")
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

func fleetBuildFixture(t *testing.T, a, b, third dockerNode, dockerCLI func(...string) string) {
	t.Helper()
	exe := os.Getenv("DOCKWELL_TEST_FLEET_IMAGE_HELPER")
	cgroup, err := os.MkdirTemp(nftCgroupRoot, "dockwell-fleet-build-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(cgroup); err != nil {
			t.Error(err)
		}
	})
	portClosed := func(node dockerNode) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "nsenter", "-t", node.pid, "-n", "--",
			"nft", "-nn", "list", "table", "inet", "dockwell_mesh").CombinedOutput()
		if err != nil {
			t.Fatalf("read mesh firewall: %v: %s", err, out)
		}
		if strings.Contains(string(out), "tcp dport 51823") || strings.Contains(string(out), "tcp sport 51823") {
			t.Fatal("the mesh firewall still admits the build port outside a transfer")
		}
	}
	portClosed(a)
	portClosed(b)
	contextDir := t.TempDir()
	dockerfile := []byte("FROM busybox:1.37\nRUN dd if=/dev/urandom of=/fleet-payload bs=1M count=48 && echo fleet-build >/fleet-proof\nCMD [\"cat\", \"/fleet-proof\"]\n")
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), dockerfile, 0o600); err != nil {
		t.Fatal(err)
	}
	image := "dockwell.invalid/svc_mesh:verified"
	build := exec.CommandContext(t.Context(), "docker", "--host=unix://"+a.socket, "build", "--network=none", "-t", image, contextDir)
	build.Env = append(os.Environ(), "DOCKER_BUILDKIT=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build on the source: %v\n%s", err, out)
	}
	result := filepath.Join(t.TempDir(), "image.json")
	ticket := strings.Repeat("a", 64)
	cmd := func(n dockerNode, action string) *exec.Cmd {
		c := map[string]string{"action": action, "dir": n.dir, "socket": n.socket, "result": result, "image": image, "ticket": ticket, "cgroup": cgroup}
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		return exec.CommandContext(t.Context(), "nsenter", "-t", n.pid, "-n", "--", "env",
			"DOCKWELL_FLEET_IMAGE_NAMESPACE="+string(raw), exe, "-test.v", "-test.run=^TestFleetImageNamespaceHelper$")
	}
	source := cmd(a, "serve")
	logFile := result + ".builder.log"
	builderLog, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer builderLog.Close()
	logs := func() string {
		out, err := os.ReadFile(logFile)
		if err != nil {
			return err.Error()
		}
		return string(out)
	}
	source.Stdout, source.Stderr = builderLog, builderLog
	if err := source.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", source.Process.Pid))
			t.Logf("fleet transfer builder /proc/%d/cgroup (%v): %s", source.Process.Pid, err, raw)
			meshtest.LogFleetTransferState(t, "builder", a.pid)
			meshtest.LogFleetTransferState(t, "destination", b.pid)
			t.Logf("fleet transfer builder log:\n%s", logs())
		}
		if source.ProcessState == nil {
			_ = source.Process.Kill()
			_ = source.Wait()
		}
	}()
	waitFor := func(path string) []byte {
		t.Helper()
		for until := time.Now().Add(30 * time.Second); ; {
			if data, err := os.ReadFile(path); err == nil && (path != result || json.Valid(data)) {
				return data
			}
			if time.Now().After(until) {
				_ = source.Process.Kill()
				_ = source.Wait()
				t.Fatalf("the source did not signal %s: %s", filepath.Base(path), logs())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	data := waitFor(result)
	var served struct {
		Port   uint32
		Digest string
	}
	if err := json.Unmarshal(data, &served); err != nil {
		t.Fatal(err)
	}
	if !t.Run("TestFleetBuildRefusesUnauthorizedAndCorruptLayersOnRealDocker", func(t *testing.T) {
		address := netip.MustParsePrefix(a.d.GetAddress()).Addr()
		url := "http://" + net.JoinHostPort(address.String(), strconv.FormatUint(uint64(served.Port), 10)) + "/v2/dockwell/build/manifests/" + served.Digest
		if out, err := cmd(b, "probe").CombinedOutput(); err != nil {
			t.Fatalf("validate issued and invalid tickets on the destination: %v\n%s", err, out)
		}
		portClosed(b)
		if out, err := exec.CommandContext(t.Context(), "nsenter", "-t", third.pid, "-n", "--",
			"ping", "-c", "2", "-W", "2", address.String()).CombinedOutput(); err != nil {
			t.Fatalf("the third peer has no WireGuard path: %v: %s", err, out)
		}
		for _, peer := range []dockerNode{b, third} {
			probe := exec.CommandContext(t.Context(), "nsenter", "-t", peer.pid, "-n", "--", "curl",
				"--noproxy", "*", "--max-time", "2", "-fsS", "-H", "Authorization: Bearer "+ticket, url)
			var exit *exec.ExitError
			if out, err := probe.CombinedOutput(); !errors.As(err, &exit) || exit.ExitCode() != 28 {
				t.Fatalf("a peer without an active pull path reached the build port: %v: %s", err, out)
			}
		}
		if out, err := cmd(b, "pull-corrupt").CombinedOutput(); err != nil {
			t.Fatalf("reject a corrupt layer on the destination: %v\n%s", err, out)
		}
		run := exec.CommandContext(t.Context(), "docker", "--host=unix://"+b.socket, "run", "--pull=never", "--network=none", "--name=fleet-corrupt", image)
		if out, err := run.CombinedOutput(); err == nil || !strings.Contains(string(out), "No such image") {
			t.Fatalf("a replica could start after the corrupt transfer: %v\n%s", err, out)
		}
		if out := dockerCLI("--host=unix://"+b.socket, "ps", "-a", "--filter", "name=^/fleet-corrupt$", "--format", "{{.Names}}"); out != "" {
			t.Fatalf("Docker created a replica for the corrupt image: %s", out)
		}
		if err := os.WriteFile(result+".restore", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(result + ".restored")
	}) {
		t.FailNow()
	}
	sourceRSS := fleetMemory(t, source.Process.Pid)
	// The full pull uses the agent's production bridge and outbound nft rules
	// while the source still holds its inbound publication rules.
	target := cmd(b, "pull")
	var received bytes.Buffer
	target.Stdout, target.Stderr = &received, &received
	if err := target.Start(); err != nil {
		t.Fatal(err)
	}
	// Keep the destination alive long enough to sample high-water RSS before it
	// returns. The helper writes its verified image ID to this private pipe.
	var peakA, peakB int
	for {
		peakA = max(peakA, fleetMemory(t, source.Process.Pid))
		peakB = max(peakB, fleetMemory(t, target.Process.Pid))
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", target.Process.Pid)); err != nil || strings.Contains(string(data), ") Z ") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := target.Wait(); err != nil {
		t.Fatalf("pull on the destination: %v\n%s", err, received.String())
	}
	if err := os.WriteFile(result+".done", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := source.Wait(); err != nil {
		t.Fatalf("serve on the source: %v\n%s", err, logs())
	}
	portClosed(a)
	portClosed(b)
	imageA := dockerCLI("--host=unix://"+a.socket, "image", "inspect", "--format", "{{.Id}}", image)
	imageB := dockerCLI("--host=unix://"+b.socket, "image", "inspect", "--format", "{{.Id}}", image)
	if imageA != imageB || !strings.Contains(received.String(), imageA) {
		t.Fatalf("built and received different images: %s, %s", imageA, imageB)
	}
	if out := dockerCLI("--host=unix://"+b.socket, "run", "--rm", "--network=none", image); out != "fleet-build" {
		t.Fatalf("the destination ran unexpected content: %s", out)
	}
	t.Logf("48 MiB image, source transfer peak RSS %d KiB (%d KiB at publication), destination %d KiB", peakA, sourceRSS, peakB)
}

func fleetMemory(t *testing.T, pid int) int {
	t.Helper()
	raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	for line := range strings.SplitSeq(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			var kib int
			_, _ = fmt.Sscan(value, &kib)
			return kib
		}
	}
	return 0
}

type meshVolumeCase struct {
	Dir, Ready, Done string
	Request          *agentv1.FleetVolumeCall
	Corrupt          bool
}

func volumeNamespace(t *testing.T, c *wireCase) {
	t.Helper()
	v := c.Volume
	client := docker.New(c.Socket)
	if err := os.WriteFile(filepath.Join(nftCgroupRoot, c.AgentCgroup, "cgroup.procs"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Dir: c.Dir, Docker: client, Tools: &hosttool.Runner{}, AgentCgroup: c.AgentCgroup, desired: c.Desired, running: true}
	local, err := m.localNetworks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m.lastLocal = local
	t.Cleanup(func() {
		out, err := exec.CommandContext(context.Background(), "nft", "list", "table", "inet", "dockwell_mesh").CombinedOutput()
		if err != nil || strings.Contains(string(out), strconv.Itoa(fleet.VolumePort)) {
			t.Errorf("the scoped volume path should be gone: %v: %s", err, out)
		}
	})
	run := &FleetVolumes{
		Mesh: m, Dir: v.Dir,
		Backup: &backup.Runner{Client: client, Binary: os.Getenv("DOCKWELL_TEST_VOLUME_HELPER")},
	}
	ask := v.Request
	call := func() *agentv1.FleetVolumeResult {
		t.Helper()
		for {
			res, err := run.Call(t.Context(), ask)
			if err != nil {
				t.Fatal(err)
			}
			if !res.GetPreparing() {
				return res
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if v.Ready == "" {
		if v.Corrupt {
			_, err := run.Call(t.Context(), ask)
			if err == nil || !strings.Contains(err.Error(), "checksum differs") {
				t.Fatalf("corrupt saved prefix was not rejected: %v", err)
			}
			return
		}
		for {
			res := call()
			if bytes.Equal(res.GetChecksum(), ask.GetChecksum()) {
				break
			}
		}
		ask.Operation = agentv1.FleetVolumeCall_OPERATION_IMPORT
		call()
		ask.Operation = agentv1.FleetVolumeCall_OPERATION_CLOSE
		call()
		return
	}
	defer func() {
		ask.Operation = agentv1.FleetVolumeCall_OPERATION_CLOSE
		call()
	}()
	write := func(path string, res *agentv1.FleetVolumeResult) {
		t.Helper()
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	write(v.Ready, call())
	waitMeshFile(t, v.Done)
	write(v.Done+".result", call())
}

func waitMeshFile(t *testing.T, file string) {
	t.Helper()
	end := time.Now().Add(time.Minute)
	for {
		if _, err := os.Stat(file); err == nil {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("waiting for %s", filepath.Base(file))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Run the production agent's pack, transfer and import against the same nested
// daemons as isolation. Both cases reuse the same published archive.
func moveMeshDockerVolume(t *testing.T, exe string, a, b dockerNode, dockerCommand func(...string) string) {
	t.Helper()
	if os.Getenv("DOCKWELL_TEST_VOLUME_HELPER") == "" {
		t.Skip("set DOCKWELL_TEST_VOLUME_HELPER to the static Dockwell agent binary")
	}
	cgroup := "dockwell-fleet-volume-" + strconv.Itoa(os.Getpid())
	if err := os.Mkdir(filepath.Join(nftCgroupRoot, cgroup), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(nftCgroupRoot, cgroup)) })
	run := func(n dockerNode, args ...string) string {
		return dockerCommand(append([]string{"--host=unix://" + n.socket}, args...)...)
	}
	const environment, key = "env_fleet_move", "data"
	project := docker.Project(environment)
	name := docker.ScopedName(project, key)
	for _, n := range []dockerNode{a, b} {
		run(n, "volume", "create", "--label", docker.LabelProject+"="+project, "--label", docker.LabelVolume+"="+key, name)
	}
	start := func(n dockerNode, data string) string {
		return run(n, "run", "--rm", "--network", "none", "--mount", "source="+name+",target=/data",
			"busybox:1.37", "sh", "-ec", `if [ -n "$1" ]; then printf '%s' "$1" >/data/orders; fi; cat /data/orders`, "sh", data)
	}
	readResult := func(path string) *agentv1.FleetVolumeResult {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out := &agentv1.FleetVolumeResult{}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	peerID := func(local, peer dockerNode) string {
		for _, entry := range local.d.GetPeers() {
			if entry.GetAddress() == peer.d.GetAddress() {
				return entry.GetServerId()
			}
		}
		t.Fatal("fixture peer is missing")
		return ""
	}
	transfer := func(source, target dockerNode, expected string, corrupt bool) {
		t.Helper()
		dir := t.TempDir()
		ticket := sha256.Sum256([]byte(dir))
		id := fmt.Sprintf("%x", sha256.Sum256(ticket[:]))
		ready, done := filepath.Join(dir, "ready"), filepath.Join(dir, "done")
		publish := &agentv1.FleetVolumeCall{
			Operation:   agentv1.FleetVolumeCall_OPERATION_PUBLISH,
			Environment: environment, Volume: key, PeerServer: peerID(source, target), TransferId: id, Ticket: ticket[:], FinalCopy: true,
		}
		command := func(n dockerNode, v *meshVolumeCase) *exec.Cmd {
			raw, err := json.Marshal(wireCase{Dir: n.dir, Socket: n.socket, Desired: n.d, AgentCgroup: "/" + cgroup, Volume: v})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "nsenter", "-t", n.pid, "-n", "--", exe, "-test.run=^TestMeshNamespaceHelper$")
			cmd.Env = append(os.Environ(), "DOCKWELL_MESH_NAMESPACE="+string(raw))
			return cmd
		}
		sourceDir, targetDir := filepath.Join(dir, "source"), filepath.Join(dir, "target")
		publisher := command(source, &meshVolumeCase{Dir: sourceDir, Ready: ready, Done: done, Request: publish})
		var output bytes.Buffer
		publisher.Stdout, publisher.Stderr = &output, &output
		if err := publisher.Start(); err != nil {
			t.Fatal(err)
		}
		waited := false
		defer func() {
			if !waited {
				_ = os.WriteFile(done, nil, 0o600)
				_ = publisher.Wait()
			}
		}()
		waitMeshFile(t, ready)
		receipt := readResult(ready)
		files, err := filepath.Glob(filepath.Join(sourceDir, "publish-*"))
		if err != nil || len(files) != 1 {
			t.Fatalf("packed archive: %v, %v", files, err)
		}
		archive, err := os.ReadFile(files[0])
		if err != nil || len(archive) < 32 {
			t.Fatalf("read packed archive: %v, %d bytes", err, len(archive))
		}
		ask := &agentv1.FleetVolumeCall{
			Operation:   agentv1.FleetVolumeCall_OPERATION_RECEIVE,
			Environment: environment, Volume: key, PeerServer: peerID(target, source), TransferId: id, Ticket: ticket[:], FinalCopy: true,
			ArchiveBytes: receipt.GetArchiveBytes(), DataBytes: receipt.GetDataBytes(), Checksum: receipt.GetChecksum(),
		}
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(targetDir, fmt.Sprintf("%s-%x.partial", id, receipt.GetChecksum()))
		prefix := bytes.Clone(archive[:31])
		receive := func(bad bool) {
			t.Helper()
			if err := os.WriteFile(path, prefix, 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := command(target, &meshVolumeCase{Dir: targetDir, Request: ask, Corrupt: bad}).CombinedOutput(); err != nil {
				t.Fatalf("mesh volume receipt: %v: %s", err, out)
			}
		}
		multiplier := int64(1)
		if corrupt {
			prefix[0] ^= 1
			receive(true)
			prefix[0] ^= 1
			multiplier++
		}
		receive(false)
		if err := os.WriteFile(done, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waited = true
		if err := publisher.Wait(); err != nil {
			t.Fatalf("volume publication: %v: %s", err, output.String())
		}
		if got, want := readResult(done+".result").GetSentBytes(), multiplier*(receipt.GetArchiveBytes()-31); got != want {
			t.Fatalf("publication sent %d bytes, want exactly the %d missing bytes", got, want)
		}
		if got := start(target, ""); got != expected {
			t.Fatalf("moved workload reads %q, want %q", got, expected)
		}
	}
	start(a, "original data through the first server")
	transfer(a, b, "original data through the first server", true)
	start(b, "new writes through the second server")
	transfer(b, a, "new writes through the second server", false)
}
