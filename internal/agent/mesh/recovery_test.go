// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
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

// H1: at overlap expiry, a peer confirmed by this agent's own pinned
// full-size echo keeps the returned path; an unconfirmed one gets its
// previous endpoint back, still admitted.
func TestSelfRestoreKeepsConfirmedAndRestoresUnconfirmed(t *testing.T) {
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 4, Peers: []*agentv1.MeshPeer{
		{ServerId: "b", Endpoint: "192.0.2.2:51820", OuterAddress: "192.0.2.2", RouteMtu: 1440},
		{ServerId: "c", Endpoint: "192.0.2.3:51820", OuterAddress: "192.0.2.3", RouteMtu: 1440},
	}}
	lease := &agentv1.MeshPathLease{RestorePeers: []*agentv1.MeshPathTrialPeer{
		{ServerId: "b", Endpoint: "100.64.0.2:51820"},
		{ServerId: "c", Endpoint: "100.64.0.3:51820"},
	}}
	confirmed := func(id, endpoint string, full bool) *agentv1.MeshHandshake {
		return &agentv1.MeshHandshake{ServerId: id, ProbePassed: true, FullProbePassed: full, ProbeEndpoint: endpoint, ProbeGeneration: 4, ProbeMtu: 1440}
	}
	kept, restored := restoreUnconfirmed(lease, settled, []*agentv1.MeshHandshake{
		confirmed("b", "192.0.2.2:51820", true), confirmed("c", "192.0.2.3:51820", true),
	})
	if kept != settled || len(restored) != 0 {
		t.Fatalf("confirmed peers were restored: %v %v", kept, restored)
	}
	out, restored := restoreUnconfirmed(lease, settled, []*agentv1.MeshHandshake{
		confirmed("b", "192.0.2.2:51820", true), confirmed("c", "192.0.2.3:51820", false),
	})
	if len(restored) != 1 || restored[0] != "c" || out.GetPeers()[0].GetEndpoint() != "192.0.2.2:51820" ||
		out.GetPeers()[1].GetEndpoint() != "100.64.0.3:51820" || out.GetPeers()[1].GetAlternateOuterAddresses()[0] != "100.64.0.3" ||
		settled.GetPeers()[1].GetEndpoint() != "192.0.2.3:51820" {
		t.Fatalf("only the small echo passed, yet the peer wasn't restored, or settled changed: %v %v", out, restored)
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
