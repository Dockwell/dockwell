// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const table = "inet dockwell_mesh"

type network struct {
	name   string
	id     string
	scope  string
	bridge string
	subnet netip.Prefix
}

// ingressSockets are what may send on an ingress path from this server: the ingress
// proxy and the agent's own probes, each by its cgroup v2 (ADR 0120). Any other
// process on the server's own network, a container's included, can't. Nothing a
// process sets on its own sockets, such as a mark, counts.
type ingressSockets struct {
	noFleet      bool
	proxy        cgroupRef
	agent        cgroupRef
	volumeSource volumePath
	volumePull   volumePath
}

// matches are nft's expressions for each cgroup that's known.
func (s ingressSockets) matches() []string {
	var out []string
	for _, c := range []cgroupRef{s.proxy, s.agent} {
		if m := c.match(); m != "" {
			out = append(out, m)
		}
	}
	return out
}

func firewall(desired *agentv1.MeshDesired, local []network, reserved bool, sockets ingressSockets, builds []buildPath) string {
	return firewallWith(desired, local, reserved, sockets, builds, nil)
}

// portRules are the port paths a load writes (ADR 0134): each path's end here,
// its set's members, and the binding table, which a load with ports writes or
// takes away.
type portRules struct {
	paths []portPath
	sets  map[string][]netip.Addr
	bind  portBinding
}

func firewallWith(desired *agentv1.MeshDesired, local []network, reserved bool, sockets ingressSockets, builds []buildPath, ports *portRules) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table %s {}\ndelete table %s\ntable %s {\n", table, table, table)
	writeTrialSets(&b)
	if ports != nil {
		writePortPathSets(&b, ports.paths, ports.sets)
	}
	w := strconv.Quote(fleet.Interface)
	transit := desired.GetTransit()
	fmt.Fprintln(&b, "chain input { type filter hook input priority -160; policy accept;")
	if reserved {
		writeTrialIngress(&b, desired)
	}
	writeTransitRules(&b, transit, "input")
	fmt.Fprintf(&b, "iifname %s meta mark set meta mark & %#x\n", w, ^uint32(nftables.MeshIngressMark))
	localAddress, _ := netip.ParsePrefix(desired.GetAddress())
	// Host traffic is restricted to scoped probes and active image and volume transfers.
	for _, peer := range desired.GetPeers() {
		if p, err := netip.ParsePrefix(peer.GetAddress()); err == nil && p.Bits() == 32 && p.Addr().Is4() && localAddress.Bits() == 32 && localAddress.Addr().Is4() {
			fmt.Fprintf(&b, "iifname %s ip saddr %s ip daddr %s icmp type { echo-request, echo-reply } limit rate 2/second burst 4 packets meta mark set meta mark | %#x accept\n",
				w, p, localAddress, nftables.MeshIngressMark)
		}
	}
	writeBuildRules(&b, builds, sockets.agent, w, false)
	writeVolumeRules(&b, w, sockets, false)
	writeDatabaseLeaseRules(&b, desired, localAddress, w, sockets.agent, false)
	paths := ingressPaths(desired, local)
	if !sockets.noFleet {
		writeFleetContinuations(&b, desired, local, "input")
	}
	for _, p := range paths.out {
		// Replies to this server's ingress, from a replica on another server.
		fmt.Fprintf(&b, "iifname %s ip saddr %s tcp sport %d ip daddr %s ct state established meta mark set meta mark | %#x accept\n",
			w, p.to, p.port, p.from, nftables.MeshIngressMark)
	}
	fmt.Fprintf(&b, "iifname %s drop\n", w)
	if reserved {
		writeTransitRules(&b, transit, "outer")
		fmt.Fprintf(&b, "udp dport %d meta mark set meta mark & %#x\n", fleet.Port, ^uint32(nftables.MeshIngressMark))
		for _, peer := range desired.GetPeers() {
			if peer.GetRoaming() {
				fmt.Fprintf(&b, "udp dport %d meta mark set meta mark | %#x accept\n", fleet.Port, nftables.MeshIngressMark)
				break
			}
			for _, raw := range append([]string{peer.GetOuterAddress()}, peer.GetAlternateOuterAddresses()...) {
				a, err := netip.ParseAddr(raw)
				if err != nil || a.Zone() != "" {
					continue
				}
				family := "ip"
				if a.Is6() {
					family = "ip6"
				}
				fmt.Fprintf(&b, "%s saddr %s udp dport %d meta mark set meta mark | %#x accept\n", family, a, fleet.Port, nftables.MeshIngressMark)
			}
		}
		fmt.Fprintf(&b, "udp dport %d drop\n", fleet.Port)
	}
	fmt.Fprintln(&b, "}")
	fmt.Fprintln(&b, "chain output { type filter hook output priority -160; policy accept;")
	writeTransitRules(&b, transit, "output")
	fmt.Fprintf(&b, "oifname %s meta mark set meta mark & %#x\n", w, ^uint32(nftables.MeshIngressMark))
	for _, peer := range desired.GetPeers() {
		if p, err := netip.ParsePrefix(peer.GetAddress()); err == nil && p.Bits() == 32 && p.Addr().Is4() && localAddress.Bits() == 32 && localAddress.Addr().Is4() {
			fmt.Fprintf(&b, "oifname %s ip saddr %s ip daddr %s icmp type { echo-request, echo-reply } meta mark set meta mark | %#x accept\n", w, localAddress, p, nftables.MeshIngressMark)
		}
	}
	writeBuildRules(&b, builds, sockets.agent, w, true)
	writeVolumeRules(&b, w, sockets, true)
	writeDatabaseLeaseRules(&b, desired, localAddress, w, sockets.agent, true)
	if !sockets.noFleet {
		writeFleetContinuations(&b, desired, local, "output")
	}
	for _, p := range paths.out {
		// This server's ingress proxy, and the agent's probe, to a replica on another
		// server, and no other process here (ADR 0120).
		for _, who := range sockets.matches() {
			fmt.Fprintf(&b, "oifname %s ip saddr %s ip daddr %s tcp dport %d %s %smeta mark set meta mark | %#x accept\n",
				w, p.from, p.to, p.port, who, fleetConnectionMark(nftables.FleetConnProxy), nftables.MeshIngressMark)
		}
	}
	for _, p := range paths.in {
		fmt.Fprintf(&b, "oifname %s ip saddr %s tcp sport %d ip daddr %s tcp flags & rst == rst ct direction reply meta mark set meta mark | %#x accept\n",
			w, p.to, p.port, p.from, nftables.MeshIngressMark)
	}
	fmt.Fprintf(&b, "oifname %s drop\n}\n", w)
	fmt.Fprintln(&b, "chain forward { type filter hook forward priority -160; policy accept;")
	writeTransitRules(&b, transit, "forward")
	mtu := desired.GetPathMtu()
	if mtu == 0 && transit != nil &&
		!slices.ContainsFunc(desired.GetPeers(), func(p *agentv1.MeshPeer) bool { return p.GetRouteMtu() > 0 }) &&
		!slices.ContainsFunc(transitPeers(transit), func(p *agentv1.MeshPeer) bool { return p.GetRoaming() }) {
		mtu = fleet.RelayedMTU
	}
	if mtu == fleet.RelayedMTU || mtu == fleet.TailscaleMTU {
		mss := mtu - 40
		for _, direction := range []string{"iifname", "oifname"} {
			fmt.Fprintf(&b, "%s %s ip protocol tcp tcp flags & syn == syn tcp option maxseg size > %d tcp option maxseg size set %d\n",
				direction, w, mss, mss)
		}
	}
	for _, peer := range desired.GetPeers() {
		mtu := peer.GetRouteMtu()
		if mtu < 576 || mtu > fleet.PathMTUIPv4 {
			continue
		}
		var destinations []string
		for _, raw := range []string{peer.GetAddress(), peer.GetContainerBlock()} {
			if prefix, err := netip.ParsePrefix(raw); err == nil && prefix.Addr().Is4() {
				destinations = append(destinations, prefix.String())
			}
		}
		if len(destinations) == 0 {
			continue
		}
		mss := mtu - 40
		remote := "{ " + strings.Join(destinations, ", ") + " }"
		fmt.Fprintf(&b, "oifname %s ip daddr %s ip protocol tcp tcp flags & syn == syn tcp option maxseg size > %d tcp option maxseg size set %d\n", w, remote, mss, mss)
		fmt.Fprintf(&b, "iifname %s ip saddr %s ip protocol tcp tcp flags & syn == syn tcp option maxseg size > %d tcp option maxseg size set %d\n", w, remote, mss, mss)
	}
	fmt.Fprintf(&b, "iifname %s meta mark set meta mark & %#x\noifname %s meta mark set meta mark & %#x\n",
		w, ^uint32(nftables.MeshForwardMark), w, ^uint32(nftables.MeshForwardMark))
	if !sockets.noFleet {
		writeFleetContinuations(&b, desired, local, "forward")
	}
	for _, n := range local {
		bridge := strconv.Quote(n.bridge)
		var allowed []string
		for _, peer := range desired.GetPeers() {
			block, _ := netip.ParsePrefix(peer.GetContainerBlock())
			for _, other := range peer.GetNetworks() {
				if subnet, ok := fleet.NetworkPrefix(other.GetSubnet(), block); ok && permits(n, other, peer.GetLinks()) {
					allowed = append(allowed, subnet.String())
				}
			}
		}
		if len(allowed) > 0 {
			remote := "{ " + strings.Join(allowed, ", ") + " }"
			fmt.Fprintf(&b, "iifname %s oifname %s ip saddr %s ip daddr %s meta mark set meta mark | %#x accept\n", bridge, w, n.subnet, remote, nftables.MeshForwardMark)
			fmt.Fprintf(&b, "iifname %s oifname %s ip saddr %s ip daddr %s meta mark set meta mark | %#x accept\n", w, bridge, remote, n.subnet, nftables.MeshForwardMark)
		}
	}
	if ports != nil {
		writePortPathRules(&b, ports.paths)
	}
	for _, p := range paths.in {
		// Another server's ingress, to a replica here, and its replies (ADR 0120).
		bridge := strconv.Quote(p.bridge)
		fmt.Fprintf(&b, "iifname %s oifname %s ip saddr %s ip daddr %s tcp dport %d %smeta mark set meta mark | %#x accept\n",
			w, bridge, p.from, p.to, p.port, fleetConnectionMark(nftables.FleetConnReplica), nftables.MeshForwardMark)
		fmt.Fprintf(&b, "iifname %s oifname %s ip saddr %s tcp sport %d ip daddr %s ct state established meta mark set meta mark | %#x accept\n",
			bridge, w, p.to, p.port, p.from, nftables.MeshForwardMark)
	}
	fmt.Fprintf(&b, "iifname %s drop\noifname %s drop\n}\n", w, w)
	if !sockets.noFleet {
		writeFleetRouting(&b, desired, paths.in)
	}
	// Install a source NAT binding with the packet's own address before
	// Docker's srcnat hook. Later NAT chains cannot replace this binding.
	fmt.Fprintln(&b, "chain preserve_source { type nat hook postrouting priority 90; policy accept;")
	fmt.Fprintf(&b, "oifname %s meta mark & %#x == %#x snat ip to ip saddr\n}\n}\n",
		w, nftables.MeshForwardMark, nftables.MeshForwardMark)
	if ports != nil {
		b.WriteString(bindingTable(ports.bind))
	}
	return b.String()
}

// Run after the fleet table clears its reserved bit. Only reviewed direct
// tuples and their established continuations use the receiver's fleet lookup.
func writeFleetRouting(b *strings.Builder, desired *agentv1.MeshDesired, paths []ingressPath) {
	block, _ := netip.ParsePrefix(desired.GetContainerBlock())
	pool := fleet.FleetRange(block)
	if !pool.IsValid() {
		return
	}
	w := strconv.Quote(fleet.Interface)
	fmt.Fprintln(b, "chain fleet_route { type filter hook prerouting priority mangle + 1; policy accept;")
	for _, p := range paths {
		if p.direct {
			fmt.Fprintf(b, "iifname %s ip saddr %s ip daddr %s tcp dport %d meta mark set meta mark | %#x\n", w, p.from, p.to, p.port, nftables.FleetRouteMark)
		}
	}
	for _, peer := range desired.GetPeers() {
		a, err := netip.ParsePrefix(peer.GetAddress())
		if err == nil && a.Addr().Is4() && a.Bits() == 32 {
			fmt.Fprintf(b, "iifname %s ip saddr %s ip daddr %s meta l4proto tcp ct state established ct direction original ct mark & %#x == %#x meta mark set meta mark | %#x\n", w, a, pool,
				nftables.FleetConnReplica, nftables.FleetConnReplica, nftables.FleetRouteMark)
		}
	}
	fmt.Fprintln(b, "}")
}

func fleetConnectionMark(mark uint32) string {
	return fmt.Sprintf("ct mark set ct mark | %#x ", mark)
}

// Forward only connections admitted by an exact mesh tuple. Direct endpoints
// keep their bridge mapping until the last socket closes.
func writeFleetContinuations(b *strings.Builder, desired *agentv1.MeshDesired, local []network, hook string) {
	w := strconv.Quote(fleet.Interface)
	own, err := netip.ParsePrefix(desired.GetAddress())
	if err != nil || !own.Addr().Is4() || own.Bits() != 32 {
		return
	}
	block, _ := netip.ParsePrefix(desired.GetContainerBlock())
	for _, peer := range desired.GetPeers() {
		addr, _ := netip.ParsePrefix(peer.GetAddress())
		remote, _ := netip.ParsePrefix(peer.GetContainerBlock())
		switch hook {
		case "input":
			if remote.IsValid() && remote.Addr().Is4() {
				fmt.Fprintf(b, "iifname %s ip saddr %s ip daddr %s ct state established ct direction reply ct mark & %#x == %#x meta mark set meta mark | %#x accept\n",
					w, remote, own, nftables.FleetConnProxy, nftables.FleetConnProxy, nftables.MeshIngressMark)
			}
		case "output":
			if remote.IsValid() && remote.Addr().Is4() {
				fmt.Fprintf(b, "oifname %s ip saddr %s ip daddr %s ct state established ct direction original ct mark & %#x == %#x meta mark set meta mark | %#x accept\n",
					w, own, remote, nftables.FleetConnProxy, nftables.FleetConnProxy, nftables.MeshIngressMark)
			}
		case "forward":
			if !block.IsValid() || !block.Addr().Is4() || !addr.Addr().Is4() || addr.Bits() != 32 {
				continue
			}
			for _, n := range local {
				bridge := strconv.Quote(n.bridge)
				fmt.Fprintf(b, "iifname %s oifname %s ip saddr %s ip daddr %s ct state established ct direction original ct mark & %#x == %#x meta mark set meta mark | %#x accept\n",
					w, bridge, addr, block, nftables.FleetConnReplica, nftables.FleetConnReplica, nftables.MeshForwardMark)
				fmt.Fprintf(b, "iifname %s oifname %s ip saddr %s ip daddr %s ct state established ct direction reply ct mark & %#x == %#x meta mark set meta mark | %#x accept\n",
					bridge, w, block, addr, nftables.FleetConnReplica, nftables.FleetConnReplica, nftables.MeshForwardMark)
			}
		}
	}
}

func writeDatabaseLeaseRules(b *strings.Builder, desired *agentv1.MeshDesired, local netip.Prefix, iface string, agent cgroupRef, output bool) {
	if len(desired.GetDatabaseLeases()) == 0 || !local.IsValid() || !local.Addr().Is4() || local.Bits() != 32 {
		return
	}
	who := agent.match()
	if output && who == "" {
		return
	}
	peers := map[netip.Addr]bool{}
	for _, peer := range desired.GetPeers() {
		if p, err := netip.ParsePrefix(peer.GetAddress()); err == nil && p.Addr().Is4() && p.Bits() == 32 {
			peers[p.Addr()] = true
		}
	}
	var primaryPeers, standbyPeers []netip.Addr
	for _, lease := range desired.GetDatabaseLeases() {
		raw := strings.TrimSpace(lease.GetPeerMeshIp())
		var addr netip.Addr
		if p, err := netip.ParsePrefix(raw); err == nil && p.Addr().Is4() && p.Bits() == 32 {
			addr = p.Addr()
		} else if a, err := netip.ParseAddr(raw); err == nil && a.Is4() {
			addr = a
		}
		if !addr.IsValid() || addr == local.Addr() || !peers[addr] {
			continue
		}
		switch lease.GetRole() {
		case "primary":
			primaryPeers = append(primaryPeers, addr)
		case "standby":
			standbyPeers = append(standbyPeers, addr)
		}
	}
	dedup := func(in []netip.Addr) []netip.Addr {
		slices.SortFunc(in, func(a, b netip.Addr) int { return a.Compare(b) })
		return slices.Compact(in)
	}
	primaryPeers = dedup(primaryPeers)
	standbyPeers = dedup(standbyPeers)
	localPrefix := netip.PrefixFrom(local.Addr(), 32)
	const accept = "meta mark set meta mark | %#x accept\n"
	if !output {
		// Standby receives UDP lease renewal requests on port 51827 from primary.
		for _, peer := range standbyPeers {
			fmt.Fprintf(b, "iifname %s ip saddr %s ip daddr %s udp dport %d "+accept,
				iface, netip.PrefixFrom(peer, 32), localPrefix, fleet.DatabaseLeasePort, nftables.MeshIngressMark)
		}
		// Primary receives UDP lease renewal replies from standby's port 51827.
		for _, peer := range primaryPeers {
			fmt.Fprintf(b, "iifname %s ip saddr %s udp sport %d ip daddr %s ct state established "+accept,
				iface, netip.PrefixFrom(peer, 32), fleet.DatabaseLeasePort, localPrefix, nftables.MeshIngressMark)
		}
		return
	}
	// Primary's agent sends UDP lease renewal requests to standby's port 51827.
	for _, peer := range primaryPeers {
		fmt.Fprintf(b, "oifname %s ip saddr %s ip daddr %s udp dport %d %s "+accept,
			iface, localPrefix, netip.PrefixFrom(peer, 32), fleet.DatabaseLeasePort, who, nftables.MeshIngressMark)
	}
	// Standby's agent sends UDP lease renewal replies from port 51827 to primary.
	for _, peer := range standbyPeers {
		fmt.Fprintf(b, "oifname %s ip saddr %s udp sport %d ip daddr %s %s "+accept,
			iface, localPrefix, fleet.DatabaseLeasePort, netip.PrefixFrom(peer, 32), who, nftables.MeshIngressMark)
	}
}

func permits(local network, remote *agentv1.MeshNetwork, links []*agentv1.MeshLink) bool {
	return local.scope != "" && (local.scope == remote.GetScope() ||
		slices.ContainsFunc(links, func(link *agentv1.MeshLink) bool {
			return link.GetLocalSubnet() == local.subnet.String() && link.GetLocalScope() == local.scope &&
				link.GetRemoteSubnet() == remote.GetSubnet() && link.GetRemoteScope() == remote.GetScope()
		}))
}

// ingressPath is one way through the tunnel for fleet ingress: one server's
// address to one replica's port (ADR 0120).
type ingressPath struct {
	from, to netip.Addr
	port     uint16
	// bridge is the replica's bridge, for one on this server.
	bridge string
	direct bool
}

// ingressPathsOf are the ways this server is an end of: out, from its own ingress
// to a replica in a peer's block, and in, from a peer's ingress to a replica on one
// of its own bridges. Anything else in the list is left out, as is what doesn't
// parse: an ingress path never opens more than one address's port to one peer.
type ingressPathsOf struct {
	out, in []ingressPath
}

func ingressPaths(desired *agentv1.MeshDesired, local []network) ingressPathsOf {
	var out ingressPathsOf
	self, err := netip.ParsePrefix(desired.GetAddress())
	if err != nil || self.Bits() != 32 || !self.Addr().Is4() {
		return out
	}
	peers := map[netip.Addr]netip.Prefix{} // a peer's address, and its block
	for _, peer := range desired.GetPeers() {
		a, err1 := netip.ParsePrefix(peer.GetAddress())
		block, err2 := netip.ParsePrefix(peer.GetContainerBlock())
		if err1 == nil && err2 == nil && a.Bits() == 32 && a.Addr().Is4() {
			peers[a.Addr()] = block
		}
	}
	ownBlock, _ := netip.ParsePrefix(desired.GetContainerBlock())
	fleetRange := fleet.FleetRange(ownBlock)
	for _, in := range desired.GetIngress() {
		from, err1 := netip.ParseAddr(in.GetFrom())
		to, err2 := netip.ParseAddr(in.GetTo())
		port := in.GetPort()
		if err1 != nil || err2 != nil || !to.Is4() || port == 0 || port > 65535 {
			continue
		}
		p := ingressPath{from: from, to: to, port: uint16(port)}
		switch block, isPeer := peers[from]; {
		case from == self.Addr():
			for peerAddr, peerBlock := range peers {
				if peerAddr != from && peerBlock.Contains(to) {
					out.out = append(out.out, p)
					break
				}
			}
		case isPeer && !block.Contains(to):
			dockerAddr, _ := netip.ParseAddr(in.GetDockerAddress())
			direct := in.GetDockerAddress() != ""
			p.direct = direct
			if direct && (!fleetRange.Contains(to) || slices.ContainsFunc(local, func(n network) bool { return n.subnet.Contains(to) })) {
				// Existing Docker subnets take precedence over the fleet range.
				continue
			}
			for _, n := range local {
				if direct && n.subnet.Contains(dockerAddr) || !direct && n.subnet.Contains(to) {
					p.bridge = n.bridge
					out.in = append(out.in, p)
					break
				}
			}
		}
	}
	key := func(p ingressPath) string {
		return p.from.String() + ">" + p.to.String() + ":" + strconv.Itoa(int(p.port))
	}
	for _, list := range []*[]ingressPath{&out.out, &out.in} {
		slices.SortFunc(*list, func(a, b ingressPath) int { return strings.Compare(key(a), key(b)) })
		*list = slices.CompactFunc(*list, func(a, b ingressPath) bool { return key(a) == key(b) })
	}
	return out
}

func transitPeers(transit *agentv1.MeshTransit) []*agentv1.MeshPeer {
	if len(transit.GetRestrictedPeers()) > 0 {
		return transit.GetRestrictedPeers()
	}
	return transit.GetPeers()
}

// Only the public node transits packets, and only between the /32 addresses
// attributed by WireGuard to the reviewed outbound-only peers. The inner mesh
// keys, addresses and firewall rules remain unchanged at those endpoints.
func writeTransitRules(b *strings.Builder, transit *agentv1.MeshTransit, chain string) {
	if transit == nil {
		return
	}
	w := strconv.Quote(fleet.TransitInterface)
	local, err := netip.ParsePrefix(transit.GetAddress())
	if err != nil || !local.Addr().Is4() || local.Bits() != 32 {
		return
	}
	restricted := len(transit.GetRestrictedPeers()) > 0
	forwarded := transit.GetForward()
	if restricted {
		forwarded = make([]string, 0, len(transit.GetRestrictedPeers()))
		for _, peer := range transit.GetRestrictedPeers() {
			forwarded = append(forwarded, peer.GetAddress())
		}
	}
	var allowed []string
	for _, raw := range forwarded {
		if p, err := netip.ParsePrefix(raw); err == nil && p.Addr().Is4() && p.Bits() == 32 {
			allowed = append(allowed, p.String())
		}
	}
	if len(allowed) == 0 {
		return
	}
	peers := "{ " + strings.Join(allowed, ", ") + " }"
	isRelay := slices.ContainsFunc(transitPeers(transit), func(peer *agentv1.MeshPeer) bool { return peer.GetRoaming() })
	ingress, forward := uint32(nftables.MeshIngressMark), uint32(nftables.MeshForwardMark)
	switch chain {
	case "input":
		fmt.Fprintf(b, "iifname %s meta mark set meta mark & %#x\n", w, ^ingress)
		if !isRelay {
			fmt.Fprintf(b, "iifname %s ip saddr %s ip daddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
				w, peers, local, fleet.Port, fleet.Port, ingress)
		}
		fmt.Fprintf(b, "iifname %s drop\n", w)
	case "outer":
		fmt.Fprintf(b, "udp dport %d meta mark set meta mark & %#x\n", fleet.TransitPort, ^ingress)
		if isRelay {
			fmt.Fprintf(b, "udp dport %d meta mark set meta mark | %#x accept\n", fleet.TransitPort, ingress)
		} else {
			for _, peer := range transit.GetPeers() {
				for _, raw := range append([]string{peer.GetOuterAddress()}, peer.GetAlternateOuterAddresses()...) {
					a, err := netip.ParseAddr(raw)
					if err != nil || a.Zone() != "" {
						continue
					}
					family := "ip"
					if a.Is6() {
						family = "ip6"
					}
					fmt.Fprintf(b, "%s saddr %s udp dport %d meta mark set meta mark | %#x accept\n", family, a, fleet.TransitPort, ingress)
				}
			}
			fmt.Fprintf(b, "udp dport %d drop\n", fleet.TransitPort)
		}
	case "output":
		fmt.Fprintf(b, "oifname %s meta mark set meta mark & %#x\n", w, ^ingress)
		if !isRelay {
			fmt.Fprintf(b, "oifname %s ip saddr %s ip daddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
				w, local, peers, fleet.Port, fleet.Port, ingress)
		}
		fmt.Fprintf(b, "oifname %s drop\n", w)
	case "forward":
		fmt.Fprintf(b, "iifname %s meta mark set meta mark & %#x\noifname %s meta mark set meta mark & %#x\n", w, ^forward, w, ^forward)
		if isRelay {
			if !restricted && len(transit.GetPairs()) == 0 {
				fmt.Fprintf(b, "iifname %s oifname %s ip saddr %s ip daddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
					w, w, peers, peers, fleet.Port, fleet.Port, forward)
			} else {
				for _, pair := range transit.GetPairs() {
					a, z := pair.GetFirst(), pair.GetSecond()
					if a == z || !slices.Contains(allowed, a) || !slices.Contains(allowed, z) {
						continue
					}
					for _, ends := range [][2]string{{a, z}, {z, a}} {
						fmt.Fprintf(b, "iifname %s oifname %s ip saddr %s ip daddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
							w, w, ends[0], ends[1], fleet.Port, fleet.Port, forward)
					}
				}
			}
		}
		fmt.Fprintf(b, "iifname %s drop\noifname %s drop\n", w, w)
	}
}
