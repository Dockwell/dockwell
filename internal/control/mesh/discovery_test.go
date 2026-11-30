// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"slices"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	agenthealth "github.com/dockwell/dockwell/internal/health"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type dnsReports map[string]agenthealth.Report

func (r dnsReports) Health(server string) (agenthealth.Report, bool) {
	report, ok := r[server]
	return report, ok
}

func TestDiscoveryScopesHealthyAndDrainingReplicas(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		env := meshtest.Environments(t, db, 3)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, id := range []string{"a", "b"} {
				if err := tx.CreateServer(ctx, store.Server{ID: id, Name: id, CertSerial: id}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		place(t, db, "a", env[0])
		place(t, db, "b", env[0])
		instance := func(env, ip, container string, state v1.HealthState) *v1.InstanceHealth {
			return &v1.InstanceHealth{
				Project: docker.Project(env), Service: "mesh-test", MeshAddress: ip, ContainerId: container, State: state,
			}
		}
		const a, b, b2, foreign = "10.112.0.0/26", "10.112.16.0/26", "10.112.16.64/26", "10.112.0.64/26"
		report := dnsReports{
			"a": {Said: true, ReceivedAt: time.Now(), Instances: []*v1.InstanceHealth{
				instance(env[0], "10.112.0.9", "old-a", v1.HealthState_HEALTH_STATE_HEALTHY),
				instance(env[0], "10.112.0.10", "unhealthy", v1.HealthState_HEALTH_STATE_UNHEALTHY),
				instance(env[0], "10.112.0.67", "wrong-bridge", v1.HealthState_HEALTH_STATE_HEALTHY),
			}},
			"b": {Said: true, ReceivedAt: time.Now(), Instances: []*v1.InstanceHealth{
				{
					Project: docker.Project(env[0]), Service: "mesh-test", ContainerId: "old-b",
					State: v1.HealthState_HEALTH_STATE_NO_CHECK, MeshAddress: "10.112.16.9",
					MeshAddresses: []string{"10.112.16.9", "10.112.16.73"},
				},
			}},
		}
		manager := func() *Manager { return &Manager{db: db, health: report, wake: make(chan struct{}, 1)} }
		m := manager()
		keyA, keyB := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
		s := snapshot{
			servers: []*v1.Server{{Id: "a"}, {Id: "b"}},
			config: &spec.FleetMesh{Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool, Members: []*spec.FleetMeshMember{
				{ServerId: "a", Slot: 1, PublicKey: keyA}, {ServerId: "b", Slot: 2, PublicKey: keyB},
			}},
			reports: map[string]*agentv1.MeshReport{
				"a": {PublicKey: keyA, Running: true, Networks: []*agentv1.MeshNetwork{{Scope: env[0], Subnet: a}, {Scope: env[1], Subnet: foreign}}},
				"b": {PublicKey: keyB, Running: true, Networks: []*agentv1.MeshNetwork{{Scope: env[0], Subnet: b}, {Scope: env[0], Subnet: b2}}},
			},
			scopes: map[string]map[string]bool{"a": {env[0]: true, env[1]: true}, "b": {env[0]: true}},
		}
		if err := db.View(ctx, func(tx *store.Tx) error { return s.discoveryInputs(ctx, tx) }); err != nil {
			t.Fatal(err)
		}
		get := func(source, name string, peers ...*agentv1.MeshPeer) []string {
			t.Helper()
			s.dnsReplicas = nil
			if err := db.View(ctx, func(tx *store.Tx) error {
				var err error
				s.stored, err = tx.MeshNetworks(ctx)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := m.collectNetworks(ctx, &s, true); err != nil {
				t.Fatal(err)
			}
			m.collectDNS(&s)
			var got []string
			for _, record := range s.dnsRecords("a", peers) {
				if record.GetName() == name && slices.Contains(record.GetSources(), source) {
					got = append(got, record.GetAddress())
				}
			}
			return got
		}
		n := s.dnsNames[env[0]]
		full := addresses.LinkedDNSName("mesh-test", n.environment, n.project)
		short := addresses.DNSName("mesh-test", n.environment)
		peer := &agentv1.MeshPeer{ServerId: "b"}
		if got := get(a, short, peer); !slices.Equal(got, []string{"10.112.0.9", "10.112.16.73", "10.112.16.9"}) {
			t.Fatalf("want only healthy local and remote replicas, got %v", got)
		}
		if got := get(foreign, full, peer); len(got) != 0 {
			t.Fatalf("another environment saw %v", got)
		}
		peer.Links = []*agentv1.MeshLink{{LocalScope: env[1], LocalSubnet: foreign, RemoteScope: env[0], RemoteSubnet: b2}}
		if got := get(foreign, full, peer); !slices.Equal(got, []string{"10.112.16.73"}) {
			t.Fatalf("explicit link should see only the linked subnet, got %v", got)
		}
		if got := get(foreign, short, peer); len(got) != 0 {
			t.Fatalf("short names must be relative to the asking environment, got %v", got)
		}
		// A fresh control manager has neither health nor mesh reports from B.
		delete(report, "b")
		delete(s.reports, "b")
		m = manager()
		if got := get(foreign, full, peer); !slices.Equal(got, []string{"10.112.16.73"}) {
			t.Fatalf("the persisted replica vanished before a fresh report: %v", got)
		}
		// A drain can also start before the new manager populates its cache.
		m = manager()
		started := time.Now()
		done, err := m.DrainDNS(ctx, resource.Ref{Kind: "service", Scope: env[0], Name: "mesh-test"}, "b")
		if err != nil || time.Since(started) < addresses.DNSTTL {
			t.Fatalf("the drain skipped the DNS TTL: %v", err)
		}
		if got := get(a, short, peer); !slices.Equal(got, []string{"10.112.0.9"}) {
			t.Fatalf("draining replica still served: %v", got)
		}
		done(false)
		if got := get(foreign, full, peer); !slices.Equal(got, []string{"10.112.16.73"}) {
			t.Fatalf("an unsuccessful step kept its original replica withdrawn: %v", got)
		}
		report["b"] = agenthealth.Report{Said: true, ReceivedAt: time.Now()}
		if got := get(foreign, full, peer); len(got) != 0 {
			t.Fatalf("a fresh empty health report didn't remove its answers: %v", got)
		}
	})
}
