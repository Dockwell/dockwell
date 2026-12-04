// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// What a plan does to the fleet is read from what it does: a host step, a removal,
// a move or rebalance, a domain's fleet ingress turned on or off, or the private
// network; an ordinary route or service edit, a fleet route's included, is none of
// the fleet's (ADR 0130).
func TestFleetOfReadsWhatAPlanDoes(t *testing.T) {
	route := func(changes ...resource.Change) ResourcePlan {
		return ResourcePlan{Ref: resource.Ref{Kind: "route", Scope: "env_1", Name: "shop-www"}, Changes: changes}
	}
	key := func(op resource.Op) resource.Change {
		return resource.Change{Path: "fleet.sign_in_key_fingerprint", Op: op, From: "", To: "SHA256:ab"}
	}
	service := ResourcePlan{Ref: resource.Ref{Kind: "service", Scope: "env_1", Name: "web"}, Changes: []resource.Change{{Path: "image", Op: resource.OpModified}}}
	for _, c := range []struct {
		name string
		plan Plan
		want string
	}{
		{"fleet ingress on", Plan{Resources: []ResourcePlan{route(key(resource.OpAdded))}}, store.FleetDomain},
		{"fleet ingress off", Plan{Resources: []ResourcePlan{route(key(resource.OpRemoved))}}, store.FleetDomain},
		{"fleet mode on, without a key", Plan{Resources: []ResourcePlan{{Ref: resource.Ref{Kind: "route", Scope: "env_1", Name: "www"}, FleetIngress: "on"}}}, store.FleetDomain},
		{"fleet mode off, without a key", Plan{Resources: []ResourcePlan{{Ref: resource.Ref{Kind: "route", Scope: "env_1", Name: "www"}, FleetIngress: "off"}}}, store.FleetDomain},
		{"an address slot given", Plan{Resources: []ResourcePlan{route(resource.Change{Path: "fleet.address_slot", Op: resource.OpAdded, To: "3"})}}, store.FleetDomain},
		{"an address slot moved", Plan{Resources: []ResourcePlan{route(resource.Change{Path: "fleet.address_slot", Op: resource.OpModified, From: "3", To: "4"})}}, ""},
		{"a rebalance", Plan{Resources: []ResourcePlan{service}, Notes: []Note{{Reason: "loss_rebalance"}}}, store.FleetMove},
		{"a reboot that drains", Plan{Resources: []ResourcePlan{{Reboot: &resource.Reboot{}}}, Drains: []string{"srv_A"}}, store.FleetReboot},
		{"an upgrade", Plan{Resources: []ResourcePlan{{AgentUpgrade: &resource.AgentUpgrade{}}}}, store.FleetAgentUpgrade},
		{"a fleet route's key rotated", Plan{Resources: []ResourcePlan{route(key(resource.OpModified))}}, ""},
		{"a fleet route's sticky turned on", Plan{Resources: []ResourcePlan{route(resource.Change{Path: "fleet.sticky", Op: resource.OpAdded})}}, ""},
		{"a route's path changed", Plan{Resources: []ResourcePlan{route(resource.Change{Path: "path", Op: resource.OpModified})}}, ""},
		{"a service's image", Plan{Resources: []ResourcePlan{service}}, ""},
		{"a service with another note", Plan{Resources: []ResourcePlan{service}, Notes: []Note{{Reason: "loss_guard"}}}, ""},
	} {
		if got := FleetOf(&c.plan); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A route's fleet mode is read from the route, before and after: on for one that
// serves from every server now, new ones included, and off for one that stops, but
// nothing for a route deleted or edited otherwise.
func TestFleetIngressOfReadsTheRoutesFleetMode(t *testing.T) {
	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "www"}
	plain := &resourcev1.Route{Domain: "app.example.com", Service: "web", Port: 80}
	fleet := &resourcev1.Route{Domain: "app.example.com", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{}}
	sticky := &resourcev1.Route{Domain: "app.example.com", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{Sticky: true}}
	for _, c := range []struct {
		name          string
		before, after proto.Message
		want          string
	}{
		{"turned on", plain, fleet, "on"},
		{"made on", nil, fleet, "on"},
		{"turned off", fleet, plain, "off"},
		{"deleted", fleet, nil, ""},
		{"sticky turned on", fleet, sticky, ""},
		{"an ordinary edit", plain, plain, ""},
	} {
		if got := fleetIngressOf(ref, c.before, c.after); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := fleetIngressOf(resource.Ref{Kind: "service"}, plain, fleet); got != "" {
		t.Errorf("a service: %q", got)
	}
}
