// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"crypto/sha256"
	"net/netip"
	"slices"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// Path kinds, probe outcomes and transport limits shared by agents and control.
const (
	PathIPv4      = "public_ipv4"
	PathIPv6      = "public_ipv6"
	PathTailscale = "tailscale"
	PathRelay     = "relay"
	PathLegacy    = "legacy"

	ProbePassed     = "passed"
	ProbeNoAnswer   = "no_answer"
	ProbeRefused    = "refused"
	ProbeNoRoute    = "no_route"
	ProbeNoAddress  = "no_address"
	ProbeNotChecked = "not_checked"

	ProbePort = 51825 // local nft redirect, never an outer endpoint
	// ShadowZone is the conntrack zone that carries a recovery proof's outer
	// packets beside production's identical tuple (#1031).
	ShadowZone         = 51826
	TailscaleMTU       = 1220 // 1280 minus IPv4 WireGuard overhead
	ProbeLifetime      = 2 * time.Minute
	ProbeFreshness     = 75 * time.Second
	PathEchoInterval   = 4 * time.Second
	MaxTailscaleIPs    = 2
	MaxProbeCandidates = 5
	ProbeBatchSize     = 96
)

const (
	// PathMTUIPv4 reserves IPv4, UDP and WireGuard headers on a 1500-byte link.
	PathMTUIPv4 = 1500 - 60
	// PathMTUIPv6 reserves the IPv6, UDP and WireGuard headers.
	PathMTUIPv6 = 1500 - 80
	// PathMTURelay reserves the inner IPv4 and WireGuard headers in the 1400-byte relay link.
	PathMTURelay = TransitMTU - 60

	// PathFailed records replacement of a confirmed failed transport.
	PathFailed = "active_path_failed"
	// PathReviewedFallback records an operator-reviewed switch off a failed path.
	PathReviewedFallback = "reviewed_fallback"
	// PathRecovered records return to a preferred transport.
	PathRecovered = "preferred_path_recovered"
	// PathRelayMoved records a reviewed endpoint change for the same relay.
	PathRelayMoved = "relay_endpoint_changed"
	// PathRestored records a return to the prior reviewed selection.
	PathRestored = "reviewed_path_restored"
	// PathReturned records an automatic return to a preferred transport after
	// a shadow tunnel proved it (#1031).
	PathReturned = "preferred_path_returned"
	// PathRelayReturned records an automatic move of a relay group to another
	// approved relay address after a shadow tunnel proved every leg (#1031).
	PathRelayReturned = "relay_endpoint_returned"
)

// AutomaticReturn says whether a switch moved a working path on its own.
func AutomaticReturn(path *spec.FleetMeshPath) bool {
	return path.GetSwitchReason() == PathReturned || path.GetSwitchReason() == PathRelayReturned
}

// RecoveryCeiling is the IP size of each shadow echo: the candidate's
// ceiling, or the relay link's for a relay leg.
func RecoveryCeiling(kind string) uint32 {
	if kind == PathRelay {
		return TransitMTU
	}
	return PathMTU(kind)
}

// RelayIdentity binds an authorized historical address to its relay and key.
func RelayIdentity(relay *spec.FleetMeshMember) []byte {
	if relay.GetServerId() == "" || len(relay.GetTransitPublicKey()) != 32 {
		return nil
	}
	raw := append([]byte(relay.GetServerId()), relay.GetTransitPublicKey()...)
	key := sha256.Sum256(raw)
	return key[:]
}

// PreviousPath returns the previous selection only while its relay is still authorized.
func PreviousPath(live *spec.FleetMeshPath, relay *spec.FleetMeshMember) *spec.FleetMeshPath {
	prev := live.GetPrevious()
	if prev.GetKind() == PathRelay {
		id := RelayIdentity(relay)
		if len(id) == 0 || !bytes.Equal(id, live.GetPreviousRelayIdentity()) {
			return nil
		}
	}
	return prev
}

// PathProbePayload is the outer UDP payload for a full-size WireGuard packet.
func PathProbePayload(kind string) uint32 {
	if kind == PathRelay {
		return TransitMTU + 32
	}
	if mtu := PathMTU(kind); mtu != 0 {
		return mtu + 32
	}
	return 0
}

// PathMTU gives the route ceiling for an approved transport. Legacy policies
// retain their interface-wide defaults until both agents advertise support.
func PathMTU(kind string) uint32 {
	switch kind {
	case PathIPv4:
		return PathMTUIPv4
	case PathIPv6:
		return PathMTUIPv6
	case PathTailscale:
		return TailscaleMTU
	case PathRelay:
		return PathMTURelay
	default:
		return 0
	}
}

var tailnetRange = netip.MustParsePrefix("100.64.0.0/10")

// IsTailscaleAddress checks the IPv4 range used by the tailscale0 candidate.
func IsTailscaleAddress(ip netip.Addr) bool { return tailnetRange.Contains(ip) }

// ReviewedPath returns the reviewed pair record, in either direction.
func ReviewedPath(config *spec.FleetMesh, a, b string) *spec.FleetMeshPath {
	first, second := a, b
	if first > second {
		first, second = second, first
	}
	for _, path := range config.GetPaths() {
		if path.GetFirstServer() == first && path.GetSecondServer() == second {
			return path
		}
	}
	return nil
}

// PathEndpoint returns the endpoint at the named end of a reviewed path.
func PathEndpoint(path *spec.FleetMeshPath, server string) string {
	if server == path.GetFirstServer() {
		return path.GetFirstEndpoint()
	}
	if server == path.GetSecondServer() {
		return path.GetSecondEndpoint()
	}
	return ""
}

// PathDestinationApproved checks the destinations covered by the last review.
func PathDestinationApproved(config *spec.FleetMesh, server, kind, endpoint string) bool {
	if endpoint == "" {
		return false
	}
	ep, err := Endpoint(endpoint)
	if err != nil {
		return false
	}
	override, _ := Endpoint(config.GetEndpointOverrides()[server])
	if ep == override {
		return true
	}
	if slices.ContainsFunc(config.GetCandidates(), func(candidate *spec.FleetMeshCandidate) bool {
		return candidate.GetServerId() == server && candidate.GetKind() == kind && candidate.GetEndpoint() == endpoint
	}) {
		return true
	}
	for _, member := range config.GetMembers() {
		if member.GetServerId() != server {
			continue
		}
		if kind == PathRelay && server == config.GetRelayServer() && ep.Port() == TransitPort && ep.Addr().String() == member.GetOuterAddress() {
			return true
		}
		if endpoint == member.GetEndpoint() && ((kind == PathIPv4 && ep.Addr().Is4()) || (kind == PathIPv6 && ep.Addr().Is6())) {
			return true
		}
	}
	return false
}
