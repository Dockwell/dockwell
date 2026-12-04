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
	pathMisses      = 3
	pathEchoSpacing = 3 * time.Second
	// Keep the installed outer probe eligible while echo misses accumulate.
	pathInstalledRetryLifetime = 30 * time.Second
	// A path keeps answering through a lost echo or two. Three consecutive
	// misses or no pass for this long mark it failed for review and rollback.
	pathAnswering = 15 * time.Second
	// A miss streak that began while the previous ingress was installed can
	// still restore a direct move this long after the overlap ends. Counting
	// three misses, the reconcile and the commit fit in it.
	pathRestoreGrace = 20 * time.Second
	// A miss is recorded when its report arrives. An echo that finished
	// before the overlap ended can arrive this much later: the 900 ms echo
	// deadline, the wait for the agent's next report and its trip. As wide as
	// the receipt wait: a late restore still needs both ends reporting and the
	// old path answering. The ingress deadline doesn't move.
	pathReceiptAllowance = pathReceiptWait
	pathReceiptWait      = 5 * time.Second
	pathReturns          = 2
	pathHold             = 2 * time.Minute
	pathDwell            = 30 * time.Second
	pathMaxBackoff       = 2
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
	missSince  time.Time // first miss of the current streak
	fullMisses int
	fullAt     time.Time
	fullSince  time.Time // first full-size miss of the current streak
	// fullPassed is the last pinned full-size pass on the committed
	// selection, also during previous-ingress overlap. Trial and shadow
	// policies carry a lease ID and never count. An automatic return's 30 s
	// deadline reads it (#1031); verified stays the durable confirmation.
	fullPassed time.Time
	passed     bool
	passedAt   time.Time
}

// answering applies the same hysteresis as fallback: a single lost echo
// leaves a recently answering path working.
func (h echoHistory) answering(now time.Time) bool {
	return !h.passedAt.IsZero() && h.misses < pathMisses && now.Sub(h.passedAt) <= pathAnswering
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

type pathSample struct {
	*agentv1.MeshPathProbeResult
	acceptedAt time.Time
}

type pathSamples [pathMisses]pathSample

func (h *pathSamples) add(row *agentv1.MeshPathProbeResult, now time.Time) bool {
	index := len(h)
	for i := range h {
		old := h[i]
		if old.GetCheckedUnix() == row.GetCheckedUnix() || len(row.GetNonce()) == 16 && len(row.GetKeyId()) == 16 &&
			bytes.Equal(old.GetNonce(), row.GetNonce()) && bytes.Equal(old.GetKeyId(), row.GetKeyId()) {
			return false
		}
		if index == len(h) && old.GetCheckedUnix() < row.GetCheckedUnix() {
			index = i
		}
	}
	if index == len(h) {
		return false
	}
	copy(h[index+1:], h[index:])
	h[index] = pathSample{row, now}
	return true
}

// Only current streams own evidence. No report can retain or replay another
// stream's observations, and a controller restart starts the sampling over.
func (s *stream) observePaths(report *agentv1.MeshReport, now time.Time) bool {
	wake := false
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
	rows := authorizedPathResults(report, s.probes, now)
	slices.SortStableFunc(rows, func(a, b *agentv1.MeshPathProbeResult) int {
		return cmp.Compare(a.GetCheckedUnix(), b.GetCheckedUnix())
	})
	for _, row := range rows {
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
		if !history.add(row, now) {
			continue
		}
		(*samples)[key] = history
		wake = wake || slices.ContainsFunc(s.probes.GetPeers(), func(peer *agentv1.MeshPathProbePeer) bool {
			return peer.GetFastRetry() && peer.GetServerId() == row.GetServerId()
		})
	}
	if !report.GetRunning() {
		clear(s.echoes)
		return wake
	}
	if s.applied == nil || report.GetGeneration() != s.applied.GetGeneration() {
		return wake // A superseded report supplies no fresh echo evidence for any pair.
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
		oldMisses, oldFull := s.echoes[id].misses, s.echoes[id].fullMisses
		pinned := current.endpoint != "" && peer.GetProbeEndpoint() == current.endpoint &&
			peer.GetProbeRelayEndpoint() == current.relay && peer.GetProbeGeneration() == report.GetGeneration()
		if installed[id].GetPinEndpoint() && !pinned {
			// Traffic on a retained ingress can roam the peer between echoes.
			// Count only samples that measured the selected path during the move.
			continue
		}
		mtu := installed[id].GetRouteMtu()
		full := pinned && mtu != 0 && peer.GetProbeMtu() == mtu
		history.passed = peer.GetProbePassed() && (pinned || current.endpoint == "") || full && peer.GetFullProbePassed()
		if history.passed {
			history.misses = 0
			history.at, history.passedAt = now, now
		} else if history.misses == 0 || now.Sub(history.at) >= pathEchoSpacing {
			if history.misses == 0 {
				history.missSince = now
			}
			history.misses = min(history.misses+1, pathMisses)
			history.at = now
		}
		wake = wake || oldMisses != history.misses && (oldMisses == 0 || history.misses == 0 || history.misses == pathMisses)
		if full && s.applied.GetPathLease().GetId() == "" {
			if peer.GetFullProbePassed() {
				history.fullMisses, history.fullAt, history.fullPassed = 0, now, now
				if s.applied.GetPathLease() == nil {
					history.verified = now
				}
			} else if history.fullMisses == 0 || now.Sub(history.fullAt) >= pathEchoSpacing {
				// Full-size misses use the liveness spacing, so samples at the 4 s
				// echo interval each count and a rollback needs no extra rounds.
				if history.fullMisses == 0 {
					history.fullSince = now
				}
				history.fullMisses = min(history.fullMisses+1, pathMisses)
				history.fullAt = now
			}
		}
		// The third full-size miss can restore a reviewed path, so it wakes
		// the controller rather than waiting for the next periodic pass.
		wake = wake || oldFull != history.fullMisses && history.fullMisses == pathMisses
		s.echoes[id] = history
	}
	return wake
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
	grant := s.paths.grants[key.from][key.to]
	var nonces [pathMisses]receiptKey
	for _, row := range history {
		if row.MeshPathProbeResult == nil || row.GetPayloadSize() != size || size != 0 && row.GetGrantId() != grant.id ||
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
			// Sender and receiver reports arrive independently. A pending
			// leading success cannot erase two consecutive corroborated passes.
			if receipt.row == nil && count == 0 && s.paths.now.Sub(row.acceptedAt) <= pathReceiptWait {
				continue
			}
			delta := receipt.at.Sub(time.Unix(row.GetCheckedUnix(), 0)).Abs()
			if slices.Contains(nonces[:count], token) || delta > 15*time.Second || receipt.at.Before(grant.started) || receipt.row.GetDestination() != key.endpoint || receipt.row.GetSource() != row.GetObservedSource() ||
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
		return false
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
	return relayMove(path) && !rolledBackPath(path) &&
		s.paths.now.Before(time.Unix(path.GetSwitchedUnix(), 0).Add(relayMoveWindow))
}

func rolledBackPath(path *spec.FleetMeshPath) bool {
	return path.GetPrevious() != nil && path.GetTrialRetrySeconds() == 0 &&
		path.GetRetryAfterUnix() > path.GetSwitchedUnix() && proto.Equal(path.GetRejected(), path.GetPrevious())
}

// Keep the relay graph stable until previous ingress is withdrawn, even when
// the new address has already confirmed. The switch time bounds the hold.
func (s snapshot) relayAdmissionHeld(relay *spec.FleetMeshMember, members map[string]*spec.FleetMeshMember) bool {
	return slices.ContainsFunc(s.config.GetPaths(), func(path *spec.FleetMeshPath) bool {
		return fleet.PreviousPath(path, relay) != nil && s.relayMoveOpen(path) &&
			(s.retainedIngress(path, relay) != nil || !s.pathConfirmed(path, members[path.GetFirstServer()], members[path.GetSecondServer()], relay))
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

// Automatic trials only leave a settled path with fresh bilateral failures.
func (s snapshot) fallbackFailed(live *spec.FleetMeshPath, a, b, relay *spec.FleetMeshMember) bool {
	if live == nil {
		return false
	}
	left, right := s.currentEcho(live, a, b, relay), s.currentEcho(live, b, a, relay)
	return left.misses >= pathMisses && right.misses >= pathMisses &&
		slices.ContainsFunc(s.pathKeys(live, relay), func(key pathProbeKey) bool {
			return s.sampleCount(key, false) >= pathMisses || !s.pathDiscovered(key.to, key.kind, key.endpoint) ||
				live.GetKind() == fleet.PathRelay && !s.paths.connected[relay.GetServerId()]
		})
}

func (s snapshot) currentEcho(live *spec.FleetMeshPath, a, b, relay *spec.FleetMeshMember) echoHistory {
	h := s.paths.echoes[a.GetServerId()][b.GetServerId()]
	if h.selection != s.echoSelection(live, a, b, relay) || h.at.IsZero() || s.paths.now.Sub(h.at) > fleet.ProbeFreshness {
		return echoHistory{}
	}
	return h
}

func (s snapshot) nextHandoffs() map[pathPair]*spec.FleetMeshPath {
	if !s.config.GetReviewedPaths() {
		return nil
	}
	next := make(map[pathPair]*spec.FleetMeshPath)
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	s.paths.endpoints = s.reviewedProbeEndpoints()
	holdRelay := s.relayAdmissionHeld(relay, members)
	for _, live := range s.config.GetPaths() {
		pair := pairOf(live.GetFirstServer(), live.GetSecondServer())
		a, b := members[pair.first], members[pair.second]
		backoff := time.Duration(1 << min(live.GetSwitchBackoff(), pathMaxBackoff))
		elapsed := s.paths.now.Sub(time.Unix(live.GetSwitchedUnix(), 0))
		if !s.handoffCapable(a) || !s.handoffCapable(b) || elapsed < pathDwell*backoff || !s.fallbackFailed(live, a, b, relay) {
			continue
		}
		for _, path := range s.testedAlternatives(a, b, relay, pathReturns) {
			if s.paths.now.Before(s.paths.failedPathTrials[trialFailure(path)]) || s.rejectedPath(live, path, relay) ||
				s.trialProblem(live, path, relay) != "" || proto.Equal(pathSelection(live), path) || keepPath(live, path) && live.GetKind() != fleet.PathRelay {
				continue
			}
			if path.GetKind() == fleet.PathRelay && (live.GetKind() == fleet.PathRelay || holdRelay ||
				!s.handoffCapable(relay) || !s.reports[relay.GetServerId()].GetSupportsMeshRestrictedPeers()) {
				continue
			}
			if live.GetKind() == fleet.PathRelay && s.relayExitBlocked(pair, relay, members) {
				continue
			}
			path.Previous = pathSelection(live)
			if live.GetKind() == fleet.PathRelay {
				path.PreviousRelayIdentity = fleet.RelayIdentity(relay)
			}
			path.LastGood = live.GetLastGood()
			path.SwitchedUnix, path.SwitchReason = s.paths.now.Unix(), fleet.PathFailed
			if elapsed < 2*pathHold*backoff {
				path.SwitchBackoff = min(live.GetSwitchBackoff()+1, pathMaxBackoff)
			}
			s.rememberRejection(path, live, live.GetPrevious() != nil && !s.pathConfirmed(live, a, b, relay))
			next[pair] = path
			break
		}
	}
	return next
}

// Clients sharing a relay pair share one production relay endpoint.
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

func pathOverlap(path *spec.FleetMeshPath) time.Duration {
	if fleet.AutomaticReturn(path) {
		return pathPreviousTime
	}
	if relayMove(path) || path.GetSwitchReason() == fleet.PathRecovered {
		return 90 * time.Second
	}
	return pathPreviousTime
}

func previousIngressUntil(path *spec.FleetMeshPath) time.Time {
	return time.Unix(path.GetSwitchedUnix(), 0).Add(pathOverlap(path))
}

// reviewMiss judges a streak by when it began, not by when reconciliation
// runs: a streak that started before the previous ingress expired counts
// even if its third miss or the reconcile lands after the deadline.
func (s snapshot) reviewMiss(live *spec.FleetMeshPath, h echoHistory) bool {
	switched, until := time.Unix(live.GetSwitchedUnix(), 0), previousIngressUntil(live)
	open, began := s.paths.now.Before(until), until.Add(pathReceiptAllowance)
	return h.fullMisses >= pathMisses && !h.fullAt.Before(switched) && s.paths.now.Sub(h.fullAt) <= fleet.ProbeFreshness &&
		(open || h.fullSince.Before(began)) ||
		h.misses >= pathMisses && !h.at.Before(switched) && (open || h.missSince.Before(began))
}

// restoreOpen keeps a reviewed move restorable while its previous ingress is
// installed and, for a direct move, through a bounded grace after it.
func (s snapshot) restoreOpen(live *spec.FleetMeshPath) bool {
	until := previousIngressUntil(live)
	return s.paths.now.Before(until) || !relayMove(live) && s.paths.now.Before(until.Add(pathRestoreGrace))
}

func (s snapshot) failedReview(live *spec.FleetMeshPath, a, b, relay *spec.FleetMeshMember) bool {
	left := s.reviewMiss(live, s.currentEcho(live, a, b, relay))
	right := s.reviewMiss(live, s.currentEcho(live, b, a, relay))
	if relayMove(live) {
		return left && right
	}
	return left || right
}

// Restore the same reviewed selection while its ingress is still installed.
// A relay move restores every affected pair at once, including healthy pairs.
func (s snapshot) restoreReviewedPaths() *spec.FleetMesh {
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	for _, live := range s.config.GetPaths() {
		if live.GetSwitchReason() != fleet.PathRecovered && live.GetSwitchReason() != fleet.PathRelayMoved && !fleet.AutomaticReturn(live) ||
			!s.restoreOpen(live) || rolledBackPath(live) {
			continue
		}
		prior := fleet.PreviousPath(live, relay)
		a, b := members[live.GetFirstServer()], members[live.GetSecondServer()]
		if prior == nil || !proto.Equal(live.GetLastGood(), prior) ||
			!s.failedReview(live, a, b, relay) && !s.recoveryUnconfirmed(live, a, b, relay) {
			continue
		}
		// After the overlap the old ingress is gone, so both ends must be
		// connected and reporting to move together. Otherwise the current
		// traffic stays and ordinary fallback handles a real failure.
		if !s.paths.now.Before(previousIngressUntil(live)) && !s.bothReporting(live, a, b, relay) {
			continue
		}
		next := proto.CloneOf(s.config)
		var group map[string]bool
		if relayMove(live) {
			group = relayGroup(s.config, live.GetFirstServer())
		}
		valid := true
		for i, path := range s.config.GetPaths() {
			if path != live && (group == nil || path.GetKind() != fleet.PathRelay || !group[path.GetFirstServer()]) {
				continue
			}
			previous := fleet.PreviousPath(path, relay)
			if previous == nil || !proto.Equal(path.GetLastGood(), previous) || path.GetSwitchedUnix() != live.GetSwitchedUnix() ||
				group != nil && (previous.GetKind() != fleet.PathRelay ||
					cmp.Or(previous.GetRelayEndpoint(), legacyRelayEndpoint(relay)) != cmp.Or(prior.GetRelayEndpoint(), legacyRelayEndpoint(relay)) ||
					path.GetRelayEndpoint() != live.GetRelayEndpoint() || rolledBackPath(path) ||
					!s.relayRestoreProbed(previous, relay, relayProbeMove{live.GetSwitchedUnix(), live.GetRelayEndpoint()})) {
				valid = false
				break
			}
			reverted := pathSelection(previous)
			reverted.Previous, reverted.LastGood = pathSelection(path), path.GetLastGood()
			if path.GetKind() == fleet.PathRelay {
				reverted.PreviousRelayIdentity = fleet.RelayIdentity(relay)
			}
			reverted.SwitchedUnix, reverted.SwitchReason = s.paths.now.Unix(), fleet.PathRestored
			s.rememberRejection(reverted, path, true)
			next.Paths[i] = reverted
		}
		// A concurrent relay move can leave a client on another relay address.
		// Skip a restore the graph can't hold and let reconciliation continue.
		if valid && relayClientsAgree(next, relay) {
			return next
		}
	}
	return nil
}

func (s snapshot) bothReporting(live *spec.FleetMeshPath, a, b, relay *spec.FleetMeshMember) bool {
	return s.paths.connected[a.GetServerId()] && s.paths.connected[b.GetServerId()] &&
		!s.currentEcho(live, a, b, relay).at.IsZero() && !s.currentEcho(live, b, a, relay).at.IsZero()
}

// relayClientsAgree mirrors the validator: each client uses one relay address.
func relayClientsAgree(config *spec.FleetMesh, relay *spec.FleetMeshMember) bool {
	endpoints := make(map[string]string)
	for _, path := range config.GetPaths() {
		if path.GetKind() != fleet.PathRelay {
			continue
		}
		endpoint := cmp.Or(path.GetRelayEndpoint(), legacyRelayEndpoint(relay))
		for _, client := range []string{path.GetFirstServer(), path.GetSecondServer()} {
			if seen, ok := endpoints[client]; ok && seen != endpoint {
				return false
			}
			endpoints[client] = endpoint
		}
	}
	return true
}

func (s snapshot) relayRestoreProbed(prior *spec.FleetMeshPath, relay *spec.FleetMeshMember, move relayProbeMove) bool {
	return !slices.ContainsFunc(s.pathKeys(prior, relay), func(key pathProbeKey) bool {
		return s.paths.grants[key.from][key.to].relayMove != move || s.paths.results[key].GetOutcome() != fleet.ProbePassed
	})
}

func (s snapshot) handoffCapable(member *spec.FleetMeshMember) bool {
	return s.approvedIdentity(member) && s.reports[member.GetServerId()].GetSupportsPathHandoff()
}

// Name the fixed endpoints to restore if old-ingress traffic roams them.
func (s snapshot) pinMovedPeer(peer *agentv1.MeshPeer, transit *agentv1.MeshTransit, live, previous *spec.FleetMeshPath, own, remote, relay *spec.FleetMeshMember) {
	if previous == nil || peer.GetEndpoint() == "" || peer.GetRoaming() {
		return
	}
	old := s.echoSelection(previous, own, remote, relay)
	current := s.echoSelection(live, own, remote, relay)
	peer.PinEndpoint = old.endpoint != current.endpoint || old.relay != current.relay
	if peers := transit.GetPeers(); len(peers) == 1 && current.relay != "" && current.relay != old.relay && peers[0].GetEndpoint() == current.relay {
		peers[0].PinEndpoint = true
	}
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
	if previous == nil || rolledBackPath(live) || !s.paths.now.Before(previousIngressUntil(live)) {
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
