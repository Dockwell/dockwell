// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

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

// Each fleet target's problem goes to the control plane with its code, a range
// conflict with what conflicts, and a replica on no bridge with what it's on.
func TestFleetStatusCarriesEachTargetsCode(t *testing.T) {
	fence := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_FENCE_UNVERIFIED
	conflict := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_RANGE_CONFLICT
	shop := &dockwellv1.FleetRangeConflict{
		Range: "10.233.255.192/26", Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_DOCKER_NETWORK, Name: "shop", NetworkId: "4f1c9a",
	}
	noBridge := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_BRIDGE
	lan := []*dockwellv1.FleetReplicaNetwork{{Name: "lan", Driver: "macvlan"}}
	c := &calls{cfg: Config{Fleet: &fleetAddresses{targets: []fleetaddr.Status{
		{Target: fleetaddr.Target{Address: "10.233.255.193", Environment: "env_one", Service: "web"}, Problem: "fence", Reason: fence},
		{Target: fleetaddr.Target{Address: "10.233.255.194", Environment: "env_one", Service: "api"}, Problem: "a range conflict", Reason: conflict, Conflict: shop},
		{Target: fleetaddr.Target{Address: "10.233.255.195", Environment: "env_one", Service: "db"}, Problem: "a stamp that failed"},
		{Target: fleetaddr.Target{Address: "10.233.255.196", Environment: "env_one", Service: "nas"}, Problem: "no bridge", Reason: noBridge, Networks: lan},
	}}}}
	targets := c.fleetStatus(t.Context()).GetFleetStatus().GetTargets()
	if len(targets) != 4 || targets[3].GetReason() != noBridge || len(targets[3].GetNetworks()) != 1 || !proto.Equal(targets[3].GetNetworks()[0], lan[0]) || targets[0].GetReason() != fence || targets[0].GetProblem() != "fence" || targets[0].GetRangeConflict() != nil ||
		targets[1].GetReason() != conflict || targets[1].GetProblem() != "a range conflict" || !proto.Equal(targets[1].GetRangeConflict(), shop) ||
		targets[2].GetReason() != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED || targets[2].GetProblem() != "a stamp that failed" {
		t.Errorf("the targets went as %v", targets)
	}
}
