// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"net/netip"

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

func legacyRelayEndpoint(relay *spec.FleetMeshMember) string {
	ip, err := netip.ParseAddr(relay.GetOuterAddress())
	if err != nil {
		return ""
	}
	return netip.AddrPortFrom(ip, addresses.TransitPort).String()
}

func relayEndpoint(config *spec.FleetMesh, relay *spec.FleetMeshMember) string {
	for _, path := range config.GetPaths() {
		if path.GetKind() == addresses.PathRelay {
			return cmp.Or(path.GetRelayEndpoint(), legacyRelayEndpoint(relay))
		}
	}
	return legacyRelayEndpoint(relay)
}

func clientRelayEndpoint(config *spec.FleetMesh, relay *spec.FleetMeshMember, client string) string {
	for _, path := range config.GetPaths() {
		if path.GetKind() == addresses.PathRelay && (path.GetFirstServer() == client || path.GetSecondServer() == client) {
			return cmp.Or(path.GetRelayEndpoint(), legacyRelayEndpoint(relay))
		}
	}
	return ""
}

func relayClientEndpoints(config *spec.FleetMesh, relay *spec.FleetMeshMember) map[string]string {
	endpoints := make(map[string]string)
	for _, path := range config.GetPaths() {
		if path.GetKind() == addresses.PathRelay {
			endpoint := cmp.Or(path.GetRelayEndpoint(), legacyRelayEndpoint(relay))
			endpoints[path.GetFirstServer()], endpoints[path.GetSecondServer()] = endpoint, endpoint
		}
	}
	return endpoints
}

func chooseRelayEndpoint(endpoints map[string]string, fallback, a, b string) string {
	left, right := endpoints[a], endpoints[b]
	if left != "" && right != "" && left != right {
		return ""
	}
	return cmp.Or(left, right, fallback)
}

func (s snapshot) transit(member, relay *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember, pool netip.Prefix) *agentv1.MeshTransit {
	supported := s.transitSupported
	if s.config.GetReviewedPaths() {
		// The applied graph already records these transport identities. Await
		// new capability reports without withdrawing the installed client policy.
		supported = func(id string) bool { return !s.paths.connected[id] || s.reports[id].GetSupportsMeshTransit() }
	}
	if relay.GetEndpoint() == "" || !supported(member.GetServerId()) || !supported(relay.GetServerId()) {
		return nil
	}
	var clients []*spec.FleetMeshMember
	clientsByID := map[string]bool{}
	if s.config.GetReviewedPaths() {
		for _, path := range s.config.GetPaths() {
			if path.GetKind() == addresses.PathRelay && members[path.GetFirstServer()] != nil && members[path.GetSecondServer()] != nil {
				clientsByID[path.GetFirstServer()], clientsByID[path.GetSecondServer()] = true, true
			}
		}
	}
	for _, approved := range s.config.GetMembers() {
		p := members[approved.GetServerId()]
		if p != nil && (clientsByID[p.GetServerId()] || !s.config.GetReviewedPaths() && p.GetEndpoint() == "") &&
			len(p.GetTransitPublicKey()) == 32 && supported(p.GetServerId()) {
			clients = append(clients, p)
		}
	}
	if len(clients) < 2 || s.relayNeedsUpdate(s.config, members) {
		return nil
	}
	out := &agentv1.MeshTransit{Address: addresses.TransitAddress(pool, member.GetSlot()).String()}
	switch {
	case member.GetServerId() == relay.GetServerId():
		if s.restrictedRelayUnavailable(s.config, members) {
			return nil
		}
		restricted := restrictedRelay(s.config, members)
		for _, client := range clients {
			peer := transitPeer(client, pool)
			peer.Roaming = true
			if restricted {
				out.RestrictedPeers = append(out.RestrictedPeers, peer)
			} else {
				out.Peers = append(out.Peers, peer)
				out.Forward = append(out.Forward, peer.GetAddress())
			}
		}
		if !restricted {
			return out // the reviewed topology permits every legacy combination
		}
		for _, p := range s.config.GetPaths() {
			a, b := members[p.GetFirstServer()], members[p.GetSecondServer()]
			if p.GetKind() == addresses.PathRelay && a != nil && b != nil && clientsByID[a.GetServerId()] && clientsByID[b.GetServerId()] {
				out.Pairs = append(out.Pairs, &agentv1.MeshTransitPair{
					First: addresses.TransitAddress(pool, a.GetSlot()).String(), Second: addresses.TransitAddress(pool, b.GetSlot()).String(),
				})
			}
		}
	case clientsByID[member.GetServerId()] || !s.config.GetReviewedPaths() && member.GetEndpoint() == "":
		peer := transitPeer(relay, pool)
		outer, err := netip.ParseAddrPort(cmp.Or(clientRelayEndpoint(s.config, relay, member.GetServerId()), relayEndpoint(s.config, relay)))
		if err != nil {
			return nil
		}
		peer.Endpoint = outer.String()
		peer.OuterAddress, peer.KeepAlive = outer.Addr().String(), true
		out.Peers = append(out.Peers, peer)
		// Send all other transport addresses to the relay; it can forward
		// encrypted datagrams only among the approved outbound-only peers.
		for _, other := range clients {
			pair := pairOf(member.GetServerId(), other.GetServerId())
			if other.GetServerId() != member.GetServerId() &&
				(!s.config.GetReviewedPaths() || s.paths.approved[pair].GetKind() == addresses.PathRelay) {
				out.Forward = append(out.Forward, addresses.TransitAddress(pool, other.GetSlot()).String())
			}
		}
	default:
		return nil
	}
	return out
}

func (s snapshot) relayNeedsUpdate(config *spec.FleetMesh, members map[string]*spec.FleetMeshMember) bool {
	id := config.GetRelayServer()
	return s.paths.connected[id] && !s.reports[id].GetSupportsMeshRestrictedPeers() && restrictedRelay(config, members)
}

func (s snapshot) restrictedRelayUnavailable(config *spec.FleetMesh, members map[string]*spec.FleetMeshMember) bool {
	id := config.GetRelayServer()
	return restrictedRelay(config, members) && (!s.paths.connected[id] || !s.reports[id].GetSupportsMeshRestrictedPeers())
}

func restrictedRelay(config *spec.FleetMesh, members map[string]*spec.FleetMeshMember) bool {
	if !config.GetReviewedPaths() {
		return false
	}
	return relayGraphRestricted(config.GetPaths(), members, pathPair{})
}

func relayGraphRestricted(paths []*spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, skip pathPair) bool {
	clients := map[string]bool{}
	pairs := 0
	for _, p := range paths {
		a, b := p.GetFirstServer(), p.GetSecondServer()
		if p.GetKind() == addresses.PathRelay && members[a] != nil && members[b] != nil && pairOf(a, b) != skip {
			clients[a], clients[b] = true, true
			pairs++
		}
	}
	return pairs < len(clients)*(len(clients)-1)/2
}

// A legacy relay can leave a complete graph (or an empty one) in place.
// Narrowing a graph requires a current capability report from the approved relay.
func (s snapshot) relayExitBlocked(pair pathPair, relay *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember) bool {
	return !s.relayCanNarrow(relay) && relayGraphRestricted(s.config.GetPaths(), members, pair)
}

func (s snapshot) relayCanNarrow(relay *spec.FleetMeshMember) bool {
	id := relay.GetServerId()
	report := s.reports[id]
	return s.paths.connected[id] && report.GetSupportsMeshRestrictedPeers() &&
		bytes.Equal(relay.GetPublicKey(), report.GetPublicKey()) && bytes.Equal(relay.GetTransitPublicKey(), report.GetTransitPublicKey())
}
