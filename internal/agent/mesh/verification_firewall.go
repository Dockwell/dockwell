// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"fmt"
	"net/netip"
	"strings"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

var verificationChains = [...]string{"input", "output", "forward"}

func writeVerificationChains(b *strings.Builder, lease *agentv1.MeshPathLease) {
	for _, chain := range verificationChains {
		fmt.Fprintf(b, "chain trial_%s {\n", chain)
		writeVerificationRules(b, lease, chain)
		fmt.Fprintln(b, "}")
	}
}

func writeVerificationRules(b *strings.Builder, lease *agentv1.MeshPathLease, chain string) {
	if lease == nil {
		return
	}
	ingress := uint32(nftables.MeshIngressMark)
	forward := uint32(nftables.MeshForwardMark)
	transit := lease.GetVerifyTransit()
	localOuter, relayClient := verificationIPv4(transit.GetAddress())
	switch chain {
	case "input", "output":
		in := chain == "input"
		if in {
			for _, p := range lease.GetVerifyPeers() {
				if ep, err := fleet.Endpoint(p.GetEndpoint()); err == nil {
					if relayClient {
						fmt.Fprintf(b, "iifname %q ip saddr %s ip daddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
							verificationRelay, ep.Addr(), localOuter, ep.Port(), verificationPort, ingress)
					} else {
						writeVerificationOuter(b, ep, verificationPort, true)
					}
				}
			}
			if relayClient && len(transit.GetPeers()) == 1 {
				if ep, err := fleet.Endpoint(transit.GetPeers()[0].GetEndpoint()); err == nil {
					writeVerificationOuter(b, ep, verificationRelayPort, true)
				}
			}
		}

		for _, p := range lease.GetEchoReceivers() {
			writeVerificationEcho(b, fleet.Interface, p.GetAddress(), lease.GetEchoReceiverAddress(), in)
		}
		for _, p := range lease.GetVerifyPeers() {
			writeVerificationEcho(b, verificationLink, p.GetEchoAddress(), lease.GetVerifyAddress(), in)
		}
		if !in && len(lease.GetVerifyPeers()) != 0 {
			for _, p := range lease.GetVerifyPeers() {
				if ep, err := fleet.Endpoint(p.GetEndpoint()); err == nil {
					writeVerificationOuter(b, ep, verificationPort, false)
				}
			}
			if relayClient && len(transit.GetPeers()) == 1 {
				if ep, err := fleet.Endpoint(transit.GetPeers()[0].GetEndpoint()); err == nil {
					writeVerificationOuter(b, ep, verificationRelayPort, false)
				}
			}
			fmt.Fprintf(b, "meta mark & %#x == %#x udp sport { %d, %d } drop\n",
				verificationMark, verificationMark, verificationPort, verificationRelayPort)
		}
		if relayClient {
			writeVerificationRelayClient(b, transit, localOuter, in)
		}
		direction := "oifname"
		if in {
			direction = "iifname"
		}
		writeTrialLinkDrops(b, lease, direction)

	case "forward":
		for _, pair := range transit.GetPairs() {
			a, aOK := verificationIPv4(pair.GetFirst())
			z, zOK := verificationIPv4(pair.GetSecond())
			if !aOK || !zOK || a == z {
				continue
			}
			for _, ends := range [][2]netip.Prefix{{a, z}, {z, a}} {
				for _, ports := range [][2]int{{verificationPort, fleet.Port}, {fleet.Port, verificationPort}} {
					fmt.Fprintf(b, "iifname %q oifname %q ip saddr %s ip daddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
						fleet.TransitInterface, fleet.TransitInterface, ends[0], ends[1], ports[0], ports[1], forward)
				}
			}
		}
		writeTrialLinkDrops(b, lease, "iifname")
		writeTrialLinkDrops(b, lease, "oifname")
	}
}

func writeTrialLinkDrops(b *strings.Builder, lease *agentv1.MeshPathLease, direction string) {
	if len(lease.GetVerifyPeers()) != 0 {
		fmt.Fprintf(b, "%s %q drop\n", direction, verificationLink)
		if len(lease.GetVerifyTransit().GetPeers()) != 0 {
			fmt.Fprintf(b, "%s %q drop\n", direction, verificationRelay)
		}
	}
}

func verificationIPv4(raw string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(raw)
	return p, err == nil && p.Bits() == 32 && p.Addr().Is4()
}

func writeVerificationOuter(b *strings.Builder, ep netip.AddrPort, port int, in bool) {
	family := "ip"
	if ep.Addr().Is6() {
		family = "ip6"
	}
	if in {
		fmt.Fprintf(b, "%s saddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
			family, ep.Addr(), ep.Port(), port, nftables.MeshIngressMark)
		return
	}
	fmt.Fprintf(b, "meta mark & %#x == %#x %s daddr %s udp sport %d udp dport %d meta mark set meta mark & %#x accept\n",
		verificationMark, verificationMark, family, ep.Addr(), port, ep.Port(), ^uint32(verificationMark))
}

func writeVerificationEcho(b *strings.Builder, link, remote, local string, in bool) {
	a, aOK := verificationIPv4(remote)
	z, zOK := verificationIPv4(local)
	if !aOK || !zOK {
		return
	}
	direction, kind := "iifname", "echo-request"
	if link == verificationLink {
		kind = "echo-reply"
	}
	if !in {
		direction = "oifname"
		a, z = z, a
		if link == verificationLink {
			kind = "echo-request"
		} else {
			kind = "echo-reply"
		}
	}
	fmt.Fprintf(b, "%s %q ip saddr %s ip daddr %s icmp type %s meta mark set meta mark | %#x accept\n",
		direction, link, a, z, kind, nftables.MeshIngressMark)
}

func writeVerificationRelayClient(b *strings.Builder, transit *agentv1.MeshTransit, local netip.Prefix, in bool) {
	direction := "oifname"
	if in {
		direction = "iifname"
	}
	var peers []string
	for _, raw := range transit.GetForward() {
		if p, ok := verificationIPv4(raw); ok {
			peers = append(peers, p.String())
		}
	}
	if len(peers) == 0 {
		return
	}
	a, z := local.String(), "{ "+strings.Join(peers, ", ")+" }"
	if in {
		a, z = z, a
	}
	for _, ports := range [][2]int{{verificationPort, fleet.Port}, {fleet.Port, verificationPort}} {
		fmt.Fprintf(b, "%s %q ip saddr %s ip daddr %s udp sport %d udp dport %d meta mark set meta mark | %#x accept\n",
			direction, verificationRelay, a, z, ports[0], ports[1], nftables.MeshIngressMark)
	}
}
