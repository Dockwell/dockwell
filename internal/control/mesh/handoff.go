// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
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
	pathMisses     = 3
	pathReturns    = 2
	pathHold       = 2 * time.Minute
	pathDwell      = 30 * time.Second
	pathMaxBackoff = 2
)

type receiptKey struct {
	server     string
	key, nonce [16]byte
}

type pathReceipt struct {
	at  time.Time
	row *agentv1.MeshPathReceipt
}

type echoHistory struct {
	at         time.Time
	verified   time.Time
	selection  echoSelection
	misses     int
	fullMisses int
	fullAt     time.Time
	passed     bool
}

type echoSelection struct {
	endpoint, relay, ownKey, peerKey string
}

func installedEcho(policy *agentv1.MeshDesired, peer *agentv1.MeshPeer) echoSelection {
	key := echoSelection{endpoint: peer.GetEndpoint(), ownKey: string(policy.GetPublicKey()), peerKey: string(peer.GetPublicKey())}
	ep, err := netip.ParseAddrPort(peer.GetEndpoint())
	if err == nil && slices.Contains(policy.GetTransit().GetForward(), netip.PrefixFrom(ep.Addr(), 32).String()) && len(policy.GetTransit().GetPeers()) == 1 {
		key.relay = policy.GetTransit().GetPeers()[0].GetEndpoint()
	}
	return key
}

type pathSamples [pathMisses]*agentv1.MeshPathProbeResult

// Only current streams own evidence. No report can retain or replay another
// stream's observations, and a controller restart starts the sampling over.
func (s *stream) observePaths(report *agentv1.MeshReport, now time.Time) {
	for key, receipt := range s.receipts {
		if now.Sub(receipt.at) > fleet.ProbeFreshness {
			delete(s.receipts, key)
		}
	}
	for _, row := range report.GetPathReceipts() {
		if len(row.GetKeyId()) != 16 || len(row.GetNonce()) != 16 ||
			len(row.GetServerId()) > 128 || len(row.GetDestination()) > 64 || len(row.GetSource()) > 64 {
			continue
		}
		dst, err := netip.ParseAddrPort(row.GetDestination())
		src, srcErr := netip.ParseAddr(row.GetSource())
		if err != nil || srcErr != nil || !dst.IsValid() || src.Is4() != dst.Addr().Is4() {
			continue
		}
		if s.receipts == nil {
			s.receipts = make(map[receiptKey]pathReceipt)
		}
		if len(s.receipts) >= fleet.MaxServers*fleet.MaxProbeCandidates*4 {
			break
		}
		key := receiptKey{row.GetServerId(), [16]byte(row.GetKeyId()), [16]byte(row.GetNonce())}
		if _, seen := s.receipts[key]; !seen {
			s.receipts[key] = pathReceipt{now, row}
		}
	}
	for _, samples := range []map[pathProbeKey]pathSamples{s.samples, s.padded} {
		maps.DeleteFunc(samples, func(key pathProbeKey, history pathSamples) bool {
			return s.grants[key.to].id != history[0].GetGrantId() ||
				now.Sub(time.Unix(history[0].GetCheckedUnix(), 0)) > fleet.ProbeFreshness
		})
	}
	for _, row := range authorizedPathResults(report, s.probes, now) {
		key := pathProbeKey{to: row.GetServerId(), kind: row.GetEndpoint().GetKind(), endpoint: row.GetEndpoint().GetAddress()}
		samples := &s.samples
		if row.GetPayloadSize() != 0 {
			samples = &s.padded
		}
		if *samples == nil {
			*samples = make(map[pathProbeKey]pathSamples)
		}
		history := (*samples)[key]
		if history[0].GetGrantId() != row.GetGrantId() {
			history = pathSamples{}
		}
		if row.GetCheckedUnix() <= history[0].GetCheckedUnix() {
			continue
		}
		copy(history[1:], history[:len(history)-1])
		history[0] = row
		(*samples)[key] = history
	}
	if !report.GetRunning() {
		clear(s.echoes)
		return
	}
	if s.applied == nil || report.GetGeneration() != s.applied.GetGeneration() {
		return // A superseded report supplies no fresh evidence for any pair.
	}
	if s.echoes == nil {
		s.echoes = make(map[string]echoHistory)
	}
	installed := make(map[string]*agentv1.MeshPeer, len(s.applied.GetPeers()))
	for _, peer := range s.applied.GetPeers() {
		installed[peer.GetServerId()] = peer
	}
	for _, peer := range report.GetPeers() {
		id := peer.GetServerId()
		if installed[id] == nil {
			continue
		}
		history := s.echoes[id]
		current := installedEcho(s.applied, installed[id])
		if history.selection != current || now.Sub(history.at) > fleet.ProbeFreshness {
			history = echoHistory{selection: current}
		}
		pinned := current.endpoint != "" && peer.GetProbeEndpoint() == current.endpoint &&
			peer.GetProbeRelayEndpoint() == current.relay && peer.GetProbeGeneration() == report.GetGeneration()
		if peer.GetProbePassed() && (pinned || current.endpoint == "") {
			history.misses, history.passed = 0, true
			history.at = now
		} else if history.misses == 0 || now.Sub(history.at) >= 5*time.Second {
			history.misses = min(history.misses+1, pathMisses)
			history.at = now
		}
		if mtu := installed[id].GetRouteMtu(); pinned && mtu != 0 && peer.GetProbeMtu() == mtu && s.applied.GetPathLease() == nil {
			if peer.GetFullProbePassed() {
				history.fullMisses, history.verified, history.fullAt = 0, now, now
			} else if history.fullMisses == 0 || now.Sub(history.fullAt) >= 5*time.Second {
				history.fullMisses = min(history.fullMisses+1, pathMisses)
				history.fullAt = now
			}
		}
		s.echoes[id] = history
	}
}

func (s snapshot) sampleCount(key pathProbeKey, passed bool) int {
	history := s.paths.samples[key]
	latest := s.paths.results[key]
	if latest == nil || history[0].GetCheckedUnix() != latest.GetCheckedUnix() {
		return 0
	}
	return s.countPathSamples(key, history, passed, 0)
}

func (s snapshot) paddedPath(path *spec.FleetMeshPath, relay *spec.FleetMeshMember) bool {
	keys := s.pathKeys(path, relay)
	return len(keys) != 0 && !slices.ContainsFunc(keys, func(key pathProbeKey) bool {
		return s.countPathSamples(key, s.paths.padded[key], true, fleet.PathProbePayload(key.kind)) < 2
	})
}

func (s snapshot) countPathSamples(key pathProbeKey, history pathSamples, passed bool, size uint32) int {
	count := 0
	var nonces [pathMisses]receiptKey
	for _, row := range history {
		if row == nil || row.GetPayloadSize() != size || size != 0 && row.GetGrantId() != s.paths.grants[key.from][key.to] ||
			s.paths.now.Sub(time.Unix(row.GetCheckedUnix(), 0)) > fleet.ProbeFreshness ||
			(row.GetOutcome() == fleet.ProbePassed) != passed {
			break
		}
		if passed {
			if len(row.GetKeyId()) != 16 || len(row.GetNonce()) != 16 {
				break
			}
			token := receiptKey{key.from, [16]byte(row.GetKeyId()), [16]byte(row.GetNonce())}
			receipt := s.paths.receipts[key.to][token]
			delta := receipt.at.Sub(time.Unix(row.GetCheckedUnix(), 0)).Abs()
			if slices.Contains(nonces[:count], token) || delta > 15*time.Second || receipt.at.Before(s.paths.grantStarted[key.from][key.to]) || receipt.row.GetDestination() != key.endpoint || receipt.row.GetSource() != row.GetObservedSource() ||
				receipt.row.GetTailscale() != (key.kind == fleet.PathTailscale) || receipt.row.GetPayloadSize() != size ||
				s.paths.now.Sub(receipt.at) > fleet.ProbeFreshness ||
				!validReceiptKey(s.paths.identities[key.from], s.paths.identities[key.to], token.key, receipt.at, s.paths.secret) {
				break
			}
			nonces[count] = token
		}
		count++
	}
	return count
}

func validReceiptKey(from, to string, key [16]byte, at time.Time, secret [32]byte) bool {
	interval := fleet.ProbeLifetime / 2
	epoch := at.Truncate(interval).Add(fleet.ProbeLifetime)
	// A datagram at the epoch boundary may use the still-valid preceding key.
	for _, expires := range []time.Time{epoch, epoch.Add(-interval)} {
		hash := sha256.Sum256(pathKey(secret, expires.Unix(), from, to))
		if bytes.Equal(key[:], hash[:16]) {
			return true
		}
	}
	return false
}

func pathRank(kind string) int {
	return slices.Index([]string{fleet.PathIPv4, fleet.PathIPv6, fleet.PathTailscale, fleet.PathRelay}, kind)
}

func pathSelection(p *spec.FleetMeshPath) *spec.FleetMeshPath {
	if p == nil {
		return nil
	}
	return &spec.FleetMeshPath{
		FirstServer: p.GetFirstServer(), SecondServer: p.GetSecondServer(),
		FirstEndpoint: p.GetFirstEndpoint(), SecondEndpoint: p.GetSecondEndpoint(),
		Kind: p.GetKind(), RelayEndpoint: p.GetRelayEndpoint(),
	}
}

func (s snapshot) pathKeys(path *spec.FleetMeshPath, relay *spec.FleetMeshMember) []pathProbeKey {
	a, b, kind := path.GetFirstServer(), path.GetSecondServer(), path.GetKind()
	if kind == fleet.PathRelay {
		id, ep := relay.GetServerId(), cmp.Or(path.GetRelayEndpoint(), legacyRelayEndpoint(relay))
		return []pathProbeKey{{a, id, kind, ep}, {b, id, kind, ep}}
	}
	var out []pathProbeKey
	if ep := path.GetFirstEndpoint(); ep != "" {
		out = append(out, pathProbeKey{b, a, probeKind(kind, ep), ep})
	}
	if ep := path.GetSecondEndpoint(); ep != "" {
		out = append(out, pathProbeKey{a, b, probeKind(kind, ep), ep})
	}
	return out
}

func probeKind(kind, endpoint string) string {
	if kind == fleet.PathLegacy {
		return endpointFamily(endpoint)
	}
	return kind
}

func (s snapshot) testedAlternatives(a, b, relay *spec.FleetMeshMember, passes int) []*spec.FleetMeshPath {
	pair := pairOf(a.GetServerId(), b.GetServerId())
	var out []*spec.FleetMeshPath
	for _, kind := range []string{fleet.PathIPv4, fleet.PathIPv6, fleet.PathTailscale} {
		for _, first := range s.paths.endpoints[pair.first] {
			if first.GetKind() != kind || !s.testedTrialDirection(pathProbeKey{pair.second, pair.first, kind, first.GetAddress()}, passes) {
				continue
			}
			for _, second := range s.paths.endpoints[pair.second] {
				if second.GetKind() == kind && s.testedTrialDirection(pathProbeKey{pair.first, pair.second, kind, second.GetAddress()}, passes) &&
					s.symmetric(pair, kind, first.GetAddress(), second.GetAddress()) {
					out = append(out, &spec.FleetMeshPath{
						FirstServer: pair.first, SecondServer: pair.second, Kind: kind,
						FirstEndpoint: first.GetAddress(), SecondEndpoint: second.GetAddress(),
					})
				}
			}
		}
	}
	endpoint := relayEndpoint(s.config, relay)
	left, right := clientRelayEndpoint(s.config, relay, pair.first), clientRelayEndpoint(s.config, relay, pair.second)
	if left != "" && right != "" && left != right {
		endpoint = ""
	} else {
		endpoint = cmp.Or(left, right, endpoint)
	}
	if endpoint != "" && a != relay && b != relay && s.approvedIdentity(relay) && s.relayTested(a, b, relay, endpoint) &&
		s.testedTrialDirection(pathProbeKey{pair.first, relay.GetServerId(), fleet.PathRelay, endpoint}, passes) &&
		s.testedTrialDirection(pathProbeKey{pair.second, relay.GetServerId(), fleet.PathRelay, endpoint}, passes) {
		out = append(out, &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, Kind: fleet.PathRelay, RelayEndpoint: endpoint})
	}
	return out
}

func (s snapshot) testedTrialDirection(key pathProbeKey, passes int) bool {
	return s.sampleCount(key, true) >= passes &&
		s.countPathSamples(key, s.paths.padded[key], true, fleet.PathProbePayload(key.kind)) >= 2
}

func (s snapshot) echoSelection(live *spec.FleetMeshPath, own, other, relay *spec.FleetMeshMember) echoSelection {
	key := echoSelection{endpoint: fleet.PathEndpoint(live, other.GetServerId()), ownKey: string(own.GetPublicKey()), peerKey: string(other.GetPublicKey())}
	if live.GetKind() == fleet.PathRelay {
		_, pool, err := fleet.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
		if err == nil {
			key.endpoint = netip.AddrPortFrom(fleet.TransitAddress(pool, other.GetSlot()).Addr(), fleet.Port).String()
		}
		key.relay = cmp.Or(live.GetRelayEndpoint(), legacyRelayEndpoint(relay))
	}
	return key
}

// The switch epoch and both peer identities keep a proof valid across unrelated
// revisions while rejecting observations of an earlier use of the same address.
func confirmationToken(live *spec.FleetMeshPath, key echoSelection) [32]byte {
	var raw []byte
	for _, part := range []string{key.endpoint, key.relay, key.ownKey, key.peerKey, live.GetFirstServer(), live.GetSecondServer(), live.GetKind()} {
		raw = binary.AppendUvarint(raw, uint64(len(part)))
		raw = append(raw, part...)
	}
	raw = binary.AppendVarint(raw, live.GetSwitchedUnix())
	raw = binary.AppendUvarint(raw, uint64(fleet.PathMTU(live.GetKind())))
	return sha256.Sum256(raw)
}

func (s snapshot) pathConfirmed(live *spec.FleetMeshPath, a, b, relay *spec.FleetMeshMember) bool {
	if live.GetPrevious() == nil {
		return true
	}
	pinned := false
	for _, ends := range [][2]*spec.FleetMeshMember{{a, b}, {b, a}} {
		own, other := ends[0], ends[1]
		key := s.echoSelection(live, own, other, relay)
		if key.endpoint == "" {
			continue // The initiator's pinned echo already proves both data directions.
		}
		token := confirmationToken(live, key)
		if !s.paths.confirmed[own.GetServerId()][token] {
			return false
		}
		pinned = true
	}
	return pinned
}

const relayMoveWindow = 5 * time.Minute

func relayMove(path *spec.FleetMeshPath) bool {
	return path.GetKind() == fleet.PathRelay && path.GetPrevious().GetKind() == fleet.PathRelay
}

func (s snapshot) relayMoveOpen(path *spec.FleetMeshPath) bool {
	rolledBack := path.GetTrialRetrySeconds() == 0 && path.GetRetryAfterUnix() > path.GetSwitchedUnix() && proto.Equal(path.GetRejected(), path.GetPrevious())
	return relayMove(path) && !rolledBack &&
		s.paths.now.Before(time.Unix(path.GetSwitchedUnix(), 0).Add(relayMoveWindow))
}

// Keep the graph stable for rollback during the confirmation window. The
// committed switch time also bounds admission after a controller restart.
func (s snapshot) relayMoveUnconfirmed(relay *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember) bool {
	return slices.ContainsFunc(s.config.GetPaths(), func(path *spec.FleetMeshPath) bool {
		return fleet.PreviousPath(path, relay) != nil && s.relayMoveOpen(path) && !s.pathConfirmed(path, members[path.GetFirstServer()], members[path.GetSecondServer()], relay)
	})
}

func (s snapshot) rejectedPath(live, candidate *spec.FleetMeshPath, relay *spec.FleetMeshMember) bool {
	deadline := rejectionFor(live, candidate).GetRetryAfterUnix()
	if proto.Equal(live.GetRejected(), pathSelection(candidate)) {
		deadline = max(deadline, live.GetRetryAfterUnix())
	}
	if deadline == 0 {
		return false
	}
	// Reports following the rollback (and any controller restart) must
	// corroborate the rejected endpoint throughout a fresh recovery hold.
	retry := time.Unix(deadline, 0)
	return s.paths.now.Before(retry) || slices.ContainsFunc(s.pathKeys(candidate, relay), func(key pathProbeKey) bool {
		start := s.paths.stable[key].since
		if start.IsZero() {
			return true
		}
		if start.Before(retry) {
			start = retry
		}
		return s.paths.now.Sub(start) < pathHold
	})
}

func (s snapshot) rememberRejection(next, live *spec.FleetMeshPath, rollback bool) {
	next.Rejected, next.RetryAfterUnix, next.TrialRetrySeconds = live.GetRejected(), live.GetRetryAfterUnix(), live.GetTrialRetrySeconds()
	next.RejectedTrials = live.GetRejectedTrials()
	if rollback {
		next.Rejected = pathSelection(live)
		next.TrialRetrySeconds = 0
		next.SwitchBackoff = min(live.GetSwitchBackoff()+1, pathMaxBackoff)
		next.RetryAfterUnix = s.paths.now.Add(pathHold * time.Duration(1<<next.GetSwitchBackoff())).Unix()
		putRejection(next, &spec.FleetMeshPathRejection{Selection: next.Rejected, RetryAfterUnix: next.RetryAfterUnix})
	}
}

func (s snapshot) nextHandoffs() map[pathPair]*spec.FleetMeshPath {
	if !s.config.GetReviewedPaths() {
		return nil
	}
	var next map[pathPair]*spec.FleetMeshPath
	var rollbackRelay string
	var rollbackGroup map[string]bool
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	s.paths.endpoints = s.reviewedProbeEndpoints()
	holdRelay := s.relayMoveUnconfirmed(relay, members)
	for _, live := range s.config.GetPaths() {
		pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
		a, b := members[pair.first], members[pair.second]
		if !s.handoffCapable(a) || !s.handoffCapable(b) {
			continue
		}
		// A restarted controller enforces the previous switch's dwell from the
		// resource record, then requires fresh evidence from this controller.
		backoff := time.Duration(1 << min(live.GetSwitchBackoff(), pathMaxBackoff))
		elapsed := s.paths.now.Sub(time.Unix(live.GetSwitchedUnix(), 0))
		if elapsed < pathDwell*backoff {
			continue
		}
		after := func(member, other *spec.FleetMeshMember) (echoHistory, bool) {
			h := s.paths.echoes[member.GetServerId()][other.GetServerId()]
			key := s.echoSelection(live, member, other, relay)
			return h, h.selection == key && s.paths.now.Sub(h.at) <= fleet.ProbeFreshness
		}
		left, leftOK := after(a, b)
		right, rightOK := after(b, a)
		if !leftOK || !rightOK {
			continue
		}
		previous := fleet.PreviousPath(live, relay)
		unconfirmed := previous != nil && (!relayMove(live) || s.relayMoveOpen(live)) && !s.pathConfirmed(live, a, b, relay)
		outerFailed := slices.ContainsFunc(s.pathKeys(live, relay), func(key pathProbeKey) bool {
			return s.sampleCount(key, false) >= pathMisses || !s.pathDiscovered(key.to, key.kind, key.endpoint) ||
				live.GetKind() == fleet.PathRelay && !s.paths.connected[relay.GetServerId()]
		})
		fullFailed := left.fullMisses >= pathMisses && s.paths.now.Sub(left.fullAt) <= fleet.ProbeFreshness ||
			right.fullMisses >= pathMisses && s.paths.now.Sub(right.fullAt) <= fleet.ProbeFreshness
		rollback := previous != nil && elapsed >= pathPreviousTime && (fullFailed || unconfirmed && (left.misses >= pathMisses || right.misses >= pathMisses))
		failed := left.misses >= pathMisses && right.misses >= pathMisses && outerFailed || rollback
		candidates := s.testedAlternatives(a, b, relay, pathReturns)
		if rollback || failed && relayMove(live) {
			keys := s.pathKeys(previous, relay)
			if len(keys) != 0 && !slices.ContainsFunc(keys, func(key pathProbeKey) bool { return s.sampleCount(key, true) < pathReturns }) {
				if previous.GetKind() == fleet.PathRelay && live.GetKind() == fleet.PathRelay {
					if rollbackRelay == "" {
						rollbackRelay = cmp.Or(previous.GetRelayEndpoint(), legacyRelayEndpoint(relay))
						rollbackGroup = relayGroup(s.config, pair.first)
					}
				} else {
					candidates = append([]*spec.FleetMeshPath{pathSelection(previous)}, candidates...)
				}
			}
		}
		for _, path := range candidates {
			if s.paths.now.Before(s.paths.failedPathTrials[trialFailure(path)]) || s.rejectedPath(live, path, relay) ||
				!s.paddedPath(path, relay) || s.trialProblem(live, path, relay) != "" {
				continue
			}
			if proto.Equal(pathSelection(live), path) || keepPath(live, path) && live.GetKind() != fleet.PathRelay ||
				path.GetKind() == fleet.PathRelay && (holdRelay && live.GetKind() != fleet.PathRelay || !s.handoffCapable(relay) || !s.reports[relay.GetServerId()].GetSupportsMeshRestrictedPeers()) {
				continue
			}
			if live.GetKind() == fleet.PathRelay && path.GetKind() != fleet.PathRelay && s.relayExitBlocked(pair, relay, members) {
				continue
			}
			switch {
			case failed:
				path.SwitchReason = fleet.PathFailed
			case left.misses == 0 && right.misses == 0 && elapsed >= pathHold*backoff &&
				!slices.ContainsFunc(s.pathKeys(path, relay), func(key pathProbeKey) bool {
					start := s.paths.stable[key].since
					return start.IsZero() || s.paths.now.Sub(start) < pathHold*backoff
				}) &&
				pathRank(path.GetKind()) < pathRank(live.GetKind()):
				path.SwitchReason = fleet.PathRecovered
			default:
				continue
			}
			path.Previous = pathSelection(live)
			if live.GetKind() == fleet.PathRelay {
				path.PreviousRelayIdentity = fleet.RelayIdentity(relay)
			}
			path.LastGood = live.GetLastGood()
			if left.passed && right.passed {
				path.LastGood = path.Previous
			}
			path.SwitchedUnix = s.paths.now.Unix()
			if elapsed < 2*pathHold*backoff {
				path.SwitchBackoff = min(live.GetSwitchBackoff()+1, pathMaxBackoff)
			}
			s.rememberRejection(path, live, rollback)
			if next == nil {
				next = make(map[pathPair]*spec.FleetMeshPath)
			}
			next[pair] = path
			break
		}
	}
	replacement := rollbackRelay
	if replacement == "" {
		replacement = s.measuredRelayReplacement(s.config, members, relay, relayEndpoint(s.config, relay))
	}
	if replacement != "" {
		if moved := s.relayHandoffsFor(relay, members, replacement, rollbackRelay != "", rollbackGroup); len(moved) != 0 {
			if next == nil {
				next = make(map[pathPair]*spec.FleetMeshPath)
			}
			for pair := range moved {
				if next[pair] != nil {
					// A failed pair can leave first. A relay move must include the whole graph.
					return next
				}
			}
			maps.Copy(next, moved)
		}
	}
	return next
}

func (s snapshot) relayHandoffs(relay *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember, endpoint string, rollback bool) map[pathPair]*spec.FleetMeshPath {
	return s.relayHandoffsFor(relay, members, endpoint, rollback, nil)
}

// Clients sharing a relayed pair must move together because each client has
// one production transit peer. An unconnected component can stay where it is.
func relayGroup(config *spec.FleetMesh, client string) map[string]bool {
	group := map[string]bool{client: true}
	for {
		count := len(group)
		for _, path := range config.GetPaths() {
			a, b := path.GetFirstServer(), path.GetSecondServer()
			if path.GetKind() == fleet.PathRelay && (group[a] || group[b]) {
				group[a], group[b] = true, true
			}
		}
		if len(group) == count {
			return group
		}
	}
}

func (s snapshot) relayHandoffsFor(relay *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember, endpoint string, rollback bool, group map[string]bool) map[pathPair]*spec.FleetMeshPath {
	if !s.handoffCapable(relay) {
		return nil
	}
	changes := make(map[pathPair]*spec.FleetMeshPath)
	for _, live := range s.config.GetPaths() {
		if live.GetKind() != fleet.PathRelay || group != nil && !group[live.GetFirstServer()] ||
			cmp.Or(live.GetRelayEndpoint(), legacyRelayEndpoint(relay)) == endpoint {
			continue
		}
		pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
		if !s.handoffCapable(members[pair.first]) || !s.handoffCapable(members[pair.second]) ||
			s.paths.now.Sub(time.Unix(live.GetSwitchedUnix(), 0)) < pathDwell*time.Duration(1<<min(live.GetSwitchBackoff(), pathMaxBackoff)) {
			return nil
		}
		next := pathSelection(live)
		next.RelayEndpoint = endpoint
		if rollback {
			previous := fleet.PreviousPath(live, relay)
			if previous.GetKind() != fleet.PathRelay || cmp.Or(previous.GetRelayEndpoint(), legacyRelayEndpoint(relay)) != endpoint {
				return nil
			}
			next = pathSelection(previous)
		}
		if s.paths.now.Before(s.paths.failedPathTrials[trialFailure(next)]) || s.rejectedPath(live, next, relay) ||
			!s.paddedPath(next, relay) || s.trialProblem(live, next, relay) != "" {
			return nil
		}
		if slices.ContainsFunc(s.pathKeys(next, relay), func(key pathProbeKey) bool { return s.sampleCount(key, true) < pathReturns }) {
			return nil
		}
		next.Previous, next.LastGood = pathSelection(live), live.GetLastGood()
		next.PreviousRelayIdentity = fleet.RelayIdentity(relay)
		next.SwitchedUnix, next.SwitchReason, next.SwitchBackoff = s.paths.now.Unix(), fleet.PathRelayMoved, live.GetSwitchBackoff()
		s.rememberRejection(next, live, rollback)
		changes[pair] = next
	}
	return changes
}

func (s snapshot) handoffCapable(member *spec.FleetMeshMember) bool {
	return s.approvedIdentity(member) && s.reports[member.GetServerId()].GetSupportsPathHandoff()
}

// Keep the old and new ingress installed during asynchronous rollout. The
// endpoint and WireGuard peer identity stay fixed while the agents prepare.
func (s snapshot) armPeer(peer *agentv1.MeshPeer, live *spec.FleetMeshPath, pool netip.Prefix, slot uint32, relay *spec.FleetMeshMember) {
	path := s.retainedIngress(live, relay)
	if path == nil {
		return
	}
	raw := fleet.PathEndpoint(path, peer.GetServerId())
	if path.GetKind() == fleet.PathRelay {
		raw = netip.AddrPortFrom(fleet.TransitAddress(pool, slot).Addr(), fleet.Port).String()
	}
	endpoint, err := netip.ParseAddrPort(raw)
	if err != nil || path.GetKind() != fleet.PathRelay && (path.GetFirstEndpoint() == "" || path.GetSecondEndpoint() == "") {
		// The same peer key authenticates an asymmetric path before roaming.
		peer.Roaming = true
		return
	}
	if ip := endpoint.Addr().String(); ip != peer.GetOuterAddress() {
		peer.AlternateOuterAddresses = append(peer.AlternateOuterAddresses, ip)
	}
}

func (s snapshot) retainedIngress(live *spec.FleetMeshPath, relay *spec.FleetMeshMember) *spec.FleetMeshPath {
	previous := fleet.PreviousPath(live, relay)
	if previous == nil || !s.paths.now.Before(time.Unix(live.GetSwitchedUnix(), 0).Add(pathPreviousTime)) {
		return nil
	}
	if previous.GetKind() == fleet.PathRelay && relay.GetServerId() == "" {
		return nil
	}
	return previous
}

// The relay installs the exact union of active and prepared pair permissions.
// The primary peers and the inner firewall still follow the active policy.
func (s snapshot) transitWithHandoffs(relay *spec.FleetMeshMember) snapshot {
	var paths []*spec.FleetMeshPath
	for _, live := range s.config.GetPaths() {
		if live.GetKind() == fleet.PathRelay {
			paths = append(paths, live)
		}
	}
	active := len(paths)
	for _, live := range s.config.GetPaths() {
		if live.GetKind() == fleet.PathRelay {
			continue
		}
		pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
		for _, other := range []*spec.FleetMeshPath{s.retainedIngress(live, relay), s.paths.stage[pair]} {
			if other.GetKind() == fleet.PathRelay {
				paths = append(paths, other)
				break
			}
		}
	}
	if len(paths) == active {
		return s
	}
	config := proto.CloneOf(s.config)
	config.Paths = paths
	s.config = config
	s.paths.approved = make(map[pathPair]*spec.FleetMeshPath, len(paths))
	for _, path := range paths {
		s.paths.approved[pairOf(path.GetFirstServer(), path.GetSecondServer())] = path
	}
	return s
}
