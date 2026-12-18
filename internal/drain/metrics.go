// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/drain/otlp"
)

// What a drain can send (ADR 0141 section 1).
const (
	SourceLogs             = "container-logs"
	SourceContainerMetrics = "container-metrics"
	SourceHostMetrics      = "host-metrics"
)

// Metrics reports whether the sources include a metric source.
func Metrics(sources []string) bool {
	return slices.Contains(sources, SourceContainerMetrics) || slices.Contains(sources, SourceHostMetrics)
}

// Logs reports whether the sources include container logs. A drain saved
// before slice 2 has no sources, which means container logs.
func Logs(sources []string) bool { return len(sources) == 0 || slices.Contains(sources, SourceLogs) }

// Bounds on what one server sends a drain (ADR 0141 section 7).
const (
	MaxFilesystems = 16
	MaxDisks       = 16
	MaxInterfaces  = 16
	MaxReplicas    = 128
	// MinuteBuffer is the most minutes a drain keeps while an endpoint is
	// down, as its share has room for them.
	MinuteBuffer = 15
)

// Allowance is one metrics drain's share of the server's budget: its live
// series, its buffered minutes and its working memory, at most Cap bytes, each
// part reserved from the shared Memory as it's used (ADR 0141 section 5). Its
// caller serializes it. A nil Allowance reserves nothing, as in a test.
type Allowance struct {
	Memory *Memory
	Cap    int
	used   int
}

// Take reserves n bytes, or refuses when the share or the server's budget has
// no room.
func (a *Allowance) Take(n int) bool {
	if a == nil || n == 0 {
		return true
	}
	if a.used+n > a.Cap || a.Memory != nil && !a.Memory.Take(n) {
		return false
	}
	a.used += n
	return true
}

// Give returns n bytes.
func (a *Allowance) Give(n int) {
	if a == nil || n == 0 {
		return
	}
	a.used -= n
	if a.Memory != nil {
		a.Memory.Give(n)
	}
}

// Used is what the share holds now.
func (a *Allowance) Used() int {
	if a == nil {
		return 0
	}
	return a.used
}

// Reasons the drain's own dockwell.drain.dropped counts, in order.
var Reasons = [...]string{"filtered", "cut", "REJECTED", "TOO_OLD", "AMBIGUOUS", "GAP_UNKNOWN", "METRICS_LOST"}

// Service names a service's metrics: their resource, apart from the host.
type Service struct{ ID, Name, Project, Environment string }

// Replica is one container's use in a sample.
type Replica struct {
	Service *Service
	// Instance is the replica's opaque service.instance.id.
	Instance           string
	CPU, Memory, Limit float64
	// NoRate says CPU is unknown for this sample, as its interval began
	// before the container's binding was written: no CPU is folded.
	NoRate bool
}

// Own is the drain's own counts for one source, cumulative since it started
// on this server.
type Own struct {
	Source  string
	Sent    uint64
	Dropped [len(Reasons)]uint64
}

// Health counts a service's replicas by state.
type Health struct {
	Service                               *Service
	Healthy, Unhealthy, Starting, Stopped int
}

// Sample is one of the shared loop's samples, as one drain may see it.
type Sample struct {
	// Wall cuts minutes. Mono measures the time between samples: a reading of
	// the monotonic clock, which a wall clock step doesn't move.
	Wall  time.Time
	Mono  time.Duration
	Every time.Duration
	// Host is nil unless the drain sends host metrics. Devices names each
	// filesystem's device by its mount point.
	Host    *v.ServerStats
	Devices map[string]string
	// Replicas and Health are nil unless the drain sends container metrics.
	Replicas []Replica
	Health   []Health
	// Own counts and their start, in Unix nanoseconds.
	Own      []Own
	OwnStart int64
	// Partial says the sample left part of what it should hold out, so a
	// minute it's folded into is short.
	Partial bool
	// NoHealth says the sample left health out though the drain sends it,
	// as a binding moved while it was taken. A minute that gets health from
	// none of its samples is short.
	NoHealth bool
}

// Resource is what a group of points is about: the host, a service, or a
// replica of one.
type Resource struct {
	Service  *Service
	Instance string
}

// Group is one resource's points in a minute.
type Group struct {
	Resource Resource
	Points   []otlp.Point
}

// Minute is what a drain sends for one minute of one server.
type Minute struct {
	// At is the minute's start, in Unix seconds.
	At     int64
	Groups []Group
	// Sent counts the groups already accepted, and Accepted says whether
	// any of its points were. Busy marks a minute in a request in flight,
	// which the buffer never lets go.
	Sent     int
	Accepted bool
	Busy     bool
	// Short says some of its series were left out, by a series or a
	// sample there was no room for.
	Short bool
}

// Points counts the minute's data points as an endpoint counts them: a gauge
// twice, for its average and its high.
func (m *Minute) Points(from, to int) int {
	n := 0
	for _, g := range m.Groups[from:to] {
		for i := range g.Points {
			n++
			if !g.Points[i].Sum {
				n++
			}
		}
	}
	return n
}

// bytes is what a buffered minute keeps: its points and groups, and the
// descriptors its points keep alive, by their strings' length, as a series
// that has left lives on in the minutes that hold it.
func (m *Minute) bytes() int {
	n, kept := 0, 0
	for _, g := range m.Groups {
		n += len(g.Points)
		for i := range g.Points {
			if d := g.Points[i].Series; d != nil && !static(d) {
				kept += descriptorSize(d.Attributes)
			}
		}
	}
	return MinuteSize(n, len(m.Groups)) + kept
}

// descriptorSize is what a descriptor of these attributes keeps: itself, its
// attributes and their strings.
func descriptorSize(attrs [][2]string) int {
	n := 64 + 32*len(attrs)
	for _, a := range attrs {
		n += (len(a[1]) + 15) &^ 15
	}
	return n
}

// seriesKey names a live series: its resource, its descriptor, which a
// series with attributes from the server shares as a template, and those
// attributes' values. The template implies their keys.
type seriesKey struct {
	res    Resource
	desc   *otlp.Series
	values [3]string
}

// state is a live series: its descriptor, which its minutes' points share,
// its gauge's accumulators for the open minute, or its sum's cumulative
// value and start.
type state struct {
	s                     *otlp.Series
	weighted, weight, max float64
	last, value, start    float64
	// base is a sum's value where its open minute began: the last minute's
	// close, its first sample, or zero after a reset.
	base float64
	seen bool
	// size is what the series was charged: its entry and its descriptor.
	size int
}

// Folder folds one drain's samples into minutes (ADR 0141 section 7): gauges
// by gap weighting, sums cumulative with a new start at each reset, minutes
// cut by the wall clock and measured by the monotonic one.
type Folder struct {
	// Through is the last minute sent or counted lost. A minute at or before
	// it is never built again, so a wall clock that steps back repeats none.
	Through int64
	// Budget is the drain's share each live series is reserved from, at the
	// most the folder has held, as its map keeps that capacity. A series it
	// has no room for is left out, and Refused says so.
	Budget  *Allowance
	Refused bool
	// Short says the open minute is missing series: one was refused, or
	// a sample was Partial. The minute it closes says so.
	Short bool
	// healthOut and healthIn say whether a sample in the open minute left
	// health out, and whether one brought it.
	healthOut, healthIn bool

	open     int64
	covered  time.Duration
	prevMono time.Duration
	primed   bool
	boot     float64
	uptime   time.Duration
	series   map[seriesKey]*state
	// per counts each metric's live series, against perMetric.
	per map[string]int
	// charged is what the live series hold, each as it came, until a
	// minute closes and the map is made again without those that left.
	charged int
	left    bool
	// prepaid is what reserve took for series about to be made.
	prepaid int
}

// perMetric is the most series of each metric a drain holds at once, so a
// minute in which devices change can't pass the bounds (ADR 0141 section 7).
var perMetric = map[string]int{
	"system.filesystem.usage":         2 * MaxFilesystems,
	"system.filesystem.utilization":   MaxFilesystems,
	"system.disk.io":                  2 * MaxDisks,
	"system.disk.operations":          2 * MaxDisks,
	"system.network.io":               2 * MaxInterfaces,
	"container.cpu.usage":             MaxReplicas,
	"container.memory.usage":          MaxReplicas,
	"dockwell.container.memory.limit": MaxReplicas,
	"dockwell.service.replicas":       4 * MaxServices,
	"dockwell.drain.sent":             3,
	"dockwell.drain.dropped":          3 * len(Reasons),
}

// MinuteOf is the start of the minute t is in, in Unix seconds.
func MinuteOf(t time.Time) int64 { u := t.Unix(); return u - ((u%60)+60)%60 }

// Add folds a sample, and returns the minute it closed, if any. A closed
// minute with less than half its time covered is nil: a missing point,
// never a zero.
func (f *Folder) Add(s Sample) *Minute {
	if f.series == nil {
		f.series, f.per = map[seriesKey]*state{}, map[string]int{}
	}
	every := max(s.Every, time.Second)
	weight := time.Duration(0)
	if f.primed {
		weight = min(max(s.Mono-f.prevMono, 0), every*5/2)
	}
	f.prevMono, f.primed = s.Mono, true
	at := MinuteOf(s.Wall)
	if at <= f.Through || at < f.open {
		// The wall clock stepped back over minutes already built.
		return nil
	}
	var closed *Minute
	if at > f.open {
		// The sample covers the time since the one before it: what of that
		// lies before its minute began belongs to the minute it closes.
		after := min(weight, max(s.Wall.Sub(time.Unix(at, 0)), 0))
		if before := weight - after; before > 0 && f.open != 0 && at == f.open+60 {
			f.covered += before
			f.fold(s, before, true)
		}
		weight = after
		closed = f.close()
		f.open = at
	}
	f.covered += weight
	f.fold(s, weight, false)
	return closed
}

// Close gives back what the live series reserved.
func (f *Folder) Close() {
	for k := range f.series {
		f.forget(k)
	}
	f.Budget.Give(f.charged)
	f.charged = 0
}

// forget drops a series. Its charge stays until the map is made again, as a
// map keeps its capacity.
func (f *Folder) forget(k seriesKey) {
	delete(f.series, k)
	f.per[k.desc.Name]--
	f.left = true
}

// compact makes the map again with the series that are live, so those that
// left keep nothing, and charges what the live ones hold.
func (f *Folder) compact() {
	if !f.left {
		return
	}
	f.left = false
	live := make(map[seriesKey]*state, len(f.series))
	now := 0
	for k, st := range f.series {
		live[k] = st
		now += st.size
	}
	f.series = live
	f.Budget.Give(f.charged - now)
	f.charged = now
}

func (f *Folder) close() *Minute {
	if f.open == 0 {
		return nil
	}
	defer f.compact()
	covered, short := f.covered, f.Short || f.healthOut && !f.healthIn
	f.covered, f.Short, f.healthOut, f.healthIn = 0, false, false, false
	keep := covered >= 30*time.Second
	// Count first, so each group's points are one allocation of their size.
	var counts map[Resource]int
	if keep {
		counts = make(map[Resource]int, 8)
	}
	for k, st := range f.series {
		if !st.seen {
			// A series that left (a container gone, an interface removed)
			// keeps no state past a minute it wasn't in.
			f.forget(k)
			continue
		}
		if keep {
			counts[k.res]++
		}
	}
	var m *Minute
	if keep {
		m = &Minute{At: f.open, Groups: make([]Group, 0, len(counts)), Short: short}
		for res, n := range counts {
			m.Groups = append(m.Groups, Group{Resource: res, Points: make([]otlp.Point, 0, n)})
		}
		// sort.Slice, not slices.SortFunc: each generic instance is
		// kilobytes more in the agent build, which every server runs.
		sort.Slice(m.Groups, func(i, j int) bool {
			a, b := m.Groups[i].Resource, m.Groups[j].Resource
			return cmp.Or(cmp.Compare(serviceID(a), serviceID(b)), cmp.Compare(a.Instance, b.Instance)) < 0
		})
	}
	for k, st := range f.series {
		if m != nil {
			p := otlp.Point{Series: st.s, Value: st.value, Max: max(st.value-st.base, 0), Start: uint64(max(st.start, 0))}
			if !st.s.Sum {
				p.Value = st.last
				if st.weight > 0 {
					p.Value = st.weighted / st.weight
				}
				p.Max, p.Start = max(st.max, p.Value), 0
			}
			i := sort.Search(len(m.Groups), func(i int) bool {
				g := m.Groups[i].Resource
				return cmp.Or(cmp.Compare(serviceID(g), serviceID(k.res)), cmp.Compare(g.Instance, k.res.Instance)) >= 0
			})
			m.Groups[i].Points = append(m.Groups[i].Points, p)
		}
		st.seen = false
		st.weighted, st.weight, st.max, st.last = 0, 0, 0, 0
		st.base = st.value
	}
	if m == nil {
		return nil
	}
	for i := range m.Groups {
		points := m.Groups[i].Points
		sort.Slice(points, func(i, j int) bool {
			a, b := points[i], points[j]
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			for k := range min(len(a.Attributes), len(b.Attributes)) {
				if c := cmp.Or(strings.Compare(a.Attributes[k][0], b.Attributes[k][0]), strings.Compare(a.Attributes[k][1], b.Attributes[k][1])); c != 0 {
					return c < 0
				}
			}
			return len(a.Attributes) < len(b.Attributes)
		})
	}
	return m
}

func serviceID(r Resource) string {
	if r.Service == nil {
		return ""
	}
	return r.Service.ID
}

// live finds a series, or makes it within its metric's bound and the
// drain's share: nil when there's no room for it. A series with a static
// descriptor shares it; one whose attributes come from the server gets its
// own.
func (f *Folder) live(res Resource, desc *otlp.Series, attrs [][2]string) (*state, bool) {
	k := seriesKey{res: res, desc: desc}
	for i, a := range attrs[:min(len(attrs), 3)] {
		k.values[i] = a[1]
	}
	if st := f.series[k]; st != nil {
		return st, false
	}
	if limit, ok := perMetric[desc.Name]; ok && f.per[desc.Name] >= limit {
		f.Refused, f.Short = true, true
		return nil, false
	}
	dynamic := !static(desc)
	need := EntryBytes
	if dynamic {
		need += descriptorSize(attrs)
	}
	if f.prepaid >= need {
		f.prepaid -= need
	} else if !f.Budget.Take(need) {
		f.Refused, f.Short = true, true
		return nil, false
	}
	f.charged += need
	// What the series keeps is its own copy: a name cut from a longer
	// string would keep all of it.
	res.Instance = strings.Clone(res.Instance)
	kept := make([][2]string, len(attrs))
	for i, a := range attrs {
		kept[i] = [2]string{a[0], strings.Clone(a[1])}
	}
	k = seriesKey{res: res, desc: desc}
	for i, a := range kept[:min(len(kept), 3)] {
		k.values[i] = a[1]
	}
	if dynamic {
		desc = &otlp.Series{Name: desc.Name, Unit: desc.Unit, Sum: desc.Sum, Attributes: kept}
	}
	st := &state{s: desc, size: need}
	f.series[k] = st
	f.per[desc.Name]++
	return st, true
}

// reserve makes room, at once, for the static series descs of res that
// aren't live yet, so they're folded all together or none of them: a
// service's health in part would read as fewer replicas.
func (f *Folder) reserve(res Resource, descs []*otlp.Series) bool {
	missing := 0
	for _, d := range descs {
		if f.series[seriesKey{res: res, desc: d}] == nil {
			missing++
		}
	}
	if missing == 0 {
		return true
	}
	name := descs[0].Name
	if limit, ok := perMetric[name]; ok && f.per[name]+missing > limit || !f.Budget.Take(missing*EntryBytes) {
		f.Refused, f.Short = true, true
		return false
	}
	f.prepaid += missing * EntryBytes
	return true
}

func (f *Folder) gauge(res Resource, desc *otlp.Series, value float64, weight time.Duration, attrs ...[2]string) {
	value = max(value, 0)
	st, _ := f.live(res, desc, attrs)
	if st == nil {
		return
	}
	if !st.seen {
		st.max = value
	}
	st.seen = true
	st.weighted += value * weight.Seconds()
	st.weight += weight.Seconds()
	st.max = max(st.max, value)
	st.last = value
}

// counter records a cumulative total. A total that went down was reset, by a
// reboot or a restart: it starts again from this sample, never a negative
// rate. A new series starts at start, such as the server's boot. Every
// counter is the host's: its disks' and interfaces', and the drain's own.
func (f *Folder) counter(desc *otlp.Series, value, start, now float64, attrs ...[2]string) {
	st, made := f.live(Resource{}, desc, attrs)
	switch {
	case st == nil:
		return
	case made:
		st.start, st.base = start, value
	case value < st.value:
		st.start, st.base = now, 0
	}
	st.value = value
	st.seen = true
}

func gaugeOf(name, unit string, attrs ...[2]string) *otlp.Series {
	return &otlp.Series{Name: name, Unit: unit, Attributes: attrs}
}

func sumOf(name, unit string) *otlp.Series { return &otlp.Series{Name: name, Unit: unit, Sum: true} }

// Series whose attributes never change share one descriptor, in every minute.
var (
	cpuUse    = gaugeOf("system.cpu.utilization", "1")
	load1     = gaugeOf("system.cpu.load_average.1m", "1")
	memUsed   = gaugeOf("system.memory.usage", "By", [2]string{"system.memory.state", "used"})
	memFree   = gaugeOf("system.memory.usage", "By", [2]string{"system.memory.state", "free"})
	memUse    = gaugeOf("system.memory.utilization", "1")
	pageUsed  = gaugeOf("system.paging.usage", "By", [2]string{"system.paging.state", "used"})
	pageFree  = gaugeOf("system.paging.usage", "By", [2]string{"system.paging.state", "free"})
	uptime    = gaugeOf("system.uptime", "s")
	fsUsage   = gaugeOf("system.filesystem.usage", "By")
	fsUse     = gaugeOf("system.filesystem.utilization", "1")
	diskIO    = sumOf("system.disk.io", "By")
	diskOps   = sumOf("system.disk.operations", "{operation}")
	netIO     = sumOf("system.network.io", "By")
	ctrCPU    = gaugeOf("container.cpu.usage", "{cpu}")
	ctrMemory = gaugeOf("container.memory.usage", "By")
	ctrLimit  = gaugeOf("dockwell.container.memory.limit", "By")
	healthy   = [4]*otlp.Series{
		gaugeOf("dockwell.service.replicas", "{replica}", [2]string{"dockwell.health", "healthy"}),
		gaugeOf("dockwell.service.replicas", "{replica}", [2]string{"dockwell.health", "unhealthy"}),
		gaugeOf("dockwell.service.replicas", "{replica}", [2]string{"dockwell.health", "starting"}),
		gaugeOf("dockwell.service.replicas", "{replica}", [2]string{"dockwell.health", "stopped"}),
	}
	// own holds each source's sent and dropped series.
	own = func() map[string]*[1 + len(Reasons)]*otlp.Series {
		out := map[string]*[1 + len(Reasons)]*otlp.Series{}
		for _, src := range []string{SourceLogs, SourceContainerMetrics, SourceHostMetrics} {
			var set [1 + len(Reasons)]*otlp.Series
			at := [2]string{"dockwell.source", src}
			set[0] = &otlp.Series{Name: "dockwell.drain.sent", Unit: "{record}", Sum: true, Attributes: [][2]string{at}}
			for i, reason := range Reasons {
				set[1+i] = &otlp.Series{Name: "dockwell.drain.dropped", Unit: "{record}", Sum: true, Attributes: [][2]string{at, {"dockwell.reason", reason}}}
			}
			out[src] = &set
		}
		return out
	}()
	descriptors = func() map[*otlp.Series]bool {
		out := map[*otlp.Series]bool{}
		for _, d := range []*otlp.Series{cpuUse, load1, memUsed, memFree, memUse, pageUsed, pageFree, uptime, ctrCPU, ctrMemory, ctrLimit} {
			out[d] = true
		}
		for _, d := range healthy {
			out[d] = true
		}
		for _, set := range own {
			for _, d := range set {
				out[d] = true
			}
		}
		return out
	}()
)

// static reports a descriptor every drain shares.
func static(d *otlp.Series) bool { return descriptors[d] }

// fold folds a sample into the open minute. gaugesOnly folds a sample's share
// of the time before its own minute: a total is the minute's where it was
// read.
func (f *Folder) fold(s Sample, weight time.Duration, gaugesOnly bool) {
	f.Short = f.Short || s.Partial
	f.healthOut = f.healthOut || s.NoHealth
	f.healthIn = f.healthIn || len(s.Health) > 0
	now := float64(s.Wall.UnixNano())
	host := Resource{}
	// The drain's own counts first, then the host, then each replica and
	// each service's health: a full share leaves out apps' series last.
	ownStart := float64(s.OwnStart)
	for _, o := range s.Own {
		set := own[o.Source]
		if set == nil || gaugesOnly {
			continue
		}
		f.counter(set[0], float64(o.Sent), ownStart, now)
		for i := range Reasons {
			f.counter(set[1+i], float64(o.Dropped[i]), ownStart, now)
		}
	}
	if st := s.Host; st != nil {
		up := st.GetUptime().AsDuration()
		if !gaugesOnly {
			boot := now - float64(up.Nanoseconds())
			// A reboot starts every host counter again from its new boot.
			// Uptime is read, not the wall clock, which may step.
			rebooted := f.boot != 0 && up < f.uptime
			if rebooted {
				for k, c := range f.series {
					if c.s.Sum && k.res == host && !strings.HasPrefix(c.s.Name, "dockwell.") {
						c.value, c.start, c.base = 0, boot, 0
					}
				}
			}
			if f.boot == 0 || rebooted {
				f.boot = boot
			}
			f.uptime = up
		}
		f.gauge(host, cpuUse, st.GetCpuPercent()/100, weight)
		f.gauge(host, load1, st.GetLoad1(), weight)
		total, used := float64(st.GetMemoryTotalBytes()), float64(st.GetMemoryUsedBytes())
		f.gauge(host, memUsed, used, weight)
		f.gauge(host, memFree, total-used, weight)
		f.gauge(host, memUse, ratio(used, total), weight)
		swap, swapped := float64(st.GetSwapTotalBytes()), float64(st.GetSwapUsedBytes())
		f.gauge(host, pageUsed, swapped, weight)
		f.gauge(host, pageFree, swap-swapped, weight)
		f.gauge(host, uptime, up.Seconds(), weight)
		for _, d := range st.GetDisks()[:min(len(st.GetDisks()), MaxFilesystems)] {
			mount := cut(d.GetMountPoint())
			dev := [2]string{"system.device", cut(s.Devices[d.GetMountPoint()])}
			at := [2]string{"system.filesystem.mountpoint", mount}
			size, used := float64(d.GetSizeBytes()), float64(d.GetUsedBytes())
			f.gauge(host, fsUsage, used, weight, dev, at, [2]string{"system.filesystem.state", "used"})
			f.gauge(host, fsUsage, size-used, weight, dev, at, [2]string{"system.filesystem.state", "free"})
			f.gauge(host, fsUse, ratio(used, size), weight, dev, at)
		}
		if !gaugesOnly {
			for _, d := range st.GetDiskIo()[:min(len(st.GetDiskIo()), MaxDisks)] {
				dev := [2]string{"system.device", cut(d.GetDevice())}
				f.counter(diskIO, float64(d.GetReadBytes()), f.boot, now, dev, [2]string{"disk.io.direction", "read"})
				f.counter(diskIO, float64(d.GetWrittenBytes()), f.boot, now, dev, [2]string{"disk.io.direction", "write"})
				f.counter(diskOps, float64(d.GetReadOps()), f.boot, now, dev, [2]string{"disk.io.direction", "read"})
				f.counter(diskOps, float64(d.GetWriteOps()), f.boot, now, dev, [2]string{"disk.io.direction", "write"})
			}
			for _, n := range st.GetNetworkIo()[:min(len(st.GetNetworkIo()), MaxInterfaces)] {
				name := [2]string{"network.interface.name", cut(n.GetInterface())}
				f.counter(netIO, float64(n.GetRxBytes()), f.boot, now, name, [2]string{"network.io.direction", "receive"})
				f.counter(netIO, float64(n.GetTxBytes()), f.boot, now, name, [2]string{"network.io.direction", "transmit"})
			}
		}
	}
	for i := range s.Replicas[:min(len(s.Replicas), MaxReplicas)] {
		r := &s.Replicas[i]
		res := Resource{Service: r.Service, Instance: r.Instance}
		if !r.NoRate {
			f.gauge(res, ctrCPU, r.CPU, weight)
		}
		f.gauge(res, ctrMemory, r.Memory, weight)
		if r.Limit > 0 {
			f.gauge(res, ctrLimit, r.Limit, weight)
		}
	}
	for _, h := range s.Health[:min(len(s.Health), MaxServices)] {
		res := Resource{Service: h.Service}
		if !f.reserve(res, healthy[:]) {
			continue
		}
		for i, n := range [4]int{h.Healthy, h.Unhealthy, h.Starting, h.Stopped} {
			f.gauge(res, healthy[i], float64(n), weight)
		}
	}
	f.Budget.Give(f.prepaid)
	f.prepaid = 0
}

func ratio(part, whole float64) float64 {
	if whole <= 0 {
		return 0
	}
	return part / whole
}

// cut bounds an attribute taken from the server, such as a mount point.
func cut(s string) string { return s[:min(len(s), 256)] }

// Buffer keeps a drain's closed minutes while they wait to be sent: at most
// MinuteBuffer of them, each reserved from the drain's share as it's kept
// (ADR 0141 section 5). What it lets go is counted lost as it goes, so a
// restart doesn't count it again. It never lets go of a minute in flight.
type Buffer struct {
	Minutes []*Minute
	// Budget is the drain's share minutes are reserved from, with its live
	// series. Nil reserves nothing, as in a test.
	Budget *Allowance
}

// Push adds a minute, reserving it first, and lets go of the oldest it may
// while it doesn't fit. It returns how many minutes it let go, the new one
// too when there's no room for it, and the latest of them.
func (b *Buffer) Push(m *Minute) (lost uint64, through int64) {
	n := m.bytes()
	for {
		if len(b.Minutes) < MinuteBuffer && b.Budget.Take(n) {
			b.Minutes = append(b.Minutes, m)
			return lost, through
		}
		i := slices.IndexFunc(b.Minutes, func(m *Minute) bool { return !m.Busy })
		if i < 0 {
			return lost + 1, max(through, m.At)
		}
		lost++
		through = max(through, b.Minutes[i].At)
		b.drop(i)
	}
}

// Pop drops the oldest minute, once it's sent.
func (b *Buffer) Pop() { b.drop(0) }

func (b *Buffer) drop(i int) {
	b.Budget.Give(b.Minutes[i].bytes())
	b.Minutes = slices.Delete(b.Minutes, i, i+1)
}

// Close gives back what the kept minutes reserved.
func (b *Buffer) Close() {
	for len(b.Minutes) > 0 {
		b.Pop()
	}
}

// Lost counts the whole minutes after through and before first, which a
// restart lost: those in memory when the agent stopped, and those it didn't
// sample while it was down (ADR 0141 section 7). Counted once on start.
func Lost(through, first int64) uint64 {
	if through <= 0 || first-60 <= through {
		return 0
	}
	return uint64((first - 60 - through) / 60) //nolint:gosec // positive
}

// Inventory is what one server reports now, for the series estimate.
type Inventory struct {
	Filesystems, Disks, Interfaces int
	// Replicas holds the replica count of each service the drain reads here.
	Replicas []int
}

// Series counts what one server sends a drain each minute, as the agent
// builds it, with .max for each gauge: host and the drain's own counts, then
// containers and replica health.
func Series(inv Inventory, sources []string) (hosts, apps int) {
	if slices.Contains(sources, SourceHostMetrics) {
		hosts = 2*8 + 6*min(inv.Filesystems, MaxFilesystems) + 4*min(inv.Disks, MaxDisks) + 2*min(inv.Interfaces, MaxInterfaces)
	}
	if slices.Contains(sources, SourceContainerMetrics) {
		services, replicas := 0, 0
		for _, n := range inv.Replicas {
			if services < MaxServices {
				services++
			}
			replicas += n
		}
		apps = 8*services + 6*min(replicas, MaxReplicas)
	}
	if Metrics(sources) {
		hosts += 8 * len(slices.DeleteFunc(slices.Clone(sources), func(s string) bool {
			return s != SourceLogs && s != SourceContainerMetrics && s != SourceHostMetrics
		}))
	}
	return hosts, apps
}

// Instance is a replica's opaque service.instance.id: the first 16 hex digits
// of an HMAC-SHA256, under the drain's own key, of the service's ID, the
// server's ID and the replica's number. A deploy keeps it, a move to another
// server makes a new one, and two drains' IDs can't be joined.
func Instance(key []byte, service, server string, replica int) string {
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s/%s/%d", service, server, replica)
	return hex.EncodeToString(mac.Sum(nil)[:8])
}
