// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/resource/firewall"
)

// SetUpUFW attaches the local reader and switch before access recovery runs.
func SetUpUFW(manager *access.Manager, tools *hosttool.Runner) {
	manager.UFW = &ufwHost{reader: newFirewallReader(Config{Tools: tools}), pins: manager.Pins, proxied: manager.Proxied, files: os.DirFS("/")}
}

type ufwHost struct {
	reader  *firewallReader
	pins    func(context.Context) (access.Pins, error)
	proxied func() []uint16
	files   fs.FS
}

var errUFWDocker = &access.UFWRefusal{
	Reason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_DOCKER,
	Err:    errors.New("the Docker engine manages firewall chains on this server"),
}

func (h *ufwHost) Inspect(ctx context.Context) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error) {
	return h.inspect(ctx, true)
}

func (h *ufwHost) inspect(ctx context.Context, checkSSH bool) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error) {
	kernel, err := h.checkOtherTables(ctx, !checkSSH)
	if err != nil {
		return nil, nil, err
	}
	if checkSSH && !h.ufwBootSupported() {
		return nil, nil, &access.UFWRefusal{
			Reason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_BOOT,
			Err:    errors.New("ufw takeover needs systemd to load the firewall before networking"),
		}
	}
	if checkSSH {
		if _, err := fs.Stat(h.files, "sys/class/net/docker0"); !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, errUFWDocker
		}
	}
	status, err := h.reader.output(ctx, "ufw", "status", "verbose")
	if err != nil {
		return nil, nil, fmt.Errorf("ufw status is unavailable: %w", err)
	}
	parsed, err := parseUFWImport(status)
	if err != nil {
		return nil, nil, err
	}
	conf, err := fs.ReadFile(h.files, "etc/ufw/ufw.conf")
	if err != nil || ufwSetting(conf, "ENABLED") != "yes" {
		return nil, nil, errors.New("ufw is active but disabled at startup")
	}
	files, ipv6, err := h.config(true)
	if err != nil {
		return nil, nil, err
	}
	base := &nftables.UFW{Files: files}
	live := map[ufwPacket]bool{}
	for i, program := range []string{"iptables-save", "ip6tables-save"} {
		raw, err := h.reader.output(ctx, program, "-t", "filter")
		if err != nil {
			return nil, nil, fmt.Errorf("%s could not read the live filter: %w", program, err)
		}
		family := 4
		if i == 1 {
			family = 6
		}
		tag := "ip"
		if family == 6 {
			tag = "ip6"
		}
		if !maps.Equal(kernel[tag], ufwChainCounts(string(raw))) {
			return nil, nil, fmt.Errorf("IPv%d kernel filter differs from the iptables view", family)
		}
		filter := string(raw)
		if !checkSSH {
			filter, err = ufwWithoutDocker(filter, family)
			if err != nil {
				return nil, nil, err
			}
		}
		saved, err := readUFWFilter(filter, family, ipv6, parsed.reject, live)
		if err != nil {
			return nil, nil, err
		}
		chains, err := h.translate(ctx, saved, family)
		if err != nil {
			return nil, nil, err
		}
		if err := h.proveStock(ctx, saved, chains, family, ipv6, parsed.reject); err != nil {
			return nil, nil, err
		}
		base.Chains = append(base.Chains, chains...)
	}
	if !maps.Equal(live, parsed.packets) {
		return nil, nil, errors.New("ufw's live input rules differ from its status listing")
	}
	if err := h.checkRuleFiles(ipv6, live); err != nil {
		return nil, nil, err
	}
	rules := make([]*dockwellv1.DockwellFirewallRule, 0, len(parsed.rules))
	for i, r := range parsed.rules {
		if err := (&firewall.Driver{}).Validate(r); err != nil {
			return nil, nil, fmt.Errorf("ufw rule %d cannot be kept: %w", i+1, err)
		}
		name := fmt.Sprintf("ufw-%03d", i+1)
		rules = append(rules, &dockwellv1.DockwellFirewallRule{Name: name, Rule: r})
		base.Imported = append(base.Imported, name)
	}
	if checkSSH {
		pins, sockets, err := h.ufwSSHListeners(ctx)
		if err == nil {
			err = parsed.checkSSHPorts(pins.SSHPorts)
		}
		if err == nil {
			if gap := ufwCoversSSH(live, pins, sockets); gap != nil {
				err = fmt.Errorf("ufw has no allow for %s", gap.connection())
			}
		}
		if err != nil {
			return nil, nil, &access.UFWRefusal{Reason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_SSH, Err: err}
		}
	}
	snapshot, err := json.Marshal(struct {
		Base  *nftables.UFW
		Rules []*dockwellv1.DockwellFirewallRule
	}{base, rules})
	if err != nil {
		return nil, nil, err
	}
	base.Evidence = fmt.Sprintf("%x", sha256.Sum256(snapshot))
	table := nftables.Table{UFW: base}
	for _, rule := range rules {
		r := rule.GetRule()
		protocol := ""
		switch r.GetProtocol() {
		case resourcev1.Protocol_PROTOCOL_TCP:
			protocol = "tcp"
		case resourcev1.Protocol_PROTOCOL_UDP:
			protocol = "udp"
		default:
		}
		item := nftables.Rule{Name: "rule " + rule.GetName(), Protocol: protocol}
		item.Destination, _ = netip.ParsePrefix(r.GetDestination())
		if r.GetPort() != 0 {
			item.Ports = []uint16{uint16(r.GetPort())} //nolint:gosec // checked by Validate
		}
		for _, source := range r.GetSources() {
			item.Sources = append(item.Sources, netip.MustParsePrefix(source))
		}
		table.Allows = append(table.Allows, item)
	}
	script, err := table.Script()
	if err != nil {
		return nil, nil, err
	}
	result, err := h.reader.tools.Run(ctx, firewallTools["nft"], firewallWait, []byte(script), "-c", "-f", "-")
	if err == nil && result.Code != 0 {
		err = hosttool.Fail("nft", result)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("nftables cannot hold the replacement: %w", err)
	}
	return base, rules, nil
}

// Compare the live pipeline with the one ufw builds from its stock templates
// and saved logging settings. Compile both with the same translator because
// iptables-save inserts implicit match options and can reorder predicates.
func (h *ufwHost) proveStock(ctx context.Context, saved string, live []nftables.UFWChain, family int, ipv6, reject bool) error {
	prefix, suffix := "ufw", ""
	if family == 6 {
		prefix, suffix = "ufw6", "6"
	}
	var expected strings.Builder
	expected.WriteString("*filter\n")
	for line := range strings.SplitSeq(saved, "\n") {
		if strings.HasPrefix(line, ":") {
			expected.WriteString(line + "\n")
		}
	}
	if family == 6 && !ipv6 {
		expected.WriteString("-A INPUT -i lo -j ACCEPT\n-A OUTPUT -o lo -j ACCEPT\n")
	} else {
		var appended, inserted []string
		for _, file := range []string{"before", "after", "user"} {
			path := "etc/ufw/" + file + suffix + ".rules"
			raw, err := fs.ReadFile(h.files, path)
			if err != nil {
				return err
			}
			add, insert, err := savedUFWBaseline(raw, prefix, file == "user")
			if err != nil {
				return fmt.Errorf("/%s: %w", path, err)
			}
			appended = append(appended, add...)
			inserted = append(inserted, insert...)
		}
		// ufw uses -I to put some logging rules at the top of an
		// otherwise appended chain. iptables-save prints the final order.
		slices.Reverse(inserted)
		for _, line := range inserted {
			expected.WriteString(line + "\n")
		}
		for _, dir := range []string{"input", "output", "forward"} {
			for _, phase := range []string{"before-logging", "before", "after", "after-logging", "reject", "track"} {
				fmt.Fprintf(&expected, "-A %s -j %s-%s-%s\n", strings.ToUpper(dir), prefix, phase, dir)
			}
		}
		incoming := "DROP"
		if reject {
			incoming = "REJECT"
			rejectWith := "icmp-port-unreachable"
			if family == 6 {
				rejectWith = "icmp6-port-unreachable"
			}
			fmt.Fprintf(&expected, "-A %s-reject-input -j REJECT --reject-with %s\n", prefix, rejectWith)
		}
		for _, option := range []struct{ chain, action string }{{"input", incoming}, {"forward", "DROP"}, {"output", "ACCEPT"}} {
			fmt.Fprintf(&expected, "-A %s-skip-to-policy-%s -j %s", prefix, option.chain, option.action)
			if option.action == "REJECT" {
				if family == 6 {
					expected.WriteString(" --reject-with icmp6-port-unreachable")
				} else {
					expected.WriteString(" --reject-with icmp-port-unreachable")
				}
			}
			expected.WriteByte('\n')
		}
		for _, protocol := range []string{"tcp", "udp"} {
			fmt.Fprintf(&expected, "-A %s-track-output -p %s -m conntrack --ctstate NEW -j ACCEPT\n", prefix, protocol)
		}
		for _, line := range appended {
			expected.WriteString(line + "\n")
		}
		for _, dir := range []string{"input", "output", "forward"} {
			fmt.Fprintf(&expected, "-A %s-before-%s -j %s-user-%s\n", prefix, dir, prefix, dir)
		}
	}
	expected.WriteString("COMMIT\n")
	stock, err := h.translate(ctx, expected.String(), family)
	if err != nil {
		return err
	}
	if len(stock) != len(live) {
		return fmt.Errorf("IPv%d has a different set of ufw filter chains", family)
	}
	for i, chain := range stock {
		if chain.Name != live[i].Name || chain.Policy != live[i].Policy || !slices.Equal(chain.Lines, live[i].Lines) {
			return fmt.Errorf("IPv%d live chain %s differs from ufw's saved rules", family, strings.TrimPrefix(live[i].Name, fmt.Sprintf("v%d_", family)))
		}
	}
	return nil
}

func savedUFWBaseline(data []byte, prefix string, user bool) (appended, inserted []string, err error) {
	for line := range strings.SplitSeq(ufwRuleText(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != "-A" && f[0] != "-I" {
			continue
		}
		if user {
			if f[0] == "-A" && f[1] == prefix+"-user-input" {
				// The live and saved selectors are compared separately.
				continue
			}
			targetAt := slices.Index(f, "-j") + 1
			if targetAt <= 1 || targetAt >= len(f) || !stockUFWUserRule(f[1], f[targetAt], prefix) {
				return nil, nil, fmt.Errorf("ufw has a custom saved rule: %s", line)
			}
		}
		if f[0] == "-I" {
			inserted = append(inserted, "-A"+line[2:])
		} else {
			appended = append(appended, line)
		}
	}
	return appended, inserted, nil
}

func stockUFWUserRule(chain, target, prefix string) bool {
	name, ok := strings.CutPrefix(chain, prefix+"-")
	if !ok {
		return false
	}
	switch name {
	case "user-limit":
		return target == "LOG" || target == "REJECT"
	case "user-limit-accept":
		return target == "ACCEPT"
	case "logging-allow", "logging-deny":
		return target == "LOG" || target == "RETURN"
	}
	for _, dir := range []string{"input", "output", "forward"} {
		if name == "before-logging-"+dir || name == "after-logging-"+dir || name == "user-logging-"+dir {
			return target == "LOG" || target == "RETURN"
		}
	}
	return false
}

func (h *ufwHost) ufwSSHListeners(ctx context.Context) (access.Pins, []*dockwellv1.HostListener, error) {
	unreadable := errors.New("the agent could not identify a live SSH listener")
	if h.pins == nil {
		return access.Pins{}, nil, unreadable
	}
	pins, err := h.pins(ctx)
	if err != nil {
		return access.Pins{}, nil, err
	}
	if pins.SSHByConfig || len(pins.SSHPorts) == 0 {
		return access.Pins{}, nil, unreadable
	}
	proc, err := fs.Sub(h.files, "proc")
	if err != nil {
		return access.Pins{}, nil, err
	}
	return pins, listeners(proc), nil
}

type ufwSSHGap struct {
	port  uint16
	peer  netip.Addr
	local netip.Addr
}

func (g ufwSSHGap) connection() string {
	if g.peer.IsValid() {
		return fmt.Sprintf("SSH from %s on port %d", g.peer, g.port)
	}
	return fmt.Sprintf("SSH on port %d", g.port)
}

// ufwCoversSSH checks each signed-in client against its actual destination,
// then checks for a known way in on every live SSH port.
func ufwCoversSSH(rules map[ufwPacket]bool, pins access.Pins, sockets []*dockwellv1.HostListener) *ufwSSHGap {
	covered := map[uint16]bool{}
	for _, session := range pins.SSHConnections {
		gap := ufwSSHGap{port: session.Local.Port(), peer: session.Peer, local: session.Local.Addr()}
		if !gap.coveredBy(rules) {
			return &gap
		}
		covered[gap.port] = true
	}
	for _, port := range pins.SSHPorts {
		if !covered[port] && !ufwSSHPortCovered(rules, port, pins.SSHFrom, sockets) {
			return &ufwSSHGap{port: port}
		}
	}
	return nil
}

func (g ufwSSHGap) coveredBy(rules map[ufwPacket]bool) bool {
	for rule := range rules {
		if g.matches(rule) {
			return true
		}
	}
	return false
}

func (g ufwSSHGap) matches(rule ufwPacket) bool {
	return rule.allowsSSHPort(g.port) &&
		rule.source.Addr().Is4() == g.local.Is4() && ufwDestinationCovers(rule.to, g.local, g.local.Is4()) &&
		(rule.source.Contains(g.peer) || !g.peer.IsValid() && rule.source.Bits() == 0)
}

func ufwSSHPortCovered(rules map[ufwPacket]bool, port uint16, peers []netip.Prefix, sockets []*dockwellv1.HostListener) bool {
	for _, socket := range sockets {
		if socket.GetPort() != uint32(port) || socket.GetProtocol() != "tcp" {
			continue
		}
		local, err := netip.ParseAddr(socket.GetAddress())
		if err != nil {
			continue
		}
		gap := ufwSSHGap{port: port, local: local}
		for rule := range rules {
			if gap.matches(rule) || slices.ContainsFunc(peers, func(peer netip.Prefix) bool {
				return (ufwSSHGap{port: port, local: local, peer: peer.Addr()}).matches(rule)
			}) {
				return true
			}
		}
	}
	return false
}

func ufwDestinationCovers(destination netip.Prefix, address netip.Addr, ipv4 bool) bool {
	if !destination.IsValid() {
		return true
	}
	if destination.Addr().Is4() != ipv4 {
		return false
	}
	if !address.IsUnspecified() {
		return destination.Contains(address)
	}
	addrs, err := net.InterfaceAddrs()
	return err == nil && slices.ContainsFunc(addrs, func(a net.Addr) bool {
		p, err := netip.ParsePrefix(a.String())
		return err == nil && !p.Addr().IsLoopback() && p.Addr().Is4() == ipv4 && destination.Contains(p.Addr())
	})
}

func (h *ufwHost) SetUFW(ctx context.Context, base *nftables.UFW, enable bool) error {
	if !enable && h.ufwStopped(ctx) {
		return nil
	}
	if enable {
		if _, err := h.checkUFWRestore(ctx, base); err != nil {
			return err
		}
		checked, _, err := h.inspect(ctx, false)
		if err == nil && checked.Evidence == base.Evidence {
			return nil
		}
		if _, err := h.reader.output(ctx, "ufw", "--force", "enable"); err != nil {
			return fmt.Errorf("could not enable ufw: %w", err)
		}
		checked, _, err = h.inspect(ctx, false)
		if err == nil && checked.Evidence == base.Evidence {
			return nil
		}
		// Starting can leave behind pieces of a failed stop. Reload from
		// the unchanged files while the replacement still guards traffic.
		if _, err := h.reader.output(ctx, "ufw", "--force", "reload"); err != nil {
			return fmt.Errorf("could not reload ufw: %w", err)
		}
		checked, _, err = h.inspect(ctx, false)
		if err != nil {
			return fmt.Errorf("could not verify the restored ufw policy: %w", err)
		}
		if checked.Evidence != base.Evidence {
			return errors.New("ufw came back with a different policy")
		}
		return nil
	}
	files, _, err := h.config(false)
	if err != nil {
		return err
	}
	if files != base.Files {
		return errors.New("ufw's saved files changed during takeover, so Dockwell cannot disable ufw. Review its current rules in a new takeover plan")
	}
	if _, err := h.reader.output(ctx, "ufw", "disable"); err != nil {
		return fmt.Errorf("could not disable ufw: %w", err)
	}
	if !h.ufwStopped(ctx) {
		return errors.New("ufw did not stop or disable itself at startup")
	}
	return nil
}

func (h *ufwHost) CheckUFWRestore(ctx context.Context, base *nftables.UFW, kept map[string]*resourcev1.FirewallRule) error {
	ipv6, err := h.checkUFWRestore(ctx, base)
	if err != nil {
		return err
	}
	rules, err := h.readUFWRuleFiles(ipv6)
	if err != nil {
		return err
	}
	pins, sockets, err := h.ufwSSHListeners(ctx)
	if err != nil {
		return fmt.Errorf("live SSH access could not be verified, so Dockwell cannot restore ufw. Check that sshd is listening and sign in over SSH, then try again: %w", err)
	}
	if gap := ufwCoversSSH(rules, pins, sockets); gap != nil {
		return blockedUFWSSH(*gap, rules, kept, pins, sockets)
	}
	ports := slices.Clone(pins.Own)
	if h.proxied != nil {
		ports = append(ports, h.proxied()...)
	}
	return checkUFWControlRestore(base.Imported, rules, kept, ports, ipv6)
}

func blockedUFWSSH(gap ufwSSHGap, rules map[ufwPacket]bool, kept map[string]*resourcev1.FirewallRule, pins access.Pins, sockets []*dockwellv1.HostListener) error {
	fact := "the original ufw rules do not allow " + gap.connection()
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		rule := kept[name]
		if rule.GetAction() != resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW {
			continue
		}
		packets := ufwPackets([]*resourcev1.FirewallRule{rule})
		if gap.peer.IsValid() && gap.coveredBy(packets) || !gap.peer.IsValid() && ufwSSHPortCovered(packets, gap.port, pins.SSHFrom, sockets) {
			fact = fmt.Sprintf("rule %s currently allows %s", name, gap.connection())
			break
		}
	}
	var hasPort bool
	for rule := range rules {
		hasPort = hasPort || rule.allowsSSHPort(gap.port)
	}
	if !hasPort {
		return fmt.Errorf("%s. Restoring ufw would block new SSH connections on port %d. Move sshd back to a port ufw allows, then try again", fact, gap.port)
	}
	if gap.peer.IsValid() {
		return fmt.Errorf("%s. Restoring ufw would block new SSH connections from %s. Sign in over SSH from an address ufw allows and close the session from %s, then try again", fact, gap.peer, gap.peer)
	}
	return fmt.Errorf("no known SSH client can reach port %d under the original ufw rules, so Dockwell cannot verify access after restoring ufw. Sign in over SSH from an address and port ufw allows, then try again", gap.port)
}

func checkUFWControlRestore(imported []string, rules map[ufwPacket]bool, kept map[string]*resourcev1.FirewallRule, ports []uint16, ipv6 bool) error {
	if len(ports) == 0 {
		return nil
	}
	saved := make([]*resourcev1.FirewallRule, 0, len(rules))
	for packet := range rules {
		rule := &resourcev1.FirewallRule{Port: packet.port, Protocol: packet.protocol, Sources: []string{packet.source.String()}}
		if packet.to.IsValid() {
			rule.Destination = packet.to.String()
		}
		saved = append(saved, rule)
	}
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		rule := kept[name]
		if slices.Contains(imported, name) || rule.GetAction() != resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW ||
			rule.GetProtocol() == resourcev1.Protocol_PROTOCOL_UDP {
			continue
		}
		for _, port := range ports {
			if rule.GetPort() != 0 && rule.GetPort() != uint32(port) {
				continue
			}
			want := &resourcev1.FirewallRule{
				Port: uint32(port), Protocol: resourcev1.Protocol_PROTOCOL_TCP,
				Sources: rule.GetSources(), Destination: rule.GetDestination(),
			}
			if !ipv6 {
				if destination, _ := netip.ParsePrefix(want.GetDestination()); destination.Addr().Is6() {
					continue
				}
				if len(want.Sources) == 0 {
					want.Sources = []string{"0.0.0.0/0"}
				}
				want.Sources = slices.DeleteFunc(slices.Clone(want.Sources), func(source string) bool {
					return strings.Contains(source, ":")
				})
				if len(want.Sources) == 0 {
					continue
				}
			}
			if !firewall.CoversAllow(saved, want) {
				return fmt.Errorf("rule %s allows control plane traffic on TCP port %d that ufw would block. Restoring ufw would cut off that access. Move the control plane connection to a route ufw allows, then try again", name, port)
			}
		}
	}
	return nil
}

func (h *ufwHost) checkUFWRestore(ctx context.Context, base *nftables.UFW) (bool, error) {
	files, ipv6, err := h.config(false)
	if err != nil {
		return false, err
	}
	if files != base.Files {
		return false, errors.New("ufw's saved files changed since takeover, so ufw cannot be restored as it was. Put back the original ufw configuration and try again")
	}
	return ipv6, h.checkUFWRestorePaths(ctx, ipv6)
}

// Check that only a compatible Docker filter shares the base chains. ufw
// retains these entries when MANAGE_BUILTINS=no. Its disabled-IPv6 path is
// an exception, as it replaces the IPv6 filter wholesale.
func (h *ufwHost) checkUFWRestorePaths(ctx context.Context, ipv6 bool) error {
	kernel, err := h.checkOtherTables(ctx, true)
	if err != nil {
		return err
	}
	for _, family := range []string{"ip", "ip6"} {
		prefix, version, program := "ufw-", 4, "iptables-save"
		if family == "ip6" {
			prefix, version, program = "ufw6-", 6, "ip6tables-save"
		}
		for _, chain := range slices.Sorted(maps.Keys(kernel[family])) {
			switch {
			case strings.HasPrefix(chain, "DOCKER"):
				if family == "ip6" && !ipv6 {
					return errors.New("ufw's IPv6-off mode would erase the IPv6 chains Docker added, so Dockwell cannot restore ufw. Set ip6tables to false in /etc/docker/daemon.json, restart Docker, and clear any remaining Docker IPv6 chains before trying again")
				}
			case chain == "INPUT", chain == "OUTPUT", chain == "FORWARD", strings.HasPrefix(chain, prefix):
			default:
				return fmt.Errorf("the %s filter's %s chain was added after takeover", family, chain)
			}
		}
		if len(kernel[family]) == 0 {
			continue
		}
		raw, err := h.reader.output(ctx, program, "-t", "filter")
		if err != nil {
			return err
		}
		remaining, err := ufwWithoutDocker(string(raw), version)
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(remaining, "\n") {
			f := strings.Fields(line)
			if len(f) < 2 || f[0] != "-A" || strings.HasPrefix(f[1], prefix) ||
				line == "-A INPUT -i lo -j ACCEPT" || line == "-A OUTPUT -o lo -j ACCEPT" ||
				len(f) == 4 && f[2] == "-j" && strings.HasPrefix(f[3], prefix) {
				continue
			}
			return fmt.Errorf("IPv%d has a new rule in %s. Remove it from the shared filter before retrying undo", version, f[1])
		}
	}
	return nil
}

// Omit only Docker-owned chains and its unconditional FORWARD jumps when
// comparing the restored ufw filter with the pre-Docker evidence.
func ufwWithoutDocker(raw string, family int) (string, error) {
	var out strings.Builder
	for line := range strings.SplitSeq(raw, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) > 0 && strings.HasPrefix(f[0], ":DOCKER"):
			continue
		case len(f) > 1 && f[0] == "-A" && strings.HasPrefix(f[1], "DOCKER"):
			continue
		case len(f) == 4 && f[0] == "-A" && f[1] == "FORWARD" && f[2] == "-j" &&
			(f[3] == "DOCKER-FORWARD" || f[3] == "DOCKER-USER" || f[3] == "DOCKER-ISOLATION-STAGE-1"):
			continue
		case len(f) > 4 && f[0] == "-A" && f[1] == "FORWARD" && stockDockerForward(f[2:]):
			continue
		case len(f) > 1 && f[0] == "-A" && strings.Contains(line, " -j DOCKER"):
			return "", fmt.Errorf("IPv%d has a Docker jump outside the supported FORWARD layout. Update Docker to its current iptables backend, then retry undo", family)
		default:
			out.WriteString(line + "\n")
		}
	}
	return out.String(), nil
}

func stockDockerForward(f []string) bool {
	// Docker 26 writes these bridge matches directly in FORWARD. Newer
	// releases put them in DOCKER-FORWARD. Any other shared rule stays visible.
	isBridge := func(name string) bool {
		if name == "docker0" {
			return true
		}
		id, found := strings.CutPrefix(name, "br-")
		_, err := hex.DecodeString(id)
		return found && len(id) == 12 && err == nil
	}
	if len(f) >= 4 && f[0] == "-o" && isBridge(f[1]) {
		tail := strings.Join(f[2:], " ")
		return tail == "-j DOCKER" || tail == "-m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT"
	}
	if len(f) >= 6 && f[0] == "-i" && isBridge(f[1]) {
		tail := strings.Join(f[2:], " ")
		return tail == "-o "+f[1]+" -j ACCEPT" || tail == "! -o "+f[1]+" -j ACCEPT"
	}
	return false
}

func (h *ufwHost) ufwStopped(ctx context.Context) bool {
	raw, err := h.reader.output(ctx, "ufw", "status", "verbose")
	if err != nil || strings.TrimSpace(string(raw)) != "Status: inactive" {
		return false
	}
	data, err := fs.ReadFile(h.files, "etc/ufw/ufw.conf")
	return err == nil && ufwSetting(data, "ENABLED") == "no"
}

func ufwSetting(data []byte, key string) string {
	var value string
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && k == key {
			value = strings.Trim(strings.TrimSpace(v), "\"'")
		}
	}
	return strings.ToLower(value)
}

func (h *ufwHost) config(checkSysctls bool) (digest string, ipv6 bool, err error) {
	for _, name := range []string{"etc/ufw/before.init", "etc/ufw/after.init"} {
		info, err := fs.Stat(h.files, name)
		if err == nil && info.Mode()&0o111 != 0 {
			return "", false, fmt.Errorf("ufw runs a custom hook in /%s", name)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
	}
	defaults, err := fs.ReadFile(h.files, "etc/default/ufw")
	if err != nil {
		return "", false, err
	}
	if ufwSetting(defaults, "MANAGE_BUILTINS") != "no" {
		return "", false, errors.New("ufw manages the shared iptables chains")
	}
	if sysctl := ufwSetting(defaults, "IPT_SYSCTL"); sysctl != "" && sysctl != "/etc/ufw/sysctl.conf" {
		return "", false, fmt.Errorf("ufw uses a custom sysctl file at %s", sysctl)
	}
	switch ufwSetting(defaults, "IPV6") {
	case "yes":
		ipv6 = true
	case "no":
	default:
		return "", false, errors.New("ufw's IPv6 setting is unknown")
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "defaults %x\n", sha256.Sum256(defaults))
	for _, name := range []string{"ufw.conf", "sysctl.conf", "before.rules", "after.rules", "user.rules", "before6.rules", "after6.rules", "user6.rules"} {
		data, err := fs.ReadFile(h.files, "etc/ufw/"+name)
		if err != nil {
			return "", false, err
		}
		if strings.HasPrefix(name, "before") || strings.HasPrefix(name, "after") {
			stock, err := fs.ReadFile(h.files, "usr/share/ufw/iptables/"+name)
			if err != nil || ufwRuleText(stock) != ufwRuleText(data) {
				return "", false, fmt.Errorf("ufw's /etc/ufw/%s does not match the package rules", name)
			}
		}
		if name == "ufw.conf" {
			// The switch itself changes ENABLED. The other settings must still
			// be identical when the original filter is restored.
			var keep []string
			for line := range strings.SplitSeq(string(data), "\n") {
				if !strings.HasPrefix(strings.TrimSpace(line), "ENABLED=") {
					keep = append(keep, line)
				}
			}
			data = []byte(strings.Join(keep, "\n"))
		}
		if checkSysctls && name == "sysctl.conf" && ufwSetting(defaults, "IPT_SYSCTL") != "" {
			for line := range strings.SplitSeq(string(data), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
					continue
				}
				key, value, ok := strings.Cut(line, "=")
				key = strings.ReplaceAll(strings.TrimSpace(key), ".", "/")
				if !ok || !fs.ValidPath(key) {
					return "", false, fmt.Errorf("ufw uses an unsupported sysctl setting: %s", line)
				}
				got, err := fs.ReadFile(h.files, "proc/sys/"+key)
				if err != nil || strings.Join(strings.Fields(string(got)), " ") != strings.Join(strings.Fields(value), " ") {
					return "", false, fmt.Errorf("the live sysctl setting %s differs from ufw's settings", key)
				}
			}
		}
		fmt.Fprintf(hash, "%s %x\n", name, sha256.Sum256(data))
	}
	return hex.EncodeToString(hash.Sum(nil)), ipv6, nil
}

func ufwRuleText(data []byte) string {
	var lines []string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func (h *ufwHost) checkOtherTables(ctx context.Context, allowDocker bool) (map[string]map[string]int, error) {
	raw, err := h.reader.output(ctx, "nft", "-j", "-t", "list", "ruleset")
	if err != nil {
		return nil, fmt.Errorf("the agent could not read the kernel firewall tables: %w", err)
	}
	var listing struct {
		Entries []struct {
			Table *struct{ Family, Name string }
			Chain *struct{ Family, Table, Name string }
			Rule  *struct{ Family, Table, Chain string }
		} `json:"nftables"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		return nil, fmt.Errorf("the kernel firewall tables could not be decoded: %w", err)
	}
	counts := map[string]map[string]int{"ip": {}, "ip6": {}}
	docker := slices.ContainsFunc(listing.Entries, func(entry struct {
		Table *struct{ Family, Name string }
		Chain *struct{ Family, Table, Name string }
		Rule  *struct{ Family, Table, Chain string }
	},
	) bool {
		return entry.Chain != nil && strings.HasPrefix(entry.Chain.Name, "DOCKER") ||
			entry.Table != nil && entry.Table.Name == "docker-bridges"
	})
	if docker && !allowDocker {
		return nil, errUFWDocker
	}
	for _, entry := range listing.Entries {
		if t := entry.Table; t != nil {
			switch {
			case counts[t.Family] != nil && t.Name == "filter":
			case allowDocker && docker && counts[t.Family] != nil && (t.Name == "nat" || t.Name == "raw"):
				// ufw restores only the filter table. Docker 28+ also uses raw
				// to protect published ports against direct access.
			case allowDocker && counts[t.Family] != nil && t.Name == "docker-bridges":
			case t.Family == nftables.Family && t.Name == nftables.Name:
			default:
				return nil, fmt.Errorf("the %s %s nftables table also filters or routes traffic", t.Family, t.Name)
			}
		}
		if c := entry.Chain; c != nil && c.Table == "filter" && counts[c.Family] != nil {
			counts[c.Family][c.Name] += 0
		}
		if r := entry.Rule; r != nil && r.Table == "filter" && counts[r.Family] != nil {
			counts[r.Family][r.Chain]++
		}
	}
	// A legacy filter can coexist with nft. If it holds ufw, a second filter
	// with the same base chain names is ambiguous and cannot be detached.
	for _, program := range []string{"iptables-legacy-save", "ip6tables-legacy-save"} {
		if !h.reader.installed(program) {
			return nil, fmt.Errorf("the agent could not check %s for a second filter", program)
		}
		data, err := h.reader.output(ctx, program)
		if err != nil || ufwRuleText(data) != "" {
			return nil, fmt.Errorf("%s has a separate firewall or could not be read", program)
		}
	}
	return counts, nil
}

func ufwChainCounts(raw string) map[string]int {
	counts := map[string]int{}
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "-A" {
			counts[fields[1]]++
		} else if len(fields) > 0 && strings.HasPrefix(fields[0], ":") {
			counts[fields[0][1:]] += 0
		}
	}
	return counts
}

type ufwPacket struct {
	source   netip.Prefix
	to       netip.Prefix
	port     uint32
	protocol resourcev1.Protocol
}

func (r ufwPacket) allowsSSHPort(port uint16) bool {
	return r.protocol != resourcev1.Protocol_PROTOCOL_UDP && (r.port == 0 || r.port == uint32(port))
}

func ufwPackets(rules []*resourcev1.FirewallRule) map[ufwPacket]bool {
	packets := make(map[ufwPacket]bool)
	for _, r := range rules {
		sources := r.GetSources()
		if len(sources) == 0 {
			sources = []string{"0.0.0.0/0", "::/0"}
		}
		for _, source := range sources {
			to, _ := netip.ParsePrefix(r.GetDestination())
			packets[ufwPacket{netip.MustParsePrefix(source), to, r.GetPort(), r.GetProtocol()}] = true
		}
	}
	return packets
}

func (h *ufwHost) checkRuleFiles(ipv6 bool, live map[ufwPacket]bool) error {
	disk, err := h.readUFWRuleFiles(ipv6)
	if err != nil {
		return err
	}
	if !maps.Equal(disk, live) {
		return errors.New("the saved ufw rules differ from its live input rules")
	}
	return nil
}

func (h *ufwHost) readUFWRuleFiles(ipv6 bool) (map[ufwPacket]bool, error) {
	disk := map[ufwPacket]bool{}
	for _, family := range []int{4, 6} {
		name, user := "etc/ufw/user.rules", "ufw-user"
		if family == 6 {
			if !ipv6 {
				break
			}
			name, user = "etc/ufw/user6.rules", "ufw6-user"
		}
		raw, err := fs.ReadFile(h.files, name)
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			switch {
			case strings.HasPrefix(line, "-A "+user+"-input "):
				if err := readUFWPacket(strings.Fields(line)[2:], family, disk); err != nil {
					return nil, fmt.Errorf("/%s contains %s: %w", name, line, err)
				}
			case strings.HasPrefix(line, "-A "+user+"-output "), strings.HasPrefix(line, "-A "+user+"-forward "):
				return nil, fmt.Errorf("/%s contains %s", name, line)
			}
		}
	}
	return disk, nil
}

func readUFWPacket(fields []string, family int, packets map[ufwPacket]bool) error {
	source := netip.MustParsePrefix("0.0.0.0/0")
	if family == 6 {
		source = netip.MustParsePrefix("::/0")
	}
	ports, protocol, accept := "Anywhere", "", false
	var destination netip.Prefix
	for i := 0; i+1 < len(fields); i += 2 {
		key, value := fields[i], fields[i+1]
		switch key {
		case "-s", "-d":
			canonical, err := ufwImportSource(value, family == 6)
			if err != nil {
				return err
			}
			p := netip.MustParsePrefix(canonical)
			if key == "-s" {
				source = p
			} else if p.Bits() > 0 {
				destination = p
			}
		case "-p":
			protocol = value
		case "--dport", "--dports":
			ports = value
		case "-m":
			if value != "tcp" && value != "udp" && value != "multiport" && value != "comment" {
				return fmt.Errorf("it uses the %s matcher", value)
			}
		case "--comment":
			comment := strings.Trim(value, "\"'")
			// Debian's iptables-nft-save escapes the quotes ufw wrote into
			// its app profile comment, then quotes the whole argument.
			if inner, ok := strings.CutPrefix(value, `"\'`); ok {
				if inner, ok := strings.CutSuffix(inner, `\'"`); ok {
					comment = inner
				}
			}
			if !strings.HasPrefix(comment, "dapp_") {
				return errors.New("it has unknown application profile metadata")
			}
		case "-j":
			accept = value == "ACCEPT"
		default:
			return fmt.Errorf("it uses %s", key)
		}
	}
	if !accept || len(fields)%2 != 0 || source.Addr().Is4() != (family == 4) {
		return errors.New("it is not a plain inbound allow")
	}
	if protocol != "" {
		ports += "/" + protocol
	}
	numbers, protocols, err := ufwImportPorts(ports)
	if err != nil {
		return err
	}
	for _, n := range numbers {
		for _, p := range protocols {
			packets[ufwPacket{source.Masked(), destination, n, p}] = true
		}
	}
	return nil
}

func readUFWFilter(raw string, family int, ipv6, reject bool, packets map[ufwPacket]bool) (string, error) {
	prefix := "ufw"
	if family == 6 {
		prefix = "ufw6"
	}
	disabled := family == 6 && !ipv6
	policies := map[string]string{"INPUT": "DROP", "FORWARD": "DROP", "OUTPUT": "ACCEPT"}
	if disabled {
		policies["OUTPUT"] = "DROP"
	}
	var declarations, rules []string
	seen := map[string]bool{}
	for line := range strings.SplitSeq(ufwRuleText([]byte(raw)), "\n") {
		f := strings.Fields(line)
		switch {
		case line == "*filter", line == "COMMIT":
		case len(f) == 3 && strings.HasPrefix(f[0], ":"):
			name := f[0][1:]
			policy, base := policies[name]
			if base && f[1] == policy || !base && !disabled && strings.HasPrefix(name, prefix+"-") && f[1] == "-" {
				seen[name] = true
				declarations = append(declarations, f[0]+" "+f[1]+" [0:0]")
				continue
			}
			return "", fmt.Errorf("IPv%d filter chain %s has an unsupported policy or owner", family, name)
		case len(f) >= 4 && f[0] == "-A" && f[1] == prefix+"-user-input":
			if err := readUFWPacket(f[2:], family, packets); err != nil {
				return "", fmt.Errorf("IPv%d input rule %s: %w", family, line, err)
			}
		case len(f) >= 4 && f[0] == "-A" && !disabled && strings.HasPrefix(f[1], prefix+"-"):
			if f[1] == prefix+"-user-output" || f[1] == prefix+"-user-forward" {
				return "", fmt.Errorf("IPv%d has an outgoing or routed rule: %s", family, line)
			}
			rules = append(rules, line)
		case len(f) == 4 && f[0] == "-A" && !disabled && policies[f[1]] != "" &&
			f[2] == "-j" && strings.HasPrefix(f[3], prefix+"-") && strings.HasSuffix(f[3], "-"+strings.ToLower(f[1])):
			rules = append(rules, line)
		case disabled && (line == "-A INPUT -i lo -j ACCEPT" || line == "-A OUTPUT -o lo -j ACCEPT"):
			rules = append(rules, line)
		default:
			return "", fmt.Errorf("IPv%d has an unsupported live filter rule: %s", family, line)
		}
	}
	rejectRule := "-A " + prefix + "-reject-input -j REJECT"
	rejectWith := "icmp-port-unreachable"
	if family == 6 {
		rejectWith = "icmp6-port-unreachable"
	}
	hasReject := slices.Contains(rules, rejectRule) || slices.Contains(rules, rejectRule+" --reject-with "+rejectWith)
	if !seen["INPUT"] || !seen["OUTPUT"] || !seen["FORWARD"] ||
		!disabled && (!seen[prefix+"-user-input"] || reject != hasReject) {
		return "", fmt.Errorf("IPv%d live defaults do not match ufw", family)
	}
	slices.Sort(declarations)
	return "*filter\n" + strings.Join(declarations, "\n") + "\n" + strings.Join(rules, "\n") + "\nCOMMIT\n", nil
}

func (h *ufwHost) translate(ctx context.Context, saved string, family int) ([]nftables.UFWChain, error) {
	program, tag := "iptables-restore-translate", "ip"
	if family == 6 {
		program, tag = "ip6tables-restore-translate", "ip6"
	}
	res, err := h.reader.tools.Run(ctx, hosttool.Tool{Name: program, Paths: []string{"/usr/sbin/" + program}}, firewallWait, []byte(saved), "-f", "/dev/stdin")
	if err == nil && res.Code != 0 {
		err = hosttool.Fail(program, res)
	}
	if err != nil {
		return nil, fmt.Errorf("the IPv%d filter cannot be translated: %w", family, err)
	}
	return translateUFWOutput(string(res.Out), tag, family)
}

func translateUFWOutput(out, tag string, family int) ([]nftables.UFWChain, error) {
	var chains []nftables.UFWChain
	byName := map[string]int{}
	prefix := "v" + strconv.Itoa(family) + "_"
	for line := range strings.SplitSeq(out, "\n") {
		switch {
		case line == "", strings.HasPrefix(line, "# Translated by "), strings.HasPrefix(line, "# Completed on "),
			line == "add table "+tag+" filter":
			continue
		}
		name, expression, chain, err := translatedUFWLine(line, tag)
		if err != nil {
			return nil, err
		}
		if chain {
			entry := nftables.UFWChain{Name: prefix + name, User: name == "ufw-user-input" || name == "ufw6-user-input"}
			switch name {
			case "INPUT", "OUTPUT", "FORWARD":
				entry.Hook, entry.Family, entry.Policy = strings.ToLower(name), "ipv"+strconv.Itoa(family), "ACCEPT"
				if strings.Contains(expression, "policy drop;") {
					entry.Policy = "DROP"
				}
			}
			byName[name] = len(chains)
			chains = append(chains, entry)
			continue
		}
		i, ok := byName[name]
		if !ok || expression == "" || strings.ContainsAny(expression, ";\r") {
			return nil, fmt.Errorf("ufw chain %s holds an unsupported translation", name)
		}
		if left, target, ok := strings.Cut(expression, " jump "); ok {
			if _, ok := byName[target]; !ok {
				return nil, fmt.Errorf("ufw chain %s jumps to %s", name, target)
			}
			expression = left + " jump " + prefix + target
		}
		chains[i].Lines = append(chains[i].Lines, expression)
	}
	return chains, nil
}

func translatedUFWLine(line, tag string) (name, expression string, chain bool, err error) {
	for _, kind := range []string{"chain", "rule"} {
		if s, found := strings.CutPrefix(line, "add "+kind+" "+tag+" filter "); found {
			name, expression, _ := strings.Cut(s, " ")
			return name, expression, kind == "chain", nil
		}
	}
	// iptables-translate cannot name all the ICMPv6 types in stock ufw.
	// nft can match their numeric types. Only stock accept rows are handled.
	f := strings.Fields(line)
	if tag == "ip6" && len(f) >= 11 && strings.Join(f[:4], " ") == "# -t filter -A" &&
		(f[4] == "ufw6-before-input" || f[4] == "ufw6-before-output") {
		var icmpType, source, hop string
		for i := 5; i+1 < len(f); i += 2 {
			switch f[i] {
			case "-p":
				if f[i+1] != "ipv6-icmp" && f[i+1] != "icmpv6" {
					return "", "", false, fmt.Errorf("ufw could not translate %s", line)
				}
			case "-m":
				if f[i+1] != "icmp6" && f[i+1] != "hl" {
					return "", "", false, fmt.Errorf("ufw could not translate %s", line)
				}
			case "--icmpv6-type":
				icmpType = f[i+1]
			case "-s":
				if f[i+1] != "fe80::/10" {
					return "", "", false, fmt.Errorf("ufw could not translate %s", line)
				}
				source = "ip6 saddr fe80::/10 "
			case "--hl-eq":
				if f[i+1] != "1" && f[i+1] != "255" {
					return "", "", false, fmt.Errorf("ufw could not translate %s", line)
				}
				hop = " ip6 hoplimit " + f[i+1]
			case "-j":
				if f[i+1] == "ACCEPT" && i+2 == len(f) {
					n, e := strconv.ParseUint(icmpType, 10, 8)
					if e == nil && n >= 141 && n <= 153 {
						return f[4], source + "icmpv6 type " + icmpType + hop + " counter accept", false, nil
					}
				}
			default:
				return "", "", false, fmt.Errorf("ufw could not translate %s", line)
			}
		}
	}
	return "", "", false, fmt.Errorf("ufw could not translate %s", line)
}
