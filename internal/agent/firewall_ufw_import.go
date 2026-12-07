// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
)

// ufwImport describes the user rules only. Before changing ownership the
// caller must also prove the policy of the live chains.
type ufwImport struct {
	rules   []*resourcev1.FirewallRule
	packets map[ufwPacket]bool
	reject  bool
}

// parseUFWImport checks the status rows before projecting them. The ordinary
// read deliberately omits output and routed rules and ignores source ports
// and logging, which would lose information here.
func parseUFWImport(status []byte) (ufwImport, error) {
	defaultRefusal := func(direction, value string) error {
		return &access.UFWRefusal{
			Reason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_DEFAULTS,
			Err:    fmt.Errorf("ufw's default %s policy is %q", direction, value),
		}
	}
	candidate := ufwImport{packets: map[ufwPacket]bool{}}
	var active, defaultSeen, table bool
	var numbered uint32
	for line := range strings.SplitSeq(string(status), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "Status:"):
			if line != "Status: active" {
				return ufwImport{}, errors.New("ufw is inactive")
			}
			active = true
		case strings.HasPrefix(line, "Default:"):
			in, out, routed := ufwDefaults(line)
			if in != "deny" && in != "reject" {
				return ufwImport{}, defaultRefusal("incoming", in)
			}
			if out != "allow" {
				return ufwImport{}, defaultRefusal("outgoing", out)
			}
			if routed != "deny" && routed != "disabled" {
				return ufwImport{}, defaultRefusal("routed", routed)
			}
			defaultSeen, candidate.reject = true, in == "reject"
		case strings.HasPrefix(line, "--"):
			table = true
		case table:
			numbered++
			rules, err := ufwImportRow(line)
			if err != nil {
				return ufwImport{}, &access.UFWRefusal{
					Reason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_RULE,
					Rule:   numbered, Err: fmt.Errorf("ufw rule %d (%s): %w", numbered, line, err),
				}
			}
			for _, rule := range rules {
				for packet := range ufwPackets([]*resourcev1.FirewallRule{rule}) {
					candidate.packets[packet] = true
				}
				addUFWImportRule(&candidate, rule)
			}
			if len(candidate.rules) > 200 {
				return ufwImport{}, &access.UFWRefusal{
					Reason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_RULE,
					Rule:   numbered, Err: fmt.Errorf("ufw rule %d brings the takeover above 200 managed rules", numbered),
				}
			}
		}
	}
	if !defaultSeen {
		return ufwImport{}, errors.New("ufw did not report its default policies")
	}
	if !active {
		return ufwImport{}, errors.New("ufw did not report that it is active")
	}
	return candidate, nil
}

func (candidate ufwImport) checkSSHPorts(sshPorts []uint16) error {
	for _, port := range sshPorts {
		if !slices.ContainsFunc(candidate.rules, func(rule *resourcev1.FirewallRule) bool {
			return rule.GetProtocol() != resourcev1.Protocol_PROTOCOL_UDP &&
				(rule.GetPort() == 0 || rule.GetPort() == uint32(port))
		}) {
			return fmt.Errorf("ufw has no allow for SSH on port %d", port)
		}
	}
	return nil
}

func ufwDefaults(line string) (incoming, outgoing, routed string) {
	for part := range strings.SplitSeq(strings.TrimPrefix(line, "Default:"), ",") {
		value, scope, _ := strings.Cut(strings.TrimSpace(part), " ")
		switch scope {
		case "(incoming)":
			incoming = value
		case "(outgoing)":
			outgoing = value
		case "(routed)":
			routed = value
		}
	}
	return
}

func ufwImportRow(line string) ([]*resourcev1.FirewallRule, error) {
	line, comment, _ := strings.Cut(line, " # ")
	m := ufwRow().FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return nil, errors.New("the rule format is unknown")
	}
	if m[2] != "ALLOW" || m[3] != "IN" {
		return nil, errors.New("only inbound allows can be taken over")
	}
	to, from := strings.TrimSpace(m[1]), strings.TrimSpace(m[4])
	if strings.Contains(from, "(log") || strings.Contains(to, "(log") {
		return nil, errors.New("it logs matching traffic")
	}
	if strings.Contains(from, " on ") || strings.Contains(to, " on ") {
		return nil, errors.New("it matches a network interface")
	}
	port, app, _, destination, v6 := parseUFWTo(to)
	from, fromV6 := strings.CutSuffix(from, " (v6)")
	ports, protocols, err := ufwImportPorts(port)
	if err != nil && app != "" {
		return nil, fmt.Errorf("ufw could not resolve the ports for %s", app)
	}
	if err != nil {
		return nil, err
	}
	if destination != "" {
		var err error
		destination, err = ufwImportSource(destination, v6 || fromV6)
		if err != nil {
			return nil, err
		}
		v6 = strings.Contains(destination, ":")
	}
	// A resolved app profile displays its numeric ports in the To column.
	// An unresolved name is refused by ufwImportPorts below.
	source, err := ufwImportSource(from, v6 || fromV6)
	if err != nil {
		return nil, err
	}
	var rules []*resourcev1.FirewallRule
	for _, n := range ports {
		for _, p := range protocols {
			rules = append(rules, &resourcev1.FirewallRule{
				Action: resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW,
				Port:   n, Protocol: p, Sources: []string{source}, Comment: comment, Destination: destination,
			})
		}
	}
	return rules, nil
}

func ufwImportSource(from string, v6 bool) (string, error) {
	if from == "Anywhere" {
		if v6 {
			return "::/0", nil
		}
		return "0.0.0.0/0", nil
	}
	p, err := netip.ParsePrefix(from)
	if err != nil {
		a, err := netip.ParseAddr(from)
		if err != nil || a.Zone() != "" {
			return "", errors.New("its source is an app profile, a port, or an unknown address")
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if v6 && !p.Addr().Is6() || p.Addr().Is4In6() {
		return "", errors.New("its source address does not match the rule's IP family")
	}
	return p.Masked().String(), nil
}

func ufwImportPorts(spec string) ([]uint32, []resourcev1.Protocol, error) {
	ports, raw, _ := strings.Cut(spec, "/")
	tcp, udp := resourcev1.Protocol_PROTOCOL_TCP, resourcev1.Protocol_PROTOCOL_UDP
	var protocols []resourcev1.Protocol
	switch raw {
	case "tcp":
		protocols = []resourcev1.Protocol{tcp}
	case "udp":
		protocols = []resourcev1.Protocol{udp}
	case "":
		protocols = []resourcev1.Protocol{tcp, udp}
	default:
		return nil, nil, fmt.Errorf("it matches the unsupported protocol %q", raw)
	}
	if ports == "Anywhere" {
		if raw == "" {
			protocols = []resourcev1.Protocol{resourcev1.Protocol_PROTOCOL_UNSPECIFIED}
		}
		return []uint32{0}, protocols, nil
	}
	var parsed []uint32
	for port := range strings.SplitSeq(ports, ",") {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, nil, fmt.Errorf("the port %q is not a supported port number", port)
		}
		parsed = append(parsed, uint32(n))
	}
	return parsed, protocols, nil
}

// Keep each pair as one rule, using explicit all-address ranges when only
// one family is covered. Empty Sources means both families.
func addUFWImportRule(candidate *ufwImport, rule *resourcev1.FirewallRule) {
	for _, existing := range candidate.rules {
		if existing.GetPort() != rule.GetPort() || existing.GetProtocol() != rule.GetProtocol() ||
			existing.GetComment() != rule.GetComment() || existing.GetDestination() != rule.GetDestination() {
			continue
		}
		if len(existing.Sources) == 0 || slices.Contains(existing.Sources, rule.Sources[0]) {
			return
		}
		existing.Sources = append(existing.Sources, rule.Sources[0])
		if existing.GetPort() != 0 && slices.Contains(existing.Sources, "0.0.0.0/0") && slices.Contains(existing.Sources, "::/0") {
			existing.Sources = nil
		}
		return
	}
	candidate.rules = append(candidate.rules, rule)
}
