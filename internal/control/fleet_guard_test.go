// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource/route"
)

// The control plane wires the fleet guard into the engine (ADR 0147): with both
// servers' records live at Cloudflare and no agent's fleet status showing either
// reaches a replica, taking one off the domain plans as refused, and applying it
// without the plan's code is refused, saying how to stop serving anyway.
func TestTheControlPlaneGuardsFleetDomains(t *testing.T) {
	withFleetGuard(t)
	ms := newDNSMoveStand(t)
	const domain, name = "guarded.example.com", "guarded"
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: []string{ms.server},
	}
	ch := propose(t, ms.person, "Take move-2 off "+domain, edit)
	if !ch.GetPlan().GetFleetOutage() {
		t.Fatalf("taking move-2 off %s with nothing shown to serve it planned as fine: %v", domain, ch.GetPlan().GetNotes())
	}
	err := ms.applyWithPasskey(t, ch)
	if err == nil || !strings.Contains(err.Error(), "Stop serving anyway") {
		t.Fatalf("a refused plan applied without its code: %v", err)
	}
}
