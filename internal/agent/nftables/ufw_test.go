// SPDX-License-Identifier: AGPL-3.0-only

package nftables

import (
	"net/netip"
	"strings"
	"testing"
)

func TestUFWRulesStayInHostInputAndKeepTheirDestination(t *testing.T) {
	table := Table{
		DockerInterfaces: []string{"br-1a2b3c4d5e6f"},
		UFW: &UFW{Chains: []UFWChain{
			{Name: "v4_INPUT", Hook: "input", Family: "ipv4", Policy: "DROP", Lines: []string{"jump v4_ufw-user-input"}},
			{Name: "v4_ufw-user-input", User: true},
			{Name: "v4_FORWARD", Hook: "forward", Family: "ipv4", Policy: "DROP"},
		}},
		Pins: []Rule{{Name: "pin SSH", Protocol: "tcp", Ports: []uint16{2222}}},
		Allows: []Rule{
			{
				Name: "imported SSH", Protocol: "tcp", Ports: []uint16{2222},
				Sources: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, Destination: netip.MustParsePrefix("203.0.113.5/32"),
			},
		},
	}
	script, err := table.Script()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "ip saddr 192.0.2.0/24 ip daddr 203.0.113.5/32 tcp dport 2222 accept") ||
		strings.Contains(script, "pin SSH") || strings.Contains(script, "chain published") {
		t.Fatalf("ufw allowance widened or lost its scope:\n%s", script)
	}
	_, forward, found := strings.Cut(script, "chain forward {")
	if !found || !strings.Contains(forward, `iifname "docker0" meta iifkind "bridge" accept`) ||
		!strings.Contains(forward, `oifname "docker0" meta oifkind "bridge" accept`) ||
		!strings.Contains(forward, `iifname { "br-1a2b3c4d5e6f" } meta iifkind "bridge" accept`) ||
		!strings.Contains(forward, `oifname { "br-1a2b3c4d5e6f" } meta oifkind "bridge" accept`) ||
		!strings.Contains(forward, "meta nfproto ipv4 jump v4_FORWARD") {
		t.Fatalf("missing Docker forwarding or preserved ufw path:\n%s", script)
	}
}
