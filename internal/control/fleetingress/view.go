// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

// View is what a domain's traffic path reads of fleet ingress (ADR 0120).
type View struct {
	AnswersChallenges func(string) bool
	Owner             *OwnerDNS
	Keeper            *Keeper
	Records           *Records
	Servers           func() []*dockwellv1.Server
	Health            Health
	// Statuses caches each server's fleet status for every reader (ADR 0144);
	// nil asks the agent on every call.
	Statuses *StatusCache
	// Reading reads a domain's public DNS for a trace and owner-kept records
	// (ADR 0144); nil reads none.
	Reading *PublicReading
	// Serving, when set, says in Records' place whether a server serves a
	// domain, as a test's stand-in for the record keeper's looks.
	Serving func(server, domain string) (healthy, known bool)
	// ServingFamily, when set, says it per address family, in Records' place.
	ServingFamily func(server, domain string, family Family) (healthy, known bool)
}

// MeshRunning says which servers' private network runs.
func (v *View) MeshRunning() map[string]bool {
	out := map[string]bool{}
	if v == nil || v.Keeper == nil || v.Keeper.Mesh == nil {
		return out
	}
	for id, m := range v.Keeper.Mesh.Members() {
		out[id] = m.Running && m.Address.IsValid()
	}
	return out
}

// Status asks a server's agent how its fleet routes' replicas are.
func (v *View) Status(ctx context.Context, server string) (*agentv1.FleetStatusResult, error) {
	if v == nil || v.Keeper == nil || v.Keeper.Agents == nil {
		return nil, errors.New("fleet ingress isn't running here")
	}
	b, ok := v.Keeper.Agents.Balancer(server)
	if !ok || !b.BalancesFleet() {
		return nil, errors.New("the server's agent doesn't balance fleet routes")
	}
	return b.FleetStatus(ctx)
}

// CachedStatus is a server's fleet status through the cache, with when it was
// read. Without a cache it asks the agent now.
func (v *View) CachedStatus(ctx context.Context, server string) Status {
	if v != nil && v.Statuses != nil {
		if v.Servers != nil {
			// A server that left the fleet leaves the cache.
			var ids []string
			for _, s := range v.Servers() {
				ids = append(ids, s.GetId())
			}
			v.Statuses.Keep(ids)
		}
		return v.Statuses.Get(ctx, server)
	}
	res, err := v.Status(ctx, server)
	if err != nil {
		return Status{Err: err}
	}
	return Status{Result: res, ReadAt: time.Now()}
}

// AdmittedStatus is CachedStatus for a caller that may be refused new work; see
// StatusCache.Admitted.
func (v *View) AdmittedStatus(ctx context.Context, server string, admit func() bool) (Status, bool) {
	if v != nil && v.Statuses != nil {
		return v.Statuses.Admitted(ctx, server, admit)
	}
	if admit != nil && !admit() {
		return Status{}, true
	}
	return v.CachedStatus(ctx, server), false
}

// PeekStatus is a server's fleet status as the cache has it, asking nobody, and
// whether a read now would be served from the cache.
func (v *View) PeekStatus(server string) (Status, bool) {
	if v == nil || v.Statuses == nil {
		return Status{}, false
	}
	return v.Statuses.Peek(server), v.Statuses.Fresh(server)
}

// Standing says whether a server serves a domain, as its DNS records follow it.
func (v *View) Standing(server, domain string) (healthy, known bool) {
	if v != nil && v.ServingFamily != nil {
		healthy = true
		for _, f := range []Family{IPv4, IPv6} {
			if h, k := v.ServingFamily(server, domain, f); k {
				healthy, known = healthy && h, true
			}
		}
		return healthy && known, known
	}
	if v != nil && v.Serving != nil {
		return v.Serving(server, domain)
	}
	if v == nil || v.Records == nil {
		return false, false
	}
	return v.Records.Standing(server, domain)
}

// FamilyStanding says whether a server serves a domain at its address of one
// family, as that family's records follow it.
func (v *View) FamilyStanding(server, domain string, family Family) (healthy, known bool) {
	if v != nil && v.ServingFamily != nil {
		return v.ServingFamily(server, domain, family)
	}
	if v != nil && v.Serving != nil {
		return v.Serving(server, domain)
	}
	if v == nil || v.Records == nil {
		return false, false
	}
	return v.Records.FamilyStanding(server, domain, family)
}

// ShownAt is when a server was last shown to serve a domain over family, for
// the fleet guard's evidence on Traffic path (ADR 0147).
func (v *View) ShownAt(server, domain string, family Family) (time.Time, bool) {
	if v == nil || v.Records == nil {
		return time.Time{}, false
	}
	return v.Records.ShownAt(server, domain, family)
}

// IPv6Unchecked says the control server checks no server's IPv6 address, as it
// can't reach IPv6, so AAAA records follow the IPv4 check.
func (v *View) IPv6Unchecked() bool {
	return v != nil && v.Records != nil && v.Records.IPv6Unchecked()
}

// Replica is how a service is on a server.
func (v *View) Replica(ref resource.Ref, server string) dockwellv1.HealthState {
	if v == nil || v.Health == nil {
		return dockwellv1.HealthState_HEALTH_STATE_UNKNOWN
	}
	return v.Health.Replica(ref, server)
}

// Addresses are a replica's containers that serve, by their private address.
func (v *View) Addresses(r Replica) []Address {
	if v == nil || v.Health == nil {
		return nil
	}
	return v.Health.Addresses(resource.Ref{Kind: "service", Scope: r.Environment, Name: r.Service}, r.Server)
}

// LinkHold is how fleet ingress holds a replica for its link to a database on
// another server, as the keeper last read the fleet (ADR 0134).
func (v *View) LinkHold(r Replica) (LinkHold, bool) {
	if v == nil || v.Keeper == nil {
		return LinkHold{}, false
	}
	h, ok := v.Keeper.LinkHolds()[r]
	return h, ok
}
