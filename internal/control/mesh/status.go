// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	if connected && report.GetRunning() {
		row.FirewallGuard = report.GetFirewallGuard()
	}
	if member != nil {
		ip, block := addresses.Server(host, pool, member.GetSlot())
		row.Address, row.ContainerBlock = ip.Addr().String(), block.String()
		row.Endpoint = member.GetEndpoint()
		row.CanRelay = row.Endpoint != "" && report.GetSupportsMeshTransit()
		row.CanRotateKey = connected && len(report.GetNextPublicKey()) == 32 && bytes.Equal(report.GetPublicKey(), member.GetPublicKey())
	}
	relay := members[s.config.GetRelayServer()]
	relayUpdate := s.relayNeedsUpdate(s.config, members)
	reviewFix := false
	tailnetFix := false
	checking := false
	needsReview := false
	waitingPeer := ""
	var blocked *v1.ServerMeshPeer
	for _, other := range s.servers {
		to := other.GetId()
		if to == id {
			continue
		}
		live := s.appliedPath(member, members[to], relay)
		next := proposal[pairOf(id, to)]
		automatic := live == nil && member != nil && members[to] != nil && s.config.GetReviewedPaths()
		peer := &v1.ServerMeshPeer{ServerId: to, Name: other.GetName()}
		if live != nil {
			endpoint := addresses.PathEndpoint(live, to)
			if live.GetKind() == addresses.PathRelay {
				endpoint = netip.AddrPortFrom(addresses.TransitAddress(pool, members[to].GetSlot()).Addr(), addresses.Port).String()
			}
			peer = s.peerStatus(members[to], endpoint, report)
			peer.Path = live.GetKind()
			if report.GetSupportsPathHandoff() {
				peer.PathMtu = addresses.PathMTU(live.GetKind())
			}
			if live.GetSwitchedUnix() > 0 {
				peer.SwitchedAt = timestamppb.New(time.Unix(live.GetSwitchedUnix(), 0))
				peer.SwitchReason, peer.PreviousPath = live.GetSwitchReason(), live.GetPrevious().GetKind()
				switch {
				case live.GetSwitchReason() == addresses.PathRestored:
					peer.SwitchState = "restored"
				case addresses.AutomaticReturn(live):
					peer.SwitchState = "returned"
					if s.pathConfirmed(live, member, members[to], relay) {
						peer.SwitchState = "confirmed"
					}
				case live.GetSwitchReason() == addresses.PathRecovered || live.GetSwitchReason() == addresses.PathRelayMoved ||
					live.GetSwitchReason() == addresses.PathReviewedFallback:
					peer.SwitchState = "reviewed"
					if s.pathConfirmed(live, member, members[to], relay) {
						peer.SwitchState = "confirmed"
					}
				}
			}
			peer.Running = peer.GetRunning() && connected
			if live.GetKind() == addresses.PathRelay {
				peer.RelayServer = s.server(relay.GetServerId()).GetName()
				switch {
				case relayUpdate:
					peer.Running = false
					peer.Problem, peer.Reason = relayUpdateProblem(peer.GetRelayServer())
					if blocked == nil {
						blocked = peer
					}
				case s.chooseDirect(member, members[to]) != nil && s.relayExitBlocked(pairOf(id, to), relay, members):
					name := peer.GetRelayServer()
					peer.Problem = "Keeping this pair on the relay so its other pairs stay connected. Update or reconnect the agent on " + name
					peer.Reason = &v1.ServerMeshReason{Code: "relay_exit_blocked", Server: name}
				case peer.GetLastHandshake() == nil:
					name := peer.GetRelayServer()
					peer.Problem = fmt.Sprintf("No relayed handshake yet. Check that UDP %d reaches %s and both peers are connected", addresses.TransitPort, name)
					peer.Reason = &v1.ServerMeshReason{Code: "relay_handshake", Server: name, Port: addresses.TransitPort}
				}
			}
		}
		testsRelay := s.config.GetRelayServer()
		if next != nil && (!proto.Equal(live, next) ||
			next.GetKind() == addresses.PathRelay && testsRelay != proposedRelay) {
			peer.PlannedPath = next.GetKind()
			if automatic {
				checking = true
			} else {
				reviewFix = true
				tailnetFix = tailnetFix || next.GetKind() == addresses.PathTailscale
			}
			if next.GetKind() == addresses.PathRelay {
				testsRelay = proposedRelay
			}
		}
		peer.Tests = s.pairTests(id, to, testsRelay)
		var held *spec.FleetMeshPath
		for _, measured := range s.measuredAlternatives(live, members, relay) {
			candidate := measured.path
			if measured.rejected {
				if held == nil && faster(live, candidate) {
					held = candidate
				}
				continue
			}
			peer.FallbackPaths = append(peer.FallbackPaths, candidate.GetKind())
			if peer.PathSwitch == nil {
				peer.PathSwitch = &v1.ServerMeshPathSwitch{FirstServerId: id, SecondServerId: to, Kind: candidate.GetKind()}
				peer.SwitchReviewReason = s.recoveryReason(live, candidate, members, relay)
				if peer.GetSwitchReviewReason().GetCode() == recoveryRejected {
					if at := s.rejectedUntil(live, candidate, relay); !at.IsZero() {
						peer.SwitchRetryAt = timestamppb.New(at)
					}
				}
			}
		}
		// A faster path that failed stays held back for its whole rejection,
		// not only a trial's own hold. A plan would refuse it, so it isn't
		// offered: status says what comes when the rejection lifts, and when.
		// recovery_rejected means Dockwell proves it again on its own; another
		// recovery code means it is offered for review then. An older panel,
		// which shows the reason only beside a switch, shows what it did before.
		if peer.PathSwitch == nil && held != nil {
			if code := heldReason(s.recoveryAfterRejection(live, held, members, relay)); code != "" {
				peer.SwitchReviewReason = &v1.ServerMeshReason{Code: code}
				if at := s.rejectedUntil(live, held, relay); !at.IsZero() {
					peer.SwitchRetryAt = timestamppb.New(at)
				}
			}
		}
		needsReview = needsReview || slices.ContainsFunc(peer.Tests, func(test *v1.ServerMeshPathTest) bool {
			return test.GetOutcome() == "review_required"
		})
		if !peer.GetRunning() && live != nil && peer.GetReason().GetCode() != "relay_update" && peer.GetReason().GetCode() != "relay_exit_blocked" && s.pathFailed(live, relay) {
			peer.Problem, peer.Reason = meshProblem("path_lost", "The reviewed path is unavailable. Check the upstream UDP firewall or review an endpoint override")
			if blocked == nil {
				blocked = peer
			}
		}
		switch {
		case relayMove(live) && !rolledBackPath(live) && s.paths.now.Before(previousIngressUntil(live)) &&
			(s.reviewMiss(live, s.currentEcho(live, member, members[to], relay)) || s.reviewMiss(live, s.currentEcho(live, members[to], member, relay))):
			peer.Problem, peer.Reason = meshProblem("relay_move_failed", "This pair is missing WireGuard checks. The group stays on the selected address while the agents check the failure and the old address")
		case live.GetKind() == addresses.PathRelay && s.measuredRelayGroup(live, members, relay) != "" &&
			!s.relayGroupRollbackReady(live, members, relay):
			peer.Problem, peer.Reason = meshProblem("relay_move_wait", waitRelayRollback)
		}
		if !peer.GetRunning() && live == nil && next == nil {
			switch {
			case other.GetConnection() != v1.Connection_CONNECTION_CONNECTED || s.reports[to] == nil:
				peer.Problem, peer.Reason = meshProblem("peer_offline", "The peer's agent has no current report")
				if waitingPeer == "" {
					waitingPeer = peer.GetName()
				}
			case !s.reports[to].GetSupportsPathProbes():
				peer.Problem, peer.Reason = meshProblem("peer_update", "The peer's agent needs an update to test paths")
			case len(report.GetPublicKey()) == 32 && bytes.Equal(report.GetPublicKey(), s.reports[to].GetPublicKey()):
				peer.Problem, peer.Reason = meshProblem("duplicate_key", "Both servers have the same WireGuard public key. Give each agent its own WireGuard identity")
				if blocked == nil {
					blocked = peer
				}
			case slices.ContainsFunc(peer.Tests, func(test *v1.ServerMeshPathTest) bool { return test.GetOutcome() == addresses.ProbeNotChecked }):
				checking = true
			case !automatic && slices.ContainsFunc(peer.Tests, func(test *v1.ServerMeshPathTest) bool { return test.GetOutcome() == "review_required" }):
				// Endpoint candidates are displayed before the install admin approves probing them.
			default:
				peer.Problem, peer.Reason = meshProblem("no_path", "No tested path. Check the upstream UDP firewall or review an endpoint override")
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
		row.Problem, row.Reason = meshProblem("agent_offline", "The agent has no current private network report")
	case member != nil && len(report.GetPublicKey()) > 0 && !bytes.Equal(report.GetPublicKey(), member.GetPublicKey()):
		row.State = "needs_attention"
		row.Problem, row.Reason = meshProblem("key_changed", "The WireGuard key changed. Review the mesh plan")
		row.Action = &v1.ServerMeshAction{Kind: "review_plan", ChangeId: changeID}
	case report.GetUnavailable() != "":
		row.State, row.Problem = "needs_attention", report.GetUnavailable()
	case !report.GetSupportsPathProbes() && member == nil:
		row.State = "needs_attention"
		row.Problem, row.Reason = meshProblem("agent_update", "Update the agent to test private network paths")
	case id == s.config.GetRelayServer() && relayUpdate:
		row.State = "needs_attention"
		row.Problem, row.Reason = relayUpdateProblem(srv.GetName())
	case blocked != nil:
		row.State, row.BlockedPeer, row.Problem, row.Reason = "no_path", blocked.GetName(), blocked.GetProblem(), blocked.GetReason()
		row.Action = &v1.ServerMeshAction{Kind: "configure"}
	case member != nil && slices.ContainsFunc(row.Peers, func(peer *v1.ServerMeshPeer) bool { return peer.GetRunning() }):
		row.State, row.Problem = "running", report.GetDnsProblem()
	case member != nil && slices.ContainsFunc(row.Peers, func(peer *v1.ServerMeshPeer) bool { return peer.GetPath() != "" }):
		row.State = "starting"
	case member == nil && !reviewFix && needsReview:
		row.Problem, row.Reason = meshProblem("candidate_review", "The advertised endpoints need review before the agents can test them")
	case !reviewFix && checking:
		row.State = "checking_paths"
	case !reviewFix && waitingPeer != "":
		row.State, row.Problem = "waiting_agent", fmt.Sprintf("Waiting for the agent on %s to report its private network paths", waitingPeer)
		row.Reason = &v1.ServerMeshReason{Code: "waiting_peer", Server: waitingPeer}
	case member == nil && !reviewFix:
		for i := range notes {
			n := &notes[i]
			if n.Reason == "mesh_skipped" && n.Ref.Scope == id {
				row.Problem = n.Message
				if n.From == "no_tested_path" {
					row.Reason = &v1.ServerMeshReason{Code: "no_path"}
				}
				break
			}
		}
	}
	if row.State == "checking_paths" || row.State == "no_path" && blocked.GetReason().GetCode() == "no_path" && member != nil && !reviewFix {
		return row
	}
	switch {
	case tailnetFix:
		row.Action = &v1.ServerMeshAction{Kind: "use_tailscale", ChangeId: changeID}
	case reviewFix || needsReview || row.State == "not_joined" && row.Problem == "":
		row.Action = &v1.ServerMeshAction{Kind: "review_plan", ChangeId: changeID}
	case row.State == "not_joined" && row.Problem != "":
		row.Action = &v1.ServerMeshAction{Kind: "configure"}
	}
	return row
}

func meshProblem(code, fallback string) (string, *v1.ServerMeshReason) {
	return fallback, &v1.ServerMeshReason{Code: code}
}

func relayUpdateProblem(name string) (string, *v1.ServerMeshReason) {
	return "The relay cannot enforce the reviewed pairs. Update the agent on " + name, &v1.ServerMeshReason{Code: "relay_update", Server: name}
}
