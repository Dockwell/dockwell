// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestMeshFirewallReadBackFailureKeepsCommittedPaths(t *testing.T) {
	root := t.TempDir()
	nft := filepath.Join(root, "usr", "sbin", "nft")
	if err := os.MkdirAll(filepath.Dir(nft), 0o755); err != nil {
		t.Fatal(err)
	}
	const standIn = `#!/bin/sh
case "$1" in
  -f) cat >> "$0.calls" ;;
  -nn) echo read-back >> "$0.calls"; exit 1 ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(nft, []byte(standIn), 0o755); err != nil {
		t.Fatal(err)
	}
	sockets := ingressSockets{proxy: cgroupRef{path: "proxy.scope", level: 1, inode: 1}}
	notified := 0
	m := &Manager{
		Tools: &hosttool.Runner{Root: root}, firewallHash: [32]byte{1},
		IngressLoaded: func() { notified++ },
	}
	const meshRules, dnsRules = "mesh rules\n", "DNS rules\n"
	if err := m.loadFirewall(t.Context(), nil, meshRules, dnsRules, sockets); err != nil {
		t.Fatalf("committed rules were reported as a failed load: %v", err)
	}
	if got := m.loaded.Load(); got == nil || *got != sockets || notified != 1 {
		t.Fatalf("committed ingress sockets = %v, notifications = %d", got, notified)
	}
	if m.lastFirewall != meshRules || m.firewallHash != ([32]byte{}) {
		t.Fatalf("last firewall = %q, hash = %x", m.lastFirewall, m.firewallHash)
	}
	if calls, err := os.ReadFile(nft + ".calls"); err != nil || string(calls) != meshRules+dnsRules+"read-back\n" {
		t.Fatalf("nft calls = %q, %v", calls, err)
	}
}

func TestMeshGuardCheckRequiresBothLegacyTables(t *testing.T) {
	const mangle = `-P INPUT ACCEPT
-P FORWARD ACCEPT
-P OUTPUT ACCEPT
-A INPUT -i dockwell-mesh -m mark ! --mark 0x100/0x100 -j DROP
-A FORWARD -o dockwell-mesh -m mark ! --mark 0x200/0x200 -j DROP
-A FORWARD -i dockwell-mesh -m mark ! --mark 0x200/0x200 -j DROP
-A OUTPUT -o dockwell-mesh -m mark ! --mark 0x100/0x100 -j DROP
`
	const raw = `-P PREROUTING ACCEPT
-P OUTPUT ACCEPT
-A OUTPUT -o dockwell-mesh -m mark --mark 0x100/0x100 -j DROP
`
	rules := meshGuardRules()
	if !hasGuardRules(mangle, "mangle", rules) || !hasGuardRules(raw, "raw", rules) {
		t.Fatal("the complete legacy guard wasn't recognized")
	}
	if hasGuardRules(strings.Replace(mangle, "-i dockwell-mesh", "-i eth0", 1), "mangle", rules) ||
		hasGuardRules(strings.Replace(raw, "-j DROP", "-j ACCEPT", 1), "raw", rules) {
		t.Fatal("a different legacy rule was accepted as the guard")
	}
}

func TestMeshGuardSelection(t *testing.T) {
	unavailable := errors.New("the kernel has no BPF netfilter hooks")
	for _, test := range []struct {
		name   string
		legacy bool
		bpfErr error
		want   guardKind
	}{
		{"prefer legacy", true, unavailable, guardLegacy},
		{"use BPF without legacy", false, nil, guardBPF},
		{"require an independent guard", false, unavailable, guardNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := chooseGuard(func() (bool, error) { return test.legacy, nil }, func() error {
				if test.legacy {
					t.Fatal("the agent probed BPF when the legacy guard worked")
				}
				return test.bpfErr
			})
			wantErr := test.want == guardNone
			if got != test.want || (err != nil) != wantErr || wantErr && !errors.Is(err, unavailable) {
				t.Fatalf("selected %q, error %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestMeshGuardStaysOnLegacyDuringTransientFailure(t *testing.T) {
	busy := errors.New("iptables-legacy couldn't acquire the xtables lock")
	_, err := chooseGuard(func() (bool, error) { return false, guardProblem(guardLegacyBusy, busy) }, func() error {
		t.Fatal("a temporary xtables failure triggered the BPF fallback")
		return nil
	})
	if !errors.Is(err, busy) || guardReason(err) != guardLegacyBusy {
		t.Fatalf("legacy retry reason was lost: %v", err)
	}
}

func TestMeshStartFailureKeepsItsReasonAndBacksOff(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Fake: true, probed: true, desired: &agentv1.MeshDesired{ListenPort: 51820}}
	now := time.Now()
	reason := errors.New("the server's WireGuard key has changed. Review the mesh plan again")
	for _, delay := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, maxRepairDelay, maxRepairDelay} {
		m.startFailed(now, reason)
		if m.retryAt.Sub(now) != delay {
			t.Fatalf("got retry delay %s, want %s", m.retryAt.Sub(now), delay)
		}
	}
	m.repair(t.Context())
	if err := m.Apply(t.Context(), m.desired); err != nil {
		t.Fatal(err)
	}
	status := m.Report(t.Context())
	if status.GetUnavailable() != reason.Error() || status.GetRunning() || !m.retryAt.Equal(now.Add(maxRepairDelay)) {
		t.Fatalf("a scheduled or duplicate update retried early: %v, %v", status, m.retryAt)
	}
	if err := m.Apply(t.Context(), &agentv1.MeshDesired{ListenPort: 51820, Generation: 2}); err != nil {
		t.Fatal(err)
	}
	if !m.running || m.probeProblem != "" || !m.retryAt.IsZero() {
		t.Fatal("a changed policy did not retry immediately and clear the old failure")
	}
}

func TestMeshRequiresProtectedDockerBridgeSupport(t *testing.T) {
	for _, tc := range []struct {
		engine, api string
		supported   bool
	}{{"28.1.1", "1.49", false}, {"28.2.0", "1.50", true}} {
		t.Run(tc.engine, func(t *testing.T) {
			e := dockertest.New(t)
			e.EngineVersion, e.APIVersion = tc.engine, tc.api
			m := &Manager{Docker: e.Client()}
			err := m.checkDocker(t.Context())
			if tc.supported {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "Docker Engine 28.1.1 can't route") || !strings.Contains(err.Error(), "28.2.0 or later") {
				t.Fatalf("unsupported Docker needs an actionable error: %v", err)
			}
		})
	}
}

func TestMeshReusesAReleasedBridgeLeaseAndSkipsOccupiedPools(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 3)
	e := dockertest.New(t)
	ctx := t.Context()
	m := Manager{
		Docker: e.Client(), Dir: t.TempDir(), running: true,
		desired: &agentv1.MeshDesired{
			ContainerBlock: "10.112.0.0/20", ListenPort: 51820,
			OverlayRange: "10.111.255.0/24", ContainerPool: "10.112.0.0/12",
		},
	}
	if _, err := m.Docker.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: "occupied", Driver: "bridge",
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.112.0.0/26"}}},
	}); err != nil {
		t.Fatal(err)
	}
	create := func(scope string) *docker.NetworkCreate {
		t.Helper()
		req := &docker.NetworkCreate{Name: defaultBridgePrefix + docker.Project(scope), Driver: "bridge"}
		if err := m.ConfigureNetwork(ctx, req, docker.Project(scope)); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Docker.CreateNetwork(ctx, req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	first := create(env[0])
	second := create(env[1])
	firstSubnet := first.Labels[labelSubnet]
	if firstSubnet != "10.112.0.64/26" || second.Labels[labelSubnet] != "10.112.0.128/26" {
		t.Fatalf("unexpected mesh pools: %v, %v", first.IPAM, second.IPAM)
	}
	withdraw := &agentv1.MeshDesired{ReleaseAllocations: []*agentv1.MeshNetwork{{Scope: env[0], Subnet: firstSubnet}}}
	if err := m.reclaim(ctx, withdraw); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Docker.NetworkNamed(ctx, first.Name); !docker.IsNotFound(err) {
		t.Fatalf("the withdrawn implicit bridge still exists: %v", err)
	}
	third := create(env[2])
	if third.Labels[labelSubnet] != firstSubnet {
		t.Fatalf("the vacated subnet was not reused: %v", third.IPAM)
	}
	if err := m.reclaim(ctx, withdraw); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Docker.NetworkNamed(ctx, third.Name); err != nil {
		t.Fatalf("stale withdrawal touched the subnet's new environment: %v", err)
	}
	explicit := &docker.NetworkCreate{IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.112.16.0/20"}}}}
	if err := m.ConfigureNetwork(ctx, explicit, docker.Project(env[2])); err == nil || !strings.Contains(err.Error(), "overlaps the fleet mesh") {
		t.Fatalf("explicit IPAM in a peer's range was accepted: %v", err)
	}
}

func TestMeshFirewallChecksTheBridgeAndBothSubnets(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 2)
	local := []network{{scope: env[0], bridge: "br-test", subnet: netip.MustParsePrefix("10.112.0.0/26")}}
	peer := &agentv1.MeshPeer{
		ContainerBlock: "10.112.16.0/20", OuterAddress: "192.0.2.10",
		Networks: []*agentv1.MeshNetwork{
			{Scope: env[0], Subnet: "10.112.16.0/26"},
			{Scope: env[1], Subnet: "10.112.16.64/26"},
			{Scope: env[1], Subnet: "10.112.16.128/26"},
			{Scope: env[0], Subnet: "10.112.32.0/26"},
		},
		Links: []*agentv1.MeshLink{{LocalSubnet: "10.112.0.0/26", LocalScope: env[0], RemoteSubnet: "10.112.16.64/26", RemoteScope: env[1]}},
	}
	conf := &agentv1.MeshDesired{Peers: []*agentv1.MeshPeer{peer}}
	got := firewall(conf, local, true, ingressSockets{}, nil)
	for _, rule := range []string{
		`hook forward priority -160;`,
		`hook postrouting priority 90;`,
		`oifname "dockwell-mesh" meta mark & 0x200 == 0x200 snat ip to ip saddr`,
		`iifname "dockwell-mesh" drop`,
		`oifname "dockwell-mesh" drop`,
		`iifname "br-test" oifname "dockwell-mesh" ip saddr 10.112.0.0/26 ip daddr { 10.112.16.0/26, 10.112.16.64/26 } meta mark set meta mark | 0x200 accept`,
		`iifname "dockwell-mesh" oifname "br-test" ip saddr { 10.112.16.0/26, 10.112.16.64/26 } ip daddr 10.112.0.0/26 meta mark set meta mark | 0x200 accept`,
		`ip saddr 192.0.2.10 udp dport 51820`,
		`udp dport 51820 drop`,
	} {
		if !strings.Contains(got, rule) {
			t.Errorf("missing rule %q", rule)
		}
	}
	for _, denied := range []string{"10.112.16.128/26", "10.112.32.0/26"} {
		if strings.Contains(got, denied) {
			t.Errorf("permitted unlinked or out-of-range subnet %q", denied)
		}
	}
	peer.Links = nil
	if got := firewall(conf, local, true, ingressSockets{}, nil); strings.Contains(got, "10.112.16.64/26") {
		t.Fatal("the removed explicit link survived")
	}
}

func TestPrivateKeyStaysSealedAndConfigurationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{Dir: dir, Fake: true}
	if err := m.Apply(t.Context(), &agentv1.MeshDesired{Probe: true}); err != nil {
		t.Fatal(err)
	}
	report := m.Report(t.Context())
	candidate, err := os.ReadFile(m.file("private.sealed"))
	if err != nil || bytes.Contains(candidate, m.key[:]) {
		t.Fatalf("the candidate key isn't sealed on disk: %v", err)
	}
	if _, err := os.Stat(m.file("desired.pb")); !os.IsNotExist(err) {
		t.Fatal("a probe persisted an active policy before the mesh was approved")
	}
	if len(report.GetPublicKey()) != 32 {
		t.Fatal("probe did not generate a key")
	}
	m = &Manager{Dir: dir, Fake: true}
	if err := m.Apply(t.Context(), &agentv1.MeshDesired{Probe: true}); err != nil {
		t.Fatal(err)
	}
	if restarted := m.Report(t.Context()); restarted.GetRunning() || !bytes.Equal(restarted.GetPublicKey(), report.GetPublicKey()) {
		t.Fatal("restart before approval changed or activated the candidate key")
	}
	if err := m.Apply(t.Context(), &agentv1.MeshDesired{ListenPort: 51820, PublicKey: report.GetPublicKey()}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"private.sealed", "desired.pb"} {
		data, err := os.ReadFile(m.file(name))
		if err != nil || bytes.Contains(data, m.key[:]) {
			t.Fatalf("%s exposes the key or cannot be read: %v", name, err)
		}
	}
	restarted := &Manager{Dir: dir, Fake: true}
	if err := restarted.Restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := restarted.Report(t.Context())
	if !after.GetRunning() || !bytes.Equal(after.GetPublicKey(), report.GetPublicKey()) {
		t.Fatal("restart lost the reviewed configuration or its key")
	}
}

func TestMeshCheckpointFailureDropsThePolicyThatRepairCouldRestore(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Fake: true}
	if err := m.Apply(t.Context(), &agentv1.MeshDesired{ListenPort: 51820}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.file("desired.pb")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(m.file("desired.pb"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(t.Context(), &agentv1.MeshDesired{Generation: 2}); err == nil {
		t.Fatal("writing the checkpoint should have failed")
	}
	m.repair(t.Context())
	if m.running || m.desired.GetListenPort() != 0 || len(m.applied) != 0 {
		t.Fatal("repair kept the policy whose replacement could not be saved")
	}
}

// Fleet ingress (ADR 0120): one server's ingress reaches one replica's port on
// another over the tunnel, at both ends, and nothing else opens: not another port,
// not another address, not a peer's path to a replica that isn't here, and not a
// path from an address that isn't a peer's.
func TestMeshFirewallOpensOnlyIngressPathsToReplicas(t *testing.T) {
	local := []network{{scope: "env_a", bridge: "br-app", subnet: netip.MustParsePrefix("10.112.0.0/26")}}
	peer := &agentv1.MeshPeer{Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20", OuterAddress: "192.0.2.10"}
	conf := &agentv1.MeshDesired{
		Address: "10.111.255.1/32", ContainerBlock: "10.112.0.0/20", Peers: []*agentv1.MeshPeer{peer},
		Ingress: []*agentv1.MeshIngress{
			// The peer's ingress to a replica here.
			{From: "10.111.255.2", To: "10.112.0.5", Port: 8080},
			// This server's ingress to a replica on the peer.
			{From: "10.111.255.1", To: "10.112.16.7", Port: 3000},
			// Not this server's to open: a replica that isn't on one of its bridges,
			// from an address that isn't a peer's, and this server to a replica of its own.
			{From: "10.111.255.2", To: "10.112.0.200", Port: 8080},
			{From: "10.111.255.9", To: "10.112.0.5", Port: 8080},
			{From: "10.111.255.1", To: "10.112.0.5", Port: 8080},
			{From: "10.111.255.2", To: "not-an-address", Port: 8080},
		},
	}
	sockets := ingressSockets{
		proxy: cgroupRef{path: "system.slice/docker-abc.scope", level: 2, inode: 7},
		agent: cgroupRef{path: "system.slice/dockwell.service", level: 2, inode: 9},
	}
	got := firewall(conf, local, true, sockets, nil)
	for _, rule := range []string{
		`iifname "dockwell-mesh" oifname "br-app" ip saddr 10.111.255.2 ip daddr 10.112.0.5 tcp dport 8080 ct mark set ct mark | 0x40 meta mark set meta mark | 0x200 accept`,
		`iifname "br-app" oifname "dockwell-mesh" ip saddr 10.112.0.5 tcp sport 8080 ip daddr 10.111.255.2 ct state established meta mark set meta mark | 0x200 accept`,
		// The ingress proxy and the agent's probes, each by its cgroup (M4, N8).
		`oifname "dockwell-mesh" ip saddr 10.111.255.1 ip daddr 10.112.16.7 tcp dport 3000 socket cgroupv2 level 2 "system.slice/docker-abc.scope" ct mark set ct mark | 0x20 meta mark set meta mark | 0x100 accept`,
		`oifname "dockwell-mesh" ip saddr 10.111.255.1 ip daddr 10.112.16.7 tcp dport 3000 socket cgroupv2 level 2 "system.slice/dockwell.service" ct mark set ct mark | 0x20 meta mark set meta mark | 0x100 accept`,
		`iifname "dockwell-mesh" ip saddr 10.112.16.7 tcp sport 3000 ip daddr 10.111.255.1 ct state established meta mark set meta mark | 0x100 accept`,
	} {
		if !strings.Contains(got, rule) {
			t.Errorf("missing rule %q in\n%s", rule, got)
		}
	}
	for _, denied := range []string{"10.112.0.200", "10.111.255.9", "ip saddr 10.111.255.1 ip daddr 10.112.0.5", "not-an-address"} {
		if strings.Contains(got, denied) {
			t.Errorf("opened %q, which isn't this server's to open", denied)
		}
	}
	// Each is ahead of the drop in its chain.
	for _, chain := range []string{"chain input", "chain output", "chain forward"} {
		_, body, _ := strings.Cut(got, chain)
		body, _, _ = strings.Cut(body, "\nchain ")
		if i, d := strings.Index(body, "tcp "), strings.LastIndex(body, " drop"); i < 0 || d < i {
			t.Errorf("%s doesn't open its ingress path before it drops:\n%s", chain, body)
		}
	}
	// No rule lets any other process of this server out on the path, nor a socket
	// by a mark its process set (N8).
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "10.112.16.7") && strings.HasPrefix(line, `oifname`) && !strings.Contains(line, "cgroupv2") {
			t.Errorf("a rule lets anything on the server use the path: %s", line)
		}
		if strings.Contains(line, "0x400") {
			t.Errorf("a rule lets a socket through by its mark: %s", line)
		}
	}
	// With the proxy not running, the probes alone; with neither known, nothing.
	alone := firewall(conf, local, true, ingressSockets{agent: sockets.agent}, nil)
	if strings.Contains(alone, "docker-abc") || !strings.Contains(alone, `"system.slice/dockwell.service"`) {
		t.Errorf("with no proxy, the paths read:\n%s", alone)
	}
	if none := firewall(conf, local, true, ingressSockets{}, nil); strings.Contains(none, "ip daddr 10.112.16.7 tcp dport 3000") {
		t.Errorf("with no cgroup known, a path out opens:\n%s", none)
	}
	conf.Ingress = nil
	if got := firewall(conf, local, true, ingressSockets{}, nil); strings.Contains(got, "tcp dport ") || strings.Contains(got, "tcp sport ") {
		t.Errorf("with no ingress path, the tunnel still opens a TCP port:\n%s", got)
	}
}

func TestMeshBuildRulesTrackTheTransferAndItsPeer(t *testing.T) {
	self := netip.MustParseAddr("10.111.255.1")
	builder := netip.MustParseAddr("10.111.255.2")
	replica := netip.MustParseAddr("10.111.255.3")
	desired := &agentv1.MeshDesired{Address: self.String() + "/32", Peers: []*agentv1.MeshPeer{
		{ServerId: "builder", Address: builder.String() + "/32"},
		{ServerId: "replica", Address: replica.String() + "/32"},
	}}
	m := &Manager{desired: desired, buildPaths: map[buildPath]int{
		{server: "builder", local: self, remote: builder, pull: true}:                   1,
		{server: "replica", local: self, remote: replica}:                               1,
		{server: "withdrawn", local: self, remote: netip.MustParseAddr("10.111.255.4")}: 1,
	}}
	sockets := ingressSockets{
		agent: cgroupRef{path: "system.slice/dockwell.service", level: 2, inode: 9},
		proxy: cgroupRef{path: "proxy.scope", level: 1, inode: 7},
	}
	got := firewall(desired, nil, true, sockets, m.activeBuildPaths())
	for _, want := range []string{
		`iifname "dockwell-mesh" ip saddr 10.111.255.3 ip daddr 10.111.255.1 tcp dport 51823 ct direction original ct state new tcp flags & (fin | syn | rst | ack) == syn socket cgroupv2 level 2 "system.slice/dockwell.service" meta mark set meta mark | 0x100 accept`,
		`iifname "dockwell-mesh" ip saddr 10.111.255.3 ip daddr 10.111.255.1 tcp dport 51823 ct direction original ct state established,related meta mark set meta mark | 0x100 accept`,
		`oifname "dockwell-mesh" ip saddr 10.111.255.1 ip daddr 10.111.255.3 tcp sport 51823 ct state established ct direction reply meta mark set meta mark | 0x100 accept`,
		`oifname "dockwell-mesh" ip saddr 10.111.255.1 ip daddr 10.111.255.2 tcp dport 51823 ct direction original ct state new tcp flags & (fin | syn | rst | ack) == syn socket cgroupv2 level 2 "system.slice/dockwell.service" meta mark set meta mark | 0x100 accept`,
		`oifname "dockwell-mesh" ip saddr 10.111.255.1 ip daddr 10.111.255.2 tcp dport 51823 ct direction original ct state established,related meta mark set meta mark | 0x100 accept`,
		`iifname "dockwell-mesh" ip saddr 10.111.255.2 ip daddr 10.111.255.1 tcp sport 51823 ct state established ct direction reply meta mark set meta mark | 0x100 accept`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing build rule %q", want)
		}
	}
	rules := 0
	for line := range strings.SplitSeq(got, "\n") {
		if strings.Contains(line, "tcp ") || strings.Contains(line, "ct state ") {
			rules++
		}
	}
	if rules != 6 || strings.Contains(got, "proxy.scope") {
		t.Fatalf("found unexpected build rules:\n%s", got)
	}
	if got := firewall(desired, nil, true, ingressSockets{proxy: sockets.proxy}, m.activeBuildPaths()); strings.Contains(got, "51823") {
		t.Fatalf("a transfer has no identified agent socket:\n%s", got)
	}
	desired.Peers = nil
	if got := firewall(desired, nil, true, sockets, m.activeBuildPaths()); strings.Contains(got, "51823") {
		t.Fatalf("withdrawn peers still have build paths:\n%s", got)
	}
}

func TestFleetIngressRefusesAnAddressInAnExistingBridge(t *testing.T) {
	desired := &agentv1.MeshDesired{
		Address: "10.111.255.1/32", ContainerBlock: "10.112.0.0/20",
		Peers:   []*agentv1.MeshPeer{{Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20"}},
		Ingress: []*agentv1.MeshIngress{{From: "10.111.255.2", To: "10.112.15.193", Port: 8080, DockerAddress: "10.112.0.5"}},
	}
	local := []network{{bridge: "replica", subnet: netip.MustParsePrefix("10.112.0.0/26")}}
	if paths := ingressPaths(desired, local).in; len(paths) != 1 || paths[0].bridge != "replica" {
		t.Fatalf("the fleet address did not use its replica's bridge: %v", paths)
	}
	local = append(local, network{bridge: "existing", subnet: netip.MustParsePrefix("10.112.15.192/26")})
	if paths := ingressPaths(desired, local).in; len(paths) != 0 {
		t.Fatalf("the fleet address was opened inside an existing Docker subnet: %v", paths)
	}
}

func TestVolumeFirewallScopesBothEndsOfTheTransfer(t *testing.T) {
	path := volumePath{server: "peer", local: netip.MustParseAddr("10.111.255.1"), peer: netip.MustParseAddr("10.111.255.2")}
	agent := cgroupRef{path: "system.slice/dockwell.service", level: 2, inode: 9}
	for _, tc := range []struct {
		name, request, reply string
		sockets              ingressSockets
	}{
		{
			name: "publish", sockets: ingressSockets{agent: agent, volumeSource: path},
			request: `iifname "dockwell-mesh" ip saddr 10.111.255.2 ip daddr 10.111.255.1`,
			reply:   `oifname "dockwell-mesh" ip saddr 10.111.255.1 ip daddr 10.111.255.2`,
		},
		{
			name: "pull", sockets: ingressSockets{agent: agent, volumePull: path},
			request: `oifname "dockwell-mesh" ip saddr 10.111.255.1 ip daddr 10.111.255.2`,
			reply:   `iifname "dockwell-mesh" ip saddr 10.111.255.2 ip daddr 10.111.255.1`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := firewall(&agentv1.MeshDesired{}, nil, true, tc.sockets, nil)
			var rules []string
			for line := range strings.SplitSeq(got, "\n") {
				if strings.Contains(line, "51824") {
					rules = append(rules, line)
				}
			}
			const accept = " meta mark set meta mark | 0x100 accept"
			req := tc.request + " tcp dport 51824 ct direction original"
			want := []string{
				req + ` ct state new tcp flags & (fin | syn | rst | ack) == syn socket cgroupv2 level 2 "system.slice/dockwell.service"` + accept,
				req + " ct state established,related" + accept,
				tc.reply + " tcp sport 51824 ct state established ct direction reply" + accept,
			}
			if len(rules) != len(want) {
				t.Fatalf("transfer rules = %q", rules)
			}
			for _, rule := range want {
				if !strings.Contains(got, rule+"\n") {
					t.Errorf("missing transfer rule %q", rule)
				}
			}
		})
	}
	for _, sockets := range []ingressSockets{{agent: agent}, {volumeSource: path, volumePull: path}} {
		if got := firewall(&agentv1.MeshDesired{}, nil, true, sockets, nil); strings.Contains(got, "51824") {
			t.Errorf("the volume port opened without both a live path and a known agent cgroup:\n%s", got)
		}
	}
}

// N9: the cgroups the paths name resolve against the cgroup v2 mount, as nft
// looks for them, and a cgroup made again under its path is another.
func TestIngressCgroupsResolveOnTheirMount(t *testing.T) {
	dir := t.TempDir()
	info := filepath.Join(dir, "mountinfo")
	unified := "25 1 0:22 / /sys/fs/cgroup rw,nosuid shared:9 - cgroup2 cgroup2 rw,nsdelegate\n"
	hybrid := "30 25 0:26 / /sys/fs/cgroup/net_cls rw shared:11 - cgroup net_cls rw,net_cls\n" +
		"31 25 0:27 / /sys/fs/cgroup/unified rw shared:12 - cgroup2 cgroup2 rw\n"
	for _, c := range []struct{ table, want string }{{unified, "/sys/fs/cgroup"}, {hybrid, "/sys/fs/cgroup/unified"}, {"", ""}} {
		if err := os.WriteFile(info, []byte(c.table), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := cgroupMount(info); got != c.want {
			t.Errorf("cgroupMount = %q, want %q", got, c.want)
		}
	}

	root := filepath.Join(dir, "cgroup")
	scope := filepath.Join(root, "unified", "system.slice", "docker-abc.scope")
	if err := os.MkdirAll(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	// On a hybrid host nft takes the path below unified/, at the cgroup's own level.
	ref := resolveCgroup(root, filepath.Join(root, "unified"), "/system.slice/docker-abc.scope")
	if want := `socket cgroupv2 level 2 "unified/system.slice/docker-abc.scope"`; ref.match() != want || !ref.current() {
		t.Fatalf("resolved %+v (%q), want %s and current", ref, ref.match(), want)
	}
	for _, bad := range []struct{ mount, path string }{
		{filepath.Join(root, "unified"), "/"},
		{filepath.Join(root, "unified"), "/system.slice/gone.scope"},
		{filepath.Join(root, "unified"), "/system.slice/../system.slice/docker-abc.scope"},
		{dir, "/cgroup/unified/system.slice/docker-abc.scope"},
		{"", "/system.slice/docker-abc.scope"},
	} {
		if got := resolveCgroup(root, bad.mount, bad.path); got.known() || got.match() != "" {
			t.Errorf("resolveCgroup(%q, %q) = %+v, want none", bad.mount, bad.path, got)
		}
	}
	// Keep the original inode allocated while recreating the scope.
	if err := os.Rename(scope, scope+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	again := resolveCgroup(root, filepath.Join(root, "unified"), "/system.slice/docker-abc.scope")
	if again.inode == ref.inode {
		t.Fatalf("recreated cgroup has the original inode %d", ref.inode)
	}
	if ref.current() || !again.current() {
		t.Errorf("a cgroup made again reads %+v, the old one current %v", again, ref.current())
	}
	if (ingressSockets{proxy: again}) == (ingressSockets{proxy: ref}) {
		t.Error("the rules wouldn't load again for a cgroup made again")
	}
}

func TestOwnCgroupIsTheV2Line(t *testing.T) {
	proc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	table := "12:net_cls,net_prio:/\n1:name=systemd:/system.slice/dockwell.service\n0::/system.slice/dockwell.service\n"
	if err := os.WriteFile(filepath.Join(proc, "self", "cgroup"), []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := cgroupOfSelf(proc); got != "/system.slice/dockwell.service" {
		t.Errorf("cgroupOfSelf = %q", got)
	}
}

func TestApprovedRotationSurvivesAgentRestart(t *testing.T) {
	ctx := t.Context()
	m := &Manager{Dir: t.TempDir(), Fake: true}
	if err := m.Apply(ctx, &agentv1.MeshDesired{Probe: true}); err != nil {
		t.Fatal(err)
	}
	first := m.Report(ctx)
	if len(first.GetNextPublicKey()) != 32 || bytes.Equal(first.GetPublicKey(), first.GetNextPublicKey()) {
		t.Fatalf("the agent did not stage a distinct key: %v", first)
	}
	rotated := &agentv1.MeshDesired{ListenPort: 51820, Generation: 2, PublicKey: first.GetNextPublicKey()}
	// Simulate a restart before the controller commits the staged key.
	m = &Manager{Dir: m.Dir, Fake: true}
	if err := m.Apply(ctx, rotated); err != nil {
		t.Fatal(err)
	}
	m = &Manager{Dir: m.Dir, Fake: true}
	if err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	report := m.Report(ctx)
	if !bytes.Equal(report.GetPublicKey(), first.GetNextPublicKey()) || bytes.Equal(report.GetNextPublicKey(), first.GetPublicKey()) ||
		bytes.Equal(report.GetPublicKey(), report.GetNextPublicKey()) {
		t.Fatalf("restored key or staged candidate is wrong: %v", report)
	}
	if err := m.selectKey(first.GetPublicKey()); err == nil {
		t.Fatal("the retired key was still usable")
	}
}

func TestFleetRoutingClassifiesOnlyReviewedNewTuples(t *testing.T) {
	desired := &agentv1.MeshDesired{
		Address: "10.111.255.1/32", ContainerBlock: "10.112.0.0/20",
		Peers: []*agentv1.MeshPeer{{Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20"}},
		Ingress: []*agentv1.MeshIngress{
			{From: "10.111.255.2", To: "10.112.15.193", Port: 8080, DockerAddress: "10.112.0.5"},
			{From: "10.111.255.2", To: "10.112.0.5", Port: 8081},
		},
	}
	local := []network{{bridge: "br-app", subnet: netip.MustParsePrefix("10.112.0.0/26")}}
	_, rules, ok := strings.Cut(firewall(desired, local, true, ingressSockets{}, nil), "chain fleet_route {")
	if !ok {
		t.Fatal("fleet routing classifier is absent")
	}
	rules, _, _ = strings.Cut(rules, "\n}")
	want := `iifname "dockwell-mesh" ip saddr 10.111.255.2 ip daddr 10.112.15.193 tcp dport 8080 meta mark set meta mark | 0x80`
	if !strings.Contains(rules, want) || strings.Count(rules, "tcp dport") != 1 ||
		strings.Contains(rules, "8081") || !strings.Contains(rules, "ct state established ct direction original ct mark") {
		t.Fatalf("unexpected fleet classifier:\n%s", rules)
	}
}

// Each way a host can lack the legacy tables sends the agent to the BPF guard,
// including a kernel with no legacy x_tables at all (#978's re-check, N1).
func TestMeshLegacyTableMissing(t *testing.T) {
	for text, missing := range map[string]bool{
		"iptables v1.8.10 (legacy): can't initialize iptables table `raw': Table does not exist (do you need to insmod?)": true,
		"iptables v1.8.10 (legacy): iptables who? (do you need to insmod?)":                                               true,
		"iptables v1.8.10 (legacy): Another app is currently holding the xtables lock":                                    false,
		"iptables v1.8.10 (legacy): Permission denied (you must be root)":                                                 false,
	} {
		if got := legacyTableMissing(errors.New(text)); got != missing {
			t.Errorf("legacyTableMissing(%q) = %v, want %v", text, got, missing)
		}
	}
}
