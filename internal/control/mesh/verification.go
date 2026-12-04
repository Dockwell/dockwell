// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"maps"
	"net/netip"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	pathPrepareTime  = time.Minute
	pathPreviousTime = 45 * time.Second
)

type trialFailureKey struct {
	pair                       pathPair
	kind, first, second, relay string
}

func trialFailure(path *spec.FleetMeshPath) trialFailureKey {
	return trialFailureKey{
		pairOf(path.GetFirstServer(), path.GetSecondServer()), path.GetKind(),
		path.GetFirstEndpoint(), path.GetSecondEndpoint(), path.GetRelayEndpoint(),
	}
}

type pathTrial struct {
	id       string
	deadline time.Time
	revision int
	paths    map[pathPair]*spec.FleetMeshPath
	agents   map[string]*agentv1.MeshPathLease
	streams  map[string]string
	started  bool
	ready    bool
	rejected map[pathPair]*spec.FleetMeshPath
	// A shadow lease proves a working pair's faster path (#1031): the
	// agents' shadow keys, the working selections it may replace, and when
	// the later pass arrived.
	shadow bool
	keys   map[string][]byte
	live   map[pathPair]*spec.FleetMeshPath
	passed time.Time
}

// At most one failed pair prepares at once. Repeated
// reports never renew a trial, and a restart requires fresh verification.
func (m *Manager) prepareTrial(s snapshot, candidates map[pathPair]*spec.FleetMeshPath) map[pathPair]*spec.FleetMeshPath {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.removalGeneration != m.removalGeneration {
		return nil
	}
	now := s.paths.now
	member := s.membersInFleet()
	relay := member[s.config.GetRelayServer()]
	if active := m.pathTrial; active != nil {
		failed := (active.started || active.shadow) && slices.ContainsFunc(slices.Sorted(maps.Keys(active.agents)), func(id string) bool {
			return s.paths.connected[id] && s.reports[id].GetTrialFailedLease() == active.id
		})
		switch {
		case s.revision != active.revision:
			m.pathTrial = nil
		case len(active.rejected) != 0:
			return nil
		case active.shadow && len(candidates) != 0:
			// Fallback first: a pair that needs fallback cancels a recovery
			// lease at once, with no rejection and no dwell.
			m.pathTrial = nil
		case active.shadow && !active.passed.IsZero() && (!now.Before(active.deadline) || now.Sub(active.passed) > recoveryCommitMax):
			// Proven, but the commit window closed: nothing moved, nothing to reject.
			m.pathTrial = nil
			m.nextPathTrial = now.Add(pathDwell)
		case active.shadow && (failed || !now.Before(active.deadline)):
			m.shadowTrialEnded(s, active, now)
			if len(active.rejected) != 0 {
				return nil
			}
			m.pathTrial = nil
		case failed || !now.Before(active.deadline):
			if m.failedPathTrials == nil {
				m.failedPathTrials = make(map[trialFailureKey]time.Time)
			}
			for pair, path := range active.paths {
				m.failedPathTrials[trialFailure(path)] = now.Add(pathHold)
				if active.started {
					if active.rejected == nil {
						active.rejected = make(map[pathPair]*spec.FleetMeshPath)
					}
					live := fleet.ReviewedPath(s.config, pair.first, pair.second)
					active.rejected[pair] = rejectedTrialPath(live, path, now)
				}
			}
			m.nextPathTrial = now.Add(pathDwell)
			if len(active.rejected) != 0 {
				return nil
			}
			m.pathTrial = nil
		case active.shadow && !s.recoveryStillValid(active, member, relay):
			// No dwell: if its working path failed, fallback starts at once.
			m.pathTrial = nil
		case active.shadow:
			return maps.Clone(active.paths)
		case slices.ContainsFunc(slices.Collect(maps.Values(active.paths)), func(path *spec.FleetMeshPath) bool {
			a, b := path.GetFirstServer(), path.GetSecondServer()
			return !s.paddedPath(path, relay) || !s.fallbackFailed(fleet.ReviewedPath(s.config, a, b), member[a], member[b], relay)
		}):
			m.pathTrial = nil
			m.nextPathTrial = now.Add(pathDwell)
		case active.started:
			return maps.Clone(active.paths)
		default:
			if !slices.ContainsFunc(slices.SortedFunc(maps.Keys(active.paths), comparePathPair), func(pair pathPair) bool {
				return !proto.Equal(pathSelection(active.paths[pair]), pathSelection(candidates[pair]))
			}) {
				return maps.Clone(active.paths)
			}
			m.pathTrial = nil
			m.nextPathTrial = now.Add(pathDwell)
		}
	}

	if now.Before(m.nextPathTrial) || len(candidates) == 0 || s.hasPathOverlap(relay) {
		return nil
	}

	proven := make(map[pathPair]*spec.FleetMeshPath, len(candidates))
	for pair, path := range candidates {
		if live := fleet.ReviewedPath(s.config, pair.first, pair.second); live != nil &&
			s.fallbackFailed(live, member[pair.first], member[pair.second], relay) &&
			s.trialProblem(live, path, relay) == "" && relayTrialApproved(s.config, live, path, relay) && s.paddedPath(path, relay) &&
			s.reports[pair.first].GetSupportsPaddedPathProbes() && s.reports[pair.second].GetSupportsPaddedPathProbes() {
			proven[pair] = path
		}
	}
	if len(proven) == 0 {
		return nil
	}
	chosen := slices.SortedFunc(maps.Keys(proven), comparePathPair)[0]
	stage := map[pathPair]*spec.FleetMeshPath{chosen: proven[chosen]}

	trial := &pathTrial{
		id: rand.Text(), deadline: now.Add(pathPrepareTime).Truncate(time.Second), revision: s.revision,
		paths: stage, agents: make(map[string]*agentv1.MeshPathLease), streams: make(map[string]string),
	}
	lease := func(id string) *agentv1.MeshPathLease {
		if trial.agents[id] == nil {
			trial.agents[id] = &agentv1.MeshPathLease{Id: trial.id, ExpiresUnix: trial.deadline.Unix()}
			trial.streams[id] = s.paths.identities[id]
		}
		return trial.agents[id]
	}
	for pair, selected := range stage {
		live := fleet.ReviewedPath(s.config, pair.first, pair.second)
		if live == nil {
			return nil
		}
		mtu := min(cmp.Or(fleet.PathMTU(live.GetKind()), fleet.MTU), fleet.PathMTU(selected.GetKind()))
		for _, ends := range [][2]string{{pair.first, pair.second}, {pair.second, pair.first}} {
			from, to := ends[0], ends[1]
			next := s.echoSelection(selected, member[from], member[to], relay)
			l := lease(from)
			l.TrialPeers = append(l.TrialPeers, &agentv1.MeshPathTrialPeer{
				ServerId: to, Endpoint: next.endpoint, RelayEndpoint: next.relay, Mtu: mtu, Initiate: from == pair.first,
			})
		}
		if selected.GetKind() == fleet.PathRelay {
			lease(relay.GetServerId())
		}
	}
	m.pathTrial = trial
	return maps.Clone(trial.paths)
}

func (s snapshot) hasPathOverlap(relay *spec.FleetMeshMember) bool {
	return slices.ContainsFunc(s.config.GetPaths(), func(path *spec.FleetMeshPath) bool {
		return s.retainedIngress(path, relay) != nil
	})
}

// The caller holds m.mu. A fallback advances only on the exact prepared
// digests, then on the restored digests and live verdicts for that lease.
func (m *Manager) fallbackAcknowledged(trial *pathTrial, now time.Time) bool {
	if trial.shadow || len(trial.agents) == 0 || !now.Before(trial.deadline) {
		return false
	}
	for id, participant := range trial.agents {
		stream := m.streams[id]
		if stream == nil || m.removed[id] || stream.probeIdentity != trial.streams[id] {
			return false
		}
		policy := stream.last
		lease := policy.GetPathLease()
		activated := trial.started && len(participant.GetTrialPeers()) != 0
		if lease.GetId() != trial.id || lease.GetTrialStart() != activated {
			return false
		}
		if activated {
			report := m.reports[id]
			if report.GetTrialPassedLease() != trial.id || report.GetTrialFailedLease() == trial.id {
				return false
			}
			policy = lease.GetSettled()
		}
		if !bytes.Equal(stream.reported, fleet.PolicyDigest(policy)) {
			return false
		}
	}
	return true
}

// The caller holds the distribution lock through the ensuing queue writes.
func (m *Manager) trialStillFailed(s snapshot, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) bool {
	trial := m.pathTrial
	if trial != nil && trial.shadow {
		return s.recoveryStillValid(trial, members, relay)
	}
	if trial == nil || trial.revision != s.revision || !s.paths.now.Before(trial.deadline) || s.hasPathOverlap(relay) {
		return false
	}
	for id, identity := range trial.streams {
		if !s.handoffCapable(members[id]) || !s.reports[id].GetSupportsPaddedPathProbes() || s.paths.identities[id] != identity {
			return false
		}
	}
	for pair, candidate := range trial.paths {
		live := fleet.ReviewedPath(s.config, pair.first, pair.second)
		if !s.fallbackFailed(live, members[pair.first], members[pair.second], relay) || !s.paddedPath(candidate, relay) {
			return false
		}
	}
	return true
}

func comparePathPair(a, b pathPair) int {
	return cmp.Or(cmp.Compare(a.first, b.first), cmp.Compare(a.second, b.second))
}

const maxTrialRejections = 32

func rejectionFor(live, candidate *spec.FleetMeshPath) *spec.FleetMeshPathRejection {
	selection := pathSelection(candidate)
	for _, row := range live.GetRejectedTrials() {
		if proto.Equal(row.GetSelection(), selection) {
			return row
		}
	}
	return nil
}

func putRejection(path *spec.FleetMeshPath, row *spec.FleetMeshPathRejection) {
	path.RejectedTrials = slices.DeleteFunc(slices.Clone(path.GetRejectedTrials()), func(old *spec.FleetMeshPathRejection) bool {
		return proto.Equal(old.GetSelection(), row.GetSelection())
	})
	path.RejectedTrials = append(path.RejectedTrials, row)
	if len(path.RejectedTrials) > maxTrialRejections {
		path.RejectedTrials = path.RejectedTrials[len(path.RejectedTrials)-maxTrialRejections:]
	}
}

func rejectedTrialPath(live, candidate *spec.FleetMeshPath, now time.Time) *spec.FleetMeshPath {
	next := proto.CloneOf(live)
	delay := uint32(600)
	if last := rejectionFor(live, candidate); last != nil {
		delay = min(max(delay, last.GetRetrySeconds()*2), 86400)
	}
	selection := pathSelection(candidate)
	next.Rejected = selection
	next.TrialRetrySeconds, next.RetryAfterUnix = delay, now.Add(time.Duration(delay)*time.Second).Unix()
	putRejection(next, &spec.FleetMeshPathRejection{Selection: selection, RetryAfterUnix: next.GetRetryAfterUnix(), RetrySeconds: delay})
	return next
}

const (
	trialAsymmetric    = "Automatic handoff needs two fixed endpoints. Review a tested endpoint to change this path"
	trialSameAddress   = "Automatic handoff cannot isolate two UDP ports on the same address. Review the tested endpoint to change this path"
	trialSharedIngress = "Automatic handoff needs an exclusive candidate source. Review the path to change it"
	trialLiveRelay     = "Review the relay address change to move a working relay path"
)

func (s snapshot) trialProblem(live, candidate *spec.FleetMeshPath, relay *spec.FleetMeshMember) string {
	members := s.membersInFleet()
	pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
	if live.GetKind() == fleet.PathRelay && candidate.GetKind() == fleet.PathRelay {
		return trialLiveRelay
	}
	for _, ends := range [][2]string{{pair.first, pair.second}, {pair.second, pair.first}} {
		from, to := ends[0], ends[1]
		previous := s.echoSelection(live, members[from], members[to], relay)
		next := s.echoSelection(candidate, members[from], members[to], relay)
		old, oldErr := fleet.Endpoint(previous.endpoint)
		newEndpoint, newErr := fleet.Endpoint(next.endpoint)
		if oldErr != nil || newErr != nil {
			return trialAsymmetric
		}
		if old == newEndpoint {
			continue
		}
		if old.Addr() == newEndpoint.Addr() {
			return trialSameAddress
		}
		for _, path := range s.config.GetPaths() {
			a, b := path.GetFirstServer(), path.GetSecondServer()
			if a != from && b != from {
				continue
			}
			other := a
			if other == from {
				other = b
			}
			if path.GetKind() != fleet.PathRelay && (fleet.PathEndpoint(path, other) == "" ||
				path.GetKind() != fleet.PathLegacy && fleet.PathEndpoint(path, from) == "") {
				return trialSharedIngress
			}
			endpoint, err := fleet.Endpoint(s.echoSelection(path, members[from], members[other], relay).endpoint)
			if other != to && err == nil && endpoint.Addr() == newEndpoint.Addr() {
				return trialSharedIngress
			}
		}
	}
	return ""
}

func relayTrialApproved(config *spec.FleetMesh, live, candidate *spec.FleetMeshPath, relay *spec.FleetMeshMember) bool {
	return candidate.GetKind() != fleet.PathRelay ||
		fleet.PathDestinationApproved(config, relay.GetServerId(), fleet.PathRelay, cmp.Or(candidate.GetRelayEndpoint(), legacyRelayEndpoint(relay))) ||
		proto.Equal(pathSelection(candidate), fleet.PreviousPath(live, relay))
}

func approvedRejection(config *spec.FleetMesh, selection *spec.FleetMeshPath) bool {
	if selection.GetKind() == fleet.PathRelay {
		return fleet.PathDestinationApproved(config, config.GetRelayServer(), fleet.PathRelay, selection.GetRelayEndpoint())
	}
	for _, id := range []string{selection.GetFirstServer(), selection.GetSecondServer()} {
		if endpoint := fleet.PathEndpoint(selection, id); endpoint != "" && !fleet.PathDestinationApproved(config, id, selection.GetKind(), endpoint) {
			return false
		}
	}
	return true
}

func prunePathHistory(path *spec.FleetMeshPath, config *spec.FleetMesh, relay *spec.FleetMeshMember) *spec.FleetMeshPath {
	if path == nil {
		return nil
	}
	out := proto.CloneOf(path)
	if out.GetPrevious().GetKind() == fleet.PathRelay && fleet.PreviousPath(out, relay) == nil {
		out.Previous, out.PreviousRelayIdentity = nil, nil
	}
	if out.GetRejected() != nil && !approvedRejection(config, out.GetRejected()) {
		out.Rejected, out.TrialRetrySeconds, out.RetryAfterUnix = nil, 0, 0
	}
	out.RejectedTrials = slices.DeleteFunc(out.GetRejectedTrials(), func(row *spec.FleetMeshPathRejection) bool {
		return !approvedRejection(config, row.GetSelection())
	})
	return out
}

func (m *Manager) rejectedPaths(s snapshot) *spec.FleetMesh {
	m.mu.Lock()
	defer m.mu.Unlock()
	if trial := m.pathTrial; trial != nil && trial.revision == s.revision && len(trial.rejected) != 0 {
		next := proto.CloneOf(s.config)
		for i, path := range next.GetPaths() {
			if rejected := trial.rejected[pairOf(path.GetFirstServer(), path.GetSecondServer())]; rejected != nil {
				next.Paths[i] = rejected
			}
		}
		return next
	}
	return nil
}

func (m *Manager) verifiedRejection(path *spec.FleetMeshPath) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.pathTrial
	return t != nil && proto.Equal(t.rejected[pairOf(path.GetFirstServer(), path.GetSecondServer())], path)
}

func (m *Manager) verifiedSelection(path *spec.FleetMeshPath, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.pathTrial
	if t == nil || !t.ready || !now.Before(t.deadline) || !t.shadow && !m.fallbackAcknowledged(t, now) {
		return false
	}
	selection := proto.CloneOf(t.paths[pairOf(path.GetFirstServer(), path.GetSecondServer())])
	if selection == nil {
		return false
	}
	selection.SwitchedUnix = path.GetSwitchedUnix()
	return proto.Equal(selection, path)
}

// The transit client has a single relay WireGuard peer. During a relay address
// change both receive addresses are kept while all clients still send to the old one.
func armTransit(transit *agentv1.MeshTransit, path *spec.FleetMeshPath) {
	if path.GetKind() != fleet.PathRelay || len(transit.GetPeers()) != 1 || !transit.GetPeers()[0].GetKeepAlive() {
		return
	}
	p := transit.GetPeers()[0]
	addr, err := netip.ParseAddrPort(path.GetRelayEndpoint())
	if err != nil {
		return
	}
	ip := addr.Addr().String()
	if ip != p.GetOuterAddress() && !slices.Contains(p.GetAlternateOuterAddresses(), ip) {
		p.AlternateOuterAddresses = append(p.AlternateOuterAddresses, ip)
	}
}

type probeStability struct {
	since, latest time.Time
	grant         string
}

// A preferred direction has to stay good across probe rounds. A new grant,
// explicit failure or gap in corroboration starts its recovery hold again.
func (m *Manager) stablePathProbes(s snapshot) map[pathProbeKey]probeStability {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := make(map[pathProbeKey]probeStability)
	for key, row := range s.paths.results {
		if row.GetOutcome() != fleet.ProbePassed {
			continue
		}
		checked := time.Unix(row.GetCheckedUnix(), 0)
		prior := m.stableProbes[key]
		if prior.grant != row.GetGrantId() || s.paths.now.Sub(prior.latest) > 50*time.Second {
			prior = probeStability{}
		}
		if s.sampleCount(key, true) == 0 {
			// The sender's result and receiver's receipt can arrive separately.
			if !prior.since.IsZero() && s.paths.now.Sub(checked) <= 15*time.Second {
				next[key] = prior
			}
			continue
		}
		if prior.since.IsZero() {
			prior = probeStability{since: checked, grant: row.GetGrantId()}
		}
		prior.latest = checked
		next[key] = prior
	}
	m.stableProbes = next
	return next
}
