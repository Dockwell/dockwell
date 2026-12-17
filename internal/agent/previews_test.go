// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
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
	repairs    int
	repairErr  error
}

func (r *sleepRoutes) PreviewRequests(context.Context) (ingress.PreviewTraffic, error) {
	return ingress.PreviewTraffic{Counts: maps.Clone(r.counts), Generation: r.generation}, nil
}

func (r *sleepRoutes) SyncPreviewWakers(_ context.Context, want map[string]string) (map[string]string, error) {
	r.repairs++
	if r.repairErr != nil {
		return nil, r.repairErr
	}
	found := map[string]string{}
	for env, dial := range r.dial {
		found[docker.Project(env)] = dial
	}
	maps.Copy(r.dial, want)
	return found, nil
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
		if err := m.power(t.Context(), env, asleep, wakeOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	power("env_c", true)
	m.state["env_b"].Since = now.Add(-time.Hour)
	if err := m.power(t.Context(), "env_c", false, wakeOptions{request: true}); err != nil {
		t.Fatal(err)
	}
	if !m.asleep("env_b") || m.asleep("env_a") || m.asleep("env_c") || m.asleep("env_neighbor") {
		t.Fatal("did not evict only the least recently used preview")
	}
	power("env_c", true)
	if err := m.power(t.Context(), "env_c", false, wakeOptions{request: true}); err != nil || !m.asleep("env_c") {
		t.Fatal("second request start allowed within 30 seconds")
	}
	power("env_c", false)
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
	if err := m.power(t.Context(), other.Scope, true, wakeOptions{}); err == nil || !s.e.Container(service.ContainerName(other)).State.Running {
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
	if err := m.power(t.Context(), env, true, wakeOptions{}); err != nil {
		t.Fatal(err)
	}
	before, err := c.ServiceContainer(t.Context(), docker.Project(env), "web")
	if err != nil || before.State.Running {
		t.Fatalf("stop: %v", err)
	}
	previewRequest(t, routes.dial[env], "web.preview.example.com")
	select {
	case id := <-m.requests:
		if err := m.power(t.Context(), id, false, wakeOptions{request: true}); err != nil {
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
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
		t.Fatal(err)
	}
	name := service.ContainerName(ref)
	if err := m.power(t.Context(), standEnv, false, wakeOptions{request: true}); err == nil || s.e.Container(name).State.Running {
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
	if err := m.power(t.Context(), standEnv, false, wakeOptions{request: true}); err == nil || routes.dial[standEnv] == "" || !m.asleep(standEnv) {
		t.Fatal("released an unhealthy upstream")
	}
	if s.e.Container(name).State.Running || m.report(standEnv).GetSleepReason() != "health_failed" || m.state[standEnv].Waking {
		t.Fatal("failed health check left the preview running behind its waker")
	}
	s.e.SetHealth(name, "healthy", "ready")
	now = now.Add(previewInterval)
	if err := m.power(t.Context(), standEnv, false, wakeOptions{request: true}); err != nil {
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
		if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err == nil || m.asleep(standEnv) || !s.e.Container(service.ContainerName(ref)).State.Running {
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
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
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
	if err := m.power(t.Context(), standEnv, false, wakeOptions{request: true}); err != nil {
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
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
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
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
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
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err == nil {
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
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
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

func TestPreviewExitBeforeEventsRollOver(t *testing.T) {
	for _, scenario := range []string{"crash", "crash with an exited twin", "person stopped", "person stopped a later run"} {
		t.Run(scenario, func(t *testing.T) {
			s := newStand(t)
			ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
			spec := sleepSpec("nginx:1.27")
			spec.GetApp().Restart = resourcev1.RestartPolicy_RESTART_POLICY_NO
			if scenario == "crash with an exited twin" {
				// Docker lists an older rollout container after the current one.
				s.e.AddContainer(docker.Container{Name: "/leftover", State: docker.State{Status: "exited"}})
			}
			s.run(t, ref, spec, nil)
			other := resource.Ref{Kind: service.Kind, Scope: "env_other", Name: "busy"}
			s.run(t, other, spec, nil)
			m := testPreviewManager(t, s.store, s.e.Client(), &sleepRoutes{dial: map[string]string{}})
			setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
			name := service.ContainerName(ref)
			if scenario == "crash with an exited twin" {
				labels := s.e.Container(name).Config.Labels
				s.e.Edit("leftover", func(c *docker.Container) { c.Config.Labels = maps.Clone(labels) })
			}
			if scenario == "person stopped" {
				s.e.EmitContainerEvents(name, "kill", "stop")
			}
			s.e.Exit(name, 1)
			m.sample(t.Context())
			if state := m.report(standEnv); state.GetAsleep() || state.GetSleepReason() != "" {
				t.Fatalf("before idle sleep: %v", state)
			}
			if scenario == "person stopped a later run" {
				if err := s.e.Client().StartContainer(t.Context(), s.e.Container(name).ID); err != nil {
					t.Fatal(err)
				}
				s.e.EmitContainerEvents(name, "kill", "stop")
				s.e.Exit(name, 1)
			}
			for range 300 {
				s.e.EmitContainerEvents(service.ContainerName(other), "exec_create")
			}
			m.sample(t.Context())
			m.now = func() time.Time { return time.Now().Add(11 * time.Minute) }
			m.sample(t.Context())
			state := m.report(standEnv)
			if scenario == "crash" || scenario == "crash with an exited twin" {
				if !state.GetAsleep() || state.GetSleepReason() != "crashed" || state.GetSleepExitCode() != 1 || m.state[standEnv].Stops["web"].Manual {
					t.Fatalf("idle after crash: %v", state)
				}
			} else if !state.GetAsleep() || state.GetSleepReason() != "manual_stop" || !m.state[standEnv].Stops["web"].Manual {
				t.Fatalf("idle after a person's stop: %v", state)
			}
		})
	}
}

func TestPreviewRepairPush(t *testing.T) {
	for _, scenario := range []string{"awake crash", "out of memory", "events read fails once", "wake retries exhausted", "crashing image", "immediately after a failed request wake", "second push", "smaller replacement"} {
		t.Run(scenario, func(t *testing.T) {
			s := newStand(t)
			web := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
			const old = "nginx:1.27"
			s.e.Registry[old] = dockertest.Image{ExitCodes: []int{0, 1, 1, 1}}
			s.e.Registry["nginx:fixed"] = dockertest.Image{}
			s.e.Registry["nginx:broken"] = dockertest.Image{Exits: true}
			spec := sleepSpec(old)
			spec.GetApp().Restart = resourcev1.RestartPolicy_RESTART_POLICY_NO
			if scenario == "wake retries exhausted" {
				spec.GetApp().Restart = resourcev1.RestartPolicy_RESTART_POLICY_ON_FAILURE
				spec.GetApp().RestartRetries = 1
			}
			if scenario == "smaller replacement" {
				spec.GetApp().Resources.Memory = "2G"
			}
			s.run(t, web, spec, nil)
			keepPreviewRoute(t, s.store, standEnv, "web")
			routes := &sleepRoutes{counts: map[string]uint64{}, dial: map[string]string{}}
			m := testPreviewManager(t, s.store, s.e.Client(), routes)
			setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
			name := service.ContainerName(web)
			switch scenario {
			case "awake crash", "out of memory":
				code := 1
				if scenario == "out of memory" {
					code = 137
				}
				s.e.Exit(name, code)
				if scenario == "out of memory" {
					s.e.Edit(name, func(c *docker.Container) { c.State.OOMKilled = true })
				}
				m.now = func() time.Time { return time.Now().Add(11 * time.Minute) }
				m.sample(t.Context())
				if state := m.report(standEnv); !state.GetAsleep() || state.GetSleepReason() != "crashed" || int(state.GetSleepExitCode()) != code {
					t.Errorf("idle after crash: %v", state)
				}
			case "events read fails once":
				// A failed read must not settle a real crash as a person's stop.
				s.e.Exit(name, 1)
				m.now = func() time.Time { return time.Now().Add(11 * time.Minute) }
				s.e.EventsFail = true
				m.sample(t.Context())
				if stop := m.state[standEnv].Stops["web"]; stop.Manual {
					t.Fatalf("failed events read recorded a person's stop: %+v", stop)
				}
				s.e.EventsFail = false
				m.sample(t.Context())
				if state := m.report(standEnv); !state.GetAsleep() || state.GetSleepReason() != "crashed" || state.GetSleepExitCode() != 1 {
					t.Errorf("after the events read recovered: %v", state)
				}
			case "wake retries exhausted":
				p := m.state[standEnv]
				c := s.e.Container(name)
				p.Asleep, p.Waking = true, true
				p.Stops = map[string]previewStop{"web": {ID: c.ID, Started: c.State.StartedAt, StartedByWake: true}}
				s.e.SetRestarting(name, 1)
				s.e.ResumeRestart(name)
				s.e.Exit(name, 1)
				m.sample(t.Context())
			default:
				if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if m.state[standEnv].Stops["web"].Manual {
				t.Error("crash recorded as a person's stop")
			}
			cfg := s.r.cfg
			cfg.previews, cfg.unfinished = m, m.held
			c := newCalls(t.Context(), cfg, func(*agentv1.ConnectRequest) error { return nil }, nil)
			defer c.end()
			push := func(image string, rev int64) *agentv1.CallResult {
				t.Helper()
				next := sleepSpec(image)
				next.GetApp().Restart = resourcev1.RestartPolicy_RESTART_POLICY_NO
				steps, err := s.local.Plan(t.Context(), []resource.Desired{{Ref: web, Spec: next}})
				if err != nil || len(steps) == 0 {
					t.Fatalf("plan: %v, %v", steps, err)
				}
				call := stepCall(t, 1, resourcepb.Step(steps[0], ""), web, next)
				call.GetApply().Deploy = &agentv1.Deploy{Revision: rev, ChangeId: "chg_fix"}
				return c.finish(t.Context(), call)
			}
			switch scenario {
			case "immediately after a failed request wake":
				if err := m.power(t.Context(), standEnv, false, wakeOptions{request: true}); err == nil {
					t.Fatal("expected crash")
				}
				if m.state[standEnv].Stops["web"].Manual {
					t.Error("misclassified our own failed start")
				}
			case "second push":
				if result := push("nginx:broken", 2); result.GetError() == nil {
					t.Fatalf("bad image succeeded: %v", result)
				}
			}
			if result := push("nginx:fixed", 3); result.GetApply() == nil {
				t.Fatalf("fix refused: %v", result)
			}
			target := service.Target(web)
			current, err := s.e.Client().ServiceContainer(t.Context(), target.Project, target.Service)
			if err != nil || !current.State.Running || m.asleep(standEnv) || routes.dial[standEnv] != "" {
				t.Fatalf("fix did not go live: %v, %v", m.report(standEnv), err)
			}
		})
	}
}

func TestPreviewCannotEvictOversizedNeighbor(t *testing.T) {
	s := newStand(t)
	large := sleepSpec("nginx:1.27")
	large.GetApp().Resources.Memory = "2G"
	neighbor := resource.Ref{Kind: service.Kind, Scope: "env_large", Name: "web"}
	s.run(t, neighbor, large, nil)
	s.run(t, resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}, sleepSpec("nginx:1.27"), nil)
	m := testPreviewManager(t, s.store, s.e.Client(), &sleepRoutes{dial: map[string]string{}})
	setPreviewBudget(t, m, map[string]string{standEnv: "10m", neighbor.Scope: "10m"})
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.power(t.Context(), standEnv, false, wakeOptions{}); err == nil || m.asleep(neighbor.Scope) || !s.e.Container(service.ContainerName(neighbor)).State.Running || !m.asleep(standEnv) {
		t.Fatal("evicted an oversized preview or exceeded the project allocation")
	}
}

func TestPreviewSampleDespiteFailedRepair(t *testing.T) {
	s := newStand(t)
	s.run(t, resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}, sleepSpec("nginx:1.27"), nil)
	keepPreviewRoute(t, s.store, standEnv, "web")
	routes := &sleepRoutes{dial: map[string]string{}, counts: map[string]uint64{"web.preview.example.com": 1}, repairErr: errors.New("config unavailable")}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	var log bytes.Buffer
	m.logger = slog.New(slog.NewTextHandler(&log, nil))
	now := time.Now()
	m.now = func() time.Time { return now }
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	now = now.Add(11 * time.Minute)
	m.sample(t.Context())
	if m.asleep(standEnv) || !m.state[standEnv].LastRequest.Equal(now) {
		t.Fatal("repair failure hid a request")
	}
	now = now.Add(10 * time.Minute)
	m.sample(t.Context())
	if !m.asleep(standEnv) || routes.dial[standEnv] == "" || routes.repairs != 2 || strings.Count(log.String(), "cannot repair preview routes") != 1 {
		t.Fatalf("repair failure blocked idle sleep or logged repeatedly: %s", log.String())
	}
}

func TestPreviewManualExits(t *testing.T) {
	for _, tc := range []struct {
		name             string
		code             int
		saved            bool
		awake            bool
		kill, stop, lost bool
		policy           resourcev1.RestartPolicy
	}{
		{name: "clean exit during wake"},
		{name: "docker kill during wake", kill: true},
		{name: "docker kill while awake", kill: true, awake: true},
		{name: "docker stop during wake", code: 143, stop: true},
		{name: "docker stop while awake", code: 143, stop: true, awake: true},
		{name: "docker stop timeout during wake", code: 137, stop: true},
		{name: "docker stop timeout while awake", code: 137, stop: true, awake: true},
		{name: "stop with exit 1", code: 1, stop: true, awake: true},
		{name: "missing start", code: 1, lost: true, awake: true},
		{name: "unless stopped", code: 1, policy: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED, awake: true},
		{name: "always", code: 1, policy: resourcev1.RestartPolicy_RESTART_POLICY_ALWAYS, awake: true},
		{name: "saved stop during wake", code: 1, saved: true},
		{name: "saved stop while awake", code: 1, saved: true, awake: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStand(t)
			ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
			spec := sleepSpec("nginx:1.27")
			spec.GetApp().Restart = resourcev1.RestartPolicy_RESTART_POLICY_NO
			if tc.policy != 0 {
				spec.GetApp().Restart = tc.policy
			}
			s.run(t, ref, spec, nil)
			name := service.ContainerName(ref)
			m := testPreviewManager(t, s.store, s.e.Client(), &sleepRoutes{dial: map[string]string{}})
			setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
			p := m.state[standEnv]
			c := s.e.Container(name)
			if tc.awake {
				p.Since = m.now().Add(-11 * time.Minute)
			} else {
				p.Asleep, p.Waking, p.Reason = true, true, "health_failed"
				p.Stops = map[string]previewStop{"web": {ID: c.ID, Started: c.State.StartedAt, StartedByWake: true}}
			}
			if tc.saved {
				m.runtime.RunStateDir = t.TempDir()
				record, err := json.Marshal(struct{ State resourcev1.DesiredRunState }{resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(m.runtime.RunStateDir, c.ID+".json"), record, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lost {
				for range docker.EventsHeld {
					s.e.EmitContainerEvents(name, "exec_create")
				}
			}
			if tc.kill {
				s.e.Kill(name)
			} else {
				if tc.stop {
					s.e.EmitContainerEvents(name, "kill", "stop")
				}
				s.e.Exit(name, tc.code)
			}
			m.sample(t.Context())
			if !p.Stops["web"].Manual || m.report(standEnv).GetSleepReason() != "manual_stop" {
				t.Fatal("sleep cleanup claimed a person's stop")
			}
			m.now = func() time.Time { return time.Now().Add(time.Hour) }
			if err := m.power(t.Context(), standEnv, false, wakeOptions{request: true}); err != nil || s.e.Container(name).State.Running {
				t.Fatalf("request restarted a person-stopped container: %v", err)
			}
		})
	}
}

func TestPreviewWakeReceiptRequiresDockerRetry(t *testing.T) {
	now := time.Now()
	receipt := previewStop{ID: "original", StartedByWake: true, Started: now, RestartCount: 2}
	c := &docker.Container{ID: receipt.ID, RestartCount: 2, State: docker.State{StartedAt: now.Add(time.Second)}}
	if receipt.wakeRun(c) {
		t.Fatal("a later run with no Docker retry matched")
	}
	c.RestartCount++
	if !receipt.wakeRun(c) {
		t.Fatal("a Docker retry did not match")
	}
	c.ID = "replacement"
	if receipt.wakeRun(c) {
		t.Fatal("a replacement inherited the wake receipt")
	}
}

func TestPreviewConfirmedManualWake(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	s.run(t, ref, sleepSpec("nginx:1.27"), nil)
	name := service.ContainerName(ref)
	s.e.Stop(name)
	m := testPreviewManager(t, s.store, s.e.Client(), &sleepRoutes{dial: map[string]string{}})
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []wakeOptions{{request: true}, {}} {
		if err := m.power(t.Context(), standEnv, false, opts); err != nil || !m.asleep(standEnv) || m.report(standEnv).GetSleepReason() != "manual_stop" || s.e.Container(name).State.Running {
			t.Fatalf("unconfirmed wake: %v", err)
		}
	}
	// A confirmation for the preceding run cannot start a later run.
	if err := s.e.Client().StartContainer(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	s.e.Stop(name)
	confirm := &agentv1.Call{Call: &agentv1.Call_PreviewPower{PreviewPower: &agentv1.PreviewPowerCall{EnvironmentId: standEnv, StartStopped: true}}}
	if _, err := m.call(t.Context(), confirm); err != nil || !m.asleep(standEnv) || s.e.Container(name).State.Running {
		t.Fatalf("stale confirmation: %v", err)
	}
	if _, err := m.call(t.Context(), confirm); err != nil || m.asleep(standEnv) || !s.e.Container(name).State.Running {
		t.Fatalf("confirmed wake: %v", err)
	}
	if st, ok := s.store.Stands(ref); !ok || st.Stopped {
		t.Fatal("manual start left a saved stop")
	}
}

func TestPreviewInterruptedWakeRetriesOnNextRequest(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	s.run(t, ref, sleepSpec("nginx:1.27"), nil)
	keepPreviewRoute(t, s.store, standEnv, "web")
	routes := &sleepRoutes{dial: map[string]string{}}
	m := testPreviewManager(t, s.store, s.e.Client(), routes)
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
		t.Fatal(err)
	}
	m.state[standEnv].Waking = true
	m.state[standEnv].LastAttempt = m.now()
	if err := m.save(); err != nil {
		t.Fatal(err)
	}
	m.shutdown()
	restarted := testPreviewManager(t, s.store, s.e.Client(), routes)
	restarted.sample(t.Context())
	if state := restarted.report(standEnv); state.GetSleepReason() != "interrupted" || !state.GetAsleep() {
		t.Fatalf("restart: %v", state)
	}
	if err := restarted.power(t.Context(), standEnv, false, wakeOptions{request: true}); err != nil || restarted.asleep(standEnv) || !s.e.Container(service.ContainerName(ref)).State.Running {
		t.Fatalf("request after restart: %v", err)
	}
}

func TestPreviewDamagedSleepState(t *testing.T) {
	for _, damage := range []string{"sealed bytes", "invalid JSON", "missing entry", "uncertain stop"} {
		t.Run(damage, func(t *testing.T) {
			s := newStand(t)
			web := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
			db := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "db"}
			for _, ref := range []resource.Ref{web, db} {
				s.run(t, ref, sleepSpec("nginx:1.27"), nil)
			}
			s.e.Stop(service.ContainerName(db))
			keepPreviewRoute(t, s.store, standEnv, "web")
			routes := &sleepRoutes{dial: map[string]string{}}
			m := testPreviewManager(t, s.store, s.e.Client(), routes)
			setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
			if err := m.power(t.Context(), standEnv, true, wakeOptions{}); err != nil {
				t.Fatal(err)
			}
			s.r.cfg.previews = m
			s.noted(t)
			if st, _ := s.store.Stands(web); st.Down() {
				t.Fatalf("monitor treated preview sleep as another stop: %+v", st)
			}
			m.shutdown()
			dir := filepath.Join(s.dir, desired.Folder)
			switch damage {
			case "sealed bytes":
				if err := os.WriteFile(filepath.Join(dir, "previews.sealed"), []byte("bad"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "missing entry":
				if err := s.store.KeepPreviews([]byte(`{"env":null}`)); err != nil {
					t.Fatal(err)
				}
			default:
				if err := s.store.KeepPreviews([]byte("{")); err != nil {
					t.Fatal(err)
				}
			}
			if damage == "uncertain stop" {
				if err := s.store.Seen(web, desired.Standing{Unsure: "unknown"}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			store, err := desired.Open(s.dir, "srv_1", nil)
			if err != nil {
				t.Fatal(err)
			}
			restarted := testPreviewManager(t, store, s.e.Client(), routes)
			if _, err := os.Stat(filepath.Join(dir, desired.Damaged, "previews.sealed")); err != nil {
				t.Fatal(err)
			}
			routes.repairErr = errors.New("Caddy not ready")
			restarted.sample(t.Context())
			if !restarted.asleep(standEnv) || restarted.report(standEnv).GetSleepReason() != "recovery_pending" {
				t.Fatal("lost pending recovery")
			}
			routes.repairErr = nil
			restarted.sample(t.Context())
			if !restarted.asleep(standEnv) || restarted.dial == "" || routes.dial[standEnv] != restarted.dial {
				t.Fatal("lost waker")
			}
			if err := restarted.power(t.Context(), standEnv, false, wakeOptions{request: true}); err == nil {
				t.Fatal("woke without an allocation")
			}
			setPreviewBudget(t, restarted, map[string]string{standEnv: "10m"})
			restarted.sample(t.Context())
			err = restarted.power(t.Context(), standEnv, false, wakeOptions{request: true})
			if damage == "uncertain stop" {
				if err == nil || restarted.report(standEnv).GetSleepReason() != "recovery_pending" || routes.dial[standEnv] == "" || s.e.Container(service.ContainerName(web)).State.Running {
					t.Fatal("started an uncertain container")
				}
				return
			}
			if err != nil || restarted.asleep(standEnv) || !s.e.Container(service.ContainerName(web)).State.Running || s.e.Container(service.ContainerName(db)).State.Running {
				t.Fatalf("recovery: %+v, %v", restarted.state[standEnv], err)
			}
		})
	}
}

func TestPreviewAcceptedStopAcrossClockChange(t *testing.T) {
	s := newStand(t)
	ref := resource.Ref{Kind: service.Kind, Scope: standEnv, Name: "web"}
	s.run(t, ref, sleepSpec("nginx:1.27"), nil)
	name := service.ContainerName(ref)
	m := testPreviewManager(t, s.store, s.e.Client(), &sleepRoutes{dial: map[string]string{}})
	setPreviewBudget(t, m, map[string]string{standEnv: "10m"})
	c := s.e.Container(name)
	s.e.SetClockAhead(-time.Hour)
	stopped, err := s.e.Client().StopRunningContainer(t.Context(), c.ID, time.Second)
	if err != nil || !stopped {
		t.Fatalf("stop: %v, %v", stopped, err)
	}
	// Cleanup resumes after Docker acknowledged the stop but before inspect.
	p := m.state[standEnv]
	p.Stopping = true
	p.Stops = map[string]previewStop{"web": {ID: c.ID, Started: c.State.StartedAt, Manual: true, StopAccepted: true}}
	m.sample(t.Context())
	if !p.Asleep || p.Stops["web"].Manual || !p.Stops["web"].Finished.Before(c.State.StartedAt) {
		t.Fatalf("lost the acknowledged stop across clock rollback: %+v", p.Stops["web"])
	}
}
