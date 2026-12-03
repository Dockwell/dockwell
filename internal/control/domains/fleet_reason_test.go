// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
)

// agentSaid is what a replica's server's agent said of fleet addresses as it connected.
type agentSaid struct {
	supported bool
	problem   string
	reason    dockwellv1.FleetAddressReason
}

func (a agentSaid) FleetAddress() bool                                { return a.supported }
func (a agentSaid) FleetAddressProblem() string                       { return a.problem }
func (a agentSaid) FleetAddressReason() dockwellv1.FleetAddressReason { return a.reason }

// Each problem a replica can have with its fleet address carries a code beside its
// words, for the panel to say in its own (#1039): the agent's as it said it, and the
// control server's own where it decides.
func TestAReplicasFleetAddressProblemCarriesItsCode(t *testing.T) {
	replica := fleetingress.Replica{Server: "replica", Environment: "env_one", Service: "web"}
	target := func(problem string, reason dockwellv1.FleetAddressReason) []*fleetStatus {
		return []*fleetStatus{{server: replica.Server, ok: true, targets: []*agentv1.FleetTargetStatus{{
			Environment: replica.Environment, Service: replica.Service, Problem: problem, Reason: reason,
		}}}}
	}
	upstream := func(up sampledAt) []*fleetStatus {
		up.server, up.service = replica.Server, replica.Service
		return []*fleetStatus{{server: "ingress", ok: true, to: []sampledAt{up}}}
	}
	for _, c := range []struct {
		name     string
		agent    fleetAddressAgent
		statuses []*fleetStatus
		problem  string
		reason   dockwellv1.FleetAddressReason
	}{
		{
			name:    "an agent on cgroup v1",
			agent:   agentSaid{problem: "needs cgroup v2", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_CGROUP_V1},
			problem: "needs cgroup v2", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_CGROUP_V1,
		},
		{
			name:    "an agent sharing its cgroup",
			agent:   agentSaid{problem: "needs a cgroup of its own", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_AGENT_CGROUP},
			problem: "needs a cgroup of its own", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_AGENT_CGROUP,
		},
		{
			// An agent older than the codes says only its words, which stay.
			name:    "an agent with words and no code",
			agent:   agentSaid{problem: "something on the host"},
			problem: "something on the host", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED,
		},
		{
			name:    "an agent too old to say",
			agent:   agentSaid{},
			problem: "Update the agent on hz-2 to check its replicas", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_AGENT_OUTDATED,
		},
		{
			name:     "a drain fence the receiver can't verify",
			agent:    agentSaid{supported: true},
			statuses: target("fence", dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_FENCE_UNVERIFIED),
			problem:  "fence", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_FENCE_UNVERIFIED,
		},
		{
			name:     "a route conflict, whose words name it",
			statuses: target("fleet range conflicts", dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED),
			problem:  "fleet range conflicts", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED,
		},
		{
			name:     "a Docker address held during handoff",
			agent:    agentSaid{supported: true},
			statuses: upstream(sampledAt{direct: true, ready: true, legacy: true}),
			problem:  "An ingress still has this replica's Docker address during handoff. Verify the fleet address before replacing the replica",
			reason:   dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_DOCKER_ADDRESS_HELD,
		},
		{
			name:     "a fleet address that doesn't answer",
			statuses: upstream(sampledAt{direct: true}),
			problem:  "The replica's fleet address has not answered. Check its private network path and that the app listens on all IPv4 addresses",
			reason:   dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NOT_ANSWERING,
		},
		{
			name:     "a fleet address that answers",
			agent:    agentSaid{supported: true},
			statuses: upstream(sampledAt{direct: true, ready: true}),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			problem, reason := fleetAddressProblem(c.agent, replica, "hz-2", c.statuses)
			if problem != c.problem || reason != c.reason {
				t.Errorf("got %q, %v; want %q, %v", problem, reason, c.problem, c.reason)
			}
		})
	}
}
