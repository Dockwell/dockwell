// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/drain"
)

// metricsCheckpoint is a drain's metric position on this server, apart from
// its log positions. It holds counts and minutes, never a metric's value.
type metricsCheckpoint struct {
	// Approval is the drain revision that began this run of metrics: a
	// position from another run is started afresh, counting nothing lost.
	Approval int64
	// From is when this run began on this server, the start of the drain's
	// own counts.
	From int64
	// Through is the last minute sent or counted lost, in Unix seconds.
	Through int64
	// Last is the last minute the endpoint accepted points of.
	Last           int64
	Sent, Rejected map[string]uint64
	Lost           uint64
	// TooOld counts the points dropped before sending as past the
	// endpoint's time limits, by source.
	TooOld map[string]uint64 `json:",omitempty"`
}

func (p *metricsCheckpoint) load(path string, approval int64) error {
	f, err := os.Open(path) //nolint:gosec // server-issued drain ID
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, drain.MetricsCheckpointBytes+1))
		if err != nil || len(data) > drain.MetricsCheckpointBytes || json.Unmarshal(data, p) != nil {
			return errors.New("the drain's metric position cannot be read")
		}
	}
	if p.Approval != approval || p.From == 0 {
		// Metrics off, then on again, even unseen by this server: the time
		// they were off is not lost.
		*p = metricsCheckpoint{Approval: approval, From: time.Now().UnixNano()}
	}
	if p.Sent == nil {
		p.Sent = map[string]uint64{}
	}
	if p.Rejected == nil {
		p.Rejected = map[string]uint64{}
	}
	if p.TooOld == nil {
		p.TooOld = map[string]uint64{}
	}
	return nil
}

func (p *metricsCheckpoint) save(path string) error {
	data, err := json.Marshal(p)
	if err != nil || len(data) > drain.MetricsCheckpointBytes {
		return errors.New("the drain's metric position file is full")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".metrics-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func metricsPath(d *drainManager, id string) string { return d.path(id + ".metrics.pos") }

type metricGroup struct {
	minute int64
	group  int
	source string
	weight int
}

// healthStates is the monitor's side-effect-free read of a container's
// state by ID. Report is the stream's, and resets its pace.
type healthStates interface {
	State(id string) (v.HealthState, bool)
}

type metricsRun struct {
	// clock is the time the endpoint's limits are checked by: time.Now, or a
	// test's.
	clock   func() time.Time
	d       *drainManager
	g       drain.Grant
	sender  *drain.Sender
	batch   *drain.Batch
	lock    *sync.Mutex
	stop    func()
	path    string
	p       metricsCheckpoint
	folder  drain.Folder
	buf     drain.Buffer
	allow   drain.Allowance
	host    drain.Host
	start   int64
	next    time.Time
	attempt int
	lostTo  time.Time
	// shortTo is until when the drain says a minute went out short.
	shortTo time.Time
	code    string
	series  uint32
	refs    []metricGroup
	// services the drain reads here, by ID, made once for the grant.
	services map[string]*drain.Service
	// held is the working memory the last sample holds until it's folded,
	// and short says it had no room for some of the containers it reads.
	held int
	// fit is what the samples say of the drain's own reading, apart from
	// delivery: "" when whole, "limit", "unbound" or "no_cgroup". read is
	// the last sample's.
	fit, read string
	// over says the grant names more services here than MaxServices.
	over bool
	// mu guards the minutes, the checkpoint and the state between the
	// folding, which never waits, and the sending, which waits its turn for
	// the batch and on the endpoint.
	mu   sync.Mutex
	wake chan struct{}
}

// exportMetrics folds the shared loop's samples into minutes for one drain
// and sends them, oldest first, through the drain's batch, which the log
// reader takes in turn. stop ends the whole drain on a refused key.
func (d *drainManager) exportMetrics(ctx context.Context, g drain.Grant, sender *drain.Sender, batch *drain.Batch, lock *sync.Mutex, start int64, stop func()) {
	m := &metricsRun{d: d, g: g, sender: sender, batch: batch, lock: lock, stop: stop, path: metricsPath(d, g.ID), start: start, code: "sending"}
	defer m.publish()
	if d.samples == nil {
		m.code = "limit"
		return
	}
	if !d.memory.Take(drain.MetricsCheckpointBytes) {
		m.code = "limit"
		return
	}
	defer d.memory.Give(drain.MetricsCheckpointBytes)
	// The series, the minutes and the working memory are reserved as they
	// come, within the drain's share, which leaves the logs' workspaces.
	d.mu.Lock()
	m.allow = drain.Allowance{Memory: &d.memory, Cap: d.share}
	d.mu.Unlock()
	m.buf.Budget, m.folder.Budget = &m.allow, &m.allow
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.buf.Close()
		m.folder.Close()
		m.allow.Give(m.held)
		m.held = 0
	}()
	if m.p.load(m.path, g.Spec.GetMetricsRevision()) != nil {
		m.code = "checkpoint"
		return
	}
	if m.start == 0 {
		m.start = m.p.From
	}
	m.host = drain.Host{Name: d.host}
	if g.Spec.GetInstall() {
		m.host.ID, m.host.Arch, m.host.OS = d.server, runtime.GOARCH, runtime.GOOS
	}
	m.services = map[string]*drain.Service{}
	allow := slices.Clone(g.Spec.GetAllow())
	if !slices.Contains(g.Spec.GetSources(), drain.SourceContainerMetrics) {
		// Services, their limit and their health are container metrics'.
		allow = nil
	}
	slices.SortFunc(allow, func(a, b *resourcev1.DrainAllow) int { return strings.Compare(a.GetService(), b.GetService()) })
	for _, a := range allow {
		if !slices.Contains(a.GetServers(), d.server) || m.services[a.GetService()] != nil {
			continue
		}
		// A plan admits no more; an older grant's past it are left out.
		if len(m.services) == drain.MaxServices {
			m.over = true
			break
		}
		m.services[a.GetService()] = &drain.Service{ID: a.GetService(), Name: a.GetServiceName(), Project: a.GetProjectName(), Environment: a.GetEnvironmentName()}
	}
	samples, stopReading := d.samples.Read()
	defer stopReading()
	ctx, cancel := context.WithCancel(ctx)
	m.wake = make(chan struct{}, 1)
	stopSending := beside(ctx, func(ctx context.Context) {
		defer cancel()
		m.sendLoop(ctx)
	})
	defer stopSending()
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case s := <-samples:
			m.fold(s, &first)
		}
	}
}

// fold takes one of the loop's samples: what the drain may see of it, folded
// into the open minute, and a closed minute buffered. Each sample is folded,
// so series that left are let go even when there's no room for more; what
// the sample holds is reserved until it's folded.
func (m *metricsRun) fold(s sampling.Sample, first *bool) {
	// The share follows the drains granted now: another drain added on this
	// server halves it, and series past it are left out from then.
	m.d.mu.Lock()
	share := m.d.share
	m.d.mu.Unlock()
	m.mu.Lock()
	m.allow.Cap = share
	m.mu.Unlock()
	folded := m.sample(s)
	m.mu.Lock()
	if *first {
		*first = false
		if err := m.begin(s.Wall); err != nil {
			m.allow.Give(m.held)
			m.held = 0
			m.code = "checkpoint"
			m.mu.Unlock()
			m.publish()
			return
		}
	}
	m.folder.Refused = false
	closed := m.folder.Add(folded)
	m.allow.Give(m.held)
	m.held = 0
	// What this sample says of the reading stands until the next that
	// says something; delivery never clears it.
	m.fit = m.read
	if m.folder.Refused && m.fit == "" {
		m.fit = "limit"
	}
	if closed != nil {
		m.series = uint32(closed.Points(0, len(closed.Groups))) //nolint:gosec // bounded by the series caps
		if lost, through := m.buf.Push(closed); lost > 0 {
			m.p.Lost += lost
			m.p.Through = max(m.p.Through, through)
			m.lostTo = time.Now().Add(12 * time.Minute)
		}
	}
	m.mu.Unlock()
	m.publish()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// sendLoop sends what's buffered when a minute closes, or when a retry's
// wait is over, until the drain stops or must stop.
func (m *metricsRun) sendLoop(ctx context.Context) {
	retry := time.NewTimer(time.Hour)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-retry.C:
		}
		if !m.send(ctx) {
			m.publish()
			return
		}
		m.publish()
		m.mu.Lock()
		wait := time.Until(m.next)
		m.mu.Unlock()
		if wait > 0 {
			retry.Reset(wait)
		}
	}
}

// begin counts, once, the minutes a restart lost: from the last minute sent
// or counted to the one before the first this run builds.
func (m *metricsRun) begin(wall time.Time) error {
	first := drain.MinuteOf(wall)
	if lost := drain.Lost(m.p.Through, first); lost > 0 {
		m.p.Lost += lost
		m.lostTo = time.Now().Add(12 * time.Minute)
	}
	m.p.Through = max(m.p.Through, first-60)
	m.folder.Through = m.p.Through
	return m.p.save(m.path)
}

func healthWord(s v.HealthState) string {
	switch s {
	case v.HealthState_HEALTH_STATE_HEALTHY, v.HealthState_HEALTH_STATE_NO_CHECK:
		return "healthy"
	case v.HealthState_HEALTH_STATE_UNHEALTHY:
		return "unhealthy"
	case v.HealthState_HEALTH_STATE_NOT_RUNNING, v.HealthState_HEALTH_STATE_PAUSED:
		return "stopped"
	case v.HealthState_HEALTH_STATE_UNSPECIFIED, v.HealthState_HEALTH_STATE_UNKNOWN, v.HealthState_HEALTH_STATE_STARTING:
	}
	return "starting"
}

// take reserves n of the share for the sample being read, until it's folded.
func (m *metricsRun) take(n int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.allow.Take(n) {
		return false
	}
	m.held += n
	return true
}

// sample is what this drain may see of one of the loop's samples. A
// container's figures and state are a service's only by the agent's own
// binding of its ID.
func (m *metricsRun) sample(s sampling.Sample) drain.Sample {
	m.mu.Lock()
	m.allow.Give(m.held)
	m.held = 0
	m.mu.Unlock()
	m.read = ""
	if m.over {
		m.read = "limit"
	}
	sources := m.g.Spec.GetSources()
	out := drain.Sample{Wall: s.Wall, Mono: s.Mono, Every: s.Every, OwnStart: m.start}
	if slices.Contains(sources, drain.SourceHostMetrics) {
		out.Host, out.Devices = s.Stats, s.Devices
	}
	if slices.Contains(sources, drain.SourceContainerMetrics) {
		m.containers(s, &out)
	}
	// The drain's own counts, per source.
	m.d.mu.Lock()
	logs := m.d.statuses[m.g.ID]
	m.d.mu.Unlock()
	for _, src := range sources {
		o := drain.Own{Source: src}
		if src == drain.SourceLogs || slices.Contains(drain.ServerSourceList, src) {
			for _, c := range logs.GetSources() {
				// A server source's counts are under its key, and container
				// logs' under each service's ID.
				if server := strings.HasPrefix(c.GetService(), "server:"); server != (src != drain.SourceLogs) ||
					server && c.GetService() != drain.ServerKey(src) {
					continue
				}
				o.Sent += c.GetSent()
				o.Dropped[0] += c.GetFiltered()
				o.Dropped[1] += c.GetCut()
				o.Dropped[2] += c.GetRejected()
				o.Dropped[3] += c.GetTooOld()
				o.Dropped[4] += c.GetAmbiguous()
				o.Dropped[5] += c.GetGaps()
			}
		} else {
			m.mu.Lock()
			o.Sent, o.Dropped[2], o.Dropped[3], o.Dropped[6] = m.p.Sent[src], m.p.Rejected[src], m.p.TooOld[src], m.p.Lost
			m.mu.Unlock()
		}
		out.Own = append(out.Own, o)
	}
	return out
}

// containers reads each sampled container's binding and the indexed bindings
// of each selected service. Only file identities survive a sample. Running
// containers take precedence, and the newest revision represents each replica.
func (m *metricsRun) containers(s sampling.Sample, out *drain.Sample) {
	type replica struct {
		service string
		number  int
	}
	// One entry a running replica: its newest container stands for it, as
	// a rollout's two share it for a moment.
	type standing struct {
		id, service      string
		number, revision int
		use              *v.ContainerUsage
		cpu              float64
		noRate           bool
	}
	if s.Stats.GetContainersUnread() != v.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_UNSPECIFIED {
		m.read = cmp.Or(m.read, "no_cgroup")
	}
	if !m.take(drain.Working(0, len(m.services))) {
		m.read = "limit"
		out.Partial = true
		return
	}
	usage := s.Stats.GetContainers()
	health := make(map[string]*drain.Health, len(m.services))
	for id, svc := range m.services {
		health[id] = &drain.Health{Service: svc}
	}
	h, _ := m.d.health.(healthStates)
	word := func(id string, running bool) string {
		if h != nil {
			if state, known := h.State(id); known {
				return healthWord(state)
			}
		}
		if running {
			return "starting"
		}
		return "stopped"
	}
	// partial says some replicas are left out for room, unread that a
	// selected binding or one of unknown ownership couldn't be read, and moved
	// that one was written after the sample was taken: whose it was then
	// is unknown. Each would make the health read as fewer.
	partial, unread, moved := false, false, false
	// ours reads a binding, and says whether it's one of the drain's
	// services' on this server.
	ours := func(id string, b *drainBinding) bool {
		if err := m.d.readBinding(id, b); err != nil {
			// One removed as it's read was unbound: no loss.
			unread = unread || !errors.Is(err, os.ErrNotExist)
			return false
		}
		return b.Container == id && b.Server == m.d.server && m.services[b.Service] != nil
	}
	// Keep the indexed lookups and their reads in the same binding inventory.
	// Release bindMu before folding or publishing.
	m.d.bindMu.Lock()
	reps := map[replica]*standing{}
	each := drain.Working(1, 0) - drain.Working(0, 0)
	for _, u := range usage {
		id := u.GetContainerId()
		var b drainBinding
		if !safeDrainID(id) || !ours(id, &b) {
			moved = moved || b.Container == id && s.Stamp != 0 && !m.d.before(&b, s.Stamp)
			continue
		}
		if s.Stamp != 0 && !m.d.before(&b, s.Stamp) {
			moved = true
			continue
		}
		key := replica{m.services[b.Service].ID, b.Replica}
		st := reps[key]
		switch {
		case st == nil:
			if !m.take(each) {
				partial = true
				continue
			}
			st = &standing{}
			reps[key] = st
		case st.revision >= b.Revision:
			continue
		}
		cpu, ok := m.replicaCPU(s, u, &b)
		*st = standing{id: id, service: m.services[b.Service].ID, number: b.Replica, revision: b.Revision, use: u, cpu: cpu, noRate: !ok}
	}
	running := func(id string) bool {
		return slices.ContainsFunc(usage, func(u *v.ContainerUsage) bool { return u.GetContainerId() == id })
	}
	type stoppedReplica struct {
		id       string
		revision int
	}
	// At most maxIndexedBindings entries of this shared scratch space are
	// bounded independently of the share. Larger inventories pay for the
	// extra entries while the sample has them.
	stopped := map[replica]stoppedReplica{}
	visit := func(id string) bool {
		var b drainBinding
		if running(id) || !ours(id, &b) {
			return true
		}
		if s.Stamp != 0 && !m.d.before(&b, s.Stamp) {
			moved = true
			return true
		}
		key := replica{m.services[b.Service].ID, b.Replica}
		if reps[key] != nil {
			return true
		}
		old, exists := stopped[key]
		switch {
		case exists && (old.revision > b.Revision || old.revision == b.Revision && old.id <= id):
			return true
		case !exists && len(stopped) >= maxIndexedBindings && !m.take(drain.StoppedBindingBytes):
			partial = true
			return false
		}
		stopped[key] = stoppedReplica{id: id, revision: b.Revision}
		return true
	}
	if len(m.services) > 0 {
		if m.d.bindingIndex == nil && !m.d.bindingIndexFull {
			m.d.loadBindingIndex()
		}
		if index := m.d.bindingIndex; index != nil {
			for id, service := range index {
				if (service == "" || m.services[service] != nil) && !visit(id) {
					break
				}
			}
		} else if complete := m.d.walkBindingFiles(visit); !complete && !partial {
			unread = true
		}
	}
	for key, st := range stopped {
		countReplica(health[key.service], word(st.id, false))
	}
	m.d.bindMu.Unlock()
	out.Partial = partial || unread
	switch {
	case unread:
		m.read = "unbound"
	case partial:
		m.read = cmp.Or(m.read, "limit")
	}
	out.Replicas = make([]drain.Replica, 0, len(reps))
	for _, st := range reps {
		u := st.use
		instance := drain.Instance(m.g.Spec.GetReplicaKey(), st.service, m.d.server, st.number)
		rp := drain.Replica{Service: m.services[st.service], Instance: instance, CPU: st.cpu, Memory: float64(u.GetMemoryBytes()), Limit: float64(u.GetMemoryLimitBytes()), NoRate: st.noRate}
		out.Replicas = append(out.Replicas, rp)
		countReplica(health[st.service], word(st.id, true))
	}
	sort.Slice(out.Replicas, func(i, j int) bool {
		a, b := out.Replicas[i], out.Replicas[j]
		if a.Service.ID != b.Service.ID {
			return a.Service.ID < b.Service.ID
		}
		return a.Instance < b.Instance
	})
	if partial || unread || moved {
		// Counts of some replicas would read as fewer: none go out. A
		// moved binding isn't a loss on its own, as the minute's other
		// samples carry health; one with none is short.
		out.NoHealth = moved
		return
	}
	out.Health = make([]drain.Health, 0, len(health))
	for _, h := range health {
		out.Health = append(out.Health, *h)
	}
	sort.Slice(out.Health, func(i, j int) bool { return out.Health[i].Service.ID < out.Health[j].Service.ID })
}

// replicaCPU uses the collector's rate when its interval is already wholly
// within this binding. A new binding can supply a more recent starting point.
func (m *metricsRun) replicaCPU(s sampling.Sample, u *v.ContainerUsage, b *drainBinding) (float64, bool) {
	regular := s.Stamp == 0 || m.d.before(b, s.PreviousStamp)
	now, ok := s.ContainerCPU[b.Container]
	from := b.CPU
	// Samples from samplers without raw CPU readings carry their own rates.
	if regular && (now.HasPrevious || s.ContainerCPU == nil) {
		return u.GetCpuPercent() / 100, true
	}
	if !ok || from == nil || b.Run != m.d.run || now.Usec < from.Usec || !b.Created && now.Inode != from.Inode {
		return 0, false
	}
	elapsed := now.At - from.At
	if elapsed < max(time.Microsecond, s.Every/4) {
		return 0, false
	}
	return float64(now.Usec-from.Usec) / float64(elapsed.Microseconds()), true
}

// countReplica adds a replica, by its word, to its service's health.
func countReplica(h *drain.Health, word string) {
	switch word {
	case "healthy":
		h.Healthy++
	case "unhealthy":
		h.Unhealthy++
	case "stopped":
		h.Stopped++
	default:
		h.Starting++
	}
}

// groupSource is the source a group's points count under.
func (m *metricsRun) groupSource(g *drain.Group) string {
	if g.Resource.Service == nil && slices.Contains(m.g.Spec.GetSources(), drain.SourceHostMetrics) {
		return drain.SourceHostMetrics
	}
	return drain.SourceContainerMetrics
}

// send sends what's buffered, oldest first, once a retry's wait is over. It
// waits its turn for the batch, while the folding goes on. The minutes in the
// request are busy: the buffer never lets them go. It returns false when the
// drain must stop, on a refused key or a lost place.
func (m *metricsRun) send(ctx context.Context) bool {
	m.mu.Lock()
	idle := len(m.buf.Minutes) == 0 || time.Now().Before(m.next)
	m.mu.Unlock()
	if idle {
		return true
	}
	m.lock.Lock()
	defer m.lock.Unlock()
	m.mu.Lock()
	if m.tooOld(m.now()) {
		if !m.settle(0) {
			m.mu.Unlock()
			return false
		}
		if len(m.buf.Minutes) == 0 {
			m.mu.Unlock()
			return true
		}
	}
	if !m.batch.ResetMetrics(drain.FormatOf(m.g.Connection)) {
		m.code, m.next = "limit", time.Now().Add(5*time.Second)
		m.mu.Unlock()
		return true
	}
	m.refs = m.refs[:0]
fill:
	for _, minute := range m.buf.Minutes {
		for gi := minute.Sent; gi < len(minute.Groups); gi++ {
			g := &minute.Groups[gi]
			weight := minute.Points(gi, gi+1)
			if !m.batch.AppendGroup(minute.At, m.host.Attributes(g.Resource), g.Points, weight) {
				break fill
			}
			minute.Busy = true
			m.refs = append(m.refs, metricGroup{minute: minute.At, group: gi, source: m.groupSource(g), weight: weight})
		}
	}
	if m.batch.Len() == 0 {
		// A group past the batch can't be sent: refuse it for good. A
		// minute with no group, as when no series fit, has nothing to send.
		minute := m.buf.Minutes[0]
		if minute.Sent < len(minute.Groups) {
			m.p.Rejected[m.groupSource(&minute.Groups[minute.Sent])] += uint64(minute.Points(minute.Sent, minute.Sent+1)) //nolint:gosec // positive
			// The minute goes out without it, and says so.
			minute.Short = true
		}
		minute.Sent++
		defer m.mu.Unlock()
		return m.settle(0)
	}
	m.mu.Unlock()
	done, ok := m.deliver(ctx, 0, len(m.refs), true)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, minute := range m.buf.Minutes {
		minute.Busy = false
	}
	if !ok {
		return false
	}
	return m.settle(done)
}

func (m *metricsRun) now() time.Time {
	if m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

// tooOld drops, before they're sent, the minutes past the endpoint's time
// limits, counting their points as TOO_OLD: Datadog takes points up to an
// hour old and ten minutes ahead (ADR 0141 section 5). It says whether it
// dropped any. The caller holds mu.
func (m *metricsRun) tooOld(now time.Time) bool {
	if m.g.Connection.GetDatadog() == nil {
		return false
	}
	oldest, latest := now.Add(-drain.DatadogPointAge).Unix(), now.Add(drain.DatadogPointAhead).Unix()
	dropped := false
	for _, minute := range m.buf.Minutes {
		// A point's time is its minute's end.
		if at := minute.At + 60; minute.Busy || at >= oldest && at <= latest {
			continue
		}
		for gi := minute.Sent; gi < len(minute.Groups); gi++ {
			m.p.TooOld[m.groupSource(&minute.Groups[gi])] += uint64(minute.Points(gi, gi+1)) //nolint:gosec // positive
		}
		minute.Sent, dropped = len(minute.Groups), true
	}
	return dropped
}

// expire drops the leading groups of lo to hi whose minute is past the
// endpoint's time limits, counting their points as TOO_OLD, and says how
// many. The groups come oldest first, so those expired are the head.
func (m *metricsRun) expire(lo, hi int) int {
	if m.g.Connection.GetDatadog() == nil {
		return 0
	}
	now := m.now()
	oldest, latest := now.Add(-drain.DatadogPointAge).Unix(), now.Add(drain.DatadogPointAhead).Unix()
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.refs[lo:hi] {
		if at := r.minute + 60; at >= oldest && at <= latest {
			break
		}
		m.p.TooOld[r.source] += uint64(r.weight) //nolint:gosec // a group's points
		n++
	}
	return n
}

// nextExpired is the first of the groups lo to hi past the endpoint's time
// limits, or -1.
func (m *metricsRun) nextExpired(lo, hi int) int {
	if m.g.Connection.GetDatadog() == nil {
		return -1
	}
	now := m.now()
	oldest, latest := now.Add(-drain.DatadogPointAge).Unix(), now.Add(drain.DatadogPointAhead).Unix()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := lo; i < hi; i++ {
		if at := m.refs[i].minute + 60; at < oldest || at > latest {
			return i
		}
	}
	return -1
}

// deliver sends groups lo to hi, and splits a refusal for good once. It
// returns how many leading groups are done with, sent or refused.
func (m *metricsRun) deliver(ctx context.Context, lo, hi int, split bool) (int, bool) {
	// The point limits are checked before every send, a refusal's halves
	// included, as its wait can take a minute past them.
	if lo += m.expire(lo, hi); lo == hi {
		return hi, true
	}
	// Every group is checked, against both limits: a group past them further
	// on, as a clock set back puts the newest minutes ahead, goes as the head
	// of a range of its own.
	if at := m.nextExpired(lo, hi); at > lo {
		done, ok := m.deliver(ctx, lo, at, split)
		if !ok || done < at {
			return done, ok
		}
		return m.deliver(ctx, at, hi, split)
	}
	res := m.sender.Send(ctx, m.batch, lo, hi, m.attempt)
	switch {
	case res.Auth:
		// One stop for the drain: its logs stop too.
		m.mu.Lock()
		m.code = "key"
		if m.d.stopDrain(m.g) != nil {
			m.code = "checkpoint"
		}
		m.mu.Unlock()
		if m.stop != nil {
			m.stop()
		}
		return lo, false
	case res.Retry:
		m.mu.Lock()
		defer m.mu.Unlock()
		m.attempt++
		m.next = time.Now().Add(res.Wait)
		m.code = res.Code
		return lo, true
	case res.Rejected == m.count(lo, hi) && res.Code != "" && split && hi-lo > 1:
		mid := (lo + hi) / 2
		done, ok := m.deliver(ctx, lo, mid, false)
		if !ok || done < mid {
			return done, ok
		}
		return m.deliver(ctx, mid, hi, false)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempt, m.next = 0, time.Time{}
	m.account(lo, hi, res.Rejected)
	m.code = "sending"
	if res.Rejected > 0 {
		m.code = "rejected"
	}
	return hi, true
}

func (m *metricsRun) count(lo, hi int) int {
	n := 0
	for _, r := range m.refs[lo:hi] {
		n += r.weight
	}
	return n
}

// shares splits rejected between groups of these weights in proportion,
// each share at most its group's weight, the shares adding up to rejected
// (or to every weight, when more were rejected than sent).
func shares(weights []int, rejected int) []int {
	total := 0
	for _, w := range weights {
		total += w
	}
	rejected = min(max(rejected, 0), total)
	out := make([]int, len(weights))
	if total == 0 {
		return out
	}
	left := rejected
	for i, w := range weights {
		out[i] = rejected * w / total
		left -= out[i]
	}
	for i, w := range weights {
		if left == 0 {
			break
		}
		more := min(left, w-out[i])
		out[i] += more
		left -= more
	}
	return out
}

// account counts a receipt between the sources of its groups, and marks the
// minutes any of whose points were accepted.
func (m *metricsRun) account(lo, hi, rejected int) {
	weights := make([]int, 0, hi-lo)
	for _, r := range m.refs[lo:hi] {
		weights = append(weights, r.weight)
	}
	for i, share := range shares(weights, rejected) {
		r := m.refs[lo+i]
		m.p.Rejected[r.source] += uint64(share)        //nolint:gosec // within the weight
		m.p.Sent[r.source] += uint64(r.weight - share) //nolint:gosec // within the weight
		if r.weight > share {
			for _, minute := range m.buf.Minutes {
				if minute.At == r.minute {
					minute.Accepted = true
				}
			}
		}
	}
}

// settle moves the buffer past the groups done with, and saves the place
// once a whole minute is. A minute any of whose points were accepted is the
// last accepted. The caller holds mu.
func (m *metricsRun) settle(done int) bool {
	for _, r := range m.refs[:done] {
		for _, minute := range m.buf.Minutes {
			if minute.At == r.minute {
				minute.Sent = max(minute.Sent, r.group+1)
			}
		}
	}
	moved := false
	for len(m.buf.Minutes) > 0 && m.buf.Minutes[0].Sent >= len(m.buf.Minutes[0].Groups) {
		minute := m.buf.Minutes[0]
		m.p.Through = max(m.p.Through, minute.At)
		if minute.Accepted {
			m.p.Last = max(m.p.Last, minute.At)
		}
		if minute.Short {
			// A minute that went out with series left out is said, as a
			// lost one is, for as long.
			m.shortTo = time.Now().Add(12 * time.Minute)
		}
		m.buf.Pop()
		moved = true
	}
	if moved || done > 0 {
		if m.p.save(m.path) != nil {
			m.code = "checkpoint"
			return false
		}
	}
	return true
}

// publish puts the metric state beside the drain's log state, for its
// DrainStatus.
func (m *metricsRun) publish() {
	m.mu.Lock()
	// A delivery problem first, then what the samples say of the reading,
	// which a delivery that went through doesn't clear.
	code := m.code
	switch {
	case code != "sending" && code != "rejected":
	case m.fit != "":
		code = m.fit
	case code == "sending" && time.Now().Before(m.lostTo):
		code = "lost"
	case code == "sending" && time.Now().Before(m.shortTo):
		code = "limit"
	}
	var sent, rejected, old uint64
	for _, n := range m.p.Sent {
		sent += n
	}
	for _, n := range m.p.Rejected {
		rejected += n
	}
	for _, n := range m.p.TooOld {
		old += n
	}
	st := &v.DrainMetrics{Sent: sent, Rejected: rejected, LostMinutes: m.p.Lost, LastMinute: m.p.Last, Code: code, Series: m.series, TooOld: old}
	m.mu.Unlock()
	m.d.mu.Lock()
	defer m.d.mu.Unlock()
	if m.d.metrics == nil {
		m.d.metrics = map[string]*v.DrainMetrics{}
	}
	m.d.metrics[m.g.ID] = st
}
