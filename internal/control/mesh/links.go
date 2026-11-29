// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"fmt"
	"slices"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/revision"
)

func (s snapshot) editLink(req *v1.PlanServerMeshRequest) ([]*spec.FleetMeshLink, string, error) {
	links := slices.Clone(s.config.GetLinks())
	a, b := req.GetLinkFrom(), req.GetLinkTo()
	if a == "" && b == "" && !req.GetRemoveLink() {
		return links, "", nil
	}
	if a == "" || b == "" || a == b {
		return nil, "", fault.New(revision.ErrInvalid, "choose two different managed subnets")
	}
	if a > b {
		a, b = b, a
	}
	i := slices.IndexFunc(links, func(l *spec.FleetMeshLink) bool { return l.GetFirstSubnet() == a && l.GetSecondSubnet() == b })
	if req.GetRemoveLink() {
		if i < 0 {
			return nil, "", fault.New(revision.ErrInvalid, "there's no explicit link between these subnets")
		}
		note := fmt.Sprintf("Remove the private link between %s and %s", s.subnetWords(a, links[i].GetFirstScope()), s.subnetWords(b, links[i].GetSecondScope()))
		return slices.Delete(links, i, i+1), note, nil
	}
	if i >= 0 {
		return nil, "", fault.New(revision.ErrInvalid, "these subnets already have an explicit link")
	}
	first, firstScope := s.networkAt(a)
	second, secondScope := s.networkAt(b)
	fleet := s.membersInFleet()
	connected := canPair(fleet[first], fleet[second]) || s.canRelay(fleet[first], fleet[second], fleet[s.config.GetRelayServer()])
	if first == "" || second == "" || first == second || !connected {
		return nil, "", fault.New(revision.ErrInvalid, "choose two managed subnets on connected mesh peers")
	}
	if firstScope == secondScope {
		return nil, "", fault.New(revision.ErrInvalid, "these subnets already share an environment and can reach each other")
	}
	if len(links) >= 256 {
		return nil, "", fault.New(revision.ErrInvalid, "the mesh has 256 explicit links. Remove an unused link before adding another")
	}
	links = append(links, &spec.FleetMeshLink{
		FirstServer: first, FirstScope: firstScope, FirstSubnet: a,
		SecondServer: second, SecondScope: secondScope, SecondSubnet: b,
	})
	return links, fmt.Sprintf("Allow containers in %s and %s to reach each other over the private network", s.subnetWords(a, firstScope), s.subnetWords(b, secondScope)), nil
}

func (s snapshot) networkAt(subnet string) (server, scope string) {
	for id, rows := range s.networks {
		for _, row := range rows {
			if row.GetSubnet() == subnet {
				return id, row.GetScope()
			}
		}
	}
	return "", ""
}

// A saved link also binds to the server and environment. A recycled server
// slot or a missing network cannot silently grant another subnet access.
func (s snapshot) peerLinks(local, remote string) []*agentv1.MeshLink {
	var out []*agentv1.MeshLink
	for _, link := range s.config.GetLinks() {
		a, b := link.GetFirstServer(), link.GetSecondServer()
		as, bs := link.GetFirstSubnet(), link.GetSecondSubnet()
		ae, be := link.GetFirstScope(), link.GetSecondScope()
		if a == remote && b == local {
			a, b, as, bs, ae, be = b, a, bs, as, be, ae
		}
		if a != local || b != remote || !slices.ContainsFunc(s.networks[a], meshNetworkEquals(as, ae)) ||
			!slices.ContainsFunc(s.networks[b], meshNetworkEquals(bs, be)) {
			continue
		}
		out = append(out, &agentv1.MeshLink{LocalSubnet: as, LocalScope: ae, RemoteSubnet: bs, RemoteScope: be})
	}
	return out
}

func meshNetworkEquals(subnet, scope string) func(*agentv1.MeshNetwork) bool {
	return func(n *agentv1.MeshNetwork) bool { return n.GetSubnet() == subnet && n.GetScope() == scope }
}
