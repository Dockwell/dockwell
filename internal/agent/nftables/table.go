// SPDX-License-Identifier: AGPL-3.0-only

// Package nftables writes and reads Dockwell's own nftables table, inet
// dockwell, as ADR 0052 lays it out: what keeps the server reachable first,
// then what's pinned, every allow, every deny, and the policy, each in the
// input chain and, for ports Docker publishes, the forward chain. The whole
// table is replaced in one nft transaction, so the server is never between
// two rulesets.
package nftables

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/dockwell/dockwell/internal/lazyre"
	"github.com/dockwell/dockwell/internal/mesh"
)

// The table Dockwell writes, and nothing else.
const (
	Family = "inet"
	Name   = "dockwell"
)

// FleetRouteMark selects a receiver's fleet routing table for managed dials.
const FleetRouteMark = 0x0080

// FleetConnProxy and FleetConnReplica reserve two conntrack bits. These
// assignments are disjoint from the host networking allocations in ADR 0129.
const (
	FleetConnProxy   = 0x0020
	FleetConnReplica = 0x0040
)

// MeshIngressMark is set by Dockwell's earlier mesh input hook after it
// matches a WireGuard datagram or an authenticated tunnel health probe.
const MeshIngressMark = 0x0100

// MeshForwardMark carries Dockwell's forwarding decision into Docker's
// protected NAT chains. The two mesh bits avoid Calico's default high mask.
const MeshForwardMark = 0x0200

// MeshDNSMark is set after the bridge DNS rules verify the source and destination.
const MeshDNSMark = 0x0400

// PortPathMark is set by the bridge's prerouting hook on each frame a port path's
// reader, or its database, sends from its own port with its own MAC and address,
// which the forward rules onto the path ask of every packet (ADR 0134).
const PortPathMark = 0x0800

// Rule is one rule of the table: a protocol's ports, from some sources or
// from anywhere.
type Rule struct {
	// Name is what the rule is, kept in its comment, such as "rule office-ssh"
	// or "pin ssh". It names the rule on the server, as nft lists it.
	Name string
	// Protocol is "tcp" or "udp", or empty for any protocol on an address rule.
	Protocol string
	// Ports are the ports on the server it covers, empty for an address rule.
	Ports []uint16
	// ExceptTCPPorts exempts these ports from a TCP or all-protocol address rule.
	ExceptTCPPorts []uint16 `json:",omitempty"`
	// Sources are where it covers traffic from. Empty is anywhere.
	Sources []netip.Prefix
	// Destination limits a rule to an address or range on the host.
	Destination netip.Prefix `json:",omitzero"`
}

// MatchesPort reports whether the rule covers the protocol and port.
func (r Rule) MatchesPort(protocol string, port uint16) bool {
	return (r.Protocol == "" || r.Protocol == protocol) &&
		(len(r.Ports) == 0 || slices.Contains(r.Ports, port)) &&
		(protocol != "tcp" || !slices.Contains(r.ExceptTCPPorts, port))
}

// Table is what inet dockwell holds, beyond what keeps the server reachable,
// which every table holds first.
type Table struct {
	// UFW preserves the old input, output and forward paths after a takeover.
	UFW *UFW `json:",omitempty"`
	// Pins are always allowed, before every rule: SSH from where people come
	// in now, and on a control server the agent listener and the panel's ports.
	Pins []Rule
	// Allows let traffic in, before every deny.
	Allows []Rule
	// Denies drop traffic, after every allow.
	Denies []Rule
	// DenyRest drops what nothing above let in: the policy, deny everything
	// else, which a person turns on.
	DenyRest bool
	// GuardDockerPorts requires an allow for forwarded Docker connections.
	GuardDockerPorts bool
	// GuardDockerUDP includes UDP in the Docker guard.
	GuardDockerUDP bool
	// DockerPins protect externally mapped panel and agent ports.
	DockerPins []Rule
	// DockerInterfaces are Docker's networks' interfaces, from Docker's network
	// list. Traffic arriving on them, from containers, isn't filtered.
	DockerInterfaces []string
	// NoDocker is a server without Docker: nothing it forwards is a port Docker
	// publishes, so the table leaves forwarding alone, as libvirt's or LXD's.
	NoDocker bool
}

// keepsReachable is what every table lets in first, so the server stays
// reachable whatever the rules say: connections already open, loopback,
// ICMP's errors, IPv6's neighbour and router discovery, MLD from the link,
// which keeps a snooping switch sending the host its neighbour discovery,
// DHCP's replies, and ping, at most 5 a second, as RFC 4890 keeps echo. It
// drops nothing of its own: a table that holds one allow leaves the server
// working as it did (ADR 0052), so packets the connection tracker calls
// invalid go on to the rules and the policy like any other, and to the
// kernel's own handling where nothing drops them.
var keepsReachable = []string{
	"ct state established,related accept",
	`iifname "lo" accept`,
	"icmp type { destination-unreachable, time-exceeded, parameter-problem } accept",
	"icmpv6 type { destination-unreachable, packet-too-big, time-exceeded, parameter-problem } accept",
	"icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert, nd-redirect } ip6 hoplimit 255 accept",
	"icmpv6 type { mld-listener-query, mld-listener-report, mld-listener-done, mld2-listener-report } ip6 saddr fe80::/10 ip6 hoplimit 1 accept",
	"udp sport 67 udp dport 68 accept",
	"ip6 saddr fe80::/10 udp sport 547 udp dport 546 accept",
	"icmp type echo-request limit rate 5/second burst 10 packets accept",
	"icmpv6 type echo-request limit rate 5/second burst 10 packets accept",
}

// matchable says whether nft can match an interface by name: Linux's 15 bytes
// at most, in quotes, which may hold anything but a quote or a control
// character, and not end in *, which nft reads as a wildcard, nor in a
// backslash, which would stand before the closing quote.
func matchable(name string) bool {
	if name == "" || len(name) > 15 || strings.HasSuffix(name, "*") || strings.HasSuffix(name, `\`) {
		return false
	}
	for _, r := range name {
		if r == '"' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// SkippedWords says what it means that one of Docker's interfaces has a name
// the table can't match, and how to fix it.
func SkippedWords(name string) string {
	return fmt.Sprintf("Docker's interface %q has a name nftables can't match: it holds a quote or a control character, or ends in * or a backslash. "+
		"Its containers' traffic to the server is treated as from outside, and the ports they publish aren't filtered. "+
		"Rename its network's bridge, with com.docker.network.bridge.name", name)
}

// Skipped are Docker's interfaces the table leaves out, as nft can't match their names.
func (t Table) Skipped() []string {
	var out []string
	for _, name := range t.DockerInterfaces {
		if !matchable(name) {
			out = append(out, name)
		}
	}
	return out
}

// ruleName is what a rule's comment may hold: printable, without what nft
// would read as the comment's end, and shorter than nft's 128 bytes.
// Its length is checked apart from its form, as a counted repetition compiles
// to as many copies of what it repeats, which every agent pays for as it
// starts (ADR 0060).
var ruleName = lazyre.Regexp(`^[A-Za-z0-9 _.:/@-]+$`)

// maxRuleName is how long a rule's name gets.
const maxRuleName = 100

// isRuleName reports a name a rule's comment can hold.
func isRuleName(name string) bool { return len(name) <= maxRuleName && ruleName().MatchString(name) }

// Validate refuses a table nft would misread, including a rule without a port
// or source and an invalid protocol or name.
func (t Table) Validate() error {
	for _, list := range [][]Rule{t.Pins, t.DockerPins, t.Allows, t.Denies} {
		for i := range list {
			r := &list[i]
			if !isRuleName(r.Name) {
				return fmt.Errorf("a rule's name %q has what the table can't keep in a comment: use letters, digits, spaces and - _ . : / @", r.Name)
			}
			if r.Protocol != "tcp" && r.Protocol != "udp" && (r.Protocol != "" || len(r.Ports) != 0) {
				return fmt.Errorf("rule %s is for %q, and a rule is for tcp or udp", r.Name, r.Protocol)
			}
			if (len(r.Ports) == 0 && len(r.Sources) == 0 && !r.Destination.IsValid()) || slices.Contains(r.Ports, 0) {
				return fmt.Errorf("rule %s covers no port, or port 0: give it ports from 1 to 65535", r.Name)
			}
			if len(r.ExceptTCPPorts) > 0 && (r.Protocol == "udp" || len(r.Ports) != 0 || slices.Contains(r.ExceptTCPPorts, 0)) {
				return fmt.Errorf("rule %s needs a TCP or all-protocol address match to except TCP ports", r.Name)
			}
			for _, p := range r.Sources {
				if !p.IsValid() {
					return fmt.Errorf("rule %s has a source that isn't an address or a range", r.Name)
				}
			}
		}
	}
	return nil
}

// Script is the nft transaction that replaces inet dockwell with this table:
// it makes the table if it isn't there, deletes it, and makes it again, all in
// one transaction, so a failed load changes nothing.
func (t Table) Script() (string, error) {
	if err := t.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "table %s %s {}\n", Family, Name)
	fmt.Fprintf(&b, "delete table %s %s\n", Family, Name)
	fmt.Fprintf(&b, "table %s %s {\n", Family, Name)
	if t.UFW != nil {
		t.ufwScript(&b)
		b.WriteString("}\n")
		return b.String(), nil
	}

	// What listens on the host, and what Docker's proxy accepts.
	b.WriteString("\tchain input {\n")
	b.WriteString("\t\ttype filter hook input priority filter; policy accept;\n")
	for _, line := range keepsReachable {
		fmt.Fprintf(&b, "\t\t%s\n", line)
	}
	// Only the mesh input hook sets this bit on incoming WireGuard datagrams.
	fmt.Fprintf(&b, "\t\tudp dport { %d, %d } meta mark & %#x == %#x accept\n", mesh.Port, mesh.TransitPort, MeshIngressMark, MeshIngressMark)
	fmt.Fprintf(&b, "\t\tudp dport %d ct status dnat ct original proto-dst { %d, %d } meta mark & %#x == %#x accept\n",
		mesh.ProbePort, mesh.Port, mesh.TransitPort, MeshIngressMark, MeshIngressMark)
	// A recovery proof's packets reach the shadow's kernel-chosen port in their
	// own conntrack zone, marked only for the steered tuple (#1031).
	fmt.Fprintf(&b, "\t\tct zone %d meta l4proto udp meta mark & %#x == %#x accept\n", mesh.ShadowZone, MeshIngressMark, MeshIngressMark)
	fmt.Fprintf(&b, "\t\tiifname %q icmp type { echo-request, echo-reply } meta mark & %#x == %#x accept\n",
		mesh.Interface, MeshIngressMark, MeshIngressMark)
	// The mesh input hook marks a build image transfer only for the reviewed
	// peer, on a new connection from the agent's own cgroup, and that
	// connection after it (ADR 0122).
	fmt.Fprintf(&b, "\t\tiifname %q tcp dport %d meta mark & %#x == %#x accept\n",
		mesh.Interface, mesh.BuildPort, MeshIngressMark, MeshIngressMark)
	// It marks a volume transfer to a move's source the same way: only from the
	// reviewed peer, while the move publishes (ADR 0124).
	fmt.Fprintf(&b, "\t\tiifname %q tcp dport %d meta mark & %#x == %#x accept\n",
		mesh.Interface, mesh.VolumePort, MeshIngressMark, MeshIngressMark)
	fmt.Fprintf(&b, "\t\tct status dnat meta l4proto { tcp, udp } th dport { 53, %d } meta mark & %#x == %#x accept\n",
		mesh.DNSPort, MeshDNSMark, MeshDNSMark)
	// Containers reach the host, whatever the rules say.
	if ifs := t.dockerSet(); ifs != "" {
		fmt.Fprintf(&b, "\t\tiifname %s accept\n", ifs)
	}
	t.rules(&b, inputMatch, t.DenyRest, false)
	b.WriteString("\t}\n")

	// Ports Docker publishes: traffic Docker translated, arriving from outside
	// its networks, matched by the port it arrived on.
	b.WriteString("\tchain forward {\n")
	b.WriteString("\t\ttype filter hook forward priority filter; policy accept;\n")
	// Docker's alone, so other port forwards on the server, such as libvirt's,
	// LXD's or k3s's, aren't filtered as published ports; with Docker's networks
	// unknown, every one is; with no Docker, none is.
	switch ifs := t.dockerSet(); {
	case t.NoDocker:
	case ifs != "":
		fmt.Fprintf(&b, "\t\tct status dnat iifname != %s oifname %s jump published\n", ifs, ifs)
	case !t.GuardDockerPorts:
		b.WriteString("\t\tct status dnat jump published\n")
	}
	b.WriteString("\t}\n")
	b.WriteString("\tchain published {\n")
	b.WriteString("\t\tct state established,related accept\n")
	for i := range t.DockerPins {
		writeRule(&b, t.DockerPins[i], publishedMatch, "accept")
	}
	t.rules(&b, publishedMatch, t.DenyRest, true)
	if t.GuardDockerPorts && !t.DenyRest {
		if !t.GuardDockerUDP {
			b.WriteString("\t\tmeta l4proto != udp ")
		} else {
			b.WriteString("\t\t")
		}
		b.WriteString("drop comment \"policy guard Docker ports\"\n")
	}
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String(), nil
}

// DeleteScript removes inet dockwell, whether it's there or not.
func DeleteScript() string {
	return fmt.Sprintf("table %s %s {}\ndelete table %s %s\n", Family, Name, Family, Name)
}

// rules writes the pins, allows, denies and policy, in that order, each line
// matching ports as match says.
func (t Table) rules(b *strings.Builder, match func(Rule) string, denyRest, forwarded bool) {
	for i := range t.Pins {
		writeRule(b, t.Pins[i], match, "accept")
	}
	for i := range t.Allows {
		r := &t.Allows[i]
		if !forwarded || !r.Destination.IsValid() {
			writeRule(b, *r, match, "accept")
		}
	}
	for i := range t.Denies {
		r := &t.Denies[i]
		if !forwarded || !r.Destination.IsValid() {
			writeRule(b, *r, match, "drop")
		}
	}
	if denyRest {
		b.WriteString("\t\tdrop comment \"policy deny everything else\"\n")
	}
}

// writeRule writes a rule as one line, or one line for each family its
// sources hold, as ip and ip6 match their own family alone.
func writeRule(b *strings.Builder, r Rule, match func(Rule) string, verdict string) {
	var matches []string
	if len(r.ExceptTCPPorts) > 0 && r.Protocol == "" {
		nonTCP := r
		nonTCP.Protocol, nonTCP.ExceptTCPPorts = "", nil
		matches = append(matches, match(nonTCP)+"meta l4proto != tcp ")
		r.Protocol = "tcp"
	}
	matches = append(matches, match(r))
	comment := fmt.Sprintf(" comment %q", r.Name)
	if len(r.Sources) == 0 {
		for _, expr := range matches {
			fmt.Fprintf(b, "\t\t%s%s%s\n", expr, verdict, comment)
		}
		return
	}
	var all []netip.Prefix
	for _, p := range r.Sources {
		if p.Addr().Is4In6() {
			// ::ffff:203.0.113.0/120 is 203.0.113.0/24, as IPv4 traffic carries it.
			p = netip.PrefixFrom(p.Addr().Unmap(), max(p.Bits()-96, 0))
		}
		all = append(all, p.Masked())
	}
	// A set never names a range twice, or one inside another: nft and the
	// kernel differ by version on what they make of sets that overlap.
	var v4, v6 []string
	for i, p := range all {
		inside := false
		for j, q := range all {
			if i != j && q.Addr().Is4() == p.Addr().Is4() && q.Bits() <= p.Bits() && q.Contains(p.Addr()) && (q != p || j < i) {
				inside = true
				break
			}
		}
		switch {
		case inside:
		case p.Addr().Is4():
			v4 = append(v4, p.String())
		default:
			v6 = append(v6, p.String())
		}
	}
	for _, expr := range matches {
		if len(v4) > 0 {
			fmt.Fprintf(b, "\t\tip saddr %s %s%s%s\n", set(v4), expr, verdict, comment)
		}
		if len(v6) > 0 {
			fmt.Fprintf(b, "\t\tip6 saddr %s %s%s%s\n", set(v6), expr, verdict, comment)
		}
	}
}

// inputMatch matches a rule's ports as the host receives them.
func inputMatch(r Rule) string {
	var destination string
	if r.Destination.IsValid() {
		family := "ip6"
		if r.Destination.Addr().Is4() {
			family = "ip"
		}
		destination = fmt.Sprintf("%s daddr %s ", family, r.Destination)
	}
	if len(r.ExceptTCPPorts) > 0 {
		return fmt.Sprintf("%stcp dport != %s ", destination, set(ports(r.ExceptTCPPorts)))
	}
	if len(r.Ports) == 0 {
		return destination + protocolMatch(r)
	}
	return fmt.Sprintf("%s%s dport %s ", destination, r.Protocol, set(ports(r.Ports)))
}

// publishedMatch matches a rule's ports as the port traffic arrived on, before
// Docker translated it to its container's.
func publishedMatch(r Rule) string {
	if len(r.ExceptTCPPorts) > 0 {
		return fmt.Sprintf("meta l4proto tcp ct original proto-dst != %s ", set(ports(r.ExceptTCPPorts)))
	}
	if len(r.Ports) == 0 {
		return protocolMatch(r)
	}
	return fmt.Sprintf("meta l4proto %s ct original proto-dst %s ", r.Protocol, set(ports(r.Ports)))
}

func protocolMatch(r Rule) string {
	if r.Protocol == "" {
		return ""
	}
	return "meta l4proto " + r.Protocol + " "
}

func ports(list []uint16) []string {
	sorted := slices.Clone(list)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := make([]string, len(sorted))
	for i, p := range sorted {
		out[i] = strconv.Itoa(int(p))
	}
	return out
}

// set is an nft set of items, or the item alone.
func set(items []string) string {
	if len(items) == 1 {
		return items[0]
	}
	return "{ " + strings.Join(items, ", ") + " }"
}

// dockerSet is Docker's interfaces as an nft set of names, or empty.
func (t Table) dockerSet() string {
	var names []string
	for _, n := range t.DockerInterfaces {
		if matchable(n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	names = slices.Compact(names)
	quoted := make([]string, len(names))
	for i, n := range names {
		// nft takes what's between the quotes as it is, backslashes too.
		quoted[i] = `"` + n + `"`
	}
	return "{ " + strings.Join(quoted, ", ") + " }"
}
