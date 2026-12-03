// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetmesh defines the install-wide, revisioned mesh configuration.
package fleetmesh

import (
	"bytes"
	"errors"
	"net/netip"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
)

// Kind and Name identify the install's single mesh record.
const (
	Kind resource.Kind = "fleet.mesh"
	Name string        = "mesh"
)

// Type is the control-plane-only mesh configuration kind.
type Type struct{}

// UsesDefaultBridge reports whether a service gets an implicit Docker bridge.
func UsesDefaultBridge(service *spec.Service) bool {
	app := service.GetApp()
	return app != nil && !app.GetHostNetwork() && len(app.GetNetworks())+len(app.GetExternalNetworks()) == 0
}

// Kind identifies the mesh resource.
func (Type) Kind() resource.Kind { return Kind }

// Level places the mesh on the control plane, at install scope.
func (Type) Level() resource.Level { return resource.LevelOrganization }

// IDPrefix identifies a mesh record in the store.
func (Type) IDPrefix() string { return "mesh" }

// New returns an empty mesh spec.
func (Type) New() proto.Message { return &spec.FleetMesh{} }

// DecidesWhoGetsIn gives the configuration the same admin passkey gate as server access.
func (Type) DecidesWhoGetsIn() {}

// CheckName allows one mesh configuration per installation.
func (Type) CheckName(name string) error {
	if name != Name {
		return errors.New("the fleet has one private network, named mesh")
	}
	return nil
}

// Validate checks address ranges, unique members and explicit links.
func (Type) Validate(m proto.Message) error {
	s := m.(*spec.FleetMesh)
	overlay, pool, err := mesh.Ranges(s.GetOverlay(), s.GetContainerPool())
	if err != nil {
		return err
	}
	slots := map[uint32]bool{}
	servers := map[string]bool{}
	blocks := map[string]netip.Prefix{}
	keys := map[string]bool{}
	for _, member := range s.GetMembers() {
		id, slot, key := member.GetServerId(), member.GetSlot(), member.GetPublicKey()
		if id == "" || slot < 1 || slot > mesh.MaxServers || slots[slot] || servers[id] ||
			len(key) != 32 || bytes.Equal(key, make([]byte, 32)) || keys[string(key)] {
			return errors.New("each mesh server needs its own address and public key. Review the mesh plan again")
		}
		outer, err := netip.ParseAddr(member.GetOuterAddress())
		if (member.GetEndpoint() != "" || member.GetOuterAddress() != "") &&
			(err != nil || !outer.IsGlobalUnicast() || outer.Zone() != "" || outer.Is4In6()) {
			return errors.New("a mesh server has no usable outer address. Set an endpoint override")
		}
		for _, raw := range []string{member.GetEndpoint(), member.GetOverride()} {
			if raw != "" {
				if _, err := mesh.Endpoint(raw); err != nil {
					return err
				}
			}
		}
		servers[id], slots[slot], keys[string(key)] = true, true, true
		_, blocks[id] = mesh.Server(overlay, pool, slot)
	}
	if id := s.GetRelayServer(); id != "" {
		found := false
		for _, member := range s.GetMembers() {
			found = found || member.GetServerId() == id && member.GetEndpoint() != ""
		}
		if !found {
			return errors.New("the relay must be a mesh member with a public UDP endpoint")
		}
	}
	if err := validatePaths(s, servers, overlay, pool); err != nil {
		return err
	}
	if err := validateCandidates(s.GetCandidates(), overlay, pool); err != nil {
		return err
	}

	for server, endpoint := range s.GetEndpointOverrides() {
		if server == "" {
			return errors.New("each mesh endpoint override needs a server")
		}
		if _, err := mesh.Endpoint(endpoint); err != nil {
			return err
		}
		if mesh.EndpointInRanges(endpoint, overlay, pool) {
			return errors.New("use an endpoint outside the mesh address ranges")
		}
	}
	for _, retired := range s.GetRetired() {
		slot := retired.GetSlot()
		if slot == 0 || slot > mesh.MaxServers || slots[slot] || retired.GetGeneration() == 0 {
			return errors.New("a removed server's held slot conflicts with another mesh address")
		}
		slots[slot] = true
	}
	if len(s.GetLinks()) > 256 {
		return errors.New("a mesh takes at most 256 explicit links")
	}
	for _, link := range s.GetLinks() {
		_, first := mesh.NetworkPrefix(link.GetFirstSubnet(), blocks[link.GetFirstServer()])
		_, second := mesh.NetworkPrefix(link.GetSecondSubnet(), blocks[link.GetSecondServer()])
		if !first || !second || link.GetFirstServer() == link.GetSecondServer() ||
			link.GetFirstScope() == "" || link.GetSecondScope() == "" || link.GetFirstScope() == link.GetSecondScope() {
			return errors.New("an explicit link needs two managed subnets in different environments and on different servers")
		}
	}
	return nil
}

func validatePaths(s *spec.FleetMesh, servers map[string]bool, overlay, pool netip.Prefix) error {
	seen := map[[2]string]bool{}
	relayEndpoints := map[string]string{}
	var legacyEndpoint string
	for _, member := range s.GetMembers() {
		if member.GetServerId() == s.GetRelayServer() {
			if ip, err := netip.ParseAddr(member.GetOuterAddress()); err == nil {
				legacyEndpoint = netip.AddrPortFrom(ip, mesh.TransitPort).String()
			}
			break
		}
	}
	for _, path := range s.GetPaths() {
		a, b := path.GetFirstServer(), path.GetSecondServer()
		pair := [2]string{a, b}
		if !s.GetReviewedPaths() || !servers[a] || !servers[b] || a >= b || seen[pair] {
			return errors.New("each private path needs two different fleet members and one reviewed entry")
		}
		seen[pair] = true
		first, second, kind := path.GetFirstEndpoint(), path.GetSecondEndpoint(), path.GetKind()
		if kind == mesh.PathRelay {
			if relay := s.GetRelayServer(); relay == "" || relay == a || relay == b || first != "" || second != "" {
				return errors.New("a relayed pair needs a third server as its relay")
			}
			endpoint := path.GetRelayEndpoint()
			if endpoint == "" {
				endpoint = legacyEndpoint
			}
			ep, err := mesh.Endpoint(endpoint)
			if err != nil || ep.Port() != mesh.TransitPort || mesh.EndpointInRanges(endpoint, overlay, pool) ||
				relayEndpoints[a] != "" && relayEndpoints[a] != endpoint || relayEndpoints[b] != "" && relayEndpoints[b] != endpoint {
				return errors.New("each relay client needs one UDP relay endpoint outside the mesh ranges. Review the mesh plan again")
			}
			relayEndpoints[a], relayEndpoints[b] = endpoint, endpoint
			continue
		}
		if first == "" && second == "" || path.GetRelayEndpoint() != "" {
			return errors.New("a private path needs a reachable endpoint")
		}
		for _, raw := range []string{first, second} {
			if raw == "" {
				continue
			}
			ep, err := mesh.Endpoint(raw)
			if err != nil || mesh.EndpointInRanges(raw, overlay, pool) {
				return errors.New("use a private network endpoint outside its reserved mesh ranges")
			}
			switch kind {
			case mesh.PathIPv4:
				if ep.Addr().Is4() {
					continue
				}
			case mesh.PathIPv6:
				if ep.Addr().Is6() {
					continue
				}
			case mesh.PathTailscale:
				if mesh.IsTailscaleAddress(ep.Addr()) && ep.Port() == mesh.Port {
					continue
				}
			case mesh.PathLegacy:
				continue
			}
			return errors.New("a private network endpoint must match its path type")
		}
	}
	return nil
}

// ActsElsewhere describes an irreversible replacement of an agent's key.
func (Type) ActsElsewhere(current, desired proto.Message) string {
	before, _ := current.(*spec.FleetMesh)
	after, _ := desired.(*spec.FleetMesh)
	keys := make(map[string][]byte, len(before.GetMembers()))
	for _, member := range before.GetMembers() {
		keys[member.GetServerId()] = member.GetPublicKey()
	}
	for _, member := range after.GetMembers() {
		if key, ok := keys[member.GetServerId()]; ok && !bytes.Equal(key, member.GetPublicKey()) {
			return "The agent discards its previous WireGuard key. Review a new mesh plan to rotate again."
		}
	}
	return ""
}

func validateCandidates(rows []*spec.FleetMeshCandidate, overlay, pool netip.Prefix) error {
	counts := map[string]int{}
	seen := map[[3]string]bool{}
	for _, row := range rows {
		id, kind, address := row.GetServerId(), row.GetKind(), row.GetEndpoint()
		counts[id]++
		key := [3]string{id, kind, address}
		ep, err := mesh.Endpoint(address)
		if id == "" || err != nil || seen[key] || counts[id] > mesh.MaxProbeCandidates ||
			mesh.EndpointInRanges(address, overlay, pool) {
			return errors.New("a private network probe candidate is invalid or repeated. Review the advertised endpoints again")
		}
		seen[key] = true
		valid := false
		switch kind {
		case mesh.PathIPv4:
			valid = ep.Addr().Is4() && ep.Port() == mesh.Port
		case mesh.PathIPv6:
			valid = ep.Addr().Is6() && ep.Port() == mesh.Port
		case mesh.PathTailscale:
			valid = mesh.IsTailscaleAddress(ep.Addr()) && ep.Port() == mesh.Port
		case mesh.PathRelay:
			valid = ep.Port() == mesh.TransitPort
		}
		if !valid {
			return errors.New("a private network probe candidate does not match its path type. Review the advertised endpoints again")
		}
	}
	return nil
}
