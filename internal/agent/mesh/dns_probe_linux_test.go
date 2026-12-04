// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const dnsProbeTestEndpoint = "192.0.2.2:51820"

func dnsProbeTestManager(t *testing.T) *Manager {
	t.Helper()
	policy := &agentv1.MeshDesired{
		ListenPort: fleet.Port, Address: "10.84.0.1/32", Generation: 4,
		Peers:      []*agentv1.MeshPeer{{ServerId: "b", Address: "10.84.0.2/32", Endpoint: dnsProbeTestEndpoint}},
		DnsRecords: []*agentv1.MeshDNSRecord{{Name: "app", ServerId: "b"}},
	}
	m := &Manager{
		Dir: t.TempDir(), Fake: true, running: true, probed: true, desired: policy,
		applied: fleet.PolicyDigest(policy), dnsFailures: map[string]uint8{"b": 1},
	}
	m.dns.install(policy.GetDnsRecords())
	return m
}

func readDNSProbeTestPeer(*agentv1.MeshDesired, bool) ([]*agentv1.MeshHandshake, string, error) {
	return []*agentv1.MeshHandshake{{ServerId: "b", ObservedEndpoint: dnsProbeTestEndpoint}}, "", nil
}

func TestFallbackPrepareDoesNotWaitForDNSProbe(t *testing.T) {
	m := dnsProbeTestManager(t)
	settled := m.desired
	prepare := proto.CloneOf(settled)
	prepare.PathLease = &agentv1.MeshPathLease{
		Id: "fallback", ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: settled,
		TrialPeers: []*agentv1.MeshPathTrialPeer{{ServerId: "b", Endpoint: "100.64.0.2:51820"}},
	}

	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	probeDone := make(chan struct{})
	defer func() {
		cancel()
		close(release)
		<-probeDone
	}()
	go func() {
		defer close(probeDone)
		m.sampleDNS(ctx, readDNSProbeTestPeer, func(ctx context.Context, _ *agentv1.MeshDesired, _ []*agentv1.MeshHandshake, _ bool) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			<-release // Keep the dead-path exchange in flight until prepare is acknowledged.
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the maintenance DNS echo did not start")
	}

	applied := make(chan error, 1)
	go func() { applied <- m.Apply(t.Context(), prepare) }()
	select {
	case err := <-applied:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fallback prepare waited for the maintenance DNS echo")
	}
	if !bytes.Equal(m.Report(t.Context()).GetApplied(), fleet.PolicyDigest(prepare)) {
		t.Fatal("the prepared policy was not reported while the DNS echo was in flight")
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("fallback prepare did not cancel the maintenance DNS echo")
	}
}

func TestDNSProbeDiscardsStaleEvidence(t *testing.T) {
	for _, mode := range []string{"policy replaced", "mesh stopped", "lease expired during echo", "maintenance stopped", "unchanged"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := dnsProbeTestManager(t)
				if mode == "lease expired during echo" {
					prepared := proto.CloneOf(m.desired)
					prepared.PathLease = &agentv1.MeshPathLease{
						Id: "fallback", Settled: m.desired, ExpiresUnix: time.Now().Add(time.Second).Unix(),
					}
					m.desired = prepared
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				m.sampleDNS(ctx, readDNSProbeTestPeer, func(_ context.Context, policy *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, _ bool) {
					rows[0].ProbePassed = true
					rows[0].ProbeEndpoint, rows[0].ProbeGeneration = dnsProbeTestEndpoint, policy.GetGeneration()
					switch mode {
					case "policy replaced":
						// The offline fleet withdrawal path can replace the policy without cancelling.
						next := proto.CloneOf(policy)
						next.Generation++
						m.mu.Lock()
						m.desired = next
						m.mu.Unlock()
					case "mesh stopped":
						m.mu.Lock()
						m.running = false
						m.mu.Unlock()
					case "lease expired during echo":
						time.Sleep(time.Second)
					case "maintenance stopped":
						cancel()
					}
				})
				if mode == "unchanged" {
					if m.recentEchoes["b"].IsZero() || m.dnsFailures["b"] != 0 || m.dns.reach.Load() == nil {
						t.Fatal("the current echo did not record peer and DNS evidence")
					}
				} else if len(m.recentEchoes) != 0 || len(m.echoPolicy) != 0 || m.dnsFailures["b"] != 1 || m.dns.reach.Load() != nil {
					t.Fatal("a stale echo changed peer or DNS evidence")
				}
			})
		})
	}
}

func TestDNSProbeRecordsReachabilityWhenAnotherPeerRoams(t *testing.T) {
	for _, mode := range []string{"peer roamed", "relay roamed"} {
		t.Run(mode, func(t *testing.T) {
			const relayEndpoint = "192.0.2.3:51821"
			m := dnsProbeTestManager(t)
			policy := proto.CloneOf(m.desired)
			peer := &agentv1.MeshPeer{ServerId: "c", Address: "10.84.0.3/32", Endpoint: "192.0.2.4:51820"}
			dead := &agentv1.MeshPeer{ServerId: "d", Address: "10.84.0.4/32", Endpoint: "192.0.2.5:51820"}
			policy.Peers = append(policy.Peers, peer, dead)
			if mode == "relay roamed" {
				policy.Transit = &agentv1.MeshTransit{
					Forward: []string{"192.0.2.4/32"},
					Peers:   []*agentv1.MeshPeer{{Endpoint: relayEndpoint, KeepAlive: true}},
				}
			}
			m.desired = policy
			m.dnsFailures["b"], m.dnsFailures["c"] = 2, 2
			for range 2 {
				endpoint, relay := peer.GetEndpoint(), relayEndpoint
				read := func(*agentv1.MeshDesired, bool) ([]*agentv1.MeshHandshake, string, error) {
					return []*agentv1.MeshHandshake{
						{ServerId: "b", ObservedEndpoint: dnsProbeTestEndpoint},
						{ServerId: "c", ObservedEndpoint: endpoint},
						{ServerId: "d", ObservedEndpoint: dead.GetEndpoint()},
					}, relay, nil
				}
				m.sampleDNS(t.Context(), read, func(_ context.Context, policy *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, _ bool) {
					for _, row := range rows[:2] {
						row.ProbePassed = true
						row.ProbeEndpoint, row.ProbeGeneration = row.GetObservedEndpoint(), policy.GetGeneration()
					}
					if mode == "relay roamed" {
						rows[1].ProbeRelayEndpoint = relay
						relay = "192.0.2.6:51821"
					} else {
						endpoint = "192.0.2.6:51820"
					}
				})
			}
			if m.recentEchoes["b"].IsZero() || !m.recentEchoes["c"].IsZero() {
				t.Fatalf("only the stable peer should have pinned evidence, got %v", m.recentEchoes)
			}
			if down := m.dns.reach.Load(); down == nil || len(*down) != 1 || !(*down)["d"] {
				t.Fatalf("want only the dead peer marked down, got %v and counters %v", down, m.dnsFailures)
			}
		})
	}
}

func TestDNSProbeSurvivesLeaseRedelivery(t *testing.T) {
	for _, mode := range []string{"fallback prepare", "fallback activation", "shadow activation"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			m := dnsProbeTestManager(t)
			settled := m.desired
			prepare := proto.CloneOf(settled)
			prepare.PathLease = &agentv1.MeshPathLease{
				Id: "fallback", ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: settled,
				TrialPeers: []*agentv1.MeshPathTrialPeer{{ServerId: "b", Endpoint: "100.64.0.2:51820"}},
			}
			if mode == "shadow activation" {
				prepare = shadowTestLease(settled, "shadow")
			}
			if err := m.Apply(ctx, prepare); err != nil {
				t.Fatal(err)
			}
			activate := proto.CloneOf(prepare)
			activate.PathLease.TrialStart = true
			if mode == "shadow activation" {
				activate.PathLease.ShadowLegs[0].PublicKey = bytes.Repeat([]byte{4}, 32)
			}
			if err := m.Apply(ctx, activate); err != nil {
				t.Fatal(err)
			}
			redelivery := activate
			if mode == "fallback prepare" {
				redelivery = prepare
			}
			m.dns.install(m.desired.GetDnsRecords()) // Fake apply only installs records on transport updates.
			m.sampleDNS(ctx, readDNSProbeTestPeer, func(work context.Context, policy *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, _ bool) {
				if err := m.Apply(ctx, proto.CloneOf(redelivery)); err != nil {
					t.Fatal(err)
				}
				if work.Err() != nil {
					t.Fatal("lease redelivery cancelled the DNS echo")
				}
				rows[0].ProbePassed = true
				rows[0].ProbeEndpoint, rows[0].ProbeGeneration = dnsProbeTestEndpoint, policy.GetGeneration()
			})
			if m.recentEchoes["b"].IsZero() {
				t.Fatal("the echo did not record evidence after lease redelivery")
			}
		})
	}
}

func TestStreamEchoSupersedesMaintenanceDNSProbe(t *testing.T) {
	m := dnsProbeTestManager(t)
	m.sampleDNS(t.Context(), readDNSProbeTestPeer, func(ctx context.Context, policy *agentv1.MeshDesired, _ []*agentv1.MeshHandshake, _ bool) {
		m.mu.Lock()
		m.sampleReportLocked(t.Context(), true, func(context.Context) (*agentv1.MeshReport, *agentv1.MeshDesired) {
			return &agentv1.MeshReport{Peers: []*agentv1.MeshHandshake{{ServerId: "b"}}}, policy
		}, func(_ context.Context, _ *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, _ bool) {
			rows[0].ProbePassed = true
			rows[0].ProbeEndpoint, rows[0].ProbeGeneration = dnsProbeTestEndpoint, policy.GetGeneration()
		})
		m.mu.Unlock()
		if ctx.Err() == nil {
			t.Error("the completed stream echo did not cancel the older DNS echo")
		}
		// The older DNS echo comes back as a miss after the stream recorded a pass.
	})
	if m.recentEchoes["b"].IsZero() || m.dnsFailures["b"] != 0 {
		t.Fatalf("the older maintenance echo displaced stream evidence, got %v and %v", m.recentEchoes, m.dnsFailures)
	}
}

func TestDNSProbeRecordsUnprobedRowsForNonIPv4Address(t *testing.T) {
	m := dnsProbeTestManager(t)
	policy := proto.CloneOf(m.desired)
	policy.Address = "fd00::1/128"
	m.desired = policy
	m.sampleDNS(t.Context(), readDNSProbeTestPeer, probePeerEchoesContext)
	if down := m.dns.reach.Load(); down == nil || !(*down)["b"] || m.dnsFailures["b"] != 2 {
		t.Fatal("the unprobed peer did not reach the DNS failure threshold")
	}
}
