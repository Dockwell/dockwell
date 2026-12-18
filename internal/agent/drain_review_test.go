// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"net/http"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

func drainWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// H1: a drain of metrics alone keeps no log position, so logs enabled later
// start from then, not from when the metrics began.
func TestDrainMetricsAloneKeepNoLogPosition(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.d.export(ctx, s.g, s.sink.Client())
	}()
	drainWait(t, "the metrics never read the loop", func() bool { return s.loop.Readers() > 0 })
	s.at(t, s.base)
	cancel()
	<-done
	if _, err := os.Stat(s.d.path(s.g.ID + ".pos")); !os.IsNotExist(err) {
		t.Fatal("a drain of metrics alone wrote a log position", err)
	}
	if s.d.memory.Used() != 0 {
		t.Fatal("reservations left", s.d.memory.Used())
	}
}

// H2: an agent from before slice 2 reads only the grant file it knows, which
// holds the grants it sends as meant: a drain of metrics, or one over gRPC,
// isn't in it.
func TestDrainSliceOneAgentReadsOnlyWhatItCanSend(t *testing.T) {
	d, _, logs := exportFixture(t)
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	metrics := logs
	metrics.ID = "drn_metrics"
	metrics.Spec = &r.DrainSpec{Sources: []string{drain.SourceContainerMetrics}, Allow: logs.Spec.GetAllow()}
	metrics.Connection = &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com/v1/logs"}}
	grpc := logs
	grpc.ID = "drn_grpc"
	grpc.Connection = &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com:4317", Protocol: "grpc"}}
	snap := drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{logs, metrics, grpc}}
	if err := d.saveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	// What slice 1's newDrains reads.
	var old struct {
		Expires int64
		Control []string
		Grants  []drain.Grant
	}
	if err := d.store.OpenLocal(d.path("grant"), "grant", d.server, &old); err != nil || len(old.Grants) != 1 || old.Grants[0].ID != logs.ID {
		t.Fatal(err, old.Grants)
	}
	var now drainSnapshot
	if err := d.loadSnapshot(&now); err != nil || len(now.Grants) != 3 {
		t.Fatal(err, len(now.Grants))
	}
	d.removeSnapshot()
	for _, f := range []string{"grant"} {
		if _, err := os.Stat(d.path(f)); !os.IsNotExist(err) {
			t.Fatal(f, "kept")
		}
	}
}

// H4: what one sample of a server at the bound holds while it's folded is
// within the working memory it charges, and what it reads to get there is
// garbage of at most bindingRead a binding on disk.
func TestDrainMetricsWorkingMemoryIsCharged(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	var usage []*v.ContainerUsage
	for i := range drain.MaxReplicas {
		id := "c" + string(rune('a'+i%26)) + docker.Project("x") + string(rune('A'+i/26))
		id = id[:min(len(id), 64)]
		ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
		if err := s.d.bind(ctx, container.Target{Scope: "env_shop", Service: "api", Number: i + 1}, id, "image", nil); err != nil {
			t.Fatal(err)
		}
		usage = append(usage, &v.ContainerUsage{ContainerId: id, CpuPercent: 10, MemoryBytes: 1, MemoryLimitBytes: 2})
	}
	m := &metricsRun{d: s.d, g: s.g, services: map[string]*drain.Service{"svc_api": {ID: "svc_api", Name: "api"}}}
	m.allow = drain.Allowance{Cap: 1 << 30}
	sample := sampling.Sample{Stats: &v.ServerStats{Containers: usage}, Wall: s.base, Every: 10 * time.Second}
	m.sample(sample)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out := m.sample(sample)
	runtime.ReadMemStats(&after)
	read := after.TotalAlloc - before.TotalAlloc
	runtime.GC()
	runtime.ReadMemStats(&after)
	held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	working := drain.Working(drain.MaxReplicas, 1)
	if m.held != working || len(out.Replicas) != drain.MaxReplicas {
		t.Fatalf("charged %d for %d replicas, want %d", m.held, len(out.Replicas), working)
	}
	if held > int64(working) {
		t.Fatalf("a sample holds %d bytes, charged %d", held, working)
	}
	if files := uint64(drain.MaxReplicas + 1); read > uint64(working)+files*bindingRead {
		t.Fatalf("a sample reads with %d bytes, %d a binding", read, (read-uint64(working))/files)
	}
	t.Logf("held %d of %d charged; read with %d bytes, %d a binding", held, working, read, read/(drain.MaxReplicas+1))
	runtime.KeepAlive(out)
}

// bindingRead bounds the garbage reading one binding makes: its sealed
// file, its plaintext and its decoded fields.
const bindingRead = 4 << 10

// H5: a container's state is its replica's only by the agent's own binding of
// its ID: a hand-made twin with the same labels changes nothing. The metrics
// never read the stream's Report.
func TestDrainMetricsHealthByBinding(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	h := s.d.health.(*fakeHealth)
	h.instances = append(h.instances, &v.InstanceHealth{Project: docker.Project("env_shop"), Service: "api", Number: 1, ContainerId: "twin00000000", State: v.HealthState_HEALTH_STATE_UNHEALTHY})
	m := &metricsRun{d: s.d, g: s.g, services: map[string]*drain.Service{"svc_api": {ID: "svc_api", Name: "api"}}, allow: drain.Allowance{Cap: 1 << 30}}
	out := m.sample(sampling.Sample{Stats: &v.ServerStats{Containers: []*v.ContainerUsage{{ContainerId: id}, {ContainerId: "twin00000000"}}}, Wall: s.base})
	if len(out.Health) != 1 || out.Health[0].Healthy != 1 || out.Health[0].Unhealthy != 0 || len(out.Replicas) != 1 {
		t.Fatal(out.Health, out.Replicas)
	}
	if h.reports.Load() != 0 {
		t.Fatal("the metrics read the stream's report, which resets its pace")
	}
}

// H6: a drain of metrics alone keeps the destination exclusions on disk, so
// an agent restarted while the control plane is away dials with the newest.
func TestDrainMetricsAloneKeepMeshExclusions(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	d := s.d
	d.allowed = nil
	d.updateMesh(&a.MeshDesired{Address: "10.4.0.1"})
	if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Control: []string{"192.0.2.9"}, Grants: []drain.Grant{s.g}}); err != nil {
		t.Fatal(err)
	}
	d.updateMesh(&a.MeshDesired{Address: "10.4.0.2", Peers: []*a.MeshPeer{{Address: "10.4.0.3"}}})
	d.close()
	var restored []string
	if err := d.store.OpenLocal(d.path("mesh"), "mesh", d.server, &restored); err != nil || !slices.Contains(restored, "10.4.0.3") || slices.Contains(restored, "10.4.0.1") {
		t.Fatal(err, restored)
	}
}

// M2: a refused key for metrics stops the drain, its logs too, and only a
// check that sends metrics with that key clears it.
func TestDrainOneStopForAKey(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceLogs, drain.SourceContainerMetrics)
	s.answer.Store(http.StatusUnauthorized)
	stop := s.start(t)
	for i := range 7 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	drainWait(t, "the drain never stopped", func() bool { return s.d.stopped(s.g) })
	stop()
	d := s.d
	d.drainRuntime = &drainRuntime{}
	if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Control: []string{"192.0.2.9"}, Grants: []drain.Grant{s.g}}); err != nil {
		t.Fatal(err)
	}
	d.checked(s.g.Connection, &a.DrainCheckResult{Passed: true}, true, false)
	if !d.stopped(s.g) {
		t.Fatal("a check of logs alone cleared a stop the metrics' key made")
	}
	d.checked(s.g.Connection, &a.DrainCheckResult{Passed: true}, true, true)
	if d.stopped(s.g) {
		t.Fatal("a check of both didn't clear it")
	}
	d.close()
}

// M3: a partial success counts exactly what was rejected, and a minute none of
// whose points were accepted isn't the last accepted.
func TestDrainMetricsReceiptCounts(t *testing.T) {
	weights := []int{30, 30, 16, 2}
	got := shares(weights, 9)
	sum, sent := 0, 0
	for i, n := range got {
		if n > weights[i] {
			t.Fatal(got)
		}
		sum += n
		sent += weights[i] - n
	}
	if sum != 9 || sent != 69 {
		t.Fatal(got, sum, sent)
	}
	if got := shares([]int{1, 1}, 5); got[0]+got[1] != 2 {
		t.Fatal(got)
	}
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	m := &metricsRun{d: s.d, g: s.g, path: metricsPath(s.d, s.g.ID)}
	if err := os.MkdirAll(s.d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = m.p.load(m.path, 0)
	minute := &drain.Minute{At: 600, Groups: []drain.Group{{}}}
	m.buf.Minutes = []*drain.Minute{minute}
	m.refs = []metricGroup{{minute: 600, group: 0, source: drain.SourceContainerMetrics, weight: 4}}
	m.account(0, 1, 4)
	m.settle(1)
	if m.p.Last != 0 || m.p.Through != 600 || m.p.Rejected[drain.SourceContainerMetrics] != 4 {
		t.Fatal(m.p)
	}
}

// M5: metrics turned off and on again, even while this server was away,
// start afresh: the time they were off isn't counted lost.
func TestDrainMetricsOffAndOnAgainLoseNothing(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	s.g.Spec.MetricsRevision = 3
	stop := s.start(t)
	for i := range 8 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	s.waitState(t, func(st *v.DrainMetrics) bool { return st.GetLastMinute() == s.base.Unix() })
	stop()
	// A logs-only interval the agent may or may not have seen, then metrics
	// again with a new run.
	s.g.Spec.MetricsRevision = 9
	stop = s.start(t)
	defer stop()
	s.at(t, s.base.Add(40*time.Minute))
	if st := s.state(); st.GetLostMinutes() != 0 {
		t.Fatal("the minutes metrics were off were counted lost", st)
	}
}

// The metrics sender may wait for the batch while the logs return holding it:
// release lets the batch go before waiting for the sender.
func TestDrainReleaseLetsTheSenderFinish(t *testing.T) {
	var shared sync.Mutex
	shared.Lock()
	held := true
	waiting := make(chan struct{})
	stop := beside(t.Context(), func(context.Context) {
		close(waiting)
		shared.Lock()
		defer shared.Unlock()
	})
	<-waiting
	done := make(chan struct{})
	go func() {
		release(&shared, &held, stop)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stopping the metrics waited on the batch the logs held")
	}
}
