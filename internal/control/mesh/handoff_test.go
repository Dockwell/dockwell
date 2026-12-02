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
	direct := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820"}
	tail := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.1:51820"}
	v6 := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv6, FirstEndpoint: "[2001:db8::1]:51820"}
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
		ep := &agentv1.MeshPathProbeEndpoint{Kind: path.GetKind(), Address: path.GetFirstEndpoint()}
		s.config.Candidates = append(s.config.Candidates, &spec.FleetMeshCandidate{ServerId: "a", Kind: ep.GetKind(), Endpoint: ep.GetAddress()})
		s.paths.endpoints["a"] = append(s.paths.endpoints["a"], ep)
		s.paths.discovered["a"] = append(s.paths.discovered["a"], ep)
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
		key := s.pathKeys(path, nil)[0]
		var rows pathSamples
		for i := range n {
			at := s.paths.now.Add(-time.Duration(i) * 30 * time.Second)
			expiry := at.Truncate(fleet.ProbeLifetime / 2).Add(fleet.ProbeLifetime)
			sum := sha256.Sum256(pathKey(s.paths.secret, expiry.Unix(), "sender", "receiver"))
			digest := sha256.Sum256([]byte(path.GetKind() + at.String()))
			nonce := [16]byte(digest[:16])
			row := &agentv1.MeshPathProbeResult{CheckedUnix: at.Unix(), Outcome: fleet.ProbeNoAnswer, KeyId: sum[:16], Nonce: nonce[:]}
			if passed {
				row.Outcome = fleet.ProbePassed
				row.ObservedSource = "192.0.2.2"
			}
			if receipt {
				token := receiptKey{"b", [16]byte(sum[:16]), nonce}
				s.paths.receipts["a"][token] = pathReceipt{at, &agentv1.MeshPathReceipt{
					Destination: key.endpoint, Source: row.ObservedSource, Tailscale: key.kind == fleet.PathTailscale,
				}}
			}
			rows[i] = row
		}
		s.paths.samples[key], s.paths.results[key] = rows, rows[0]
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
	s.paths.stable = map[pathProbeKey]probeStability{s.pathKeys(direct, nil)[0]: {since: now}}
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
			"a": {SupportsPathHandoff: true},
			"b": {SupportsPathHandoff: true},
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
	s.paths.stage = m.prepareTrial(s, s.paths.stage)
	if ready := m.distribute(s); len(ready) != 0 {
		t.Fatal("the path switched before either agent acknowledged prepare")
	}
	for _, id := range []string{"a", "b"} {
		desired := m.streams[id].last
		peer := desired.GetPeers()[0]
		want := fleet.PathEndpoint(active, peer.GetServerId())
		if peer.GetEndpoint() != want || peer.GetRouteMtu() != fleet.PathMTUIPv4 ||
			len(peer.GetAlternateOuterAddresses()) != 1 ||
			peer.GetAlternateOuterAddresses()[0]+":51820" != fleet.PathEndpoint(alternative, peer.GetServerId()) {
			t.Fatalf("prepare changed the endpoint or failed to arm the alternative on %s: %v", id, peer)
		}
		m.streams[id].reported = fleet.PolicyDigest(desired)
		if ready := m.distribute(s); len(ready) != 0 {
			t.Fatal("a prepare acknowledgement substituted for WireGuard proof")
		}
		m.reports = s.reports
		m.reports[id].VerifiedPathLease = m.pathTrial.id
		if ready := m.distribute(s); (id == "a" && len(ready) != 0) || (id == "b" && !proto.Equal(pathSelection(ready[pair]), pathSelection(alternative))) {
			t.Fatalf("wrong readiness after %s acknowledged prepare: %v", id, ready)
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
