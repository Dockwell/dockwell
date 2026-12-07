// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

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
	const saved = `*filter
:ufw-user-input - [0:0]
### RULES ###
### tuple ### allow tcp 2222 0.0.0.0/0 any 0.0.0.0/0 OpenSSH - in
-A ufw-user-input -p tcp --dport 2222 -m comment --comment 'dapp_OpenSSH' -j ACCEPT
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
-A ufw-user-input -p tcp -m tcp --dport 2222 -m comment --comment "dapp_OpenSSH" -j ACCEPT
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
	if !maps.Equal(packets, ufwPackets(candidate.rules)) {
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
