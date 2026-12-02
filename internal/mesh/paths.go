// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"net/netip"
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

	ProbePort          = 51825 // local nft redirect, never an outer endpoint
	TailscaleMTU       = 1220  // 1280 minus IPv4 WireGuard overhead
	ProbeLifetime      = 2 * time.Minute
	ProbeFreshness     = 75 * time.Second
	MaxTailscaleIPs    = 2
	MaxProbeCandidates = 5
	ProbeBatchSize     = 96
)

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
