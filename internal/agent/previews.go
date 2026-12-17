// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
)

const previewInterval = 30 * time.Second

type previewIngress interface {
	PreviewRequests(context.Context) (ingress.PreviewTraffic, error)
	PreviewWaker(context.Context, string, string) error
	SyncPreviewWakers(context.Context, map[string]string) (map[string]string, error)
}

// All decisions, including admission and eviction, are serialized locally.
// Neither serving a request nor sending a hello waits for a Docker health check.
type previewManager struct {
	mu           sync.Mutex
	store        *desired.Store
	runtime      *container.Docker
	ingress      previewIngress
	held         *unfinished
	logger       *slog.Logger
	now          func() time.Time
	state        map[string]*sleepState
	saved        []byte
	snapshot     atomic.Pointer[agentv1.PreviewSleep]
	changed      chan struct{}
	dial         string
	server       *http.Server
	requests     chan string
	hosts        atomic.Pointer[map[string]string]
	pending      sync.Map
	parent       context.Context
	cancel       context.CancelFunc
	loops        sync.WaitGroup
	repairFailed bool
}

type sleepState struct {
	Project                         string
	Limit                           int64
	Idle                            time.Duration
	FromService                     bool
	Since, LastRequest, LastAttempt time.Time
	Counts                          map[string]uint64
	Generation                      string
	Dial                            string
	Required                        int64
	Reason                          string
	ExitCode                        int32
	Asleep, Stopping, Waking        bool
	HadServices                     bool
	Recovering                      bool
	// A stop receipt names an exact run, not just a service name. A person
	// starting and stopping even the same ID invalidates that receipt.
	Stops map[string]previewStop
	// One verdict per awake service. Only sleep can turn it into a
	// receipt authorizing a wake, after checking the exact run again.
	Exits map[string]previewStop `json:",omitempty"`
}

type previewStop struct {
	ID                    string
	Started, Finished     time.Time
	StopAccepted          bool
	RestartCount          int
	Manual, StartedByWake bool
}

func openPreviews(store *desired.Store, runtime *container.Docker, routes previewIngress, held *unfinished, logger *slog.Logger) (*previewManager, error) {
	data, damaged, err := store.KeptPreviews()
	if err != nil {
		return nil, err
	}
	m := &previewManager{
		store: store, runtime: runtime, ingress: routes, held: held, logger: logger, now: time.Now,
		state: map[string]*sleepState{}, saved: data, changed: make(chan struct{}, 1), requests: make(chan string, 64),
	}
	if len(data) > 0 {
		if err := m.decode(data); err != nil {
			store.DiscardPreviews(err)
			damaged = true
		}
	}
	if damaged {
		// Fence only authenticated preview routes until the first sample
		// can distinguish live upstreams from installed wakers.
		m.saved = nil
		m.state = map[string]*sleepState{}
		for _, ref := range store.Refs() {
			if ref.Kind != "route" {
				continue
			}
			rec, ok, err := store.Read(ref)
			var r resourcev1.Route
			if err != nil || !ok || proto.Unmarshal(rec.Spec, &r) != nil || !r.GetPreview() {
				continue
			}
			m.state[ref.Scope] = &sleepState{Asleep: true, Recovering: true, Reason: "recovery_pending", Since: m.now(), Counts: map[string]uint64{}, FromService: true}
		}
	}
	m.publish()
	return m, nil
}

func (m *previewManager) decode(data []byte) error {
	if err := json.Unmarshal(data, &m.state); err != nil {
		return err
	}
	if m.state == nil {
		return errors.New("missing preview sleep state")
	}
	for env, p := range m.state {
		if env == "" || p == nil || p.Counts == nil || p.Dial != "" && !validWaker(p.Dial) {
			return errors.New("invalid preview sleep state")
		}
	}
	return nil
}

func validWaker(dial string) bool {
	addr, err := netip.ParseAddrPort(dial)
	return err == nil && addr.Addr().Is4() && addr.Addr().IsLoopback() && addr.Port() != 0
}

func (p *sleepState) deadline() time.Time {
	if p.Asleep || p.Idle == 0 || p.Required > p.Limit {
		return time.Time{}
	}
	return p.Since.Add(p.Idle)
}

func (m *previewManager) publish() {
	out := &agentv1.PreviewSleep{}
	for _, env := range slices.Sorted(maps.Keys(m.state)) {
		p := m.state[env]
		s := &agentv1.PreviewSleepState{EnvironmentId: env, Asleep: p.Asleep, SleepReason: p.Reason}
		if p.Reason == "crashed" {
			s.SleepExitCode = p.ExitCode
		}
		required, allocation := p.Required, p.Limit>>30
		if required > p.Limit && required > 0 && allocation > 0 && allocation <= 32 {
			s.SleepReason, s.SleepExitCode = "over_budget", 0
			s.SleepRequiredBytes = uint64(required)
			s.SleepAllocationGib = uint32(allocation)
		}
		if !p.LastRequest.IsZero() {
			s.LastRequest = timestamppb.New(p.LastRequest)
		}
		if at := p.deadline(); !at.IsZero() {
			s.SleepsAt = timestamppb.New(at)
		}
		out.Previews = append(out.Previews, s)
	}
	out.Sequence = m.snapshot.Load().GetSequence()
	if proto.Equal(m.snapshot.Load(), out) {
		return
	}
	out.Sequence++
	m.snapshot.Store(out)
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

func (m *previewManager) asleep(env string) bool {
	return m.report(env).GetAsleep()
}

// The health monitor also sees Docker's stop events. Do not copy our
// own stop into the separate record of human intent. A later run of the
// same container is still observed. Defer a scan during transitions.
func (m *previewManager) sleepingRun(ref resource.Ref, c *docker.Container) bool {
	if !m.asleep(ref.Scope) {
		return false
	}
	if !m.mu.TryLock() {
		return true
	}
	defer m.mu.Unlock()
	p := m.state[ref.Scope]
	return p != nil && p.Asleep && (p.Recovering || p.Waking || p.Stops[ref.Name].canStart(c, false))
}

func (m *previewManager) report(env string) *agentv1.PreviewSleepState {
	for _, s := range m.snapshot.Load().GetPreviews() {
		if s.GetEnvironmentId() == env {
			return s
		}
	}
	return nil
}

func (m *previewManager) save() error {
	data, err := json.Marshal(m.state)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, m.saved) {
		if err := m.store.KeepPreviews(data); err != nil {
			return err
		}
		m.saved = data
	}
	m.publish()
	return nil
}

func previewIdle(raw string) (time.Duration, error) {
	if raw == "off" {
		return 0, nil
	}
	d, err := time.ParseDuration(cmp.Or(raw, "30m"))
	if err != nil || d < 10*time.Minute || d > 24*time.Hour {
		return 0, errors.New("invalid preview idle time")
	}
	return d, nil
}

// Replace the server's complete allocation set. An environment ID is unique
// to one generation. Independent policies in a project share a single budget.
func (m *previewManager) allocate(ctx context.Context, want *agentv1.PreviewAllocations) error {
	next := map[string]*sleepState{}
	for _, a := range want.GetProjects() {
		for env, idle := range a.GetSleepAfter() {
			p := &sleepState{Since: m.now(), Counts: map[string]uint64{}}
			if old := m.state[env]; old != nil {
				*p = *old
			}
			p.Project = a.GetProjectId()
			if !p.Recovering && p.Reason == "recovery_pending" {
				p.Reason = ""
			}
			p.Limit = int64(cmp.Or(a.GetMemoryGib(), 4)) << 30
			// A live policy overrides the value kept with the service. If
			// no override came down, use its spec when reading the work.
			p.FromService = idle == ""
			if !p.FromService || m.state[env] == nil {
				d, err := previewIdle(idle)
				if err != nil {
					return err
				}
				p.Idle = d
			}
			next[env] = p
		}
	}
	// A failed deployment or an older control plane can omit a generation
	// that's still running here. Its receipts live as long as its services.
	for _, ref := range m.store.Refs() {
		if ref.Kind == service.Kind && next[ref.Scope] == nil && m.state[ref.Scope] != nil {
			next[ref.Scope] = m.state[ref.Scope]
		}
	}
	for env, p := range m.state {
		if next[env] == nil && (p.Asleep || p.Stopping) {
			if err := m.ingress.PreviewWaker(ctx, env, ""); err != nil {
				// A retired generation must leave admission even if a
				// route cannot be reached during teardown.
				m.logger.Warn("cannot release preview routes", "error", err)
			}
		}
	}
	m.state = next
	m.manageLoop()
	if _, err := m.work(); err != nil {
		return err
	}
	return m.save()
}

func (m *previewManager) call(ctx context.Context, c *agentv1.Call) (*agentv1.PreviewSleep, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if a := c.GetPreviewAllocations(); a != nil {
		if err := m.allocate(ctx, a); err != nil {
			return nil, err
		}
	} else {
		req := c.GetPreviewPower()
		if err := m.power(ctx, req.GetEnvironmentId(), req.GetAsleep(), wakeOptions{startStopped: req.GetStartStopped()}); err != nil {
			return nil, err
		}
	}
	return m.snapshot.Load(), nil
}

// manageLoop runs under mu. Only servers with previews have a sampler.
// Release the port synchronously before another allocation can arrive.
func (m *previewManager) manageLoop() {
	if len(m.state) == 0 || m.parent != nil && m.parent.Err() != nil {
		m.stopLoop()
		return
	}
	if m.parent != nil && m.cancel == nil {
		ctx, cancel := context.WithCancel(m.parent)
		m.cancel = cancel
		m.loops.Go(func() { m.run(ctx) })
	}
}

func (m *previewManager) stopLoop() {
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	if m.server != nil {
		_ = m.server.Close()
		m.server = nil
		m.dial = ""
	}
}

func (m *previewManager) shutdown() {
	m.mu.Lock()
	m.parent = nil
	m.stopLoop()
	m.mu.Unlock()
	m.loops.Wait()
}

func (m *previewManager) run(ctx context.Context) {
	tick := time.NewTicker(previewInterval)
	defer tick.Stop()
	m.sample(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.sample(ctx)
		case env := <-m.requests:
			m.mu.Lock()
			op, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err := m.power(op, env, false, wakeOptions{request: true})
			cancel()
			m.mu.Unlock()
			m.pending.Delete(env)
			if err != nil {
				m.logger.Warn("cannot wake preview", "error", err)
			}
		}
	}
}

func (m *previewManager) listen(ctx context.Context) error {
	if m.server != nil {
		return nil
	}
	addr := "127.0.0.1:0"
	for _, p := range m.state {
		if p.Dial != "" {
			addr = p.Dial
			break
		}
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", addr)
	if err != nil && addr != "127.0.0.1:0" {
		// Another process took the port while the agent was down. The
		// startup sample will repoint every sleeping route to the new one.
		l, err = (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	}
	if err != nil {
		return err
	}
	m.dial = l.Addr().String()
	for _, p := range m.state {
		p.Dial = m.dial
	}
	m.server = &http.Server{Handler: m, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 16 << 10}
	server := m.server
	go func() {
		if err := server.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			m.logger.Error("preview listener stopped", "error", err)
		}
	}()
	return nil
}

func (m *previewManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if hosts := m.hosts.Load(); hosts != nil {
		if env := (*hosts)[strings.ToLower(host)]; env != "" {
			if _, pending := m.pending.LoadOrStore(env, true); !pending {
				select {
				case m.requests <- env:
				default:
					m.pending.Delete(env)
				}
			}
		}
	}
	w.Header().Set("Retry-After", "5")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Robots-Tag", "noindex")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta http-equiv="refresh" content="5"><title>Waking preview</title><h1>Waking preview</h1><p>This page will reload in 5 seconds.</p></html>`))
}

// Only verified preview services and routes in the sealed desired cache
// participate. Docker labels alone can never enroll a workload.
type previewWork struct {
	refs   []resource.Ref
	routes []resource.Ref
	hosts  []string
	bytes  int64
	memory map[string]int64
}

func (m *previewManager) work() (map[string]*previewWork, error) {
	all := map[string]*previewWork{}
	for env := range m.state {
		all[env] = &previewWork{memory: map[string]int64{}}
	}
	for _, ref := range m.store.Refs() {
		w := all[ref.Scope]
		if w == nil || ref.Kind != "route" && ref.Kind != service.Kind {
			continue
		}
		rec, ok, err := m.store.Read(ref)
		if err != nil {
			return nil, err
		}
		if !ok || rec.Spec == nil {
			continue
		}
		if ref.Kind == "route" {
			var r resourcev1.Route
			if err := proto.Unmarshal(rec.Spec, &r); err != nil {
				return nil, err
			}
			if r.GetPreview() {
				w.hosts = append(w.hosts, r.GetDomain())
				w.routes = append(w.routes, ref)
			}
			continue
		}
		var s resourcev1.Service
		if err := proto.Unmarshal(rec.Spec, &s); err != nil {
			return nil, err
		}
		if !s.GetPreview() {
			continue
		}
		if p := m.state[ref.Scope]; p.FromService {
			d, err := previewIdle(s.GetSleepAfter())
			if err != nil {
				return nil, err
			}
			p.Idle = d
		}
		size, err := container.ParseMemory(cmp.Or(s.GetApp().GetResources().GetMemory(), "512M"))
		if err != nil || size <= 0 || w.bytes > 1<<62-size {
			return nil, fmt.Errorf("invalid memory limit for preview service %s", ref.Name)
		}
		w.bytes += size
		w.memory[ref.Name] = size
		w.refs = append(w.refs, ref)
	}
	for env, w := range all {
		p := m.state[env]
		p.Required = w.bytes
		p.HadServices = p.HadServices || len(w.refs) > 0
	}
	return all, nil
}

func (m *previewManager) sample(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.state) == 0 || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	all, err := m.work()
	if err != nil {
		m.logger.Warn("cannot read preview services", "error", err)
		return
	}
	// Teardown can finish after the final allocation update. A fresh
	// allocation, on the other hand, may precede its first service.
	for env, w := range all {
		if p := m.state[env]; p.HadServices && len(w.refs) == 0 {
			if len(w.hosts) > 0 {
				if e := m.ingress.PreviewWaker(ctx, env, ""); e != nil {
					m.logger.Warn("cannot release preview routes", "error", e)
				}
			}
			delete(m.state, env)
			delete(all, env)
		}
	}
	if len(m.state) == 0 {
		m.manageLoop()
	}
	m.sampleExits(ctx, all)
	var traffic ingress.PreviewTraffic
	if m.routeHosts(all) {
		repairErr := m.repairRoutes(ctx, all)
		if repairErr != nil && !m.repairFailed {
			m.logger.Warn("cannot repair preview routes", "error", repairErr)
		}
		m.repairFailed = repairErr != nil
		traffic, err = m.ingress.PreviewRequests(ctx)
	}
	now := m.now()
	for env, w := range all {
		p := m.state[env]
		// No wake can still be in flight while we hold mu. A persisted
		// Waking means the agent restarted or cleanup was interrupted.
		if p.Stopping || p.Waking {
			if p.Waking && p.Reason == "" {
				p.Reason = "interrupted"
				p.LastAttempt = time.Time{}
			}
			if e := m.sleep(ctx, env, w); e != nil {
				m.logger.Warn("cannot finish putting preview to sleep", "error", e)
			}
			continue
		}
		if p.Asleep {
			continue
		}
		if err != nil && len(w.hosts) > 0 || len(w.refs) == 0 {
			continue
		}
		for _, host := range w.hosts {
			if traffic.Active(host, p.Generation, p.Counts[host]) {
				p.LastRequest, p.Since = now, now
			}
			p.Counts[host] = traffic.Counts[host]
		}
		p.Generation = traffic.Generation
		if at := p.deadline(); !at.IsZero() && !now.Before(at) {
			if e := m.sleep(ctx, env, w); e != nil {
				m.logger.Warn("cannot sleep preview", "error", e)
			}
		}
	}
	if err := m.save(); err != nil {
		m.logger.Error("cannot save preview activity", "error", err)
	}
}

// Docker only keeps the last 256 events across the whole server. Classify
// exits while their history is still available, even on a busy preview.
func (m *previewManager) sampleExits(ctx context.Context, all map[string]*previewWork) {
	awake := map[[2]string]resource.Ref{}
	for env, w := range all {
		p := m.state[env]
		if p.Asleep || p.Stopping || p.Waking {
			continue
		}
		maps.DeleteFunc(p.Exits, func(name string, _ previewStop) bool { return w.memory[name] == 0 })
		for _, ref := range w.refs {
			awake[[2]string{docker.Project(env), ref.Name}] = ref
		}
	}
	if len(awake) == 0 {
		return
	}
	// Labels narrow the search, but a rollout can leave several containers
	// with the same labels. Resolve each service once, just as sleep does.
	exited, err := m.runtime.Client.ListContainers(ctx, map[string][]string{
		"status": {"exited"}, "label": {binding.PreviewLabelKey + "=true"},
	})
	if err != nil {
		m.logger.Warn("cannot list exited previews", "error", err)
		return
	}
	for i := range exited {
		s := &exited[i]
		key := [2]string{s.Labels[docker.LabelProject], s.Labels[docker.LabelService]}
		ref, ok := awake[key]
		if !ok || s.State != "exited" {
			continue
		}
		delete(awake, key)
		c, err := m.previewContainer(ctx, ref)
		if err != nil {
			m.logger.Warn("cannot inspect exited preview", "error", err)
			continue
		}
		p := m.state[ref.Scope]
		if c.State.Status != "exited" || p.Exits[ref.Name].sameRun(c) {
			continue
		}
		exit := manualStop(c)
		if !m.runtime.HasSavedStopOrPause(c.ID) {
			crashed, err := m.previewCrashed(ctx, c)
			if err != nil {
				m.logger.Warn("cannot classify preview exit", "error", err)
				continue
			}
			exit.Manual = !crashed
		}
		if p.Exits == nil {
			p.Exits = map[string]previewStop{}
		}
		p.Exits[ref.Name] = exit
	}
}

// Repair all steady-state routes with one config read. A failed repair
// must not prevent scraping counts or deciding to sleep an idle preview.
func (m *previewManager) repairRoutes(ctx context.Context, all map[string]*previewWork) error {
	want := map[string]string{}
	for env, w := range all {
		p := m.state[env]
		if len(w.hosts) == 0 || p.Recovering || p.Waking || p.Stopping {
			continue
		}
		if p.Asleep {
			if err := m.listen(ctx); err != nil {
				return err
			}
			want[env] = m.dial
		} else {
			want[env] = ""
		}
	}
	found, err := m.ingress.SyncPreviewWakers(ctx, want)
	if found == nil {
		return err
	}
	for env, w := range all {
		p := m.state[env]
		if !p.Recovering {
			continue
		}
		dial := found[docker.Project(env)]
		if dial == "" {
			p.Asleep, p.Recovering, p.Reason = false, false, ""
			continue
		}
		if !validWaker(dial) {
			return errors.New("invalid preview waker address")
		}
		p.Dial = dial
		if e := m.listen(ctx); e != nil {
			return e
		}
		if m.dial != dial {
			if e := m.ingress.PreviewWaker(ctx, env, m.dial); e != nil {
				err = errors.Join(err, e)
				continue
			}
		}
		p.Dial = m.dial
		if e := m.recoverStops(ctx, p, w); e != nil {
			err = errors.Join(err, e)
		}
	}
	return err
}

// Never start anything on discovery. Rebuild exact receipts only for
// labeled containers with a known run and no evidence of a person's stop.
func (m *previewManager) recoverStops(ctx context.Context, p *sleepState, w *previewWork) error {
	if len(w.refs) == 0 {
		return errors.New("no preview services to recover")
	}
	release, err := m.claim(w)
	if err != nil {
		return err
	}
	defer release()
	containers, err := m.containers(ctx, w)
	if err != nil {
		return err
	}
	stops := map[string]previewStop{}
	canRun := false
	for _, ref := range w.refs {
		c := containers[ref.Name]
		st, ok := m.store.Stands(ref)
		if !ok || st.Unsure != "" || st.Lost || c.State.Paused || c.State.Restarting {
			return errors.New("cannot establish preview container state")
		}
		if c.State.Running {
			canRun = true
			continue
		}
		if c.State.Status != "exited" || c.State.StartedAt.IsZero() || c.State.FinishedAt.Before(c.State.StartedAt) {
			return errors.New("cannot establish preview container stop time")
		}
		stop := manualStop(c)
		err := m.runtime.WithDesiredRunState(c.ID, func(intent resourcev1.DesiredRunState) error {
			stop.Manual = st.Stopped || intent == resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED || intent == resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED
			return nil
		})
		if err != nil {
			return err
		}
		stops[ref.Name] = stop
		canRun = canRun || !stop.Manual
	}
	p.Stops, p.Recovering = stops, false
	if !canRun {
		p.Reason = "manual_stop"
	} else if p.Project != "" {
		p.Reason = ""
	}
	return nil
}

func (m *previewManager) routeHosts(all map[string]*previewWork) bool {
	hosts := map[string]string{}
	for env, w := range all {
		for _, host := range w.hosts {
			hosts[host] = env
		}
	}
	m.hosts.Store(&hosts)
	return len(hosts) > 0
}

type wakeOptions struct {
	request      bool
	startStopped bool
	apply        *agentv1.DesiredResource
}

func (m *previewManager) power(ctx context.Context, env string, asleep bool, opts wakeOptions) error {
	p := m.state[env]
	if p == nil {
		return errors.New("the preview is not on this server")
	}
	if p.Stopping && !asleep {
		return errors.New("the preview is still going to sleep. Try again in a moment")
	}
	if p.Asleep == asleep && !p.Stopping && !p.Waking {
		return nil
	}
	now := m.now()
	if opts.request && now.Sub(p.LastAttempt) < previewInterval {
		return nil
	}
	if p.Recovering || p.Project == "" {
		return errors.New("the agent is restoring preview state. Try again when it reconnects")
	}
	all, err := m.work()
	if err != nil {
		return err
	}
	m.routeHosts(all)
	w := all[env]
	if len(w.refs) == 0 {
		return errors.New("the preview has no services on this server")
	}
	if asleep {
		return m.sleep(ctx, env, w)
	}
	if opts.request {
		p.LastRequest, p.LastAttempt = now, now
		if err := m.save(); err != nil {
			return err
		}
	}
	if ref := opts.apply.GetResource(); ref.GetKind() == string(service.Kind) {
		var incoming resourcev1.Service
		if err := proto.Unmarshal(opts.apply.GetSpec(), &incoming); err != nil {
			return err
		}
		size, err := container.ParseMemory(cmp.Or(incoming.GetApp().GetResources().GetMemory(), "512M"))
		if !incoming.GetPreview() || err != nil || size <= 0 || w.bytes-w.memory[ref.GetName()] > 1<<62-size {
			return fmt.Errorf("invalid preview service or memory limit for %s", ref.GetName())
		}
		w.bytes += size - w.memory[ref.GetName()]
	}
	return m.wake(ctx, env, all, opts)
}

func (m *previewManager) admit(ctx context.Context, env string, all map[string]*previewWork) error {
	p := m.state[env]
	left := p.Limit - all[env].bytes
	if left < 0 {
		return errors.New("this preview needs more memory than its project's allocation. Raise the allocation in preview rules")
	}
	var candidates []string
	for id, other := range m.state {
		if id == env || other.Project != p.Project || other.Asleep && !other.Waking {
			continue
		}
		// Evicting a preview too large to wake would strand it. It
		// still consumes the project's allocation while it is awake.
		if all[id].bytes > other.Limit {
			return errors.New("another preview exceeds this project's allocation. Raise the allocation in preview rules or lower its memory limits")
		}
		left -= all[id].bytes
		candidates = append(candidates, id)
	}
	slices.SortFunc(candidates, func(a, b string) int { return cmp.Or(m.state[a].Since.Compare(m.state[b].Since), cmp.Compare(a, b)) })
	for _, id := range candidates {
		if left >= 0 {
			break
		}
		if err := m.sleep(ctx, id, all[id]); err != nil {
			return err
		}
		left += all[id].bytes
	}
	return nil
}

func (m *previewManager) claim(w *previewWork) (func(), error) {
	var steps []*step
	release := func() {
		for _, s := range steps {
			m.held.end(s)
		}
	}
	for _, ref := range slices.Concat(w.refs, w.routes) {
		s, ok := m.held.claim(ref)
		if !ok {
			release()
			return nil, errors.New("the preview is changing. Try again when the deployment finishes")
		}
		steps = append(steps, s)
	}
	return release, nil
}

func (m *previewManager) previewContainer(ctx context.Context, ref resource.Ref) (*docker.Container, error) {
	target := service.Target(ref)
	c, err := m.runtime.Client.ServiceContainer(ctx, target.Project, target.Service)
	if err != nil {
		return nil, err
	}
	if c.Config.Labels[binding.PreviewLabelKey] != "true" {
		return nil, errors.New("the container is not marked as a preview")
	}
	return c, nil
}

// Check the entire generation before redirecting any route or stopping a
// service. Never use a service name as authority to start a replacement.
func (m *previewManager) containers(ctx context.Context, w *previewWork) (map[string]*docker.Container, error) {
	byName := make(map[string]*docker.Container, len(w.refs))
	for _, ref := range w.refs {
		c, err := m.previewContainer(ctx, ref)
		if err != nil {
			return nil, err
		}
		byName[ref.Name] = c
	}
	return byName, nil
}

func (m *previewManager) holdRoutes(ctx context.Context, env string, w *previewWork) error {
	if len(w.hosts) == 0 {
		return nil
	}
	if err := m.listen(ctx); err != nil {
		return err
	}
	m.state[env].Dial = m.dial
	return m.ingress.PreviewWaker(ctx, env, m.dial)
}

func (m *previewManager) sleep(ctx context.Context, env string, w *previewWork) error {
	release, err := m.claim(w)
	if err != nil {
		return err
	}
	defer release()
	return m.sleepHeld(ctx, env, w)
}

func (m *previewManager) sleepHeld(ctx context.Context, env string, w *previewWork) error {
	containers, err := m.containers(ctx, w)
	if err != nil {
		return err
	}
	p := m.state[env]
	if err := m.holdRoutes(ctx, env, w); err != nil {
		return err
	}
	// A partial stop counts against the budget until every stop is
	// confirmed. Resume it on the next tick, including after a restart.
	p.Stopping = true
	if p.Stops == nil {
		p.Stops = map[string]previewStop{}
	}
	if err := m.save(); err != nil {
		return err
	}
	for _, ref := range w.refs {
		c := containers[ref.Name]
		previous := p.Stops[ref.Name]
		saved := m.runtime.HasSavedStopOrPause(c.ID)
		if !c.State.Running && !saved && previous.canStart(c, false) {
			continue
		}
		stop := manualStop(c)
		if !saved && !c.State.Running && c.State.Status == "exited" {
			// A successful stop names the exact run Docker stopped. The server
			// clock may have changed between our request and FinishedAt.
			switch {
			case previous.StopAccepted && previous.ID == c.ID && previous.Started.Equal(c.State.StartedAt):
				stop.Manual = false
			case !p.Waking || previous.wakeRun(c):
				// A failed events read settles nothing: the stop resumes on the
				// next tick rather than recording a crash as a person's stop.
				exit := p.Exits[ref.Name]
				crashed := !exit.Manual
				if !exit.sameRun(c) {
					crashed, err = m.previewCrashed(ctx, c)
					if err != nil {
						return err
					}
				}
				if crashed {
					stop.Manual = false
					p.Reason = "crashed"
					p.ExitCode = int32(c.State.ExitCode) //nolint:gosec // process exit code
				}
			}
		}
		if c.State.Running && !c.State.Paused && !saved {
			stopped, err := m.runtime.Client.StopRunningContainer(ctx, c.ID, 10*time.Second)
			if err != nil {
				return err
			}
			if stopped {
				// Persist the acknowledgement before inspecting the stopped run.
				stop.StopAccepted = true
				p.Stops[ref.Name] = stop
				if err := m.save(); err != nil {
					return err
				}
			}
			after, err := m.runtime.Client.InspectContainer(ctx, c.ID)
			if err != nil {
				return err
			}
			if after.State.Running || !after.State.StartedAt.Equal(c.State.StartedAt) {
				return errors.New("the preview changed while stopping")
			}
			stop = manualStop(after)
			stop.Manual = !stopped || m.runtime.HasSavedStopOrPause(c.ID)
			c = after
		}
		p.Stops[ref.Name] = stop
		if stop.Manual && !c.State.Running {
			if err := m.markManual(ref); err != nil {
				return err
			}
		}
		if err := m.save(); err != nil {
			return err
		}
	}
	if len(w.refs) > 0 && !slices.ContainsFunc(w.refs, func(ref resource.Ref) bool { return !p.Stops[ref.Name].Manual }) {
		p.Reason = "manual_stop"
	}
	p.Asleep, p.Stopping, p.Waking = true, false, false
	p.Exits = nil
	return m.save()
}

func (m *previewManager) markManual(ref resource.Ref) error {
	if st, ok := m.store.Stands(ref); ok && !st.Down() {
		return m.store.Seen(ref, desired.Standing{Stopped: true, Volumes: st.Volumes}, m.now())
	}
	return nil
}

// An exit code alone cannot distinguish a crash from a person's stop.
// Only claim a run with a complete event history and a policy that can
// leave a failed process down. Docker sets OOMKilled for a kernel kill.
func (m *previewManager) previewCrashed(ctx context.Context, c *docker.Container) (bool, error) {
	switch c.HostConfig.RestartPolicy.Name {
	case "", "no", "on-failure":
	default:
		return false, nil
	}
	if !c.State.OOMKilled && (c.State.ExitCode == 0 || c.State.ExitCode == 137 || c.State.ExitCode == 143) {
		return false, nil
	}
	events, err := m.runtime.Client.PastEvents(ctx, m.now())
	if err != nil {
		return false, fmt.Errorf("read Docker's events for %s: %w", c.ID, err)
	}
	end := containerEndings(events, []string{c.ID})[0]
	return end.started && end.died && !end.stopped && (end.exitCode == "" || end.exitCode == strconv.Itoa(c.State.ExitCode)), nil
}

func manualStop(c *docker.Container) previewStop {
	return previewStop{ID: c.ID, Started: c.State.StartedAt, Finished: c.State.FinishedAt, RestartCount: c.RestartCount, Manual: true}
}

func (s previewStop) wakeRun(c *docker.Container) bool {
	return s.StartedByWake && s.ID == c.ID && (s.Started.Equal(c.State.StartedAt) ||
		c.State.StartedAt.After(s.Started) && c.RestartCount > s.RestartCount)
}

func (s previewStop) canStart(c *docker.Container, confirmed bool) bool {
	return (!s.Manual || confirmed) && s.sameRun(c)
}

func (s previewStop) sameRun(c *docker.Container) bool {
	return s.ID == c.ID && s.Started.Equal(c.State.StartedAt) && s.Finished.Equal(c.State.FinishedAt)
}

func (m *previewManager) wake(ctx context.Context, env string, all map[string]*previewWork, opts wakeOptions) error {
	w := all[env]
	release, err := m.claim(w)
	if err != nil {
		return err
	}
	defer release()
	containers, err := m.containers(ctx, w)
	if err != nil {
		return err
	}
	p := m.state[env]
	// Confirmation is valid only for the recorded stops of this
	// generation. A replacement or a later stop needs a new decision.
	opts.startStopped = opts.startStopped && p.Reason == "manual_stop"
	if p.Stops == nil {
		p.Stops = map[string]previewStop{}
	}
	canRun := false
	for name, c := range containers {
		if !c.State.Paused && (c.State.Running || p.Stops[name].canStart(c, opts.startStopped) && !m.runtime.HasSavedStopOrPause(c.ID)) {
			canRun = true
			break
		}
	}
	if !canRun {
		for _, ref := range w.refs {
			c := containers[ref.Name]
			p.Stops[ref.Name] = manualStop(c)
			if !c.State.Running {
				if err := m.markManual(ref); err != nil {
					return err
				}
			}
		}
		p.Reason, p.Waking = "manual_stop", false
		return m.save()
	}
	// Only evict another preview once this generation has passed
	// preflight and remains held against a concurrent deployment.
	if err := m.admit(ctx, env, all); err != nil {
		return err
	}
	p.Waking = true
	p.Reason = ""
	if err := m.save(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := m.startAndCheck(ctx, env, w, containers, opts); err != nil {
		// Keep the waker installed and restore receipts even when the call
		// deadline itself expired. A failed cleanup resumes on the next tick.
		p.Reason = "health_failed"
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer done()
		return errors.Join(err, m.sleepHeld(cleanup, env, w))
	}
	return m.save()
}

func (m *previewManager) startAndCheck(ctx context.Context, env string, w *previewWork, containers map[string]*docker.Container, opts wakeOptions) error {
	p := m.state[env]
	check := map[container.Target]*docker.Container{}
	for _, ref := range w.refs {
		target := service.Target(ref)
		c := containers[ref.Name]
		stop := p.Stops[ref.Name]
		if c.State.Running && !c.State.Paused {
			check[target] = c
			continue
		}
		err := m.runtime.WithDesiredRunState(c.ID, func(intent resourcev1.DesiredRunState) error {
			current, err := m.runtime.Client.InspectContainer(ctx, c.ID)
			if err != nil {
				return err
			}
			if !stop.canStart(current, opts.startStopped) || current.State.Paused || current.State.Running || intent == resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED || intent == resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED {
				p.Stops[ref.Name] = manualStop(current)
				if !current.State.Running {
					if err := m.markManual(ref); err != nil {
						return err
					}
				}
				return m.save()
			}
			if err := m.runtime.StartMountedContainer(ctx, current); err != nil {
				return err
			}
			started, err := m.runtime.Client.InspectContainer(ctx, c.ID)
			if err != nil {
				return err
			}
			p.Stops[ref.Name] = previewStop{ID: c.ID, Started: started.State.StartedAt, RestartCount: started.RestartCount, StartedByWake: true}
			check[target] = started
			if stop.Manual {
				if st, ok := m.store.Stands(ref); ok {
					if err := m.store.Seen(ref, desired.Standing{Volumes: st.Volumes}, m.now()); err != nil {
						return err
					}
				}
			}
			return m.save()
		})
		if err != nil {
			return err
		}
	}
	if len(check) == 0 {
		p.Reason, p.Waking = "manual_stop", false
		return nil
	}
	// A deployment owns its health check. The version it is replacing
	// may be the very thing that cannot become healthy.
	if opts.apply == nil {
		for target, c := range check {
			if err := m.runtime.HealthyAfterWake(ctx, target, c); err != nil {
				return err
			}
		}
	} else {
		p.Required = w.bytes
	}
	if len(w.hosts) > 0 {
		if err := m.ingress.PreviewWaker(ctx, env, ""); err != nil {
			return err
		}
	}
	p.Asleep, p.Waking = false, false
	p.Since = m.now()
	return nil
}
