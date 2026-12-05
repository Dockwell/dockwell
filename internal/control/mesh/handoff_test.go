// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	agentmesh "github.com/dockwell/dockwell/internal/agent/mesh"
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
			approved:   map[pathPair]*spec.FleetMeshPath{pair: direct},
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
			s.paths.echoes[own.GetServerId()][remote.GetServerId()] = echoHistory{at: s.paths.now, missSince: s.paths.now, misses: misses, passed: misses == 0, selection: echoSelection{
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
				rows[i] = pathSample{row, at}
			}
			s.paths.samples[key], s.paths.results[key] = rows, rows[0].MeshPathProbeResult
		}
		if passed && receipt {
			addTestPaddedPath(&s, path)
		}
	}
	sample(tail, 2, true, true)
	sample(v6, 2, true, true)
	sample(direct, 2, false, false)
	echo(3)
	key := pathProbeKey{"a", "b", fleet.PathIPv4, direct.GetSecondEndpoint()}
	fast, installed := s.pathProbeRetries("a")
	if !fast["b"] || len(installed) != 1 || installed[key] != now.Add(pathInstalledRetryLifetime).Unix() {
		t.Fatalf("two missed probes should keep retrying the installed endpoint: %v, %v", fast, installed)
	}
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("two missed probes changed the path: %v", next)
	}
	sample(direct, 3, false, false)
	echo(1)
	fast, installed = s.pathProbeRetries("a")
	if !fast["b"] || len(installed) != 1 || installed[key] != 0 || s.nextHandoffs()[pair] != nil {
		t.Fatal("one inner miss must request more discovery without opening a trial")
	}
	t.Run("outer pass received with the first inner miss", func(t *testing.T) {
		sample(direct, 1, true, false)
		// The last ordinary check ran before the cut, but its result arrived
		// in the same report as the first inner miss.
		s.paths.results[key].CheckedUnix = now.Add(-time.Second).Unix()
		_, installed := s.pathProbeRetries("a")
		if until := installed[key]; until != now.Add(pathInstalledRetryLifetime).Unix() {
			t.Fatalf("a delayed outer pass paused the installed path burst, got deadline %d", until)
		}
	})
	miss := s.paths.echoes["a"]["b"]
	s.paths.now = now.Add(pathEchoSpacing)
	miss.at = s.paths.now
	s.paths.echoes["a"]["b"] = miss
	_, installed = s.pathProbeRetries("a")
	if until := installed[key]; until != now.Add(pathInstalledRetryLifetime).Unix() {
		t.Fatalf("another missed echo should keep the original deadline, got %d", until)
	}
	s.paths.approved[pair] = tail
	if _, retries := s.pathProbeRetries("a"); len(retries) != 0 {
		t.Fatalf("the previous selection kept retrying after fallback: %v", retries)
	}
	s.paths.approved[pair] = direct
	s.paths.now = now.Add(pathInstalledRetryLifetime)
	_, installed = s.pathProbeRetries("a")
	if until := installed[key]; until != 0 {
		t.Fatalf("a continuing echo miss extended the installed path burst to %d", until)
	}
	s.paths.now = now
	sample(direct, 3, false, false)
	echo(0)
	fast, installed = s.pathProbeRetries("a")
	if next := s.nextHandoffs()[pair]; next != nil || len(fast) != 0 || len(installed) != 0 {
		t.Fatalf("outer loss overrode healthy inner echoes: %v", next)
	}
	echo(3)
	for _, key := range s.pathKeys(v6, nil) {
		delete(s.paths.padded, key)
	}
	if next := s.nextHandoffs()[pair]; next.GetKind() != fleet.PathTailscale {
		t.Fatalf("small IPv6 evidence starved the proven tailnet fallback: %v", next)
	}
	addTestPaddedPath(&s, v6)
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
	if next := s.nextHandoffs()[pair]; next != nil {
		t.Fatalf("healthy recovery was staged automatically: %v", next)
	}
	reviewed, _, err := s.reviewPathChange(&v1.ServerMeshPathSwitch{FirstServerId: "a", SecondServerId: "b", Kind: fleet.PathIPv4})
	if err != nil || fleet.ReviewedPath(reviewed, "a", "b").GetKind() != fleet.PathIPv4 {
		t.Fatalf("review did not offer measured IPv4: %v, %v", reviewed, err)
	}
	s.config = reviewed
	s.config.Paths[0].SwitchBackoff = 1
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

func TestFallbackReportsWakeCommitOnlyWithMatchingProofs(t *testing.T) {
	m := New(nil, nil, nil, slog.New(slog.DiscardHandler))
	settled := &agentv1.MeshDesired{Generation: 3, ListenPort: fleet.Port}
	active := proto.CloneOf(settled)
	active.PathLease = &agentv1.MeshPathLease{
		Id: "trial", TrialStart: true, Settled: settled, TrialPeers: []*agentv1.MeshPathTrialPeer{{ServerId: "peer"}},
	}
	trial := &pathTrial{
		id: "trial", started: true, deadline: time.Now().Add(time.Minute),
		agents: make(map[string]*agentv1.MeshPathLease), streams: make(map[string]string),
	}
	publish := map[string]func(*agentv1.MeshReport){}
	reports := map[string]*agentv1.MeshReport{}
	for i, id := range []string{"a", "b"} {
		publish[id] = m.Connect(t.Context(), id, func(*agentv1.MeshDesired) error { return nil })
		report := &agentv1.MeshReport{Generation: settled.GetGeneration(), PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32), Running: true}
		publish[id](report)
		reports[id] = proto.CloneOf(report)
		m.mu.Lock()
		stream := m.streams[id]
		stream.last = active
		trial.agents[id], trial.streams[id] = active.GetPathLease(), stream.probeIdentity
		m.mu.Unlock()
	}
	m.mu.Lock()
	m.pathTrial = trial
	m.mu.Unlock()
	assertNoWake := func() {
		t.Helper()
		select {
		case <-m.pathWake:
			t.Fatal("fallback woke before both streams proved and restored the same trial")
		default:
		}
	}
	reports["a"].Applied, reports["a"].TrialPassedLease = fleet.PolicyDigest(settled), "trial"
	publish["a"](reports["a"])
	assertNoWake()
	report := reports["b"]
	report.Applied, report.TrialPassedLease = fleet.PolicyDigest(active), "trial"
	publish["b"](report)
	assertNoWake()
	report = proto.CloneOf(report)
	report.Applied, report.TrialPassedLease = fleet.PolicyDigest(settled), "old-trial"
	publish["b"](report)
	assertNoWake()
	report = proto.CloneOf(report)
	report.TrialPassedLease = "trial"
	publish["b"](report)
	select {
	case <-m.pathWake:
	default:
		t.Fatal("the second matching proof did not wake the controller immediately")
	}
	publish["b"](report)
	assertNoWake()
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
	for i, member := range s.config.GetMembers() {
		key := bytes.Repeat([]byte{byte(i + 1)}, 32)
		member.PublicKey = key
		s.reports[member.GetServerId()].PublicKey = key
		s.reports[member.GetServerId()].SupportsPathProbes = true
	}
	m := &Manager{reports: s.reports, streams: map[string]*stream{
		"a": {send: make(chan *agentv1.MeshDesired, 1), heardAny: true},
		"b": {send: make(chan *agentv1.MeshDesired, 1), heardAny: true},
	}}
	s.paths.now = time.Now()
	s.paths.connected = map[string]bool{"a": true, "b": true}
	s.paths.identities = map[string]string{"a": "current-a", "b": "current-b"}
	markFallbackFailed(&s, active)
	syncStreams := func() {
		for id, stream := range m.streams {
			stream.probeIdentity, stream.echoes, stream.receipts = s.paths.identities[id], s.paths.echoes[id], s.paths.receipts[id]
			stream.padded = make(map[pathProbeKey]pathSamples)
			for key, rows := range s.paths.padded {
				if key.from == id {
					stream.padded[key] = rows
				}
			}
		}
	}
	syncStreams()
	if stage := m.prepareTrial(s, s.paths.stage); stage != nil {
		t.Fatal("small probes alone armed a production trial")
	}
	addTestPaddedPath(&s, alternative)
	key := s.pathKeys(alternative, nil)[0]
	proven := s.paths.padded[key]
	pending := proto.CloneOf(proven[0].MeshPathProbeResult)
	pending.Nonce[0] ^= 1
	pending.CheckedUnix = s.paths.now.Unix()
	s.paths.padded[key] = pathSamples{{pending, s.paths.now}, proven[0], proven[1]}
	if !s.paddedPath(alternative, nil) {
		t.Fatal("a newer sender report erased the two corroborated passes while its receipt was in flight")
	}
	s.paths.now = s.paths.now.Add(pathReceiptWait + time.Second)
	if s.paddedPath(alternative, nil) {
		t.Fatal("an uncorroborated success outlived the receipt window")
	}
	s.paths.now = s.paths.now.Add(-pathReceiptWait - time.Second)
	pending.Outcome = fleet.ProbeNoAnswer
	if s.paddedPath(alternative, nil) {
		t.Fatal("a newer failed probe left the old proof eligible")
	}
	s.paths.padded[key] = proven
	syncStreams()
	failedEcho := s.paths.echoes["a"]["b"]
	s.paths.echoes["a"]["b"] = echoHistory{at: s.paths.now, selection: failedEcho.selection, passed: true}
	if stage := m.prepareTrial(s, s.paths.stage); stage != nil {
		t.Fatal("an explicit candidate armed a trial while one endpoint still passed traffic")
	}
	s.paths.echoes["a"]["b"] = failedEcho
	s.reports["b"].SupportsPaddedPathProbes = false
	if stage := m.prepareTrial(s, s.paths.stage); stage != nil {
		t.Fatal("an older agent's peer moved without support for the new trial")
	}
	s.reports["b"].SupportsPaddedPathProbes = true
	s.paths.stage = m.prepareTrial(s, s.paths.stage)
	if ready := m.distribute(s); len(ready) != 0 || m.pathTrial == nil {
		t.Fatal("the path did not enter prepare")
	}
	for _, id := range []string{"a", "b"} {
		d := m.streams[id].last
		peer := d.GetPeers()[0]
		if peer.GetEndpoint() != fleet.PathEndpoint(active, peer.GetServerId()) || peer.GetRouteMtu() != fleet.TailscaleMTU ||
			len(peer.GetAlternateOuterAddresses()) != 0 || d.GetPathLease().GetTrialStart() {
			t.Fatalf("prepare changed the endpoint or opened ingress before activation on %s: %v", id, d)
		}
		m.streams[id].reported = fleet.PolicyDigest(d)
		if id == "a" {
			if ready := m.distribute(s); len(ready) != 0 || m.pathTrial.started {
				t.Fatal("the controller activated before both prepared digests arrived")
			}
		}
	}
	if ready := m.distribute(s); len(ready) != 0 || !m.pathTrial.started {
		t.Fatal("prepared digests did not arm the trial")
	}
	for _, id := range []string{"a", "b"} {
		lease := m.streams[id].last.GetPathLease()
		if !lease.GetTrialStart() {
			t.Fatal("participant was not activated as soon as both prepared digests matched")
		}
		m.streams[id].reported = fleet.PolicyDigest(lease.GetSettled())
		m.reports[id].TrialPassedLease = lease.GetId()
		if ready := m.distribute(s); (id == "a" && len(ready) != 0) || (id == "b" && !proto.Equal(pathSelection(ready[pair]), pathSelection(alternative))) {
			t.Fatalf("wrong readiness after %s reported its trial: %v", id, ready)
		}
	}
	m.streams["b"].probeIdentity = "reconnected-b"
	if ready := m.distribute(s); len(ready) != 0 {
		t.Fatal("the disconnected agent's old acknowledgement allowed a switch")
	}
	s.paths.stage = map[pathPair]*spec.FleetMeshPath{pair: alternative}
	s.paths.identities["b"] = "reconnected-b"
	addTestPaddedPath(&s, alternative)
	syncStreams()
	s.paths.stage = m.prepareTrial(s, s.paths.stage)
	if len(s.paths.stage) == 0 {
		t.Fatal("failed fixture could not prepare again")
	}
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m.SetIngress(func(id string) []*agentv1.MeshIngress {
		if id == "a" {
			close(entered)
			<-resume
		}
		return nil
	})
	go func() {
		defer close(done)
		m.distribute(s)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(resume)
		t.Fatal("distribution did not block in ingress")
	}
	m.mu.Lock()
	m.streams["a"].echoes["b"] = echoHistory{at: time.Now(), selection: failedEcho.selection, passed: true}
	m.mu.Unlock()
	close(resume)
	<-done
	if m.pathTrial != nil || m.streams["a"].last.GetPathLease() != nil || m.streams["b"].last.GetPathLease() != nil {
		t.Fatal("stale reconciliation queued a trial after the installed path recovered")
	}
}

func TestPathHistoryCountsDistinctMissesInOneReport(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	endpoint := &agentv1.MeshPathProbeEndpoint{Kind: fleet.PathIPv4, Address: "192.0.2.2:51820"}
	st := &stream{
		grants: map[string]probeGrant{"b": {id: "grant"}},
		probes: &agentv1.MeshPathProbeConfig{ExpiresUnix: now.Add(time.Minute).Unix(), Peers: []*agentv1.MeshPathProbePeer{
			{ServerId: "b", GrantId: "grant", Endpoints: []*agentv1.MeshPathProbeEndpoint{endpoint}},
		}},
	}
	report := &agentv1.MeshReport{}
	for _, offset := range []int64{-2, 0, -4, -2} {
		report.PathResults = append(report.PathResults, &agentv1.MeshPathProbeResult{
			ServerId: "b", Endpoint: endpoint, GrantId: "grant", Outcome: fleet.ProbeNoAnswer, CheckedUnix: now.Unix() + offset,
		})
	}
	st.observePaths(report, now)
	history := st.samples[pathProbeKey{to: "b", kind: fleet.PathIPv4, endpoint: endpoint.GetAddress()}]
	if got := (snapshot{paths: pathInventory{now: now}}).countPathSamples(pathProbeKey{}, history, false, 0); got != 3 {
		t.Fatalf("one report counted %d distinct misses, want 3", got)
	}
	rows := mergePathResults(nil, report, st.probes, now)
	if len(rows) != 1 || rows[0].GetCheckedUnix() != now.Unix() {
		t.Fatalf("inventory retained more than the latest result: %v", rows)
	}
}

func TestPaddedHistoryRetainsBatchedFailureAndUsesReceiptClock(t *testing.T) {
	for _, batchFailure := range []bool{false, true} {
		name := "future clock and repeated result"
		if batchFailure {
			name = "failure before an uncorroborated pass"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			path := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale, SecondEndpoint: "100.64.0.2:51820"}
			key := pathProbeKey{"a", "b", fleet.PathTailscale, path.GetSecondEndpoint()}
			s := snapshot{paths: pathInventory{now: now.Add(-2 * time.Second), grants: map[string]map[string]probeGrant{"a": {"b": {id: "grant"}}}}}
			addTestPaddedPath(&s, path)
			history := s.paths.padded[key]
			for i := range 2 {
				history[i].GrantId = "grant"
			}
			endpoint := &agentv1.MeshPathProbeEndpoint{Kind: key.kind, Address: key.endpoint, Padded: true}
			st := &stream{
				grants: map[string]probeGrant{"b": {id: "grant"}},
				padded: map[pathProbeKey]pathSamples{{to: "b", kind: key.kind, endpoint: key.endpoint}: history},
				probes: &agentv1.MeshPathProbeConfig{ExpiresUnix: now.Add(time.Minute).Unix(), Peers: []*agentv1.MeshPathProbePeer{
					{ServerId: "b", GrantId: "grant", Endpoints: []*agentv1.MeshPathProbeEndpoint{endpoint}},
				}},
			}
			pending := proto.CloneOf(history[0].MeshPathProbeResult)
			pending.ServerId, pending.Endpoint, pending.RttMicros = "b", endpoint, 1000
			pending.Nonce[0] ^= 1
			pending.CheckedUnix = now.Add(5 * time.Second).Unix()
			report := &agentv1.MeshReport{PathResults: []*agentv1.MeshPathProbeResult{pending}}
			if batchFailure {
				failed := proto.CloneOf(pending)
				failed.Outcome, failed.CheckedUnix = fleet.ProbeNoAnswer, now.Add(-time.Second).Unix()
				failed.Nonce[0] ^= 2
				// Put the older result last to exercise sorting before insertion.
				report.PathResults = append(report.PathResults, failed)
			}
			st.observePaths(report, now)
			local := pathProbeKey{to: "b", kind: key.kind, endpoint: key.endpoint}
			s.paths.now, s.paths.padded[key] = now, st.padded[local]
			if valid := s.paddedPath(path, nil); valid == batchFailure {
				t.Fatalf("proof eligible=%t with a batched failure=%t", valid, batchFailure)
			}
			st.observePaths(report, now.Add(4*time.Second))
			s.paths.now, s.paths.padded[key] = now.Add(6*time.Second), st.padded[local]
			if s.paddedPath(path, nil) {
				t.Fatal("sender clock skew or a repeated report extended the receipt grace")
			}
		})
	}
}

func TestEchoHistorySurvivesUnrelatedRevisions(t *testing.T) {
	now := time.Now()
	p := &agentv1.MeshDesired{PublicKey: bytes.Repeat([]byte{1}, 32), Peers: []*agentv1.MeshPeer{
		{ServerId: "b", PublicKey: bytes.Repeat([]byte{2}, 32), Endpoint: "192.0.2.2:51820", RouteMtu: fleet.PathMTUIPv4},
	}}
	s := &stream{applied: p}
	s.observePaths(&agentv1.MeshReport{Running: true, Peers: []*agentv1.MeshHandshake{{
		ServerId: "b", ProbeEndpoint: p.GetPeers()[0].GetEndpoint(), ProbeMtu: fleet.PathMTUIPv4, FullProbePassed: true,
	}}}, now.Add(-time.Second))
	if !s.echoes["b"].passed {
		t.Fatal("a pinned full-size reply did not prove the settled path was answering")
	}
	for i := range 3 {
		p.Generation = uint64(i + 1)
		s.observePaths(&agentv1.MeshReport{Running: true, Generation: p.GetGeneration(), Peers: []*agentv1.MeshHandshake{{ServerId: "b"}}}, now.Add(time.Duration(i)*6*time.Second))
	}
	if h := s.echoes["b"]; h.misses != 3 || h.passed {
		t.Fatalf("unrelated revisions reset the misses or preserved a stale pass: %+v", h)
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

func TestRoamingDuringReviewedMoveDoesNotCountTowardRollback(t *testing.T) {
	now := time.Now()
	const selected, previous = "198.51.100.2:51820", "100.64.0.2:51820"
	move := &spec.FleetMeshPath{
		Kind: fleet.PathIPv4, FirstServer: "a", SecondServer: "b", FirstEndpoint: "198.51.100.1:51820", SecondEndpoint: selected,
		SwitchReason: fleet.PathRecovered, SwitchedUnix: now.Unix(),
	}
	prior := &spec.FleetMeshPath{
		Kind: fleet.PathTailscale, FirstServer: "a", SecondServer: "b", FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: previous,
	}
	settled := &agentv1.MeshDesired{Generation: 4, Peers: []*agentv1.MeshPeer{{
		ServerId: "b", Endpoint: selected, RouteMtu: fleet.PathMTUIPv4,
	}}}
	policy := proto.CloneOf(settled)
	policy.PathLease = &agentv1.MeshPathLease{Settled: settled, ExpiresUnix: now.Add(90 * time.Second).Unix()}
	snap := snapshot{paths: pathInventory{now: now}}
	snap.pinMovedPeer(policy.Peers[0], nil, move, prior, &spec.FleetMeshMember{ServerId: "a"}, &spec.FleetMeshMember{ServerId: "b"}, nil)
	if !policy.Peers[0].GetPinEndpoint() || settled.Peers[0].GetPinEndpoint() {
		t.Fatal("the reviewed move did not limit endpoint pinning to the overlap")
	}
	s := &stream{applied: policy}
	row := &agentv1.MeshHandshake{ServerId: "b", ObservedEndpoint: previous, ProbeEndpoint: previous, ProbeGeneration: 4, ProbeMtu: fleet.PathMTUIPv4}
	report := &agentv1.MeshReport{Running: true, Generation: 4, Peers: []*agentv1.MeshHandshake{row}}
	for range pathMisses {
		snap.paths.now = snap.paths.now.Add(4 * time.Second)
		s.observePaths(report, snap.paths.now)
	}
	if snap.reviewMiss(move, s.echoes["b"]) {
		t.Fatal("off-path echoes triggered rollback")
	}
	row.ObservedEndpoint, row.ProbeEndpoint, row.ProbePassed = selected, selected, true
	for range pathMisses {
		snap.paths.now = snap.paths.now.Add(4 * time.Second)
		s.observePaths(report, snap.paths.now)
	}
	if !snap.reviewMiss(move, s.echoes["b"]) {
		t.Fatal("full-size misses on the selected endpoint did not trigger rollback")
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

func TestReviewedRelayAdmissionEndsAtDeadline(t *testing.T) {
	const original, candidate = "192.0.2.1:51821", "192.0.2.2:51821"
	now := time.Now().Truncate(time.Second)
	relay := &spec.FleetMeshMember{
		ServerId: "relay", Endpoint: "192.0.2.1:51820", OuterAddress: "192.0.2.1",
		PublicKey: bytes.Repeat([]byte{1}, 32), TransitPublicKey: bytes.Repeat([]byte{11}, 32),
	}
	live := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathRelay,
		RelayEndpoint: candidate, SwitchedUnix: now.Unix(), SwitchReason: fleet.PathRelayMoved,
		Previous:              &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathRelay, RelayEndpoint: original},
		PreviousRelayIdentity: fleet.RelayIdentity(relay),
	}
	s := snapshot{
		config: &spec.FleetMesh{
			ReviewedPaths: true, RelayServer: "relay", Paths: []*spec.FleetMeshPath{live},
			Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool,
			Candidates: []*spec.FleetMeshCandidate{{ServerId: "relay", Kind: fleet.PathRelay, Endpoint: candidate}},
		},
		reports: map[string]*agentv1.MeshReport{}, paths: pathInventory{
			connected: map[string]bool{}, approved: map[pathPair]*spec.FleetMeshPath{pairOf("a", "b"): live},
			endpoints: map[string][]*agentv1.MeshPathProbeEndpoint{"relay": {{Kind: fleet.PathRelay, Address: candidate}}},
			results:   map[pathProbeKey]*agentv1.MeshPathProbeResult{},
		},
	}
	for i, id := range []string{"a", "b", "d", "e", "relay"} {
		member := &spec.FleetMeshMember{
			ServerId: id, Slot: uint32(i + 1),
			PublicKey: bytes.Repeat([]byte{byte(i + 2)}, 32), TransitPublicKey: bytes.Repeat([]byte{byte(i + 12)}, 32),
		}
		if id == "relay" {
			member = relay
		}
		s.config.Members = append(s.config.Members, member)
		s.servers = append(s.servers, &v1.Server{Id: id})
		s.paths.connected[id] = id != "a"
		s.reports[id] = &agentv1.MeshReport{
			PublicKey: member.GetPublicKey(), TransitPublicKey: member.GetTransitPublicKey(),
			SupportsPathProbes: true, SupportsMeshTransit: true, SupportsMeshRestrictedPeers: true,
		}
	}
	for _, id := range []string{"d", "e"} {
		s.paths.results[pathProbeKey{id, "relay", fleet.PathRelay, candidate}] = &agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed}
	}
	members := s.membersInFleet()
	s.paths.confirmed = map[string]map[[32]byte]bool{
		"a": {confirmationToken(live, s.echoSelection(live, members["a"], members["b"], relay)): true},
		"b": {confirmationToken(live, s.echoSelection(live, members["b"], members["a"], relay)): true},
	}
	s.paths.now = now.Add(time.Minute)
	if p := fleet.ReviewedPath(s.automaticPaths(), "d", "e"); p != nil {
		t.Fatal("full-size confirmation opened the relay graph while group restoration was still possible")
	}
	s.paths.confirmed = nil
	s.paths.now = now.Add(relayMoveWindow - time.Second)
	if p := fleet.ReviewedPath(s.automaticPaths(), "d", "e"); p != nil {
		t.Fatal("relay admission opened before the shared move settled")
	}
	s.paths.now = now.Add(relayMoveWindow)
	if p := fleet.ReviewedPath(s.automaticPaths(), "d", "e"); p.GetRelayEndpoint() != candidate {
		t.Fatal("an absent original client held admission beyond the deadline")
	}

	restored := pathSelection(live.GetPrevious())
	restored.Previous, restored.SwitchedUnix = pathSelection(live), s.paths.now.Unix()
	s.rememberRejection(restored, live, true)
	deadline := time.Unix(restored.GetRetryAfterUnix(), 0)
	s.paths.now = deadline.Add(time.Second)
	s.paths.stable = map[pathProbeKey]probeStability{}
	for _, k := range s.pathKeys(live, relay) {
		s.paths.stable[k] = probeStability{since: deadline.Add(-2 * pathHold)}
	}
	if !s.rejectedPath(restored, live, relay) {
		t.Fatal("evidence beginning before the retry deadline bypassed the hold")
	}
	s.paths.now = deadline.Add(pathHold)
	if s.rejectedPath(restored, live, relay) {
		t.Fatal("a complete hold after the deadline did not qualify the selection")
	}
}

func TestReviewedRelayOverlapKeepsItsOriginalExpiry(t *testing.T) {
	const relayAddr = "198.51.100.1:51821"
	now := time.Now().Truncate(time.Second)
	s := snapshot{
		revision: 1,
		config: &spec.FleetMesh{
			ReviewedPaths: true, RelayServer: "relay", Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool,
			Candidates: []*spec.FleetMeshCandidate{{ServerId: "relay", Kind: fleet.PathRelay, Endpoint: relayAddr}},
		},
		reports: make(map[string]*agentv1.MeshReport),
		paths: pathInventory{
			now: now, connected: make(map[string]bool), identities: make(map[string]string),
		},
	}
	m := &Manager{streams: make(map[string]*stream), reports: s.reports}
	for i, id := range []string{"a", "b", "c", "d", "relay"} {
		member := &spec.FleetMeshMember{
			ServerId: id, Slot: uint32(i + 1),
			PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32), TransitPublicKey: bytes.Repeat([]byte{byte(i + 11)}, 32),
		}
		if id == "relay" {
			member.Endpoint, member.OuterAddress = "198.51.100.1:51820", "198.51.100.1"
		}
		s.config.Members = append(s.config.Members, member)
		s.servers = append(s.servers, &v1.Server{Id: id})
		s.paths.connected[id], s.paths.identities[id] = true, id
		s.reports[id] = &agentv1.MeshReport{
			PublicKey: member.GetPublicKey(), TransitPublicKey: member.GetTransitPublicKey(),
			SupportsPathProbes: true, SupportsPathHandoff: true, SupportsPaddedPathProbes: true,
			SupportsMeshTransit: true, SupportsMeshRestrictedPeers: true,
		}
		m.streams[id] = &stream{send: make(chan *agentv1.MeshDesired, 1), heardAny: true, probeIdentity: id}
	}
	relay := s.membersInFleet()["relay"]
	reviewed := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820",
		SwitchReason: fleet.PathRecovered, SwitchedUnix: now.Add(-time.Minute).Unix(),
		Previous:              &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathRelay, RelayEndpoint: relayAddr},
		PreviousRelayIdentity: fleet.RelayIdentity(relay),
	}
	failed := &spec.FleetMeshPath{
		FirstServer: "c", SecondServer: "d", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.3:51820", SecondEndpoint: "192.0.2.4:51820",
	}
	candidate := &spec.FleetMeshPath{FirstServer: "c", SecondServer: "d", Kind: fleet.PathRelay, RelayEndpoint: relayAddr, Previous: failed}
	s.config.Paths = []*spec.FleetMeshPath{reviewed, failed}
	s.inventoryPaths(now)
	markFallbackFailed(&s, failed)
	addTestPaddedPath(&s, candidate)
	for id, stream := range m.streams {
		stream.echoes = s.paths.echoes[id]
	}
	choices := map[pathPair]*spec.FleetMeshPath{pairOf("c", "d"): candidate}
	open := s
	open.config = proto.CloneOf(s.config)
	open.config.Paths[0].SwitchedUnix = now.Add(-2 * time.Minute).Unix()
	probe := &Manager{}
	if len(probe.prepareTrial(open, choices)) != 1 || probe.pathTrial.agents["relay"] == nil {
		t.Fatal("fixture does not have an eligible trial on the same relay after overlap")
	}
	if stage := m.prepareTrial(s, choices); len(stage) != 0 {
		t.Fatal("a trial replaced the reviewed lease before its 90-second deadline")
	}
	// Revalidate a trial selected before the overlap became visible to the queue.
	m.pathTrial, s.paths.stage = probe.pathTrial, choices
	m.distribute(s)
	d := <-m.streams["relay"].send
	lease := d.GetPathLease()
	if m.pathTrial != nil || lease.GetId() != "" || lease.GetExpiresUnix() != previousIngressUntil(reviewed).Unix() ||
		len(d.GetTransit().GetForward()) != 2 || lease.GetSettled().GetTransit() != nil {
		t.Fatalf("the relay didn't get the original local withdrawal policy and deadline: %v", d)
	}
}

func markFallbackFailed(s *snapshot, path *spec.FleetMeshPath) {
	if s.paths.echoes == nil {
		s.paths.echoes = make(map[string]map[string]echoHistory)
	}
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	a, b := path.GetFirstServer(), path.GetSecondServer()
	for _, ids := range [][2]string{{a, b}, {b, a}} {
		if s.paths.echoes[ids[0]] == nil {
			s.paths.echoes[ids[0]] = make(map[string]echoHistory)
		}
		s.paths.echoes[ids[0]][ids[1]] = echoHistory{
			at: s.paths.now, misses: pathMisses,
			selection: s.echoSelection(path, members[ids[0]], members[ids[1]], relay),
		}
	}
}

func addTestPaddedPath(s *snapshot, path *spec.FleetMeshPath) {
	if s.paths.padded == nil {
		s.paths.padded = make(map[pathProbeKey]pathSamples)
	}
	if s.paths.receipts == nil {
		s.paths.receipts = make(map[string]map[receiptKey]pathReceipt)
	}
	for _, key := range s.pathKeys(path, s.membersInFleet()[s.config.GetRelayServer()]) {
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
			rows[i] = pathSample{&agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed, CheckedUnix: at.Unix(), KeyId: hash[:16], Nonce: nonce[:], ObservedSource: "192.0.2.3", PayloadSize: size}, at}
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
		s.reports[id] = &agentv1.MeshReport{PublicKey: key, SupportsPathProbes: true, SupportsPathHandoff: true, SupportsPaddedPathProbes: true}
		if s.paths.connected == nil {
			s.paths.connected = make(map[string]bool)
		}
		s.paths.connected[id] = true
	}
	live := []*spec.FleetMeshPath{
		{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820"},
		{FirstServer: "c", SecondServer: "d", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.3:51820", SecondEndpoint: "192.0.2.4:51820"},
		{FirstServer: "e", SecondServer: "f", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.5:51820", SecondEndpoint: "192.0.2.6:51820"},
	}
	s.config.Paths = live
	for _, path := range live {
		s.paths.approved[pairOf(path.GetFirstServer(), path.GetSecondServer())] = path
		markFallbackFailed(&s, path)
	}
	candidates := map[pathPair]*spec.FleetMeshPath{
		pairOf("a", "b"): {FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: "100.64.0.2:51820"},
		pairOf("c", "d"): {FirstServer: "c", SecondServer: "d", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.3:51822", SecondEndpoint: "192.0.2.4:51820"},
		pairOf("e", "f"): {FirstServer: "e", SecondServer: "f", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.5:51820", SecondEndpoint: "100.64.0.6:51820"},
	}
	for _, path := range candidates {
		addTestPaddedPath(&s, path)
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
	for _, pair := range []pathPair{pairOf("a", "b"), pairOf("c", "d")} {
		manual, _, err := s.reviewPathChange(&v1.ServerMeshPathSwitch{
			FirstServerId: pair.first, SecondServerId: pair.second, Kind: candidates[pair].GetKind(),
		})
		if err != nil || !proto.Equal(pathSelection(fleet.ReviewedPath(manual, pair.first, pair.second)), candidates[pair]) {
			t.Fatalf("review did not offer the tested path for %v: %v, %v", pair, manual, err)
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

type fullSizeMissReporter struct {
	policy *agentv1.MeshDesired
}

func (r *fullSizeMissReporter) Apply(_ context.Context, policy *agentv1.MeshDesired) error {
	r.policy = policy
	return nil
}

func (r *fullSizeMissReporter) Report(context.Context) *agentv1.MeshReport {
	if r.policy == nil {
		return nil
	}
	peer := r.policy.GetPeers()[0]
	return &agentv1.MeshReport{
		Generation: r.policy.GetGeneration(), Running: true,
		Peers: []*agentv1.MeshHandshake{{
			ServerId: peer.GetServerId(), ProbeEndpoint: peer.GetEndpoint(),
			ProbeGeneration: r.policy.GetGeneration(), ProbeMtu: peer.GetRouteMtu(), ProbePassed: true,
		}},
	}
}

func TestStreamFullSizeMissesWakeRollbackOnThirdEcho(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := &agentv1.MeshDesired{
			Generation: 4, Peers: []*agentv1.MeshPeer{{
				ServerId: "b", Endpoint: "198.51.100.2:51820", RouteMtu: fleet.PathMTUIPv4, PinEndpoint: true,
			}},
		}
		desired := make(chan *agentv1.MeshDesired, 1)
		desired <- policy
		st := &stream{applied: policy}
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		var first time.Time
		reports := 0
		// With discovery idle, RunStream sends the policy's first report and
		// the next two at its 4 s echo ticks. Supply only the kernel verdict
		// here so the production report loop owns the cadence.
		err := agentmesh.RunStream(ctx, &fullSizeMissReporter{}, slog.New(slog.DiscardHandler), desired, func(report *agentv1.MeshReport) error {
			at := time.Now()
			if first.IsZero() {
				first = at
			}
			reports++
			if elapsed, want := at.Sub(first), time.Duration(reports-1)*4*time.Second; elapsed != want {
				t.Errorf("full-size miss report %d arrived at %s, want %s after the first", reports, elapsed, want)
			}
			wake := st.observePaths(report, at)
			if h := st.echoes["b"]; h.fullMisses != reports || h.misses != 0 {
				t.Errorf("after report %d, controller counted %d full-size and %d liveness misses, want %d full-size and zero liveness misses",
					reports, h.fullMisses, h.misses, reports)
			}
			if want := reports == 3; wake != want {
				t.Errorf("report %d woke controller=%t, want %t", reports, wake, want)
			}
			if reports == 3 {
				cancel()
			}
			return nil
		})
		if err != nil || reports != 3 {
			t.Fatalf("got %d full-size miss reports, want 3: %v", reports, err)
		}
	})
}

// Issue #1046: a reviewed move must keep its rollback target through one
// lost echo, and three full-size misses at the 4 s echo interval restore it.
func TestReviewedSwitchRollsBackAfterFullSizeMisses(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	pair := pairOf("a", "b")
	a := &spec.FleetMeshMember{ServerId: "a", PublicKey: bytes.Repeat([]byte{1}, 32)}
	b := &spec.FleetMeshMember{ServerId: "b", PublicKey: bytes.Repeat([]byte{2}, 32)}
	direct := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820"}
	tail := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale, FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: "100.64.0.2:51820",
		Previous: pathSelection(direct), SwitchReason: fleet.PathFailed, SwitchedUnix: now.Add(-time.Hour).Unix(),
	}
	base := snapshot{
		servers:  []*v1.Server{{Id: "a"}, {Id: "b"}},
		revision: 4, config: &spec.FleetMesh{ReviewedPaths: true, Members: []*spec.FleetMeshMember{a, b}, Paths: []*spec.FleetMeshPath{tail}},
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
			approved:   map[pathPair]*spec.FleetMeshPath{pair: tail},
			samples:    map[pathProbeKey]pathSamples{},
			receipts:   map[string]map[receiptKey]pathReceipt{},
		},
	}
	for _, path := range []*spec.FleetMeshPath{direct, tail} {
		for _, key := range base.pathKeys(path, nil) {
			ep := &agentv1.MeshPathProbeEndpoint{Kind: key.kind, Address: key.endpoint}
			base.config.Candidates = append(base.config.Candidates, &spec.FleetMeshCandidate{ServerId: key.to, Kind: ep.GetKind(), Endpoint: ep.GetAddress()})
			base.paths.endpoints[key.to] = append(base.paths.endpoints[key.to], ep)
			base.paths.discovered[key.to] = append(base.paths.discovered[key.to], ep)
			if base.paths.receipts[key.to] == nil {
				base.paths.receipts[key.to] = map[receiptKey]pathReceipt{}
			}
			var rows pathSamples
			for i := range 2 {
				at := now.Add(-time.Duration(i) * 30 * time.Second)
				expiry := at.Truncate(fleet.ProbeLifetime / 2).Add(fleet.ProbeLifetime)
				sum := sha256.Sum256(pathKey(base.paths.secret, expiry.Unix(), base.paths.identities[key.from], base.paths.identities[key.to]))
				digest := sha256.Sum256([]byte(key.endpoint + at.String()))
				nonce := [16]byte(digest[:16])
				ep, _ := fleet.Endpoint(fleet.PathEndpoint(path, key.from))
				row := &agentv1.MeshPathProbeResult{CheckedUnix: at.Unix(), Outcome: fleet.ProbePassed, KeyId: sum[:16], Nonce: nonce[:], ObservedSource: ep.Addr().String()}
				base.paths.receipts[key.to][receiptKey{key.from, [16]byte(sum[:16]), nonce}] = pathReceipt{at, &agentv1.MeshPathReceipt{
					Destination: key.endpoint, Source: row.ObservedSource, Tailscale: key.kind == fleet.PathTailscale,
				}}
				rows[i] = pathSample{row, at}
			}
			base.paths.samples[key], base.paths.results[key] = rows, rows[0].MeshPathProbeResult
		}
		addTestPaddedPath(&base, path)
	}
	// Each end reports pinned small echoes on the old Tailscale path through
	// the same stream code as production. true is a pass, false a miss.
	type sample struct {
		at   time.Duration
		pass bool
	}
	oldPath := func(left, right []sample) map[string]map[string]echoHistory {
		out := map[string]map[string]echoHistory{}
		for i, ends := range [][2]*spec.FleetMeshMember{{a, b}, {b, a}} {
			own, other := ends[0], ends[1]
			policy := &agentv1.MeshDesired{Generation: 4, PublicKey: own.GetPublicKey(), Peers: []*agentv1.MeshPeer{
				{ServerId: other.GetServerId(), PublicKey: other.GetPublicKey(), Endpoint: fleet.PathEndpoint(tail, other.GetServerId()), RouteMtu: fleet.TailscaleMTU},
			}}
			st := &stream{applied: policy}
			for _, row := range [][]sample{left, right}[i] {
				st.observePaths(&agentv1.MeshReport{Running: true, Generation: 4, Peers: []*agentv1.MeshHandshake{{
					ServerId: other.GetServerId(), ProbePassed: row.pass, ProbeEndpoint: policy.GetPeers()[0].GetEndpoint(), ProbeGeneration: 4,
				}}}, now.Add(row.at))
			}
			out[own.GetServerId()] = st.echoes
		}
		return out
	}
	review := func(s snapshot, echoes map[string]map[string]echoHistory) *spec.FleetMeshPath {
		t.Helper()
		s.paths.echoes = echoes
		next, _, err := s.reviewPathChange(&v1.ServerMeshPathSwitch{FirstServerId: "a", SecondServerId: "b", Kind: fleet.PathIPv4})
		if err != nil {
			t.Fatal(err)
		}
		p := fleet.ReviewedPath(next, "a", "b")
		if p.GetKind() != fleet.PathIPv4 || !proto.Equal(p.GetPrevious(), pathSelection(tail)) {
			t.Fatalf("review did not offer the measured IPv4 move: %v", p)
		}
		return p
	}
	answering := []sample{{0, true}}
	threeLost := []sample{{-12 * time.Second, true}, {-8 * time.Second, false}, {-4 * time.Second, false}, {0, false}}
	for _, c := range []struct {
		name        string
		left, right []sample
		lastGood    bool
	}{
		{"answering", answering, answering, true},
		{"one lost echo", []sample{{-1500 * time.Millisecond, true}, {0, false}}, answering, true},
		{"two lost echoes", []sample{{-7 * time.Second, true}, {-4 * time.Second, false}, {0, false}}, answering, true},
		{"three lost echoes", threeLost, answering, false},
		{"pass 16 s old", []sample{{-16 * time.Second, true}}, answering, false},
		{"no recent pass", []sample{{-20 * time.Second, true}, {-2 * time.Second, false}}, answering, false},
		{"never answered", []sample{{0, false}}, answering, false},
		{"other end lost three", answering, threeLost, false},
	} {
		p := review(base, oldPath(c.left, c.right))
		if got := p.GetLastGood() != nil; got != c.lastGood {
			t.Errorf("%s: the reviewed move kept a rollback target=%t, want %t", c.name, got, c.lastGood)
		}
		if p.GetSwitchReason() != fleet.PathRecovered {
			t.Errorf("%s: a healthy outer path recorded reason %q", c.name, p.GetSwitchReason())
		}
	}

	// An outer discovery failure on the old path uses the same echo verdict
	// for the switch reason, so an armed target is always restorable.
	failedOuter := base
	failedOuter.paths.results = maps.Clone(base.paths.results)
	for _, key := range base.pathKeys(tail, nil) {
		row := proto.CloneOf(base.paths.results[key])
		row.Outcome = fleet.ProbeNoAnswer
		failedOuter.paths.results[key] = row
	}
	if !failedOuter.pathFailed(tail, nil) {
		t.Fatal("fixture: the old path's outer tests did not fail")
	}
	lossy := []sample{{-1500 * time.Millisecond, true}, {0, false}}
	if p := review(failedOuter, oldPath(lossy, lossy)); p.GetSwitchReason() != fleet.PathRecovered || !proto.Equal(p.GetLastGood(), p.GetPrevious()) {
		t.Errorf("an answering old path with failed outer tests armed reason %q with target %v", p.GetSwitchReason(), p.GetLastGood())
	}
	dead := []sample{{-20 * time.Second, true}, {0, false}}
	if p := review(failedOuter, oldPath(dead, dead)); p.GetSwitchReason() != fleet.PathReviewedFallback || p.GetLastGood() != nil {
		t.Errorf("a silent old path with failed outer tests recorded reason %q with target %v", p.GetSwitchReason(), p.GetLastGood())
	}

	reviewed := review(base, oldPath(lossy, lossy))
	// Apply rechecks the draft's rollback target with current evidence while
	// the IPv4 candidate stays eligible.
	applyAt := func(after time.Duration, extra []sample) bool {
		s := base
		s.paths.now = now.Add(after)
		s.paths.echoes = oldPath(append(slices.Clone(lossy), extra...), append(slices.Clone(lossy), extra...))
		return s.reviewedSwitchStillEligible(reviewed, tail, s.membersInFleet(), nil, nil)
	}
	if !applyAt(2*time.Second, nil) {
		t.Fatal("apply refused a draft whose old path still answers")
	}
	if applyAt(16*time.Second, nil) {
		t.Fatal("apply accepted a rollback target whose last pass is 16 s old")
	}
	if !applyAt(16*time.Second, []sample{{15 * time.Second, true}}) {
		t.Fatal("apply refused a draft after the old path answered again")
	}
	switched := time.Unix(reviewed.GetSwitchedUnix(), 0)
	// The agent reports a pinned echo every 4 s. Small echoes pass on the new
	// path while full-size echoes at its 1440 ceiling fail.
	run := func(misses []time.Duration, passAt time.Duration, reconcile time.Duration, disconnected string) (restored bool, woke bool) {
		t.Helper()
		s := base
		s.config = proto.CloneOf(base.config)
		s.config.Paths = []*spec.FleetMeshPath{proto.CloneOf(reviewed)}
		s.paths.echoes = map[string]map[string]echoHistory{}
		s.paths.connected = map[string]bool{"a": disconnected != "a", "b": disconnected != "b"}
		// Both ends see the same samples; a disconnected end has no history.
		for _, ends := range [][2]*spec.FleetMeshMember{{a, b}, {b, a}} {
			own, other := ends[0], ends[1]
			if own.GetServerId() == disconnected {
				continue
			}
			policy := &agentv1.MeshDesired{Generation: 5, PublicKey: own.GetPublicKey(), Peers: []*agentv1.MeshPeer{
				{ServerId: other.GetServerId(), PublicKey: other.GetPublicKey(), Endpoint: fleet.PathEndpoint(reviewed, other.GetServerId()), RouteMtu: fleet.PathMTUIPv4},
			}}
			st := &stream{applied: policy}
			report := func(at time.Duration, full bool) bool {
				return st.observePaths(&agentv1.MeshReport{Running: true, Generation: 5, Peers: []*agentv1.MeshHandshake{{
					ServerId: other.GetServerId(), ProbePassed: true, ProbeEndpoint: policy.GetPeers()[0].GetEndpoint(), ProbeGeneration: 5,
					ProbeMtu: fleet.PathMTUIPv4, FullProbePassed: full,
				}}}, switched.Add(at))
			}
			for i, at := range misses {
				if passAt != 0 && i == 1 {
					report(passAt, true)
				}
				woke = report(at, false) || woke
			}
			s.paths.echoes[own.GetServerId()] = st.echoes
		}
		s.paths.now = switched.Add(reconcile)
		p := fleet.ReviewedPath(s.restoreReviewedPaths(), "a", "b")
		if p != nil && (p.GetSwitchReason() != fleet.PathRestored || !proto.Equal(pathSelection(p), pathSelection(tail))) {
			t.Fatalf("the restore chose the wrong path: %v", p)
		}
		return p != nil, woke
	}
	seconds := func(v ...float64) []time.Duration {
		out := make([]time.Duration, len(v))
		for i, x := range v {
			out[i] = time.Duration(x * float64(time.Second))
		}
		return out
	}
	if restored, _ := run(seconds(2, 10), 6*time.Second, 10*time.Second, ""); restored {
		t.Fatal("full-size misses separated by a pass rolled the pair back")
	}
	if restored, _ := run(seconds(2, 6), 0, 6*time.Second, ""); restored {
		t.Fatal("two full-size misses rolled the pair back")
	}
	for _, c := range []struct {
		name         string
		misses       []time.Duration
		reconcile    time.Duration
		disconnected string
		restored     bool
	}{
		// The third miss at the 4 s echo interval lands 8 s after the first.
		{"early", seconds(2, 6, 10), 10 * time.Second, "", true},
		// Inside the overlap the old ingress is still installed on both ends.
		{"early, one end disconnected", seconds(2, 6, 10), 10 * time.Second, "b", true},
		// The overlap ends at 90 s. Streaks that began inside it still count.
		{"third miss before expiry, reconcile after the debounce", seconds(81.9, 85.9, 89.9), 90200 * time.Millisecond, "", true},
		{"third miss after expiry", seconds(83, 87, 91), 91 * time.Second, "", true},
		// The first echo finished at 89.95 s and its report arrived at 90.05 s.
		{"first miss crossed expiry in transit", seconds(90.05, 94.05, 98.05), 98050 * time.Millisecond, "", true},
		// A report that waited for the agent's next send, 4.5 s after expiry.
		{"first miss's report waited for the next send", seconds(94.5, 98.5, 102.5), 102500 * time.Millisecond, "", true},
		{"streak began after expiry", seconds(95.5, 99.5, 103.5), 103500 * time.Millisecond, "", false},
		{"reconcile past the grace", seconds(83, 87, 91), 90*time.Second + pathRestoreGrace + time.Second, "", false},
		// After the overlap, one end alone can't install the old endpoint.
		{"late, one end disconnected", seconds(83, 87, 91), 91 * time.Second, "b", false},
	} {
		restored, woke := run(c.misses, 0, c.reconcile, c.disconnected)
		if restored != c.restored {
			t.Errorf("%s: restored=%t, want %t", c.name, restored, c.restored)
		}
		if !woke {
			t.Errorf("%s: the third full-size miss did not wake the controller", c.name)
		}
		if c.restored && c.reconcile-c.misses[0] >= 20*time.Second {
			t.Errorf("%s: restored %s after the first miss, past the 20 s bound", c.name, c.reconcile-c.misses[0])
		}
	}
}

// A relay address move for A–C during a direct move's rollback window leaves
// A on the new address. Restoring A–B to the old relay address would give A
// two relay endpoints, so the restore is skipped and reconciliation goes on.
func TestRestoreSkipsAPairTheRelayGraphCannotHold(t *testing.T) {
	const oldAddr, newAddr = "198.51.100.1:51821", "198.51.100.2:51821"
	now := time.Now().Truncate(time.Second)
	s := snapshot{config: &spec.FleetMesh{ReviewedPaths: true, RelayServer: "relay"}, paths: pathInventory{
		now: now, connected: map[string]bool{"a": true, "b": true, "c": true, "relay": true},
		echoes: map[string]map[string]echoHistory{},
	}}
	for i, id := range []string{"a", "b", "c", "relay"} {
		member := &spec.FleetMeshMember{
			ServerId: id, Slot: uint32(i + 1), PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32),
			TransitPublicKey: bytes.Repeat([]byte{byte(i + 11)}, 32),
		}
		if id == "relay" {
			member.OuterAddress = "198.51.100.1"
		}
		s.config.Members = append(s.config.Members, member)
		s.servers = append(s.servers, &v1.Server{Id: id})
	}
	members := s.membersInFleet()
	relay := members["relay"]
	old := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathRelay, RelayEndpoint: oldAddr}
	direct := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820",
		Previous: old, PreviousRelayIdentity: fleet.RelayIdentity(relay), LastGood: old,
		SwitchReason: fleet.PathRecovered, SwitchedUnix: now.Add(-20 * time.Second).Unix(),
	}
	moved := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "c", Kind: fleet.PathRelay, RelayEndpoint: newAddr}
	s.config.Paths = []*spec.FleetMeshPath{direct, moved}
	for _, ends := range [][2]string{{"a", "b"}, {"b", "a"}} {
		s.paths.echoes[ends[0]] = map[string]echoHistory{ends[1]: {
			selection: s.echoSelection(direct, members[ends[0]], members[ends[1]], relay),
			at:        now, passed: true, passedAt: now,
			fullMisses: pathMisses, fullAt: now, fullSince: now.Add(-8 * time.Second),
		}}
	}
	if next := s.restoreReviewedPaths(); next != nil {
		t.Fatalf("restored a pair onto a relay address its client no longer uses: %v", next.GetPaths())
	}
	moved.RelayEndpoint = oldAddr
	next := s.restoreReviewedPaths()
	if p := fleet.ReviewedPath(next, "a", "b"); p.GetSwitchReason() != fleet.PathRestored || !proto.Equal(pathSelection(p), old) {
		t.Fatalf("a compatible restore was skipped: %v", p)
	}
}
