// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func shadowTestLease(settled *agentv1.MeshDesired, id string) *agentv1.MeshDesired {
	prepared := proto.CloneOf(settled)
	prepared.PathLease = &agentv1.MeshPathLease{
		Id: id, ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: settled, Shadow: true,
		TrialPeers: []*agentv1.MeshPathTrialPeer{{ServerId: "b", Endpoint: "192.0.2.2:51820", Mtu: 1220, Initiate: true}},
		ShadowLegs: []*agentv1.MeshShadowLeg{{
			ServerId: "b", Remote: "192.0.2.2:51820", Local: "192.0.2.1:51820",
			Address: "192.0.2.1", PeerAddress: "192.0.2.2", Mtu: 1440, Initiate: true,
		}},
	}
	return prepared
}

// The controller waits for the prepared policy and the shadow key, then
// for a pass on the same lease (#1031). Fake agents pass at once.
func TestShadowLeaseReportsKeyThenPass(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Fake: true}
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 3, Peers: []*agentv1.MeshPeer{{
		ServerId: "b", Address: "10.111.255.2/32", Endpoint: "100.64.0.2:51820", OuterAddress: "100.64.0.2",
	}}}
	if err := m.Apply(t.Context(), settled); err != nil {
		t.Fatal(err)
	}
	prepared := shadowTestLease(settled, "lease")
	if err := m.Apply(t.Context(), prepared); err != nil {
		t.Fatal(err)
	}
	report := m.Report(t.Context())
	if !report.GetSupportsShadowRecovery() || report.GetShadowLease() != "lease" || len(report.GetShadowPublicKey()) != 32 ||
		!bytes.Equal(report.GetApplied(), fleet.PolicyDigest(prepared)) || report.GetTrialPassedLease() == "lease" {
		t.Fatalf("the prepared shadow isn't reported: %v", report)
	}
	start := proto.CloneOf(prepared)
	start.PathLease.TrialStart = true
	start.PathLease.ShadowLegs[0].PublicKey = bytes.Repeat([]byte{4}, 32)
	if err := m.Apply(t.Context(), start); err != nil {
		t.Fatal(err)
	}
	report = m.Report(t.Context())
	if report.GetTrialPassedLease() != "lease" || report.GetShadowLease() != "" || !bytes.Equal(report.GetApplied(), fleet.PolicyDigest(prepared)) {
		t.Fatalf("the pass didn't keep the prepared policy for the commit: %v", report)
	}
	// A start without its prepare (a restarted agent) fails the lease.
	other := shadowTestLease(settled, "other")
	other.PathLease.TrialStart = true
	other.PathLease.ShadowLegs[0].PublicKey = bytes.Repeat([]byte{4}, 32)
	if err := m.Apply(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if report := m.Report(t.Context()); report.GetTrialFailedLease() != "other" || !bytes.Equal(report.GetApplied(), fleet.PolicyDigest(settled)) {
		t.Fatalf("an unprepared start didn't fail back to the settled policy: %v", report)
	}
	// Any other policy closes an open shadow.
	if err := m.Apply(t.Context(), shadowTestLease(settled, "third")); err != nil || m.shadow == nil {
		t.Fatalf("no shadow for the third lease: %v", err)
	}
	if err := m.Apply(t.Context(), settled); err != nil || m.shadow != nil {
		t.Fatalf("the settled policy left the shadow open: %v", err)
	}
}

func TestShadowLegsRefuseUnsafeTuples(t *testing.T) {
	good := &agentv1.MeshShadowLeg{
		ServerId: "b", Remote: "192.0.2.2:51820", Local: "192.0.2.1:51820", Address: "192.0.2.1", PeerAddress: "192.0.2.2", Mtu: 1440, Initiate: true,
	}
	if _, err := parseShadowLegs([]*agentv1.MeshShadowLeg{good}, false); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*agentv1.MeshShadowLeg){
		"another port":          func(l *agentv1.MeshShadowLeg) { l.Remote, l.Local = "192.0.2.2:22", "192.0.2.1:22" },
		"mixed ports":           func(l *agentv1.MeshShadowLeg) { l.Remote = "192.0.2.2:51821" },
		"mixed families":        func(l *agentv1.MeshShadowLeg) { l.Remote = "[2001:db8::2]:51820" },
		"same address":          func(l *agentv1.MeshShadowLeg) { l.Remote = "192.0.2.1:51820" },
		"loopback":              func(l *agentv1.MeshShadowLeg) { l.Remote = "127.0.0.1:51820" },
		"learned initiator":     func(l *agentv1.MeshShadowLeg) { l.Remote = "192.0.2.2:0" },
		"routed responder":      func(l *agentv1.MeshShadowLeg) { l.Local, l.Initiate = "0.0.0.0:51820", false },
		"oversized echo":        func(l *agentv1.MeshShadowLeg) { l.Mtu = 9000 },
		"shared inner address":  func(l *agentv1.MeshShadowLeg) { l.PeerAddress = l.GetAddress() },
		"IPv6 inner address":    func(l *agentv1.MeshShadowLeg) { l.Address = "2001:db8::1" },
		"malformed far address": func(l *agentv1.MeshShadowLeg) { l.Remote = "relay" },
	} {
		leg := proto.CloneOf(good)
		change(leg)
		if _, err := parseShadowLegs([]*agentv1.MeshShadowLeg{leg}, false); err == nil {
			t.Errorf("%s: accepted %v", name, leg)
		}
	}
	if _, err := parseShadowLegs([]*agentv1.MeshShadowLeg{good}, true); err == nil {
		t.Error("a started leg without the far end's key was accepted")
	}
	relay := proto.CloneOf(good)
	relay.Remote, relay.Local, relay.Initiate, relay.Mtu = "203.0.113.10:0", "198.51.100.2:51821", false, fleet.TransitMTU
	if _, err := parseShadowLegs([]*agentv1.MeshShadowLeg{relay}, false); err != nil {
		t.Errorf("the relay end can't learn a NAT's port: %v", err)
	}
}

// Every element times out within 4 s and names one exact tuple.
func TestShadowSteeringNamesOnlyTheCandidateTuple(t *testing.T) {
	legs := []shadowLeg{
		{remote: netip.MustParseAddrPort("192.0.2.2:51820"), local: netip.MustParseAddrPort("192.0.2.1:51820")},
		{remote: netip.MustParseAddrPort("[2001:db8::2]:0"), local: netip.MustParseAddrPort("[2001:db8::1]:51821")},
	}
	script := shadowSteerScript(legs, 41010)
	for _, want := range []string{
		"add element inet dockwell_mesh_probe shadow_in4 { 192.0.2.2 . 192.0.2.1 . 51820 timeout 4000ms }",
		"add element inet dockwell_mesh_probe shadow_port4 { 192.0.2.2 . 192.0.2.1 . 51820 timeout 4000ms : 41010 }",
		"add element inet dockwell_mesh_probe shadow_out4_51820 { 192.0.2.1 . 41010 . 192.0.2.2 timeout 4000ms }",
		"add element inet dockwell_mesh_probe shadow_in6 { 2001:db8::2 . 2001:db8::1 . 51821 timeout 4000ms }",
		"add element inet dockwell_mesh_probe shadow_out6_51821 { 2001:db8::1 . 41010 . 2001:db8::2 timeout 4000ms }",
	} {
		if !strings.Contains(script, want+"\n") {
			t.Errorf("the steering script lacks %q:\n%s", want, script)
		}
	}
	if strings.Count(script, "add element") != 6 || !strings.HasPrefix(script, shadowSteerClear()) {
		t.Errorf("the steering script doesn't replace its elements atomically:\n%s", script)
	}
	declarations := shadowDeclarations()
	if strings.Count(declarations, "ct zone set 51826") != 6 || strings.Contains(declarations, "41010") ||
		!strings.Contains(declarations, "dnat to :ip saddr . ip daddr . udp dport map @shadow_port4") {
		t.Errorf("the declarations select the zone without an element or name a port:\n%s", declarations)
	}
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Peers: []*agentv1.MeshPeer{{ServerId: "b", Endpoint: "100.64.0.2:51820", OuterAddress: "100.64.0.2"}}}
	prepared := shadowTestLease(settled, "lease")
	if got := shadowAdmission(prepared); !strings.Contains(got, "trial_allow4 { 192.0.2.2 . 51820 timeout") {
		t.Errorf("prepare doesn't admit the candidate source on the production listener: %q", got)
	}
	prepared.PathLease.Shadow = false
	if shadowAdmission(prepared) != "" {
		t.Error("a production trial's prepare admitted its candidate early")
	}
}

// H1 and R3: at overlap expiry, the agent sends its own pinned full-size
// echoes. A peer that confirms on any of 3 tries keeps the returned path; one
// that misses all 3 in a row gets its previous endpoint back, still admitted.
func TestSelfRestoreNeedsThreeFullSizeMisses(t *testing.T) {
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 4, Peers: []*agentv1.MeshPeer{
		{ServerId: "b", Endpoint: "192.0.2.2:51820", OuterAddress: "192.0.2.2", RouteMtu: 1440},
		{ServerId: "c", Endpoint: "192.0.2.3:51820", OuterAddress: "192.0.2.3", RouteMtu: 1440},
	}}
	lease := &agentv1.MeshPathLease{RestorePeers: []*agentv1.MeshPathTrialPeer{
		{ServerId: "b", Endpoint: "100.64.0.2:51820"},
		{ServerId: "c", Endpoint: "100.64.0.3:51820"},
	}}
	// passes says, per try, whether each peer's full-size echo answers. A
	// small echo always answers.
	run := func(passes map[string][]bool, roam bool) (*agentv1.MeshDesired, []string, int) {
		t.Helper()
		tries := 0
		sample := func() []*agentv1.MeshHandshake {
			rows := []*agentv1.MeshHandshake{{ServerId: "b"}, {ServerId: "c"}}
			for i, row := range rows {
				row.ProbePassed, row.ProbeEndpoint, row.ProbeGeneration, row.ProbeMtu = true, settled.GetPeers()[i].GetEndpoint(), 4, 1440
				row.FullProbePassed = passes[row.GetServerId()][tries]
				if roam && row.GetServerId() == "c" {
					row.ProbeEndpoint = "100.64.0.3:51820"
				}
			}
			tries++
			return rows
		}
		out, restored := restoreAfterMisses(lease, settled, sample, func() {})
		return out, restored, tries
	}
	if out, restored, tries := run(map[string][]bool{"b": {true, true, true}, "c": {false, false, true}}, false); out != settled || len(restored) != 0 || tries != 3 {
		t.Fatalf("a peer that missed twice and then answered was restored: %v %v after %d tries", out, restored, tries)
	}
	if out, restored, tries := run(map[string][]bool{"b": {true, true, true}, "c": {true, false, false}}, false); out != settled || len(restored) != 0 || tries != 1 {
		t.Fatalf("a peer confirmed on the first try was probed again or restored: %v %v after %d tries", out, restored, tries)
	}
	if out, restored, _ := run(map[string][]bool{"b": {true, true, true}, "c": {false, false, false}}, true); out != settled || len(restored) != 0 {
		t.Fatalf("off-path misses restored the previous selection: %v %v", out, restored)
	}
	out, restored, tries := run(map[string][]bool{"b": {true, true, true}, "c": {false, false, false}}, false)
	if tries != 3 || len(restored) != 1 || restored[0] != "c" || out.GetPeers()[0].GetEndpoint() != "192.0.2.2:51820" ||
		out.GetPeers()[1].GetEndpoint() != "100.64.0.3:51820" || out.GetPeers()[1].GetAlternateOuterAddresses()[0] != "100.64.0.3" ||
		settled.GetPeers()[1].GetEndpoint() != "192.0.2.3:51820" {
		t.Fatalf("three misses in a row didn't restore only that peer, or settled changed: %v %v after %d tries", out, restored, tries)
	}
}

// H2: at the relay end, steering is by address, so a transit peer outside
// the moving group that sends from a moving client's address, as behind one
// NAT, makes the proof ineligible.
func TestRelayLegRefusesSharedClientAddress(t *testing.T) {
	keys := map[string]wgtypes.Key{}
	var peers []*agentv1.MeshPeer
	for _, id := range []string{"c1", "x"} {
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[id] = key.PublicKey()
		pub := keys[id]
		peers = append(peers, &agentv1.MeshPeer{ServerId: id, PublicKey: pub[:]})
	}
	legs := []shadowLeg{{server: "c1", remote: netip.MustParseAddrPort("203.0.113.10:0"), local: netip.MustParseAddrPort("198.51.100.2:51821")}}
	endpoints := map[wgtypes.Key]netip.Addr{keys["c1"]: netip.MustParseAddr("203.0.113.10"), keys["x"]: netip.MustParseAddr("203.0.113.99")}
	if err := relayLegConflict(legs, peers, endpoints); err != nil {
		t.Fatalf("distinct client addresses were refused: %v", err)
	}
	endpoints[keys["x"]] = netip.MustParseAddr("203.0.113.10")
	if err := relayLegConflict(legs, peers, endpoints); err == nil || !strings.Contains(err.Error(), "x") {
		t.Fatalf("a client outside the group behind the same address was allowed: %v", err)
	}
}

func TestShadowRefusalIsInconclusive(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Fake: true}
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 3, Peers: []*agentv1.MeshPeer{{ServerId: "b", Endpoint: "100.64.0.2:51820", OuterAddress: "100.64.0.2"}}}
	if err := m.Apply(t.Context(), settled); err != nil {
		t.Fatal(err)
	}
	start := shadowTestLease(settled, "lease")
	start.PathLease.TrialStart = true
	start.PathLease.ShadowLegs[0].PublicKey = bytes.Repeat([]byte{4}, 32)
	if err := m.Apply(t.Context(), start); err != nil {
		t.Fatal(err)
	}
	if report := m.Report(t.Context()); report.GetTrialFailedLease() != "lease" || !report.GetShadowInconclusive() {
		t.Fatalf("a start without its prepare isn't an inconclusive failure: %v", report)
	}
}

// H2: the exclusivity rule runs at the relay end too, through the same
// check the agent applies before a lease.
func TestShadowLegsCheckEveryListener(t *testing.T) {
	key := func() wgtypes.Key {
		k, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		return k.PublicKey()
	}
	c1, x := key(), key()
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Transit: &agentv1.MeshTransit{RestrictedPeers: []*agentv1.MeshPeer{
		{ServerId: "c1", PublicKey: c1[:]}, {ServerId: "x", PublicKey: x[:]},
	}}}
	relayLeg := []shadowLeg{{server: "c1", remote: netip.MustParseAddrPort("203.0.113.10:0"), local: netip.MustParseAddrPort("198.51.100.2:51821")}}
	endpoint := func(raw string) *net.UDPAddr { return net.UDPAddrFromAddrPort(netip.MustParseAddrPort(raw)) }
	devices := map[string][]wgtypes.Peer{fleet.TransitInterface: {
		{PublicKey: c1, Endpoint: endpoint("203.0.113.10:40000")}, {PublicKey: x, Endpoint: endpoint("203.0.113.99:40001")},
	}}
	if err := checkShadowLegs(relayLeg, settled, devices); err != nil {
		t.Fatalf("a relay end with distinct client addresses was refused: %v", err)
	}
	devices[fleet.TransitInterface][1].Endpoint = endpoint("203.0.113.10:40001")
	if err := checkShadowLegs(relayLeg, settled, devices); err == nil {
		t.Fatal("the relay end let a client outside the group share a moving client's address")
	}
	direct := []shadowLeg{{server: "b", remote: netip.MustParseAddrPort("192.0.2.2:51820"), local: netip.MustParseAddrPort("192.0.2.1:51820"), initiate: true}}
	b := key()
	settled.Peers = []*agentv1.MeshPeer{{ServerId: "b", PublicKey: b[:]}}
	if err := checkShadowLegs(direct, settled, map[string][]wgtypes.Peer{fleet.Interface: {{PublicKey: b, Endpoint: endpoint("192.0.2.2:51820")}}}); err == nil {
		t.Fatal("a candidate a production peer already uses was allowed")
	}
	settled.Peers[0].Roaming = true
	if err := checkShadowLegs(direct, settled, nil); err == nil {
		t.Fatal("a listener that admits any source was allowed")
	}
}

// R1: only the initiator restarts, on a growing, jittered interval, and
// never once it has a handshake.
func TestShadowRestartSchedule(t *testing.T) {
	start := time.Unix(1000, 0)
	for _, jitter := range []float64{0, 0.5, 0.999} {
		r := newRestartSchedule(start, func() float64 { return jitter })
		if r.due(start.Add(10*time.Second), false, false) {
			t.Fatal("a responder restarted")
		}
		if r.due(start.Add(10*time.Second), true, true) {
			t.Fatal("an initiator restarted after its handshake")
		}
		now, last := start, start
		var gaps []time.Duration
		for now.Before(start.Add(5 * time.Second)) {
			now = now.Add(100 * time.Millisecond)
			if r.due(now, true, false) {
				gaps = append(gaps, now.Sub(last))
				last = now
			}
		}
		if len(gaps) < 2 || gaps[0] < 400*time.Millisecond || gaps[0] > 900*time.Millisecond || gaps[1] < 2*gaps[0]-200*time.Millisecond && jitter == 0.5 {
			t.Fatalf("jitter %v: restart gaps %v don't start near 600 ms and grow", jitter, gaps)
		}
	}
}

// R1: a model of one leg: each initiation reaches the far end after the
// one-way delay, and a restart discards a handshake still in flight. The
// responder sends one early initiation, which may cross the initiator's.
// With the schedule, a response slower than the first interval still
// lands within 5 s, whatever the start skew.
func TestShadowHandshakeSurvivesCrossingAndLongRTT(t *testing.T) {
	for _, oneWay := range []time.Duration{50 * time.Millisecond, 320 * time.Millisecond, 600 * time.Millisecond} {
		for skew := -300 * time.Millisecond; skew <= 300*time.Millisecond; skew += 50 * time.Millisecond {
			start := time.Unix(1000, 0)
			r := newRestartSchedule(start, func() float64 { return 0.5 })
			sent := start // the initiator's newest initiation
			responder := start.Add(skew)
			// Crossed initiations both fail: the initiator's first one is lost
			// when the responder's early one arrives before it is answered.
			crossed := responder.Add(oneWay).Before(sent.Add(2*oneWay)) && sent.Add(oneWay).After(responder)
			done := time.Time{}
			for now := start; now.Before(start.Add(5 * time.Second)); now = now.Add(10 * time.Millisecond) {
				answered := sent.Add(2 * oneWay)
				if (!crossed || !sent.Equal(start)) && !now.Before(answered) {
					done = now
					break
				}
				if r.due(now, true, false) {
					sent = now
				}
			}
			if done.IsZero() {
				t.Fatalf("one-way %s, skew %s: no handshake within 5 s", oneWay, skew)
			}
		}
	}
}

// M2: while a proof runs, a policy update that isn't a new revision applies.
func TestShadowProofKeepsApplyingPolicyUpdates(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Fake: true}
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 3, Peers: []*agentv1.MeshPeer{{ServerId: "b", Endpoint: "100.64.0.2:51820", OuterAddress: "100.64.0.2"}}}
	if err := m.Apply(t.Context(), settled); err != nil {
		t.Fatal(err)
	}
	prepared := shadowTestLease(settled, "lease")
	if err := m.Apply(t.Context(), prepared); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.shadow.started = true // a proof in flight
	m.mu.Unlock()
	updated := proto.CloneOf(prepared)
	updated.PathLease.TrialStart = true
	updated.PathLease.ShadowLegs[0].PublicKey = bytes.Repeat([]byte{4}, 32)
	updated.DnsRecords = []*agentv1.MeshDNSRecord{{Name: "app", Address: "10.112.16.3", ServerId: "b"}}
	if err := m.Apply(t.Context(), updated); err != nil {
		t.Fatal(err)
	}
	if got := m.Report(t.Context()); !bytes.Equal(got.GetApplied(), fleet.PolicyDigest(shadowPrepared(updated))) {
		t.Fatal("a DNS update waited for the proof")
	}
}

// L2: shadow support is advertised only once the probe table carries the
// shadow sets and namespaces work.
func TestShadowSupportNeedsSteering(t *testing.T) {
	m := &Manager{}
	out := &agentv1.MeshReport{}
	m.shadowReport(out)
	if out.GetSupportsShadowRecovery() {
		t.Fatal("an agent without the shadow sets advertised recovery")
	}
}
