// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"maps"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// recoveryFixture is a working Tailscale pair whose public IPv4 path has
// held a corroborated padded proof for 11 minutes.
func recoveryFixture(t *testing.T) (snapshot, *spec.FleetMeshPath, *spec.FleetMeshPath) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	s := snapshot{
		revision: 3,
		config:   &spec.FleetMesh{Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool, ReviewedPaths: true},
		reports:  map[string]*agentv1.MeshReport{},
		paths: pathInventory{
			now: now, approved: map[pathPair]*spec.FleetMeshPath{}, connected: map[string]bool{}, identities: map[string]string{},
			endpoints: map[string][]*agentv1.MeshPathProbeEndpoint{}, results: map[pathProbeKey]*agentv1.MeshPathProbeResult{},
			stable: map[pathProbeKey]probeStability{}, failedPathTrials: map[trialFailureKey]time.Time{},
		},
	}
	for i, id := range []string{"a", "b", "c"} {
		key := bytes.Repeat([]byte{byte(i + 1)}, 32)
		s.config.Members = append(s.config.Members, &spec.FleetMeshMember{ServerId: id, PublicKey: key, Slot: uint32(i + 1)})
		s.servers = append(s.servers, &v1.Server{Id: id})
		s.reports[id] = &agentv1.MeshReport{
			PublicKey: key, SupportsPathProbes: true, SupportsPathHandoff: true, SupportsPaddedPathProbes: true, SupportsShadowRecovery: true,
		}
		s.paths.connected[id] = true
		s.paths.identities[id] = "stream-" + id
	}
	live := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathTailscale,
		FirstEndpoint: "100.64.0.1:51820", SecondEndpoint: "100.64.0.2:51820", SwitchedUnix: now.Add(-time.Hour).Unix(),
	}
	candidate := &spec.FleetMeshPath{
		FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820", SecondEndpoint: "192.0.2.2:51820",
	}
	s.config.Paths = []*spec.FleetMeshPath{live}
	s.paths.approved[pairOf("a", "b")] = live
	members := s.membersInFleet()
	s.paths.echoes = map[string]map[string]echoHistory{}
	for _, ids := range [][2]string{{"a", "b"}, {"b", "a"}} {
		s.paths.echoes[ids[0]] = map[string]echoHistory{ids[1]: {
			at: now, passedAt: now, passed: true, selection: s.echoSelection(live, members[ids[0]], members[ids[1]], nil),
		}}
	}
	addTestPaddedPath(&s, candidate)
	for _, ids := range [][2]string{{"a", "b"}, {"b", "a"}} {
		from, to := ids[0], ids[1]
		endpoint := fleet.PathEndpoint(candidate, to)
		s.config.Candidates = append(s.config.Candidates, &spec.FleetMeshCandidate{ServerId: to, Kind: fleet.PathIPv4, Endpoint: endpoint})
		s.paths.endpoints[to] = append(s.paths.endpoints[to], &agentv1.MeshPathProbeEndpoint{Kind: fleet.PathIPv4, Address: endpoint})
		source, _ := fleet.Endpoint(fleet.PathEndpoint(candidate, from))
		key := pathProbeKey{from, to, fleet.PathIPv4, endpoint}
		s.paths.results[key] = &agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed, ObservedSource: source.Addr().String()}
		s.paths.stable[key] = probeStability{since: now.Add(-11 * time.Minute), latest: now}
	}
	return s, live, candidate
}

func TestRecoveryGate(t *testing.T) {
	s, live, candidate := recoveryFixture(t)
	members := s.membersInFleet()
	if problem := s.recoveryProblem(live, candidate, members, nil); problem != "" {
		t.Fatalf("an eligible pair has a problem: %s", problem)
	}
	if got := s.recoveryReason(live, candidate, members, nil).GetCode(); got != recoveryScheduled {
		t.Fatalf("status says %q for an eligible pair", got)
	}
	for _, c := range []struct {
		name, want string
		change     func(*snapshot)
	}{
		{"old agent", recoveryAgentUpdate, func(s *snapshot) { s.reports["b"].SupportsShadowRecovery = false }},
		{"old controller report", recoveryAgentUpdate, func(s *snapshot) { s.reports["a"].SupportsPathHandoff = false }},
		{"proof under 10 minutes", recoveryHolding, func(s *snapshot) {
			for key, st := range s.paths.stable {
				st.since = s.paths.now.Add(-9 * time.Minute)
				s.paths.stable[key] = st
			}
		}},
		{"padded proof missing", recoveryHolding, func(s *snapshot) { clear(s.paths.padded) }},
		{"failed current path", recoveryNotWorking, func(s *snapshot) { markFallbackFailed(s, live) }},
		{"any-source host", recoveryExclusive, func(s *snapshot) {
			s.config.Paths = append(s.config.Paths, &spec.FleetMeshPath{FirstServer: "a", SecondServer: "c", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820"})
		}},
		{"pending rejection", recoveryRejected, func(s *snapshot) {
			s.paths.failedPathTrials[trialFailure(candidate)] = s.paths.now.Add(time.Minute)
		}},
		{"previous ingress pending", recoveryOverlap, func(s *snapshot) {
			moved := proto.CloneOf(live)
			moved.Previous, moved.SwitchedUnix, moved.SwitchReason = pathSelection(candidate), s.paths.now.Unix(), fleet.PathFailed
			s.config.Paths = []*spec.FleetMeshPath{moved}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, candidate := recoveryFixture(t)
			c.change(&s)
			live := fleet.ReviewedPath(s.config, "a", "b")
			if got := s.recoveryProblem(live, candidate, s.membersInFleet(), nil); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	asymmetric := proto.CloneOf(candidate)
	asymmetric.SecondEndpoint = ""
	if got := s.recoveryProblem(live, asymmetric, members, nil); got != recoveryEndpoints {
		t.Fatalf("one fixed endpoint gave %q", got)
	}
}

func TestRecoveryLeaseCommitsOnlyInItsWindow(t *testing.T) {
	s, live, candidate := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	stage := m.prepareRecovery(s, nil)
	trial := m.pathTrial
	if len(stage) != 1 || trial == nil || !trial.shadow {
		t.Fatalf("an eligible working pair didn't open a shadow lease: %v", stage)
	}
	staged := stage[pairOf("a", "b")]
	if !proto.Equal(pathSelection(staged), candidate) || staged.GetSwitchReason() != fleet.PathReturned ||
		!proto.Equal(staged.GetPrevious(), pathSelection(live)) || !proto.Equal(staged.GetLastGood(), pathSelection(live)) {
		t.Fatalf("the staged return is wrong: %v", staged)
	}
	for id, want := range map[string]*agentv1.MeshShadowLeg{
		"a": {ServerId: "b", Remote: "192.0.2.2:51820", Local: "192.0.2.1:51820", Address: "192.0.2.1", PeerAddress: "192.0.2.2", Mtu: 1440, Initiate: true},
		"b": {ServerId: "a", Remote: "192.0.2.1:51820", Local: "192.0.2.2:51820", Address: "192.0.2.2", PeerAddress: "192.0.2.1", Mtu: 1440},
	} {
		lease := trial.agents[id]
		if !lease.GetShadow() || len(lease.GetShadowLegs()) != 1 || !proto.Equal(lease.GetShadowLegs()[0], want) ||
			len(lease.GetTrialPeers()) != 1 || lease.GetTrialPeers()[0].GetMtu() != fleet.TailscaleMTU {
			t.Fatalf("%s's lease is wrong: %v", id, lease)
		}
	}
	if again := m.prepareRecovery(s, nil); again != nil {
		t.Fatal("a second lease opened while one was active")
	}

	installed := map[string]bool{"a": true, "b": true}
	if ready := m.shadowReady(trial, s, map[string]bool{"a": true}, nil); ready != nil || trial.started {
		t.Fatal("the proof started before every agent prepared")
	}
	trial.keys["a"], trial.keys["b"] = bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{8}, 32)
	if ready := m.shadowReady(trial, s, installed, nil); ready != nil || !trial.started {
		t.Fatal("the proof didn't start once every agent prepared")
	}
	if lease := trial.shadowLeaseFor("a"); !lease.GetTrialStart() || !bytes.Equal(lease.GetShadowLegs()[0].GetPublicKey(), trial.keys["b"]) {
		t.Fatalf("a's start doesn't carry b's shadow key: %v", lease)
	}
	if ready := m.shadowReady(trial, s, map[string]bool{"a": true}, map[string]bool{"a": true}); ready != nil || !trial.passed.IsZero() {
		t.Fatal("one pass counted as both")
	}
	passes := map[string]bool{"a": true, "b": true}
	if ready := m.shadowReady(trial, s, installed, passes); ready != nil || trial.passed.IsZero() {
		t.Fatal("the commit came before the steering elements expired")
	}
	later := s
	later.paths.now = s.paths.now.Add(6 * time.Second)
	ready := m.shadowReady(trial, later, installed, passes)
	if returned := ready[pairOf("a", "b")]; returned == nil || returned.GetSwitchedUnix() != later.paths.now.Unix() {
		t.Fatalf("no commit inside the window: %v", ready)
	}
	if !m.verifiedRecovery(ready[pairOf("a", "b")], later) {
		t.Fatal("the revision gate refused the proved return")
	}
	replaced := later
	replaced.paths.identities = map[string]string{"a": "stream-a", "b": "stream-b2", "c": "stream-c"}
	if m.verifiedRecovery(ready[pairOf("a", "b")], replaced) || replaced.recoveryStillValid(trial, replaced.membersInFleet(), nil) {
		t.Fatal("a replaced stream kept its pass")
	}
	failed := later
	markFallbackFailed(&failed, live)
	if failed.recoveryStillValid(trial, failed.membersInFleet(), nil) {
		t.Fatal("a failed current path kept the return; fallback takes the pair")
	}
	stale := s
	stale.paths.now = s.paths.now.Add(17 * time.Second)
	if m.shadowReady(trial, stale, installed, passes) != nil || m.verifiedRecovery(ready[pairOf("a", "b")], stale) {
		t.Fatal("a stale pass still committed")
	}
	m.prepareTrial(stale, nil)
	if m.pathTrial != nil || len(m.failedPathTrials) != 0 {
		t.Fatal("a missed commit window kept the lease or recorded a rejection")
	}
}

func TestRecoveryFailureRecordsRejectionAcrossRestart(t *testing.T) {
	s, live, candidate := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	if m.prepareRecovery(s, nil) == nil {
		t.Fatal("no lease")
	}
	m.pathTrial.started = true
	s.reports["b"] = proto.CloneOf(s.reports["b"])
	s.reports["b"].TrialFailedLease = m.pathTrial.id
	if m.prepareTrial(s, nil) != nil {
		t.Fatal("a failed proof stayed staged")
	}
	rejection := m.rejectedPaths(s)
	raw, err := proto.Marshal(rejection)
	if err != nil {
		t.Fatal(err)
	}
	restored := &spec.FleetMesh{}
	if err := proto.Unmarshal(raw, restored); err != nil {
		t.Fatal(err)
	}
	got := fleet.ReviewedPath(restored, "a", "b")
	if !proto.Equal(pathSelection(got), pathSelection(live)) || got.GetTrialRetrySeconds() != 600 || !s.rejectedPath(got, candidate, nil) {
		t.Fatalf("the rejection didn't survive a restart: %v", got)
	}
	s.config = restored
	s.paths.approved[pairOf("a", "b")] = got
	m.pathTrial, m.failedPathTrials = nil, nil
	if problem := s.recoveryProblem(got, candidate, s.membersInFleet(), nil); problem != recoveryRejected {
		t.Fatalf("a rejected candidate is %q", problem)
	}
	if m.prepareRecovery(s, nil) != nil {
		t.Fatal("a rejected candidate opened a new lease before its deadline")
	}
}

func TestUnconfirmedReturnRestoresAfter30Seconds(t *testing.T) {
	s, live, candidate := recoveryFixture(t)
	returned := s.returned(live, candidate, nil, fleet.PathReturned)
	returned.SwitchedUnix = s.paths.now.Add(-31 * time.Second).Unix()
	s.config.Paths = []*spec.FleetMeshPath{returned}
	s.paths.approved[pairOf("a", "b")] = returned
	if pathOverlap(returned) != pathPreviousTime {
		t.Fatal("an automatic return keeps previous ingress longer than 45 s")
	}
	restored := s.restoreReviewedPaths()
	got := fleet.ReviewedPath(restored, "a", "b")
	if got == nil || !proto.Equal(pathSelection(got), pathSelection(live)) || got.GetSwitchReason() != fleet.PathRestored ||
		rejectionFor(got, candidate) == nil {
		t.Fatalf("an unconfirmed return wasn't restored with a rejection: %v", got)
	}
	early := s
	early.paths.now = time.Unix(returned.GetSwitchedUnix(), 0).Add(20 * time.Second)
	if early.restoreReviewedPaths() != nil {
		t.Fatal("restored before 30 s without a miss")
	}
}

func TestRelayRecoveryLeaseProvesEveryLeg(t *testing.T) {
	s, _, _ := recoveryFixture(t)
	s.config.RelayServer = "c"
	s.config.Members[2].TransitPublicKey = bytes.Repeat([]byte{9}, 32)
	live := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathRelay, RelayEndpoint: "198.51.100.1:51821"}
	s.config.Paths = []*spec.FleetMeshPath{live}
	candidate := pathSelection(live)
	candidate.RelayEndpoint = "198.51.100.2:51821"
	for id, source := range map[string]string{"a": "203.0.113.10", "b": "203.0.113.20"} {
		s.paths.results[pathProbeKey{id, "c", fleet.PathRelay, candidate.GetRelayEndpoint()}] = &agentv1.MeshPathProbeResult{
			Outcome: fleet.ProbePassed, ObservedSource: source,
		}
	}
	members := s.membersInFleet()
	stage, rows, legs := s.relayRecoveryLease(live, candidate, members, members["c"])
	moved := stage[pairOf("a", "b")]
	if moved.GetSwitchReason() != fleet.PathRelayReturned || moved.GetRelayEndpoint() != candidate.GetRelayEndpoint() ||
		!proto.Equal(moved.GetPrevious(), pathSelection(live)) || len(moved.GetPreviousRelayIdentity()) == 0 {
		t.Fatalf("the staged relay move is wrong: %v", moved)
	}
	if len(rows["a"]) != 1 || rows["a"][0].GetRelayEndpoint() != candidate.GetRelayEndpoint() || len(rows["c"]) != 0 {
		t.Fatalf("the clients don't prepare the new relay address: %v", rows)
	}
	if got := legs["a"]; len(got) != 1 || got[0].GetServerId() != "c" || got[0].GetRemote() != "198.51.100.2:51821" ||
		got[0].GetLocal() != "0.0.0.0:51821" || !got[0].GetInitiate() || got[0].GetMtu() != fleet.TransitMTU {
		t.Fatalf("a's relay leg is wrong: %v", got)
	}
	relay := legs["c"]
	if len(relay) != 2 || relay[0].GetRemote() != "203.0.113.10:0" || relay[1].GetRemote() != "203.0.113.20:0" ||
		relay[0].GetLocal() != "198.51.100.2:51821" || relay[0].GetInitiate() || relay[0].GetAddress() != "192.0.2.1" {
		t.Fatalf("the relay's legs are wrong: %v", relay)
	}
	for _, ids := range [][2]string{{"a", "b"}, {"b", "a"}} {
		s.paths.echoes[ids[0]] = map[string]echoHistory{ids[1]: {
			at: s.paths.now, passedAt: s.paths.now, passed: true, selection: s.echoSelection(live, members[ids[0]], members[ids[1]], members["c"]),
		}}
	}
	same := pathSelection(live)
	same.RelayEndpoint = "198.51.100.1:51822"
	if got := s.recoveryProblem(live, same, members, members["c"]); got != recoveryExclusive {
		t.Fatalf("two relay addresses on one local address gave %q", got)
	}
}

// M1: a proof that failed without a verdict (a lost handshake, a local
// error) holds its candidate without a rejection; a second one in a row
// records the rejection.
func TestInconclusiveRecoveryHoldsBeforeItRejects(t *testing.T) {
	s, _, candidate := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	fail := func() {
		t.Helper()
		if m.prepareRecovery(s, nil) == nil {
			t.Fatal("no lease")
		}
		m.pathTrial.started = true
		s.reports["b"] = proto.CloneOf(s.reports["b"])
		s.reports["b"].TrialFailedLease, s.reports["b"].ShadowInconclusive = m.pathTrial.id, true
		m.prepareTrial(s, nil)
	}
	fail()
	key := trialFailure(candidate)
	if m.rejectedPaths(s) != nil || m.pathTrial != nil || m.inconclusiveTrials[key] != 1 || !s.paths.now.Before(m.failedPathTrials[key]) {
		t.Fatalf("a handshake miss recorded a rejection or no hold: %v %v", m.pathTrial, m.inconclusiveTrials)
	}
	m.failedPathTrials, m.nextPathTrial = nil, time.Time{}
	fail()
	if rejected := m.rejectedPaths(s); rejected == nil || fleet.ReviewedPath(rejected, "a", "b").GetTrialRetrySeconds() != 600 {
		t.Fatalf("a second inconclusive failure in a row didn't reject: %v", rejected)
	}
}

// M3: a pair that needs fallback cancels a recovery lease at once, with no
// rejection and no dwell, so fallback's bound holds.
func TestFallbackPreemptsRecovery(t *testing.T) {
	s, _, _ := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	if m.prepareRecovery(s, nil) == nil {
		t.Fatal("no lease")
	}
	m.pathTrial.started = true
	failing := map[pathPair]*spec.FleetMeshPath{pairOf("a", "c"): {FirstServer: "a", SecondServer: "c", Kind: fleet.PathIPv4}}
	m.prepareTrial(s, failing)
	if m.pathTrial != nil && m.pathTrial.shadow || len(m.failedPathTrials) != 0 || s.paths.now.Before(m.nextPathTrial) || m.rejectedPaths(s) != nil {
		t.Fatalf("fallback waited on a recovery lease: %+v", m.pathTrial)
	}
}

// H2: a relayed client outside the moving group that sends from a moving
// client's address, as behind one NAT, makes the relay move ineligible.
func TestRelayRecoveryRefusesSharedClientSource(t *testing.T) {
	s, _, _ := recoveryFixture(t)
	s.config.RelayServer = "c"
	s.config.Members[2].TransitPublicKey = bytes.Repeat([]byte{9}, 32)
	live := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: fleet.PathRelay, RelayEndpoint: "198.51.100.1:51821"}
	s.config.Paths = []*spec.FleetMeshPath{live}
	candidate := pathSelection(live)
	candidate.RelayEndpoint = "198.51.100.2:51821"
	members := s.membersInFleet()
	for _, ids := range [][2]string{{"a", "b"}, {"b", "a"}} {
		s.paths.echoes[ids[0]] = map[string]echoHistory{ids[1]: {
			at: s.paths.now, passedAt: s.paths.now, passed: true, selection: s.echoSelection(live, members[ids[0]], members[ids[1]], members["c"]),
		}}
	}
	for id, source := range map[string]string{"a": "203.0.113.10", "b": "203.0.113.20"} {
		s.paths.results[pathProbeKey{id, "c", fleet.PathRelay, candidate.GetRelayEndpoint()}] = &agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed, ObservedSource: source}
	}
	if got := s.recoveryProblem(live, candidate, members, members["c"]); got == recoveryExclusive {
		t.Fatal("distinct client sources were refused")
	}
	s.paths.results[pathProbeKey{"x", "c", fleet.PathRelay, candidate.GetRelayEndpoint()}] = &agentv1.MeshPathProbeResult{Outcome: fleet.ProbePassed, ObservedSource: "203.0.113.10"}
	if got := s.recoveryProblem(live, candidate, members, members["c"]); got != recoveryExclusive {
		t.Fatalf("a client outside the group behind a moving client's address gave %q", got)
	}
}

// M3: a lease dropped because its working path failed sets no dwell, so
// fallback starts at once.
func TestFailedWorkingPathDropsRecoveryWithoutDwell(t *testing.T) {
	s, live, _ := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	if m.prepareRecovery(s, nil) == nil {
		t.Fatal("no lease")
	}
	m.pathTrial.started = true
	markFallbackFailed(&s, live)
	m.prepareTrial(s, nil)
	if m.pathTrial != nil || s.paths.now.Before(m.nextPathTrial) || len(m.failedPathTrials) != 0 {
		t.Fatalf("the failed path's fallback waits: trial %v, next %v", m.pathTrial, m.nextPathTrial)
	}
}

// R4: while fallback names a pair, no recovery lease opens, even if the
// fallback trial itself can't start yet.
func TestRecoveryWaitsWhileFallbackNamesAPair(t *testing.T) {
	s, _, _ := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	failing := map[pathPair]*spec.FleetMeshPath{pairOf("a", "c"): {FirstServer: "a", SecondServer: "c", Kind: fleet.PathIPv4}}
	for range 3 {
		m.prepareTrial(s, failing)
		if m.prepareRecovery(s, failing) != nil || m.pathTrial != nil {
			t.Fatal("a recovery lease opened while fallback named a pair")
		}
	}
}

// R5: a refusal before the start counts like a failure without a verdict,
// so a persistent one ends in a rejection.
func TestRepeatedRefusalEndsInRejection(t *testing.T) {
	s, _, candidate := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	refuse := func() {
		t.Helper()
		if m.prepareRecovery(s, nil) == nil {
			t.Fatal("no lease")
		}
		s.reports["a"] = proto.CloneOf(s.reports["a"])
		s.reports["a"].TrialFailedLease, s.reports["a"].ShadowInconclusive = m.pathTrial.id, true
		m.prepareTrial(s, nil)
	}
	refuse()
	if m.rejectedPaths(s) != nil || m.inconclusiveTrials[trialFailure(candidate)] != 1 {
		t.Fatal("a first refusal rejected or wasn't counted")
	}
	m.failedPathTrials, m.nextPathTrial = nil, time.Time{}
	refuse()
	if m.rejectedPaths(s) == nil {
		t.Fatal("a second refusal in a row didn't reject")
	}
}

// RT-04: a healthy automatic return reports pinned full-size passes while
// its 45 s previous-ingress overlap lease is installed. They count toward
// its 30 s deadline, so it isn't restored; without them it is.
func TestHealthyReturnConfirmsDuringOverlap(t *testing.T) {
	s, live, candidate := recoveryFixture(t)
	returned := s.returned(live, candidate, nil, fleet.PathReturned)
	switched := s.paths.now.Add(-31 * time.Second)
	returned.SwitchedUnix = switched.Unix()
	s.config.Paths = []*spec.FleetMeshPath{returned}
	s.paths.approved[pairOf("a", "b")] = returned
	members := s.membersInFleet()
	observe := func(own, other string, full bool) map[string]echoHistory {
		t.Helper()
		peerEndpoint := fleet.PathEndpoint(returned, other)
		policy := &agentv1.MeshDesired{Generation: 9, PublicKey: members[own].GetPublicKey(), Peers: []*agentv1.MeshPeer{{
			ServerId: other, PublicKey: members[other].GetPublicKey(), Endpoint: peerEndpoint, RouteMtu: fleet.PathMTUIPv4,
		}}}
		overlap := proto.CloneOf(policy)
		overlap.PathLease = &agentv1.MeshPathLease{
			ExpiresUnix: switched.Add(45 * time.Second).Unix(), Settled: policy,
			RestorePeers: []*agentv1.MeshPathTrialPeer{{ServerId: other, Endpoint: fleet.PathEndpoint(live, other)}},
		}
		st := &stream{applied: overlap}
		for i := range 7 {
			st.observePaths(&agentv1.MeshReport{Running: true, Generation: 9, Peers: []*agentv1.MeshHandshake{{
				ServerId: other, ProbePassed: true, FullProbePassed: full, ProbeEndpoint: peerEndpoint, ProbeGeneration: 9, ProbeMtu: fleet.PathMTUIPv4,
			}}}, switched.Add(time.Duration(4*i+2)*time.Second))
		}
		return st.echoes
	}
	healthy := s
	healthy.paths.echoes = map[string]map[string]echoHistory{"a": observe("a", "b", true), "b": observe("b", "a", true)}
	if healthy.paths.echoes["a"]["b"].fullPassed.IsZero() || healthy.paths.echoes["b"]["a"].fullPassed.IsZero() {
		t.Fatal("full-size passes under the overlap lease weren't recorded")
	}
	if healthy.recoveryUnconfirmed(returned, members["a"], members["b"], nil) || healthy.restoreReviewedPaths() != nil {
		t.Fatal("a healthy automatic return was restored at 30 s")
	}
	oneSided := s
	oneSided.paths.echoes = map[string]map[string]echoHistory{"a": observe("a", "b", true), "b": observe("b", "a", false)}
	if !oneSided.recoveryUnconfirmed(returned, members["a"], members["b"], nil) || oneSided.restoreReviewedPaths() == nil {
		t.Fatal("a return one end never confirmed was kept past 30 s")
	}
}

// An automatic return whose full-size echoes fail rolls back through the
// reviewed restore: inside the overlap on the third miss, and after it
// within #1047's grace when the streak began before expiry and both ends
// report. Either way the decision lands within 20 s of the first miss.
func TestFailingReturnRestoresWithinTheRollbackBound(t *testing.T) {
	for _, c := range []struct {
		name        string
		firstMiss   time.Duration // after the switch
		wantRestore bool
	}{
		{"inside the overlap", 2 * time.Second, true},
		{"streak that began before expiry", 40 * time.Second, true},
		{"streak that began after expiry", 52 * time.Second, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, live, candidate := recoveryFixture(t)
			returned := s.returned(live, candidate, nil, fleet.PathReturned)
			switched := s.paths.now.Truncate(time.Second)
			returned.SwitchedUnix = switched.Unix()
			s.config.Paths = []*spec.FleetMeshPath{returned}
			s.paths.approved[pairOf("a", "b")] = returned
			members := s.membersInFleet()
			var decided time.Time
			observe := func(own, other string, misses []time.Time) map[string]echoHistory {
				peerEndpoint := fleet.PathEndpoint(returned, other)
				policy := &agentv1.MeshDesired{Generation: 9, PublicKey: members[own].GetPublicKey(), Peers: []*agentv1.MeshPeer{{
					ServerId: other, PublicKey: members[other].GetPublicKey(), Endpoint: peerEndpoint, RouteMtu: fleet.PathMTUIPv4,
				}}}
				st := &stream{applied: policy}
				if misses[0].Before(previousIngressUntil(returned)) {
					overlap := proto.CloneOf(policy)
					overlap.PathLease = &agentv1.MeshPathLease{ExpiresUnix: previousIngressUntil(returned).Unix(), Settled: policy}
					st.applied = overlap
				}
				for _, at := range misses {
					st.observePaths(&agentv1.MeshReport{Running: true, Generation: 9, Peers: []*agentv1.MeshHandshake{{
						ServerId: other, ProbePassed: true, ProbeEndpoint: peerEndpoint, ProbeGeneration: 9, ProbeMtu: fleet.PathMTUIPv4,
					}}}, at)
				}
				return st.echoes
			}
			first := switched.Add(c.firstMiss)
			misses := []time.Time{first, first.Add(4 * time.Second), first.Add(8 * time.Second)}
			s.paths.echoes = map[string]map[string]echoHistory{"a": observe("a", "b", misses), "b": observe("b", "a", misses)}
			for now := misses[2]; now.Before(first.Add(20 * time.Second)); now = now.Add(time.Second) {
				s.paths.now = now
				if s.restoreReviewedPaths() != nil {
					decided = now
					break
				}
			}
			if c.wantRestore != !decided.IsZero() {
				t.Fatalf("restored at %v, want restore %v", decided, c.wantRestore)
			}
			if c.wantRestore {
				got := fleet.ReviewedPath(s.restoreReviewedPaths(), "a", "b")
				if got.GetSwitchReason() != fleet.PathRestored || !proto.Equal(pathSelection(got), pathSelection(live)) || rejectionFor(got, candidate) == nil {
					t.Fatalf("the failing return wasn't restored with a rejection: %v", got)
				}
			}
		})
	}
}

// fixtureStatus is a's row as GetServerMesh shows it, with b its peer.
func fixtureStatus(t *testing.T, s snapshot) *v1.ServerMeshPeer {
	t.Helper()
	for _, srv := range s.servers {
		srv.Connection = v1.Connection_CONNECTION_CONNECTED
	}
	host, pool, err := fleet.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
	if err != nil {
		t.Fatal(err)
	}
	row := s.serverStatus(s.servers[0], s.membersInFleet(), nil, "", nil, host, pool, "")
	for _, peer := range row.GetPeers() {
		if peer.GetServerId() == "b" {
			return peer
		}
	}
	t.Fatalf("a's row has no peer b: %v", row)
	return nil
}

func TestStatusSaysWhenARejectedReturnRetries(t *testing.T) {
	s, _, candidate := recoveryFixture(t)
	if peer := fixtureStatus(t, s); peer.GetSwitchReviewReason().GetCode() != recoveryScheduled || peer.GetSwitchRetryAt() != nil {
		t.Fatalf("an eligible pair shows a retry: %v", peer)
	}

	failed := s.paths.now.Add(90 * time.Second)
	s.paths.failedPathTrials[trialFailure(candidate)] = failed
	peer := fixtureStatus(t, s)
	if peer.GetSwitchReviewReason().GetCode() != recoveryRejected || !peer.GetSwitchRetryAt().AsTime().Equal(failed) {
		t.Fatalf("a held trial failure shows %v", peer)
	}

	// A recorded rejection lifts at its deadline and then after a fresh hold
	// of checks, counted from the later of the two.
	s, live, candidate := recoveryFixture(t)
	deadline := s.paths.now.Add(5 * time.Minute)
	rejected := proto.CloneOf(live)
	rejected.Rejected, rejected.RetryAfterUnix = pathSelection(candidate), deadline.Unix()
	s.config.Paths = []*spec.FleetMeshPath{rejected}
	s.paths.approved[pairOf("a", "b")] = rejected
	if got := s.rejectedUntil(rejected, candidate, nil); !got.Equal(deadline.Add(pathHold)) {
		t.Fatalf("retry at %v, want %v", got, deadline.Add(pathHold))
	}
	// The trial's own hold is shorter than the rejection it recorded, so the
	// rejection's time is the one status gives.
	s.paths.failedPathTrials[trialFailure(candidate)] = s.paths.now.Add(pathHold)
	if got := s.rejectedUntil(rejected, candidate, nil); !got.Equal(deadline.Add(pathHold)) {
		t.Fatalf("retry at %v beside a trial hold, want %v", got, deadline.Add(pathHold))
	}

	// A direction with no stable checks waits on checks, not a time.
	for key, st := range s.paths.stable {
		st.since = time.Time{}
		s.paths.stable[key] = st
		break
	}
	if got := s.rejectedUntil(rejected, candidate, nil); !got.IsZero() {
		t.Fatalf("unstable checks gave a retry time %v", got)
	}
}

func TestStatusMarksAPairUnderProof(t *testing.T) {
	s, _, _ := recoveryFixture(t)
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	if m.provingPairs() != nil {
		t.Fatal("no lease, yet a pair is proving")
	}
	if m.prepareRecovery(s, nil) == nil {
		t.Fatal("no lease")
	}
	peer := fixtureStatus(t, s)
	row := &v1.ServerMesh{ServerId: "a", Peers: []*v1.ServerMeshPeer{peer, {ServerId: "c"}}}
	markProving([]*v1.ServerMesh{row}, m.provingPairs())
	if !row.GetPeers()[0].GetSwitchProving() || row.GetPeers()[1].GetSwitchProving() {
		t.Fatalf("proving marks are wrong: %v", row.GetPeers())
	}
	m.pathTrial.shadow = false
	markProving([]*v1.ServerMesh{row}, m.provingPairs())
	if row.GetPeers()[0].GetSwitchProving() {
		t.Fatal("a fallback trial reads as a proof of a faster path")
	}
}

// A pair on a fallback whose faster path failed its proof: GetServerMesh
// says so, and when it is tried again, for the whole rejection, never
// offering the switch a plan would refuse; then offers it again once the
// rejection lifts, and an automatic return may prove it.
func TestStatusHoldsARejectedReturnForItsWholeRejection(t *testing.T) {
	s, live, candidate := recoveryFixture(t)
	fell := proto.CloneOf(live)
	fell.SwitchReason, fell.Previous = fleet.PathFailed, pathSelection(candidate)
	s.config.Paths = []*spec.FleetMeshPath{fell}
	s.paths.approved[pairOf("a", "b")] = fell
	if peer := fixtureStatus(t, s); peer.GetPathSwitch().GetKind() != fleet.PathIPv4 ||
		peer.GetSwitchReviewReason().GetCode() != recoveryScheduled {
		t.Fatalf("before its proof, the faster path isn't offered: %v", peer)
	}

	// Its proof fails, conclusively: the trial holds it for 2 minutes and
	// records a rejection for 10.
	m := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	if m.prepareRecovery(s, nil) == nil {
		t.Fatal("no lease")
	}
	m.pathTrial.started = true
	s.reports["b"] = proto.CloneOf(s.reports["b"])
	s.reports["b"].TrialFailedLease = m.pathTrial.id
	m.prepareTrial(s, nil)
	restored := m.rejectedPaths(s)
	if restored == nil {
		t.Fatal("the failed proof recorded no rejection")
	}
	s.config = restored
	rejected := fleet.ReviewedPath(restored, "a", "b")
	s.paths.approved[pairOf("a", "b")] = rejected
	s.paths.failedPathTrials = maps.Clone(m.failedPathTrials)
	hold := s.paths.failedPathTrials[trialFailure(candidate)]
	deadline := time.Unix(rejected.GetRetryAfterUnix(), 0)
	if hold.IsZero() || !hold.Before(deadline) {
		t.Fatalf("the trial's hold %v isn't inside the rejection to %v", hold, deadline)
	}
	held := func(phase string) {
		t.Helper()
		peer := fixtureStatus(t, s)
		if peer.GetPathSwitch() != nil {
			t.Fatalf("%s: a switch the plan would refuse is offered: %v", phase, peer.GetPathSwitch())
		}
		if peer.GetSwitchReviewReason().GetCode() != recoveryRejected ||
			!peer.GetSwitchRetryAt().AsTime().Equal(deadline.Add(pathHold)) {
			t.Fatalf("%s: status says %v, retry %v; want rejected until %v", phase,
				peer.GetSwitchReviewReason(), peer.GetSwitchRetryAt().AsTime(), deadline.Add(pathHold))
		}
		if _, _, err := s.reviewPathChange(&v1.ServerMeshPathSwitch{FirstServerId: "a", SecondServerId: "b", Kind: fleet.PathIPv4}); err == nil {
			t.Fatalf("%s: a plan took the rejected path", phase)
		}
	}
	held("during the trial's hold")

	// The trial's hold ends: the manager drops it from the snapshot it reads.
	delete(s.paths.failedPathTrials, trialFailure(candidate))
	held("after the trial's hold")

	// The rejection lifts, and its checks have held since: offered again,
	// and Dockwell may prove it on its own.
	lifted := proto.CloneOf(rejected)
	past := s.paths.now.Add(-pathHold - time.Minute).Unix()
	lifted.RetryAfterUnix = past
	for _, row := range lifted.GetRejectedTrials() {
		row.RetryAfterUnix = past
	}
	s.config.Paths = []*spec.FleetMeshPath{lifted}
	s.paths.approved[pairOf("a", "b")] = lifted
	s.reports["b"] = proto.CloneOf(s.reports["b"])
	s.reports["b"].TrialFailedLease = ""
	peer := fixtureStatus(t, s)
	if peer.GetPathSwitch().GetKind() != fleet.PathIPv4 || peer.GetSwitchReviewReason().GetCode() != recoveryScheduled ||
		peer.GetSwitchRetryAt() != nil {
		t.Fatalf("once the rejection lifts, status says %v", peer)
	}
	again := &Manager{reports: s.reports, wake: make(chan struct{}, 1)}
	if again.prepareRecovery(s, nil) == nil {
		t.Fatal("once the rejection lifts, no proof opens for the return")
	}
}

func TestFasterIsABetterKindOrAnotherRelayAddress(t *testing.T) {
	_, live, candidate := recoveryFixture(t)
	if faster(candidate, live) || !faster(live, candidate) {
		t.Fatal("Tailscale reads as faster than public IPv4")
	}
	relay := &spec.FleetMeshPath{Kind: fleet.PathRelay}
	if !faster(relay, relay) {
		t.Fatal("another relay address isn't a move status may hold")
	}
}

// A reviewed switch to a path that can't return on its own fails and rolls
// back: the path is held for its rejection, and status says it is offered
// for review again then, never that Dockwell tries it on its own.
func TestStatusSaysAHeldPathThatCantReturnOnItsOwnIsOfferedForReview(t *testing.T) {
	s, live, candidate := recoveryFixture(t)
	// Another pair shares a's public IPv4 ingress, so a return can't be proved on a shadow tunnel.
	shared := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "c", Kind: fleet.PathIPv4, FirstEndpoint: "192.0.2.1:51820"}
	failed := proto.CloneOf(candidate)
	failed.SwitchReason, failed.Previous, failed.SwitchedUnix = fleet.PathRecovered, pathSelection(live), s.paths.now.Add(-time.Minute).Unix()
	back := proto.CloneOf(live)
	back.SwitchReason, back.SwitchedUnix = fleet.PathRestored, s.paths.now.Unix()-1
	s.rememberRejection(back, failed, true)
	s.config.Paths = []*spec.FleetMeshPath{back, shared}
	s.paths.approved[pairOf("a", "b")] = back
	// A second after the rollback its previous ingress is still open. That
	// overlap settles on its own, as one anywhere in the fleet does, so it
	// never stands in for the review the path waits on (#1049's re-check,
	// N3). Status says nothing of the pair's candidates until its own switch
	// settles, and never that Dockwell tries again.
	if got := s.recoveryAfterRejection(back, candidate, s.membersInFleet(), nil); got != recoveryExclusive {
		t.Fatalf("right after the rollback, the held path waits for %q, want %q", got, recoveryExclusive)
	}
	if peer := fixtureStatus(t, s); peer.GetSwitchReviewReason().GetCode() == recoveryRejected {
		t.Fatalf("right after the rollback, status promises a try: %v", peer.GetSwitchReviewReason())
	}
	back.SwitchedUnix = s.paths.now.Add(-time.Hour).Unix() // its previous ingress is long gone
	if got := s.recoveryAfterRejection(back, candidate, s.membersInFleet(), nil); got != recoveryExclusive {
		t.Fatalf("once lifted, the held path waits for %q, want %q", got, recoveryExclusive)
	}
	peer := fixtureStatus(t, s)
	want := time.Unix(back.GetRetryAfterUnix(), 0).Add(pathHold)
	if peer.GetPathSwitch() != nil || peer.GetSwitchReviewReason().GetCode() != recoveryExclusive ||
		!peer.GetSwitchRetryAt().AsTime().Equal(want) {
		t.Fatalf("status says %v, switch %v, retry %v; want %s until %v", peer.GetSwitchReviewReason(),
			peer.GetPathSwitch(), peer.GetSwitchRetryAt().AsTime(), recoveryExclusive, want)
	}

	// Without the shared ingress, the same rejection is one Dockwell tries again on its own.
	s.config.Paths = []*spec.FleetMeshPath{back}
	if peer := fixtureStatus(t, s); peer.GetSwitchReviewReason().GetCode() != recoveryRejected {
		t.Fatalf("an automatic return's rejection says %v", peer.GetSwitchReviewReason())
	}
}

func TestHeldReasonPromisesATryOnlyWhenDockwellMakesIt(t *testing.T) {
	for after, want := range map[string]string{
		"": recoveryRejected, recoveryHolding: recoveryRejected, recoveryOverlap: recoveryRejected,
		recoveryEndpoints: recoveryEndpoints, recoveryExclusive: recoveryExclusive, recoveryAgentUpdate: recoveryAgentUpdate,
		recoveryNotWorking: "",
	} {
		if got := heldReason(after); got != want {
			t.Errorf("heldReason(%q) = %q, want %q", after, got, want)
		}
	}
}

// The proof takes the first candidate that may switch on its own; when the
// first offered can't, the offer becomes the path under proof.
func TestProvingNamesThePathUnderProof(t *testing.T) {
	offer := func(kind, code string) *v1.ServerMeshPeer {
		return &v1.ServerMeshPeer{
			ServerId:           "b",
			PathSwitch:         &v1.ServerMeshPathSwitch{FirstServerId: "a", SecondServerId: "b", Kind: kind},
			SwitchReviewReason: &v1.ServerMeshReason{Code: code},
		}
	}
	rows := []*v1.ServerMesh{{ServerId: "a", Peers: []*v1.ServerMeshPeer{
		offer(fleet.PathIPv4, recoveryEndpoints),
		{ServerId: "c", PathSwitch: &v1.ServerMeshPathSwitch{FirstServerId: "a", SecondServerId: "c", Kind: fleet.PathIPv4}},
	}}}
	markProving(rows, map[pathPair]*spec.FleetMeshPath{
		pairOf("a", "b"): {FirstServer: "a", SecondServer: "b", Kind: fleet.PathIPv6},
	})
	ab, ac := rows[0].GetPeers()[0], rows[0].GetPeers()[1]
	if !ab.GetSwitchProving() || ab.GetPathSwitch().GetKind() != fleet.PathIPv6 ||
		ab.GetSwitchReviewReason().GetCode() != recoveryScheduled || ab.GetPathSwitch().GetFirstServerId() != "a" {
		t.Fatalf("a proof of public IPv6 reads as %v", ab)
	}
	if ac.GetSwitchProving() || ac.GetPathSwitch().GetKind() != fleet.PathIPv4 {
		t.Fatalf("a pair under no proof changed: %v", ac)
	}
	same := []*v1.ServerMesh{{ServerId: "b", Peers: []*v1.ServerMeshPeer{{
		ServerId: "a", PathSwitch: &v1.ServerMeshPathSwitch{Kind: fleet.PathIPv6}, SwitchReviewReason: &v1.ServerMeshReason{Code: recoveryScheduled},
	}}}}
	markProving(same, map[pathPair]*spec.FleetMeshPath{pairOf("a", "b"): {Kind: fleet.PathIPv6}})
	if p := same[0].GetPeers()[0]; !p.GetSwitchProving() || p.GetPathSwitch().GetKind() != fleet.PathIPv6 {
		t.Fatalf("the other end's view of the proof reads as %v", p)
	}
}
