// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"net/netip"
	"slices"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	addresses "github.com/dockwell/dockwell/internal/mesh"
)

func relayPair(a, b, relay *spec.FleetMeshMember) bool {
	return a != nil && b != nil && relay.GetEndpoint() != "" &&
		a.GetEndpoint() == "" && b.GetEndpoint() == "" && !bytes.Equal(a.GetPublicKey(), b.GetPublicKey())
}

func (s snapshot) relayCandidate(members []*spec.FleetMeshMember, id string) *spec.FleetMeshMember {
	for _, member := range members {
		if member.GetServerId() == id && member.GetEndpoint() != "" &&
			s.transitSupported(id) && len(member.GetTransitPublicKey()) == 32 {
			return member
		}
	}
	return nil
}

func (s snapshot) pickRelay(pending []*spec.FleetMeshMember) *spec.FleetMeshMember {
	outbound := 0
	for _, member := range pending {
		if member.GetEndpoint() == "" && s.transitSupported(member.GetServerId()) {
			outbound++
		}
	}
	if outbound < 2 {
		return nil
	}
	order := slices.Clone(pending)
	slices.SortFunc(order, func(a, b *spec.FleetMeshMember) int {
		return cmp.Or(cmp.Compare(s.server(a.GetServerId()).GetName(), s.server(b.GetServerId()).GetName()),
			cmp.Compare(a.GetServerId(), b.GetServerId()))
	})
	for _, member := range order {
		if candidate := s.relayCandidate(pending, member.GetServerId()); candidate != nil {
			return candidate
		}
	}
	return nil
}

func (s snapshot) canRelay(a, b, relay *spec.FleetMeshMember) bool {
	return relayPair(a, b, relay) && len(a.GetTransitPublicKey()) == 32 && len(b.GetTransitPublicKey()) == 32 &&
		s.transitSupported(a.GetServerId()) && s.transitSupported(b.GetServerId()) && s.transitSupported(relay.GetServerId())
}

func (s snapshot) transitSupported(server string) bool {
	report := s.reports[server]
	if report == nil {
		// A disconnected member keeps its last policy. Its capability was
		// checked when it entered the transit topology.
		return s.transitCapable[server]
	}
	return report.GetSupportsMeshTransit()
}

func transitPeer(member *spec.FleetMeshMember, pool netip.Prefix) *agentv1.MeshPeer {
	return &agentv1.MeshPeer{
		ServerId: member.GetServerId(), PublicKey: member.GetTransitPublicKey(),
		Address: addresses.TransitAddress(pool, member.GetSlot()).String(),
	}
}

func (s snapshot) transit(member, relay *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember, pool netip.Prefix) *agentv1.MeshTransit {
	if relay.GetEndpoint() == "" || !s.transitSupported(member.GetServerId()) || !s.transitSupported(relay.GetServerId()) {
		return nil
	}
	var clients []*spec.FleetMeshMember
	for _, approved := range s.config.GetMembers() {
		p := members[approved.GetServerId()]
		if p != nil && p.GetEndpoint() == "" && len(p.GetTransitPublicKey()) == 32 && s.transitSupported(p.GetServerId()) {
			clients = append(clients, p)
		}
	}
	if len(clients) < 2 {
		return nil
	}
	out := &agentv1.MeshTransit{Address: addresses.TransitAddress(pool, member.GetSlot()).String()}
	switch {
	case member.GetServerId() == relay.GetServerId():
		for _, client := range clients {
			peer := transitPeer(client, pool)
			out.Forward = append(out.Forward, peer.GetAddress())
			peer.Roaming = true
			out.Peers = append(out.Peers, peer)
		}
	case member.GetEndpoint() == "":
		peer := transitPeer(relay, pool)
		outer, err := netip.ParseAddr(relay.GetOuterAddress())
		if err != nil {
			return nil
		}
		peer.Endpoint = netip.AddrPortFrom(outer, addresses.TransitPort).String()
		peer.OuterAddress, peer.KeepAlive = outer.String(), true
		out.Peers = append(out.Peers, peer)
		// Send all other transport addresses to the relay; it can forward
		// encrypted datagrams only among the approved outbound-only peers.
		for _, other := range clients {
			if other.GetServerId() != member.GetServerId() {
				out.Forward = append(out.Forward, addresses.TransitAddress(pool, other.GetSlot()).String())
			}
		}
	default:
		return nil
	}
	return out
}
