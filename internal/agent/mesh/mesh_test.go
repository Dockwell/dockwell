// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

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
	got := firewall(conf, local, true)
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
	if got := firewall(conf, local, true); strings.Contains(got, "10.112.16.64/26") {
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
