// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"context"
	"slices"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
)

// EntryProof applies the guard's look and upstream keys to current placement.
// Room may take several paged reads, so return the proof's expiry to the writer.
func (g *Guard) EntryProof(ctx context.Context, server, domain string, routes []fleetingress.Route) time.Time {
	if g.Status == nil || g.Records == nil || g.Records.Addresses == nil || len(routes) == 0 {
		return time.Time{}
	}
	status, at, err := g.Status(ctx, server)
	now := g.now()
	if err != nil || !fresh(at, now) {
		return time.Time{}
	}
	k := lookKey{server: server, domain: domain, family: 4}
	for _, a := range g.Records.Addresses()[server] {
		if a.Unmap().Is4() {
			k.address = a.Unmap()
			break
		}
	}
	if !k.address.IsValid() {
		return time.Time{}
	}
	for i := range routes {
		rt := &routes[i]
		u := upstreamKey{environment: rt.Environment, name: rt.Name, port: rt.Port, fleet: true, kept: rt.Replicas}
		if !slices.ContainsFunc(status.GetUpstreams(), func(v *agentv1.FleetUpstreamStatus) bool { return u.heldBy(v, server) }) {
			return time.Time{}
		}
		k.paths = append(k.paths, rt.Path)
	}
	for _, p := range g.Records.Proofs(domain) {
		if k.heldBy(p, now) {
			if p.At[0].Before(at) {
				at = p.At[0]
			}
			return at.Add(fleetingress.ProvenFor)
		}
	}
	return time.Time{}
}
