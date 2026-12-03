// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func TestHandoffEvidenceOrderingAndBackoff(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	pair := pairOf("a", "b")
	member := func(id string, key byte) *spec.FleetMeshMember {
		return &spec.FleetMeshMember{ServerId: id, PublicKey: bytes.Repeat([]byte{key}, 32)}
	}
	a, b := member("a", 1), member("b", 2)
	direct := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820"}
	tail := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: "100.64.0.2:51820"}
	v6 := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv6, FirstEndpoint: "[2001:db8::1]:51820", SecondEndpoint: "[2001:db8::2]:51820"}
	s := snapshot{
		servers:  []*v1.Server{{Id: "a"}, {Id: "b"}},
		revision: 4, config: &spec.FleetMesh{ReviewedPaths: true, Members: []*spec.FleetMeshMember{a, b}, Paths: []*spec.FleetMeshPath{direct}},
		reports: map[string]*agentv1.MeshReport{
			"a": {PublicKey: a.GetPublicKey(), SupportsPathHandoff: true, SupportsPathProbes: true, TailscaleAddresses: []string{"100.64.0.1"}},
			"b": {PublicKey: b.GetPublicKey(), SupportsPathHandoff: true, SupportsPathProbes: true, TailscaleAddresses: []string{"100.64.0.2"}},
		},
		paths: pathInventory{
			now: now, connected: map[string]bool{"a": true, "b": true},
			identities: map[string]string{"a": "receiver", "b": "sender"},
			endpoints:  map[string][]*agentv1.MeshPathProbeEndpoint{},
			discovered: map[string][]*agentv1.MeshPathProbeEndpoint{},
			results:    map[pathProbeKey]*agentv1.MeshPathProbeResult{},
			samples:    map[pathProbeKey]pathSamples{},
			receipts:   map[string]map[receiptKey]pathReceipt{"a": {}},
			echoes:     map[string]map[string]echoHistory{"a": {}, "b": {}},
		},
	}
	for _, path := range []*spec.FleetMeshPath{direct, v6, tail} {
		for _, key := range s.pathKeys(path, nil) {
			ep := &agentv1.MeshPathProbeEndpoint{Kind: key.kind, Address: key.endpoint}
			s.config.Candidates = append(s.config.Candidates, &spec.FleetMeshCandidate{ServerId: key.to, Kind: ep.GetKind(), Endpoint: ep.GetAddress()})
			s.paths.endpoints[key.to] = append(s.paths.endpoints[key.to], ep)
			s.paths.discovered[key.to] = append(s.paths.discovered[key.to], ep)
		}
	}
	echo := func(misses int) {
		live := s.config.GetPaths()[0]
		for _, pair := range [][2]*spec.FleetMeshMember{{a, b}, {b, a}} {
			own, remote := pair[0], pair[1]
			s.paths.echoes[own.GetServerId()][remote.GetServerId()] = echoHistory{at: s.paths.now, misses: misses, selection: echoSelection{
				endpoint: fleet.PathEndpoint(live, remote.GetServerId()), ownKey: string(own.GetPublicKey()), peerKey: string(remote.GetPublicKey()),
			}}
		}
	}
	sample := func(path *spec.FleetMeshPath, n int, passed, receipt bool) {
		for _, key := range s.pathKeys(path, nil) {
			var rows pathSamples
			if s.paths.receipts[key.to] == nil {
				s.paths.receipts[key.to] = map[receiptKey]pathReceipt{}
			}
			for i := range n {
				at := s.paths.now.Add(-time.Duration(i) * 30 * time.Second)
				expiry := at.Truncate(fleet.ProbeLifetime / 2).Add(fleet.ProbeLifetime)
				sum := sha256.Sum256(pathKey(s.paths.secret, expiry.Unix(), s.paths.identities[key.from], s.paths.identities[key.to]))
				digest := sha256.Sum256([]byte(key.endpoint + at.String()))
				nonce := [16]byte(digest[:16])
				row := &agentv1.MeshPathProbeResult{CheckedUnix: at.Unix(), Outcome: fleet.ProbeNoAnswer, KeyId: sum[:16], Nonce: nonce[:]}
				if passed {
					row.Outcome = fleet.ProbePassed
					ep, _ := fleet.Endpoint(fleet.PathEndpoint(path, key.from))
					row.ObservedSource = ep.Addr().String()
				}
				if receipt {
					token := receiptKey{key.from, [16]byte(sum[:16]), nonce}
					s.paths.receipts[key.to][token] = pathReceipt{at, &agentv1.MeshPathReceipt{
						Destination: key.endpoint, Source: row.ObservedSource, Tailscale: key.kind == fleet.PathTailscale,
					}}
				}
				rows[i] = row
			}
			s.paths.samples[key], s.paths.results[key] = rows, rows[0]
		}
		if passed && receipt {
			addTestPaddedPath(&s, path, nil)
		}
	}
	sample(tail, 2, true, true)
	sample(v6, 2, true, true)
	sample(direct, 2, false, false)
	echo(3)
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("two missed probes changed the path: %v", next)
	}
	sample(direct, 3, false, false)
	echo(0)
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("outer loss overrode healthy inner echoes: %v", next)
	}
	echo(3)
	for _, key := range s.pathKeys(v6, nil) {
		delete(s.paths.padded, key)
	}
	if next := s.nextHandoffs()[pair]; next.GetKind() != fleet.PathTailscale {
		t.Fatalf("small IPv6 evidence starved the proven tailnet fallback: %v", next)
	}
	addTestPaddedPath(&s, v6, nil)
	next := s.nextHandoffs()[pair]
	if next.GetKind() != fleet.PathIPv6 || next.GetSwitchReason() != fleet.PathFailed || !proto.Equal(next.GetPrevious(), direct) {
		t.Fatalf("expected IPv6 before Tailscale: %v", next)
	}
	s.config.Paths[0] = next
	s.paths.now = now.Add(time.Minute)
	echo(0)
	sample(direct, 2, true, true)
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("the preferred path bypassed the hold: %v", next)
	}
	s.paths.now = now.Add(2 * time.Minute)
	s.paths.stable = map[pathProbeKey]probeStability{}
	for _, key := range s.pathKeys(direct, nil) {
		s.paths.stable[key] = probeStability{since: now}
	}
	echo(0)
	sample(direct, 2, true, false)
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("sender-only proof replaced a working path: %v", next)
	}
	sample(direct, 2, true, true)
	if next := s.nextHandoffs()[pair]; next.GetKind() != fleet.PathIPv4 ||
		next.GetSwitchReason() != fleet.PathRecovered || next.GetSwitchBackoff() != 1 {
		t.Fatalf("preferred path did not return with backoff: %v", next)
	} else {
		s.config.Paths[0] = next
	}
	s.paths.now = s.paths.now.Add(pathDwell)
	echo(3)
	sample(direct, 3, false, false)
	sample(tail, 2, true, true)
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("a flapping path bypassed the rate limit: %v", next)
	}
	s.paths.now = s.paths.now.Add(pathDwell)
	delete(s.paths.connected, "b")
	echo(3)
	sample(direct, 3, false, false)
	sample(tail, 2, true, true)
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("a disconnected agent allowed a switch: %v", next)
	}
}

func TestHandoffPreparesBothAgentsBeforeChangingTheSelection(t *testing.T) {
	active := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4,
		FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820",
	}
	alternative := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale,
		FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: "100.64.0.2:51820",
		Previous: active, SwitchReason: fleet.PathFailed,
	}
	pair := pairOf("a", "b")
	s := snapshot{
		servers: []*v1.Server{{Id: "a"}, {Id: "b"}},
		reports: map[string]*agentv1.MeshReport{
			"a": {SupportsPathHandoff: true, SupportsPaddedPathProbes: true},
			"b": {SupportsPathHandoff: true, SupportsPaddedPathProbes: true},
		},
		revision: 4,
		config: &spec.FleetMesh{
			ReviewedPaths: true, Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool,
			Members: []*spec.FleetMeshMember{{ServerId: "a", Slot: 1}, {ServerId: "b", Slot: 2}},
			Paths:   []*spec.FleetMeshPath{active},
		},
		paths: pathInventory{
			approved: map[pathPair]*spec.FleetMeshPath{pair: active},
			stage:    map[pathPair]*spec.FleetMeshPath{pair: alternative},
		},
	}
	m := &Manager{streams: map[string]*stream{
		"a": {send: make(chan *agentv1.MeshDesired, 1), heardAny: true},
		"b": {send: make(chan *agentv1.MeshDesired, 1), heardAny: true},
	}}
	s.paths.now = time.Now()
	if stage := m.prepareTrial(s, s.paths.stage); stage != nil {
		t.Fatal("small probes alone armed a production trial")
	}
	addTestPaddedPath(&s, alternative, nil)
	s.reports["b"].SupportsPaddedPathProbes = false
	if stage := m.prepareTrial(s, s.paths.stage); stage != nil {
		t.Fatal("an older agent's peer moved without support for the new trial")
	}
	s.reports["b"].SupportsPaddedPathProbes = true
	s.paths.stage = m.prepareTrial(s, s.paths.stage)
	if ready := m.distribute(s); len(ready) != 0 || m.pathTrial == nil {
		t.Fatal("the path did not enter prepare")
	}
	m.reports = s.reports
	for _, id := range []string{"a", "b"} {
		d := m.streams[id].last
		peer := d.GetPeers()[0]
		if peer.GetEndpoint() != fleet.PathEndpoint(active, peer.GetServerId()) || peer.GetRouteMtu() != fleet.TailscaleMTU ||
			len(peer.GetAlternateOuterAddresses()) != 0 || d.GetPathLease().GetTrialStart() {
			t.Fatalf("prepare changed the endpoint or opened ingress before activation on %s: %v", id, d)
		}
		m.streams[id].reported = fleet.PolicyDigest(d)
	}
	if ready := m.distribute(s); len(ready) != 0 || !m.pathTrial.started {
		t.Fatal("prepared digests did not arm the trial")
	}
	if ready := m.distribute(s); len(ready) != 0 {
		t.Fatal("activation substituted for WireGuard proof")
	}
	for _, id := range []string{"a", "b"} {
		lease := m.streams[id].last.GetPathLease()
		if !lease.GetTrialStart() {
			t.Fatal("participant was not activated")
		}
		m.streams[id].reported = fleet.PolicyDigest(lease.GetSettled())
		m.reports[id].TrialPassedLease = lease.GetId()
		if ready := m.distribute(s); (id == "a" && len(ready) != 0) || (id == "b" && !proto.Equal(pathSelection(ready[pair]), pathSelection(alternative))) {
			t.Fatalf("wrong readiness after %s reported its trial: %v", id, ready)
		}
	}
	delete(m.streams, "b")
	if ready := m.distribute(s); len(ready) != 0 {
		t.Fatal("the disconnected agent's old acknowledgement allowed a switch")
	}
}

func TestEchoHistorySurvivesUnrelatedRevisions(t *testing.T) {
	now := time.Now()
	p := &agentv1.MeshDesired{PublicKey: bytes.Repeat([]byte{1}, 32), Peers: []*agentv1.MeshPeer{
		{ServerId: "b", PublicKey: bytes.Repeat([]byte{2}, 32), Endpoint: "192.0.2.2:51820"},
	}}
	s := &stream{applied: p}
	for i := range 3 {
		p.Generation = uint64(i + 1)
		s.observePaths(&agentv1.MeshReport{Running: true, Generation: p.GetGeneration(), Peers: []*agentv1.MeshHandshake{{ServerId: "b"}}}, now.Add(time.Duration(i)*6*time.Second))
	}
	if s.echoes["b"].misses != 3 {
		t.Fatalf("unrelated revisions reset the failure evidence: %+v", s.echoes["b"])
	}
	p.Peers[0].Endpoint = "100.64.0.2:51820"
	s.observePaths(&agentv1.MeshReport{Running: true, Generation: p.GetGeneration(), Peers: []*agentv1.MeshHandshake{{ServerId: "b"}}}, now.Add(time.Minute))
	if s.echoes["b"].misses != 1 {
		t.Fatalf("the replacement inherited failure evidence: %+v", s.echoes["b"])
	}
}

func TestReconnectWaitsForPathSizingCapability(t *testing.T) {
	active := []*spec.FleetMeshPath{
		{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820"},
		{FirstServer: "a", SecondServer: "c", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: "100.64.0.3:51820"},
	}
	for _, modern := range []bool{false, true} {
		s := snapshot{
			servers: []*v1.Server{{Id: "a"}, {Id: "b"}, {Id: "c"}},
			reports: map[string]*agentv1.MeshReport{},
			config: &spec.FleetMesh{
				ReviewedPaths: true, Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool, Paths: active,
				Members: []*spec.FleetMeshMember{{ServerId: "a", Slot: 1}, {ServerId: "b", Slot: 2}, {ServerId: "c", Slot: 3}},
			},
			paths: pathInventory{approved: map[pathPair]*spec.FleetMeshPath{pairOf("a", "b"): active[0], pairOf("a", "c"): active[1]}},
		}
		st := &stream{send: make(chan *agentv1.MeshDesired, 1)}
		m := &Manager{streams: map[string]*stream{"a": st}}
		m.distribute(s)
		if !st.last.GetProbe() {
			t.Fatalf("a reconnect received a mutable policy before identifying the agent: %v", st.last)
		}
		st.heardAny = true
		s.reports["a"] = &agentv1.MeshReport{SupportsPathHandoff: modern}
		m.distribute(s)
		if modern {
			if st.last.GetPathMtu() != 0 || st.last.GetPeers()[0].GetRouteMtu() != fleet.PathMTUIPv4 ||
				st.last.GetPeers()[1].GetRouteMtu() != fleet.TailscaleMTU {
				t.Fatalf("the sized agent received the wrong policy: %v", st.last)
			}
		} else if st.last.GetPathMtu() != fleet.TailscaleMTU {
			t.Fatalf("the older agent did not get the legacy MTU: %v", st.last)
		}
	}
}

func TestConfirmationRequiresEchoOnTheSettledSelectionAndGeneration(t *testing.T) {
	now := time.Now()
	active := &agentv1.MeshDesired{Generation: 12, Peers: []*agentv1.MeshPeer{
		{ServerId: "b", Endpoint: "100.64.0.2:51820", RouteMtu: fleet.TailscaleMTU},
	}}
	prepare := proto.CloneOf(active)
	prepare.PathLease = &agentv1.MeshPathLease{Settled: active}
	s := &stream{applied: prepare}
	echo := &agentv1.MeshHandshake{ServerId: "b", ProbePassed: true, ProbeEndpoint: "192.0.2.2:51820", ProbeGeneration: 12}
	report := &agentv1.MeshReport{Running: true, Generation: 12, Peers: []*agentv1.MeshHandshake{echo}}
	s.observePaths(report, now)
	if h := s.echoes["b"]; h.passed || !h.verified.IsZero() {
		t.Fatalf("echo on previous ingress confirmed the new path: %+v", h)
	}
	echo.ProbeEndpoint = active.GetPeers()[0].GetEndpoint()
	s.observePaths(report, now)
	if h := s.echoes["b"]; !h.passed || !h.verified.IsZero() {
		t.Fatalf("overlapping ingress allowed a durable confirmation: %+v", h)
	}
	s.applied = active
	echo.ProbeGeneration--
	s.observePaths(report, now)
	if h := s.echoes["b"]; !h.verified.IsZero() {
		t.Fatalf("another generation confirmed the new path: %+v", h)
	}
	echo.ProbeGeneration++
	echo.ProbeRelayEndpoint = "192.0.2.3:51821"
	s.observePaths(report, now)
	if h := s.echoes["b"]; !h.verified.IsZero() {
		t.Fatalf("a different relay confirmed the new path: %+v", h)
	}
	echo.ProbeRelayEndpoint = ""
	for i := range pathMisses {
		echo.ProbeMtu = fleet.TailscaleMTU
		s.observePaths(report, now.Add(time.Duration(i)*5*time.Second))
	}
	if h := s.echoes["b"]; !h.passed || h.fullMisses != pathMisses || !h.verified.IsZero() {
		t.Fatalf("small passing echoes masked the size failure: %+v", h)
	}
	echo.FullProbePassed = true
	s.observePaths(report, now)
	if h := s.echoes["b"]; !h.verified.Equal(now) {
		t.Fatalf("the settled pinned echo did not confirm the path: %+v", h)
	}
}

func TestLegacyRelayKeepsOtherPairsWhenOneCanExit(t *testing.T) {
	members := map[string]*spec.FleetMeshMember{}
	for _, id := range []string{"a", "b", "c", "relay"} {
		members[id] = &spec.FleetMeshMember{ServerId: id}
	}
	relay := members["relay"]
	config := &spec.FleetMesh{ReviewedPaths: true, RelayServer: "relay"}
	for _, p := range []pathPair{{"a", "b"}, {"a", "c"}, {"b", "c"}} {
		config.Paths = append(config.Paths, &spec.FleetMeshPath{FirstServer: p.first, SecondServer: p.second, Kind: fleet.PathRelay})
	}
	s := snapshot{
		config: config, reports: map[string]*agentv1.MeshReport{"relay": {}},
		paths: pathInventory{connected: map[string]bool{"relay": true}},
	}
	exit := pairOf("a", "b")
	for _, connected := range []bool{true, false} {
		s.paths.connected["relay"] = connected
		if !s.relayExitBlocked(exit, relay, members) {
			t.Fatalf("legacy relay with connected=%t would lose two working pairs", connected)
		}
	}
	s.paths.connected["relay"] = true
	s.reports["relay"].SupportsMeshRestrictedPeers = true
	if s.relayExitBlocked(exit, relay, members) {
		t.Fatal("an established restricted relay blocked a safe exit")
	}
	config.Paths = config.Paths[:1]
	delete(s.paths.connected, "relay")
	if s.relayExitBlocked(exit, relay, members) {
		t.Fatal("the last pair needed permission from an absent relay")
	}
}

func TestRelayHandoffProofAndRollbackSurviveControlRestart(t *testing.T) {
	const original, candidate = "192.0.2.1:51821", "192.0.2.2:51821"
	config := &spec.FleetMesh{ReviewedPaths: true, RelayServer: "relay", Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool}
	s := snapshot{config: config, revision: 7, reports: map[string]*agentv1.MeshReport{}, paths: pathInventory{
		now: time.Now().Truncate(time.Second), connected: map[string]bool{}, approved: map[pathPair]*spec.FleetMeshPath{},
		echoes: map[string]map[string]echoHistory{}, samples: map[pathProbeKey]pathSamples{}, results: map[pathProbeKey]*agentv1.MeshPathProbeResult{},
		identities: map[string]string{}, receipts: map[string]map[receiptKey]pathReceipt{"relay": {}},
	}}
	m := &Manager{streams: map[string]*stream{}, reports: s.reports}
	for i, id := range []string{"a", "b", "c", "relay"} {
		member := &spec.FleetMeshMember{
			ServerId: id, Slot: uint32(i + 1), PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32),
			TransitPublicKey: bytes.Repeat([]byte{byte(i + 11)}, 32),
		}
		config.Members = append(config.Members, member)
		s.servers = append(s.servers, &v1.Server{Id: id, Name: id})
		s.paths.connected[id], s.paths.identities[id] = true, id
		s.paths.echoes[id] = map[string]echoHistory{}
		s.reports[id] = &agentv1.MeshReport{
			PublicKey: member.GetPublicKey(), TransitPublicKey: member.GetTransitPublicKey(),
			SupportsPathProbes: true, SupportsPathHandoff: true, SupportsPaddedPathProbes: true, SupportsMeshTransit: true, SupportsMeshRestrictedPeers: true,
		}
		m.streams[id] = &stream{send: make(chan *agentv1.MeshDesired, 1), heardAny: true}
	}
	members := s.membersInFleet()
	relay := members["relay"]
	relay.Endpoint, relay.OuterAddress = "192.0.2.1:51820", "192.0.2.1"
	s.paths.endpoints = map[string][]*agentv1.MeshPathProbeEndpoint{"relay": {
		{Kind: fleet.PathRelay, Address: original}, {Kind: fleet.PathRelay, Address: candidate},
	}}
	s.paths.discovered = s.paths.endpoints
	for _, ep := range []string{original, candidate} {
		config.Candidates = append(config.Candidates, &spec.FleetMeshCandidate{ServerId: "relay", Kind: fleet.PathRelay, Endpoint: ep})
	}
	for _, pair := range []pathPair{{"a", "b"}, {"b", "c"}} {
		live := &spec.FleetMeshPath{FirstServer: pair.first, SecondServer: pair.second, Kind: fleet.PathRelay, RelayEndpoint: original}
		config.Paths = append(config.Paths, live)
		s.paths.approved[pair] = live
	}
	sample := func() {
		for _, ep := range []string{original, candidate} {
			for _, from := range []string{"a", "b", "c"} {
				key := pathProbeKey{from, "relay", fleet.PathRelay, ep}
				var rows pathSamples
				for i := range pathReturns {
					at := s.paths.now.Add(-time.Duration(i) * 10 * time.Second)
					expiry := at.Truncate(fleet.ProbeLifetime / 2).Add(fleet.ProbeLifetime)
					hash := sha256.Sum256(pathKey(s.paths.secret, expiry.Unix(), from, "relay"))
					raw := sha256.Sum256([]byte(ep + from + at.String()))
					nonce := [16]byte(raw[:16])
					row := &agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed, CheckedUnix: at.Unix(), KeyId: hash[:16], Nonce: nonce[:], ObservedSource: "192.0.2.3"}
					rows[i] = row
					s.paths.receipts["relay"][receiptKey{from, [16]byte(hash[:16]), nonce}] = pathReceipt{
						at, &agentv1.MeshPathReceipt{Destination: ep, Source: row.GetObservedSource()},
					}
				}
				s.paths.samples[key], s.paths.results[key] = rows, rows[0]
			}
		}
		for _, ep := range []string{original, candidate} {
			for _, pair := range [][2]string{{"a", "b"}, {"b", "c"}} {
				addTestPaddedPath(&s, &spec.FleetMeshPath{FirstServer: pair[0], SecondServer: pair[1], Kind: fleet.PathRelay, RelayEndpoint: ep}, relay)
			}
		}
	}
	setEchoes := func(lives []*spec.FleetMeshPath, misses int) {
		for _, live := range lives {
			a, b := members[live.GetFirstServer()], members[live.GetSecondServer()]
			for _, ends := range [][2]*spec.FleetMeshMember{{a, b}, {b, a}} {
				s.paths.echoes[ends[0].GetServerId()][ends[1].GetServerId()] = echoHistory{
					at: s.paths.now, misses: misses, selection: s.echoSelection(live, ends[0], ends[1], relay),
				}
			}
		}
	}
	sample()
	setEchoes(config.GetPaths(), 0)
	if live := s.relayHandoffs(relay, members, candidate, false); len(live) != 0 {
		t.Fatal("a relay move can strand a working client after an asymmetric crash")
	}
	reviewed, _, err := s.candidate(&v1.PlanServerMeshRequest{}, true)
	if err != nil || len(reviewed.GetPaths()) != len(config.GetPaths()) {
		t.Fatalf("review did not offer the measured relay move: %v, %v", reviewed, err)
	}
	for _, path := range reviewed.GetPaths() {
		if path.GetRelayEndpoint() != candidate || path.GetSwitchReason() != fleet.PathRelayMoved || fleet.PreviousPath(path, relay).GetRelayEndpoint() != original {
			t.Fatalf("reviewed move lost its relay-bound rollback or status: %v", path)
		}
		if !reviewedRelayMove(true, path, relay, relay) || reviewedRelayMove(false, path, relay, relay) {
			t.Fatal("the reviewed move had the wrong live proof gate")
		}
	}
	setEchoes(config.GetPaths(), pathMisses)
	s.paths.stage = m.prepareTrial(s, s.relayHandoffs(relay, members, candidate, false))
	if len(s.paths.stage) != 2 {
		t.Fatalf("relay move did not stage the entire group: %v", s.paths.stage)
	}
	if got := m.distribute(s); len(got) != 0 {
		t.Fatal("the relay move committed before prepare")
	}
	for _, id := range []string{"relay", "a", "b", "c"} {
		policy := m.streams[id].last
		m.streams[id].reported = fleet.PolicyDigest(policy)
		if id != "relay" && (policy.GetTransit().GetPeers()[0].GetEndpoint() != original ||
			len(policy.GetPathLease().GetTrialPeers()) != map[string]int{"a": 1, "b": 2, "c": 1}[id]) {
			t.Fatalf("the %s prepare moved production or omitted data proof: %v", id, policy)
		}
	}
	if got := m.distribute(s); len(got) != 0 || !m.pathTrial.started {
		t.Fatal("prepare must arm both pairs without committing")
	}
	m.distribute(s)
	for _, id := range []string{"a", "b", "c"} {
		lease := m.streams[id].last.GetPathLease()
		s.reports[id].TrialPassedLease = lease.GetId()
		m.streams[id].reported = fleet.PolicyDigest(lease.GetSettled())
		ready := m.distribute(s)
		if id != "c" && len(ready) != 0 || id == "c" && len(ready) != 2 {
			t.Fatalf("wrong readiness after %s trial: %v", id, ready)
		}
		if id == "c" {
			s.paths.stage = ready
		}
	}
	committed := s.automaticPaths()
	raw, err := proto.Marshal(committed)
	if err != nil {
		t.Fatal(err)
	}
	// The new controller has only the committed selection and fresh reports.
	s.config = &spec.FleetMesh{}
	if err := proto.Unmarshal(raw, s.config); err != nil {
		t.Fatal(err)
	}
	s.revision++
	s.paths.stage = nil
	s.paths.now = s.paths.now.Add(2 * time.Minute)
	sample()
	if got := s.automaticPaths(); got != nil {
		t.Fatalf("admitted a-c into the unconfirmed relay move: %v", got)
	}
	// Show that the missing a-c pair actually qualified at the new address.
	s.paths.confirmed = map[string]map[[32]byte]bool{}
	for _, path := range s.config.GetPaths() {
		a, b := members[path.GetFirstServer()], members[path.GetSecondServer()]
		for _, ends := range [][2]*spec.FleetMeshMember{{a, b}, {b, a}} {
			id := ends[0].GetServerId()
			if s.paths.confirmed[id] == nil {
				s.paths.confirmed[id] = map[[32]byte]bool{}
			}
			s.paths.confirmed[id][confirmationToken(path, s.echoSelection(path, ends[0], ends[1], relay))] = true
		}
	}
	if path := fleet.ReviewedPath(s.automaticPaths(), "a", "c"); path.GetRelayEndpoint() != candidate {
		t.Fatalf("the new pair never became admissible after confirmation: %v", path)
	}
	s.paths.confirmed = nil
	setEchoes(committed.GetPaths(), pathMisses)
	ab := pairOf("a", "b")
	oldEcho := s.paths.echoes["a"]["b"]
	oldEcho.selection.relay = original
	s.paths.echoes["a"]["b"] = oldEcho
	s.paths.connected["c"] = false
	if changes := s.nextHandoffs(); len(changes) != 0 {
		t.Fatalf("a mixed, partially applied group changed its selection while a client was away: %v", changes)
	}
	// C is still absent. Two unrelated enrolled clients must be able to
	// use the current relay once the persisted window ends.
	beforeDeadline := s.paths.now
	for i, id := range []string{"d", "e"} {
		member := &spec.FleetMeshMember{
			ServerId: id, Slot: uint32(5 + i), PublicKey: bytes.Repeat([]byte{byte(9 + i)}, 32),
			TransitPublicKey: bytes.Repeat([]byte{byte(19 + i)}, 32),
		}
		s.config.Members = append(s.config.Members, member)
		members[id] = member
		s.paths.echoes[id] = map[string]echoHistory{}
		s.servers = append(s.servers, &v1.Server{Id: id, Name: id})
		s.paths.connected[id] = true
		s.reports[id] = &agentv1.MeshReport{
			PublicKey: member.GetPublicKey(), TransitPublicKey: member.GetTransitPublicKey(),
			SupportsPathProbes: true, SupportsPathHandoff: true, SupportsPaddedPathProbes: true, SupportsMeshTransit: true,
		}
		s.paths.results[pathProbeKey{id, "relay", fleet.PathRelay, candidate}] = &agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed}
	}
	deadlineAt := time.Unix(committed.GetPaths()[0].GetSwitchedUnix(), 0).Add(relayMoveWindow)
	s.paths.now = deadlineAt.Add(-time.Second)
	olderRejection := proto.CloneOf(committed.GetPaths()[0])
	olderRejection.Rejected = olderRejection.GetPrevious()
	olderRejection.RetryAfterUnix = olderRejection.GetSwitchedUnix() - 1
	if !s.relayMoveOpen(olderRejection) {
		t.Fatal("an earlier rejection was mistaken for rollback of the current move")
	}
	if got := fleet.ReviewedPath(s.automaticPaths(), "d", "e"); got != nil {
		t.Fatalf("admitted a relay pair before the window elapsed: %v", got)
	}
	s.paths.now = deadlineAt
	for _, id := range []string{"a", "b", "c"} {
		delete(s.paths.results, pathProbeKey{id, "relay", fleet.PathRelay, candidate})
	}
	admitted := s.automaticPaths()
	if got := fleet.ReviewedPath(admitted, "d", "e"); got.GetRelayEndpoint() != candidate {
		t.Fatalf("an absent original client still held a healthy pair after the deadline: %v", got)
	}
	beforeAdmission := s.config
	s.config = admitted
	s.paths.connected["c"] = true
	sample()
	setEchoes(beforeAdmission.GetPaths(), pathMisses)
	for _, ends := range [][2]string{{"a", "b"}, {"b", "a"}} {
		from, to := ends[0], ends[1]
		h := s.paths.echoes[from][to]
		h.misses, h.passed = pathMisses, false
		s.paths.echoes[from][to] = h
		k := pathProbeKey{from, "relay", fleet.PathRelay, candidate}
		rows := pathSamples{}
		for i := range rows {
			rows[i] = &agentv1.MeshPathProbeResult{Outcome: fleet.ProbeNoAnswer, CheckedUnix: s.paths.now.Add(-time.Duration(i) * time.Second).Unix()}
		}
		s.paths.samples[k], s.paths.results[k] = rows, rows[0]
	}
	fallback := s.nextHandoffs()
	if len(fallback) != 2 || fallback[pairOf("a", "b")].GetRelayEndpoint() != original ||
		fallback[pairOf("b", "c")].GetRelayEndpoint() != original || fallback[pairOf("d", "e")] != nil {
		t.Fatalf("an admitted pair prevented the disconnected relay group restoring its old address: %v", fallback)
	}
	s.paths.stage = fallback
	split := s.automaticPaths()
	s.paths.stage = nil
	if clientRelayEndpoint(split, relay, "a") != original || clientRelayEndpoint(split, relay, "d") != candidate {
		t.Fatal("the recovered clients and the newly admitted clients did not retain separate relay endpoints")
	}
	s.config = beforeAdmission
	// Continue the original client's rollback case inside the window.
	s.config.Members = s.config.Members[:len(s.config.Members)-2]
	s.servers = s.servers[:len(s.servers)-2]
	delete(s.paths.connected, "d")
	delete(s.paths.connected, "e")
	s.paths.now = beforeDeadline
	s.paths.connected["c"] = true
	sample()
	setEchoes(committed.GetPaths(), pathMisses)
	for _, ends := range [][2]string{{"a", "b"}, {"b", "a"}} {
		h := s.paths.echoes[ends[0]][ends[1]]
		h.misses = pathMisses
		s.paths.echoes[ends[0]][ends[1]] = h
	}
	rollback := s.nextHandoffs()
	if len(rollback) != 2 || rollback[ab].GetRelayEndpoint() != original ||
		rollback[ab].GetRejected().GetRelayEndpoint() != candidate {
		t.Fatalf("restart lost the unconfirmed relay move or rollback backoff: %v", rollback)
	}
	s.paths.stage = rollback
	s.config = s.automaticPaths()
	s.paths.stage = nil
	if s.relayMoveUnconfirmed(relay, members) {
		t.Fatal("a verified rollback started a new admission hold")
	}
	s.paths.now = s.paths.now.Add(3 * time.Minute)
	sample()
	setEchoes(s.config.GetPaths(), pathMisses)
	if changes := s.nextHandoffs(); len(changes) != 0 {
		t.Fatalf("the rejected address was eligible during backoff: %v", changes)
	}
	deadline := time.Unix(rollback[ab].GetRetryAfterUnix(), 0)
	s.paths.now = deadline.Add(time.Second)
	s.paths.stable = map[pathProbeKey]probeStability{}
	for _, from := range []string{"a", "b", "c"} {
		s.paths.stable[pathProbeKey{from, "relay", fleet.PathRelay, candidate}] = probeStability{since: deadline.Add(-2 * pathHold)}
	}
	sample()
	setEchoes(s.config.GetPaths(), pathMisses)
	if changes := s.nextHandoffs(); len(changes) != 0 {
		t.Fatalf("evidence before the retry deadline counted toward the fresh hold: %v", changes)
	}
	s.paths.stable = nil
	s.paths.now = deadline.Add(2 * pathHold)
	sample()
	setEchoes(s.config.GetPaths(), pathMisses)
	if changes := s.nextHandoffs(); len(changes) != 0 {
		t.Fatalf("restart plus expiry allowed the rejected address without a fresh hold: %v", changes)
	}
	s.paths.stable = map[pathProbeKey]probeStability{}
	for _, from := range []string{"a", "b", "c"} {
		s.paths.stable[pathProbeKey{from, "relay", fleet.PathRelay, candidate}] = probeStability{since: s.paths.now.Add(-3 * pathHold)}
	}
	if changes := s.nextHandoffs(); len(changes) != 2 || changes[ab].GetRelayEndpoint() != candidate {
		t.Fatalf("continuous evidence after the retry deadline did not rearm the candidate: %v", changes)
	}
}

func addTestPaddedPath(s *snapshot, path *spec.FleetMeshPath, relay *spec.FleetMeshMember) {
	if s.paths.padded == nil {
		s.paths.padded = make(map[pathProbeKey]pathSamples)
	}
	if s.paths.receipts == nil {
		s.paths.receipts = make(map[string]map[receiptKey]pathReceipt)
	}
	for _, key := range s.pathKeys(path, relay) {
		if s.paths.receipts[key.to] == nil {
			s.paths.receipts[key.to] = make(map[receiptKey]pathReceipt)
		}
		var rows pathSamples
		for i := range 2 {
			at := s.paths.now.Add(-time.Duration(i) * time.Second)
			expires := at.Truncate(fleet.ProbeLifetime / 2).Add(fleet.ProbeLifetime)
			hash := sha256.Sum256(pathKey(s.paths.secret, expires.Unix(), s.paths.identities[key.from], s.paths.identities[key.to]))
			sum := sha256.Sum256([]byte("padded" + key.endpoint + key.from + at.String()))
			nonce := [16]byte(sum[:16])
			size := fleet.PathProbePayload(key.kind)
			rows[i] = &agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed, CheckedUnix: at.Unix(), KeyId: hash[:16], Nonce: nonce[:], ObservedSource: "192.0.2.3", PayloadSize: size}
			s.paths.receipts[key.to][receiptKey{key.from, [16]byte(hash[:16]), nonce}] = pathReceipt{at, &agentv1.MeshPathReceipt{
				Destination: key.endpoint, Source: rows[i].GetObservedSource(), Tailscale: key.kind == fleet.PathTailscale, PayloadSize: size,
			}}
		}
		s.paths.padded[key] = rows
	}
}

func TestFailedProductionTrialRecordsBackoffAcrossRestart(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	pair := pairOf("a", "b")
	live := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale}
	candidate := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4,
		FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820", SwitchReason: fleet.PathRecovered,
	}
	s := snapshot{
		revision: 2, config: &spec.FleetMesh{Paths: []*spec.FleetMeshPath{live}},
		reports: map[string]*agentv1.MeshReport{"a": {TrialFailedLease: "trial"}},
		paths:   pathInventory{now: now, connected: map[string]bool{"a": true}},
	}
	m := &Manager{pathTrial: &pathTrial{
		id: "trial", started: true, deadline: now.Add(time.Minute), revision: s.revision,
		paths: map[pathPair]*spec.FleetMeshPath{pair: candidate}, agents: map[string]*agentv1.MeshPathLease{"a": {}},
	}}
	if next := m.prepareTrial(s, nil); next != nil {
		t.Fatal("a failed trial remained eligible for commit")
	}
	rejection := m.rejectedPaths(s)
	data, err := proto.Marshal(rejection)
	if err != nil {
		t.Fatal(err)
	}
	config := &spec.FleetMesh{}
	if err := proto.Unmarshal(data, config); err != nil {
		t.Fatal(err)
	}
	got := config.GetPaths()[0]
	s.paths.now = now.Add(9 * time.Minute)
	if !proto.Equal(pathSelection(got), pathSelection(live)) || !s.rejectedPath(got, candidate, nil) ||
		got.GetTrialRetrySeconds() != 600 || got.GetRetryAfterUnix() != now.Add(10*time.Minute).Unix() {
		t.Fatalf("the restarted controller lost the path or rejection: %v", got)
	}
	another := proto.CloneOf(candidate)
	another.Kind, another.FirstEndpoint, another.SecondEndpoint = fleet.PathIPv6, "[2001:db8::1]:51820", "[2001:db8::2]:51820"
	alternated := rejectedTrialPath(got, another, now.Add(time.Minute))
	raw, err := proto.Marshal(alternated)
	if err != nil {
		t.Fatal(err)
	}
	restored := &spec.FleetMeshPath{}
	if err := proto.Unmarshal(raw, restored); err != nil {
		t.Fatal(err)
	}
	if first, second := rejectionFor(restored, candidate), rejectionFor(restored, another); first.GetRetryAfterUnix() != now.Add(10*time.Minute).Unix() ||
		second.GetRetryAfterUnix() != now.Add(11*time.Minute).Unix() || !s.rejectedPath(restored, candidate, nil) || !s.rejectedPath(restored, another, nil) {
		t.Fatalf("alternating failures erased a deadline across restart: %v", restored)
	}
	got = restored
	if doubled := rejectedTrialPath(got, candidate, now); doubled.GetTrialRetrySeconds() != 1200 {
		t.Fatalf("a second failure did not double the cooldown: %v", doubled)
	}
	for range 10 {
		got = rejectedTrialPath(got, candidate, now)
	}
	if got.GetTrialRetrySeconds() != 86400 {
		t.Fatalf("the rejection ceiling is wrong: %v", got)
	}
}

func TestRemovalCancelsQueuedTrialAndRevokesSettledPolicy(t *testing.T) {
	active := &agentv1.MeshDesired{
		ListenPort: fleet.Port, Peers: []*agentv1.MeshPeer{
			{ServerId: "b", Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20"},
			{ServerId: "c", Address: "10.111.255.3/32", ContainerBlock: "10.112.32.0/20"},
		},
		Ingress:    []*agentv1.MeshIngress{{From: "10.111.255.1/32", To: "10.112.16.3", Port: 80}},
		DnsRecords: []*agentv1.MeshDNSRecord{{ServerId: "b", Address: "10.112.16.3"}},
	}
	queued := proto.CloneOf(active)
	queued.PathLease = &agentv1.MeshPathLease{Id: "pending", Settled: active, TrialStart: true}
	st := &stream{last: queued, send: make(chan *agentv1.MeshDesired, 1)}
	m := &Manager{streams: map[string]*stream{"a": st}, removed: map[string]bool{}, pathTrial: &pathTrial{id: "pending"}}
	st.send <- queued
	m.Removed("b")
	got := <-st.send
	if m.pathTrial != nil || got.GetPathLease() != nil || len(got.GetPeers()) != 1 || got.GetPeers()[0].GetServerId() != "c" ||
		len(got.GetIngress()) != 0 || len(got.GetDnsRecords()) != 0 {
		t.Fatalf("the superseding removal kept the trial or revoked authority: %v", got)
	}
}

func TestPrepareSkipsUnsupportedPairsAndExplainsWildcard(t *testing.T) {
	s := snapshot{
		config: &spec.FleetMesh{Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool, ReviewedPaths: true}, reports: map[string]*agentv1.MeshReport{},
		paths: pathInventory{
			now: time.Now(), approved: map[pathPair]*spec.FleetMeshPath{},
			endpoints: map[string][]*agentv1.MeshPathProbeEndpoint{}, results: map[pathProbeKey]*agentv1.MeshPathProbeResult{},
		},
	}
	for i, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		key := bytes.Repeat([]byte{byte(i + 1)}, 32)
		s.config.Members = append(s.config.Members, &spec.FleetMeshMember{ServerId: id, PublicKey: key})
		s.servers = append(s.servers, &v1.Server{Id: id})
		s.reports[id] = &agentv1.MeshReport{PublicKey: key, SupportsPathHandoff: true, SupportsPaddedPathProbes: true}
	}
	live := []*spec.FleetMeshPath{
		{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820"},
		{FirstServer: "c", SecondServer: "d", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.3:51820", SecondEndpoint: "192.0.2.4:51820"},
		{FirstServer: "e", SecondServer: "f", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.5:51820", SecondEndpoint: "192.0.2.6:51820"},
	}
	s.config.Paths = live
	for _, path := range live {
		s.paths.approved[pairOf(path.GetFirstServer(), path.GetSecondServer())] = path
	}
	candidates := map[pathPair]*spec.FleetMeshPath{
		pairOf("a", "b"): {FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: "100.64.0.2:51820"},
		pairOf("c", "d"): {FirstServer: "c", SecondServer: "d", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.3:51822", SecondEndpoint: "192.0.2.4:51820"},
		pairOf("e", "f"): {FirstServer: "e", SecondServer: "f", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.5:51820", SecondEndpoint: "100.64.0.6:51820"},
	}
	for _, path := range candidates {
		addTestPaddedPath(&s, path, nil)
		for _, ids := range [][2]string{{path.GetFirstServer(), path.GetSecondServer()}, {path.GetSecondServer(), path.GetFirstServer()}} {
			from, to := ids[0], ids[1]
			endpoint := fleet.PathEndpoint(path, to)
			s.paths.endpoints[to] = append(s.paths.endpoints[to], &agentv1.MeshPathProbeEndpoint{Kind: path.GetKind(), Address: endpoint})
			source, _ := fleet.Endpoint(fleet.PathEndpoint(path, from))
			s.paths.results[pathProbeKey{from, to, path.GetKind(), endpoint}] = &agentv1.MeshPathProbeResult{
				Outcome: fleet.ProbePassed, ObservedSource: source.Addr().String(),
			}
		}
	}
	if s.trialProblem(live[0], candidates[pairOf("a", "b")], nil) != trialAsymmetric ||
		s.trialProblem(live[1], candidates[pairOf("c", "d")], nil) != trialSameAddress {
		t.Fatal("unsupported endpoint shapes have no precise reason")
	}
	m := &Manager{}
	if next := m.prepareTrial(s, candidates); len(next) != 1 || next[pairOf("e", "f")] == nil {
		t.Fatalf("an unsupported pair starved an eligible one: %v", next)
	}
	manual := s.choosePaths(s.config.GetMembers(), nil, true, "")
	for _, pair := range []pathPair{pairOf("a", "b"), pairOf("c", "d")} {
		if !proto.Equal(manual[pair], candidates[pair]) {
			t.Fatalf("review did not offer the tested path for %v: %v", pair, manual[pair])
		}
	}
	s.config.Paths = append(s.config.Paths, &spec.FleetMeshPath{FirstServer: "e", SecondServer: "g", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.5:51820"})
	if s.trialProblem(live[2], candidates[pairOf("e", "f")], nil) != trialSharedIngress {
		t.Fatal("a wildcard peer left the candidate able to roam after expiry")
	}
}

func TestRelayReplacementDoesNotInheritUnreviewedPreviousAddress(t *testing.T) {
	r, selected := &spec.FleetMeshMember{ServerId: "r", TransitPublicKey: bytes.Repeat([]byte{1}, 32)},
		&spec.FleetMeshMember{ServerId: "s", TransitPublicKey: bytes.Repeat([]byte{2}, 32)}
	prev := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathRelay, RelayEndpoint: "192.0.2.1:51821"}
	live := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, Previous: prev, PreviousRelayIdentity: fleet.RelayIdentity(r)}
	s := snapshot{config: &spec.FleetMesh{
		RelayServer: "s", Members: []*spec.FleetMeshMember{selected}, Paths: []*spec.FleetMeshPath{live},
		Candidates: []*spec.FleetMeshCandidate{{ServerId: "s", Kind: fleet.PathRelay, Endpoint: "192.0.2.2:51821"}},
	}}
	candidate := &agentv1.MeshPathProbeEndpoint{Kind: fleet.PathRelay, Address: prev.GetRelayEndpoint()}
	if s.rollbackProbe("a", "s", candidate) || relayTrialApproved(s.config, live, prev, selected) || prunePathHistory(live, s.config, selected).GetPrevious() != nil {
		t.Fatal("a new relay inherited the old relay's rollback authority")
	}
}
