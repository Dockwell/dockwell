// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/collect"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

func TestDrainReadsOnlySelectedAndSampledBindings(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	other := "other" + id[5:]
	s.bindAs(t, other, "svc_other", 1, 1)
	m := metricsRunFor(s)
	sample := sampling.Sample{Wall: s.base}
	m.sample(sample)
	if err := os.WriteFile(filepath.Join(s.d.dir, "bindings", other), []byte("truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := m.sample(sample); len(out.Health) != 1 || m.read != "" {
		t.Fatalf("an unrelated binding affected health: %+v, code %q", out.Health, m.read)
	}
	sample.Stats = &v.ServerStats{Containers: []*v.ContainerUsage{{ContainerId: other}}}
	if out := m.sample(sample); len(out.Health) != 0 || m.read != "unbound" {
		t.Fatalf("an unreadable sampled container was missed: %+v, code %q", out.Health, m.read)
	}
}

func TestDrainBindingIndexRebuildsAndTracksWrites(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	s.d = &drainManager{dir: s.d.dir, store: s.d.store, server: s.d.server, run: "restarted"}
	m := metricsRunFor(s)
	sample := sampling.Sample{Wall: s.base}
	check := func(want int) {
		t.Helper()
		out := m.sample(sample)
		if len(out.Health) != 1 || out.Health[0].Stopped != want {
			t.Fatalf("health = %+v, want %d stopped", out.Health, want)
		}
	}
	check(1)
	s.bindAs(t, id, "svc_other", 1, 2)
	check(0)
	s.bind(t, id, 3)
	check(1)

	// An index past its bound still reads a complete file inventory.
	long := strings.Repeat("z", maxBindingIDBytes+1)
	s.bindAs(t, long, "svc_api", 2, 1)
	check(2)
	if !s.d.bindingIndexFull || s.d.bindingIndex != nil {
		t.Fatal("the oversized inventory was retained")
	}
	s.d.unbind(long)
	check(1)
	s.d.unbind(id)
	check(0)
	if len(s.d.bindingIndex) != 0 || s.d.bindingIndexFull {
		t.Fatal("the index did not recover after removing bindings")
	}
}

func TestDrainCountsTheNewestStoppedReplicaOnce(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	s.d.health = nil
	s.bind(t, "newer"+id[5:], 2)
	m := metricsRunFor(s)
	for _, old := range []v.HealthState{v.HealthState_HEALTH_STATE_NOT_RUNNING, v.HealthState_HEALTH_STATE_HEALTHY} {
		t.Run(old.String(), func(t *testing.T) {
			// The monitor can still have health for the old revision.
			s.d.health = &fakeHealth{instances: []*v.InstanceHealth{{ContainerId: id, State: old}}}
			out := m.sample(sampling.Sample{Wall: s.base})
			if len(out.Health) != 1 || out.Health[0].Stopped != 1 || out.Health[0].Healthy != 0 {
				t.Fatalf("health = %+v, want one stopped replica from revision 2", out.Health)
			}
		})
	}
}

func TestDrainSkipsCPUWithoutAPreviousReading(t *testing.T) {
	d := &drainManager{run: "current"}
	m := metricsRun{d: d}
	u := &v.ContainerUsage{ContainerId: "replica"}
	s := sampling.Sample{
		Stamp: 8, PreviousStamp: 6, Every: 10 * time.Second,
		ContainerCPU: map[string]collect.CPUReading{"replica": {At: 20 * time.Second, Usec: 2000}},
	}
	t.Run("after agent restart", func(t *testing.T) {
		b := drainBinding{Container: "replica", Run: "earlier", CPU: &collect.CPUReading{At: 10 * time.Second, Usec: 1000}}
		if cpu, ok := m.replicaCPU(s, u, &b); ok || cpu != 0 {
			t.Fatalf("CPU = %v, present = %t after restart, want no point", cpu, ok)
		}
	})
	t.Run("after returning to the tracked set", func(t *testing.T) {
		b := drainBinding{Container: "replica", Run: d.run, Written: 1}
		if cpu, ok := m.replicaCPU(s, u, &b); ok || cpu != 0 {
			t.Fatalf("CPU = %v, present = %t with no previous reading, want no point", cpu, ok)
		}
	})
	t.Run("measured zero", func(t *testing.T) {
		b := drainBinding{Container: "replica", Run: "earlier"}
		s.ContainerCPU["replica"] = collect.CPUReading{HasPrevious: true}
		if cpu, ok := m.replicaCPU(s, u, &b); !ok || cpu != 0 {
			t.Fatalf("CPU = %v, present = %t for a measured zero, want a zero point", cpu, ok)
		}
	})
}

func TestDrainSkipsCPUForAShortRebindInterval(t *testing.T) {
	d := &drainManager{run: "current"}
	m := metricsRun{d: d}
	u := &v.ContainerUsage{ContainerId: "replica", CpuPercent: 80}
	b := drainBinding{Container: "replica", Run: d.run, Written: 3, CPU: &collect.CPUReading{At: 10 * time.Second, Usec: 1000, Inode: 1}}
	s := sampling.Sample{Stamp: 6, PreviousStamp: 4, Every: 10 * time.Second, ContainerCPU: map[string]collect.CPUReading{}}
	s.ContainerCPU["replica"] = collect.CPUReading{At: b.CPU.At + time.Millisecond, Usec: 2000, Inode: 1, HasPrevious: true}
	if cpu, ok := m.replicaCPU(s, u, &b); ok || cpu != 0 {
		t.Errorf("CPU = %v, present = %t after one millisecond, want no point", cpu, ok)
	}
	s.ContainerCPU["replica"] = collect.CPUReading{At: b.CPU.At + s.Every/4, Usec: 2000, Inode: 1, HasPrevious: true}
	if cpu, ok := m.replicaCPU(s, u, &b); !ok || cpu != 0.0004 {
		t.Errorf("CPU = %v, present = %t at one quarter of the sample period, want 0.0004", cpu, ok)
	}
}

func TestDrainFirstCPUPointAfterStartingOrRebinding(t *testing.T) {
	fixture, _, g := exportFixture(t)
	id := strings.Repeat("a", 64)
	dir := "docker/" + id
	cgroups := fstest.MapFS{
		dir + "/memory.current": {Data: []byte("1024")},
		dir + "/cpu.stat":       {Data: []byte("usage_usec 1000000000\n")},
	}
	c := &collect.Collector{Root: fstest.MapFS{}, Cgroups: cgroups, Containers: func() []string { return []string{id} }}
	loop := sampling.New(c)
	runtime := &container.Docker{}
	d := newDrains(t.Context(), Config{
		Dir: fixture.dir, Desired: fixture.store, Docker: fixture.docker, Collector: c, samples: loop,
		RunControl: runtime, Identity: &enroll.Identity{ServerID: fixture.server},
	})
	t.Cleanup(d.close)
	s := &metricsStand{d: d, g: g}
	g.Spec.Sources = []string{drain.SourceContainerMetrics}

	loop.Pace(time.Hour)
	samples, stopReading := loop.Read()
	defer stopReading()
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.Run(t.Context())
	}()
	t.Cleanup(func() { <-done })
	m := metricsRunFor(s)
	next := func(t *testing.T) drain.Sample {
		t.Helper()
		loop.Now()
		select {
		case sample := <-samples:
			// The test drives the loop on demand. Model a full sampling
			// interval without waiting on wall time.
			sample.Every = sampling.Idle
			if reading, ok := sample.ContainerCPU[id]; ok {
				reading.At += sample.Every
				sample.ContainerCPU = map[string]collect.CPUReading{id: reading}
			}
			return m.sample(sample)
		case <-time.After(3 * time.Second):
			t.Fatal("the sampling loop did not publish")
			return drain.Sample{}
		}
	}
	checkCPU := func(t *testing.T) {
		t.Helper()
		out := next(t)
		if len(out.Replicas) != 1 || out.Replicas[0].NoRate || out.Replicas[0].CPU <= 0 {
			t.Fatalf("replicas = %+v, want a CPU point from the binding's new interval", out.Replicas)
		}
	}
	// Keep the same drain and collector through the rebind.
	for i, name := range []string{"first sample", "after rebind"} {
		t.Run(name, func(t *testing.T) {
			s.bind(t, id, i+1)
			cgroups[dir+"/cpu.stat"].Data = fmt.Appendf(nil, "usage_usec %d\n", 1000000000+i*2000+2000)
			checkCPU(t)
		})
	}
	t.Run("created before its cgroup exists", func(t *testing.T) {
		d.unbind(id)
		id = strings.Repeat("b", 64)
		dir = "docker/" + id
		ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 3})
		if err := runtime.Bind(ctx, container.Target{Scope: "env_shop", Service: "api"}, id, "image", nil, true); err != nil {
			t.Fatal(err)
		}
		if out := next(t); len(out.Replicas) != 0 {
			t.Fatalf("replicas = %+v before the container starts", out.Replicas)
		}
		cgroups[dir+"/memory.current"] = &fstest.MapFile{Data: []byte("1024")}
		cgroups[dir+"/cpu.stat"] = &fstest.MapFile{Data: []byte("usage_usec 2000\n")}
		checkCPU(t)
	})
}

func BenchmarkDrainSample1000Bindings(b *testing.B) {
	d, _, g := exportFixture(b)
	d.run = "benchmark"
	g.Spec.Sources = []string{drain.SourceContainerMetrics}
	m := metricsRunFor(&metricsStand{d: d, g: g})
	var usage []*v.ContainerUsage
	for i := range 1000 {
		id := fmt.Sprintf("%064x", i)
		service := "svc_other"
		if i < 10 {
			service = "svc_api"
		}
		ctx := resource.WithDeploy(b.Context(), resource.Deploy{ResourceID: service})
		if err := d.bind(ctx, container.Target{Number: i + 1}, id, "image", nil); err != nil {
			b.Fatal(err)
		}
		if i < 5 {
			usage = append(usage, &v.ContainerUsage{ContainerId: id, CpuPercent: 20, MemoryBytes: 1024})
		}
	}
	sample := sampling.Sample{Stats: &v.ServerStats{Containers: usage}, Stamp: d.stamp()}
	if out := m.sample(sample); len(out.Replicas) != 5 || len(out.Health) != 1 || out.Health[0].Stopped != 5 {
		b.Fatalf("unexpected sample: %d running, health %+v", len(out.Replicas), out.Health)
	}
	cpu := func() time.Duration {
		var r syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &r); err != nil {
			b.Fatal(err)
		}
		return time.Duration(r.Utime.Nano() + r.Stime.Nano())
	}
	before := cpu()
	for b.Loop() {
		m.sample(sample)
	}
	b.ReportMetric(float64(cpu()-before)/float64(b.N), "cpu-ns/op")
}
