// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/revision"
)

func (s snapshot) reviewPathFailed(live *spec.FleetMeshPath, a, b, relay *spec.FleetMeshMember) bool {
	// The same verdict arms the rollback target, so a switch never records a
	// target under a reason restoreReviewedPaths won't restore.
	return s.fallbackFailed(live, a, b, relay) || s.pathFailed(live, relay) &&
		!s.currentEcho(live, a, b, relay).answering(s.paths.now) && !s.currentEcho(live, b, a, relay).answering(s.paths.now)
}

// Plan and status use the same candidates. Reviewed changes can use an
// asymmetric or shared ingress because they never open an automatic trial.
func (s snapshot) reviewedAlternatives(live *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) []*spec.FleetMeshPath {
	var offered []*spec.FleetMeshPath
	for _, candidate := range s.measuredAlternatives(live, members, relay) {
		if !candidate.rejected {
			offered = append(offered, candidate.path)
		}
	}
	return offered
}

// measuredAlternative is a candidate that passed its checks, and whether a
// failed proof holds it back until its rejection lifts. A held candidate is
// never offered, as a plan would refuse it; status says when it is tried
// again instead.
type measuredAlternative struct {
	path     *spec.FleetMeshPath
	rejected bool
}

func (s snapshot) measuredAlternatives(live *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) []measuredAlternative {
	if !s.config.GetReviewedPaths() || live == nil {
		return nil
	}
	pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
	a, b := members[pair.first], members[pair.second]
	if !s.handoffCapable(a) || !s.handoffCapable(b) || s.paths.now.Before(previousIngressUntil(live)) {
		return nil
	}
	failed := s.reviewPathFailed(live, a, b, relay)
	var alternatives []measuredAlternative
	for _, kind := range []string{fleet.PathIPv4, fleet.PathIPv6, fleet.PathTailscale} {
		if !failed && pathRank(kind) > pathRank(live.GetKind()) ||
			live.GetKind() == fleet.PathRelay && s.relayExitBlocked(pair, relay, members) {
			continue
		}
		if p := s.directOfKind(pair, kind, s.probePassed); p != nil &&
			!proto.Equal(pathSelection(live), p) && !keepPath(live, p) &&
			(failed || p.GetFirstEndpoint() == "" || p.GetSecondEndpoint() == "" || s.paddedPath(p, relay)) {
			alternatives = append(alternatives, measuredAlternative{p, s.rejectedPath(live, p, relay)})
		}
	}
	if relay == nil || !s.handoffCapable(relay) {
		return alternatives
	}
	if live.GetKind() == fleet.PathRelay {
		if replacement := s.measuredRelayGroup(live, members, relay); replacement != "" && s.relayGroupRollbackReady(live, members, relay) {
			p := pathSelection(live)
			p.RelayEndpoint = replacement
			alternatives = append(alternatives, measuredAlternative{p, s.rejectedPath(live, p, relay)})
		}
	} else if failed && relay != a && relay != b && !s.relayAdmissionHeld(relay, members) {
		endpoints := relayClientEndpoints(s.config, relay)
		endpoint := chooseRelayEndpoint(endpoints, relayEndpoint(s.config, relay), pair.first, pair.second)
		p := &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, Kind: fleet.PathRelay, RelayEndpoint: endpoint}
		if s.relayTested(a, b, relay, endpoint) && slices.ContainsFunc(s.paths.endpoints[relay.GetServerId()], func(ep *agentv1.MeshPathProbeEndpoint) bool {
			return ep.GetKind() == fleet.PathRelay && ep.GetAddress() == endpoint
		}) {
			graph := proto.CloneOf(s.config)
			graph.Paths = append(graph.Paths, p)
			if !s.restrictedRelayUnavailable(graph, members) {
				alternatives = append(alternatives, measuredAlternative{p, s.rejectedPath(live, p, relay)})
			}
		}
	}
	return alternatives
}

const waitRelayRollback = "Wait for the next path check before reviewing the relay move. Every pair needs a passing check on the installed address"

func (s snapshot) relayGroupRollbackReady(live *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) bool {
	group := relayGroup(s.config, live.GetFirstServer())
	endpoint := clientRelayEndpoint(s.config, relay, live.GetFirstServer())
	return !slices.ContainsFunc(s.config.GetPaths(), func(path *spec.FleetMeshPath) bool {
		a, b := members[path.GetFirstServer()], members[path.GetSecondServer()]
		return path.GetKind() == fleet.PathRelay && group[path.GetFirstServer()] &&
			(cmp.Or(path.GetRelayEndpoint(), legacyRelayEndpoint(relay)) != endpoint || s.retainedIngress(path, relay) != nil ||
				!s.currentEcho(path, a, b, relay).answering(s.paths.now) || !s.currentEcho(path, b, a, relay).answering(s.paths.now))
	})
}

func (s snapshot) measuredRelayGroup(live *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) string {
	if s.restrictedRelayUnavailable(s.config, members) {
		return ""
	}
	group := relayGroup(s.config, live.GetFirstServer())
	current := clientRelayEndpoint(s.config, relay, live.GetFirstServer())
	for _, ep := range s.paths.endpoints[relay.GetServerId()] {
		if ep.GetKind() != fleet.PathRelay || ep.GetAddress() == current {
			continue
		}
		if !slices.ContainsFunc(s.config.GetPaths(), func(path *spec.FleetMeshPath) bool {
			a, b := members[path.GetFirstServer()], members[path.GetSecondServer()]
			return path.GetKind() == fleet.PathRelay && group[path.GetFirstServer()] &&
				(!s.handoffCapable(a) || !s.handoffCapable(b) || !s.relayLegsTested(a, b, relay, ep.GetAddress()))
		}) {
			return ep.GetAddress()
		}
	}
	return ""
}

func (s snapshot) reviewPathChange(change *v1.ServerMeshPathSwitch) (*spec.FleetMesh, []revision.Note, error) {
	pair := pairOf(change.GetFirstServerId(), change.GetSecondServerId())
	live := fleet.ReviewedPath(s.config, pair.first, pair.second)
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	if live.GetKind() == fleet.PathRelay && change.GetKind() == fleet.PathRelay &&
		s.measuredRelayGroup(live, members, relay) != "" && !s.relayGroupRollbackReady(live, members, relay) {
		return nil, nil, fault.New(revision.ErrStale, waitRelayRollback)
	}
	for _, candidate := range s.reviewedAlternatives(live, members, relay) {
		if candidate.GetKind() != change.GetKind() {
			continue
		}
		next := proto.CloneOf(s.config)
		var group map[string]bool
		if live.GetKind() == fleet.PathRelay && candidate.GetKind() == fleet.PathRelay {
			group = relayGroup(s.config, pair.first)
		}
		for i, path := range s.config.GetPaths() {
			if path != live && (group == nil || path.GetKind() != fleet.PathRelay || !group[path.GetFirstServer()]) {
				continue
			}
			selected := proto.CloneOf(candidate)
			if group != nil {
				selected = pathSelection(path)
				selected.RelayEndpoint = candidate.GetRelayEndpoint()
			}
			selected.Previous = pathSelection(path)
			if path.GetKind() == fleet.PathRelay {
				selected.PreviousRelayIdentity = fleet.RelayIdentity(relay)
			}
			selected.SwitchedUnix, selected.SwitchReason = s.paths.now.Unix(), fleet.PathRecovered
			if group != nil {
				selected.SwitchReason = fleet.PathRelayMoved
			} else if s.reviewPathFailed(live, members[pair.first], members[pair.second], relay) {
				selected.SwitchReason = fleet.PathReviewedFallback
			}
			selected.LastGood, selected.SwitchBackoff = path.GetLastGood(), path.GetSwitchBackoff()
			a, b := members[path.GetFirstServer()], members[path.GetSecondServer()]
			// One lost echo at review time must not forfeit the rollback target.
			if s.currentEcho(path, a, b, relay).answering(s.paths.now) && s.currentEcho(path, b, a, relay).answering(s.paths.now) {
				selected.LastGood = selected.GetPrevious()
			} else if proto.Equal(selected.GetLastGood(), selected.GetPrevious()) {
				selected.LastGood = nil
			}
			s.rememberRejection(selected, path, false)
			next.Paths[i] = selected
		}
		return next, s.describePathChanges(next), nil
	}
	return nil, nil, fault.New(revision.ErrStale, "the measured private network path is no longer available. Check the pair and review a new plan")
}

func (s snapshot) reviewedSwitchStillEligible(path, live *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, old, selected *spec.FleetMeshMember) bool {
	if !bytes.Equal(fleet.RelayIdentity(old), fleet.RelayIdentity(selected)) ||
		live.GetKind() == fleet.PathRelay && fleet.PreviousPath(path, old) == nil {
		return false
	}
	if path.GetSwitchReason() == fleet.PathRelayMoved && relayMove(path) {
		endpoint := s.measuredRelayGroup(live, members, old)
		return endpoint != "" && endpoint == path.GetRelayEndpoint() &&
			proto.Equal(path.GetLastGood(), pathSelection(live)) && s.relayGroupRollbackReady(live, members, old)
	}
	// A draft's rollback target reflects readiness at planning. Recheck it at
	// apply, as a relay move does, so a stale pass can't arm a dead path.
	if path.GetLastGood() != nil && proto.Equal(path.GetLastGood(), pathSelection(live)) {
		a, b := members[live.GetFirstServer()], members[live.GetSecondServer()]
		if !s.currentEcho(live, a, b, old).answering(s.paths.now) || !s.currentEcho(live, b, a, old).answering(s.paths.now) {
			return false
		}
	}
	return slices.ContainsFunc(s.reviewedAlternatives(live, members, old), func(p *spec.FleetMeshPath) bool {
		return proto.Equal(p, pathSelection(path))
	})
}

func matchesRestore(before, expected, desired *spec.FleetMesh, now time.Time) bool {
	if expected == nil || len(expected.GetPaths()) != len(desired.GetPaths()) {
		return false
	}
	// Revalidation can cross a second boundary after building the revision.
	for i, path := range expected.GetPaths() {
		if proto.Equal(path, before.GetPaths()[i]) {
			continue
		}
		epoch := desired.GetPaths()[i].GetSwitchedUnix()
		if epoch > now.Unix() || epoch < now.Add(-5*time.Second).Unix() {
			return false
		}
		path.SwitchedUnix = epoch
		path.RetryAfterUnix -= now.Unix() - epoch
		row := rejectionFor(path, path.GetPrevious())
		if row == nil {
			return false
		}
		row.RetryAfterUnix = path.GetRetryAfterUnix()
	}
	return proto.Equal(expected, desired)
}
