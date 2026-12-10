// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

func TestFirewallDatabaseLeaseRules(t *testing.T) {
	desired := &agentv1.MeshDesired{
		Address: "10.111.255.1/32",
		Peers: []*agentv1.MeshPeer{
			{ServerId: "srv_standby", Address: "10.111.255.2/32"},
			{ServerId: "srv_primary", Address: "10.111.255.3/32"},
		},
		DatabaseLeases: []*agentv1.DatabaseLeaseDesired{
			{DatabaseId: "db1", Role: "primary", PeerMeshIp: "10.111.255.2/32"},
			{DatabaseId: "db2", Role: "standby", PeerMeshIp: "10.111.255.3"},
			{DatabaseId: "db3", Role: "primary", PeerMeshIp: "10.111.255.99"}, // unapproved peer ignored
		},
	}
	sockets := ingressSockets{
		agent: cgroupRef{level: 2, path: "system.slice/dockwell.service", inode: 42},
	}
	rules := firewall(desired, nil, false, sockets, nil)

	want := []string{
		`iifname "dockwell-mesh" ip saddr 10.111.255.3/32 ip daddr 10.111.255.1/32 udp dport 51827 meta mark set meta mark | 0x100 accept`,
		`iifname "dockwell-mesh" ip saddr 10.111.255.2/32 udp sport 51827 ip daddr 10.111.255.1/32 ct state established meta mark set meta mark | 0x100 accept`,
		`oifname "dockwell-mesh" ip saddr 10.111.255.1/32 ip daddr 10.111.255.2/32 udp dport 51827 socket cgroupv2 level 2 "system.slice/dockwell.service" meta mark set meta mark | 0x100 accept`,
		`oifname "dockwell-mesh" ip saddr 10.111.255.1/32 udp sport 51827 ip daddr 10.111.255.3/32 socket cgroupv2 level 2 "system.slice/dockwell.service" meta mark set meta mark | 0x100 accept`,
	}
	for _, line := range want {
		if !strings.Contains(rules, line) {
			t.Errorf("missing firewall rule:\nwant: %s\nin:\n%s", line, rules)
		}
	}
	if strings.Contains(rules, "10.111.255.99") {
		t.Errorf("unapproved peer 10.111.255.99 should not appear in rules:\n%s", rules)
	}
}

func TestKernelLeaseGuardScripts(t *testing.T) {
	tuple, err := parseLeaseTuple("10.112.1.10", 5432)
	if err != nil {
		t.Fatal(err)
	}
	probe := databaseLeaseProbeScript()
	for _, want := range []string{
		"table inet dockwell_db_lease_probe",
		"table bridge dockwell_db_lease_probe",
		"flags timeout",
		"192.0.2.1 . 5432 timeout 30s",
	} {
		if !strings.Contains(probe, want) {
			t.Errorf("probe script missing %q:\n%s", want, probe)
		}
	}

	guard := databaseLeaseGuardScript(tuple, 30*time.Second)
	for _, want := range []string{
		"table inet dockwell_db_lease",
		"table bridge dockwell_db_lease",
		"add element inet dockwell_db_lease guarded { 10.112.1.10 . 5432 }",
		"add element bridge dockwell_db_lease guarded { 10.112.1.10 . 5432 }",
		"add element inet dockwell_db_lease active { 10.112.1.10 . 5432 timeout 30s }",
		"delete element inet dockwell_db_lease active { 10.112.1.10 . 5432 }",
	} {
		if !strings.Contains(guard, want) {
			t.Errorf("guard script missing %q:\n%s", want, guard)
		}
	}

	teardown := databaseLeaseTeardownScript()
	if !strings.Contains(teardown, "delete table inet dockwell_db_lease") ||
		!strings.Contains(teardown, "delete table bridge dockwell_db_lease") {
		t.Errorf("unexpected teardown script:\n%s", teardown)
	}
}
