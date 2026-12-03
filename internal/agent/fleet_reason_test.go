// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/fleetaddr"
)

// fleetAddresses is an ingress that can, or can't, give fleet replicas addresses.
type fleetAddresses struct {
	problem string
	reason  dockwellv1.FleetAddressReason
	targets []fleetaddr.Status
}

func (*fleetAddresses) PutFleet(context.Context, ingress.Fleet) error { return nil }
func (*fleetAddresses) FleetStatus(context.Context) (uint64, []ingress.FleetStatus, error) {
	return 1, nil, nil
}
func (*fleetAddresses) RemotesClosed() bool                                 { return false }
func (f *fleetAddresses) FleetAddress() bool                                { return f.problem == "" }
func (f *fleetAddresses) FleetAddressProblem() string                       { return f.problem }
func (f *fleetAddresses) FleetAddressReason() dockwellv1.FleetAddressReason { return f.reason }
func (f *fleetAddresses) FleetTargets(context.Context) ([]fleetaddr.Status, error) {
	return f.targets, nil
}

// An agent that can't give replicas fleet addresses says why as it connects, in
// words for the CLI and older panels and as a code the panel words (#1039).
func TestTheHelloSaysWhyFleetAddressesAreOff(t *testing.T) {
	hello := &agentv1.Hello{}
	sayFleetAddress(hello, &fleetAddresses{problem: "needs cgroup v2", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_CGROUP_V1})
	if hello.GetFleetAddress() || hello.GetFleetAddressProblem() != "needs cgroup v2" ||
		hello.GetFleetAddressReason() != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_CGROUP_V1 {
		t.Errorf("a host on cgroup v1 said %v", hello)
	}
	hello = &agentv1.Hello{}
	sayFleetAddress(hello, &fleetAddresses{})
	if !hello.GetFleetAddress() || hello.GetFleetAddressProblem() != "" ||
		hello.GetFleetAddressReason() != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED {
		t.Errorf("a host with fleet addresses said %v", hello)
	}
	hello = &agentv1.Hello{}
	sayFleetAddress(hello, nil)
	if hello.GetFleetAddress() || hello.GetFleetAddressProblem() != "" {
		t.Errorf("an agent with no ingress said %v", hello)
	}
}

// Each fleet target's problem goes to the control plane with its code.
func TestFleetStatusCarriesEachTargetsCode(t *testing.T) {
	fence := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_FENCE_UNVERIFIED
	c := &calls{cfg: Config{Fleet: &fleetAddresses{targets: []fleetaddr.Status{
		{Target: fleetaddr.Target{Address: "10.233.255.193", Environment: "env_one", Service: "web"}, Problem: "fence", Reason: fence},
		{Target: fleetaddr.Target{Address: "10.233.255.194", Environment: "env_one", Service: "api"}, Problem: "a route conflict"},
	}}}}
	targets := c.fleetStatus(t.Context()).GetFleetStatus().GetTargets()
	if len(targets) != 2 || targets[0].GetReason() != fence || targets[0].GetProblem() != "fence" ||
		targets[1].GetReason() != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED || targets[1].GetProblem() != "a route conflict" {
		t.Errorf("the targets went as %v", targets)
	}
}
