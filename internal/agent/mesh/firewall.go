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
	scope  string
	bridge string
	subnet netip.Prefix
}

func firewall(desired *agentv1.MeshDesired, local []network, reserved bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table %s {}\ndelete table %s\ntable %s {\n", table, table, table)
	w := strconv.Quote(fleet.Interface)
	fmt.Fprintln(&b, "chain input { type filter hook input priority -160; policy accept;")
	fmt.Fprintf(&b, "iifname %s meta mark set meta mark & %#x\n", w, ^uint32(nftables.MeshIngressMark))
	localAddress, _ := netip.ParsePrefix(desired.GetAddress())
	// Only scoped ICMP echo probes may reach the mesh's host addresses.
	for _, peer := range desired.GetPeers() {
		if p, err := netip.ParsePrefix(peer.GetAddress()); err == nil && p.Bits() == 32 && p.Addr().Is4() && localAddress.Bits() == 32 && localAddress.Addr().Is4() {
			fmt.Fprintf(&b, "iifname %s ip saddr %s ip daddr %s icmp type { echo-request, echo-reply } limit rate 2/second burst 4 packets meta mark set meta mark | %#x accept\n",
				w, p, localAddress, nftables.MeshIngressMark)
		}
	}
	fmt.Fprintf(&b, "iifname %s drop\n", w)
	if reserved {
		fmt.Fprintf(&b, "udp dport %d meta mark set meta mark & %#x\n", fleet.Port, ^uint32(nftables.MeshIngressMark))
		for _, peer := range desired.GetPeers() {
			if peer.GetRoaming() {
				fmt.Fprintf(&b, "udp dport %d meta mark set meta mark | %#x accept\n", fleet.Port, nftables.MeshIngressMark)
				break
			}
			a, err := netip.ParseAddr(peer.GetOuterAddress())
			if err != nil || a.Zone() != "" {
				continue
			}
			family := "ip"
			if a.Is6() {
				family = "ip6"
			}
			fmt.Fprintf(&b, "%s saddr %s udp dport %d meta mark set meta mark | %#x accept\n", family, a, fleet.Port, nftables.MeshIngressMark)
		}
		fmt.Fprintf(&b, "udp dport %d drop\n", fleet.Port)
	}
	fmt.Fprintln(&b, "}")
	fmt.Fprintln(&b, "chain output { type filter hook output priority -160; policy accept;")
	fmt.Fprintf(&b, "oifname %s meta mark set meta mark & %#x\n", w, ^uint32(nftables.MeshIngressMark))
	for _, peer := range desired.GetPeers() {
		if p, err := netip.ParsePrefix(peer.GetAddress()); err == nil && p.Bits() == 32 && p.Addr().Is4() && localAddress.Bits() == 32 && localAddress.Addr().Is4() {
			fmt.Fprintf(&b, "oifname %s ip saddr %s ip daddr %s icmp type { echo-request, echo-reply } meta mark set meta mark | %#x accept\n", w, localAddress, p, nftables.MeshIngressMark)
		}
	}
	fmt.Fprintf(&b, "oifname %s drop\n}\n", w)
	fmt.Fprintln(&b, "chain forward { type filter hook forward priority -160; policy accept;")
	fmt.Fprintf(&b, "iifname %s meta mark set meta mark & %#x\noifname %s meta mark set meta mark & %#x\n",
		w, ^uint32(nftables.MeshForwardMark), w, ^uint32(nftables.MeshForwardMark))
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
	fmt.Fprintf(&b, "iifname %s drop\noifname %s drop\n}\n", w, w)
	// Install a source NAT binding with the packet's own address before
	// Docker's srcnat hook. Later NAT chains cannot replace this binding.
	fmt.Fprintln(&b, "chain preserve_source { type nat hook postrouting priority 90; policy accept;")
	fmt.Fprintf(&b, "oifname %s meta mark & %#x == %#x snat ip to ip saddr\n}\n}\n",
		w, nftables.MeshForwardMark, nftables.MeshForwardMark)
	return b.String()
}

func permits(local network, remote *agentv1.MeshNetwork, links []*agentv1.MeshLink) bool {
	return local.scope != "" && (local.scope == remote.GetScope() ||
		slices.ContainsFunc(links, func(link *agentv1.MeshLink) bool {
			return link.GetLocalSubnet() == local.subnet.String() && link.GetLocalScope() == local.scope &&
				link.GetRemoteSubnet() == remote.GetSubnet() && link.GetRemoteScope() == remote.GetScope()
		}))
}
