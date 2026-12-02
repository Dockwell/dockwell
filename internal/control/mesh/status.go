// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"fmt"
	"net/netip"
	"slices"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/revision"
)

func (s snapshot) serverStatus(srv *v1.Server, members map[string]*spec.FleetMeshMember, proposal map[pathPair]*spec.FleetMeshPath, proposedRelay string, notes []revision.Note, host, pool netip.Prefix, changeID string) *v1.ServerMesh {
	id := srv.GetId()
	member := members[id]
	report := s.reports[id]
	row := &v1.ServerMesh{ServerId: id, Name: srv.GetName(), State: "not_joined", EndpointOverride: s.config.GetEndpointOverrides()[id]}
	for _, n := range s.networks[id] {
		row.Networks = append(row.Networks, s.network(n.GetSubnet(), n.GetScope()))
	}
	connected := srv.GetConnection() == v1.Connection_CONNECTION_CONNECTED
	if member != nil {
		ip, block := addresses.Server(host, pool, member.GetSlot())
		row.Address, row.ContainerBlock = ip.Addr().String(), block.String()
		row.Endpoint = member.GetEndpoint()
		row.CanRelay = row.Endpoint != "" && report.GetSupportsMeshTransit()
		row.CanRotateKey = connected && len(report.GetNextPublicKey()) == 32 && bytes.Equal(report.GetPublicKey(), member.GetPublicKey())
	}
	relay := members[s.config.GetRelayServer()]
	reviewFix := false
	tailnetFix := false
	checking := false
	waitingPeer := ""
	var blocked *v1.ServerMeshPeer
	for _, other := range s.servers {
		to := other.GetId()
		if to == id {
			continue
		}
		live := s.appliedPath(member, members[to], relay)
		next := proposal[pairOf(id, to)]
		peer := &v1.ServerMeshPeer{ServerId: to, Name: other.GetName()}
		if live != nil {
			endpoint := addresses.PathEndpoint(live, to)
			if live.GetKind() == addresses.PathRelay {
				endpoint = netip.AddrPortFrom(addresses.TransitAddress(pool, members[to].GetSlot()).Addr(), addresses.Port).String()
			}
			peer = s.peerStatus(members[to], endpoint, report)
			peer.Path = live.GetKind()
			peer.Running = peer.GetRunning() && connected
			if live.GetKind() == addresses.PathRelay {
				peer.RelayServer = s.server(relay.GetServerId()).GetName()
				if peer.GetLastHandshake() == nil {
					peer.Problem = fmt.Sprintf("No relayed handshake yet. Check that UDP %d reaches %s and both peers are connected", addresses.TransitPort, peer.GetRelayServer())
				}
			}
		}
		testsRelay := s.config.GetRelayServer()
		if next != nil && (!proto.Equal(live, next) ||
			next.GetKind() == addresses.PathRelay && testsRelay != proposedRelay) {
			peer.PlannedPath = next.GetKind()
			reviewFix = true
			tailnetFix = tailnetFix || next.GetKind() == addresses.PathTailscale
			if next.GetKind() == addresses.PathRelay {
				testsRelay = proposedRelay
			}
		}
		peer.Tests = s.pairTests(id, to, testsRelay)
		if !peer.GetRunning() && live != nil && peer.GetPlannedPath() == "" && s.pathFailed(live, s.config.GetRelayServer()) {
			peer.Problem = "The reviewed path did not answer. Check the upstream UDP firewall or review an endpoint override"
			if blocked == nil {
				blocked = peer
			}
		}
		if !peer.GetRunning() && live == nil && next == nil {
			switch {
			case other.GetConnection() != v1.Connection_CONNECTION_CONNECTED || s.reports[to] == nil:
				peer.Problem = "The peer's agent has no current report"
				if waitingPeer == "" {
					waitingPeer = peer.GetName()
				}
			case !s.reports[to].GetSupportsPathProbes():
				peer.Problem = "The peer's agent needs an update to test paths"
			case len(report.GetPublicKey()) == 32 && bytes.Equal(report.GetPublicKey(), s.reports[to].GetPublicKey()):
				peer.Problem = "Both servers have the same WireGuard public key. Give each agent its own WireGuard identity"
				if blocked == nil {
					blocked = peer
				}
			case slices.ContainsFunc(peer.Tests, func(test *v1.ServerMeshPathTest) bool { return test.GetOutcome() == addresses.ProbeNotChecked }):
				checking = true
			default:
				peer.Problem = "No tested path. Check the upstream UDP firewall or review an endpoint override"
				if blocked == nil {
					blocked = peer
				}
			}
		}
		row.Peers = append(row.Peers, peer)
	}
	switch {
	case !connected || report == nil:
		row.State = "waiting_agent"
		row.Problem = "The agent has no current private network report"
	case member != nil && len(report.GetPublicKey()) > 0 && !bytes.Equal(report.GetPublicKey(), member.GetPublicKey()):
		row.State, row.Problem = "needs_attention", "The WireGuard key changed. Review the mesh plan"
		row.Action = &v1.ServerMeshAction{Kind: "review_plan", ChangeId: changeID}
	case report.GetUnavailable() != "":
		row.State, row.Problem = "needs_attention", report.GetUnavailable()
	case !report.GetSupportsPathProbes() && member == nil:
		row.State, row.Problem = "needs_attention", "Update the agent to test private network paths"
	case blocked != nil:
		row.State, row.BlockedPeer, row.Problem = "no_path", blocked.GetName(), blocked.GetProblem()
		row.Action = &v1.ServerMeshAction{Kind: "configure"}
	case member != nil && slices.ContainsFunc(row.Peers, func(peer *v1.ServerMeshPeer) bool { return peer.GetRunning() }):
		row.State, row.Problem = "running", report.GetDnsProblem()
	case member != nil && slices.ContainsFunc(row.Peers, func(peer *v1.ServerMeshPeer) bool { return peer.GetPath() != "" }):
		row.State = "starting"
	case member == nil && !reviewFix && checking:
		row.State = "checking_paths"
	case member == nil && !reviewFix && waitingPeer != "":
		row.State, row.Problem = "waiting_agent", fmt.Sprintf("Waiting for the agent on %s to report its private network paths", waitingPeer)
	case member == nil && !reviewFix:
		for i := range notes {
			n := &notes[i]
			if n.Reason == "mesh_skipped" && n.Ref.Scope == id {
				row.Problem = n.Message
				break
			}
		}
	}
	switch {
	case tailnetFix:
		row.Action = &v1.ServerMeshAction{Kind: "use_tailscale", ChangeId: changeID}
	case reviewFix || row.State == "not_joined" && row.Problem == "":
		row.Action = &v1.ServerMeshAction{Kind: "review_plan", ChangeId: changeID}
	case row.State == "not_joined" && row.Problem != "":
		row.Action = &v1.ServerMeshAction{Kind: "configure"}
	}
	return row
}
