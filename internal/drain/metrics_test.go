// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/drain/otlp"
)

func hostStats(uptime time.Duration, fs, disks, ifaces int, counter uint64) *v.ServerStats {
	st := &v.ServerStats{CpuPercent: 50, Load1: 0.5, MemoryTotalBytes: 1000, MemoryUsedBytes: 400, SwapTotalBytes: 100, SwapUsedBytes: 10, Uptime: durationpb.New(uptime)}
	for i := range fs {
		st.Disks = append(st.Disks, &v.DiskUsage{MountPoint: fmt.Sprintf("/data%d", i), SizeBytes: 100, UsedBytes: 25})
	}
	for i := range disks {
		st.DiskIo = append(st.DiskIo, &v.DiskIOStats{Device: fmt.Sprintf("sd%c", 'a'+i), ReadBytes: counter, WrittenBytes: counter, ReadOps: counter, WriteOps: counter})
	}
	for i := range ifaces {
		st.NetworkIo = append(st.NetworkIo, &v.NetworkIOStats{Interface: fmt.Sprintf("eth%d", i), RxBytes: counter, TxBytes: counter})
	}
	return st
}

type otlpPoint = otlp.Point

var shop = &Service{ID: "svc_api", Name: "api", Project: "shop", Environment: "production"}

// minute feeds samples every 10 s from start (on a minute's start) to the
// next minute's first sample, and returns the minute that closes.
func minute(t *testing.T, f *Folder, start time.Time, mono *time.Duration, each func(i int) Sample) *Minute {
	t.Helper()
	var closed *Minute
	for i := range 7 {
		s := each(i)
		s.Wall, s.Mono, s.Every = start.Add(time.Duration(i)*10*time.Second), *mono, 10*time.Second
		*mono += 10 * time.Second
		if m := f.Add(s); m != nil {
			closed = m
		}
	}
	return closed
}

func encodeMinute(t *testing.T, m *Minute, h Host) *metrics.MetricsData {
	t.Helper()
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	b.ResetMetrics(FormatOTLP)
	for _, g := range m.Groups {
		if !b.AppendGroup(m.At, h.Attributes(g.Resource), g.Points, 0) {
			t.Fatal("a group didn't fit")
		}
	}
	var data metrics.MetricsData
	if err := proto.Unmarshal(b.raw, &data); err != nil {
		t.Fatal(err)
	}
	return &data
}

type seen struct {
	kind, unit string
	attrs      []string
}

func describe(data *metrics.MetricsData) (map[string]seen, map[string]bool) {
	names := map[string]seen{}
	series := map[string]bool{}
	for _, rm := range data.GetResourceMetrics() {
		var res []string
		for _, a := range rm.GetResource().GetAttributes() {
			res = append(res, a.GetKey()+"="+a.GetValue().GetStringValue())
		}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				kind := "gauge"
				points := m.GetGauge().GetDataPoints()
				if m.GetSum() != nil {
					kind = "sum"
					points = m.GetSum().GetDataPoints()
				}
				var keys []string
				for _, p := range points {
					var attrs []string
					for _, a := range p.GetAttributes() {
						attrs = append(attrs, a.GetKey()+"="+a.GetValue().GetStringValue())
						if !slices.Contains(keys, a.GetKey()) {
							keys = append(keys, a.GetKey())
						}
					}
					series[strings.Join(res, ",")+"|"+m.GetName()+"|"+strings.Join(attrs, ",")] = true
				}
				sort.Strings(keys)
				names[m.GetName()] = seen{kind: kind, unit: m.GetUnit(), attrs: keys}
			}
		}
	}
	return names, series
}

func TestMetricNamesTypesAndAttributes(t *testing.T) {
	var f Folder
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var mono time.Duration
	own := []Own{{Source: SourceHostMetrics, Sent: 10}, {Source: SourceContainerMetrics, Sent: 4}}
	m := minute(t, &f, start, &mono, func(i int) Sample {
		return Sample{
			Host: hostStats(time.Hour+time.Duration(i)*10*time.Second, 1, 1, 1, uint64(100+i)), Devices: map[string]string{"/data0": "/dev/sda1"},
			Replicas: []Replica{{Service: shop, Instance: "a1b2", CPU: 0.25, Memory: 64, Limit: 128}},
			Health:   []Health{{Service: shop, Healthy: 1}},
			Own:      own, OwnStart: start.Add(-time.Hour).UnixNano(),
		}
	})
	if m == nil || m.At != start.Unix() {
		t.Fatalf("minute %+v", m)
	}
	data := encodeMinute(t, m, Host{Name: "web-2"})
	names, _ := describe(data)
	want := map[string]seen{
		"system.cpu.utilization":          {"gauge", "1", nil},
		"system.cpu.load_average.1m":      {"gauge", "1", nil},
		"system.memory.usage":             {"gauge", "By", []string{"system.memory.state"}},
		"system.memory.utilization":       {"gauge", "1", nil},
		"system.paging.usage":             {"gauge", "By", []string{"system.paging.state"}},
		"system.filesystem.usage":         {"gauge", "By", []string{"system.device", "system.filesystem.mountpoint", "system.filesystem.state"}},
		"system.filesystem.utilization":   {"gauge", "1", []string{"system.device", "system.filesystem.mountpoint"}},
		"system.disk.io":                  {"sum", "By", []string{"disk.io.direction", "system.device"}},
		"system.disk.operations":          {"sum", "{operation}", []string{"disk.io.direction", "system.device"}},
		"system.network.io":               {"sum", "By", []string{"network.interface.name", "network.io.direction"}},
		"system.uptime":                   {"gauge", "s", nil},
		"container.cpu.usage":             {"gauge", "{cpu}", nil},
		"container.memory.usage":          {"gauge", "By", nil},
		"dockwell.container.memory.limit": {"gauge", "By", nil},
		"dockwell.service.replicas":       {"gauge", "{replica}", []string{"dockwell.health"}},
		"dockwell.drain.sent":             {"sum", "{record}", []string{"dockwell.source"}},
		"dockwell.drain.dropped":          {"sum", "{record}", []string{"dockwell.reason", "dockwell.source"}},
	}
	for name, w := range want {
		got, ok := names[name]
		if !ok || got.kind != w.kind || got.unit != w.unit || !slices.Equal(got.attrs, w.attrs) {
			t.Errorf("%s: got %+v, want %+v", name, got, w)
		}
		if w.kind == "gauge" {
			if hi, ok := names[name+".max"]; !ok || hi.kind != "gauge" || hi.unit != w.unit {
				t.Errorf("%s.max missing", name)
			}
		}
	}
	if len(names) != len(want)+12 {
		t.Errorf("%d metrics, want %d", len(names), len(want)+12)
	}
	for _, rm := range data.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, mm := range sm.GetMetrics() {
				if s := mm.GetSum(); s != nil && (s.GetAggregationTemporality() != metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || !s.GetIsMonotonic() || s.GetDataPoints()[0].GetStartTimeUnixNano() == 0) {
					t.Errorf("%s isn't a cumulative monotonic sum with a start", mm.GetName())
				}
				for _, p := range append(mm.GetGauge().GetDataPoints(), mm.GetSum().GetDataPoints()...) {
					if p.GetTimeUnixNano() != uint64(start.Add(time.Minute).UnixNano()) {
						t.Errorf("%s at %d", mm.GetName(), p.GetTimeUnixNano())
					}
				}
				if mm.GetName() == "container.cpu.usage" && mm.GetGauge().GetDataPoints()[0].GetAsDouble() != 0.25 {
					t.Error("container CPU")
				}
			}
		}
		for _, a := range rm.GetResource().GetAttributes() {
			switch a.GetKey() {
			case "container.id", "container.name", "container.image.name", "dockwell.revision", "host.id", "host.arch", "os.type":
				t.Errorf("a project drain's metric carries %s", a.GetKey())
			}
		}
	}
	// Each reason of dropped is sent for each source, zeros included.
	_, series := describe(data)
	dropped := 0
	for k := range series {
		if strings.Contains(k, "|dockwell.drain.dropped|") {
			dropped++
		}
	}
	if dropped != 2*len(Reasons) {
		t.Errorf("%d dropped series", dropped)
	}
}

func TestInstallFactsOnlyWithInstallAuthority(t *testing.T) {
	project := Host{Name: "web-2"}.Attributes(Resource{Service: shop, Instance: "x"})
	install := Host{Name: "web-2", ID: "srv_1", Arch: "arm64", OS: "linux"}.Attributes(Resource{})
	for _, a := range project {
		if a[0] == "host.id" || a[0] == "host.arch" || a[0] == "os.type" {
			t.Fatal(project)
		}
	}
	if !slices.Contains(install, [2]string{"host.id", "srv_1"}) || !slices.Contains(install, [2]string{"os.type", "linux"}) {
		t.Fatal(install)
	}
	if !slices.Contains(project, [2]string{"service.instance.id", "x"}) || !slices.Contains(project, [2]string{"deployment.environment.name", "production"}) {
		t.Fatal(project)
	}
}

func sumPoints(m *Minute, name string) []float64 {
	var out []float64
	for _, g := range m.Groups {
		for _, p := range g.Points {
			if p.Name == name {
				out = append(out, p.Value, float64(p.Start))
			}
		}
	}
	return out
}

func TestCounterResets(t *testing.T) {
	var f Folder
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var mono time.Duration
	counter, uptime := uint64(1000), time.Hour
	first := minute(t, &f, start, &mono, func(i int) Sample {
		counter += 100
		uptime += 10 * time.Second
		return Sample{Host: hostStats(uptime, 0, 1, 0, counter)}
	})
	before := sumPoints(first, "system.disk.io")
	if len(before) == 0 || before[0] < 1000 || before[1] != float64(start.Add(-time.Hour-10*time.Second).UnixNano()) {
		t.Fatalf("first minute %v", before)
	}
	// A reboot: uptime and every counter start again from the new boot.
	uptime, counter = 0, 0
	reboot := start.Add(2*time.Minute + 5*time.Second)
	second := minute(t, &f, start.Add(2*time.Minute), &mono, func(i int) Sample {
		counter += 10
		uptime += 10 * time.Second
		return Sample{Host: hostStats(uptime, 0, 1, 0, counter)}
	})
	after := sumPoints(second, "system.disk.io")
	if after[0] > 100 || after[1] <= before[1] || after[1] > float64(reboot.UnixNano()) {
		t.Fatalf("after a reboot %v", after)
	}
	// A counter that goes down without a reboot (an interface made again, a
	// container's restart) starts from that sample with a new start.
	counter = 5
	third := minute(t, &f, start.Add(3*time.Minute), &mono, func(i int) Sample {
		uptime += 10 * time.Second
		if i > 0 {
			counter++
		}
		return Sample{Host: hostStats(uptime, 0, 1, 0, counter)}
	})
	got := sumPoints(third, "system.disk.io")
	if got[0] != float64(counter-1) || got[1] <= after[1] {
		t.Fatalf("after a restart %v", got)
	}
	// A container's restart never reads as negative use.
	var g Folder
	m := minute(t, &g, start, &mono, func(i int) Sample {
		return Sample{Replicas: []Replica{{Service: shop, Instance: "a", CPU: float64(1 - 2*(i%2))}}}
	})
	for _, p := range m.Groups[0].Points {
		if p.Value < 0 || p.Max < 0 {
			t.Fatal(p)
		}
	}
}

func TestHalfCoveredMinuteNotSent(t *testing.T) {
	var f Folder
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	mono := time.Hour
	// Two samples 10 s apart cover 10 s of the minute: not sent.
	for _, at := range []time.Duration{20 * time.Second, 30 * time.Second, 70 * time.Second} {
		if m := f.Add(Sample{Wall: start.Add(at), Mono: mono + at, Every: 10 * time.Second, Host: hostStats(time.Hour, 0, 0, 0, 1)}); m != nil {
			t.Fatalf("a minute covered for 10 s was sent: %+v", m)
		}
	}
	// A sample every 10 s with a gap of 40 s counts the gap for 25 s at
	// most: 10+25+10 = 45 s covered of 60, which is sent.
	var g Folder
	var got *Minute
	for _, at := range []time.Duration{0, 10 * time.Second, 50 * time.Second, 60 * time.Second, 70 * time.Second} {
		if m := g.Add(Sample{Wall: start.Add(at), Mono: mono + at, Every: 10 * time.Second, Host: hostStats(time.Hour, 0, 0, 0, 1)}); m != nil {
			got = m
		}
	}
	if got == nil || got.At != start.Unix() {
		t.Fatal("a minute covered for 45 s wasn't sent")
	}
	// A sample, then one 45 s later, then nothing until two minutes on: the
	// minute holds 25 s, the most a sample covers, and isn't sent.
	var h Folder
	for _, at := range []time.Duration{0, 45 * time.Second, 130 * time.Second} {
		if m := h.Add(Sample{Wall: start.Add(at), Mono: mono + at, Every: 10 * time.Second, Host: hostStats(time.Hour, 0, 0, 0, 1)}); m != nil {
			t.Fatalf("a minute covered for 25 s was sent: %+v", m)
		}
	}
}

func TestWallClockSteps(t *testing.T) {
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var mono time.Duration
	var f Folder
	var built []int64
	add := func(wall time.Time) {
		if m := f.Add(Sample{Wall: wall, Mono: mono, Every: 10 * time.Second, Host: hostStats(time.Hour+mono, 0, 0, 0, 1)}); m != nil {
			built = append(built, m.At)
			f.Through = m.At
		}
		mono += 10 * time.Second
	}
	wall := start
	for range 13 {
		add(wall)
		wall = wall.Add(10 * time.Second)
	}
	// Stepped back 90 s: the minutes it would repeat are skipped.
	wall = wall.Add(-90 * time.Second)
	for range 15 {
		add(wall)
		wall = wall.Add(10 * time.Second)
	}
	// Stepped forward 5 minutes: a gap, no minutes made up.
	wall = wall.Add(5 * time.Minute)
	for range 13 {
		add(wall)
		wall = wall.Add(10 * time.Second)
	}
	for i := 1; i < len(built); i++ {
		if built[i] <= built[i-1] {
			t.Fatalf("a minute was built twice or out of order: %v", built)
		}
	}
	gap := false
	for i := 1; i < len(built); i++ {
		gap = gap || built[i]-built[i-1] >= 5*60
	}
	if len(built) < 4 || !gap {
		t.Fatalf("minutes %v", built)
	}
	// The minutes measured by the monotonic clock are whole: none of them
	// counts the step as time covered.
	var g Folder
	g.Add(Sample{Wall: start, Mono: 0, Every: 10 * time.Second})
	if m := g.Add(Sample{Wall: start.Add(time.Hour), Mono: 10 * time.Second, Every: 10 * time.Second}); m != nil {
		t.Fatal("a step forward covered a minute")
	}
}

// maxInventory is a server at every bound: 128 services of one replica,
// and more filesystems, disks and interfaces than a drain sends.
func maxInventory(tag string) (replicas []Replica, health []Health, stats *v.ServerStats) {
	for i := range 200 {
		s := &Service{ID: fmt.Sprintf("svc_%s_%03d", tag, i), Name: strconv.Itoa(i)}
		replicas = append(replicas, Replica{Service: s, Instance: tag + strconv.Itoa(i), CPU: 1, Memory: 1, Limit: 1})
		health = append(health, Health{Service: s, Healthy: 1})
	}
	stats = hostStats(time.Hour, 30, 30, 30, 1)
	for _, d := range stats.GetDiskIo() {
		d.Device = tag + d.GetDevice()
	}
	return replicas, health, stats
}

var allSources = []string{SourceLogs, SourceHostMetrics, SourceContainerMetrics}

func allOwn() []Own {
	var own []Own
	for _, s := range allSources {
		own = append(own, Own{Source: s})
	}
	return own
}

func TestSeriesBounds(t *testing.T) {
	var f Folder
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var mono time.Duration
	replicas, health, stats := maxInventory("a")
	m := minute(t, &f, start, &mono, func(i int) Sample {
		return Sample{Host: stats, Replicas: replicas, Health: health, Own: allOwn()}
	})
	points := m.Points(0, len(m.Groups))
	// The most a plan admits: MaxServices services, MaxReplicas replicas.
	inv := Inventory{Filesystems: 30, Disks: 30, Interfaces: 30, Replicas: slices.Repeat([]int{2}, MaxServices)}
	hosts, apps := Series(inv, allSources)
	if hosts != 208+24 || apps != MaxServices*8+128*6 || points != hosts+apps {
		t.Fatalf("%d points; estimate %d hosts and %d apps", points, hosts, apps)
	}
	need := NeedOf(inv, allSources)
	if need.Entries != len(f.series) || need.Points != need.Entries {
		t.Fatalf("the need counts %d entries; the folder holds %d", need.Entries, len(f.series))
	}
	// With the real budget, two drains of logs and metrics on one server
	// can't hold a server at every bound: the plan refuses it, naming the
	// room, and the folder, should the inventory grow after the plan,
	// leaves series out within its share.
	shapes := []Shape{{Logs: true, Metrics: true}, {Logs: true, Metrics: true}}
	if misfit, which, room := Admit(shapes, []Need{need, need}); misfit != TooManySeries || which != 0 || room >= need.Entries || room < 100 {
		t.Fatal(misfit, which, room)
	}
	// Two gRPC drains of logs fit beside the log reader's workspace, with a
	// small share for metrics; three drains never do.
	grpc := []Shape{{Logs: true, GRPC: true}, {Logs: true, GRPC: true, Metrics: true}}
	if misfit, _, _ := Admit(grpc, make([]Need, 2)); misfit != Fits || Share(grpc) < 32<<10 || Fixed(grpc)+Share(grpc) > Budget {
		t.Fatal(misfit, Share(grpc))
	}
	if misfit, _, _ := Admit(make([]Shape, 3), make([]Need, 3)); misfit != TooMany {
		t.Fatal(misfit)
	}
	share := &Allowance{Cap: Share(shapes)}
	g := Folder{Budget: share}
	var gm time.Duration
	minute(t, &g, start, &gm, func(i int) Sample {
		return Sample{Host: stats, Replicas: replicas, Health: health, Own: allOwn()}
	})
	if !g.Refused || share.Used() > share.Cap || len(g.series) < 100 {
		t.Fatal(g.Refused, share.Used(), len(g.series))
	}
	// A typical server fits both drains, with every series.
	typical := Inventory{Filesystems: 2, Disks: 2, Interfaces: 1, Replicas: slices.Repeat([]int{1}, 12)}
	if misfit, _, _ := Admit(shapes, []Need{NeedOf(typical, allSources), NeedOf(typical, allSources)}); misfit != Fits {
		t.Fatal(misfit)
	}
}

func TestPlanFitsLongHostMetricNames(t *testing.T) {
	st := hostStats(time.Hour, 4, 2, 2, 1)
	st.Disks[0].MountPoint = "/" + strings.Repeat("界", 200)
	st.DiskIo[0].Device = strings.Repeat("d", 200)
	st.NetworkIo[0].Interface = strings.Repeat("n", 200)
	devices := map[string]string{st.Disks[0].MountPoint: strings.Repeat("a", 300)}
	for i, d := range st.Disks[1:] {
		d.MountPoint = fmt.Sprintf("/%d/%s", i, strings.Repeat("m", 200))
		devices[d.MountPoint] = strings.Repeat("b", 220)
	}
	// The other mounts appeared after the agent connected.
	reported := &v.ServerInventory{Disks: []*v.Disk{{MountPoint: st.Disks[0].MountPoint, Device: devices[st.Disks[0].MountPoint]}}}
	sources := []string{SourceHostMetrics}
	need := NeedOf(HostInventory(st, reported), sources)
	share := &Allowance{Cap: need.Bytes()}
	f := Folder{Budget: share}
	b := Buffer{Budget: share}
	start := time.Unix(1800000000, 0)
	var mono time.Duration
	m := minute(t, &f, start, &mono, func(int) Sample {
		return Sample{Host: st, Devices: devices, Own: []Own{{Source: SourceHostMetrics}}}
	})
	if m == nil || f.Refused {
		t.Fatal("the folder refused series")
	}
	if lost, _ := b.Push(m); lost != 0 {
		t.Fatal("the buffer lost the minute")
	}
	if total := share.Used() + Working(0, 0); total > need.Bytes() {
		t.Fatalf("the plan needs %d bytes, the agent charged %d including working memory", need.Bytes(), total)
	}
	if room := Room(need.Bytes()-1, need); room >= need.Entries {
		t.Fatalf("the smaller share reports room for %d of %d series", room, need.Entries)
	}

	short := hostStats(time.Hour, 1, 1, 1, 1)
	reported = &v.ServerInventory{Disks: []*v.Disk{{MountPoint: short.Disks[0].MountPoint, Device: "/dev/sda"}}}
	usual := NeedOf(Inventory{Filesystems: 1, Disks: 1, Interfaces: 1}, sources)
	if got := NeedOf(HostInventory(short, reported), sources); got.Bytes() != usual.Bytes() {
		t.Fatalf("short names need %d bytes, want the %d-byte minimum", got.Bytes(), usual.Bytes())
	}
}

func TestBoundaryIntervalCounts(t *testing.T) {
	// Samples at 30, 40, 50 and 60 s: the one at 60 s covers 50 to 60, in
	// the first minute, which is then half covered and sent.
	var f Folder
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var got *Minute
	for _, at := range []time.Duration{30, 40, 50, 60} {
		if m := f.Add(Sample{Wall: start.Add(at * time.Second), Mono: at * time.Second, Every: 10 * time.Second, Host: hostStats(time.Hour, 0, 0, 0, 1)}); m != nil {
			got = m
		}
	}
	if got == nil || got.At != start.Unix() {
		t.Fatal("the interval up to the minute's end was lost")
	}
}

func TestPerMetricBoundAcrossAMinute(t *testing.T) {
	// Devices that change within a minute can't pass a drain's bound.
	var f Folder
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	for i := range 5 {
		st := hostStats(time.Hour, 0, 16, 0, 1)
		for _, d := range st.GetDiskIo() {
			d.Device = fmt.Sprintf("%d-%s", i, d.GetDevice())
		}
		f.Add(Sample{Wall: start.Add(time.Duration(i) * 10 * time.Second), Mono: time.Duration(i) * 10 * time.Second, Every: 10 * time.Second, Host: st})
	}
	if f.per["system.disk.io"] > 2*MaxDisks || f.per["system.disk.operations"] > 2*MaxDisks || !f.Refused {
		t.Fatal(f.per)
	}
}

func TestMetricsLostOnce(t *testing.T) {
	const at = 1_800_000_000 - 1_800_000_000%60
	// Last sent at minute at; the agent stopped for 10 minutes and builds
	// from at+11 minutes: minutes at+1 .. at+10 are lost.
	if n := Lost(at, at+11*60); n != 10 {
		t.Fatal(n)
	}
	if Lost(0, at) != 0 || Lost(at, at+60) != 0 {
		t.Fatal("a new drain, or a restart within a minute, lost nothing")
	}
	// The buffer lets go of the oldest past 15 minutes, counted as it goes,
	// and moves through past them, so a restart doesn't count them again.
	var b Buffer
	var lost uint64
	var through int64
	for i := range 20 {
		n, upTo := b.Push(&Minute{At: at + int64(i)*60, Groups: []Group{{Points: make([]otlpPoint, 3)}}})
		lost += n
		through = max(through, upTo)
	}
	if lost != 5 || len(b.Minutes) != MinuteBuffer || through != at+4*60 {
		t.Fatal(lost, len(b.Minutes), through)
	}
	if Lost(through, b.Minutes[0].At) != 0 {
		t.Fatal("let go minutes counted twice")
	}
	// Each minute is reserved from the drain's share as it's kept, and given
	// back as it goes: a share for one large minute keeps one.
	big := Buffer{Budget: &Allowance{Cap: MinuteSize(2072, 1) * 3 / 2}}
	lost = 0
	for i := range 5 {
		n, _ := big.Push(&Minute{At: at + int64(i)*60, Groups: []Group{{Points: make([]otlpPoint, 2072)}}})
		lost += n
	}
	if len(big.Minutes) != 1 || lost != 4 || big.Budget.Used() != MinuteSize(2072, 1) {
		t.Fatal(len(big.Minutes), lost, big.Budget.Used())
	}
	// A minute in flight is never let go: with no other room, the new one
	// is lost instead, and counted once.
	big.Minutes[0].Busy = true
	held := big.Minutes[0].At
	n, upTo := big.Push(&Minute{At: at + 10*60, Groups: []Group{{Points: make([]otlpPoint, 2072)}}})
	if n != 1 || upTo != at+10*60 || len(big.Minutes) != 1 || big.Minutes[0].At != held {
		t.Fatal(n, upTo, len(big.Minutes))
	}
	// The server's budget bounds the share too.
	mem := &Memory{}
	if !mem.Take(Budget - 10<<10) {
		t.Fatal("budget")
	}
	tight := Buffer{Budget: &Allowance{Memory: mem, Cap: 1 << 20}}
	small := &Minute{At: at, Groups: []Group{{Points: make([]otlpPoint, 100)}}}
	if n, _ := tight.Push(small); n != 0 || mem.Used() != Budget-10<<10+int64(small.bytes()) {
		t.Fatal("not reserved", n, mem.Used())
	}
	if n, upTo := tight.Push(&Minute{At: at + 60, Groups: []Group{{Points: make([]otlpPoint, 2000)}}}); n != 2 || upTo != at+60 || len(tight.Minutes) != 0 {
		t.Fatal("a minute past the budget was kept", n, upTo)
	}
	if mem.Used() != Budget-10<<10 {
		t.Fatal("let go minutes kept their reservation", mem.Used())
	}
}

func TestFolderReservesSeries(t *testing.T) {
	mem := &Memory{}
	share := &Allowance{Memory: mem, Cap: 1 << 20}
	f := Folder{Budget: share}
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	f.Add(Sample{Wall: start, Every: 10 * time.Second, Host: hostStats(time.Hour, 1, 0, 0, 1)})
	// Eight static series and three of a filesystem, with its descriptors
	// by their strings' length.
	want := 11 * EntryBytes
	for k := range f.series {
		if !static(k.desc) {
			want += descriptorSize(f.series[k].s.Attributes)
		}
	}
	if share.Used() != want || len(f.series) != 11 || want <= 11*EntryBytes {
		t.Fatal(share.Used(), want, len(f.series))
	}
	// A series gone for a minute leaves, and the map is made again without
	// it, so its reservation goes back.
	f.Add(Sample{Wall: start.Add(time.Minute), Mono: 10 * time.Second, Every: 10 * time.Second})
	f.Add(Sample{Wall: start.Add(2 * time.Minute), Mono: 20 * time.Second, Every: 10 * time.Second})
	if len(f.series) != 0 || share.Used() != 0 {
		t.Fatal(len(f.series), share.Used())
	}
	f.Close()
	if mem.Used() != 0 || share.Used() != 0 {
		t.Fatal("closing kept a reservation", mem.Used())
	}
	// With no room, a series is left out and the folder says so.
	g := Folder{Budget: &Allowance{Memory: mem, Cap: 1 << 20}}
	if !mem.Take(Budget) {
		t.Fatal("budget")
	}
	g.Add(Sample{Wall: start.Add(3 * time.Minute), Every: 10 * time.Second, Host: hostStats(time.Hour, 0, 0, 0, 1)})
	if !g.Refused || len(g.series) != 0 {
		t.Fatal("a series past the budget was kept")
	}
}

// TestChargeCoversTheHeap folds a minute and the next of a server at every
// bound, its identities changed between them, a hundred times, and checks
// that what the folder and the buffer keep on the heap is within what they
// charged the share.
func TestChargeCoversTheHeap(t *testing.T) {
	if testing.Short() {
		t.Skip("measures the heap")
	}
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	worst := 0.0
	for i := range 100 {
		ra, ha, sa := maxInventory("a" + strconv.Itoa(i))
		rb, hb, sb := maxInventory("b" + strconv.Itoa(i))
		share := &Allowance{Cap: 1 << 30}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f := &Folder{Budget: share}
		b := &Buffer{Budget: share}
		var mono time.Duration
		for minuteAt, inv := range []struct {
			r []Replica
			h []Health
			s *v.ServerStats
		}{{ra, ha, sa}, {rb, hb, sb}, {ra, ha, sa}} {
			for j := range 6 {
				mono += 10 * time.Second
				if m := f.Add(Sample{Wall: start.Add(time.Duration(minuteAt)*time.Minute + time.Duration(j)*10*time.Second), Mono: mono, Every: 10 * time.Second, Host: inv.s, Replicas: inv.r, Health: inv.h, Own: allOwn(), Devices: map[string]string{}}); m != nil {
					b.Push(m)
				}
			}
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		kept := int64(after.HeapAlloc) - int64(before.HeapAlloc)
		if kept > int64(share.Used()) {
			t.Fatalf("run %d keeps %d bytes on the heap and charged %d", i, kept, share.Used())
		}
		worst = max(worst, float64(kept)/float64(share.Used()))
		runtime.KeepAlive(f)
		runtime.KeepAlive(b)
		runtime.KeepAlive([]any{ra, ha, sa, rb, hb, sb})
	}
	t.Logf("the heap kept at most %.0f%% of what was charged", worst*100)
}

func TestReplicaIdentity(t *testing.T) {
	key, other := []byte("drain-one-key"), []byte("drain-two-key")
	id := Instance(key, "svc_api", "srv_1", 1)
	if len(id) != 16 || id != Instance(key, "svc_api", "srv_1", 1) {
		t.Fatal("a deploy keeps the replica's ID")
	}
	if id == Instance(key, "svc_api", "srv_2", 1) || id == Instance(key, "svc_api", "srv_1", 2) {
		t.Fatal("a move or another replica makes a new ID")
	}
	if id == Instance(other, "svc_api", "srv_1", 1) {
		t.Fatal("two drains give the same replica the same ID")
	}
	if strings.Contains(id, "srv_1") {
		t.Fatal(id)
	}
}

// grpcSink answers OTLP exports over gRPC on HTTP/2, as a collector does.
type grpcSink struct {
	mu       sync.Mutex
	server   *httptest.Server
	answer   func(w http.ResponseWriter, path string)
	requests []*metrics.MetricsData
	logs     int
}

func newGRPCSink(t *testing.T) *grpcSink {
	t.Helper()
	s := &grpcSink{}
	s.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor != 2 || req.Header.Get("Content-Type") != "application/grpc+proto" || req.Header.Get("Te") != "trailers" || req.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("bad gRPC request %s %v", req.Proto, req.Header)
		}
		body, _ := io.ReadAll(req.Body)
		if len(body) < 5 || int(binary.BigEndian.Uint32(body[1:5])) != len(body)-5 {
			t.Error("bad gRPC frame")
			return
		}
		msg := body[5:]
		if body[0] == 1 {
			z, err := gzip.NewReader(bytes.NewReader(msg))
			if err != nil {
				t.Error(err)
				return
			}
			msg, _ = io.ReadAll(z)
		}
		s.mu.Lock()
		if strings.Contains(req.URL.Path, "MetricsService") {
			var m metrics.MetricsData // the same wire as ExportMetricsServiceRequest
			if err := proto.Unmarshal(msg, &m); err != nil {
				t.Error(err)
			}
			s.requests = append(s.requests, &m)
		} else {
			s.logs++
		}
		answer := s.answer
		s.mu.Unlock()
		if answer != nil {
			answer(w, req.URL.Path)
			return
		}
		ok(w, nil)
	}))
	s.server.EnableHTTP2 = true
	s.server.StartTLS()
	t.Cleanup(s.server.Close)
	return s
}

func ok(w http.ResponseWriter, message []byte) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Trailer", "Grpc-Status")
	frame := make([]byte, 5, 5+len(message))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(message)))
	_, _ = w.Write(append(frame, message...))
	w.Header().Set("Grpc-Status", "0")
}

func status(w http.ResponseWriter, code int, details []byte) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Grpc-Status", strconv.Itoa(code))
	w.Header().Set("Grpc-Message", "provider words never kept")
	if details != nil {
		w.Header().Set("Grpc-Status-Details-Bin", base64.RawStdEncoding.EncodeToString(details))
	}
	w.WriteHeader(http.StatusOK)
}

func (s *grpcSink) sender() *Sender {
	client := s.server.Client()
	bound(client.Transport.(*http.Transport))
	spec := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: s.server.URL, Protocol: "grpc", Headers: []*r.DrainHeader{{Name: "Authorization", Value: "Bearer k"}}}}
	return &Sender{Spec: spec, Client: client, Zip: &Compressor{}}
}

func TestGRPCReceipts(t *testing.T) {
	sink := newGRPCSink(t)
	s := sink.sender()
	if res := s.CheckSources(t.Context(), true, true); res.Sent != 1 || res.Code != "" {
		t.Fatalf("check %+v", res)
	}
	if sink.logs != 1 || len(sink.requests) != 1 {
		t.Fatal("the check sends one log record and one metric point")
	}
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	b.ResetMetrics(FormatOTLP)
	points := []otlpPoint{{Series: &otlp.Series{Name: "system.uptime", Unit: "s"}, Value: 1, Max: 1}, {Series: &otlp.Series{Name: "system.disk.io", Unit: "By", Sum: true}, Value: 7, Start: 1}}
	b.AppendGroup(1_800_000_000, [][2]string{{"host.name", "web-2"}}, points, 3)
	b.AppendGroup(1_800_000_000, [][2]string{{"host.name", "web-2"}}, points[1:], 1)
	// Partial success: OK in the trailers, with rejected data points.
	sink.answer = func(w http.ResponseWriter, _ string) {
		ok(w, []byte{0x0a, 0x04, 0x08, 0x02, 0x12, 0x00})
	}
	if res := s.Send(t.Context(), b, 0, 2, 0); res.Sent != 2 || res.Rejected != 2 || res.Retry {
		t.Fatalf("partial success %+v", res)
	}
	sink.answer = func(w http.ResponseWriter, _ string) { status(w, grpcUnauthenticated, nil) }
	if res := s.Send(t.Context(), b, 0, 2, 0); !res.Auth || res.Code != "key" {
		t.Fatalf("unauthenticated %+v", res)
	}
	sink.answer = func(w http.ResponseWriter, _ string) { status(w, grpcUnavailable, nil) }
	if res := s.Send(t.Context(), b, 0, 2, 0); !res.Retry || res.Wait <= 0 {
		t.Fatalf("unavailable %+v", res)
	}
	// RESOURCE_EXHAUSTED is sent again only with RetryInfo, as long as it asks.
	kind := "type.googleapis.com/google.rpc.RetryInfo"
	anyMsg := append(append([]byte{0x0a, byte(len(kind))}, kind...), 0x12, 0x04, 0x0a, 0x02, 0x08, 0x07)
	retry := append([]byte{0x1a, byte(len(anyMsg))}, anyMsg...)
	sink.answer = func(w http.ResponseWriter, _ string) { status(w, grpcResourceExhausted, retry) }
	if res := s.Send(t.Context(), b, 0, 2, 0); !res.Retry || res.Wait != 7*time.Second {
		t.Fatalf("exhausted with RetryInfo %+v", res)
	}
	sink.answer = func(w http.ResponseWriter, _ string) { status(w, grpcResourceExhausted, nil) }
	if res := s.Send(t.Context(), b, 0, 2, 0); res.Retry || res.Rejected != 4 {
		t.Fatalf("exhausted without RetryInfo %+v", res)
	}
	sink.answer = func(w http.ResponseWriter, _ string) { status(w, 3, nil) }
	if res := s.Send(t.Context(), b, 0, 1, 0); res.Retry || res.Rejected != 3 || res.Code != "rejected" {
		t.Fatalf("invalid argument %+v", res)
	}
	sink.answer = func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusServiceUnavailable) }
	if res := s.Send(t.Context(), b, 0, 2, 0); !res.Retry {
		t.Fatalf("a proxy's 503 %+v", res)
	}
}

func TestEstimateAgainstSink(t *testing.T) {
	sink := newGRPCSink(t)
	s := sink.sender()
	var f Folder
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var mono time.Duration
	a, b := &Service{ID: "svc_a", Name: "a"}, &Service{ID: "svc_b", Name: "b"}
	sources := []string{SourceLogs, SourceContainerMetrics, SourceHostMetrics}
	m := minute(t, &f, start, &mono, func(i int) Sample {
		return Sample{
			Host:     hostStats(time.Hour, 2, 3, 2, 5),
			Replicas: []Replica{{Service: a, Instance: "1", CPU: 1, Memory: 2, Limit: 3}, {Service: a, Instance: "2", CPU: 1, Memory: 2, Limit: 3}, {Service: b, Instance: "3", CPU: 1, Memory: 2, Limit: 3}},
			Health:   []Health{{Service: a, Healthy: 2}, {Service: b, Starting: 1}},
			Own:      []Own{{Source: SourceLogs}, {Source: SourceContainerMetrics}, {Source: SourceHostMetrics}},
		}
	})
	batch := NewBatch(&Memory{}, false)
	defer batch.Close()
	batch.ResetMetrics(FormatOTLP)
	h := Host{Name: "web-2"}
	for i, g := range m.Groups {
		batch.AppendGroup(m.At, h.Attributes(g.Resource), g.Points, m.Points(i, i+1))
	}
	if res := s.Send(t.Context(), batch, 0, batch.Len(), 0); res.Sent != m.Points(0, len(m.Groups)) {
		t.Fatal(res)
	}
	series := map[string]bool{}
	for _, req := range sink.requests[len(sink.requests)-1:] {
		_, got := describe(&metrics.MetricsData{ResourceMetrics: req.GetResourceMetrics()})
		for k := range got {
			series[k] = true
		}
	}
	hosts, apps := Series(Inventory{Filesystems: 2, Disks: 3, Interfaces: 2, Replicas: []int{2, 1}}, sources)
	if len(series) != hosts+apps {
		t.Fatalf("the sink received %d series; the plan said %d", len(series), hosts+apps)
	}
}
