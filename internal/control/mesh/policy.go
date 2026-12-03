// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/human"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

func (s snapshot) waitingFor(r *spec.FleetMeshRetired) []string {
	var names []string
	for _, id := range r.GetWaitFor() {
		server := s.server(id)
		if server == nil || s.acked[id] >= r.GetGeneration() {
			continue
		}
		names = append(names, server.GetName())
	}
	return names
}

func (s snapshot) effectiveMembers() map[string]*spec.FleetMeshMember {
	members := s.membersInFleet()
	if s.config.GetReviewedPaths() {
		return members
	}
	overlay, pool, _ := addresses.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
	for id, approved := range members {
		if approved.GetEndpoint() == "" || approved.GetOverride() != "" || s.config.GetEndpointOverrides()[id] != "" {
			continue
		}
		outer, endpoint := networkAddress(s.server(id).GetNetwork(), "")
		if endpoint == "" || endpoint == approved.GetEndpoint() || addresses.EndpointInRanges(endpoint, overlay, pool) {
			continue
		}
		member := proto.CloneOf(approved)
		member.Endpoint, member.OuterAddress = endpoint, outer
		members[id] = member
	}
	return members
}

// releasedAllocations holds old assignments until every member has installed a
// policy that omits them. A missing stream cannot provide that proof.
func (m *Manager) releasedAllocations(s snapshot, owner string, block netip.Prefix) []*agentv1.MeshNetwork {
	var out []*agentv1.MeshNetwork
	for _, allocation := range s.reports[owner].GetAllocations() {
		subnet, env := allocation.GetSubnet(), allocation.GetScope()
		if _, ok := addresses.NetworkPrefix(subnet, block); !ok || s.placed[owner][env] {
			continue
		}
		wait := false
		for _, member := range s.config.GetMembers() {
			id := member.GetServerId()
			if id == owner || s.server(id) == nil {
				continue
			}
			stream := m.streams[id]
			if stream == nil || stream.last == nil || !bytes.Equal(s.reports[id].GetApplied(), addresses.PolicyDigest(stream.last)) ||
				advertises(stream.last.GetPeers(), owner, subnet) {
				wait = true
				break
			}
		}
		if !wait {
			out = append(out, allocation)
		}
	}
	return out
}

func advertises(peers []*agentv1.MeshPeer, owner, subnet string) bool {
	for _, peer := range peers {
		if peer.GetServerId() == owner {
			return slices.ContainsFunc(peer.GetNetworks(), func(n *agentv1.MeshNetwork) bool { return n.GetSubnet() == subnet })
		}
	}
	return false
}

type scopeName struct {
	project, environment string
}

func (m *Manager) describe(ctx context.Context, s *snapshot, workloads bool) error {
	s.names = map[string]scopeName{}
	s.implicit = map[string][]string{}
	return m.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		for i := range tree.Projects {
			project := &tree.Projects[i]
			for _, env := range project.Environments {
				s.names[env.ID] = scopeName{project: cmp.Or(project.DisplayName, project.Name), environment: cmp.Or(env.DisplayName, env.Name)}
			}
		}
		if !workloads {
			return nil
		}
		members := s.membersInFleet()
		for _, server := range s.servers {
			if members[server.GetId()] != nil {
				continue
			}
			services, err := m.engine.MeshImplicitServices(ctx, tx, server.GetId())
			if err != nil {
				return err
			}
			for _, service := range services {
				name := s.names[service.Scope]
				s.implicit[server.GetId()] = append(s.implicit[server.GetId()], strings.Join([]string{name.project, name.environment, service.Name}, " / "))
			}
		}
		return nil
	})
}

func (s snapshot) network(subnet, env string) *v1.ServerMeshNetwork {
	name := s.names[env]
	return &v1.ServerMeshNetwork{Subnet: subnet, EnvironmentId: env, Project: name.project, Environment: name.environment}
}

func (s snapshot) subnetWords(subnet, env string) string {
	n := s.names[env]
	if n.project == "" || n.environment == "" {
		return subnet
	}
	return fmt.Sprintf("%s / %s (%s)", n.project, n.environment, subnet)
}

func (s snapshot) usesPeerMTUs(config *spec.FleetMesh) bool {
	return config.GetReviewedPaths() && !slices.ContainsFunc(config.GetMembers(), func(member *spec.FleetMeshMember) bool {
		return !s.reports[member.GetServerId()].GetSupportsPathHandoff()
	})
}

func (s snapshot) describeMembership(out *spec.FleetMesh, considered []*spec.FleetMeshMember, paths map[pathPair]*spec.FleetMeshPath, notes []revision.Note) []revision.Note {
	old := s.membersInFleet()
	bridgeMTU := meshPathMTU(out)
	if s.usesPeerMTUs(out) {
		bridgeMTU = addresses.MTU
	}
	joining := slices.ContainsFunc(out.GetMembers(), func(m *spec.FleetMeshMember) bool { return old[m.GetServerId()] == nil })
	if joining {
		notes = append(notes,
			revision.Note{Reason: "mesh_paths_on_apply", Message: "After you apply, Dockwell tests the approved endpoints and connects servers as their paths pass"},
			revision.Note{Reason: "mesh_bridge_options", Message: fmt.Sprintf(
				"Reserve %s for server addresses and %s for container addresses. New automatic Docker bridges on these members use gateway_mode_ipv4=nat, trusted_host_interfaces=%s, and MTU %d. Docker masquerades public egress. Dockwell permits reviewed container traffic over the mesh and preserves its source addresses",
				out.GetOverlay(), out.GetContainerPool(), addresses.Interface, bridgeMTU)})
	}
	if bridgeMTU == addresses.TailscaleMTU {
		notes = append(notes, revision.Note{Reason: "mesh_tailnet_mtu", Names: []string{strconv.Itoa(addresses.TailscaleMTU)}, Message: fmt.Sprintf(
			"Use MTU %d on updated members’ private network interfaces and new automatic bridges so Tailscale can carry WireGuard packets. Existing bridges keep their settings", addresses.TailscaleMTU)})
	}
	for _, member := range out.GetMembers() {
		if old[member.GetServerId()] != nil || len(s.implicit[member.GetServerId()]) == 0 {
			continue
		}
		server := s.server(member.GetServerId()).GetName()
		notes = append(notes, revision.Note{Reason: "mesh_default_bridge", Message: fmt.Sprintf("%s will use private names after a redeploy to %s, which also moves them onto their environment bridge",
			human.List(s.implicit[member.GetServerId()]), server)})
	}
	for i, a := range considered {
		for _, b := range considered[i+1:] {
			aID, bID := a.GetServerId(), b.GetServerId()
			names := s.server(aID).GetName() + " and " + s.server(bID).GetName()
			path := paths[pairOf(aID, bID)]
			if path == nil && joining && (old[aID] == nil || old[bID] == nil) {
				continue
			}
			tests := s.pairTests(aID, bID, out.GetRelayServer())
			details := s.pathEvidence(aID, bID, tests)
			if path == nil {
				if bytes.Equal(a.GetPublicKey(), b.GetPublicKey()) {
					notes = append(notes, revision.Note{
						Reason: "mesh_pair_duplicate_key", MeshPath: details,
						Message: names + " have the same WireGuard public key. Give each agent its own WireGuard identity",
					})
					continue
				}
				notes = append(notes, revision.Note{Reason: "mesh_pair_unreachable", MeshPath: details, Message: fmt.Sprintf(
					"No tested path connects %s. %s. Check the upstream UDP firewall or review an endpoint override", names, testEvidence(tests, ""))})
				continue
			}
			details.Kind = path.GetKind()
			name := pathName(path.GetKind())
			if path.GetKind() == addresses.PathRelay {
				details.RelayServer = s.server(out.GetRelayServer()).GetName()
				name += " via " + details.RelayServer
			}
			details.Endpoints = slices.DeleteFunc([]string{path.GetFirstEndpoint(), path.GetSecondEndpoint(), path.GetRelayEndpoint()}, func(ep string) bool { return ep == "" })
			endpoints := human.List(details.Endpoints)
			if endpoints != "" {
				name += " (" + endpoints + ")"
			}
			evidence := testEvidence(tests, path.GetKind())
			if path.GetKind() == addresses.PathTailscale {
				evidence = testEvidence(tests, "")
			}
			if evidence == "" {
				evidence = "The current approved path stays in use"
			}
			notes = append(notes, revision.Note{Reason: "mesh_pair_path", MeshPath: details, Message: fmt.Sprintf("%s will use %s. %s", names, name, evidence)})
		}
	}
	return notes
}

func (s snapshot) pathEvidence(a, b string, tests []*v1.ServerMeshPathTest) *v1.MeshPathEvidence {
	details := &v1.MeshPathEvidence{FirstServer: s.server(a).GetName(), SecondServer: s.server(b).GetName()}
	for _, test := range tests {
		details.Tests = append(details.Tests, &v1.MeshPathEvidenceTest{
			FromServer: test.GetFromServer(), ToServer: test.GetToServer(), Kind: test.GetKind(),
			Endpoint: test.GetEndpoint(), Outcome: test.GetOutcome(), RttMicros: test.GetRttMicros(),
			CheckedAt: test.GetCheckedAt(), ObservedSource: test.GetObservedSource(),
		})
	}
	return details
}

func (m *Manager) previouslyProposed(ctx context.Context, s snapshot, config *spec.FleetMesh) (string, bool, error) {
	var id string
	var found bool
	err := m.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.MeshProposals(ctx, s.ref.Scope, s.revision, revision.SystemActor, automaticSummary)
		if err != nil {
			return err
		}
		for i := range rows {
			var previous spec.FleetMesh
			if err := proto.Unmarshal(rows[i].Spec, &previous); err != nil {
				return err
			}
			if proto.Equal(config, &previous) {
				found = true
				if rows[i].State == store.ChangePlanned {
					id = rows[i].ID
				}
				break
			}
		}
		return nil
	})
	return id, found, err
}
