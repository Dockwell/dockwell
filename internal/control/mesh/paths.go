// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
)

type pathPair struct{ first, second string }

func pairOf(a, b string) pathPair { return pathPair{min(a, b), max(a, b)} }

type pathProbeKey struct{ from, to, kind, endpoint string }

type probeResultKey struct {
	pathProbeKey
	size uint32
}

type probeGrant struct {
	id, from, to string
	started      time.Time
	endpoints    []*agentv1.MeshPathProbeEndpoint
	relayMove    relayProbeMove
}

// The planned time identifies the move, but only an applied path can scope a grant.
type relayProbeMove struct {
	switched int64
	endpoint string
}

type pathInventory struct {
	now              time.Time
	connected        map[string]bool
	identities       map[string]string
	grants           map[string]map[string]probeGrant
	relayMoves       map[string]relayProbeMove
	endpoints        map[string][]*agentv1.MeshPathProbeEndpoint
	discovered       map[string][]*agentv1.MeshPathProbeEndpoint
	offered          map[string][]*agentv1.MeshPathProbeEndpoint
	results          map[pathProbeKey]*agentv1.MeshPathProbeResult
	approved         map[pathPair]*spec.FleetMeshPath
	samples          map[pathProbeKey]pathSamples
	padded           map[pathProbeKey]pathSamples
	stable           map[pathProbeKey]probeStability
	failedPathTrials map[trialFailureKey]time.Time
	receipts         map[string]map[receiptKey]pathReceipt
	echoes           map[string]map[string]echoHistory
	confirmed        map[string]map[[32]byte]bool
	secret           [32]byte
	stage            map[pathPair]*spec.FleetMeshPath
}

func (s *snapshot) inventoryPaths(now time.Time) {
	s.paths.now = now
	s.paths.endpoints = make(map[string][]*agentv1.MeshPathProbeEndpoint, len(s.servers))
	s.paths.approved = make(map[pathPair]*spec.FleetMeshPath, len(s.config.GetPaths()))
	s.paths.relayMoves = make(map[string]relayProbeMove)
	for _, path := range s.config.GetPaths() {
		pair := pairOf(path.GetFirstServer(), path.GetSecondServer())
		s.paths.approved[pair] = path
		if (path.GetSwitchReason() == addresses.PathRelayMoved || path.GetSwitchReason() == addresses.PathRelayReturned) && relayMove(path) {
			move := relayProbeMove{path.GetSwitchedUnix(), path.GetRelayEndpoint()}
			s.paths.relayMoves[pair.first], s.paths.relayMoves[pair.second] = move, move
		}
	}
	s.paths.offered = make(map[string][]*agentv1.MeshPathProbeEndpoint, len(s.servers))
	s.paths.discovered = make(map[string][]*agentv1.MeshPathProbeEndpoint, len(s.servers))
	allowed := map[pathProbeKey]bool{}
	for _, c := range s.config.GetCandidates() {
		allowed[pathProbeKey{to: c.GetServerId(), kind: c.GetKind(), endpoint: c.GetEndpoint()}] = true
	}
	for _, p := range s.config.GetPaths() {
		if p.GetKind() == addresses.PathRelay && p.GetRelayEndpoint() != "" {
			allowed[pathProbeKey{to: s.config.GetRelayServer(), kind: addresses.PathRelay, endpoint: p.GetRelayEndpoint()}] = true
		}
		for _, id := range []string{p.GetFirstServer(), p.GetSecondServer()} {
			ep := addresses.PathEndpoint(p, id)
			kind := p.GetKind()
			if kind == addresses.PathLegacy {
				kind = endpointFamily(ep)
			}
			allowed[pathProbeKey{to: id, kind: kind, endpoint: ep}] = true
		}
	}
	for _, member := range s.config.GetMembers() {
		id := member.GetServerId()
		if ep := member.GetEndpoint(); ep != "" {
			allowed[pathProbeKey{to: id, kind: endpointFamily(ep), endpoint: ep}] = true
		}
		if id == s.config.GetRelayServer() {
			allowed[pathProbeKey{to: id, kind: addresses.PathRelay, endpoint: legacyRelayEndpoint(member)}] = true
		}
	}
	for _, server := range s.servers {
		id := server.GetId()
		override := s.config.GetEndpointOverrides()[id]
		approvedOverride, _ := addresses.Endpoint(override)
		s.paths.discovered[id] = s.pathEndpoints(server, "")
		s.paths.offered[id] = s.pathEndpoints(server, override)
		if override != "" {
			s.paths.discovered[id] = append(s.paths.discovered[id], s.paths.offered[id]...)
		}
		for _, ep := range s.paths.offered[id] {
			key := pathProbeKey{to: id, kind: ep.GetKind(), endpoint: ep.GetAddress()}
			if ep.GetAddress() == approvedOverride.String() || allowed[key] {
				s.paths.endpoints[id] = append(s.paths.endpoints[id], ep)
			}
		}
	}
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	for _, live := range s.config.GetPaths() {
		probes := append(s.pathKeys(live, relay), s.pathKeys(addresses.PreviousPath(live, relay), relay)...)
		for _, key := range probes {
			if key.endpoint == "" || key.to == "" {
				continue
			}
			ep := &agentv1.MeshPathProbeEndpoint{Kind: key.kind, Address: key.endpoint}
			if !slices.ContainsFunc(s.paths.endpoints[key.to], func(e *agentv1.MeshPathProbeEndpoint) bool { return proto.Equal(e, ep) }) {
				s.paths.endpoints[key.to] = append(s.paths.endpoints[key.to], ep)
			}
		}
	}
	s.paths.results = map[pathProbeKey]*agentv1.MeshPathProbeResult{}
	matches := func(id, kind string) bool {
		member, report := members[id], s.reports[id]
		return member == nil || bytes.Equal(member.GetPublicKey(), report.GetPublicKey()) &&
			(kind != addresses.PathRelay || bytes.Equal(member.GetTransitPublicKey(), report.GetTransitPublicKey()))
	}
	for from, report := range s.reports {
		if !s.paths.connected[from] {
			continue
		}
		for _, result := range report.GetPathResults() {
			if result.GetPayloadSize() != 0 {
				continue
			}
			ep := result.GetEndpoint()
			to := result.GetServerId()
			if id := s.paths.grants[from][to].id; id == "" || id != result.GetGrantId() ||
				!matches(from, ep.GetKind()) || !matches(to, ep.GetKind()) ||
				ep.GetKind() == addresses.PathTailscale && !s.hasTailscale(from) || now.Sub(time.Unix(result.GetCheckedUnix(), 0)) > addresses.ProbeFreshness {
				continue
			}
			if slices.ContainsFunc(s.paths.endpoints[to], func(e *agentv1.MeshPathProbeEndpoint) bool {
				return e.GetKind() == ep.GetKind() && e.GetAddress() == ep.GetAddress()
			}) {
				s.paths.results[pathProbeKey{from, to, ep.GetKind(), ep.GetAddress()}] = result
			}
		}
	}
}

func (s snapshot) pathEndpoints(server *v1.Server, override string) []*agentv1.MeshPathProbeEndpoint {
	id := server.GetId()
	overlay, pool, _ := addresses.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
	var endpoints []*agentv1.MeshPathProbeEndpoint
	put := func(kind, raw string) {
		if !addresses.EndpointInRanges(raw, overlay, pool) {
			endpoints = append(endpoints, &agentv1.MeshPathProbeEndpoint{Kind: kind, Address: raw})
		}
	}
	if override != "" {
		if ep, err := addresses.Endpoint(override); err == nil {
			kind := endpointFamily(ep.String())
			if addresses.IsTailscaleAddress(ep.Addr()) && slices.Contains(s.reports[id].GetTailscaleAddresses(), ep.Addr().String()) {
				if ep.Port() == addresses.Port {
					put(addresses.PathTailscale, ep.String())
				}
			} else {
				put(kind, ep.String())
			}
		}
	} else {
		network := server.GetNetwork()
		for _, a := range []struct {
			address *v1.PublicAddress
			kind    string
		}{{network.GetIpv4(), addresses.PathIPv4}, {network.GetIpv6(), addresses.PathIPv6}} {
			ip, err := netip.ParseAddr(a.address.GetAddress())
			if err == nil && !a.address.GetUnproven() && resource.IsPublicAddress(ip) {
				put(a.kind, netip.AddrPortFrom(ip, addresses.Port).String())
			}
		}
		for _, raw := range s.reports[id].GetTailscaleAddresses() {
			if ip, err := netip.ParseAddr(raw); err == nil && addresses.IsTailscaleAddress(ip) {
				put(addresses.PathTailscale, netip.AddrPortFrom(ip, addresses.Port).String())
			}
		}
	}
	if s.reports[id].GetSupportsMeshTransit() || id == s.config.GetRelayServer() {
		// The existing relay policy uses the first way in and its fixed port.
		outer, _ := networkAddress(server.GetNetwork(), override)
		if ip, err := netip.ParseAddr(outer); err == nil && resource.IsPublicAddress(ip) {
			put(addresses.PathRelay, netip.AddrPortFrom(ip, addresses.TransitPort).String())
		}
	}
	return endpoints
}

func (s snapshot) canProbe(id string) bool {
	report := s.reports[id]
	return s.paths.connected[id] && report.GetSupportsPathProbes() &&
		len(report.GetPublicKey()) == 32 && report.GetUnavailable() == ""
}

// The caller holds m.mu. A transport credential can renew during a test.
// Only a change to the authorization or its holders invalidates that test.
func (m *Manager) probeConfig(s snapshot, id string, sender *stream) *agentv1.MeshPathProbeConfig {
	previous := sender.grants
	sender.grants = nil
	from := s.paths.identities[id]
	if !s.canProbe(id) || sender.probeIdentity != from {
		return nil
	}
	interval := addresses.ProbeLifetime / 2
	start := s.paths.now.Truncate(interval)
	expires := start.Add(addresses.ProbeLifetime).Unix()
	config := &agentv1.MeshPathProbeConfig{ExpiresUnix: expires}
	grants := make(map[string]probeGrant)
	fastRetry, installedRetry := s.pathProbeRetries(id)
	for _, server := range s.servers {
		other := server.GetId()
		receiver := m.streams[other]
		to := s.paths.identities[other]
		if other == id || m.removed[other] || receiver == nil || !receiver.heardAny || !s.canProbe(other) ||
			receiver.probeIdentity != to || bytes.Equal(s.reports[id].GetPublicKey(), s.reports[other].GetPublicKey()) {
			continue
		}
		var endpoints []*agentv1.MeshPathProbeEndpoint
		for _, ep := range s.paths.endpoints[other] {
			offered := slices.ContainsFunc(s.paths.offered[other], func(p *agentv1.MeshPathProbeEndpoint) bool { return proto.Equal(p, ep) })
			if (offered || s.installedProbe(id, other, ep) || s.rollbackProbe(id, other, ep)) && (ep.GetKind() != addresses.PathTailscale || s.hasTailscale(id)) {
				candidate := proto.CloneOf(ep)
				candidate.Padded = s.reports[id].GetSupportsPaddedPathProbes() && s.reports[other].GetSupportsPaddedPathProbes()
				endpoints = append(endpoints, candidate)
			}
		}
		for i, ep := range endpoints {
			if s.installedProbe(id, other, ep) {
				copy(endpoints[1:i+1], endpoints[:i])
				endpoints[0] = ep
				break
			}
		}
		endpoints = endpoints[:min(len(endpoints), addresses.MaxProbeCandidates)]
		if len(endpoints) == 0 && len(s.paths.endpoints[id]) == 0 {
			continue
		}
		grant := previous[other]
		var move relayProbeMove
		if other == s.config.GetRelayServer() {
			move = s.paths.relayMoves[id]
		}
		sameEndpoints := slices.EqualFunc(grant.endpoints, endpoints, func(a, b *agentv1.MeshPathProbeEndpoint) bool { return proto.Equal(a, b) })
		if grant.id == "" || sender.probes.GetExpiresUnix() <= s.paths.now.Unix() ||
			grant.from != from || grant.to != to || !sameEndpoints || grant.relayMove != move {
			grant = probeGrant{id: rand.Text(), from: from, to: to, endpoints: endpoints, started: s.paths.now, relayMove: move}
		}
		grants[other] = grant
		if len(installedRetry) != 0 {
			// Scheduling changes leave the grant and its evidence intact.
			endpoints = slices.Clone(endpoints)
			for i, ep := range endpoints {
				if until, ok := installedRetry[pathProbeKey{id, other, ep.GetKind(), ep.GetAddress()}]; ok {
					endpoints[i] = proto.CloneOf(ep)
					endpoints[i].InstalledRetryUntilUnix = proto.Int64(until)
				}
			}
		}
		config.Peers = append(config.Peers, &agentv1.MeshPathProbePeer{
			ServerId: other, SendKey: pathKey(m.probeSecret, expires, from, to), ReceiveKey: pathKey(m.probeSecret, expires, to, from),
			Endpoints: endpoints, GrantId: grant.id, FastRetry: fastRetry[other],
		})
		if len(config.Peers) == addresses.MaxServers-1 {
			break
		}
	}
	if len(config.Peers) == 0 {
		return nil
	}
	sender.grants = grants
	return config
}

// A local inner miss starts a short burst for alternatives and gives the
// installed destination time to accumulate the misses needed for fallback.
func (s snapshot) pathProbeRetries(id string) (map[string]bool, map[pathProbeKey]int64) {
	echoes := s.paths.echoes[id]
	if !s.config.GetReviewedPaths() || len(echoes) == 0 {
		return nil, nil
	}
	members := s.membersInFleet()
	own, relay := members[id], members[s.config.GetRelayServer()]
	if !s.handoffCapable(own) {
		return nil, nil
	}
	fast := make(map[string]bool)
	installed := make(map[pathProbeKey]int64)
	for peer := range echoes {
		live, other := s.paths.approved[pairOf(id, peer)], members[peer]
		if echoes[peer].misses == 0 || live == nil || !s.handoffCapable(other) {
			continue
		}
		echo := s.currentEcho(live, own, other, relay)
		if echo.misses == 0 {
			continue
		}
		fast[peer] = true
		if relayID := relay.GetServerId(); relayID != "" {
			fast[relayID] = true
		}
		for _, key := range s.pathKeys(live, relay) {
			if key.from != id {
				continue
			}
			until := echo.missSince.Add(pathInstalledRetryLifetime)
			last := s.paths.samples[key][0]
			// A probe answer pauses retries. A newer inner miss can resume
			// them within the same window if the pair still cannot talk.
			answered := last.GetOutcome() == addresses.ProbePassed && !last.acceptedAt.Before(echo.at) &&
				last.GetGrantId() == s.paths.grants[id][key.to].id
			var retryUntil int64
			if s.paths.now.Before(until) && !answered && s.sampleCount(key, false) < pathMisses {
				retryUntil = until.Unix()
			}
			// Multiple pairs can use the same relay leg.
			installed[key] = max(installed[key], retryUntil)
		}
	}
	return fast, installed
}

// Rollback can re-verify the exact previous selection, even
// after a new override changed the offered destination.
func (s snapshot) rollbackProbe(from, to string, ep *agentv1.MeshPathProbeEndpoint) bool {
	if ep.GetKind() != addresses.PathRelay {
		previous := s.paths.approved[pairOf(from, to)].GetPrevious()
		raw := addresses.PathEndpoint(previous, to)
		return raw != "" && raw == ep.GetAddress() && probeKind(previous.GetKind(), raw) == ep.GetKind()
	}
	if to != s.config.GetRelayServer() {
		return false
	}
	relay := s.membersInFleet()[to]
	for _, path := range s.config.GetPaths() {
		previous := addresses.PreviousPath(path, relay)
		if previous.GetKind() == addresses.PathRelay && cmp.Or(previous.GetRelayEndpoint(), legacyRelayEndpoint(relay)) == ep.GetAddress() &&
			(previous.GetFirstServer() == from || previous.GetSecondServer() == from) {
			return true
		}
	}
	return false
}

func (s snapshot) installedProbe(from, to string, ep *agentv1.MeshPathProbeEndpoint) bool {
	pair := pairOf(from, to)
	if ep.GetKind() != addresses.PathRelay {
		live := s.paths.approved[pair]
		endpoint := addresses.PathEndpoint(live, to)
		return endpoint == ep.GetAddress() && probeKind(live.GetKind(), endpoint) == ep.GetKind()
	}
	if to != s.config.GetRelayServer() {
		return false
	}
	return slices.ContainsFunc(s.config.GetPaths(), func(p *spec.FleetMeshPath) bool {
		return p.GetKind() == addresses.PathRelay && (p.GetFirstServer() == from || p.GetSecondServer() == from) &&
			cmp.Or(p.GetRelayEndpoint(), legacyRelayEndpoint(s.membersInFleet()[to])) == ep.GetAddress()
	})
}

func pathKey(secret [32]byte, expires int64, from, to string) []byte {
	h := hmac.New(sha256.New, secret[:])
	_, _ = fmt.Fprintf(h, "dockwell mesh path v1 %d %q %q", expires, from, to)
	return h.Sum(nil)
}

func (m *Manager) currentProbeGrants(sender *stream) map[string]probeGrant {
	current := make(map[string]probeGrant, len(sender.grants))
	for id, grant := range sender.grants {
		if receiver := m.streams[id]; receiver != nil && !m.removed[id] && grant.from == sender.probeIdentity && grant.to == receiver.probeIdentity {
			current[id] = grant
		}
	}
	return current
}

func (s snapshot) hasTailscale(id string) bool {
	return slices.ContainsFunc(s.reports[id].GetTailscaleAddresses(), func(raw string) bool {
		ip, _ := netip.ParseAddr(raw)
		return addresses.IsTailscaleAddress(ip)
	})
}

func authorizedPathResults(report *agentv1.MeshReport, config *agentv1.MeshPathProbeConfig, now time.Time) []*agentv1.MeshPathProbeResult {
	if config == nil || config.GetExpiresUnix() <= now.Unix() {
		return nil
	}
	grants := make(map[string]*agentv1.MeshPathProbePeer, len(config.GetPeers()))
	for _, peer := range config.GetPeers() {
		grants[peer.GetServerId()] = peer
	}
	var rows []*agentv1.MeshPathProbeResult
	type sampleKey struct {
		probeResultKey
		checked int64
	}
	seen := make(map[sampleKey]bool)
	for _, row := range report.GetPathResults() {
		ep := row.GetEndpoint()
		k := pathProbeKey{to: row.GetServerId(), kind: ep.GetKind(), endpoint: ep.GetAddress()}
		grant := grants[k.to]
		if row.GetGrantId() == "" || row.GetGrantId() != grant.GetGrantId() || row.GetCheckedUnix() > now.Add(5*time.Second).Unix() ||
			row.GetCheckedUnix() < now.Add(-addresses.ProbeFreshness).Unix() ||
			!slices.ContainsFunc(grant.GetEndpoints(), func(candidate *agentv1.MeshPathProbeEndpoint) bool {
				return candidate.GetKind() == k.kind && candidate.GetAddress() == k.endpoint &&
					(row.GetPayloadSize() == 0 || candidate.GetPadded() && row.GetPayloadSize() == addresses.PathProbePayload(k.kind))
			}) {
			continue
		}
		switch row.GetOutcome() {
		case addresses.ProbePassed:
			if raw := row.GetObservedSource(); raw != "" {
				ip, err := netip.ParseAddr(raw)
				if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.String() != raw {
					continue
				}
			}
			if row.GetRttMicros() == 0 || row.GetRttMicros() > 1_100_000 {
				continue
			}
		case addresses.ProbeNoAnswer, addresses.ProbeRefused, addresses.ProbeNoRoute, addresses.ProbeNoAddress:
		default:
			continue
		}
		result := sampleKey{probeResultKey{k, row.GetPayloadSize()}, row.GetCheckedUnix()}
		if !seen[result] {
			seen[result] = true
			rows = append(rows, row)
		}
	}
	return rows
}

func samePathOutcome(a, b *agentv1.MeshPathProbeResult) bool {
	return a.GetPayloadSize() == b.GetPayloadSize() && a.GetServerId() == b.GetServerId() && a.GetGrantId() == b.GetGrantId() && a.GetOutcome() == b.GetOutcome() && a.GetObservedSource() == b.GetObservedSource() && proto.Equal(a.GetEndpoint(), b.GetEndpoint())
}

func (s snapshot) testDirection(from, to, kind string) []*v1.ServerMeshPathTest {
	var tests []*v1.ServerMeshPathTest
	for _, ep := range s.paths.offered[to] {
		if ep.GetKind() != kind {
			continue
		}
		tests = append(tests, s.pathTest(pathProbeKey{from, to, kind, ep.GetAddress()}))
	}
	if len(tests) == 0 {
		tests = append(tests, &v1.ServerMeshPathTest{
			FromServer: s.server(from).GetName(), ToServer: s.server(to).GetName(), Kind: kind, Outcome: addresses.ProbeNoAddress,
		})
	}
	return tests
}

func (s snapshot) pathTest(k pathProbeKey) *v1.ServerMeshPathTest {
	test := &v1.ServerMeshPathTest{
		FromServer: s.server(k.from).GetName(), ToServer: s.server(k.to).GetName(),
		Kind: k.kind, Endpoint: k.endpoint, Outcome: addresses.ProbeNotChecked,
	}
	if r := s.paths.results[k]; r != nil {
		test.Outcome, test.RttMicros, test.ObservedSource = r.GetOutcome(), r.GetRttMicros(), r.GetObservedSource()
		test.CheckedAt = timestamppb.New(time.Unix(r.GetCheckedUnix(), 0))
	} else if k.kind == addresses.PathTailscale && !s.hasTailscale(k.from) {
		test.Outcome = addresses.ProbeNoAddress
	} else if !slices.ContainsFunc(s.paths.endpoints[k.to], func(ep *agentv1.MeshPathProbeEndpoint) bool {
		return ep.GetKind() == k.kind && ep.GetAddress() == k.endpoint
	}) {
		test.Outcome = "review_required"
	}
	return test
}

func (s snapshot) pairTests(a, b, relay string) []*v1.ServerMeshPathTest {
	var tests []*v1.ServerMeshPathTest
	for _, kind := range []string{addresses.PathIPv4, addresses.PathIPv6, addresses.PathTailscale} {
		tests = append(tests, s.testDirection(a, b, kind)...)
		tests = append(tests, s.testDirection(b, a, kind)...)
	}
	if relay != "" && relay != a && relay != b {
		tests = append(tests, s.testDirection(a, relay, addresses.PathRelay)...)
		tests = append(tests, s.testDirection(b, relay, addresses.PathRelay)...)
	}
	return tests
}

func (s snapshot) chooseDirect(a, b *spec.FleetMeshMember) *spec.FleetMeshPath {
	pair := pairOf(a.GetServerId(), b.GetServerId())
	if a.GetServerId() != pair.first {
		a, b = b, a
	}
	if bytes.Equal(a.GetPublicKey(), b.GetPublicKey()) {
		return nil
	}
	for _, member := range []*spec.FleetMeshMember{a, b} {
		// A new manual endpoint receives probes only after its own review.
		if member.GetOverride() != s.config.GetEndpointOverrides()[member.GetServerId()] {
			return nil
		}
	}
	for _, kind := range []string{addresses.PathIPv4, addresses.PathIPv6, addresses.PathTailscale} {
		if path := s.directOfKind(pair, kind, s.probePassed); path != nil {
			return path
		}
	}
	return nil
}

func (s snapshot) directOfKind(pair pathPair, kind string, passed func(from, to, kind, endpoint string) bool) *spec.FleetMeshPath {
	first, second := s.testedEndpoint(pair.second, pair.first, kind, passed), s.testedEndpoint(pair.first, pair.second, kind, passed)
	if first != "" && second != "" && !s.symmetric(pair, kind, first, second) {
		// This initiator's observed source differs from the advertised address.
		first = ""
	}
	if first != "" || second != "" {
		return &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, FirstEndpoint: first, SecondEndpoint: second, Kind: kind}
	}
	return nil
}

func (s snapshot) testedEndpoint(from, to, kind string, passed func(from, to, kind, endpoint string) bool) string {
	for _, ep := range s.paths.endpoints[to] {
		if ep.GetKind() == kind && passed(from, to, kind, ep.GetAddress()) {
			return ep.GetAddress()
		}
	}
	return ""
}

func (s snapshot) probePassed(from, to, kind, endpoint string) bool {
	return s.paths.results[pathProbeKey{from, to, kind, endpoint}].GetOutcome() == addresses.ProbePassed
}

func (s snapshot) oldPath(a, b *spec.FleetMeshMember) *spec.FleetMeshPath {
	pair := pairOf(a.GetServerId(), b.GetServerId())
	if a.GetServerId() != pair.first {
		a, b = b, a
	}
	if a == nil || b == nil {
		return nil
	}
	if s.config.GetReviewedPaths() {
		return s.paths.approved[pair]
	}
	if canPair(a, b) {
		return &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, FirstEndpoint: a.GetEndpoint(), SecondEndpoint: b.GetEndpoint(), Kind: addresses.PathLegacy}
	}
	return nil
}

func (s snapshot) appliedPath(a, b, relay *spec.FleetMeshMember) *spec.FleetMeshPath {
	path := s.oldPath(a, b)
	if path != nil || s.config.GetReviewedPaths() || !s.canRelay(a, b, relay) {
		return path
	}
	pair := pairOf(a.GetServerId(), b.GetServerId())
	return &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, Kind: addresses.PathRelay}
}

func (s snapshot) choosePaths(pending []*spec.FleetMeshMember, relay *spec.FleetMeshMember) map[pathPair]*spec.FleetMeshPath {
	previous := s.effectiveMembers()
	previousRelay := previous[s.config.GetRelayServer()]
	holdRelay := relay.GetServerId() == previousRelay.GetServerId() && s.relayAdmissionHeld(previousRelay, previous)
	fallback := legacyRelayEndpoint(relay)
	relayChoices := map[string]string{}
	if relay.GetServerId() == s.config.GetRelayServer() {
		fallback = relayEndpoint(s.config, relay)
		relayChoices = relayClientEndpoints(s.config, relay)
	}
	selected := make(map[pathPair]*spec.FleetMeshPath)
	for i, a := range pending {
		for _, b := range pending[i+1:] {
			pair := pairOf(a.GetServerId(), b.GetServerId())
			endpoint := chooseRelayEndpoint(relayChoices, fallback, pair.first, pair.second)
			oldA, oldB := previous[a.GetServerId()], previous[b.GetServerId()]
			old := s.oldPath(oldA, oldB)
			if bytes.Equal(a.GetPublicKey(), b.GetPublicKey()) ||
				old.GetKind() == addresses.PathRelay && relay.GetServerId() != s.config.GetRelayServer() {
				old = nil
			}
			next := s.chooseDirect(a, b)
			if s.config.GetReviewedPaths() && old != nil && !s.changesOverride(a, b) &&
				bytes.Equal(a.GetPublicKey(), oldA.GetPublicKey()) && bytes.Equal(b.GetPublicKey(), oldB.GetPublicKey()) &&
				relay.GetServerId() == previousRelay.GetServerId() && s.handoffCapable(oldA) && s.handoffCapable(oldB) {
				selected[pair] = old
				continue
			}
			// Keep a working reviewed endpoint when another direction of the
			// same path answers later.
			if keepPath(old, next) {
				next = old
			}
			if next == nil && endpoint != "" && (!holdRelay || old.GetKind() == addresses.PathRelay) && !s.changesOverride(a, b) && relay != nil && relay != a && relay != b &&
				(old == nil || s.pathFailed(old, previousRelay)) && s.relayTested(a, b, relay, endpoint) {
				next = &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, Kind: addresses.PathRelay, RelayEndpoint: endpoint}
				relayChoices[pair.first], relayChoices[pair.second] = endpoint, endpoint
			}
			if next == nil {
				next = old // loss of evidence never takes an applied path away
			}
			if next == nil && !s.config.GetReviewedPaths() && s.canRelay(oldA, oldB, relay) {
				next = &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, Kind: addresses.PathRelay}
			}
			if next != nil {
				selected[pair] = next
			}
		}
	}
	return selected
}

func keepPath(old, next *spec.FleetMeshPath) bool {
	return old != nil && next != nil && old.GetKind() == next.GetKind() &&
		(old.GetFirstEndpoint() == "" || old.GetFirstEndpoint() == next.GetFirstEndpoint()) &&
		(old.GetSecondEndpoint() == "" || old.GetSecondEndpoint() == next.GetSecondEndpoint())
}

func (s snapshot) relayTested(a, b, relay *spec.FleetMeshMember, endpoint string) bool {
	return a.GetOverride() == "" && b.GetOverride() == "" && s.relayLegsTested(a, b, relay, endpoint)
}

func (s snapshot) relayLegsTested(a, b, relay *spec.FleetMeshMember, endpoint string) bool {
	id := relay.GetServerId()
	return id != "" && endpoint != "" && s.transitSupported(id) && len(a.GetTransitPublicKey()) == 32 && len(b.GetTransitPublicKey()) == 32 &&
		!bytes.Equal(a.GetPublicKey(), b.GetPublicKey()) &&
		s.transitSupported(a.GetServerId()) && s.transitSupported(b.GetServerId()) &&
		s.paths.results[pathProbeKey{a.GetServerId(), id, addresses.PathRelay, endpoint}].GetOutcome() == addresses.ProbePassed &&
		s.paths.results[pathProbeKey{b.GetServerId(), id, addresses.PathRelay, endpoint}].GetOutcome() == addresses.ProbePassed
}

func (s snapshot) testedRelay(members []*spec.FleetMeshMember, direct map[pathPair]*spec.FleetMeshPath) *spec.FleetMeshMember {
	previousRelay := s.effectiveMembers()[s.config.GetRelayServer()]
	order := slices.Clone(members)
	slices.SortFunc(order, func(a, b *spec.FleetMeshMember) int {
		return cmp.Or(cmp.Compare(s.server(a.GetServerId()).GetName(), s.server(b.GetServerId()).GetName()), cmp.Compare(a.GetServerId(), b.GetServerId()))
	})
	for _, relay := range order {
		if s.relayCandidate(members, relay.GetServerId()) == nil {
			continue
		}
		var eligible []*spec.FleetMeshMember
		for _, m := range members {
			if m != relay && s.testedEndpoint(m.GetServerId(), relay.GetServerId(), addresses.PathRelay, s.probePassed) != "" {
				eligible = append(eligible, m)
			}
		}
		for i, a := range eligible {
			for _, b := range eligible[i+1:] {
				current := direct[pairOf(a.GetServerId(), b.GetServerId())]
				if (current == nil || s.pathFailed(current, previousRelay)) && s.relayTested(a, b, relay, legacyRelayEndpoint(relay)) {
					return relay
				}
			}
		}
	}
	return nil
}

func (s snapshot) pathDiscovered(to, kind, endpoint string) bool {
	return slices.ContainsFunc(s.paths.discovered[to], func(candidate *agentv1.MeshPathProbeEndpoint) bool {
		return candidate.GetAddress() == endpoint && candidate.GetKind() == kind
	})
}

func (s snapshot) pathFailed(path *spec.FleetMeshPath, relay *spec.FleetMeshMember) bool {
	failed := func(state string) bool {
		switch state {
		case addresses.ProbeNoAnswer, addresses.ProbeNoRoute, addresses.ProbeRefused, addresses.ProbeNoAddress:
			return true
		default:
			return false
		}
	}
	a, b := path.GetFirstServer(), path.GetSecondServer()
	if path.GetKind() == addresses.PathRelay {
		id := relay.GetServerId()
		endpoint := cmp.Or(path.GetRelayEndpoint(), legacyRelayEndpoint(relay))
		if endpoint == "" {
			return true
		}
		return !s.pathDiscovered(id, addresses.PathRelay, endpoint) ||
			failed(s.paths.results[pathProbeKey{a, id, addresses.PathRelay, endpoint}].GetOutcome()) ||
			failed(s.paths.results[pathProbeKey{b, id, addresses.PathRelay, endpoint}].GetOutcome())
	}
	checked, unknown := 0, false
	for _, to := range []string{a, b} {
		endpoint := addresses.PathEndpoint(path, to)
		if endpoint == "" {
			continue
		}
		from := a
		if a == to {
			from = b
		}
		kind := path.GetKind()
		if kind == addresses.PathLegacy {
			ip, _ := netip.ParseAddrPort(endpoint)
			kind = addresses.PathIPv4
			if ip.Addr().Is6() {
				kind = addresses.PathIPv6
			}
		}
		if !s.pathDiscovered(to, kind, endpoint) {
			return true
		}
		unknown = unknown || !failed(s.paths.results[pathProbeKey{from, to, kind, endpoint}].GetOutcome())
		checked++
	}
	return checked > 0 && !unknown
}

func pathName(kind string) string {
	switch kind {
	case addresses.PathIPv4:
		return "Public IPv4"
	case addresses.PathIPv6:
		return "Public IPv6"
	case addresses.PathTailscale:
		return "Tailscale"
	case addresses.PathRelay:
		return "Dockwell relay"
	default:
		return "Previously reviewed"
	}
}

func testOutcome(outcome string) string {
	switch outcome {
	case addresses.ProbePassed:
		return "answered"
	case addresses.ProbeNoRoute:
		return "no route"
	case addresses.ProbeRefused:
		return "refused"
	case addresses.ProbeNoAddress:
		return "no address"
	case addresses.ProbeNoAnswer:
		return "no answer"
	case "review_required":
		return "endpoint review required"
	default:
		return "not checked yet"
	}
}

func testEvidence(tests []*v1.ServerMeshPathTest, kind string) string {
	var words []string
	for _, t := range tests {
		if kind != "" && t.GetKind() != kind {
			continue
		}
		details := testOutcome(t.GetOutcome())
		if rtt := t.GetRttMicros(); rtt > 0 {
			details = fmt.Sprintf("%s in %.1f ms", details, float64(rtt)/1000)
		}
		if source := t.GetObservedSource(); source != "" {
			details += ", source " + source
		}
		words = append(words, fmt.Sprintf("%s to %s over %s (%s)", t.GetFromServer(), t.GetToServer(), pathName(t.GetKind()), details))
	}
	return strings.Join(words, ", ")
}

func meshPathMTU(config *spec.FleetMesh) uint32 {
	for _, p := range config.GetPaths() {
		if p.GetKind() == addresses.PathTailscale {
			return addresses.TailscaleMTU
		}
	}
	return addresses.MTU
}

func endpointFamily(raw string) string {
	p, _ := netip.ParseAddrPort(raw)
	if p.Addr().Is6() {
		return addresses.PathIPv6
	}
	return addresses.PathIPv4
}

func (s snapshot) symmetric(p pathPair, kind, first, second string) bool {
	a, _ := netip.ParseAddrPort(first)
	b, _ := netip.ParseAddrPort(second)
	return s.paths.results[pathProbeKey{p.first, p.second, kind, second}].GetObservedSource() == a.Addr().String() &&
		s.paths.results[pathProbeKey{p.second, p.first, kind, first}].GetObservedSource() == b.Addr().String()
}

func (s snapshot) changesOverride(a, b *spec.FleetMeshMember) bool {
	return a.GetOverride() != s.config.GetEndpointOverrides()[a.GetServerId()] ||
		b.GetOverride() != s.config.GetEndpointOverrides()[b.GetServerId()]
}

// candidateReview keeps previously approved destinations while adding or
// replacing the currently advertised endpoints of each kind. Only an applied
// candidate review can give an agent a new destination.
func (s snapshot) candidateReview(overrides map[string]string) []*spec.FleetMeshCandidate {
	type target struct{ id, kind string }
	byTarget := map[target][]*spec.FleetMeshCandidate{}
	for _, c := range s.config.GetCandidates() {
		if s.server(c.GetServerId()) != nil {
			k := target{c.GetServerId(), c.GetKind()}
			byTarget[k] = append(byTarget[k], c)
		}
	}
	for _, server := range s.servers {
		id := server.GetId()
		if !s.canProbe(id) && (id != s.config.GetRelayServer() || overrides[id] == s.config.GetEndpointOverrides()[id]) {
			continue
		}
		found := map[target][]*spec.FleetMeshCandidate{}
		approvedOverride, _ := addresses.Endpoint(overrides[id])
		endpoints := s.pathEndpoints(server, overrides[id])
		if overrides[id] != "" {
			for _, ep := range s.pathEndpoints(server, "") {
				if ep.GetKind() != addresses.PathRelay && !slices.ContainsFunc(endpoints, func(e *agentv1.MeshPathProbeEndpoint) bool { return proto.Equal(e, ep) }) {
					endpoints = append(endpoints, ep)
				}
			}
		}
		for _, ep := range endpoints {
			if ep.GetAddress() == approvedOverride.String() {
				continue // the reviewed override already authorizes this port
			}
			k := target{id, ep.GetKind()}
			found[k] = append(found[k], &spec.FleetMeshCandidate{ServerId: id, Kind: ep.GetKind(), Endpoint: ep.GetAddress()})
		}
		for k, rows := range found {
			byTarget[k] = rows
		}
	}
	var out []*spec.FleetMeshCandidate
	for _, rows := range byTarget {
		out = append(out, rows...)
	}
	slices.SortFunc(out, func(a, b *spec.FleetMeshCandidate) int {
		return cmp.Or(cmp.Compare(a.GetServerId(), b.GetServerId()), cmp.Compare(a.GetKind(), b.GetKind()), cmp.Compare(a.GetEndpoint(), b.GetEndpoint()))
	})
	return out
}

// CheckPaths verifies new paths while the change holds its revision lock.
// It reads live agent inventory without opening a nested store transaction.
func (m *Manager) CheckPaths(before, after *spec.FleetMesh, reviewed bool) error {
	if len(after.GetPaths()) == 0 {
		return nil
	}
	s := snapshot{config: before, servers: m.fleet.List()}
	m.readPathReports(&s)
	s.inventoryPaths(time.Now())
	old := s.effectiveMembers()
	relay := old[before.GetRelayServer()]
	next := map[string]*spec.FleetMeshMember{}
	for _, p := range after.GetMembers() {
		next[p.GetServerId()] = p
	}
	selectedRelay := next[after.GetRelayServer()]
	if !reviewed && matchesRestore(before, s.restoreReviewedPaths(), after, s.paths.now) {
		return nil
	}
	holdRelay := before.GetRelayServer() == after.GetRelayServer() && s.relayAdmissionHeld(relay, old)
	if before.GetRelayServer() == after.GetRelayServer() && restrictedRelay(after, next) &&
		s.restrictedRelayUnavailable(after, next) && slices.ContainsFunc(after.GetPaths(), func(p *spec.FleetMeshPath) bool {
		return p.GetPrevious().GetKind() == addresses.PathRelay && p.GetKind() != addresses.PathRelay &&
			!proto.Equal(addresses.ReviewedPath(before, p.GetFirstServer(), p.GetSecondServer()), p)
	}) {
		return fault.New(revision.ErrStale, "the private network relay cannot safely narrow forwarding for the other pairs right now")
	}
	for _, p := range after.GetPaths() {
		a, b := p.GetFirstServer(), p.GetSecondServer()
		previous := s.appliedPath(old[a], old[b], relay)
		if holdRelay && p.GetKind() == addresses.PathRelay && previous.GetKind() != addresses.PathRelay {
			return fault.New(revision.ErrStale, "wait for the relay address change to settle before adding a relayed path")
		}
		if m.verifiedRejection(p) || (proto.Equal(previous, p) || proto.Equal(prunePathHistory(previous, after, selectedRelay), p)) &&
			(p.GetKind() != addresses.PathRelay || before.GetRelayServer() == after.GetRelayServer()) {
			continue
		}
		if p.GetTrialRetrySeconds() > 0 && proto.Equal(pathSelection(previous), pathSelection(p)) {
			return fault.New(revision.ErrStale, "the private network trial no longer has a matching rejection")
		}
		if p.GetPrevious() != nil {
			if !proto.Equal(p.GetPrevious(), pathSelection(previous)) || p.GetSwitchedUnix() > s.paths.now.Unix() {
				return fault.New(revision.ErrStale, "the private network path has changed. Review a fresh mesh plan")
			}
			// A reviewed same-relay move still needs current measured legs below.
			// Its history preserves rollback without granting automatic apply.
			manualSwitch := reviewed && s.reviewedSwitchStillEligible(p, previous, old, relay, selectedRelay) &&
				s.paths.now.Sub(time.Unix(p.GetSwitchedUnix(), 0)) <= 45*time.Second
			// An automatic return needs the shadow lease that proved it (#1031).
			returned := !reviewed && addresses.AutomaticReturn(p) && m.verifiedRecovery(p, s) &&
				!s.fallbackFailed(previous, old[a], old[b], relay)
			if addresses.AutomaticReturn(p) && !returned {
				return fault.New(revision.ErrStale, "the private network return no longer has the lease that proved it. Wait for the next check")
			}
			if !manualSwitch && !returned &&
				(p.GetSwitchedUnix() < s.paths.now.Add(-addresses.ProbeFreshness).Unix() ||
					p.GetSwitchReason() != addresses.PathFailed ||
					!s.fallbackFailed(previous, old[a], old[b], relay) ||
					!m.verifiedSelection(p, s.paths.now) || !s.paddedPath(p, selectedRelay) ||
					!s.handoffCapable(old[a]) || !s.handoffCapable(old[b]) ||
					slices.ContainsFunc(s.pathKeys(p, selectedRelay), func(key pathProbeKey) bool { return s.sampleCount(key, true) < pathReturns })) {
				return fault.New(revision.ErrStale, "the private network handoff no longer has both agents and current tests. Wait for the next check")
			}
		}
		ok := false
		switch p.GetKind() {
		case addresses.PathRelay:
			if !s.restrictedRelayUnavailable(after, next) {
				if previous.GetKind() == addresses.PathRelay && before.GetRelayServer() == after.GetRelayServer() {
					ok = s.relayLegsTested(next[a], next[b], selectedRelay, cmp.Or(p.GetRelayEndpoint(), legacyRelayEndpoint(selectedRelay)))
				} else {
					ok = s.relayTested(next[a], next[b], selectedRelay, cmp.Or(p.GetRelayEndpoint(), legacyRelayEndpoint(selectedRelay)))
				}
			}
		case addresses.PathIPv4, addresses.PathIPv6, addresses.PathTailscale:
			first, second := p.GetFirstEndpoint(), p.GetSecondEndpoint()
			// inventoryPaths admits only results still matching the current candidate.
			ok = (first != "" || second != "") &&
				(first == "" || s.paths.results[pathProbeKey{b, a, p.GetKind(), first}].GetOutcome() == addresses.ProbePassed) &&
				(second == "" || s.paths.results[pathProbeKey{a, b, p.GetKind(), second}].GetOutcome() == addresses.ProbePassed)
			if first != "" && second != "" {
				ok = ok && s.symmetric(pairOf(a, b), p.GetKind(), first, second)
			}
		}
		if !ok {
			return fault.New(revision.ErrStale, "a selected private network path has no current passing test, so this change cannot switch to it. Review a fresh mesh plan")
		}
	}
	return nil
}

func mergePathResults(previous []*agentv1.MeshPathProbeResult, report *agentv1.MeshReport, config *agentv1.MeshPathProbeConfig, now time.Time) []*agentv1.MeshPathProbeResult {
	var rows []*agentv1.MeshPathProbeResult
	index := make(map[probeResultKey]int, len(previous))
	key := func(r *agentv1.MeshPathProbeResult) probeResultKey {
		return probeResultKey{pathProbeKey{to: r.GetServerId(), kind: r.GetEndpoint().GetKind(), endpoint: r.GetEndpoint().GetAddress()}, r.GetPayloadSize()}
	}
	for _, batch := range [][]*agentv1.MeshPathProbeResult{
		authorizedPathResults(&agentv1.MeshReport{PathResults: previous}, config, now),
		authorizedPathResults(report, config, now),
	} {
		for _, r := range batch {
			k := key(r)
			if i, ok := index[k]; ok {
				if r.GetCheckedUnix() > rows[i].GetCheckedUnix() {
					rows[i] = r
				}
			} else {
				index[k] = len(rows)
				rows = append(rows, r)
			}
		}
	}
	slices.SortFunc(rows, func(a, b *agentv1.MeshPathProbeResult) int {
		x, y := key(a), key(b)
		return cmp.Or(cmp.Compare(x.to, y.to), cmp.Compare(x.kind, y.kind), cmp.Compare(x.endpoint, y.endpoint))
	})
	return rows
}
