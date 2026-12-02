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
	"github.com/dockwell/dockwell/internal/control/fleet"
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

func TestDiscoveryWithdrawsHeldReplicasAndFollowsMoves(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		env := meshtest.Environments(t, db, 1)[0]
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, server := range []string{"a", "b"} {
				if err := tx.CreateServer(ctx, store.Server{ID: server, Name: server, CertSerial: server}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		place(t, db, "a", env)
		hub, err := fleet.New(ctx, db, nil)
		if err != nil {
			t.Fatal(err)
		}
		m := New(db, nil, hub, nil)
		for _, server := range []string{"a", "b"} {
			m.streams[server] = &stream{send: make(chan *agentv1.MeshDesired, 1), heardAny: true}
		}
		const oldIP, newIP = "10.112.0.9", "10.112.16.9"
		instance := func(ip, container string) agenthealth.Report {
			return agenthealth.Report{Said: true, ReceivedAt: time.Now(), Instances: []*v1.InstanceHealth{{
				Project: docker.Project(env), Service: "mesh-test", MeshAddress: ip, ContainerId: container,
				State: v1.HealthState_HEALTH_STATE_HEALTHY,
			}}}
		}
		health := dnsReports{"a": instance(oldIP, "old")}
		m.Discovery(health)
		keyA, keyB := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
		s := snapshot{
			servers: []*v1.Server{{Id: "a"}, {Id: "b"}},
			config: &spec.FleetMesh{Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool, Members: []*spec.FleetMeshMember{
				{ServerId: "a", Slot: 1, PublicKey: keyA, Endpoint: "192.0.2.1:51820", OuterAddress: "192.0.2.1"},
				{ServerId: "b", Slot: 2, PublicKey: keyB},
			}},
			reports: map[string]*agentv1.MeshReport{
				"a": {PublicKey: keyA, Running: true, Networks: []*agentv1.MeshNetwork{{Scope: env, Subnet: "10.112.0.0/26"}}},
				"b": {PublicKey: keyB, Running: true, Networks: []*agentv1.MeshNetwork{{Scope: env, Subnet: "10.112.16.0/26"}}},
			},
			scopes: map[string]map[string]bool{"a": {env: true}, "b": {env: true}},
		}
		collect := func() {
			t.Helper()
			s.dnsReplicas = nil
			if err := db.View(ctx, func(tx *store.Tx) error {
				var err error
				s.stored, err = tx.MeshNetworks(ctx)
				if err != nil {
					return err
				}
				return s.discoveryInputs(ctx, tx)
			}); err != nil {
				t.Fatal(err)
			}
			if err := m.collectNetworks(ctx, &s, true); err != nil {
				t.Fatal(err)
			}
			m.collectDNS(&s)
		}
		wantRecord := func(server, ip string) {
			t.Helper()
			policy := m.streams[server].last
			if len(policy.GetPeers()) != 1 {
				t.Fatalf("server %s lost its peer during DNS reconciliation", server)
			}
			name := addresses.DNSName("mesh-test", s.dnsNames[env].environment)
			var got []string
			for _, record := range policy.GetDnsRecords() {
				if record.GetName() == name {
					got = append(got, record.GetAddress())
				}
			}
			var want []string
			if ip != "" {
				want = []string{ip}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("server %s resolves %s to %v, want %v", server, name, got, want)
			}
		}
		collect()
		m.distribute(s)
		wantRecord("a", oldIP)
		wantRecord("b", oldIP)
		// Start admission after collection. The policy must still exclude the
		// old live row, its cached address and the healthy report from that agent.
		hub.HoldAdmission("a")
		m.distribute(s)
		wantRecord("a", "")
		wantRecord("b", "")
		collect()
		if len(s.dnsStored["a"]) != 0 || len(s.dnsReplicas) != 0 {
			t.Fatal("the held replica was collected for discovery")
		}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			service, err := tx.GetResource(ctx, "service", env, "mesh-test")
			if err != nil {
				return err
			}
			now := time.Now()
			deps, err := tx.LatestDeployments(ctx, []string{service.ID})
			if err != nil {
				return err
			}
			old := deps[service.ID][0]
			old.State, old.UpdatedAt = store.DeploymentSuperseded, now
			if err := tx.SetDeploymentState(ctx, old); err != nil {
				return err
			}
			if err := tx.PlaceRevision(ctx, old.ResourceID, old.Revision, []string{"b"}, now); err != nil {
				return err
			}
			return tx.SetDeploymentState(ctx, store.Deployment{
				ResourceID: old.ResourceID, Revision: old.Revision, Server: "b", State: store.DeploymentLive, UpdatedAt: now,
			})
		}); err != nil {
			t.Fatal(err)
		}
		health["b"] = instance(newIP, "new")
		collect()
		m.distribute(s)
		wantRecord("a", "")
		wantRecord("b", newIP)
		hub.FinishAdmission("a")
		collect()
		m.distribute(s)
		wantRecord("a", newIP)
		wantRecord("b", newIP)
	})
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
