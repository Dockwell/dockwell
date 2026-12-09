// SPDX-License-Identifier: AGPL-3.0-only

package firewall

import (
	"slices"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestAnnotateProxyPortsClearsAgentSuppliedFields(t *testing.T) {
	makeTable := func() *dockwellv1.DockwellTable {
		return &dockwellv1.DockwellTable{
			Rules: []*dockwellv1.DockwellFirewallRule{{
				Name:                        "deny-address",
				Rule:                        &resourcev1.FirewallRule{Action: resourcev1.FirewallAction_FIREWALL_ACTION_DENY, Sources: []string{"198.51.100.23/32"}},
				ExceptedProxyPorts:          []uint32{443},
				ExceptedProxyPortsOutOfDate: true,
				CurrentProxyPorts:           []uint32{9999},
			}},
			WaitingRules: []*dockwellv1.DockwellFirewallRule{{
				Name:                        "waiting-deny",
				Rule:                        &resourcev1.FirewallRule{Action: resourcev1.FirewallAction_FIREWALL_ACTION_DENY, Sources: []string{"198.51.100.24/32"}},
				ExceptedProxyPorts:          []uint32{443},
				ExceptedProxyPortsOutOfDate: true,
				CurrentProxyPorts:           []uint32{8888},
			}},
		}
	}

	t.Run("nil proxyPorts callback clears spoofed fields", func(t *testing.T) {
		h := &Handler{}
		table := makeTable()
		h.annotateProxyPorts("srv_1", table)
		for _, r := range append(slices.Clone(table.GetRules()), table.GetWaitingRules()...) {
			if r.GetExceptedProxyPortsOutOfDate() || len(r.GetCurrentProxyPorts()) != 0 {
				t.Fatalf("rule %s kept spoofed fields: out_of_date=%v current=%v", r.GetName(), r.GetExceptedProxyPortsOutOfDate(), r.GetCurrentProxyPorts())
			}
		}
	})

	t.Run("empty control server clears spoofed fields", func(t *testing.T) {
		h := &Handler{proxyPorts: func() (string, []uint32) { return "", []uint32{443} }}
		table := makeTable()
		h.annotateProxyPorts("srv_1", table)
		for _, r := range append(slices.Clone(table.GetRules()), table.GetWaitingRules()...) {
			if r.GetExceptedProxyPortsOutOfDate() || len(r.GetCurrentProxyPorts()) != 0 {
				t.Fatalf("rule %s kept spoofed fields: out_of_date=%v current=%v", r.GetName(), r.GetExceptedProxyPortsOutOfDate(), r.GetCurrentProxyPorts())
			}
		}
	})

	t.Run("matching rule on control server clears spoofed flag and replaces current ports", func(t *testing.T) {
		h := &Handler{proxyPorts: func() (string, []uint32) { return "srv_1", []uint32{443} }}
		table := makeTable()
		h.annotateProxyPorts("srv_1", table)
		for _, r := range append(slices.Clone(table.GetRules()), table.GetWaitingRules()...) {
			if r.GetExceptedProxyPortsOutOfDate() || !slices.Equal(r.GetCurrentProxyPorts(), []uint32{443}) {
				t.Fatalf("rule %s = out_of_date=%v current=%v, want false [443]", r.GetName(), r.GetExceptedProxyPortsOutOfDate(), r.GetCurrentProxyPorts())
			}
		}
	})

	t.Run("member server without recorded ports clears spoofed fields", func(t *testing.T) {
		h := &Handler{proxyPorts: func() (string, []uint32) { return "srv_control", []uint32{443} }}
		table := &dockwellv1.DockwellTable{
			Rules: []*dockwellv1.DockwellFirewallRule{{
				Name:                        "deny-member",
				Rule:                        &resourcev1.FirewallRule{Action: resourcev1.FirewallAction_FIREWALL_ACTION_DENY, Sources: []string{"198.51.100.23/32"}},
				ExceptedProxyPortsOutOfDate: true,
				CurrentProxyPorts:           []uint32{443, 9999},
			}},
		}
		h.annotateProxyPorts("srv_member", table)
		r := table.GetRules()[0]
		if r.GetExceptedProxyPortsOutOfDate() || len(r.GetCurrentProxyPorts()) != 0 {
			t.Fatalf("member rule kept spoofed fields: out_of_date=%v current=%v", r.GetExceptedProxyPortsOutOfDate(), r.GetCurrentProxyPorts())
		}
	})
}

func TestAnnotateProxyPortsFallbackAndEligibility(t *testing.T) {
	h := &Handler{proxyPorts: func() (string, []uint32) { return "srv_control", []uint32{443, 8443} }}
	table := &dockwellv1.DockwellTable{
		Rules: []*dockwellv1.DockwellFirewallRule{
			{
				// Field 3 empty, rule.excepted_proxy_ports matches current: must NOT be flagged out of date.
				Name: "fallback-matching",
				Rule: &resourcev1.FirewallRule{
					Action:             resourcev1.FirewallAction_FIREWALL_ACTION_DENY,
					Sources:            []string{"198.51.100.23/32"},
					ExceptedProxyPorts: []uint32{8443, 443},
				},
			},
			{
				// Field 3 empty, rule.excepted_proxy_ports differs from current: flagged out of date.
				Name: "fallback-stale",
				Rule: &resourcev1.FirewallRule{
					Action:             resourcev1.FirewallAction_FIREWALL_ACTION_DENY,
					Sources:            []string{"198.51.100.24/32"},
					ExceptedProxyPorts: []uint32{443},
				},
			},
			{
				// UDP address deny on control server is not eligible.
				Name: "deny-udp",
				Rule: &resourcev1.FirewallRule{
					Action:   resourcev1.FirewallAction_FIREWALL_ACTION_DENY,
					Protocol: resourcev1.Protocol_PROTOCOL_UDP,
					Sources:  []string{"198.51.100.25/32"},
				},
			},
			{
				// Port-specific TCP deny on control server is not eligible.
				Name: "deny-port",
				Rule: &resourcev1.FirewallRule{
					Action:   resourcev1.FirewallAction_FIREWALL_ACTION_DENY,
					Protocol: resourcev1.Protocol_PROTOCOL_TCP,
					Port:     8080,
					Sources:  []string{"198.51.100.26/32"},
				},
			},
			{
				// Allow rule on control server is not eligible.
				Name: "allow-443",
				Rule: &resourcev1.FirewallRule{
					Action:   resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW,
					Protocol: resourcev1.Protocol_PROTOCOL_TCP,
					Port:     443,
				},
			},
		},
		WaitingRules: []*dockwellv1.DockwellFirewallRule{{
			Name:               "waiting-stale",
			Rule:               &resourcev1.FirewallRule{Action: resourcev1.FirewallAction_FIREWALL_ACTION_DENY, Sources: []string{"198.51.100.27/32"}},
			ExceptedProxyPorts: []uint32{443},
		}},
	}
	h.annotateProxyPorts("srv_control", table)

	byName := make(map[string]*dockwellv1.DockwellFirewallRule, len(table.GetRules()))
	for _, r := range table.GetRules() {
		byName[r.GetName()] = r
	}
	if r := byName["fallback-matching"]; r.GetExceptedProxyPortsOutOfDate() || !slices.Equal(r.GetCurrentProxyPorts(), []uint32{443, 8443}) {
		t.Fatalf("fallback-matching = out_of_date=%v current=%v, want false [443 8443]", r.GetExceptedProxyPortsOutOfDate(), r.GetCurrentProxyPorts())
	}
	if r := byName["fallback-stale"]; !r.GetExceptedProxyPortsOutOfDate() || !slices.Equal(r.GetCurrentProxyPorts(), []uint32{443, 8443}) {
		t.Fatalf("fallback-stale = out_of_date=%v current=%v, want true [443 8443]", r.GetExceptedProxyPortsOutOfDate(), r.GetCurrentProxyPorts())
	}
	for _, name := range []string{"deny-udp", "deny-port", "allow-443"} {
		if r := byName[name]; r.GetExceptedProxyPortsOutOfDate() || len(r.GetCurrentProxyPorts()) != 0 {
			t.Fatalf("%s = out_of_date=%v current=%v, want false []", name, r.GetExceptedProxyPortsOutOfDate(), r.GetCurrentProxyPorts())
		}
	}
	if w := table.GetWaitingRules()[0]; !w.GetExceptedProxyPortsOutOfDate() || !slices.Equal(w.GetCurrentProxyPorts(), []uint32{443, 8443}) {
		t.Fatalf("waiting-stale = out_of_date=%v current=%v, want true [443 8443]", w.GetExceptedProxyPortsOutOfDate(), w.GetCurrentProxyPorts())
	}
}
