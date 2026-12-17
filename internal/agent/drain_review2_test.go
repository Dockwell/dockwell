// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"os"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/drain"
)

// R1: an agent from before slice 2 that removes or rewrites its grant, as it
// does on a forget or a renewal, leaves nothing it revoked. The newer agent,
// upgraded while offline, must not restore what grant no longer holds.
func TestDrainRevokedGrantStaysRevokedAfterUpgrade(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	d := s.d
	if err := d.saveSnapshot(drainSnapshot{Grants: []drain.Grant{s.g}, Expires: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	// Slice 1's empty replacement removes only grant.
	if err := os.Remove(d.path("grant")); err != nil {
		t.Fatal(err)
	}
	var got drainSnapshot
	if d.loadSnapshot(&got) == nil && len(got.Grants) > 0 && got.Expires > time.Now().Unix() {
		t.Fatalf("revoked grant %v restored on offline upgrade", got.Grants[0].Spec.GetSources())
	}
	// Slice 1 writing a grant of its own, logs alone, is what holds.
	logs := s.g
	logs.Spec = &r.DrainSpec{Sources: []string{drain.SourceLogs}, Allow: s.g.Spec.GetAllow()}
	logs.Connection = &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://logs.example.com"}}
	if err := d.saveSnapshot(drainSnapshot{Grants: []drain.Grant{s.g}, Expires: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := d.store.SealLocal(d.path("grant"), "grant", d.server, drainSnapshot{Grants: []drain.Grant{logs}, Expires: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := d.loadSnapshot(&got); err != nil || len(got.Grants) != 1 || !drain.Logs(got.Grants[0].Spec.GetSources()) || drain.Metrics(got.Grants[0].Spec.GetSources()) {
		t.Fatalf("what slice 1 wrote didn't hold: %v %v", err, got.Grants)
	}
}

func metricsRunFor(s *metricsStand) *metricsRun {
	return &metricsRun{d: s.d, g: s.g, services: map[string]*drain.Service{"svc_api": {ID: "svc_api", Name: "api"}}, allow: drain.Allowance{Cap: 21664}}
}

// R3: each deploy's new container replaces the old one's binding, so a
// replica replaced many times keeps one binding and keeps its metrics.
func TestDrainReplacedContainersReleaseTheirBindings(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	m := metricsRunFor(s)
	for i := range 50 {
		if i > 0 {
			s.d.unbind(id)
			id = "repl" + string(rune('A'+i))
			s.bind(t, id, i+1)
		}
		out := m.sample(sampling.Sample{Stats: &v.ServerStats{Containers: []*v.ContainerUsage{{ContainerId: id}}}, Wall: s.base})
		if len(out.Replicas) == 0 {
			t.Fatalf("replacement %d silently dropped, used %d", i, m.allow.Used())
		}
	}
	if m.held != drain.Working(1, 1) {
		t.Fatalf("held %d for one active container", m.held)
	}
}

// R4: containers the drain didn't select cost it nothing, so a plan that
// fits sends.
func TestDrainUnselectedContainersCostNothing(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics, drain.SourceLogs)
	shapes := []drain.Shape{{Logs: true, Metrics: true, GRPC: true}, {Logs: true, Metrics: true, GRPC: true}}
	need := drain.NeedOf(drain.Inventory{Replicas: []int{1}}, s.g.Spec.GetSources())
	if misfit, _, _ := drain.Admit(shapes, []drain.Need{need, need}); misfit != drain.Fits {
		t.Fatal("plan rejected", misfit)
	}
	s.d.share = drain.Share(shapes)
	s.usage = []*v.ContainerUsage{{ContainerId: id, MemoryLimitBytes: 1}}
	for i := range 39 {
		s.usage = append(s.usage, &v.ContainerUsage{ContainerId: "other" + string(rune('A'+i))})
	}
	stop := s.start(t)
	defer stop()
	for i := range 14 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	s.waitSent(t, 1)
	s.waitState(t, func(st *v.DrainMetrics) bool { return st.GetSent() > 0 && st.GetCode() == "sending" })
}

// R7: a removed binding stops its container's metrics at the next sample.
func TestDrainRemovedBindingStopsItsMetrics(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	m := metricsRunFor(s)
	sample := sampling.Sample{Stats: &v.ServerStats{Containers: []*v.ContainerUsage{{ContainerId: id}}}, Wall: s.base}
	if len(m.sample(sample).Replicas) != 1 {
		t.Fatal("expected bound replica")
	}
	s.d.unbind(id)
	if len(m.sample(sample).Replicas) > 0 {
		t.Fatal("still sampled after removing binding")
	}
}

// R8: a bound replica with no running container counts as stopped, as the
// panel's replica counts say.
func TestDrainBoundReplicaWithoutContainerIsStopped(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	s.d.health = &fakeHealth{}
	m := metricsRunFor(s)
	out := m.sample(sampling.Sample{Stats: &v.ServerStats{}, Wall: s.base})
	if len(out.Health) != 1 || out.Health[0].Stopped != 1 {
		t.Fatalf("bound but no running container, got %+v", out.Health)
	}
}
