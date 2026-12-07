// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func TestExpiredPathLeaseRestoresSettledPolicy(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	active := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 4}
	prepare := proto.CloneOf(active)
	prepare.PathLease = &agentv1.MeshPathLease{Id: "prepared", ExpiresUnix: now.Add(time.Minute).Unix(), Settled: active}
	if got := settledPolicy(prepare, now); got != prepare {
		t.Fatal("prepare expired before its deadline")
	}
	if got := settledPolicy(prepare, now.Add(time.Minute)); !proto.Equal(got, active) {
		t.Fatalf("expired prepare did not restore the active policy: %v", got)
	}
}

func TestOverlapRepinsOnlyMovedWireGuardPeers(t *testing.T) {
	moved, unrelated, alreadyPinned := wgtypes.Key{1}, wgtypes.Key{2}, wgtypes.Key{3}
	old := &net.UDPAddr{IP: net.ParseIP("100.64.0.2"), Port: 51820}
	selected := &net.UDPAddr{IP: net.ParseIP("198.51.100.2"), Port: 51820}
	device := &wgtypes.Device{Peers: []wgtypes.Peer{
		{PublicKey: moved, Endpoint: old},
		{PublicKey: unrelated, Endpoint: old},
		{PublicKey: alreadyPinned, Endpoint: selected},
	}}
	peers := []*agentv1.MeshPeer{
		{PublicKey: moved[:], Endpoint: selected.String(), PinEndpoint: true, AlternateOuterAddresses: []string{old.IP.String()}},
		{PublicKey: unrelated[:], Endpoint: selected.String()},
		{PublicKey: alreadyPinned[:], Endpoint: selected.String(), PinEndpoint: true},
	}
	updates := roamedEndpointUpdates(device, peers)
	if len(updates) != 1 || updates[0].PublicKey != moved || !updates[0].UpdateOnly || updates[0].Endpoint.String() != selected.String() || updates[0].ReplaceAllowedIPs {
		t.Fatalf("want an endpoint-only update for the moved peer, got %v", updates)
	}
}

func TestActivationRefusesARecentSettledEcho(t *testing.T) {
	const endpoint = "192.0.2.2:51820"
	active := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 4, Peers: []*agentv1.MeshPeer{{ServerId: "b", Endpoint: endpoint}}}
	m := &Manager{Dir: t.TempDir(), Fake: true}
	prepare := proto.CloneOf(active)
	prepare.PathLease = &agentv1.MeshPathLease{
		Id: "fallback", ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: active,
		TrialPeers: []*agentv1.MeshPathTrialPeer{{ServerId: "b", Endpoint: "100.64.0.2:51820"}},
	}
	if err := m.Apply(t.Context(), prepare); err != nil {
		t.Fatal(err)
	}
	m.rememberPeerProbes(prepare, []*agentv1.MeshHandshake{{
		ServerId: "b", ProbePassed: true, ProbeGeneration: active.GetGeneration(), ProbeEndpoint: endpoint,
	}})
	activation := proto.CloneOf(prepare)
	activation.PathLease.TrialStart = true
	if err := m.Apply(t.Context(), activation); err == nil || !strings.Contains(err.Error(), "pinned echo") {
		t.Fatalf("the recent pass did not block activation: %v", err)
	}
	if got := m.Report(t.Context()); got.GetTrialFailedLease() != "fallback" || !proto.Equal(m.desired, active) {
		t.Fatalf("the agent did not report the refusal with the settled policy installed: %v", got)
	}
}

type blockedEchoManager struct {
	*Manager
	started chan struct{}
}

func (m *blockedEchoManager) sampleReport(ctx context.Context, echo sampleEcho) *agentv1.MeshReport {
	if echo == noEcho {
		return m.Manager.sampleReport(ctx, noEcho)
	}
	select {
	case m.started <- struct{}{}:
	case <-ctx.Done():
		return nil
	}
	<-ctx.Done()
	return nil
}

func TestFallbackStreamPreemptsEchoAndReportsProofAfterRestore(t *testing.T) {
	active := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 4, Peers: []*agentv1.MeshPeer{{ServerId: "b", Endpoint: "192.0.2.2:51820"}}}
	row := &agentv1.MeshPathProbeResult{ServerId: "b", Outcome: fleet.ProbeNoAnswer}
	m := &blockedEchoManager{Manager: &Manager{
		Dir: t.TempDir(), Fake: true, probed: true, running: true, desired: active, applied: fleet.PolicyDigest(active),
		pathResults: []*agentv1.MeshPathProbeResult{row},
	}, started: make(chan struct{}, 1)}
	prepare := proto.CloneOf(active)
	prepare.PathLease = &agentv1.MeshPathLease{
		Id: "fallback", ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: active,
		TrialPeers: []*agentv1.MeshPathTrialPeer{{ServerId: "b", Endpoint: "100.64.0.2:51820"}},
	}
	activate := proto.CloneOf(prepare)
	activate.PathLease.TrialStart = true
	desired := make(chan *agentv1.MeshDesired, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reports := make(chan *agentv1.MeshReport, 2)
	done := make(chan error, 1)
	go func() {
		done <- RunStream(ctx, m, slog.New(slog.DiscardHandler), desired, func(report *agentv1.MeshReport) error {
			reports <- report
			return nil
		})
	}()
	select {
	case <-m.started:
	case <-ctx.Done():
		t.Fatal("the stream did not start the echo")
	}
	nextReport := func() *agentv1.MeshReport {
		t.Helper()
		select {
		case report := <-reports:
			return report
		case err := <-done:
			t.Fatalf("the stream exited before reporting fallback progress: %v", err)
		case <-ctx.Done():
			t.Fatal("fallback progress waited for a health sample")
		}
		return nil
	}
	desired <- prepare
	if ack := nextReport(); !bytes.Equal(ack.GetApplied(), fleet.PolicyDigest(prepare)) || len(ack.GetPeers()) != 0 ||
		len(ack.GetPathResults()) != 1 || !proto.Equal(ack.GetPathResults()[0], row) {
		t.Fatalf("prepare acknowledgement omitted queued discovery or used stale health: %v", ack)
	}
	desired <- activate
	if proof := nextReport(); proof.GetTrialPassedLease() != "fallback" || !bytes.Equal(proof.GetApplied(), fleet.PolicyDigest(active)) || len(proof.GetPeers()) != 0 {
		t.Fatalf("proof report did not carry the restored digest without an echo: %v", proof)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type deadPathReporter struct{}

func (deadPathReporter) Apply(context.Context, *agentv1.MeshDesired) error { return nil }

func (deadPathReporter) Report(ctx context.Context) *agentv1.MeshReport {
	timer := time.NewTimer(900 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-timer.C:
		return &agentv1.MeshReport{Running: true, Generation: 4, Peers: []*agentv1.MeshHandshake{{
			ServerId: "b", ProbeGeneration: 4, ProbeEndpoint: "192.0.2.2:51820",
		}}}
	}
}

func TestRoutineMeshPoliciesLetThreeMissesFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		desired := make(chan *agentv1.MeshDesired, 1)
		go func() {
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			for i := 0; ; i++ {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
				select {
				case <-desired:
				default:
				}
				desired <- &agentv1.MeshDesired{Generation: 4, DnsRecords: []*agentv1.MeshDNSRecord{{Name: fmt.Sprintf("app-%d", i)}}}
			}
		}()
		misses := 0
		var lastMiss time.Time
		err := RunStream(ctx, deadPathReporter{}, slog.New(slog.DiscardHandler), desired, func(report *agentv1.MeshReport) error {
			// Count misses at the same minimum spacing as the controller.
			if peers := report.GetPeers(); len(peers) == 1 && !peers[0].GetProbePassed() && time.Since(lastMiss) >= 3*time.Second {
				misses++
				lastMiss = time.Now()
			}
			if misses == 3 {
				cancel()
			}
			return nil
		})
		if err != nil || misses != 3 {
			t.Fatalf("routine policies interrupted dead-path sampling: %d reports, %v", misses, err)
		}
	})
}

// Adapt the raw ICMP destination to an unprivileged UDP socket. Cancellation
// still closes a real kernel socket while the echo exchange awaits a reply.
type loopbackEchoSocket struct {
	net.PacketConn
	remote net.Addr
}

func (s loopbackEchoSocket) WriteTo(payload []byte, _ net.Addr) (int, error) {
	return s.PacketConn.WriteTo(payload, s.remote)
}

func TestCancelledMeshEchoClosesSocketAndLeavesNoEvidence(t *testing.T) {
	var listener net.ListenConfig
	remote, err := listener.ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	socket, err := listener.ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	m := &Manager{dnsFailures: map[string]uint8{"b": 1}}
	m.dns.install([]*agentv1.MeshDNSRecord{{Name: "app", ServerId: "b"}})
	const endpoint = "192.0.2.2:51820"
	desired := &agentv1.MeshDesired{Generation: 4, Peers: []*agentv1.MeshPeer{{ServerId: "b", Endpoint: endpoint}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *agentv1.MeshReport, 1)
	go func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		done <- m.sampleReportLocked(ctx, true, func(context.Context) (*agentv1.MeshReport, *agentv1.MeshDesired) {
			return &agentv1.MeshReport{Peers: []*agentv1.MeshHandshake{{
				ServerId: "b", ProbePassed: true, ProbeEndpoint: endpoint, ProbeGeneration: desired.GetGeneration(),
			}}}, desired
		}, func(ctx context.Context, _ *agentv1.MeshDesired, _ []*agentv1.MeshHandshake, _ bool) {
			exchangeEchoes(ctx, loopbackEchoSocket{socket, remote.LocalAddr()}, time.Now().Add(time.Minute),
				map[netip.Addr]int{netip.MustParseAddr("127.0.0.1"): 44}, func(netip.Addr) {})
		})
	}()
	if err := remote.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := remote.ReadFrom(make([]byte, 64)); err != nil {
		t.Fatalf("the echo exchange did not start: %v", err)
	}
	cancel()
	select {
	case report := <-done:
		if report == nil || len(report.GetPeers()) != 0 || len(m.recentEchoes) != 0 || len(m.echoPolicy) != 0 || m.dnsFailures["b"] != 1 {
			t.Fatalf("a cancelled sample retained peer or DNS evidence: %v, %v, %v", report, m.recentEchoes, m.dnsFailures)
		}
		if err := socket.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("echo socket still open after cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not close the echo socket")
	}
}

func TestTrialSourcesCloseFirstUseRelayAndRefuseWildcard(t *testing.T) {
	settled := &agentv1.MeshDesired{ListenPort: fleet.Port, Peers: []*agentv1.MeshPeer{
		{ServerId: "b", Endpoint: "192.0.2.2:51820", OuterAddress: "192.0.2.2"},
		{ServerId: "c", Endpoint: "192.0.2.3:51820", OuterAddress: "192.0.2.3"},
	}}
	prepared := proto.CloneOf(settled)
	prepared.PathLease = &agentv1.MeshPathLease{Settled: settled, TrialPeers: []*agentv1.MeshPathTrialPeer{{
		ServerId: "b", Endpoint: "10.127.160.2:51820", RelayEndpoint: "192.0.2.4:51821",
	}}}
	sources, usable := trialSources(prepared)
	if !usable || len(sources) != 2 || sources[1].addr.String() != "192.0.2.4" || sources[1].port != fleet.TransitPort {
		t.Fatalf("the first-use relay listener did not need timed admission: %v", sources)
	}
	settled.Peers[1].Roaming = true
	if _, usable := trialSources(prepared); usable {
		t.Fatal("a wildcard on the settled listener let the agent activate a candidate")
	}
}

func TestPathCheckpointFailureKeepsBothPeers(t *testing.T) {
	active := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 3, Peers: []*agentv1.MeshPeer{
		{ServerId: "b", Endpoint: "192.0.2.2:51820"}, {ServerId: "c", Endpoint: "192.0.2.3:51820"},
	}}
	m := &Manager{Dir: t.TempDir(), Fake: true, desired: active, running: true, applied: fleet.PolicyDigest(active)}
	raw, err := proto.Marshal(active)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.Dir, "desired.pb"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// An occupied directory fails the staging rename.
	if err := os.Mkdir(filepath.Join(m.Dir, "transport.pb"), 0o700); err != nil {
		t.Fatal(err)
	}
	next := proto.CloneOf(active)
	next.Peers[0].Endpoint = "100.64.0.2:51820"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Apply(ctx, next); err == nil {
		t.Fatal("the occupied staging file did not fail the apply")
	}
	if !m.running || !proto.Equal(m.desired, active) || !bytes.Equal(m.applied, fleet.PolicyDigest(active)) {
		t.Fatalf("a failed transport apply changed the running policy: %v", m.desired)
	}
	checkpoint, err := os.ReadFile(filepath.Join(m.Dir, "desired.pb"))
	if err != nil || !bytes.Equal(checkpoint, raw) {
		t.Fatalf("a failed transport apply changed the checkpoint: %v", err)
	}
}

func TestPathMSSMatchesFleetProxyAndBridgeSources(t *testing.T) {
	desired := &agentv1.MeshDesired{Peers: []*agentv1.MeshPeer{
		{Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20", RouteMtu: fleet.TailscaleMTU},
	}}
	rules := firewall(desired, nil, true, ingressSockets{}, nil)
	for _, match := range []string{"ip saddr { 10.111.255.2/32, 10.112.16.0/20 }", "ip daddr { 10.111.255.2/32, 10.112.16.0/20 }"} {
		if !bytes.Contains([]byte(rules), []byte(match+" ip protocol tcp tcp flags & syn == syn tcp option maxseg size > 1180 tcp option maxseg size set 1180")) {
			t.Fatalf("the pair did not clamp the fleet proxy and bridge MSS: %s", match)
		}
	}
}

func TestFailedTransportInstallerRestoresPriorPolicyWithStreamClosed(t *testing.T) {
	active := &agentv1.MeshDesired{ListenPort: fleet.Port, Peers: []*agentv1.MeshPeer{
		{ServerId: "b", Endpoint: "192.0.2.2:51820"}, {ServerId: "c", Endpoint: "192.0.2.3:51820"},
	}}
	m := &Manager{Dir: t.TempDir(), desired: active, running: true, applied: fleet.PolicyDigest(active)}
	next := proto.CloneOf(active)
	next.Peers[0].Endpoint = "100.64.0.2:51820"
	for _, failure := range []string{"firewall", "route"} {
		errInstall := errors.New(failure)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		err := m.updateTransport(ctx, next, func(local context.Context) error {
			if local.Err() != nil {
				t.Fatal("transport operations were canceled with the control stream")
			}
			calls++
			if m.desired == next {
				return errInstall
			}
			if m.desired != active || m.desired.GetPeers()[1].GetEndpoint() != "192.0.2.3:51820" {
				t.Fatalf("rollback changed the unrelated peer: %v", m.desired)
			}
			return nil
		})
		if !errors.Is(err, errInstall) || calls != 2 || !m.running || !bytes.Equal(m.applied, fleet.PolicyDigest(active)) {
			t.Fatalf("the failed %s apply was not rolled back: %v", failure, err)
		}
	}
}

func TestReviewedRelayWithdrawalFailsClosedDuringLease(t *testing.T) {
	active := &agentv1.MeshDesired{
		ListenPort: fleet.Port, Generation: 3,
		Transit: &agentv1.MeshTransit{
			Address: "10.127.160.1/32",
			Peers: []*agentv1.MeshPeer{
				{Address: "10.127.160.2/32", Roaming: true}, {Address: "10.127.160.3/32", Roaming: true},
			},
			Forward: []string{"10.127.160.2/32", "10.127.160.3/32"},
		},
	}
	pending := proto.CloneOf(active)
	pending.PathLease = &agentv1.MeshPathLease{ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: active}
	m := &Manager{Dir: t.TempDir(), Fake: true, desired: pending, running: true, applied: fleet.PolicyDigest(pending)}
	for _, name := range []string{"desired.pb", "transport.pb"} {
		if err := os.Mkdir(filepath.Join(m.Dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	next := proto.CloneOf(active)
	next.Generation++
	next.Transit = nil
	if err := m.Apply(t.Context(), next); err == nil {
		t.Fatal("expected checkpoint failure")
	}
	if m.running || m.desired != nil || len(m.applied) > 0 {
		t.Fatalf("failed checkpoint kept revoked relay authority in service: %v", m.desired)
	}
}

func TestRestartRemovesExpiredPrepareFromCheckpoint(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := &Manager{Dir: dir, Fake: true}
	active := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 11}
	prepare := proto.CloneOf(active)
	prepare.PathLease = &agentv1.MeshPathLease{
		Id: "prepared", ExpiresUnix: now.Add(-time.Minute).Unix(), Settled: active,
	}
	body, err := proto.Marshal(prepare)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.file("desired.pb"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !m.running || !proto.Equal(m.desired, active) {
		t.Fatalf("restart lost the settled production policy: %v", m.desired)
	}
	var saved agentv1.MeshDesired
	body, err = os.ReadFile(m.file("desired.pb"))
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(body, &saved); err != nil || !proto.Equal(&saved, active) {
		t.Fatalf("restart left the expired verification policy on disk: %v", err)
	}
}
