// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/human"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/revision"
)

// automaticPaths completes approved membership and moves an existing relay
// to a measured replacement. The reviewed member and candidate records stay
// byte for byte as they were approved.
func (s snapshot) automaticPaths() *spec.FleetMesh {
	if !s.config.GetReviewedPaths() || len(s.config.GetMembers()) < 2 {
		return nil
	}
	s.paths.endpoints = s.reviewedProbeEndpoints()
	next := proto.CloneOf(s.config)
	members := s.membersInFleet()
	relay := members[next.GetRelayServer()]
	holdRelay := s.relayMoveUnconfirmed(relay, members)

	for i, path := range next.GetPaths() {
		if staged := s.paths.stage[pairOf(path.GetFirstServer(), path.GetSecondServer())]; staged != nil {
			next.Paths[i] = staged
		}
	}
	var relayed []*spec.FleetMeshPath
	relayChoices := relayClientEndpoints(next, relay)
	for i, a := range next.GetMembers() {
		if len(s.paths.stage) != 0 {
			break
		}
		for _, b := range next.GetMembers()[i+1:] {
			pair := pairOf(a.GetServerId(), b.GetServerId())
			if s.paths.approved[pair] != nil || !s.approvedIdentity(a) || !s.approvedIdentity(b) {
				continue
			}
			if p := s.chooseDirect(a, b); p != nil {
				next.Paths = append(next.Paths, p)
			} else if endpoint := chooseRelayEndpoint(relayChoices, relayEndpoint(next, relay), pair.first, pair.second); endpoint != "" && !holdRelay && s.approvedIdentity(relay) && pair.first != relay.GetServerId() && pair.second != relay.GetServerId() &&
				slices.ContainsFunc(s.paths.endpoints[relay.GetServerId()], func(ep *agentv1.MeshPathProbeEndpoint) bool {
					return ep.GetKind() == addresses.PathRelay && ep.GetAddress() == endpoint
				}) && s.relayTested(a, b, relay, endpoint) {
				relayChoices[pair.first], relayChoices[pair.second] = endpoint, endpoint
				relayed = append(relayed, &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, Kind: addresses.PathRelay, RelayEndpoint: endpoint})
			}
		}
	}
	if len(relayed) > 0 {
		before := len(next.Paths)
		next.Paths = append(next.Paths, relayed...)
		if s.restrictedRelayUnavailable(next, members) {
			next.Paths = next.Paths[:before]
		}
	}
	if proto.Equal(next, s.config) {
		return nil
	}
	slices.SortFunc(next.Paths, func(a, b *spec.FleetMeshPath) int {
		return cmp.Or(cmp.Compare(a.GetFirstServer(), b.GetFirstServer()), cmp.Compare(a.GetSecondServer(), b.GetSecondServer()))
	})
	return next
}

func (s snapshot) approvedIdentity(member *spec.FleetMeshMember) bool {
	id := member.GetServerId()
	return s.canProbe(id) && bytes.Equal(member.GetPublicKey(), s.reports[id].GetPublicKey())
}

func (s snapshot) reviewedProbeEndpoints() map[string][]*agentv1.MeshPathProbeEndpoint {
	approved := make(map[pathProbeKey]bool, len(s.config.GetCandidates()))
	for _, c := range s.config.GetCandidates() {
		approved[pathProbeKey{to: c.GetServerId(), kind: c.GetKind(), endpoint: c.GetEndpoint()}] = true
	}
	out := make(map[string][]*agentv1.MeshPathProbeEndpoint, len(s.paths.endpoints))
	for id, endpoints := range s.paths.endpoints {
		override, _ := addresses.Endpoint(s.config.GetEndpointOverrides()[id])
		for _, ep := range endpoints {
			if approved[pathProbeKey{to: id, kind: ep.GetKind(), endpoint: ep.GetAddress()}] || ep.GetAddress() == override.String() {
				out[id] = append(out[id], ep)
			}
		}
	}
	return out
}

func (s snapshot) measuredRelayReplacement(config *spec.FleetMesh, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember, active string) string {
	if !s.approvedIdentity(relay) || s.restrictedRelayUnavailable(config, members) || !slices.ContainsFunc(config.GetPaths(), func(p *spec.FleetMeshPath) bool {
		return p.GetKind() == addresses.PathRelay
	}) {
		return ""
	}
	for _, ep := range s.paths.endpoints[relay.GetServerId()] {
		candidate := ep.GetAddress()
		if ep.GetKind() != addresses.PathRelay || candidate == active {
			continue
		}
		allPass := !slices.ContainsFunc(config.GetPaths(), func(p *spec.FleetMeshPath) bool {
			a, b := members[p.GetFirstServer()], members[p.GetSecondServer()]
			return p.GetKind() == addresses.PathRelay && (!s.approvedIdentity(a) || !s.approvedIdentity(b) || !s.relayLegsTested(a, b, relay, candidate))
		})
		if allPass {
			return candidate
		}
	}
	return ""
}

func (m *Manager) applyMeasuredPaths(ctx context.Context, s snapshot, next *spec.FleetMesh) error {
	if err := m.engine.ApplyMeasuredMeshPaths(ctx, s.ref, s.revision, next, s.describePathChanges(next)); err != nil {
		return err
	}
	m.signal()
	return nil
}

func (s snapshot) describePathChanges(next *spec.FleetMesh) []revision.Note {
	relayID := next.GetRelayServer()
	relay := s.membersInFleet()[relayID]
	endpoints := func(p *spec.FleetMeshPath) []string {
		if p.GetKind() == addresses.PathRelay {
			return []string{cmp.Or(p.GetRelayEndpoint(), legacyRelayEndpoint(relay))}
		}
		return slices.DeleteFunc([]string{p.GetFirstEndpoint(), p.GetSecondEndpoint()}, func(ep string) bool { return ep == "" })
	}
	var notes []revision.Note
	for _, p := range next.GetPaths() {
		a, b, kind := p.GetFirstServer(), p.GetSecondServer(), p.GetKind()
		old := s.paths.approved[pairOf(a, b)]
		if proto.Equal(old, p) {
			continue
		}
		if proto.Equal(pathSelection(old), pathSelection(p)) && p.GetTrialRetrySeconds() != 0 {
			notes = append(notes, revision.Note{Reason: "mesh_trial_rejected", Message: fmt.Sprintf(
				"%s and %s could not verify %s and kept their installed path.",
				s.server(a).GetName(), s.server(b).GetName(), pathName(p.GetRejected().GetKind()))})
			continue
		}
		current := endpoints(p)
		var tests []*v1.ServerMeshPathTest
		if kind == addresses.PathRelay {
			tests = append(tests, s.pathTest(pathProbeKey{a, relayID, kind, current[0]}), s.pathTest(pathProbeKey{b, relayID, kind, current[0]}))
		} else {
			if ep := p.GetFirstEndpoint(); ep != "" {
				tests = append(tests, s.pathTest(pathProbeKey{b, a, kind, ep}))
			}
			if ep := p.GetSecondEndpoint(); ep != "" {
				tests = append(tests, s.pathTest(pathProbeKey{a, b, kind, ep}))
			}
		}
		details := s.pathEvidence(a, b, tests)
		details.Kind, details.Endpoints = kind, current
		details.PreviousKind, details.PreviousEndpoints = old.GetKind(), endpoints(old)
		oldPath := "no path"
		if old != nil {
			oldPath = pathName(old.GetKind()) + " (" + human.List(details.PreviousEndpoints) + ")"
		}
		newPath := pathName(kind)
		if kind == addresses.PathRelay {
			details.RelayServer = s.server(relayID).GetName()
			newPath += " via " + details.RelayServer
		}
		why := ""
		if p.GetSwitchReason() != "" {
			for _, key := range s.pathKeys(old, relay) {
				details.Tests = append(details.Tests, s.pathEvidence(a, b, []*v1.ServerMeshPathTest{s.pathTest(key)}).GetTests()...)
			}
		}
		switch p.GetSwitchReason() {
		case addresses.PathFailed:
			why = "The old path lost outer reachability and both inner WireGuard echoes repeatedly failed. "
		case addresses.PathRelayMoved:
			why = "Both clients verified the relay at its new address. "
		case addresses.PathRecovered:
			why = "The preferred path passed repeated probes and receiver checks. "
		}
		notes = append(notes, revision.Note{Reason: "mesh_path_changed", MeshPath: details, Message: fmt.Sprintf(
			"%s and %s changed from %s to %s (%s). %s%s",
			details.GetFirstServer(), details.GetSecondServer(), oldPath, newPath, human.List(current), why, testEvidence(tests, kind))})
	}
	return notes
}
