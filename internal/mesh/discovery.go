// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"slices"
	"strings"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

const (
	// DNSZone is the private suffix exclusively used by Dockwell.
	DNSZone = "dockwell.internal"
	// DNSPort is the agent listener's port after bridge-local DNS translation.
	DNSPort = 1053
	// DNSTTL is the lifetime of a private address in a caller's cache.
	DNSTTL = 5 * time.Second
)

// DNSName is a service's name within the calling environment.
func DNSName(service, environment string) string {
	return service + "." + environment + "." + DNSZone
}

// LinkedDNSName names the project as well, for callers on explicitly linked bridges.
func LinkedDNSName(service, environment, project string) string {
	return strings.Join([]string{service, environment, project, DNSZone}, ".")
}

// OwnsDNSName reports whether this absolute name belongs to Dockwell's zone.
func OwnsDNSName(name string) bool {
	return name == DNSZone+"." || strings.HasSuffix(name, "."+DNSZone+".")
}

// RecordsForReplica projects one validated replica into the receiving server's
// DNS view. The short name stays in its own environment.
func RecordsForReplica(server, service, environment, project, address string, remote *agentv1.MeshNetwork,
	local []*agentv1.MeshNetwork, links []*agentv1.MeshLink,
) []*agentv1.MeshDNSRecord {
	var sources, localSources []string
	for _, network := range local {
		same := network.GetScope() == remote.GetScope()
		if same {
			localSources = append(localSources, network.GetSubnet())
		}
		if same || slices.ContainsFunc(links, func(link *agentv1.MeshLink) bool {
			return link.GetLocalSubnet() == network.GetSubnet() && link.GetLocalScope() == network.GetScope() &&
				link.GetRemoteSubnet() == remote.GetSubnet() && link.GetRemoteScope() == remote.GetScope()
		}) {
			sources = append(sources, network.GetSubnet())
		}
	}
	var out []*agentv1.MeshDNSRecord
	if len(sources) > 0 {
		out = append(out, &agentv1.MeshDNSRecord{Name: LinkedDNSName(service, environment, project), ServerId: server, Address: address, Sources: sources})
	}
	if len(localSources) > 0 {
		out = append(out, &agentv1.MeshDNSRecord{Name: DNSName(service, environment), ServerId: server, Address: address, Sources: localSources})
	}
	return out
}
