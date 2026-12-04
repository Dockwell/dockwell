// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"testing"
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
		m.sampleDNS(ctx, func(*agentv1.MeshDesired, bool) ([]*agentv1.MeshHandshake, string, error) {
			return []*agentv1.MeshHandshake{{ServerId: "b", ObservedEndpoint: dnsProbeTestEndpoint}}, "", nil
		}, func(ctx context.Context, _ *agentv1.MeshDesired, _ []*agentv1.MeshHandshake, _ bool) bool {
			close(started)
			<-ctx.Done()
			close(cancelled)
			<-release // Keep the dead-path exchange in flight until prepare is acknowledged.
			return true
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
	for _, mode := range []string{"policy replaced", "peer roamed", "relay roamed", "endpoint changed during echo", "maintenance stopped", "unchanged"} {
		t.Run(mode, func(t *testing.T) {
			m := dnsProbeTestManager(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			endpoint, relay := dnsProbeTestEndpoint, "192.0.2.3:51821"
			m.sampleDNS(ctx, func(*agentv1.MeshDesired, bool) ([]*agentv1.MeshHandshake, string, error) {
				return []*agentv1.MeshHandshake{{ServerId: "b", ObservedEndpoint: endpoint}}, relay, nil
			}, func(_ context.Context, policy *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, _ bool) bool {
				rows[0].ProbePassed, rows[0].ProbeEndpoint, rows[0].ProbeGeneration = true, endpoint, policy.GetGeneration()
				switch mode {
				case "policy replaced":
					// Replace the installed policy without sending a cancellation,
					// as the offline fleet withdrawal path does.
					m.mu.Lock()
					m.desired = proto.CloneOf(policy)
					m.desired.Generation++
					m.mu.Unlock()
				case "peer roamed":
					endpoint = "192.0.2.4:51820"
				case "relay roamed":
					relay = "192.0.2.5:51821"
				case "maintenance stopped":
					cancel()
				}
				return mode != "endpoint changed during echo"
			})
			if mode == "unchanged" {
				if m.recentEchoes["b"].IsZero() || m.dnsFailures["b"] != 0 || m.dns.reach.Load() == nil {
					t.Fatal("the current echo did not record peer and DNS evidence")
				}
			} else if len(m.recentEchoes) != 0 || len(m.echoPolicy) != 0 || m.dnsFailures["b"] != 1 || m.dns.reach.Load() != nil {
				t.Fatal("a stale echo changed peer or DNS evidence")
			}
		})
	}
}
