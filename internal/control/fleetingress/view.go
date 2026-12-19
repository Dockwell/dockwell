// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"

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

// Standing says whether a server serves a domain, as its DNS records follow it.
func (v *View) Standing(server, domain string) (healthy, known bool) {
	if v == nil || v.Records == nil {
		return false, false
	}
	return v.Records.Standing(server, domain)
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
