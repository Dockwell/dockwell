// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

type fakeHealth struct {
	instances []*v.InstanceHealth
	reports   atomic.Int32
}

func (f *fakeHealth) Report() []*v.InstanceHealth { f.reports.Add(1); return f.instances }

// State is by container ID, as the monitor's is.
func (f *fakeHealth) State(id string) (v.HealthState, bool) {
	for _, i := range f.instances {
		if i.GetContainerId() == id {
			return i.GetState(), true
		}
	}
	return v.HealthState_HEALTH_STATE_UNSPECIFIED, false
}
func (f *fakeHealth) ScannedAt() time.Time                   { return time.Now() }
func (f *fakeHealth) DockerUnreadableSince() time.Time       { return time.Time{} }
func (f *fakeHealth) Changed() <-chan struct{}               { return nil }
func (f *fakeHealth) LastRunning(string) (time.Time, uint64) { return time.Time{}, 0 }

type metricsStand struct {
	d        *drainManager
	g        drain.Grant
	loop     *sampling.Loop
	mu       sync.Mutex
	received []*metrics.MetricsData
	sink     *httptest.Server
	base     time.Time
	mono     time.Duration
	usage    []*v.ContainerUsage
	// answer, when set, is the status the sink answers every request with.
	answer atomic.Int32
}

func newMetricsStand(t *testing.T, sources ...string) (*metricsStand, string) {
	t.Helper()
	d, eng, g := exportFixture(t)
	s := &metricsStand{d: d, g: g, loop: sampling.New(nil), base: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	s.sink = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if code := s.answer.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		if req.URL.Path != "/v1/metrics" {
			t.Errorf("metrics went to %s", req.URL.Path)
		}
		z, err := gzip.NewReader(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		body, _ := io.ReadAll(z)
		var m metrics.MetricsData
		if err := proto.Unmarshal(body, &m); err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		s.received = append(s.received, &m)
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.sink.Close)
	g.Spec.Sources = sources
	g.Spec.ReplicaKey = []byte("the drain's own key")
	g.Spec.Allow[0].ProjectName, g.Spec.Allow[0].EnvironmentName = "shop", "production"
	g.Connection = &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: s.sink.URL + "/v1/logs"}}
	s.g = g
	d.samples = s.loop
	s.loop.StampWith(d.stamp)
	d.share = drain.Share([]drain.Shape{drain.ShapeOf(g.Spec, g.Connection)})
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	c := eng.AddContainer(docker.Container{Name: "api"})
	d.health = &fakeHealth{instances: []*v.InstanceHealth{{Project: docker.Project("env_shop"), Service: "api", Number: 1, ContainerId: c.ID, State: v.HealthState_HEALTH_STATE_HEALTHY}}}
	s.bind(t, c.ID, 1)
	return s, c.ID
}

func (s *metricsStand) bind(t *testing.T, id string, revision int) {
	t.Helper()
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: revision})
	if err := s.d.bind(ctx, container.Target{Scope: "env_shop", Service: "api", Number: 1}, id, "image", nil); err != nil {
		t.Fatal(err)
	}
}

// start runs the drain's metrics as its worker does, until stop.
func (s *metricsStand) start(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	b := drain.NewBatch(&s.d.memory, false)
	var lock sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		sender := drain.Sender{Spec: s.g.Connection, Client: s.sink.Client(), Zip: &s.d.zip}
		s.d.exportMetrics(ctx, s.g, &sender, b, &lock, s.base.Add(-time.Hour).UnixNano(), cancel)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for s.loop.Readers() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the drain never read the loop")
		}
		time.Sleep(time.Millisecond)
	}
	return func() {
		cancel()
		<-done
		b.Close()
	}
}

// at publishes a sample at a wall time and waits for the drain to take it.
func (s *metricsStand) at(t *testing.T, wall time.Time) {
	t.Helper()
	s.d.mu.Lock()
	before := s.d.metrics[s.g.ID]
	s.d.mu.Unlock()
	s.mono += 10 * time.Second
	st := &v.ServerStats{
		CpuPercent: 20, MemoryTotalBytes: 1000, MemoryUsedBytes: 250, Uptime: durationpb.New(time.Hour), Containers: s.usage,
		Disks: []*v.DiskUsage{{MountPoint: "/", SizeBytes: 100, UsedBytes: 50}}, NetworkIo: []*v.NetworkIOStats{{Interface: "eth0", RxBytes: 5, TxBytes: 6}},
	}
	s.loop.Publish(sampling.Sample{Stats: st, Wall: wall, Mono: s.mono, Every: 10 * time.Second, Devices: map[string]string{"/": "/dev/vda1"}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.d.mu.Lock()
		now := s.d.metrics[s.g.ID]
		s.d.mu.Unlock()
		if now != before {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the drain didn't take the sample")
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *metricsStand) state() *v.DrainMetrics {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()
	return proto.CloneOf(s.d.metrics[s.g.ID])
}

func (s *metricsStand) waitSent(t *testing.T, n int) []*metrics.MetricsData {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		got := slices.Clone(s.received)
		s.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests, want %d", len(got), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *metricsStand) waitState(t *testing.T, ok func(*v.DrainMetrics) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok(s.state()) {
		if time.Now().After(deadline) {
			t.Fatal(s.state())
		}
		time.Sleep(time.Millisecond)
	}
}

func resourceOf(rm *metrics.ResourceMetrics) map[string]string {
	out := map[string]string{}
	for _, a := range rm.GetResource().GetAttributes() {
		out[a.GetKey()] = a.GetValue().GetStringValue()
	}
	return out
}

func TestDrainMetricsProjectDrain(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceLogs, drain.SourceContainerMetrics)
	s.usage = []*v.ContainerUsage{{ContainerId: id, CpuPercent: 50, MemoryBytes: 100, MemoryLimitBytes: 200}}
	stop := s.start(t)
	defer stop()
	for i := range 7 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	got := s.waitSent(t, 1)[0]
	instance := drain.Instance(s.g.Spec.GetReplicaKey(), "svc_api", "srv_one", 1)
	var replica, health, host bool
	for _, rm := range got.GetResourceMetrics() {
		res := resourceOf(rm)
		for _, k := range []string{"host.id", "host.arch", "os.type", "container.id", "container.name", "container.image.name", "dockwell.revision"} {
			if _, ok := res[k]; ok {
				t.Fatalf("a project drain sent %s: %v", k, res)
			}
		}
		if res["host.name"] != "" {
			t.Fatal("the fixture's server has no name, so host.name must be empty")
		}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				switch m.GetName() {
				case "container.cpu.usage":
					replica = res["service.instance.id"] == instance && res["service.name"] == "api" && res["service.namespace"] == "shop" && m.GetGauge().GetDataPoints()[0].GetAsDouble() == 0.5
				case "dockwell.service.replicas":
					for _, p := range m.GetGauge().GetDataPoints() {
						if p.GetAttributes()[0].GetValue().GetStringValue() == "healthy" {
							health = p.GetAsDouble() == 1 && res["service.instance.id"] == ""
						}
					}
				case "system.cpu.utilization":
					host = true
				}
			}
		}
	}
	if !replica || !health || host {
		t.Fatalf("replica %v, health %v, host metrics in a project drain %v", replica, health, host)
	}
	s.waitState(t, func(st *v.DrainMetrics) bool {
		return st.GetSent() > 0 && st.GetLastMinute() == s.base.Unix() && st.GetCode() == "sending"
	})
	// A deploy makes a new container for the same replica: its ID stays.
	next := "c2" + id[2:]
	s.bind(t, next, 2)
	s.usage = []*v.ContainerUsage{{ContainerId: next, CpuPercent: 10}}
	for i := 7; i < 13; i++ {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	for _, rm := range s.waitSent(t, 2)[1].GetResourceMetrics() {
		if res := resourceOf(rm); res["service.instance.id"] != "" && res["service.instance.id"] != instance {
			t.Fatal("a deploy changed the replica's ID")
		}
	}
}

func TestDrainMetricsInstallFactsAndCgroups(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics, drain.SourceHostMetrics)
	s.g.Spec.Install = true
	s.d.host = "web-2"
	stop := s.start(t)
	defer stop()
	s.usage = nil
	for i := range 7 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	var fs bool
	for _, rm := range s.waitSent(t, 1)[0].GetResourceMetrics() {
		res := resourceOf(rm)
		if res["host.name"] != "web-2" || res["host.id"] != "srv_one" || res["os.type"] == "" {
			t.Fatal(res)
		}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() == "system.filesystem.usage" {
					fs = m.GetGauge().GetDataPoints()[0].GetAttributes()[0].GetValue().GetStringValue() == "/dev/vda1"
				}
			}
		}
	}
	if !fs {
		t.Fatal("no filesystem usage with its device")
	}
}

func TestDrainMetricsLostOnceAfterRestart(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceHostMetrics)
	stop := s.start(t)
	for i := range 9 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	s.waitSent(t, 1)
	s.waitState(t, func(st *v.DrainMetrics) bool { return st.GetLastMinute() == s.base.Unix() })
	stop()
	// Back 12 minutes later: the minute in memory (10:01) and the ten not
	// sampled (10:02 to 10:11) are lost, counted once.
	stop = s.start(t)
	s.at(t, s.base.Add(12*time.Minute+5*time.Second))
	if st := s.state(); st.GetLostMinutes() != 11 || st.GetCode() != "lost" {
		t.Fatal(st)
	}
	stop()
	stop = s.start(t)
	defer stop()
	s.at(t, s.base.Add(12*time.Minute+25*time.Second))
	if st := s.state(); st.GetLostMinutes() != 11 {
		t.Fatal("counted again after a quick restart", st)
	}
}

func TestDrainMetricsNoCgroup(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	stop := s.start(t)
	defer stop()
	s.usage = nil
	st := &v.ServerStats{ContainersUnread: v.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_NO_CGROUP_V2}
	s.loop.Publish(sampling.Sample{Stats: st, Wall: s.base, Mono: time.Second, Every: 10 * time.Second})
	deadline := time.Now().Add(5 * time.Second)
	for s.state().GetCode() != "no_cgroup" {
		if time.Now().After(deadline) {
			t.Fatal(s.state())
		}
		time.Sleep(time.Millisecond)
	}
}
