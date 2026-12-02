// SPDX-License-Identifier: AGPL-3.0-only

// Package mesh defines the addressing shared between the agent and control plane.
package mesh

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// Mesh interface, transport and address layout.
const (
	Interface      = "dockwell-mesh"
	InterfaceAlias = "dockwell/fleet-mesh"
	Port           = 51820
	BuildPort      = 51823
	VolumePort     = 51824
	MTU            = 1380
	DefaultOverlay = "10.111.255.0/24"
	DefaultPool    = "10.112.0.0/12"
	MaxServers     = 250
	BlockBits      = 20
	NetworkBits    = 26
)

var linkPool = netip.MustParsePrefix("10.233.0.0/16")

// LocalFleetRange is used only by a server's own ingress. Link allocation
// leaves these eight /29s available and the agent checks existing bridges.
var LocalFleetRange = netip.MustParsePrefix("10.233.255.192/26")

// Ranges accepts canonical private IPv4 prefixes with enough room for the fleet.
func Ranges(overlay, pool string) (netip.Prefix, netip.Prefix, error) {
	host, err := privatePrefix(overlay, 24)
	if err != nil {
		return netip.Prefix{}, netip.Prefix{}, errors.New("use a private IPv4 /24 for server addresses")
	}
	containers, err := privatePrefix(pool, 12)
	if err != nil {
		return netip.Prefix{}, netip.Prefix{}, errors.New("use a private IPv4 /12 for container addresses")
	}
	if host.Overlaps(containers) || host.Overlaps(linkPool) || containers.Overlaps(linkPool) {
		return netip.Prefix{}, netip.Prefix{}, errors.New("the mesh ranges overlap each other or Dockwell's link networks. Choose distinct ranges")
	}
	return host, containers, nil
}

func privatePrefix(s string, bits int) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil || p.Bits() != bits || p != p.Masked() || !p.Addr().Is4() || !p.Addr().IsPrivate() {
		return netip.Prefix{}, errors.New("invalid private IPv4 prefix")
	}
	last := add(p.Addr(), 1<<(32-bits)-1)
	if !last.IsPrivate() {
		return netip.Prefix{}, errors.New("prefix crosses the private address range")
	}
	return p, nil
}

// Server returns the server address and container block for a stable slot (1–250).
func Server(overlay, pool netip.Prefix, slot uint32) (netip.Prefix, netip.Prefix) {
	return netip.PrefixFrom(add(overlay.Addr(), slot), 32),
		netip.PrefixFrom(add(pool.Addr(), (slot-1)<<(32-BlockBits)), BlockBits)
}

// Network returns one of the 64 network subnets in a server's block.
func Network(block netip.Prefix, slot uint32) netip.Prefix {
	return netip.PrefixFrom(add(block.Addr(), slot<<(32-NetworkBits)), NetworkBits)
}

// FleetRange reserves the upper /26 of a reviewed server block for replica
// addresses. An existing bridge lease there takes precedence until it is freed.
func FleetRange(block netip.Prefix) netip.Prefix {
	if !block.IsValid() || !block.Addr().Is4() || block.Bits() != BlockBits {
		return netip.Prefix{}
	}
	return Network(block, (1<<(NetworkBits-BlockBits))-1)
}

// FleetAddress returns the reviewed service slot in a reserved /26.
func FleetAddress(block netip.Prefix, slot uint32) netip.Addr {
	if !block.IsValid() || !block.Addr().Is4() || block.Bits() != NetworkBits || slot == 0 || slot >= 63 {
		return netip.Addr{}
	}
	return add(block.Addr(), slot)
}

func add(addr netip.Addr, offset uint32) netip.Addr {
	raw := addr.As4()
	binary.BigEndian.PutUint32(raw[:], binary.BigEndian.Uint32(raw[:])+offset)
	return netip.AddrFrom4(raw)
}

// Endpoint accepts a numeric unicast IP and port. DNS changes require a plan.
func Endpoint(s string) (netip.AddrPort, error) {
	p, err := netip.ParseAddrPort(s)
	if err != nil || p.Port() == 0 || p.Addr().Zone() != "" || p.Addr().Is4In6() || !p.Addr().IsGlobalUnicast() {
		return netip.AddrPort{}, errors.New("enter an IP address and UDP port, such as 192.0.2.10:51820")
	}
	return p, nil
}

// NetworkPrefix accepts only a configured network slice within a server block.
func NetworkPrefix(s string, block netip.Prefix) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(s)
	return p, err == nil && p == p.Masked() && p.Bits() == NetworkBits && p.Addr().Is4() && block.Contains(p.Addr())
}

// TransitAddress uses an unassigned block of the reviewed container pool.
func TransitAddress(pool netip.Prefix, slot uint32) netip.Prefix {
	return netip.PrefixFrom(add(pool.Addr(), MaxServers<<(32-BlockBits)|slot), 32)
}

// VerificationAddress allocates disjoint temporary WireGuard addresses for
// the echo initiator, echo responder and relay transit.
func VerificationAddress(pool netip.Prefix, slot, role uint32) netip.Prefix {
	offset := uint32(MaxServers+2)<<(32-BlockBits) + role*256
	return netip.PrefixFrom(add(pool.Addr(), offset+slot), 32)
}

// Roles select disjoint address ranges within the temporary verification block.
const (
	VerificationSource uint32 = iota
	VerificationDestination
	VerificationTransit
)

// DNSAddress reserves resolver destinations in the block after relay transit.
// Slot zero goes to Dockwell. Slots one and two reach host loopback resolvers.
func DNSAddress(bridge netip.Prefix, slot uint32) netip.Addr {
	pool := netip.PrefixFrom(bridge.Addr(), 12).Masked()
	return add(pool.Addr(), (MaxServers+1)<<(32-BlockBits)+slot+1)
}

// Transit interface, transport port and tunnel MTUs.
const (
	TransitInterface = "dockwell-relay"
	TransitAlias     = "dockwell/fleet-mesh-transit"
	TransitPort      = 51821
	TransitMTU       = 1400
	RelayedMTU       = TransitMTU - 64
)

// CanPair reports whether two members have a direct WireGuard path to each other.
func CanPair(a, b *spec.FleetMeshMember) bool {
	if a == nil || b == nil || bytes.Equal(a.GetPublicKey(), b.GetPublicKey()) || a.GetEndpoint() == "" && b.GetEndpoint() == "" {
		return false
	}
	if a.GetEndpoint() == "" || b.GetEndpoint() == "" {
		return true
	}
	x, _ := netip.ParseAddr(a.GetOuterAddress())
	y, _ := netip.ParseAddr(b.GetOuterAddress())
	return x.IsValid() && y.IsValid() && x.Is4() == y.Is4()
}
