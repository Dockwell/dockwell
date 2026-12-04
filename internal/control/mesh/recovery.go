// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// Automatic return to a faster path, or to another relay address, while the
// current path works (#1031). The candidate proves itself on a shadow
// tunnel in each agent's own namespace, then moves with the shipped handoff.
// Pairs that miss a rule here keep the reviewed Switch to.
const (
	recoveryHold      = 10 * time.Minute
	recoveryCommitMin = 5 * time.Second
	recoveryCommitMax = 15 * time.Second
	recoveryConfirm   = 30 * time.Second
)

// Why a measured switch waits for review. Status shows the code.
const (
	recoveryScheduled   = "recovery_scheduled"
	recoveryAgentUpdate = "recovery_agent_update"
	recoveryEndpoints   = "recovery_endpoints"
	recoveryExclusive   = "recovery_exclusive"
	recoveryHolding     = "recovery_holding"
	recoveryRejected    = "recovery_rejected"
	recoveryOverlap     = "recovery_overlap"
	recoveryNotWorking  = "recovery_not_working"
)

// recoveryEnds are the agents a candidate's proof needs, and for a relay
// address move, the group's relayed paths.
func (s snapshot) recoveryEnds(live, candidate *spec.FleetMeshPath, relay *spec.FleetMeshMember) ([]string, []*spec.FleetMeshPath) {
	if live.GetKind() == fleet.PathRelay && candidate.GetKind() == fleet.PathRelay {
		group := relayGroup(s.config, live.GetFirstServer())
		var paths []*spec.FleetMeshPath
		ids := []string{relay.GetServerId()}
		for _, path := range s.config.GetPaths() {
			if path.GetKind() == fleet.PathRelay && group[path.GetFirstServer()] {
				paths = append(paths, path)
			}
		}
		for id := range group {
			ids = append(ids, id)
		}
		slices.Sort(ids[1:])
		return ids, paths
	}
	return []string{live.GetFirstServer(), live.GetSecondServer()}, []*spec.FleetMeshPath{live}
}

// recoveryKeys are the directions whose padded proof has to hold.
func (s snapshot) recoveryKeys(candidate *spec.FleetMeshPath, group []*spec.FleetMeshPath, relay *spec.FleetMeshMember) []pathProbeKey {
	if candidate.GetKind() != fleet.PathRelay {
		return s.pathKeys(candidate, relay)
	}
	seen := map[pathProbeKey]bool{}
	var keys []pathProbeKey
	for _, path := range group {
		moved := pathSelection(path)
		moved.RelayEndpoint = candidate.GetRelayEndpoint()
		for _, key := range s.pathKeys(moved, relay) {
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// recoveryProblem says why a measured candidate needs review, or "" when a
// shadow proof may move the working path on its own. The controller checks
// it under the queue lock; each agent checks its end again.
func (s snapshot) recoveryProblem(live, candidate *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) string {
	return s.recoveryCheck(live, candidate, members, relay, false)
}

// recoveryCheck is recoveryProblem. Settled judges the candidate as if every
// switch in flight had settled: it skips the overlap gate, which lifts on its
// own, so what keeps a candidate for review shows through it.
func (s snapshot) recoveryCheck(live, candidate *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember, settled bool) string {
	if live == nil || candidate == nil {
		return recoveryNotWorking
	}
	pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
	a, b := members[pair.first], members[pair.second]
	relayMove := live.GetKind() == fleet.PathRelay && candidate.GetKind() == fleet.PathRelay
	if candidate.GetKind() == fleet.PathRelay && !relayMove {
		return recoveryEndpoints // moving onto a relay is never faster
	}
	ids, group := s.recoveryEnds(live, candidate, relay)
	for _, id := range ids {
		if !s.handoffCapable(members[id]) || !s.reports[id].GetSupportsShadowRecovery() || !s.reports[id].GetSupportsPaddedPathProbes() {
			return recoveryAgentUpdate
		}
	}
	for _, path := range group {
		x, y := members[path.GetFirstServer()], members[path.GetSecondServer()]
		// Working means the latest echo passed and the path is answering
		// under the fallback hysteresis, so the rollback target it arms is one
		// restoreReviewedPaths will restore.
		left, right := s.currentEcho(path, x, y, relay), s.currentEcho(path, y, x, relay)
		if s.reviewPathFailed(path, x, y, relay) || !left.passed || !right.passed || !left.answering(s.paths.now) || !right.answering(s.paths.now) {
			return recoveryNotWorking
		}
	}
	if !settled && (s.paths.now.Before(previousIngressUntil(live)) || s.hasPathOverlap(relay) || s.relayAdmissionHeld(relay, members)) {
		return recoveryOverlap
	}
	if s.rejectedPath(live, candidate, relay) || s.paths.now.Before(s.paths.failedPathTrials[trialFailure(candidate)]) {
		return recoveryRejected
	}
	if relayMove {
		old, oldErr := fleet.Endpoint(cmp.Or(live.GetRelayEndpoint(), legacyRelayEndpoint(relay)))
		next, nextErr := fleet.Endpoint(candidate.GetRelayEndpoint())
		if oldErr != nil || nextErr != nil {
			return recoveryEndpoints
		}
		if old.Addr() == next.Addr() || s.sharedRelaySource(group, candidate, relay) {
			return recoveryExclusive // both relay addresses must arrive on different local addresses
		}
	} else {
		if candidate.GetFirstEndpoint() == "" || candidate.GetSecondEndpoint() == "" {
			return recoveryEndpoints
		}
		switch s.trialProblem(live, candidate, relay) {
		case "":
		case trialAsymmetric:
			return recoveryEndpoints
		default:
			return recoveryExclusive
		}
		// A listener that admits any source can't show the tuple unused.
		for _, end := range []*spec.FleetMeshMember{a, b} {
			if slices.ContainsFunc(s.config.GetPaths(), func(path *spec.FleetMeshPath) bool {
				return (path.GetFirstServer() == end.GetServerId() || path.GetSecondServer() == end.GetServerId()) &&
					path.GetKind() != fleet.PathRelay && (path.GetFirstEndpoint() == "" || path.GetSecondEndpoint() == "")
			}) {
				return recoveryExclusive
			}
		}
	}
	for _, key := range s.recoveryKeys(candidate, group, relay) {
		held := s.paths.stable[key].since
		if held.IsZero() || s.paths.now.Sub(held) < recoveryHold ||
			s.countPathSamples(key, s.paths.padded[key], true, fleet.PathProbePayload(key.kind)) < 2 {
			return recoveryHolding
		}
		if relayMove && s.paths.results[key].GetObservedSource() == "" {
			return recoveryHolding
		}
	}
	return ""
}

// recoveryLease picks the first working pair, or relay group, whose measured
// faster path may move on its own, and builds the staged selection and the
// shadow legs for each agent.
func (s snapshot) recoveryLease() (map[pathPair]*spec.FleetMeshPath, map[string][]*agentv1.MeshPathTrialPeer, map[string][]*agentv1.MeshShadowLeg) {
	if !s.config.GetReviewedPaths() {
		return nil, nil, nil
	}
	s.paths.endpoints = s.reviewedProbeEndpoints()
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	lives := slices.Clone(s.config.GetPaths())
	slices.SortFunc(lives, func(x, y *spec.FleetMeshPath) int {
		return comparePathPair(pairOf(x.GetFirstServer(), x.GetSecondServer()), pairOf(y.GetFirstServer(), y.GetSecondServer()))
	})
	for _, live := range lives {
		for _, candidate := range s.reviewedAlternatives(live, members, relay) {
			if s.recoveryProblem(live, candidate, members, relay) != "" {
				continue
			}
			if candidate.GetKind() == fleet.PathRelay {
				return s.relayRecoveryLease(live, candidate, members, relay)
			}
			return s.directRecoveryLease(live, candidate, members, relay)
		}
	}
	return nil, nil, nil
}

// returned is the selection the move commits: the candidate, with the
// working path as previous and last known good.
func (s snapshot) returned(live, candidate *spec.FleetMeshPath, relay *spec.FleetMeshMember, reason string) *spec.FleetMeshPath {
	next := pathSelection(candidate)
	next.Previous, next.LastGood = pathSelection(live), pathSelection(live)
	if live.GetKind() == fleet.PathRelay {
		next.PreviousRelayIdentity = fleet.RelayIdentity(relay)
	}
	next.SwitchReason, next.SwitchedUnix, next.SwitchBackoff = reason, s.paths.now.Unix(), live.GetSwitchBackoff()
	s.rememberRejection(next, live, false)
	return next
}

func (s snapshot) directRecoveryLease(live, candidate *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) (map[pathPair]*spec.FleetMeshPath, map[string][]*agentv1.MeshPathTrialPeer, map[string][]*agentv1.MeshShadowLeg) {
	pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
	stage := map[pathPair]*spec.FleetMeshPath{pair: s.returned(live, candidate, relay, fleet.PathReturned)}
	rows := map[string][]*agentv1.MeshPathTrialPeer{}
	legs := map[string][]*agentv1.MeshShadowLeg{}
	mtu := min(cmp.Or(fleet.PathMTU(live.GetKind()), fleet.MTU), fleet.PathMTU(candidate.GetKind()))
	inner := map[string]string{pair.first: "192.0.2.1", pair.second: "192.0.2.2"}
	for _, ends := range [][2]string{{pair.first, pair.second}, {pair.second, pair.first}} {
		from, to := ends[0], ends[1]
		next := s.echoSelection(candidate, members[from], members[to], relay)
		rows[from] = append(rows[from], &agentv1.MeshPathTrialPeer{
			ServerId: to, Endpoint: next.endpoint, RelayEndpoint: next.relay, Mtu: mtu, Initiate: from == pair.first,
		})
		legs[from] = append(legs[from], &agentv1.MeshShadowLeg{
			ServerId: to, Remote: fleet.PathEndpoint(candidate, to), Local: fleet.PathEndpoint(candidate, from),
			Address: inner[from], PeerAddress: inner[to], Mtu: fleet.RecoveryCeiling(candidate.GetKind()), Initiate: from == pair.first,
		})
	}
	return stage, rows, legs
}

func (s snapshot) relayRecoveryLease(live, candidate *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) (map[pathPair]*spec.FleetMeshPath, map[string][]*agentv1.MeshPathTrialPeer, map[string][]*agentv1.MeshShadowLeg) {
	ids, group := s.recoveryEnds(live, candidate, relay)
	endpoint, err := fleet.Endpoint(candidate.GetRelayEndpoint())
	if err != nil {
		return nil, nil, nil
	}
	stage := map[pathPair]*spec.FleetMeshPath{}
	rows := map[string][]*agentv1.MeshPathTrialPeer{}
	legs := map[string][]*agentv1.MeshShadowLeg{}
	for _, path := range group {
		moved := pathSelection(path)
		moved.RelayEndpoint = candidate.GetRelayEndpoint()
		pair := pairOf(path.GetFirstServer(), path.GetSecondServer())
		stage[pair] = s.returned(path, moved, relay, fleet.PathRelayReturned)
		for _, ends := range [][2]string{{pair.first, pair.second}, {pair.second, pair.first}} {
			from, to := ends[0], ends[1]
			next := s.echoSelection(moved, members[from], members[to], relay)
			rows[from] = append(rows[from], &agentv1.MeshPathTrialPeer{
				ServerId: to, Endpoint: next.endpoint, RelayEndpoint: next.relay, Mtu: fleet.PathMTU(fleet.PathRelay), Initiate: from == pair.first,
			})
		}
	}
	unspecified := netip.IPv4Unspecified()
	if endpoint.Addr().Is6() {
		unspecified = netip.IPv6Unspecified()
	}
	relayID := relay.GetServerId()
	for i, client := range ids[1:] {
		source, err := netip.ParseAddr(s.paths.results[pathProbeKey{client, relayID, fleet.PathRelay, candidate.GetRelayEndpoint()}].GetObservedSource())
		if err != nil {
			return nil, nil, nil
		}
		address := "192.0.2." + strconv.Itoa(i+2)
		legs[client] = append(legs[client], &agentv1.MeshShadowLeg{
			ServerId: relayID, Remote: endpoint.String(), Local: netip.AddrPortFrom(unspecified, fleet.TransitPort).String(),
			Address: address, PeerAddress: "192.0.2.1", Mtu: fleet.TransitMTU, Initiate: true,
		})
		// The relay learns each client's port; a NAT in front of it may choose it.
		legs[relayID] = append(legs[relayID], &agentv1.MeshShadowLeg{
			ServerId: client, Remote: netip.AddrPortFrom(source, 0).String(), Local: endpoint.String(),
			Address: "192.0.2.1", PeerAddress: address, Mtu: fleet.TransitMTU,
		})
	}
	return stage, rows, legs
}

// prepareRecovery opens a shadow lease when no lease is active. One lease
// runs at a time, fallback first.
func (m *Manager) prepareRecovery(s snapshot, handoffs map[pathPair]*spec.FleetMeshPath) map[pathPair]*spec.FleetMeshPath {
	if len(handoffs) != 0 {
		return nil // fallback first, even when its trial can't start yet
	}
	stage, rows, legs := s.recoveryLease()
	if len(stage) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.removalGeneration != m.removalGeneration || m.pathTrial != nil || s.paths.now.Before(m.nextPathTrial) {
		return nil
	}
	now := s.paths.now
	trial := &pathTrial{
		id: rand.Text(), deadline: now.Add(pathPrepareTime).Truncate(time.Second), revision: s.revision,
		paths: stage, agents: make(map[string]*agentv1.MeshPathLease), streams: make(map[string]string),
		shadow: true, keys: make(map[string][]byte), live: make(map[pathPair]*spec.FleetMeshPath),
	}
	for pair := range stage {
		trial.live[pair] = pathSelection(fleet.ReviewedPath(s.config, pair.first, pair.second))
	}
	for _, id := range slices.Sorted(maps.Keys(legs)) {
		trial.agents[id] = &agentv1.MeshPathLease{
			Id: trial.id, ExpiresUnix: trial.deadline.Unix(), Shadow: true, TrialPeers: rows[id], ShadowLegs: legs[id],
		}
		trial.streams[id] = s.paths.identities[id]
	}
	m.pathTrial = trial
	return maps.Clone(stage)
}

// recoveryStillValid repeats the gate under the lock that writes the queue:
// the same streams, the same working selections, and no failure.
func (s snapshot) recoveryStillValid(trial *pathTrial, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) bool {
	if trial.revision != s.revision || !s.paths.now.Before(trial.deadline) {
		return false
	}
	for id, identity := range trial.streams {
		if members[id] == nil || !s.handoffCapable(members[id]) || !s.reports[id].GetSupportsShadowRecovery() ||
			s.paths.identities[id] != identity || !s.paths.connected[id] {
			return false
		}
	}
	for pair, selection := range trial.live {
		live := fleet.ReviewedPath(s.config, pair.first, pair.second)
		if !proto.Equal(pathSelection(live), selection) || s.fallbackFailed(live, members[pair.first], members[pair.second], relay) {
			return false
		}
	}
	return true
}

// shadowLeaseFor is what one agent's stream carries: after every agent has
// reported its shadow key, the legs gain the far ends' keys and the start.
func (t *pathTrial) shadowLeaseFor(id string) *agentv1.MeshPathLease {
	lease := proto.CloneOf(t.agents[id])
	if !t.started {
		return lease
	}
	lease.TrialStart = len(lease.GetShadowLegs()) != 0
	for _, leg := range lease.GetShadowLegs() {
		leg.PublicKey = bytes.Clone(t.keys[leg.GetServerId()])
	}
	return lease
}

// shadowPreparedDigest is the digest an agent reports while it holds a
// shadow lease's prepared policy, whether or not its proof has started.
func shadowPreparedDigest(d *agentv1.MeshDesired) []byte {
	prepared := proto.CloneOf(d)
	if lease := prepared.GetPathLease(); lease != nil {
		lease.TrialStart = false
		for _, leg := range lease.GetShadowLegs() {
			leg.PublicKey = nil
		}
	}
	return fleet.PolicyDigest(prepared)
}

// shadowProgress says whether an agent holds the prepared policy with its
// shadow open, and whether it has passed this lease. The caller holds m.mu.
func (m *Manager) shadowProgress(t *pathTrial, id string, reported []byte, d *agentv1.MeshDesired) (installed, finished bool) {
	report := m.reports[id]
	prepared := bytes.Equal(reported, shadowPreparedDigest(d))
	if !t.started && prepared && report.GetShadowLease() == t.id && len(report.GetShadowPublicKey()) == 32 {
		t.keys[id] = bytes.Clone(report.GetShadowPublicKey())
		installed = true
	}
	finished = t.started && prepared && report.GetTrialPassedLease() == t.id
	return installed, finished
}

// shadowReady commits only 5 to 15 s after the later pass, once the
// steering elements have expired. The caller holds m.mu.
func (m *Manager) shadowReady(t *pathTrial, s snapshot, installed, finished map[string]bool) map[pathPair]*spec.FleetMeshPath {
	t.ready = false
	for id := range t.agents {
		if t.started && !finished[id] || !t.started && !installed[id] {
			return nil
		}
	}
	if !t.started {
		t.started = true
		m.signal()
		return nil
	}
	now := s.paths.now
	if t.passed.IsZero() {
		t.passed = now
		for _, path := range t.paths {
			delete(m.inconclusiveTrials, trialFailure(path))
		}
		time.AfterFunc(recoveryCommitMin+500*time.Millisecond, m.signal)
	}
	if since := now.Sub(t.passed); since < recoveryCommitMin || since > recoveryCommitMax {
		return nil
	}
	t.ready = true
	ready := make(map[pathPair]*spec.FleetMeshPath, len(t.paths))
	for pair, path := range t.paths {
		settled := proto.CloneOf(path)
		settled.SwitchedUnix = now.Unix()
		ready[pair] = settled
	}
	return ready
}

// verifiedRecovery admits an automatic return at the revision boundary only
// for the lease that proved it, inside its commit window, with the streams
// that prepared it.
func (m *Manager) verifiedRecovery(path *spec.FleetMeshPath, s snapshot) bool {
	m.mu.Lock()
	t := m.pathTrial
	ok := t != nil && t.shadow && t.ready && !t.passed.IsZero() &&
		s.paths.now.Sub(t.passed) <= recoveryCommitMax+time.Second && fleet.AutomaticReturn(path)
	var streams map[string]string
	if ok {
		streams = maps.Clone(t.streams)
	}
	m.mu.Unlock()
	if !ok || !m.verifiedSelection(path, s.paths.now) {
		return false
	}
	for id, identity := range streams {
		if s.paths.identities[id] != identity || !s.reports[id].GetSupportsShadowRecovery() {
			return false
		}
	}
	return true
}

// recoveryUnconfirmed restores an automatic return that has no pinned
// full-size confirmation 30 s after the switch. A pass during the
// previous-ingress overlap counts: the overlap lasts 45 s, so the durable
// confirmation, which waits for the overlap to end, would come too late.
func (s snapshot) recoveryUnconfirmed(live *spec.FleetMeshPath, a, b, relay *spec.FleetMeshMember) bool {
	switched := time.Unix(live.GetSwitchedUnix(), 0)
	// The deadline belongs to the overlap: after it, misses decide, as for
	// any reviewed direct move, and ordinary fallback handles the rest.
	if !fleet.AutomaticReturn(live) || s.paths.now.Before(switched.Add(recoveryConfirm)) ||
		!s.paths.now.Before(previousIngressUntil(live)) || s.pathConfirmed(live, a, b, relay) {
		return false
	}
	passed := false
	for _, ends := range [][2]*spec.FleetMeshMember{{a, b}, {b, a}} {
		if s.echoSelection(live, ends[0], ends[1], relay).endpoint == "" {
			continue // the initiator's pinned echo proves both directions
		}
		if !s.currentEcho(live, ends[0], ends[1], relay).fullPassed.After(switched) {
			return true
		}
		passed = true
	}
	return !passed
}

// recoveryReason is the reason pair status gives for a measured switch.
func (s snapshot) recoveryReason(live, candidate *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) *v1.ServerMeshReason {
	code := s.recoveryProblem(live, candidate, members, relay)
	switch code {
	case "":
		code = recoveryScheduled
	case recoveryNotWorking:
		return nil // the path has failed or isn't confirmed; fallback and review cover it
	}
	return &v1.ServerMeshReason{Code: code}
}

// rejectedUntil is when a candidate that failed its proof may be proved
// again: its rejection's deadline, then a fresh hold of checks in every
// direction, as rejectedPath counts them. It is zero while a direction has
// no stable checks to count from, so the wait is on checks, not a time.
func (s snapshot) rejectedUntil(live, candidate *spec.FleetMeshPath, relay *spec.FleetMeshMember) time.Time {
	var until time.Time
	deadline := rejectionFor(live, candidate).GetRetryAfterUnix()
	if proto.Equal(live.GetRejected(), pathSelection(candidate)) {
		deadline = max(deadline, live.GetRetryAfterUnix())
	}
	if deadline > 0 {
		retry := time.Unix(deadline, 0)
		until = retry
		for _, key := range s.pathKeys(candidate, relay) {
			start := s.paths.stable[key].since
			if start.IsZero() {
				return time.Time{}
			}
			if start.Before(retry) {
				start = retry
			}
			if at := start.Add(pathHold); at.After(until) {
				until = at
			}
		}
	}
	if failed := s.paths.failedPathTrials[trialFailure(candidate)]; failed.After(until) {
		until = failed
	}
	return until
}

// faster says whether a candidate would move a pair to a faster path: a
// better kind, or another address on the same relay.
func faster(live, candidate *spec.FleetMeshPath) bool {
	return pathRank(candidate.GetKind()) < pathRank(live.GetKind()) ||
		live.GetKind() == fleet.PathRelay && candidate.GetKind() == fleet.PathRelay
}

// recoveryAfterRejection is why a held candidate would wait once its
// rejection, and any trial's hold on it, lift: "" when Dockwell may prove it
// on its own then. It looks past a switch still settling, here or anywhere in
// the fleet, which ends well before the rejection does.
func (s snapshot) recoveryAfterRejection(live, candidate *spec.FleetMeshPath, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) string {
	cleared := proto.CloneOf(live)
	cleared.Rejected, cleared.RetryAfterUnix, cleared.RejectedTrials = nil, 0, nil
	lifted := s
	lifted.paths.failedPathTrials = maps.Clone(s.paths.failedPathTrials)
	delete(lifted.paths.failedPathTrials, trialFailure(candidate))
	return lifted.recoveryCheck(cleared, candidate, members, relay, true)
}

// heldReason is what status says of a held candidate, from why it would
// wait once its rejection lifts: recovery_rejected when Dockwell proves it
// again on its own (now, or after a hold of checks or a settling switch),
// the code that keeps it for review otherwise, and "" when the working path
// doesn't work, which fallback covers.
func heldReason(after string) string {
	switch after {
	case "", recoveryHolding, recoveryOverlap, recoveryRejected:
		return recoveryRejected
	case recoveryNotWorking:
		return ""
	default:
		return after
	}
}

// provingPairs are the pairs a shadow tunnel is proving now, with the path
// each is proving.
func (m *Manager) provingPairs() map[pathPair]*spec.FleetMeshPath {
	m.mu.Lock()
	defer m.mu.Unlock()
	trial := m.pathTrial
	if trial == nil || !trial.shadow {
		return nil
	}
	return maps.Clone(trial.paths)
}

// markProving says which pairs' faster paths a shadow tunnel is proving. The
// proof takes the first candidate that may switch on its own, which needn't
// be the first one offered, so the offer becomes the path under proof.
func markProving(rows []*v1.ServerMesh, pairs map[pathPair]*spec.FleetMeshPath) {
	for _, row := range rows {
		for _, peer := range row.GetPeers() {
			proved := pairs[pairOf(row.GetServerId(), peer.GetServerId())]
			offer := peer.GetPathSwitch()
			peer.SwitchProving = proved != nil && offer != nil
			if peer.GetSwitchProving() && proved.GetKind() != offer.GetKind() {
				peer.PathSwitch = &v1.ServerMeshPathSwitch{
					FirstServerId: offer.GetFirstServerId(), SecondServerId: offer.GetSecondServerId(), Kind: proved.GetKind(),
				}
				peer.SwitchReviewReason, peer.SwitchRetryAt = &v1.ServerMeshReason{Code: recoveryScheduled}, nil
			}
		}
	}
}

// restorePeers names, for each automatic return this member ends that still
// keeps previous ingress, the peer and its previous endpoint. The agent
// writes it back at expiry if it has no pinned full-size echo on the new
// path. A relay address move restores through the controller alone.
func (s snapshot) restorePeers(member *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember, relay *spec.FleetMeshMember) []*agentv1.MeshPathTrialPeer {
	var rows []*agentv1.MeshPathTrialPeer
	id := member.GetServerId()
	for _, path := range s.config.GetPaths() {
		previous := s.retainedIngress(path, relay)
		if !fleet.AutomaticReturn(path) || previous == nil || previous.GetKind() == fleet.PathRelay {
			continue
		}
		other := path.GetFirstServer()
		switch id {
		case path.GetFirstServer():
			other = path.GetSecondServer()
		case path.GetSecondServer():
		default:
			continue
		}
		// A destination withdrawn during the overlap is never written back.
		if endpoint := fleet.PathEndpoint(previous, other); endpoint != "" && members[other] != nil &&
			fleet.PathDestinationApproved(s.config, other, previous.GetKind(), endpoint) {
			rows = append(rows, &agentv1.MeshPathTrialPeer{ServerId: other, Endpoint: endpoint})
		}
	}
	return rows
}

// shadowTrialEnded holds a failed recovery candidate. It records a
// rejection, as fallback does, only when an agent's echoes failed, or when
// the same candidate fails without a verdict twice in a row: a lost
// handshake, a local error or a refusal says nothing about the path. The
// caller holds m.mu.
func (m *Manager) shadowTrialEnded(s snapshot, active *pathTrial, now time.Time) {
	conclusive := false
	for id := range active.agents {
		report := s.reports[id]
		if s.paths.connected[id] && report.GetTrialFailedLease() == active.id && !report.GetShadowInconclusive() {
			conclusive = true
		}
	}
	if m.failedPathTrials == nil {
		m.failedPathTrials = make(map[trialFailureKey]time.Time)
	}
	if m.inconclusiveTrials == nil {
		m.inconclusiveTrials = make(map[trialFailureKey]int)
	}
	for pair, path := range active.paths {
		key := trialFailure(path)
		m.failedPathTrials[key] = now.Add(pathHold)
		// A refusal before the start counts as a failure without a verdict, so
		// a persistent one ends in a rejection rather than repeating forever.
		if !conclusive && m.inconclusiveTrials[key] == 0 {
			m.inconclusiveTrials[key]++
			continue
		}
		delete(m.inconclusiveTrials, key)
		if active.rejected == nil {
			active.rejected = make(map[pathPair]*spec.FleetMeshPath)
		}
		active.rejected[pair] = rejectedTrialPath(fleet.ReviewedPath(s.config, pair.first, pair.second), path, now)
	}
	m.nextPathTrial = now.Add(pathDwell)
}

// sharedRelaySource says whether a relayed client outside the moving group
// sends from the same address as a moving client, as behind one NAT. The
// relay steers by address, so it would capture that client's packets.
func (s snapshot) sharedRelaySource(group []*spec.FleetMeshPath, candidate *spec.FleetMeshPath, relay *spec.FleetMeshMember) bool {
	moving := map[string]bool{}
	sources := map[string]bool{}
	for _, path := range group {
		for _, id := range []string{path.GetFirstServer(), path.GetSecondServer()} {
			moving[id] = true
			if src := s.paths.results[pathProbeKey{id, relay.GetServerId(), fleet.PathRelay, candidate.GetRelayEndpoint()}].GetObservedSource(); src != "" {
				sources[src] = true
			}
		}
	}
	for key, row := range s.paths.results {
		if key.to == relay.GetServerId() && key.kind == fleet.PathRelay && !moving[key.from] && sources[row.GetObservedSource()] {
			return true
		}
	}
	return false
}
