// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// bindAs binds a container to a service's replica, as a deploy does.
func (s *metricsStand) bindAs(t *testing.T, id, service string, number, revision int) {
	t.Helper()
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: service, Revision: revision})
	if err := s.d.bind(ctx, container.Target{Scope: "env_shop", Service: service, Number: number}, id, "image", nil); err != nil {
		t.Fatal(err)
	}
}

// N1: a container unbound and bound again to a service the drain didn't
// select, between two samples, is that service's from the next sample: its
// figures never go out under the service it was bound to before.
func TestDrainReboundContainerLeavesTheService(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	m := metricsRunFor(s)
	sample := sampling.Sample{Stats: &v.ServerStats{Containers: []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}}}, Wall: s.base}
	if out := m.sample(sample); len(out.Replicas) != 1 {
		t.Fatal("expected the bound replica", out.Replicas)
	}
	s.d.unbind(id)
	s.bindAs(t, id, "svc_other", 1, 1)
	sample.Stats.Containers[0].MemoryBytes = 9876
	for _, r := range m.sample(sample).Replicas {
		if r.Memory == 9876 {
			t.Fatalf("another service's memory went out under %s", r.Service.Name)
		}
	}
}

// N2: rapid replacements, each a new replica number as a rollout makes,
// leave the drain sending once they're over: the series that left are let
// go even while there's no room for more.
func TestDrainRecoversAfterRapidReplacements(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics, drain.SourceLogs)
	need := drain.NeedOf(drain.Inventory{Replicas: []int{1}}, s.g.Spec.GetSources())
	s.d.share = need.Bytes()
	s.usage = []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}}
	stop := s.start(t)
	defer stop()
	at := 0
	tick := func() {
		s.at(t, s.base.Add(time.Duration(at)*10*time.Second))
		at++
	}
	for range 7 {
		tick()
	}
	for i := 2; i <= 4; i++ {
		next := fmt.Sprintf("c%d%s", i, id[2:])
		s.bindAs(t, next, "svc_api", i, i)
		s.usage = []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}, {ContainerId: next, MemoryBytes: 1}}
		tick()
		s.d.unbind(id)
		id = next
		s.usage = []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}}
		tick()
	}
	for range 24 {
		tick()
	}
	// The last minute sent is the steady state again: the newest replica
	// alone, and its service's health, which a short sample leaves out.
	instance := drain.Instance(s.g.Spec.GetReplicaKey(), "svc_api", "srv_one", 4)
	// The minutes it had no room for went out short, which it says for a
	// while; what it sends now is whole.
	s.waitState(t, func(st *v.DrainMetrics) bool { return st.GetLastMinute() >= s.base.Add(4*time.Minute).Unix() })
	got := s.waitSent(t, 1)
	var replica, health bool
	for _, rm := range got[len(got)-1].GetResourceMetrics() {
		id := resourceOf(rm)["service.instance.id"]
		if id != "" && id != instance {
			t.Fatalf("a replaced replica still went out: %s", s.state())
		}
		replica = replica || id == instance
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				health = health || m.GetName() == "dockwell.service.replicas"
			}
		}
	}
	if !replica || !health {
		t.Fatalf("the drain didn't recover: replica %v, health %v, %s", replica, health, s.state())
	}
}

// N3: however many bindings the server keeps, a sample keeps no more than
// it charges.
func TestDrainManyBindingsStayWithinTheCharge(t *testing.T) {
	if testing.Short() {
		t.Skip("measures the heap")
	}
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	for i := range 1025 {
		s.bindAs(t, fmt.Sprintf("many%060d", i), "svc_api", i+2, 1)
	}
	m := metricsRunFor(s)
	sample := sampling.Sample{Stats: &v.ServerStats{}, Wall: s.base}
	// What a sample keeps, at steady state: the least over several, each
	// measured from a collected heap, as the test binary's own goroutines
	// allocate beside it.
	kept := int64(math.MaxInt64)
	for range 5 {
		m.sample(sample)
		runtime.GC()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out := m.sample(sample)
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&after)
		kept = min(kept, int64(after.HeapAlloc)-int64(before.HeapAlloc))
		runtime.KeepAlive(out)
	}
	if kept > int64(m.allow.Used()) {
		t.Fatalf("a sample over 1,026 bindings keeps %d bytes, charged %d", kept, m.allow.Used())
	}
	t.Logf("a sample over 1,026 bindings keeps %d bytes, charged %d", kept, m.allow.Used())
	runtime.KeepAlive(m)
}

// N5: a renewal stopped at any of its writes leaves grants that load: the
// ones before it or the ones after it, never none.
func TestDrainInterruptedRenewalKeepsItsGrants(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	d := s.d
	snap := drainSnapshot{Grants: []drain.Grant{s.g}, Expires: time.Now().Add(time.Hour).Unix()}
	if err := d.saveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	defer func() { stopSnapshotWrite = nil }()
	for stopAt := 1; ; stopAt++ {
		n := 0
		stopSnapshotWrite = func() bool { n++; return n == stopAt }
		err := d.saveSnapshot(snap)
		stopSnapshotWrite = nil
		var got drainSnapshot
		if err := d.loadSnapshot(&got); err != nil || len(got.Grants) != 1 {
			t.Fatalf("a renewal stopped at write %d left %d grants: %v", stopAt, len(got.Grants), err)
		}
		if err == nil {
			return
		}
	}
}
