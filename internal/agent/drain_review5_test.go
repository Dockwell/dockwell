// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/drain"
)

// fold publishes a sample through the loop, stamped as the loop stamps it,
// and has the run read it, with what changes between the two.
func (s *metricsStand) fold(t *testing.T, m *metricsRun, usage []*v.ContainerUsage, between func()) drain.Sample {
	t.Helper()
	samples, stop := s.loop.Read()
	defer stop()
	s.mono += 10 * time.Second
	s.loop.Publish(sampling.Sample{Stats: &v.ServerStats{Containers: usage}, Wall: s.base.Add(s.mono), Mono: s.mono, Every: 10 * time.Second})
	if between != nil {
		between()
	}
	return m.sample(<-samples)
}

// F1: a running container bound again to another service starts a fresh
// interval: the CPU it used as the other service's never goes out as this
// one's.
func TestDrainRebindStartsAFreshCPUInterval(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	id := "moved" + fmt.Sprintf("%059d", 1)
	s.bindAs(t, id, "svc_other", 1, 1)
	m := metricsRunFor(s)
	busy := []*v.ContainerUsage{{ContainerId: id, CpuPercent: 50, MemoryBytes: 1}}
	s.fold(t, m, busy, nil)
	s.fold(t, m, busy, nil)
	s.d.unbind(id)
	s.bindAs(t, id, "svc_api", 2, 1)
	for _, rp := range s.fold(t, m, busy, nil).Replicas {
		if rp.CPU != 0 {
			t.Fatalf("%s got CPU %v it used as svc_other", rp.Service.Name, rp.CPU)
		}
	}
}

// F2: a minute delivered with part of its health, as while minutes wait for
// a retry, never reads as clean: the drain says so once it's delivered.
func TestDrainShortMinutesAfterARetryAreReported(t *testing.T) {
	// The share as admitted, and with a little room past the plan, as a
	// server's share rarely is exactly what a plan needs.
	for _, slack := range []int{0, 3584, 8 << 10, 16 << 10} {
		t.Run(strconv.Itoa(slack), func(t *testing.T) { shortMinutesAfterARetry(t, slack) })
	}
}

func shortMinutesAfterARetry(t *testing.T, slack int) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	inv := drain.Inventory{Replicas: []int{1}}
	s.usage = []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}}
	for i := range 16 {
		svc := fmt.Sprintf("svc_%02d", i)
		s.g.Spec.Allow = append(s.g.Spec.Allow, &r.DrainAllow{Service: svc, ServiceName: svc, Environment: "env_shop", Servers: []string{"srv_one"}})
		inv.Replicas = append(inv.Replicas, 1)
		c := fmt.Sprintf("run%02d%059d", i, 0)
		s.bindAs(t, c, svc, 1, 1)
		s.usage = append(s.usage, &v.ContainerUsage{ContainerId: c, MemoryBytes: 1})
	}
	s.d.share = drain.NeedOf(inv, s.g.Spec.GetSources()).Bytes() + slack
	s.answer.Store(http.StatusServiceUnavailable)
	stop := s.start(t)
	defer stop()
	at := 0
	for range 6 * 6 {
		s.at(t, s.base.Add(time.Duration(at)*10*time.Second))
		at++
	}
	s.answer.Store(0)
	for range 4 * 6 {
		s.at(t, s.base.Add(time.Duration(at)*10*time.Second))
		at++
	}
	s.waitSent(t, 1)
	// Once what waited went out, the samples fit again.
	for range 2 * 6 {
		s.at(t, s.base.Add(time.Duration(at)*10*time.Second))
		at++
	}
	last := s.base.Add(time.Duration(at-1) * 10 * time.Second).Truncate(time.Minute).Add(-time.Minute).Unix()
	s.waitState(t, func(st *v.DrainMetrics) bool { return st.GetLastMinute() >= last })
	time.Sleep(200 * time.Millisecond)
	s.mu.Lock()
	got := slices.Clone(s.received)
	s.mu.Unlock()
	// Each minute's health points, by its time: a whole minute has each
	// service's four states.
	per := map[uint64]int{}
	for _, md := range got {
		for _, rm := range md.GetResourceMetrics() {
			for _, sm := range rm.GetScopeMetrics() {
				for _, mt := range sm.GetMetrics() {
					for _, p := range mt.GetGauge().GetDataPoints() {
						if _, ok := per[p.GetTimeUnixNano()]; !ok {
							per[p.GetTimeUnixNano()] = 0
						}
						if mt.GetName() == "dockwell.service.replicas" {
							per[p.GetTimeUnixNano()]++
						}
					}
				}
			}
		}
	}
	short := 0
	for _, n := range per {
		if n < 17*4 {
			short++
		}
	}
	if st := s.state(); short > 0 && (st.GetCode() == "sending" || st.GetCode() == "rejected") {
		t.Fatalf("%d minutes went out with part of their health, and the drain says %s", short, st)
	}
}

// F3: a temporary file the binding store left in a crash isn't a binding.
func TestDrainLeftoverTempFileIsntABinding(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	if err := os.WriteFile(filepath.Join(s.d.dir, "bindings", "."+id+".123456"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := metricsRunFor(s)
	out := m.sample(sampling.Sample{Stats: &v.ServerStats{Containers: []*v.ContainerUsage{{ContainerId: id}}}, Wall: s.base})
	if out.Health == nil || m.read == "unbound" {
		t.Fatalf("a leftover temporary file reads as a damaged binding: %q", m.read)
	}
}

// F4: a binding written for another container while a sample waits leaves
// this sample's own containers in.
func TestDrainUnrelatedBindingWritesDontStarveSamples(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	m := metricsRunFor(s)
	n := 0
	out := s.fold(t, m, []*v.ContainerUsage{{ContainerId: id, MemoryBytes: 1}}, func() {
		n++
		s.bindAs(t, fmt.Sprintf("other%059d", n), "svc_other", 1, 1)
	})
	if len(out.Replicas) != 1 || out.Health == nil {
		t.Fatalf("an unrelated binding write dropped the sample: %d replicas", len(out.Replicas))
	}
}

// F5: the service limit and the services' health are container metrics':
// a drain of host metrics, with logs from more services, sends them all.
func TestDrainHostMetricsAloneIgnoreTheServiceLimit(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceHostMetrics, drain.SourceLogs)
	for i := range drain.MaxServices + 1 {
		svc := fmt.Sprintf("svc_%02d", i)
		s.g.Spec.Allow = append(s.g.Spec.Allow, &r.DrainAllow{Service: svc, ServiceName: svc, Environment: "env_shop", Servers: []string{"srv_one"}})
	}
	stop := s.start(t)
	defer stop()
	for i := range 14 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
	}
	s.waitSent(t, 1)
	time.Sleep(100 * time.Millisecond)
	if st := s.state(); st.GetCode() != "sending" {
		t.Fatalf("host metrics alone say %s", st.GetCode())
	}
}

// F6: grants a failed renewal kept on disk still go when they expire.
func TestDrainExpiryAfterAFailedRenewal(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	d := s.d
	snap := drainSnapshot{Expires: time.Now().Add(2 * time.Second).Unix(), Grants: []drain.Grant{s.g}}
	if err := d.install(snap); err != nil {
		t.Fatal(err)
	}
	stopSnapshotWrite = func() bool { return true }
	err := d.install(snap)
	stopSnapshotWrite = nil
	if err == nil {
		t.Fatal("the write didn't stop")
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		if _, err := os.Stat(d.path("grant")); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("expired grants stayed on disk after a failed renewal")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A sample stamped while a binding is being written may have read the old
// binding's figures, so it isn't before the new one; one stamped once the
// write has finished is.
func TestDrainSampleMidBindingWriteIsntBeforeIt(t *testing.T) {
	s, _ := newMetricsStand(t, drain.SourceContainerMetrics)
	d := s.d
	ahead := d.stamp()
	var mid uint64
	var b drainBinding
	if err := d.changeBinding(func() error {
		b.Run, b.Written = d.run, d.bindings.Load()
		mid = d.stamp()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after := d.stamp()
	if d.before(&b, ahead) {
		t.Error("a sample stamped before the write counts as after it")
	}
	if d.before(&b, mid) {
		t.Error("a sample stamped mid-write counts as after it, so the old binding's figures go out as the new one's")
	}
	if !d.before(&b, after) {
		t.Error("a sample stamped after the write doesn't count as after it")
	}
}
