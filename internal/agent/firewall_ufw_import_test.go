// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
)

func ufwRestoreFixture(pins access.Pins) (*ufwHost, fstest.MapFS) {
	files := fstest.MapFS{
		"etc/default/ufw": {Data: []byte("IPV6=no\nMANAGE_BUILTINS=no\n")},
		"etc/ufw/user.rules": {Data: []byte(
			"-A ufw-user-input -p tcp -s 10.0.0.0/8 --dport 22 -j ACCEPT\n",
		)},
		"proc/net/tcp": {Data: []byte(fmt.Sprintf("header\n0: 00000000:%04X 00000000:0000 0A\n", pins.SSHPorts[0]))},
	}
	for _, name := range []string{"ufw.conf", "sysctl.conf", "before.rules", "after.rules", "before6.rules", "after6.rules", "user6.rules"} {
		files["etc/ufw/"+name] = &fstest.MapFile{}
		files["usr/share/ufw/iptables/"+name] = &fstest.MapFile{}
	}
	f := &fakeTools{outputs: map[string]hosttool.Result{
		"nft -j -t list ruleset": ok([]byte(`{"nftables":[]}`)),
		"iptables-legacy-save":   ok(nil), "ip6tables-legacy-save": ok(nil),
	}}
	return &ufwHost{reader: reader(f, nil), files: files, pins: func(context.Context) (access.Pins, error) { return pins, nil }}, files
}

func TestUFWRestoreChecksTheSavedPolicyAgainstLiveSSH(t *testing.T) {
	lan := netip.MustParseAddr("10.1.2.3")
	home := netip.MustParseAddr("203.0.113.7")
	for _, test := range []struct {
		name        string
		port        uint16
		peers       []netip.Addr
		destination string
		v6Only      bool
		want        string
	}{
		{name: "original peer", port: 22, peers: []netip.Addr{lan}},
		{
			name: "later peer alongside original", port: 22, peers: []netip.Addr{lan, home},
			want: "rule later currently allows SSH from 203.0.113.7 on port 22. Restoring ufw would block new SSH connections from 203.0.113.7. Sign in over SSH from an address ufw allows and close the session from 203.0.113.7, then try again",
		},
		{
			name: "sshd moved without a current client", port: 2222,
			want: "rule later currently allows SSH on port 2222. Restoring ufw would block new SSH connections on port 2222. Move sshd back to a port ufw allows, then try again",
		},
		{name: "original peer at allowed destination", port: 22, peers: []netip.Addr{lan}, destination: "192.0.2.1"},
		{
			name: "original peer at a different destination", port: 22, peers: []netip.Addr{lan}, destination: "192.0.2.2",
			want: "rule later currently allows SSH from 10.1.2.3 on port 22. Restoring ufw would block new SSH connections from 10.1.2.3. Sign in over SSH from an address ufw allows and close the session from 10.1.2.3, then try again",
		},
		{
			name: "IPv6-only listener with an IPv4 allow", port: 22, v6Only: true,
			want: "no known SSH client can reach port 22 under the original ufw rules, so Dockwell cannot verify access after restoring ufw. Sign in over SSH from an address and port ufw allows, then try again",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			pins := access.Pins{SSHPorts: []uint16{test.port}}
			for _, peer := range test.peers {
				pins.SSHFrom = append(pins.SSHFrom, netip.PrefixFrom(peer, 32))
				pins.SSHConnections = append(pins.SSHConnections,
					access.SSHConnection{Peer: peer, Local: netip.AddrPortFrom(netip.MustParseAddr("192.0.2.1"), test.port)})
			}
			h, files := ufwRestoreFixture(pins)
			if test.destination != "" {
				files["etc/ufw/user.rules"].Data = []byte(fmt.Sprintf(
					"-A ufw-user-input -p tcp -s 10.0.0.0/8 -d %s --dport 22 -j ACCEPT\n", test.destination))
			}
			if test.v6Only {
				delete(files, "proc/net/tcp")
				files["proc/net/tcp6"] = &fstest.MapFile{Data: []byte("header\n0: 00000000000000000000000000000000:0016 00000000000000000000000000000000:0000 0A\n")}
				files["etc/ufw/user.rules"].Data = []byte("-A ufw-user-input -p tcp --dport 22 -j ACCEPT\n")
			}
			hash, _, err := h.config(false)
			if err != nil {
				t.Fatal(err)
			}
			later := &resourcev1.FirewallRule{
				Action: resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW, Protocol: resourcev1.Protocol_PROTOCOL_TCP, Port: uint32(test.port),
			}
			if test.port == 22 {
				later.Sources = []string{home.String() + "/32"}
			}
			if test.destination != "" {
				later.Sources = []string{lan.String() + "/32"}
			}
			if test.v6Only {
				later.Sources = []string{"0.0.0.0/0"}
			}
			err = h.CheckUFWRestore(t.Context(), &nftables.UFW{Files: hash}, map[string]*resourcev1.FirewallRule{"later": later})
			if test.want == "" && err != nil || test.want != "" && (err == nil || err.Error() != test.want) {
				t.Fatalf("restore check = %v, want %q", err, test.want)
			}
		})
	}
}

func TestUFWRestoreProtectsControlPlaneLaterAllows(t *testing.T) {
	for _, test := range []struct {
		name         string
		port         uint16
		own, proxied bool
		saved        string
		refused      bool
	}{
		{name: "own only in Dockwell", port: 7600, own: true, refused: true},
		{name: "proxy only in Dockwell", port: 8443, proxied: true, refused: true},
		{name: "saved policy covers the whole port", port: 8443, proxied: true, saved: "-A ufw-user-input -p tcp --dport 8443 -j ACCEPT\n"},
		{name: "saved policy would narrow sources", port: 8443, proxied: true, saved: "-A ufw-user-input -p tcp -s 10.0.0.0/8 --dport 8443 -j ACCEPT\n", refused: true},
		{name: "ordinary application", port: 28080},
	} {
		t.Run(test.name, func(t *testing.T) {
			pins := access.Pins{SSHPorts: []uint16{22}}
			if test.own {
				pins.Own = []uint16{test.port}
			}
			h, files := ufwRestoreFixture(pins)
			files["etc/ufw/user.rules"].Data = []byte("-A ufw-user-input -p tcp --dport 22 -j ACCEPT\n" + test.saved)
			if test.proxied {
				h.proxied = func() []uint16 { return []uint16{test.port} }
			}
			hash, _, err := h.config(false)
			if err != nil {
				t.Fatal(err)
			}
			rules := map[string]*resourcev1.FirewallRule{
				"later": {Port: uint32(test.port), Action: resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW, Protocol: resourcev1.Protocol_PROTOCOL_TCP},
			}
			err = h.CheckUFWRestore(t.Context(), &nftables.UFW{Files: hash}, rules)
			if !test.refused {
				if err != nil {
					t.Fatalf("restoration was refused: %v", err)
				}
				return
			}
			want := fmt.Sprintf("rule later allows control plane traffic on TCP port %d that ufw would block. Restoring ufw would cut off that access. Move the control plane connection to a route ufw allows, then try again", test.port)
			if err == nil || err.Error() != want {
				t.Fatalf("restore check = %v, want %q", err, want)
			}
		})
	}
}

func TestUFWBootUnitIsRequiredBeforeNetworking(t *testing.T) {
	unit := ufwBootContents("/usr/sbin/nft", "/var/lib/dockwell/agent/access")
	if !strings.Contains(unit, "\nBefore=network-pre.target docker.service\n") {
		t.Fatalf("unit is not ordered before networking: %s", unit)
	}
	if !strings.Contains(unit, "\nRequiredBy=network-pre.target\n") {
		t.Fatalf("network-pre.target does not require the unit: %s", unit)
	}
}

func TestUFWInspectRefusesTakeoverWithoutSystemd(t *testing.T) {
	host, _ := ufwRestoreFixture(access.Pins{SSHPorts: []uint16{22}})
	host.reader.tools = &hosttool.Runner{Off: true}
	_, _, err := host.Inspect(t.Context())
	var refusal *access.UFWRefusal
	if !errors.As(err, &refusal) || refusal.Reason != dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_BOOT {
		t.Fatalf("inspect without systemd returned %v, want a boot refusal", err)
	}
}

// These phrases are matched by the panel when the agent's error reaches it
// through planning, apply or Keep without a typed payload.
func TestUFWRestorePanelDiagnosticPhrases(t *testing.T) {
	h, _ := ufwRestoreFixture(access.Pins{SSHPorts: []uint16{22}, SSHByConfig: true})
	old := &nftables.UFW{Files: "old-fingerprint"}
	if err := h.CheckUFWRestore(t.Context(), old, nil); err == nil ||
		!strings.HasPrefix(err.Error(), "ufw's saved files changed since takeover") {
		t.Fatalf("unexpected restore diagnostic: %v", err)
	}
	if err := h.SetUFW(t.Context(), old, false); err == nil ||
		!strings.HasPrefix(err.Error(), "ufw's saved files changed during takeover") {
		t.Fatalf("unexpected takeover diagnostic: %v", err)
	}
	hash, _, err := h.config(false)
	if err != nil {
		t.Fatal(err)
	}
	saved := &nftables.UFW{Files: hash}
	if err := h.CheckUFWRestore(t.Context(), saved, nil); err == nil ||
		!strings.HasPrefix(err.Error(), "live SSH access could not be verified, so Dockwell cannot restore ufw") {
		t.Fatalf("unexpected unreadable-SSH diagnostic: %v", err)
	}
	h.reader = reader(&fakeTools{outputs: map[string]hosttool.Result{
		"nft -j -t list ruleset": ok([]byte(`{"nftables":[{"table":{"family":"ip6","name":"filter"}},{"chain":{"family":"ip6","table":"filter","name":"DOCKER"}}]}`)),
		"iptables-legacy-save":   ok(nil),
		"ip6tables-legacy-save":  ok(nil),
	}}, nil)
	if err := h.CheckUFWRestore(t.Context(), saved, nil); err == nil ||
		!strings.HasPrefix(err.Error(), "ufw's IPv6-off mode would erase the IPv6 chains Docker added") {
		t.Fatalf("unexpected Docker IPv6 diagnostic: %v", err)
	}
}

func TestUFWImportChecksWhatWouldBeLost(t *testing.T) {
	ssh := ufwRowOf("2222/tcp", "ALLOW IN", "Anywhere")
	ssh6 := ufwRowOf("2222/tcp (v6)", "ALLOW IN", "Anywhere (v6)")
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"allow only", ufwStatus(ssh, ssh6), ""},
		{"IPv6 off", ufwStatus(ssh), ""},
		{"deny", ufwStatus(ssh, ufwRowOf("9000", "DENY IN", "Anywhere")), "rule 2 (9000"},
		{"limit", ufwStatus(ufwRowOf("2222/tcp", "LIMIT IN", "Anywhere")), "rule 1 (2222/tcp"},
		{"outbound", ufwStatus(ssh, ufwRowOf("443", "ALLOW OUT", "Anywhere")), "rule 2 (443"},
		{"routed", ufwStatus(ssh, ufwRowOf("443", "ALLOW FWD", "Anywhere")), "rule 2 (443"},
		{"interface", ufwStatus(ufwRowOf("2222/tcp on eth0", "ALLOW IN", "Anywhere")), "network interface"},
		{"log", ufwStatus(ufwRowOf("2222/tcp", "ALLOW IN", "Anywhere (log)")), "logs matching traffic"},
		{"source port", ufwStatus(ufwRowOf("2222/tcp", "ALLOW IN", "192.0.2.1 53")), "its source"},
		{"default routed allow", []byte(strings.Replace(string(ufwStatus(ssh)), "disabled (routed)", "allow (routed)", 1)), "default routed"},
		{"inactive", []byte("Status: inactive\n"), "inactive"},
		{"missing SSH", ufwStatus(ufwRowOf("22/tcp", "ALLOW IN", "Anywhere")), "SSH on port 2222"},
		{"resolved app", []byte(strings.ReplaceAll(string(testdata(t, "ufw-apps.txt")), "22/tcp", "2222/tcp")), ""},
		{"unresolved app", ufwStatus(ssh, ufwRowOf("Some App", "ALLOW IN", "Anywhere")), "not a supported port"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			imported, err := parseUFWImport(tc.data)
			if err == nil {
				err = imported.checkSSHPorts([]uint16{2222})
			}
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("expected %q, got %v", tc.want, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r := imported.rules[0]; r.GetPort() != 2222 || r.GetProtocol() != resourcev1.Protocol_PROTOCOL_TCP {
				t.Fatalf("SSH rule is %v", r)
			}
			if tc.name == "IPv6 off" {
				if !slices.Equal(imported.rules[0].GetSources(), []string{"0.0.0.0/0"}) {
					t.Fatalf("IPv4-only allow widened: %v", imported.rules)
				}
			} else if sources := imported.rules[0].GetSources(); len(sources) != 0 {
				t.Fatalf("IPv4 and IPv6 pair did not merge: %v", imported.rules)
			}
		})
	}
}

func TestUFWImportProvesLiveAndSavedUserRules(t *testing.T) {
	// Debian 13's ufw 0.36.2-9 writes an app name surrounded by single quotes.
	// The actual iptables-nft-save 1.8.11 output escapes them inside double quotes.
	const saved = `*filter
:ufw-user-input - [0:0]
### RULES ###
### tuple ### allow tcp 2222 0.0.0.0/0 any 0.0.0.0/0 Dockwell%20test%20SSH - in
-A ufw-user-input -p tcp --dport 2222 -j ACCEPT -m comment --comment 'dapp_Dockwell%20test%20SSH'
### END RULES ###
COMMIT
`
	const live = `*filter
:INPUT DROP [30:4150]
:FORWARD DROP [0:0]
:OUTPUT ACCEPT [112:6772]
:ufw-user-input - [0:0]
:ufw-before-input - [0:0]
-A INPUT -j ufw-before-input
-A ufw-before-input -j ufw-user-input
-A ufw-user-input -p tcp -m tcp --dport 2222 -m comment --comment "\'dapp_Dockwell%20test%20SSH\'" -j ACCEPT
COMMIT
`
	h := &ufwHost{files: fstest.MapFS{"etc/ufw/user.rules": &fstest.MapFile{Data: []byte(saved)}}}
	packets := map[ufwPacket]bool{}
	baseline, err := readUFWFilter(live, 4, false, false, packets)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(baseline, "--dport 2222") {
		t.Fatal("the managed chain still contains a copy of the original allow")
	}
	candidate, err := parseUFWImport(ufwStatus(ufwRowOf("2222/tcp", "ALLOW IN", "Anywhere")))
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(packets, candidate.packets) {
		t.Fatalf("the live allow does not match the candidate: %v", packets)
	}
	if err := h.checkRuleFiles(false, packets); err != nil {
		t.Fatal(err)
	}
	h.files = fstest.MapFS{"etc/ufw/user.rules": &fstest.MapFile{Data: []byte(strings.ReplaceAll(saved, "2222", "22"))}}
	if err := h.checkRuleFiles(false, packets); err == nil {
		t.Fatal("accepted divergence from the saved ufw rules")
	}
	docker := strings.Replace(live, ":ufw-user-input", ":DOCKER-USER - [0:0]\n:ufw-user-input", 1)
	if _, err := readUFWFilter(docker, 4, false, false, map[ufwPacket]bool{}); err == nil {
		t.Fatal("accepted an unverified Docker forwarding path")
	}
	unknown := strings.Replace(live, "dapp_Dockwell%20test%20SSH", "custom_comment", 1)
	if _, err := readUFWFilter(unknown, 4, false, false, map[ufwPacket]bool{}); err == nil {
		t.Fatal("accepted unknown metadata on an inbound allow")
	}
}

func TestUFWDefaultRejectAcceptsCanonicalLiveRules(t *testing.T) {
	for _, test := range []struct {
		family int
		prefix string
		code   string
	}{
		{4, "ufw", "icmp-port-unreachable"},
		{6, "ufw6", "icmp6-port-unreachable"},
	} {
		raw := "*filter\n:INPUT DROP [0:0]\n:FORWARD DROP [0:0]\n:OUTPUT ACCEPT [0:0]\n:" +
			test.prefix + "-user-input - [0:0]\n:" + test.prefix + "-reject-input - [0:0]\n" +
			"-A INPUT -j " + test.prefix + "-reject-input\n-A " + test.prefix +
			"-reject-input -j REJECT --reject-with " + test.code + "\nCOMMIT\n"
		if _, err := readUFWFilter(raw, test.family, true, true, map[ufwPacket]bool{}); err != nil {
			t.Fatalf("IPv%d default reject was refused: %v", test.family, err)
		}
		if _, err := readUFWFilter(raw, test.family, true, false, map[ufwPacket]bool{}); err == nil {
			t.Fatalf("IPv%d reject was accepted as default deny", test.family)
		}
	}
}

func TestUFWProofKeepsSubsumedSelectorsRegardlessOfRuleOrder(t *testing.T) {
	any4 := ufwRowOf("2222/tcp", "ALLOW IN", "Anywhere")
	any6 := ufwRowOf("2222/tcp (v6)", "ALLOW IN", "Anywhere (v6)")
	one := ufwRowOf("2222/tcp", "ALLOW IN", "192.0.2.3")
	for _, rows := range [][]string{{any4, any6, one}, {one, any4, any6}} {
		candidate, err := parseUFWImport(ufwStatus(rows...))
		if err != nil {
			t.Fatal(err)
		}
		if len(candidate.packets) != 3 || len(candidate.rules) != 1 || len(candidate.rules[0].GetSources()) != 0 {
			t.Fatalf("lost or widened a selector: %v, %v", candidate.packets, candidate.rules)
		}
	}
}

func TestUFWRestoreKeepsDockerOwnedForwarding(t *testing.T) {
	const shared = `*filter
:FORWARD DROP [0:0]
:DOCKER - [0:0]
:DOCKER-USER - [0:0]
-A FORWARD -j DOCKER-USER
-A FORWARD -o docker0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A FORWARD -o docker0 -j DOCKER
-A FORWARD -i docker0 ! -o docker0 -j ACCEPT
-A FORWARD -i docker0 -o docker0 -j ACCEPT
-A FORWARD -j ufw-before-forward
-A DOCKER-USER -j RETURN
COMMIT
`
	got, err := ufwWithoutDocker(shared, 4)
	if err != nil || strings.TrimSpace(got) != "*filter\n:FORWARD DROP [0:0]\n-A FORWARD -j ufw-before-forward\nCOMMIT" {
		t.Fatalf("the restored comparison contains the wrong rules: %q, %v", got, err)
	}
	if _, err := ufwWithoutDocker(shared+"-A INPUT -j DOCKER\n", 4); err == nil {
		t.Fatal("accepted a shared Docker jump on the host input path")
	}
}

func TestUFWRestoreLeavesDockerRawAndNATTablesInPlace(t *testing.T) {
	const ruleset = `{"nftables":[
		{"table":{"family":"ip","name":"filter"}},
		{"chain":{"family":"ip","table":"filter","name":"DOCKER-FORWARD"}},
		{"table":{"family":"ip","name":"nat"}},
		{"table":{"family":"ip","name":"raw"}},
		{"chain":{"family":"ip","table":"raw","name":"PREROUTING"}},
		{"rule":{"family":"ip","table":"raw","chain":"PREROUTING"}}
	]}`
	f := &fakeTools{outputs: map[string]hosttool.Result{
		"nft -j -t list ruleset": ok([]byte(ruleset)),
		"iptables-legacy-save":   ok(nil),
		"ip6tables-legacy-save":  ok(nil),
	}}
	h := &ufwHost{reader: reader(f, nil)}
	counts, err := h.checkOtherTables(t.Context(), true)
	if err != nil || !maps.Equal(counts["ip"], map[string]int{"DOCKER-FORWARD": 0}) {
		t.Fatalf("expected only the shared filter to be compared on restore: %v, %v", counts, err)
	}
	if _, err := h.checkOtherTables(t.Context(), false); !errors.Is(err, errUFWDocker) {
		t.Fatalf("takeover must still refuse a host with Docker: %v", err)
	}
}

func TestUFWImportTranslatesStockNumericICMPv6(t *testing.T) {
	out := `add table ip6 filter
add chain ip6 filter INPUT { type filter hook input priority 0; policy drop; }
add chain ip6 filter ufw6-before-input
add chain ip6 filter ufw6-user-input
add rule ip6 filter INPUT counter jump ufw6-before-input
# -t filter -A ufw6-before-input -p ipv6-icmp --icmpv6-type 144 -j ACCEPT
# -t filter -A ufw6-before-input -s fe80::/10 -p ipv6-icmp -m icmp6 --icmpv6-type 151 -m hl --hl-eq 1 -j ACCEPT
add rule ip6 filter ufw6-before-input counter jump ufw6-user-input
`
	chains, err := translateUFWOutput(out, "ip6", 6)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(chains[1].Lines, []string{
		"icmpv6 type 144 counter accept",
		"ip6 saddr fe80::/10 icmpv6 type 151 ip6 hoplimit 1 counter accept",
		"counter jump v6_ufw6-user-input",
	}) || !chains[2].User {
		t.Fatalf("translated chains: %#v", chains)
	}
}

func TestUFWImportKeepsSavedLoggingInsertions(t *testing.T) {
	const saved = `*filter
-A ufw-user-input -p tcp --dport 2222 -j ACCEPT
-I ufw-logging-deny -m conntrack --ctstate INVALID -j RETURN -m limit --limit 3/min --limit-burst 10
-A ufw-logging-deny -j LOG --log-prefix "[UFW BLOCK] "
COMMIT
`
	appended, inserted, err := savedUFWBaseline([]byte(saved), "ufw", true)
	if err != nil || len(appended) != 1 || len(inserted) != 1 || !strings.HasPrefix(inserted[0], "-A ufw-logging-deny ") {
		t.Fatalf("saved logging rules: %v, %v, %v", appended, inserted, err)
	}
	custom := strings.Replace(saved, "-I ufw-logging-deny", "-I ufw-before-input", 1)
	if _, _, err := savedUFWBaseline([]byte(custom), "ufw", true); err == nil {
		t.Fatal("accepted a custom saved rule in the host input path")
	}
}
