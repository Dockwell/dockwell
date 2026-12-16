// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/resource/service"
)

type sleepRoutes struct {
	generation string
	counts     map[string]uint64
	dial       map[string]string
}

func (r *sleepRoutes) PreviewRequests(context.Context) (ingress.PreviewTraffic, error) {
	return ingress.PreviewTraffic{Counts: maps.Clone(r.counts), Generation: r.generation}, nil
}

func (r *sleepRoutes) PreviewWaker(_ context.Context, env, dial string) error {
	r.dial[env] = dial
	return nil
}

func testPreviewManager(t *testing.T, store *desired.Store, c *docker.Client, r *sleepRoutes) *previewManager {
	t.Helper()
	rt := &container.Docker{Client: c, Settle: time.Millisecond, Poll: time.Millisecond, HealthWait: time.Second, Soak: -1}
	m, err := openPreviews(store, rt, r, newUnfinished(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.server != nil {
			_ = m.server.Close()
		}
	})
	return m
}

func sleepSpec(image string) *resourcev1.Service {
	return &resourcev1.Service{Preview: true, SleepAfter: "10m", Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: image, Resources: &resourcev1.Resources{Memory: "512M"}}}}
}

func keepPreviewRoute(t *testing.T, s *desired.Store, env, name string) {
	t.Helper()
	b, err := resource.Encode(&resourcev1.Route{Preview: true, Domain: name + ".preview.example.com", Service: "web", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Keep(desired.Record{Ref: resource.Ref{Kind: "route", Scope: env, Name: name}, Revision: 1, Spec: b}); err != nil {
		t.Fatal(err)
	}
}

func setPreviewBudget(t *testing.T, m *previewManager, envs map[string]string) {
	t.Helper()
	if err := m.allocate(t.Context(), &agentv1.PreviewAllocations{Projects: []*agentv1.PreviewAllocation{{ProjectId: "project", MemoryGib: 1, SleepAfter: envs}}}); err != nil {
		t.Fatal(err)
	}
}

func previewRequest(t *testing.T, dial, host string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+dial+"/wake", http.NoBody)
	if err != nil {
		t.Error(err)
		return
	}
	req.Host = host
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "5" || !strings.Contains(string(body), `content="5"`) || strings.ContainsAny(string(body), "!") || strings.Contains(string(body), standEnv) || strings.Contains(string(body), host) {
		t.Errorf("response %d: %s (%v)", res.StatusCode, body, err)
	}
}

func TestPreviewIdleRestartAndRequestFloodWithoutControl(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: "service", Scope: standEnv, Name: "web"}
	s.run(t, ref, sleepSpec("nginx:1.27"), nil)
	keepPreviewRoute(t, s.store, standEnv, "first")
	keepPreviewRoute(t, s.store, standEnv, "second")
	routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	now := time.Now()
	m.now = func() time.Time { return now }
	setPreviewBudget(t, m, map[string]string{standEnv: ""}) // use the sealed service’s 10m policy
	now = now.Add(10 * time.Minute)
	routes.counts["second.preview.example.com"] = 1
	m.sample(t.Context())
	if m.asleep(standEnv) {
		t.Fatal("a request to the second route did not reset the idle clock")
	}
	now = now.Add(10 * time.Minute)
	routes.generation = "unrelated reload"
	routes.dial[standEnv] = "127.0.0.1:12345"
	m.sample(t.Context())
	if m.asleep(standEnv) || routes.dial[standEnv] != "" || !m.state[standEnv].LastRequest.Equal(now) {
		t.Fatal("lost equal-count activity after reload or failed to repair awake routes")
	}
	now = now.Add(10 * time.Minute)
	m.sample(t.Context())
	if !m.asleep(standEnv) {
		t.Fatal("did not go to sleep")
	}
	s.r.cfg.previews = m
	s.pass(t)
	name := service.ContainerName(ref)
	if s.e.Container(name).State.Running {
		t.Fatal("offline reconciliation restarted a sleeping preview")
	}
	if err := m.server.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := desired.Open(s.dir, "srv_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	restarted := testPreviewManager(t, store, s.e.Client(), routes)
	if !proto.Equal(m.snapshot.Load().GetPreviews()[0], restarted.snapshot.Load().GetPreviews()[0]) {
		t.Fatal("lost last request or sleep state")
	}
	restarted.sample(t.Context())
	dial := routes.dial[standEnv]
	if dial != m.dial || !strings.HasPrefix(dial, "127.0.0.1:") {
		t.Fatal(dial)
	}
	before := s.e.Started(name)
	previewRequest(t, dial, "not-a-preview.example.com")
	if len(restarted.requests) != 0 {
		t.Fatal("queued a wake for an unknown host")
	}
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			previewRequest(t, dial, []string{"first.preview.example.com", "second.preview.example.com"}[i%2])
		})
	}
	wg.Wait()
	if len(restarted.requests) != 1 {
		t.Fatalf("queued %d wakes", len(restarted.requests))
	}
	ctx, cancel := context.WithCancel(t.Context())
	wg.Go(func() { restarted.run(ctx) })
	until := time.Now().Add(5 * time.Second)
	for restarted.asleep(standEnv) && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	wg.Wait()
	if restarted.asleep(standEnv) || s.e.Started(name) != before+1 || routes.dial[standEnv] != "" {
		t.Fatal("request did not restore the original service exactly once")
	}
}

func TestPreviewAllocationLRUAndManualStop(t *testing.T) {
	s := newStand(t)
	routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	now := time.Now()
	m.now = func() time.Time { return now }
	envs := map[string]string{"env_a": "off", "env_b": "off", "env_c": "off"}
	for env := range envs {
		s.run(t, resource.Ref{Kind: "service", Scope: env, Name: "web"}, sleepSpec("nginx:1.27"), nil)
	}
	other := resource.Ref{Kind: "service", Scope: "env_other", Name: "web"}
	normal := sleepSpec("nginx:1.27")
	normal.Preview = false
	normal.SleepAfter = ""
	s.run(t, other, normal, nil)
	s.run(t, resource.Ref{Kind: service.Kind, Scope: "env_neighbor", Name: "web"}, sleepSpec("nginx:1.27"), nil)
	if err := m.allocate(t.Context(), &agentv1.PreviewAllocations{Projects: []*agentv1.PreviewAllocation{
		{ProjectId: "project", MemoryGib: 1, SleepAfter: envs},
		{ProjectId: "other", SleepAfter: map[string]string{"env_neighbor": "off"}},
	}}); err != nil {
		t.Fatal(err)
	}
	m.state["env_neighbor"].Since = now.Add(-2 * time.Hour)
	if m.state["env_neighbor"].Limit != 4<<30 {
		t.Fatal("default budget is not 4 GiB")
	}
	power := func(env string, asleep bool) {
		t.Helper()
		if err := m.power(t.Context(), env, asleep, false); err != nil {
			t.Fatal(err)
		}
	}
	power("env_c", true)
	m.state["env_b"].Since = now.Add(-time.Hour)
	power("env_c", false)
	if !m.asleep("env_b") || m.asleep("env_a") || m.asleep("env_c") || m.asleep("env_neighbor") {
		t.Fatal("did not evict only the least recently used preview")
	}
	power("env_c", true)
	if err := m.power(t.Context(), "env_c", false, false); err == nil {
		t.Fatal("second start allowed within 30 seconds")
	}
	now = now.Add(24 * time.Hour)
	m.sample(t.Context())
	if m.asleep("env_a") {
		t.Fatal("idle sleep off was ignored")
	}
	name := docker.ContainerName(docker.Project("env_a"), "web")
	s.e.Stop(name)
	keepPreviewRoute(t, s.store, "env_a", "manual")
	power("env_a", true)
	power("env_a", false)
	if !m.asleep("env_a") || routes.dial["env_a"] == "" || m.report("env_a").GetSleepReason() != "manual_stop" || s.e.Container(name).State.Running || !m.state["env_a"].Stops["web"].Manual {
		t.Fatal("a person's stop was not preserved")
	}
	if err := m.power(t.Context(), other.Scope, true, false); err == nil || !s.e.Container(service.ContainerName(other)).State.Running {
		t.Fatal("ordinary workload was affected")
	}
	// Even another run of the same ID has no authority from an earlier stop.
	now = now.Add(time.Minute)
	name = docker.ContainerName(docker.Project("env_b"), "web")
	if err := s.e.Client().StartContainer(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	s.e.Stop(name)
	power("env_b", false)
	if s.e.Container(name).State.Running {
		t.Fatal("started a later run stopped by a person")
	}
}

func TestPreviewWakeWithoutControlOnRealDocker(t *testing.T) {
	c := dockertest.Real(t)
	env := dockertest.Scope(t)
	dockertest.Cleanup(t, c, docker.Project(env))
	const image = "nginx:1.27-alpine"
	if err := c.PullImage(t.Context(), image, nil); err != nil {
		t.Fatal(err)
	}
	rt := &container.Docker{Client: c}
	local := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
	ref := resource.Ref{Kind: service.Kind, Scope: env, Name: "web"}
	spec := sleepSpec(image)
	steps, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.Apply(t.Context(), steps[0], spec); err != nil {
		t.Fatal(err)
	}
	store, err := desired.Open(t.TempDir(), "srv", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := resource.Encode(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Keep(desired.Record{Ref: ref, Spec: b, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	keepPreviewRoute(t, store, env, "web")
	routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
	m := testPreviewManager(t, store, c, routes)
	setPreviewBudget(t, m, map[string]string{env: "10m"})
	if err := m.power(t.Context(), env, true, false); err != nil {
		t.Fatal(err)
	}
	before, err := c.ServiceContainer(t.Context(), docker.Project(env), "web")
	if err != nil || before.State.Running {
		t.Fatalf("stop: %v", err)
	}
	previewRequest(t, routes.dial[env], "web.preview.example.com")
	select {
	case id := <-m.requests:
		if err := m.power(t.Context(), id, false, true); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("no wake queued")
	}
	after, err := c.InspectContainer(t.Context(), before.ID)
	if err != nil || !after.State.Running {
		t.Fatalf("wake: %v", err)
	}
}

func TestPreviewWakeWaitsForHealthAndFitsBudget(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	spec := sleepSpec("nginx:1.27")
	spec.GetApp().Resources.Memory = "2G"
	s.run(t, ref, spec, nil)
	keepPreviewRoute(t, s.store, standEnv, "web")
	routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	now := time.Now()
	m.now = func() time.Time { return now }
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	now = now.Add(15 * time.Minute)
	m.sample(t.Context())
	state := m.report(standEnv)
	if state.GetAsleep() || state.GetSleepsAt() != nil || state.GetSleepReason() != "over_budget" || state.GetSleepRequiredBytes() != 2<<30 || state.GetSleepAllocationGib() != 1 {
		t.Fatalf("oversized preview should stay awake: %v", state)
	}
	if err := m.power(t.Context(), standEnv, true, false); err != nil {
		t.Fatal(err)
	}
	name := service.ContainerName(ref)
	if err := m.power(t.Context(), standEnv, false, true); err == nil || s.e.Container(name).State.Running {
		t.Fatal("started a preview larger than its allocation")
	}
	// With enough memory the preview can start but must pass health
	// before receiving traffic. Failed attempts return to sleep.
	now = now.Add(previewInterval)
	m.state[standEnv].Limit = 4 << 30
	// Resume after a restart between starting and checking the container.
	if err := s.e.Client().StartContainer(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	s.e.SetHealth(name, "unhealthy", "still recovering")
	starts := s.e.Started(name)
	if err := m.power(t.Context(), standEnv, false, true); err == nil || routes.dial[standEnv] == "" || !m.asleep(standEnv) {
		t.Fatal("released an unhealthy upstream")
	}
	if s.e.Container(name).State.Running || m.report(standEnv).GetSleepReason() != "health_failed" || m.state[standEnv].Waking {
		t.Fatal("failed health check left the preview running behind its waker")
	}
	s.e.SetHealth(name, "healthy", "ready")
	now = now.Add(previewInterval)
	if err := m.power(t.Context(), standEnv, false, true); err != nil {
		t.Fatal(err)
	}
	if s.e.Started(name) != starts+1 || m.report(standEnv).GetSleepReason() != "" || routes.dial[standEnv] != "" || m.asleep(standEnv) {
		t.Fatal("failed to return traffic to the healthy instance")
	}
}

func TestPreviewRequiresBothDesiredAndContainerIdentity(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	ordinary := sleepSpec("nginx:1.27")
	ordinary.Preview = false
	ordinary.SleepAfter = ""
	s.run(t, ref, ordinary, nil)
	routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	assertRefused := func() {
		t.Helper()
		if err := m.power(t.Context(), standEnv, true, false); err == nil || m.asleep(standEnv) || !s.e.Container(service.ContainerName(ref)).State.Running {
			t.Fatal("ordinary service put to sleep")
		}
	}
	assertRefused()
	data, err := resource.Encode(sleepSpec("nginx:1.27"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.Keep(desired.Record{Ref: ref, Spec: data, Revision: 2}); err != nil {
		t.Fatal(err)
	}
	assertRefused()
}

type previewStartup struct {
	*service.Driver
	ready func() bool
}

func (d *previewStartup) Apply(ctx context.Context, step resource.Step, spec proto.Message) error {
	if !d.ready() {
		return errors.New("database is still stopped at web startup")
	}
	return d.Driver.Apply(ctx, step, spec)
}

func TestPreviewRedeployWakesUnchangedDatabase(t *testing.T) {
	s := newStand(t)
	web := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	db := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "db"}
	for _, ref := range []resource.Ref{web, db} {
		s.run(t, ref, sleepSpec("nginx:1.27"), nil)
	}
	keepPreviewRoute(t, s.store, standEnv, "web")
	routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	now := time.Now()
	m.now = func() time.Time { return now }
	alloc := map[string]string{standEnv: "10m"}
	setPreviewBudget(t, m, alloc)
	if err := m.power(t.Context(), standEnv, true, false); err != nil {
		t.Fatal(err)
	}
	// A failed push left the preview waiting. An older control plane can
	// send an empty allocation before the next push restores it.
	setPreviewBudget(t, m, nil)
	if !m.asleep(standEnv) || len(m.state[standEnv].Stops) != 2 || routes.dial[standEnv] == "" {
		t.Fatal("lost stop receipts or waker during allocation gap")
	}
	setPreviewBudget(t, m, alloc)
	spec := sleepSpec("nginx:1.27")
	spec.GetApp().Command = []string{"nginx", "-g", "daemon off;"}
	steps, err := s.local.Plan(t.Context(), []resource.Desired{{Ref: web, Spec: spec}})
	if err != nil || len(steps) == 0 {
		t.Fatalf("plan: %v, %v", steps, err)
	}
	driver, err := s.local.Drivers.Driver(service.Kind)
	if err != nil {
		t.Fatal(err)
	}
	cfg := s.r.cfg
	cfg.Drivers = resource.NewRegistry(&previewStartup{Driver: driver.(*service.Driver), ready: func() bool { return s.e.Container(service.ContainerName(db)).State.Running }})
	cfg.previews, cfg.unfinished = m, m.held
	c := newCalls(t.Context(), cfg, func(*agentv1.ConnectRequest) error { return nil }, nil)
	defer c.end()
	call := stepCall(t, 1, resourcepb.Step(steps[0], ""), web, spec)
	call.GetApply().Deploy = &agentv1.Deploy{Revision: 2, ChangeId: "chg_2"}
	if res := c.finish(t.Context(), call); res.GetApply() == nil {
		t.Fatalf("redeploy failed: %v", res)
	}
	if m.asleep(standEnv) || routes.dial[standEnv] != "" {
		t.Fatal("redeploy left waker installed")
	}
	now = now.Add(10 * time.Minute)
	m.sample(t.Context())
	if !m.asleep(standEnv) {
		t.Fatal("did not sleep after redeploy")
	}
	if err := m.power(t.Context(), standEnv, false, true); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []resource.Ref{db, web} {
		target := service.Target(ref)
		current, err := s.e.Client().ServiceContainer(t.Context(), target.Project, target.Service)
		if err != nil || !current.State.Running || m.state[standEnv].Stops[ref.Name].Manual {
			t.Fatalf("%s left stopped: %+v", ref, m.state[standEnv].Stops)
		}
	}
	if m.asleep(standEnv) || routes.dial[standEnv] != "" {
		t.Fatal("wake did not restore app routes")
	}
}

func TestPreviewLoopOnlyWhileAllocated(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	s.run(t, ref, sleepSpec("nginx:1.27"), nil)
	keepPreviewRoute(t, s.store, standEnv, "web")
	m := testPreviewManager(t, s.store, s.e.Client(), &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}})
	m.parent = t.Context()
	defer m.shutdown()
	m.manageLoop()
	if m.cancel != nil || m.server != nil {
		t.Fatal("idle server started preview work")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	if m.cancel == nil {
		t.Fatal("no preview loop")
	}
	if err := m.power(t.Context(), standEnv, true, false); err != nil {
		t.Fatal(err)
	}
	if m.server == nil {
		t.Fatal("no waker")
	}
	if _, err := s.store.Forget(ref, 1); err != nil {
		t.Fatal(err)
	}
	setPreviewBudget(t, m, nil)
	if m.cancel != nil || m.server != nil || len(m.state) != 0 {
		t.Fatal("last teardown did not stop preview work")
	}
}

func TestPreviewRouteApplyWakesAndHoldsGeneration(t *testing.T) {
	s := newStand(t)
	web := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	s.run(t, web, sleepSpec("nginx:1.27"), nil)
	keepPreviewRoute(t, s.store, standEnv, "web")
	routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	if err := m.power(t.Context(), standEnv, true, false); err != nil {
		t.Fatal(err)
	}
	ref := resource.Ref{Kind: "route", Scope: standEnv, Name: "web"}
	cfg := s.r.cfg
	cfg.previews, cfg.unfinished = m, m.held
	c := newCalls(t.Context(), cfg, nil, nil)
	defer c.end()
	call := stepCall(t, 1, resourcepb.Step(resource.Step{Ref: ref, Action: resource.ActionUpdate}, ""), ref, &resourcev1.Route{Preview: true, Service: "web", Domain: "web.preview.example.com", Port: 80})
	step, refused := c.begin(t.Context(), call)
	if refused != nil || step == nil {
		t.Fatalf("route update refused: %v", refused)
	}
	defer m.held.end(step)
	if m.asleep(standEnv) || !s.e.Container(service.ContainerName(web)).State.Running || routes.dial[standEnv] != "" {
		t.Fatal("re-putting a route would expose a stopped upstream")
	}
	if err := m.power(t.Context(), standEnv, true, false); err == nil {
		t.Fatal("slept during a route update")
	}
}

func TestPreviewTeardownAfterAllocationGap(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	s.run(t, ref, sleepSpec("nginx:1.27"), nil)
	keepPreviewRoute(t, s.store, standEnv, "web")
	m := testPreviewManager(t, s.store, s.e.Client(), &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}})
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	if err := m.power(t.Context(), standEnv, true, false); err != nil {
		t.Fatal(err)
	}
	setPreviewBudget(t, m, nil)
	if m.server == nil {
		t.Fatal("allocation gap closed the waker")
	}
	if _, err := s.store.Forget(ref, 1); err != nil {
		t.Fatal(err)
	}
	m.sample(t.Context())
	if m.server != nil || m.report(standEnv) != nil {
		t.Fatal("kept a deleted preview without a further allocation")
	}
}
