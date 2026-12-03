// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

var (
	iptables       = hosttool.Tool{Name: "iptables", Paths: []string{"/usr/sbin/iptables", "/sbin/iptables"}}
	iptablesLegacy = hosttool.Tool{Name: "iptables-legacy", Paths: []string{"/usr/sbin/iptables-legacy", "/sbin/iptables-legacy"}}
)

type iptablesRule struct {
	table, chain string
	args         []string
}

// Transit is already peerless and nft no longer filters the port. Legacy
// guards match the interface, so a cleanup error cannot keep a foreign UDP
// listener filtered after we delete the peerless device.
func (m *Manager) releaseTransit(ctx context.Context) error {
	err := m.setRule(ctx, iptables, interfaceForwardRule(fleet.TransitInterface), false)
	for _, rule := range transitGuardRules() {
		err = errors.Join(err, m.setRule(ctx, iptablesLegacy, rule, false))
	}
	return errors.Join(err, removeMeshLink(fleet.TransitInterface, fleet.TransitAlias))
}

func markMatch(mark uint32) string { return fmt.Sprintf("%#x/%#x", mark, mark) }

// The legacy mangle hooks run after the mesh nft hooks and before Docker's
// filter hooks. Flushing nftables cannot remove these drops.
func meshGuardRules() []iptablesRule {
	return interfaceGuardRules(fleet.Interface)
}

func (m *Manager) guardRules() []iptablesRule {
	rules := meshGuardRules()
	if m.desired.GetTransit() != nil {
		rules = append(rules, transitGuardRules()...)
	}
	for bridge := range m.dnsLoopback {
		rules = append(rules, dnsLoopbackGuard(bridge)...)
	}
	return rules
}

func interfaceGuardRules(w string) []iptablesRule {
	forward, probe := markMatch(nftables.MeshForwardMark), markMatch(nftables.MeshIngressMark)
	return []iptablesRule{
		{"mangle", "INPUT", []string{"-i", w, "-m", "mark", "!", "--mark", probe, "-j", "DROP"}},
		{"mangle", "OUTPUT", []string{"-o", w, "-m", "mark", "!", "--mark", probe, "-j", "DROP"}},
		{"mangle", "FORWARD", []string{"-i", w, "-m", "mark", "!", "--mark", forward, "-j", "DROP"}},
		{"mangle", "FORWARD", []string{"-o", w, "-m", "mark", "!", "--mark", forward, "-j", "DROP"}},
		// Reject premarked host traffic before the nft rules run. Received
		// tunnel packets have their outer marks cleared by WireGuard.
		{"raw", "OUTPUT", []string{"-o", w, "-m", "mark", "--mark", probe, "-j", "DROP"}},
	}
}

func transitGuardRules() []iptablesRule {
	rules := interfaceGuardRules(fleet.TransitInterface)
	for i := range rules {
		rules[i].args = slices.Insert(rules[i].args, len(rules[i].args)-2, "-m", "comment", "--comment", "dockwell-mesh-transit")
	}
	return rules
}

func dockerForwardRule() iptablesRule { return interfaceForwardRule(fleet.Interface) }

func interfaceForwardRule(name string) iptablesRule {
	return iptablesRule{"filter", "DOCKER-USER", []string{
		"-i", name, "-m", "mark", "--mark",
		markMatch(nftables.MeshForwardMark), "-m", "comment", "--comment", "dockwell-mesh", "-j", "ACCEPT",
	}}
}

// Older agent revisions used a block-specific forwarding rule and a NAT rule.
func previousDockerRules(block string) []iptablesRule {
	mark := markMatch(nftables.MeshForwardMark)
	rules := []iptablesRule{{"nat", "POSTROUTING", []string{"-o", fleet.Interface, "-m", "mark", "--mark", mark, "-j", "ACCEPT"}}}
	if block != "" {
		rules = append(rules, iptablesRule{"filter", "DOCKER-USER", []string{
			"-i", fleet.Interface, "-d", block,
			"-m", "mark", "--mark", mark, "-j", "ACCEPT",
		}})
	}
	return rules
}

func (m *Manager) iptablesCommand(ctx context.Context, tool hosttool.Tool, args ...string) (hosttool.Result, error) {
	if m.Tools == nil {
		return hosttool.Result{}, errors.New("no iptables runner is available")
	}
	return m.Tools.Run(ctx, tool, 5*time.Second, nil, append([]string{"-w", "3"}, args...)...)
}

func (m *Manager) checkChain(ctx context.Context, tool hosttool.Tool, tableName, chain string) error {
	res, err := m.iptablesCommand(ctx, tool, "-t", tableName, "-S", chain)
	if err == nil && res.Code != 0 {
		err = hosttool.Fail(tool.Name, res)
	}
	return err
}

// guardPresent reads both legacy tables with two commands instead of a
// separate invocation for each guard rule.
func (m *Manager) guardPresent(ctx context.Context) bool {
	rules := m.guardRules()
	for _, tableName := range []string{"mangle", "raw"} {
		res, err := m.iptablesCommand(ctx, iptablesLegacy, "-t", tableName, "-S")
		if err != nil || res.Code != 0 || !hasGuardRules(string(res.Out), tableName, rules) {
			return false
		}
	}
	return true
}

func hasGuardRules(listing, tableName string, rules []iptablesRule) bool {
	rows := strings.Split(listing, "\n")
	for _, rule := range rules {
		if rule.table == tableName &&
			!slices.Contains(rows, "-A "+rule.chain+" "+strings.Join(rule.args, " ")) {
			return false
		}
	}
	return true
}

func (m *Manager) setRule(ctx context.Context, tool hosttool.Tool, rule iptablesRule, present bool) error {
	run := func(action string) (hosttool.Result, error) {
		args := []string{"-t", rule.table, action, rule.chain}
		return m.iptablesCommand(ctx, tool, append(args, rule.args...)...)
	}
	for {
		res, err := run("-C")
		if err != nil {
			return err
		}
		switch res.Code {
		case 0:
			if present {
				return nil
			}
		case 1:
			if !present {
				return nil
			}
		default:
			return hosttool.Fail(tool.Name, res)
		}
		action := "-D"
		if present {
			action = "-I"
		}
		res, err = run(action)
		if err != nil {
			return err
		}
		if res.Code != 0 {
			return hosttool.Fail(tool.Name, res)
		}
		if present {
			return nil
		}
	}
}
