// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/store"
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
	conflicting := func(problem string, reason dockwellv1.FleetAddressReason, conflict *dockwellv1.FleetRangeConflict) []*fleetStatus {
		return []*fleetStatus{{server: replica.Server, ok: true, targets: []*agentv1.FleetTargetStatus{{
			Environment: replica.Environment, Service: replica.Service, Problem: problem, Reason: reason, RangeConflict: conflict,
		}}}}
	}
	target := func(problem string, reason dockwellv1.FleetAddressReason) []*fleetStatus {
		return conflicting(problem, reason, nil)
	}
	shop := &dockwellv1.FleetRangeConflict{
		Range: "10.233.255.192/26", Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_DOCKER_NETWORK, Name: "shop", NetworkId: "4f1c9a",
	}
	lan := []*dockwellv1.FleetReplicaNetwork{{Name: "lan", Driver: "macvlan"}}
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
		conflict *dockwellv1.FleetRangeConflict
		networks []*dockwellv1.FleetReplicaNetwork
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
			name:     "a range conflict, with what conflicts",
			agent:    agentSaid{supported: true},
			statuses: conflicting("fleet range conflicts", dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_RANGE_CONFLICT, shop),
			problem:  "fleet range conflicts", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_RANGE_CONFLICT, conflict: shop,
		},
		{
			// A replica on no Docker bridge says what it's on (#1060).
			name:  "a replica on no Docker bridge, with the networks it's on",
			agent: agentSaid{supported: true},
			statuses: []*fleetStatus{{server: replica.Server, ok: true, targets: []*agentv1.FleetTargetStatus{{
				Environment: replica.Environment, Service: replica.Service, Problem: "the fleet replica has no suitable Docker bridge",
				Reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_BRIDGE, Networks: lan,
			}}}},
			problem: "the fleet replica has no suitable Docker bridge", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_BRIDGE,
			networks: lan,
		},
		{
			// An agent older than the range conflict's code says only its words, which stay.
			name:     "a range conflict from an older agent, whose words name it",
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
			got := fleetAddressProblem(c.agent, replica, "hz-2", c.statuses)
			if got.text != c.problem || got.reason != c.reason || !proto.Equal(got.conflict, c.conflict) || len(got.networks) != len(c.networks) {
				t.Errorf("got %q, %v, %v, %v; want %q, %v, %v, %v", got.text, got.reason, got.conflict, got.networks, c.problem, c.reason, c.conflict, c.networks)
			}
			for i := range c.networks {
				if !proto.Equal(got.networks[i], c.networks[i]) {
					t.Errorf("network %d was %v, want %v", i, got.networks[i], c.networks[i])
				}
			}
		})
	}
}

// A Docker network's Engine ID goes only to a caller who may open the server's
// Docker networks, an install admin; others keep what the agent's words already
// say, its name (#1041's review, L4). What the agent said stays as it was.
func TestARangeConflictShowsANetworkIDOnlyToWhoMayOpenIt(t *testing.T) {
	said := &dockwellv1.FleetRangeConflict{
		Range: "10.233.255.192/26", Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_DOCKER_NETWORK, Name: "shop", NetworkId: "4f1c9a",
	}
	if got := shownConflict(said, true); !proto.Equal(got, said) {
		t.Errorf("an install admin saw %v", got)
	}
	got := shownConflict(said, false)
	if got.GetNetworkId() != "" || got.GetName() != "shop" || got.GetRange() != said.GetRange() || got.GetKind() != said.GetKind() {
		t.Errorf("a project member saw %v", got)
	}
	if said.GetNetworkId() != "4f1c9a" {
		t.Errorf("narrowing changed what the agent said: %v", said)
	}
	if shownConflict(nil, false) != nil {
		t.Error("no conflict became one")
	}
	if !callerIsInstallAdmin(place.WithCaller(t.Context(), place.Caller{Grants: []store.Grant{{Role: store.RoleAdmin}}})) ||
		callerIsInstallAdmin(place.WithCaller(t.Context(), place.Caller{Grants: []store.Grant{{ProjectID: "prj_a", Role: store.RoleAdmin}}})) ||
		callerIsInstallAdmin(place.WithCaller(t.Context(), place.Caller{Grants: []store.Grant{{Role: store.RoleViewer}}})) {
		t.Error("only an install admin may open a server's Docker networks")
	}
}
