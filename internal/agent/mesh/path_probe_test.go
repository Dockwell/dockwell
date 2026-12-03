// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func TestPathListenerRejectsUnauthenticatedExpiredAndExcessDatagrams(t *testing.T) {
	now := time.Now()
	source := netip.MustParseAddr("198.51.100.1")
	key := bytes.Repeat([]byte{1}, 32)
	l := new(pathListener)
	l.install(&agentv1.MeshPathProbeConfig{
		ExpiresUnix: now.Add(time.Minute).Unix(),
		Peers:       []*agentv1.MeshPathProbePeer{{ServerId: "peer", ReceiveKey: key}},
	})
	bad := pathRequest(bytes.Repeat([]byte{2}, 32))
	forged := pathRequest(key)
	forged[pathTagOffset] ^= 1
	if l.respond(bad[:], source, now) || l.respond(forged[:], source, now) || l.respond(forged[:10], source, now) {
		t.Fatal("listener accepted an unauthenticated datagram")
	}
	var replay [pathPacketSize]byte
	for range pathReplyRate {
		req := pathRequest(key)
		want := req
		if !l.respond(req[:], source, now) || readPathReply(want[:], req[:], key) != source {
			t.Fatal("listener did not sign its observed source in an equal-sized answer")
		}
		replay = want
	}
	excess := pathRequest(key)
	if l.respond(excess[:], source, now) {
		t.Fatal("listener accepted a datagram above the rate limit")
	}
	if !l.respond(excess[:], source, now.Add(time.Second)) {
		t.Fatal("the rate limit did not recover")
	}
	if l.respond(replay[:], source, now.Add(2*time.Second)) {
		t.Fatal("listener answered a replay across rate windows")
	}
	expired := pathRequest(key)
	if l.respond(expired[:], source, now.Add(time.Minute)) {
		t.Fatal("listener accepted an expired credential")
	}
}

func TestPathProbeRefusesDestinationsOutsideTheGrant(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	e := &agentv1.MeshPathProbeEndpoint{Kind: fleet.PathIPv4, Address: "198.51.100.2:51820"}
	grant := &agentv1.MeshPathProbePeer{ServerId: "peer", SendKey: key, Endpoints: []*agentv1.MeshPathProbeEndpoint{e}}
	outside := &agentv1.MeshPathProbeEndpoint{Kind: fleet.PathIPv4, Address: "198.51.100.3:51820"}
	if got := testPath(t.Context(), grant, outside, nil, true); got != nil {
		t.Fatalf("the probe reached an address outside the grant: %v", got)
	}
}

func TestPathListenerAnswersOnUDP(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	l := new(pathListener)
	l.install(&agentv1.MeshPathProbeConfig{
		ExpiresUnix: time.Now().Add(time.Minute).Unix(),
		Peers:       []*agentv1.MeshPathProbePeer{{ServerId: "peer", ReceiveKey: key}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	socket, err := listenPath(ctx, "udp4", 0, l)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	c, err := net.DialTimeout("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(socket.LocalAddr().(*net.UDPAddr).Port)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	req := pathRequest(key)
	if _, err := c.Write(req[:]); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(req)+1)
	n, err := c.Read(got)
	if err != nil || readPathReply(req[:], got[:n], key) != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("no authenticated UDP reply: %v", err)
	}
}

func TestProbeGrantsStayOutOfMeshCheckpoint(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Fake: true}
	secret := bytes.Repeat([]byte{3}, 32)
	policy := &agentv1.MeshDesired{Generation: 1, PathProbes: &agentv1.MeshPathProbeConfig{
		Peers: []*agentv1.MeshPathProbePeer{{ServerId: "peer", SendKey: secret}},
	}}
	if err := m.Apply(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(m.file("desired.pb"))
	if err != nil {
		t.Fatal(err)
	}
	var saved agentv1.MeshDesired
	if err := proto.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.GetPathProbes() != nil || bytes.Contains(raw, secret) {
		t.Fatal("the durable policy contained a probe grant")
	}
}

func TestRestrictedRelayCheckpointFailsClosedOnLegacyRestore(t *testing.T) {
	ctx := t.Context()
	m := &Manager{Dir: t.TempDir(), Fake: true}
	transit := &agentv1.MeshTransit{
		Address: "10.111.1.1/32",
		RestrictedPeers: []*agentv1.MeshPeer{
			{ServerId: "a", Address: "10.111.1.2/32", Roaming: true},
			{ServerId: "b", Address: "10.111.1.3/32", Roaming: true},
			{ServerId: "c", Address: "10.111.1.4/32", Roaming: true},
		},
		Pairs: []*agentv1.MeshTransitPair{{First: "10.111.1.2/32", Second: "10.111.1.3/32"}, {First: "10.111.1.3/32", Second: "10.111.1.4/32"}},
	}
	if err := m.Apply(ctx, &agentv1.MeshDesired{Generation: 1, Transit: transit}); err != nil {
		t.Fatal(err)
	}
	restarted := &Manager{Dir: m.Dir, Fake: true}
	if err := restarted.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	saved := restarted.desired.GetTransit()
	if !proto.Equal(saved, transit) || len(saved.GetPeers()) != 0 || len(saved.GetForward()) != 0 {
		t.Fatalf("a legacy binary can see a usable forwarding policy in its checkpoint: %v", saved)
	}
	var rules strings.Builder
	writeTransitRules(&rules, saved, "forward")
	if got := strings.Count(rules.String(), "accept"); got != 4 {
		t.Fatalf("the current binary installed %d permitted directions: %s", got, &rules)
	}
	// Project the checkpoint onto the legacy wire fields. The older agent's
	// WireGuard restore removes every installed transport peer absent here.
	legacy := &agentv1.MeshTransit{Address: saved.GetAddress(), Peers: saved.GetPeers(), Forward: saved.GetForward()}
	rules.Reset()
	writeTransitRules(&rules, legacy, "forward")
	if len(transitPeers(legacy)) != 0 || strings.Contains(rules.String(), "accept") {
		t.Fatal("legacy restore retained a relay peer or granted forwarding")
	}
}

func TestRestrictedRelayDoesNotClampItsDirectRoutes(t *testing.T) {
	relay := &agentv1.MeshDesired{Transit: &agentv1.MeshTransit{
		RestrictedPeers: []*agentv1.MeshPeer{{Address: "10.111.1.2/32", Roaming: true}},
	}}
	if got := firewall(relay, nil, false, ingressSockets{}, nil); strings.Contains(got, "maxseg size set 1296") {
		t.Fatal("a restricted relay clamped its own forwarded TCP traffic to the relayed client's MSS")
	}
	client := &agentv1.MeshDesired{Transit: &agentv1.MeshTransit{
		Peers: []*agentv1.MeshPeer{{Address: "10.111.1.1/32"}},
	}}
	if got := firewall(client, nil, false, ingressSockets{}, nil); strings.Count(got, "maxseg size set 1296") != 2 {
		t.Fatal("the relayed client needs an MSS clamp in both directions")
	}
}

// Dispatch advances on a fake clock. It includes renewals while work is in
// flight, both one-second timeouts for every candidate, and the batch delay.
func TestPathScheduleKeepsFleetEvidenceFresh(t *testing.T) {
	now := time.Unix(100, 0)
	config := &agentv1.MeshPathProbeConfig{}
	for i := range fleet.MaxServers - 1 {
		p := &agentv1.MeshPathProbePeer{ServerId: fmt.Sprintf("peer-%d", i)}
		for k := range fleet.MaxProbeCandidates {
			p.Endpoints = append(p.Endpoints, &agentv1.MeshPathProbeEndpoint{Address: fmt.Sprintf("192.0.2.%d:%d", i+1, 51820+k), Kind: fleet.PathIPv4})
		}
		config.Peers = append(config.Peers, p)
	}
	var schedule probeSchedule
	schedule.update(config, now)
	tick := time.Second / pathRate
	type flight struct {
		job        *probeJob
		start, end time.Time
	}
	var active []flight
	var batch []flight
	last := map[probeJobKey]time.Time{}
	start := now
	for i := range 150 * pathRate {
		now = now.Add(tick)
		// Correlated failures and recoveries arm repeated bursts for most peers.
		if i == 38*pathRate || i > 38*pathRate && i%(4*pathRate) == 0 {
			config = proto.CloneOf(config)
			for _, peer := range config.GetPeers()[:220] {
				peer.FastRetry = !peer.GetFastRetry()
				peer.Endpoints[0].InstalledRetryUntilUnix = nil
				if peer.FastRetry {
					peer.Endpoints[0].InstalledRetryUntilUnix = proto.Int64(now.Add(30 * time.Second).Unix())
				}
			}
			schedule.update(config, now)
		}
		if i%(60*pathRate) == 10 {
			config = proto.CloneOf(config)
			for _, peer := range config.GetPeers() {
				peer.SendKey = []byte{byte(i / pathRate)}
			}
			schedule.update(config, now)
			for _, f := range active {
				if schedule.jobs[f.job.key] != f.job || f.job.cancel == nil {
					t.Fatal("renewal restarted an in-flight test")
				}
			}
		}
		if len(active) > 0 && !active[0].end.After(now) {
			batch = append(batch, active[0])
			active[0].job.cancel = nil
			active = active[1:]
		}
		if len(active) < pathRate {
			if job := schedule.next(now); job != nil {
				job.cancel = func() {}
				active = append(active, flight{job, now, now.Add(2 * pathTimeout)})
			}
		}
		if i%pathRate == pathRate-1 {
			if len(batch) > fleet.ProbeBatchSize {
				t.Fatalf("batch too large: %d", len(batch))
			}
			for _, f := range batch {
				if previous := last[f.job.key]; !previous.IsZero() && now.Sub(previous) >= fleet.ProbeFreshness {
					t.Fatalf("%v had a gap of %s between evidence and its next publication", f.job.key, now.Sub(previous))
				}
				last[f.job.key] = f.start
			}
			batch = batch[:0]
		}
		for key, at := range last {
			if now.Sub(at) >= fleet.ProbeFreshness {
				t.Fatalf("%v went stale after %s", key, now.Sub(at))
			}
		}
		if now.Sub(start) >= fleet.ProbeFreshness && len(last) != len(schedule.jobs) {
			t.Fatal("some candidates never published before the freshness deadline")
		}
	}
	if got := len(last); got != (fleet.MaxServers-1)*fleet.MaxProbeCandidates {
		t.Fatalf("only %d candidates published results", got)
	}
}

func TestPathScheduleRetriesOnlyTheSuspectPeerAndKeepsTheGrant(t *testing.T) {
	now := time.Unix(100, 0)
	config := &agentv1.MeshPathProbeConfig{Peers: []*agentv1.MeshPathProbePeer{
		{ServerId: "suspect", GrantId: "grant-a", Endpoints: []*agentv1.MeshPathProbeEndpoint{{Kind: fleet.PathIPv4, Address: "192.0.2.1:51820"}}},
		{ServerId: "healthy", GrantId: "grant-b", Endpoints: []*agentv1.MeshPathProbeEndpoint{{Kind: fleet.PathIPv4, Address: "192.0.2.2:51820"}}},
	}}
	var schedule probeSchedule
	schedule.update(config, now)
	first := now.Add(time.Second)
	suspect, healthy := schedule.next(first), schedule.next(first)
	if suspect == nil || healthy == nil {
		t.Fatal("ordinary discovery did not schedule both peers")
	}
	config = proto.CloneOf(config)
	config.Peers[0].FastRetry = true
	schedule.update(config, first)
	if got := schedule.next(first); got != nil {
		t.Fatal("a retry repeated the just-dispatched sample")
	}
	for i := 1; i <= pathRetryChecks; i++ {
		at := first.Add(time.Duration(i) * pathRetryInterval)
		if got := schedule.next(at); got != suspect || schedule.next(at) != nil {
			t.Fatalf("retry %d should only dispatch the retained suspect job", i)
		}
		// Credential renewals keep the job and its remaining budget.
		config = proto.CloneOf(config)
		config.Peers[0].SendKey = []byte{byte(i)}
		schedule.update(config, at)
	}
	if got := schedule.next(suspect.last.Add(pathRetryInterval)); got != nil {
		t.Fatal("an unchanged hint extended the retry burst")
	}
	if got := schedule.next(first.Add(pathRefresh)); got != healthy {
		t.Fatal("retrying a failed peer changed healthy discovery")
	}

	config = proto.CloneOf(config)
	config.Peers[0].FastRetry = false
	schedule.update(config, first.Add(pathRefresh))
	config = proto.CloneOf(config)
	config.Peers[0].FastRetry = true
	schedule.update(config, first.Add(pathRefresh))
	if got := schedule.next(first.Add(pathRefresh)); got != suspect {
		t.Fatal("a later failure did not rearm the burst")
	}
	config = proto.CloneOf(config)
	config.Peers[0].FastRetry = false
	schedule.update(config, first.Add(pathRefresh))
	if got := schedule.next(first.Add(pathRefresh + pathRetryInterval)); got != nil {
		t.Fatal("a recovering peer still ran a fast retry")
	}
	rearm := first.Add(pathRefresh + 2*pathRetryInterval)
	config = proto.CloneOf(config)
	config.Peers[0].FastRetry = true
	schedule.update(config, rearm)
	if got := schedule.next(rearm.Add(pathRetryLifetime)); got != nil || suspect.retries != 0 {
		t.Fatal("a queued burst outlived its useful window")
	}
}

func TestPathScheduleRetriesInstalledEndpointPastShortBurst(t *testing.T) {
	now := time.Unix(100, 0)
	config := &agentv1.MeshPathProbeConfig{Peers: []*agentv1.MeshPathProbePeer{{
		ServerId: "suspect", GrantId: "grant", Endpoints: []*agentv1.MeshPathProbeEndpoint{{Kind: fleet.PathIPv4, Address: "192.0.2.1:51820"}},
	}}}
	var schedule probeSchedule
	schedule.update(config, now)
	started := now.Add(time.Second)
	installed := schedule.next(started)
	if installed == nil {
		t.Fatal("ordinary discovery did not dispatch the installed endpoint")
	}
	deadline := started.Add(30 * time.Second)
	config = proto.CloneOf(config)
	config.Peers[0].FastRetry = true
	config.Peers[0].Endpoints[0].InstalledRetryUntilUnix = proto.Int64(deadline.Unix())
	schedule.update(config, started)

	// The first dispatch supplies no miss. Only two results reach the
	// controller before the old three-dispatch and ten-second limits.
	for i := 1; i <= pathRetryChecks; i++ {
		at := started.Add(time.Duration(i) * pathRetryInterval)
		if got := schedule.next(at); got != installed {
			t.Fatalf("dispatch %d did not probe the installed path", i)
		}
	}
	late := started.Add(pathRetryLifetime + time.Second)
	config = proto.CloneOf(config)
	config.Peers[0].SendKey = []byte("renewed")
	schedule.update(config, late)
	if got := schedule.next(late); got != installed {
		t.Fatal("the burst ended after two reported misses, before it could obtain the third")
	}

	// Once the controller has the third miss, only ordinary discovery applies.
	paused := proto.CloneOf(config)
	paused.Peers[0].Endpoints[0].InstalledRetryUntilUnix = proto.Int64(0)
	schedule.update(paused, late.Add(time.Second))
	if got := schedule.next(late.Add(pathRetryInterval)); got != nil {
		t.Fatal("a paused installed probe fell back into the short burst")
	}
	schedule.update(config, deadline.Add(-time.Second))
	if got := schedule.next(deadline); got != nil {
		t.Fatal("an installed retry dispatched at the hard deadline")
	}
}

func TestPaddedPathProbeAuthenticatesTheWholeDatagram(t *testing.T) {
	for kind, expected := range map[string]uint32{fleet.PathIPv4: 1472, fleet.PathIPv6: 1452, fleet.PathTailscale: 1252, fleet.PathRelay: 1432} {
		if size := fleet.PathProbePayload(kind); size != expected {
			t.Fatalf("%s outer payload is %d, want %d", kind, size, expected)
		}
	}
	key := bytes.Repeat([]byte{9}, 32)
	small := pathRequest(key, fleet.Port)
	request := make([]byte, fleet.PathProbePayload(fleet.PathIPv4))
	copy(request, small[:])
	signPath(request, key, false)
	current := time.Now()
	source := netip.MustParseAddr("192.0.2.1")
	destination := netip.MustParseAddr("192.0.2.2")
	var receipt *agentv1.MeshPathReceipt
	listener := &pathListener{receipt: func(r *agentv1.MeshPathReceipt) { receipt = r }}
	listener.install(&agentv1.MeshPathProbeConfig{ExpiresUnix: current.Add(time.Minute).Unix(), Peers: []*agentv1.MeshPathProbePeer{{
		ServerId: "peer", ReceiveKey: key,
	}}})
	mutated := bytes.Clone(request)
	mutated[len(mutated)-1] ^= 1
	if listener.respondOn(mutated, source, destination, false, current) ||
		listener.respondOn(request[:fleet.PathProbePayload(fleet.PathIPv6)], source, destination, false, current) {
		t.Fatal("a changed or truncated signed datagram was accepted")
	}
	reply := bytes.Clone(request)
	if !listener.respondOn(reply, source, destination, false, current) || receipt.GetPayloadSize() != uint32(len(request)) ||
		readPathReply(request, reply, key) != source {
		t.Fatal("the full-size reply or receiver attestation was lost")
	}
	reply[len(reply)-1] ^= 1
	if readPathReply(request, reply, key).IsValid() {
		t.Fatal("altered reply padding still proved the return direction")
	}
}

func TestScheduledProbeReportsSmallAndPaddedEvidence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	m := &Manager{Fake: true, probed: true}
	changed := m.Changed()
	configs := make(chan *agentv1.MeshPathProbeConfig, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.RunPathProbes(ctx, configs)
	}()
	defer func() {
		cancel()
		<-done
	}()
	configs <- &agentv1.MeshPathProbeConfig{ExpiresUnix: time.Now().Add(time.Minute).Unix(), Peers: []*agentv1.MeshPathProbePeer{{
		ServerId: "receiver", SendKey: bytes.Repeat([]byte{3}, 32), GrantId: "grant",
		Endpoints: []*agentv1.MeshPathProbeEndpoint{{Kind: fleet.PathIPv4, Address: "192.0.2.1:51820", Padded: true}},
	}}}
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("the production scheduler did not report either probe")
	}
	report := m.Report(ctx)
	rows := report.GetPathResults()
	if len(rows) != 2 || rows[0].GetPayloadSize() != 0 || rows[1].GetPayloadSize() != fleet.PathProbePayload(fleet.PathIPv4) ||
		rows[0].GetOutcome() != fleet.ProbePassed || rows[1].GetOutcome() != fleet.ProbePassed {
		t.Fatalf("the production scheduler did not retain separate ordinary and padded evidence: %v", rows)
	}
}
