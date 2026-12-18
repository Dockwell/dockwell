// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unsafe"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/drain"
)

// P1: a sample taken while a container was another service's isn't this
// service's when it's folded after the container was bound again.
func TestDrainQueuedSampleDoesntCrossARebind(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	id := "rebound" + fmt.Sprintf("%057d", 1)
	s.bindAs(t, id, "svc_other", 1, 1)
	m := metricsRunFor(s)
	samples, stop := s.loop.Read()
	defer stop()
	s.loop.Publish(sampling.Sample{Stats: &v.ServerStats{Containers: []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 9876}}}, Wall: s.base})
	s.d.unbind(id)
	s.bindAs(t, id, "svc_api", 2, 1)
	for _, r := range m.sample(<-samples).Replicas {
		if r.Memory == 9876 {
			t.Fatalf("%s's figures went out under %s", "svc_other", r.Service.Name)
		}
	}
}

// P2: with no room for any series, a closed minute holds no group, and
// sending it neither panics nor says the drain sends.
func TestDrainNoSeriesFitting(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	s.d.share = 8<<10 + 200
	s.usage = []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}}
	stop := s.start(t)
	defer stop()
	for i := range 14 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	s.waitState(t, func(st *v.DrainMetrics) bool { return st.GetCode() == "limit" })
	time.Sleep(100 * time.Millisecond)
	if st := s.state(); st.GetCode() != "limit" {
		t.Fatal(st)
	}
}

// P3: a binding file past its bound isn't read at all.
func TestDrainOversizedBindingIsntRead(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	big := filepath.Join(s.d.dir, "bindings", "big"+fmt.Sprintf("%061d", 1))
	if err := os.WriteFile(big, make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	m := metricsRunFor(s)
	sample := sampling.Sample{Stats: &v.ServerStats{}, Wall: s.base}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	m.sample(sample)
	runtime.ReadMemStats(&after)
	if read := after.TotalAlloc - before.TotalAlloc; read > 1<<20 {
		t.Fatalf("a sample read %d bytes for an 8 MiB binding", read)
	}
}

// P4: the health a sample keeps for its services is within its charge.
func TestDrainHealthStorageIsCharged(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	m := metricsRunFor(s)
	m.allow.Cap = 1 << 30
	for i := range 1025 {
		id := fmt.Sprint("svc_", i)
		m.services[id] = &drain.Service{ID: id, Name: id}
	}
	out := m.sample(sampling.Sample{Stats: &v.ServerStats{}, Wall: s.base})
	if kept := cap(out.Health) * int(unsafe.Sizeof(drain.Health{})); kept > m.held {
		t.Fatalf("%d services' health keeps %d bytes, charged %d", len(m.services), kept, m.held)
	}
}

// P5: an install that fails keeps the grants on disk the new set still
// holds, so a restart while offline sends them.
func TestDrainFailedInstallKeepsUnchangedGrants(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	d := s.d
	snap := drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{s.g}}
	if err := d.install(snap); err != nil {
		t.Fatal(err)
	}
	stopSnapshotWrite = func() bool { return true }
	err := d.install(snap)
	stopSnapshotWrite = nil
	if err == nil {
		t.Fatal("the write didn't stop")
	}
	var got drainSnapshot
	if err := d.loadSnapshot(&got); err != nil || len(got.Grants) != 1 {
		t.Fatalf("a failed install left %d grants: %v", len(got.Grants), err)
	}
}

// P7: a binding that can't be read leaves health out, which would read as
// fewer replicas, and the drain says why.
func TestDrainUnreadableBindingLeavesHealthOut(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	second := "second" + id[6:]
	s.bindAs(t, second, "svc_api", 2, 1)
	if err := os.WriteFile(filepath.Join(s.d.dir, "bindings", second), []byte("truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := s.d.health.(*fakeHealth)
	h.instances = append(h.instances, &v.InstanceHealth{ContainerId: second, State: v.HealthState_HEALTH_STATE_HEALTHY})
	s.usage = []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}, {ContainerId: second, MemoryBytes: 1}}
	stop := s.start(t)
	defer stop()
	for i := range 14 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	got := s.waitSent(t, 1)
	for _, rm := range got[len(got)-1].GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, mt := range sm.GetMetrics() {
				if mt.GetName() == "dockwell.service.replicas" {
					t.Fatalf("health went out with a binding unread: %s", s.state())
				}
			}
		}
	}
	s.waitState(t, func(st *v.DrainMetrics) bool { return st.GetCode() != "sending" })
}

// P6: an admitted plan sends every selected service's whole health, with
// stale bindings beside the running replicas.
func TestDrainAdmittedPlanSendsEveryServicesHealth(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	m := metricsRunFor(s)
	m.services = map[string]*drain.Service{}
	var usage []*v.ContainerUsage
	inv := drain.Inventory{}
	for i := range drain.MaxServices {
		svc := fmt.Sprintf("svc_%02d", i)
		m.services[svc] = &drain.Service{ID: svc, Name: svc}
		inv.Replicas = append(inv.Replicas, 2)
		for n := 1; n <= 2; n++ {
			id := fmt.Sprintf("run%02d%d%058d", i, n, 0)
			s.bindAs(t, id, svc, n, 1)
			usage = append(usage, &v.ContainerUsage{ContainerId: id, MemoryBytes: 1})
		}
	}
	for i := range 1025 - 2*drain.MaxServices {
		s.bindAs(t, fmt.Sprintf("stale%059d", i), fmt.Sprintf("svc_%02d", i%drain.MaxServices), 3+i, 1)
	}
	shapes := []drain.Shape{drain.ShapeOf(s.g.Spec, s.g.Connection)}
	need := drain.NeedOf(inv, s.g.Spec.GetSources())
	if misfit, _, _ := drain.Admit(shapes, []drain.Need{need}); misfit != drain.Fits {
		t.Fatal("plan refused", misfit)
	}
	// The share as admitted at the edge: exactly what the plan needs.
	m.allow.Cap = need.Bytes()
	m.folder.Budget = &m.allow
	var closed *drain.Minute
	for i := range 8 {
		sample := sampling.Sample{Stats: &v.ServerStats{Containers: usage}, Wall: s.base.Add(time.Duration(i) * 10 * time.Second), Mono: time.Duration(i) * 10 * time.Second, Every: 10 * time.Second}
		if c := m.folder.Add(m.sample(sample)); c != nil {
			closed = c
		}
	}
	if closed == nil {
		t.Fatal("no minute closed")
	}
	per := map[string]int{}
	for _, g := range closed.Groups {
		for _, p := range g.Points {
			if p.Name == "dockwell.service.replicas" {
				per[g.Resource.Service.ID]++
			}
		}
	}
	if len(per) != drain.MaxServices {
		t.Fatalf("health for %d of %d services", len(per), drain.MaxServices)
	}
	for svc, n := range per {
		if n != 4 {
			t.Fatalf("%s sent %d of its 4 health states", svc, n)
		}
	}
}

// P5: an install that takes a grant away and fails doesn't bring it back.
func TestDrainFailedRevokingInstallKeepsNothingRevoked(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	d := s.d
	other := s.g
	other.ID = "drn_other"
	if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{s.g, other}}); err != nil {
		t.Fatal(err)
	}
	stopSnapshotWrite = func() bool { return true }
	err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{s.g}})
	stopSnapshotWrite = nil
	if err == nil {
		t.Fatal("the write didn't stop")
	}
	// Every write failing, the grants it kept can't be written without the
	// one it took away: none stay on disk, failing closed, until the
	// control plane sends them again.
	var got drainSnapshot
	if err := d.loadSnapshot(&got); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed revocation left %d grants on disk: %v", len(got.Grants), err)
	}
}
