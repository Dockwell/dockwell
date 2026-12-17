// SPDX-License-Identifier: AGPL-3.0-only

package health_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/health"
)

const project = "env_01kat4zr6e3v0y5xbkzb5d9q6m"

func labels(service string, number int, extra ...string) map[string]string {
	l := map[string]string{
		docker.LabelProject: project, docker.LabelService: service, docker.LabelNumber: strconv.Itoa(number), docker.LabelOneoff: "False",
	}
	for i := 0; i+1 < len(extra); i += 2 {
		l[extra[i]] = extra[i+1]
	}
	return l
}

func add(e *dockertest.Engine, service string, extra ...string) *docker.Container {
	return e.AddContainer(docker.Container{
		Name:            "/" + docker.InstanceName(project, service, 1),
		Config:          docker.Config{Labels: labels(service, 1, extra...)},
		State:           docker.State{Status: "running", Running: true, StartedAt: time.Now().Add(-time.Hour)},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{"bridge": {IPAddress: "172.17.0.2"}}},
	})
}

// start runs a monitor over e, with probe making its checks.
func start(t *testing.T, e *dockertest.Engine, probe func(context.Context, *health.Check, string) (health.Result, error)) *health.Monitor {
	t.Helper()
	m := &health.Monitor{Client: e.Client(), Scan: 5 * time.Millisecond, Refresh: 10 * time.Millisecond, Probe: probe}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return m
}

func eventually(t *testing.T, what string, m *health.Monitor, ok func(map[string]*dockwellv1.InstanceHealth) bool) map[string]*dockwellv1.InstanceHealth {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		byName := map[string]*dockwellv1.InstanceHealth{}
		for _, i := range m.Report() {
			byName[i.GetContainer()] = i
		}
		if ok(byName) {
			return byName
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s; it reports %v", what, byName)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func stateOf(name string, want dockwellv1.HealthState) func(map[string]*dockwellv1.InstanceHealth) bool {
	return func(m map[string]*dockwellv1.InstanceHealth) bool {
		i, ok := m[name]
		return ok && i.GetState() == want
	}
}

// With no check, all anyone knows is that it runs: never that it is healthy.
func TestWhatNobodyChecksIsntHealthy(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web")
	name := docker.InstanceName(project, "web", 1)
	m := start(t, e, nil)
	got := eventually(t, "it reads as having no check", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NO_CHECK))
	if i := got[name]; i.GetCheck() != dockwellv1.HealthCheckKind_HEALTH_CHECK_KIND_NONE || i.GetLast() != nil {
		t.Errorf("a container nothing checks reports %v", i)
	}
	e.Stop(name)
	got = eventually(t, "it reads as not running", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING))
	if !strings.Contains(got[name].GetLast().GetOutput(), "isn't running") {
		t.Errorf("it says %v", got[name].GetLast())
	}
}

func TestLastRunningUsesAnInspectionOfTheSameRun(t *testing.T) {
	if docker.BootTicks() == 0 {
		t.Skip("needs the Linux boot clock")
	}
	e := dockertest.New(t)
	web := add(e, "web")
	name := docker.InstanceName(project, "web", 1)
	started := time.Now().Add(time.Hour)
	e.Edit(web.ID, func(c *docker.Container) { c.State.StartedAt = started })
	m := start(t, e, nil)
	eventually(t, "it inspects the running container", m, func(_ map[string]*dockwellv1.InstanceHealth) bool {
		stamp, tick := m.LastRunning(web.ID)
		return stamp.Equal(started) && tick > 0
	})
	e.Stop(name)
	eventually(t, "it reads the same run as stopped", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING))
	if stamp, tick := m.LastRunning(web.ID); !stamp.Equal(started) || tick == 0 {
		t.Fatalf("the stopped run lost its running inspection, got %s at tick %d", stamp, tick)
	}
	newStart := started.Add(time.Minute)
	e.Edit(web.ID, func(c *docker.Container) { c.State.StartedAt = newStart })
	eventually(t, "it drops the observation for the old run", m, func(_ map[string]*dockwellv1.InstanceHealth) bool {
		stamp, tick := m.LastRunning(web.ID)
		return stamp.Equal(newStart) && tick == 0
	})
}

// A replace can keep a container's name and number, so what a report calls it by
// isn't enough to tell it from the one before: its ID is.
func TestAReportSaysWhichContainerItMeans(t *testing.T) {
	e := dockertest.New(t)
	c := add(e, "web")
	name := docker.InstanceName(project, "web", 1)
	m := start(t, e, nil)
	got := eventually(t, "it reads web", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NO_CHECK))
	if c.ID == "" || got[name].GetContainerId() != c.ID {
		t.Errorf("it says it's about %q, and Docker has %q", got[name].GetContainerId(), c.ID)
	}
}

func TestItReadsWhatDockersCheckSays(t *testing.T) {
	e := dockertest.New(t)
	c := add(e, "db")
	name := docker.InstanceName(project, "db", 1)
	e.Edit(c.ID, func(c *docker.Container) {
		c.Config.Healthcheck = &docker.Healthcheck{Test: []string{"CMD", "pg_isready"}}
		c.Config.Env = []string{"PGPASSWORD=hunter2hunter2"}
		c.State.Health = &docker.Health{Status: "starting"}
	})
	m := start(t, e, nil)
	eventually(t, "it reads as starting", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_STARTING))
	e.SetHealth(name, "healthy", "accepting connections\n")
	got := eventually(t, "it reads as healthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
	if got[name].GetCheck() != dockwellv1.HealthCheckKind_HEALTH_CHECK_KIND_COMMAND || got[name].GetLast().GetOutput() != "accepting connections" || !got[name].GetLast().GetPassed() {
		t.Errorf("a container that passed reports %v", got[name])
	}
	e.SetHealth(name, "unhealthy", "no response, password hunter2hunter2")
	got = eventually(t, "it reads as unhealthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY))
	out := got[name].GetLast().GetOutput()
	if !strings.Contains(out, "no response") || strings.Contains(out, "hunter2") {
		t.Errorf("a container that failed says %q, want its output with the password masked", out)
	}
	if got[name].GetLast().GetPassed() || got[name].GetFailing() != 3 {
		t.Errorf("a container that failed reports %v", got[name])
	}
	e.SetRestarting(name, 137)
	got = eventually(t, "it reads as unhealthy for restarting", m, func(g map[string]*dockwellv1.InstanceHealth) bool {
		return strings.Contains(g[name].GetLast().GetOutput(), "keeps restarting")
	})
	if !strings.Contains(got[name].GetLast().GetOutput(), "137") {
		t.Errorf("it says %q", got[name].GetLast().GetOutput())
	}
}

// A check the agent makes passes once, and fails only as many times in a row as
// it allows, and goes on after a deploy.
func TestItMakesTheChecksTheAgentMakes(t *testing.T) {
	e := dockertest.New(t)
	check := &health.Check{HTTP: &health.HTTP{Port: 8080, Path: "/up"}, Interval: time.Millisecond, Retries: 3}
	add(e, "web", health.Label, check.Encode())
	name := docker.InstanceName(project, "web", 1)
	var passing atomic.Bool
	var calls atomic.Int64
	var address atomic.Value
	m := start(t, e, func(_ context.Context, c *health.Check, a string) (health.Result, error) {
		calls.Add(1)
		address.Store(a)
		if passing.Load() {
			return health.Result{Passed: true, Output: "GET /up on port 8080 answered 200 OK", At: time.Now(), Took: time.Millisecond}, nil
		}
		return health.Result{Output: "GET /up on port 8080 answered 503 Service Unavailable", At: time.Now(), Took: time.Millisecond}, nil
	})
	got := eventually(t, "it reads as unhealthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY))
	if got[name].GetCheck() != dockwellv1.HealthCheckKind_HEALTH_CHECK_KIND_HTTP || got[name].GetFailing() < 3 || !strings.Contains(got[name].GetLast().GetOutput(), "503") {
		t.Errorf("a failing check reports %v", got[name])
	}
	if address.Load() != "172.17.0.2" {
		t.Errorf("it checked %v, want the container's own address", address.Load())
	}
	passing.Store(true)
	got = eventually(t, "it reads as healthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
	if got[name].GetFailing() != 0 || got[name].GetLast().GetTook() == nil {
		t.Errorf("a passing check reports %v", got[name])
	}
	passing.Store(false)
	eventually(t, "it reads as unhealthy again, after a deploy is long over", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY))
}

// Failures in a container's start period don't count, as Docker has it.
func TestAStartPeriodForgivesFailures(t *testing.T) {
	e := dockertest.New(t)
	check := &health.Check{TCP: &health.TCP{Port: 5432}, Interval: time.Millisecond, Retries: 1, StartPeriod: time.Hour}
	c := add(e, "db", health.Label, check.Encode())
	e.Edit(c.ID, func(c *docker.Container) { c.State.StartedAt = time.Now() })
	name := docker.InstanceName(project, "db", 1)
	var calls atomic.Int64
	m := start(t, e, func(context.Context, *health.Check, string) (health.Result, error) {
		calls.Add(1)
		return health.Result{Output: "refused", At: time.Now()}, nil
	})
	// Until a read says when it started, a failure reads as unknown (the next
	// test): wait for that read as well as a few failed checks (main's CI on
	// 20126fc13 read it as unknown).
	got := eventually(t, "it has failed a few checks once its start is known", m, func(h map[string]*dockwellv1.InstanceHealth) bool {
		return calls.Load() > 5 && h[name].GetState() != dockwellv1.HealthState_HEALTH_STATE_UNKNOWN
	})
	if got[name].GetState() != dockwellv1.HealthState_HEALTH_STATE_STARTING {
		t.Errorf("in its start period, it reads as %v", got[name].GetState())
	}
}

// The list says a container runs before a read says when it started, and a
// check can end in between. Its failure can't count yet: until the read, the
// start period may still be under way.
func TestAStartPeriodCountsOnlyOnceTheStartIsKnown(t *testing.T) {
	e := dockertest.New(t)
	check := &health.Check{TCP: &health.TCP{Port: 5432}, Interval: time.Millisecond, Retries: 1, StartPeriod: time.Hour}
	c := add(e, "db", health.Label, check.Encode())
	e.Edit(c.ID, func(c *docker.Container) { c.State.StartedAt = time.Now() })
	name := docker.InstanceName(project, "db", 1)
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	e.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/containers/"+c.ID+"/json") {
			<-release
		}
		return nil
	})
	var calls atomic.Int64
	m := start(t, e, func(context.Context, *health.Check, string) (health.Result, error) {
		calls.Add(1)
		return health.Result{Output: "refused", At: time.Now()}, nil
	})
	t.Cleanup(open) // before the monitor stops, so its held read can end
	got := eventually(t, "it has failed a few checks before its first read", m, func(map[string]*dockwellv1.InstanceHealth) bool { return calls.Load() > 5 })
	if got[name].GetState() == dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY {
		t.Errorf("before a read says when it started, it reads as %v", got[name].GetState())
	}
	open()
	eventually(t, "the read lands", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_STARTING))
	after := calls.Load()
	got = eventually(t, "it has failed a few more checks", m, func(map[string]*dockwellv1.InstanceHealth) bool { return calls.Load() > after+5 })
	if got[name].GetState() != dockwellv1.HealthState_HEALTH_STATE_STARTING {
		t.Errorf("in its start period, it reads as %v", got[name].GetState())
	}
}

// Only what lives in an environment is a service's: another Compose project on
// the same server, and a one-off, are their own.
func TestItWatchesOnlyServices(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web")
	e.AddContainer(docker.Container{Name: "/other-web-1", Config: docker.Config{Labels: map[string]string{docker.LabelProject: "other", docker.LabelService: "web"}}})
	e.AddContainer(docker.Container{Name: "/" + project + "-web-run-1", Config: docker.Config{Labels: labels("web", 1, docker.LabelOneoff, "True")}})
	e.AddContainer(docker.Container{Name: "/by-hand"})
	m := start(t, e, nil)
	got := eventually(t, "it reports the service", m, func(g map[string]*dockwellv1.InstanceHealth) bool {
		return len(g) > 0 && g[docker.InstanceName(project, "web", 1)] != nil
	})
	if len(got) != 1 {
		t.Errorf("it reports %v", got)
	}
}

// A report names a container as Docker has it, and not as a person knows it
// (container.PlainName). What's made of it is a command to run, docker unpause, and
// that needs the name it has now, a rollout's mark and all.
func TestAReportNamesAContainerAsDockerHasIt(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web")
	plain := docker.InstanceName(project, "web", 1)
	marked := "stopping_0123456789ab_" + plain
	if err := e.Client().RenameContainer(t.Context(), e.Container(plain).ID, marked); err != nil {
		t.Fatal(err)
	}
	m := start(t, e, nil)
	eventually(t, "it reports what Docker has", m, func(g map[string]*dockwellv1.InstanceHealth) bool { return g[marked] != nil })
}

func TestItForgetsWhatHasGone(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web")
	name := docker.InstanceName(project, "web", 1)
	m := start(t, e, nil)
	eventually(t, "it reports it", m, func(g map[string]*dockwellv1.InstanceHealth) bool { return g[name] != nil })
	e.Remove(name)
	eventually(t, "it stops reporting it", m, func(g map[string]*dockwellv1.InstanceHealth) bool { return g[name] == nil })
}

func TestItSaysWhenSomethingChanged(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web")
	m := start(t, e, nil)
	select {
	case <-m.Changed():
	case <-time.After(5 * time.Second):
		t.Fatal("no word of a new container")
	}
}

// A server of many services, each with a check that hangs: checks run late, and
// the agent's goroutines and heap stay where they are. This is what keeps a
// service's checks from growing the agent without limit (ADR 0018).
func TestManyServicesStayWithinWhatAMonitorHolds(t *testing.T) {
	if testing.Short() {
		t.Skip("this measures memory")
	}
	e := dockertest.New(t)
	const services = 3000
	check := (&health.Check{HTTP: &health.HTTP{Port: 8080, Path: "/up"}, Interval: time.Second, Timeout: 50 * time.Millisecond}).Encode()
	for i := range services {
		add(e, fmt.Sprintf("web%d", i), health.Label, check)
	}
	var running, most atomic.Int64
	probe := func(ctx context.Context, _ *health.Check, _ string) (health.Result, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
		return health.Result{Output: strings.Repeat("x", health.MaxOutput), At: time.Now()}, nil
	}
	before := runtime.NumGoroutine()
	m := &health.Monitor{Client: e.Client(), Scan: 50 * time.Millisecond, Refresh: 100 * time.Millisecond, Probe: probe}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	eventually(t, "it has seen them all", m, func(g map[string]*dockwellv1.InstanceHealth) bool { return len(g) == services })

	heap := func() uint64 {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	first := heap()
	peakGoroutines := 0
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		peakGoroutines = max(peakGoroutines, runtime.NumGoroutine())
		_ = m.Report()
		time.Sleep(5 * time.Millisecond)
	}
	second := heap()
	if most.Load() > health.DefaultWorkers {
		t.Errorf("%d checks ran at once, and a monitor makes %d", most.Load(), health.DefaultWorkers)
	}
	// Its own work, its workers, and the fake engine and client alongside it.
	if extra := peakGoroutines - before; extra > health.DefaultWorkers+64 {
		t.Errorf("the monitor took %d goroutines for %d services", extra, services)
	}
	if second > first+8<<20 {
		t.Errorf("the heap went from %d MiB to %d MiB in 3 s, with nothing new to hold", first>>20, second>>20)
	}
	t.Logf("%d services: %d checks at once, %d goroutines beyond the start, heap %.1f MiB, %.0f bytes a service",
		services, most.Load(), peakGoroutines-before, float64(second)/(1<<20), float64(second)/services)
}

// Past what it watches, a container reads as nobody having said, which is true:
// a server with absurdly many costs an agent no more.
func TestItWatchesUpToALimit(t *testing.T) {
	if testing.Short() {
		t.Skip("this makes thousands of containers")
	}
	e := dockertest.New(t)
	for i := range health.MaxInstances + 10 {
		add(e, fmt.Sprintf("web%d", i))
	}
	m := start(t, e, nil)
	got := eventually(t, "it has seen what it watches", m, func(g map[string]*dockwellv1.InstanceHealth) bool { return len(g) >= health.MaxInstances })
	time.Sleep(50 * time.Millisecond)
	if len(m.Report()) != health.MaxInstances {
		t.Errorf("it reports %d, want %d", len(got), health.MaxInstances)
	}
}

// Docker stops answering, and the agent stays connected to the control plane. What
// only Docker can say goes from what it last read to not known: nobody is looking.
func TestDockerGoneLeavesNoClaimStanding(t *testing.T) {
	for name, tc := range map[string]struct {
		want  dockwellv1.HealthState
		setup func(e *dockertest.Engine, c *docker.Container)
	}{
		"no check": {want: dockwellv1.HealthState_HEALTH_STATE_NO_CHECK},
		"Docker's check": {want: dockwellv1.HealthState_HEALTH_STATE_HEALTHY, setup: func(e *dockertest.Engine, c *docker.Container) {
			n := strings.TrimPrefix(c.Name, "/")
			e.Edit(n, func(c *docker.Container) { c.Config.Healthcheck = &docker.Healthcheck{Test: []string{"CMD", "true"}} })
			e.SetHealth(n, "healthy", "ok")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := dockertest.New(t)
			c := add(e, "web")
			if tc.setup != nil {
				tc.setup(e, c)
			}
			m := start(t, e, nil)
			n := docker.InstanceName(project, "web", 1)
			eventually(t, "it reads the state", m, stateOf(n, tc.want))
			scanned := m.ScannedAt()
			var down atomic.Bool
			down.Store(true)
			e.Intercept(func(*http.Request) error {
				if down.Load() {
					return errors.New("Cannot connect to the Docker daemon")
				}
				return nil
			})
			if !m.DockerUnreadableSince().IsZero() {
				t.Errorf("with Docker there, it says it can't read it since %s", m.DockerUnreadableSince())
			}
			gone := time.Now()
			eventually(t, "it stops claiming that", m, stateOf(n, dockwellv1.HealthState_HEALTH_STATE_UNKNOWN))
			if got := m.ScannedAt(); got.After(scanned.Add(time.Second)) {
				t.Errorf("it says it read Docker at %s, with Docker gone since before", got)
			}
			// It says it can't read Docker, since about when it went, so whoever reads it is told why.
			if since := m.DockerUnreadableSince(); since.Before(gone.Add(-time.Second)) || since.After(time.Now()) {
				t.Errorf("it says it can't read Docker since %s, with Docker gone at %s", since, gone)
			}
			down.Store(false)
			// At its slower pace, which is no more than 5 s.
			eventually(t, "it says it reads Docker again", m, func(map[string]*dockwellv1.InstanceHealth) bool { return m.DockerUnreadableSince().IsZero() })
			// It looks again at its slower pace, so this needs no more than that.
			m2 := start(t, e, nil)
			eventually(t, "a monitor with Docker back reads it", m2, stateOf(n, tc.want))
		})
	}
}

// A Docker that takes the connection and doesn't answer, as a stuck storage driver
// makes it, can't stop the checks the agent makes, which need nothing of it, and a
// list that hangs reads as nobody being able to say.
func TestAHungDockerStopsNoCheck(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web", health.Label, `{"tcp":{"port":80},"interval":10000000}`)
	add(e, "plain")
	var probes atomic.Int32
	var failing atomic.Bool
	m := &health.Monitor{Client: e.Client(), Scan: 20 * time.Millisecond, CallTimeout: 100 * time.Millisecond, Refresh: time.Hour, Probe: func(context.Context, *health.Check, string) (health.Result, error) {
		probes.Add(1)
		return health.Result{Passed: !failing.Load(), Output: "ok", At: time.Now()}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	checked, plain := docker.InstanceName(project, "web", 1), docker.InstanceName(project, "plain", 1)
	eventually(t, "it is healthy", m, stateOf(checked, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
	eventually(t, "the other has no check", m, stateOf(plain, dockwellv1.HealthState_HEALTH_STATE_NO_CHECK))
	hung := make(chan struct{})
	defer close(hung)
	e.Intercept(func(r *http.Request) error {
		select {
		case <-hung:
		case <-r.Context().Done():
		}
		return nil
	})
	time.Sleep(100 * time.Millisecond) // the scan is inside a list by now
	before := probes.Load()
	failing.Store(true) // the app has died, and a check would say so
	eventually(t, "the agent's own check still says so", m, stateOf(checked, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY))
	if probes.Load() == before {
		t.Error("a hung Docker stopped the checks")
	}
	eventually(t, "what only Docker can say reads as not known", m, stateOf(plain, dockwellv1.HealthState_HEALTH_STATE_UNKNOWN))
}

// A dead app reads as unhealthy by the agent's own check even when Docker never
// answers a read of it, as a Docker that hangs before its first read would have it:
// failures count from when a list first showed the container.
func TestFailuresCountBeforeAReadSaysWhenItStarted(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web", health.Label, `{"tcp":{"port":80},"interval":10000000}`)
	e.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/json") && !strings.HasSuffix(r.URL.Path, "/containers/json") {
			return errors.New("the read hangs up")
		}
		return nil
	})
	var failing atomic.Bool
	m := start(t, e, func(context.Context, *health.Check, string) (health.Result, error) {
		return health.Result{Passed: !failing.Load(), Output: "ok", At: time.Now()}, nil
	})
	checked := docker.InstanceName(project, "web", 1)
	eventually(t, "it is healthy", m, stateOf(checked, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
	failing.Store(true)
	eventually(t, "it is unhealthy", m, stateOf(checked, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY))
}

// Without a read, the start period runs from when the container is first listed
// running, so time it spent created doesn't use up its grace.
func TestTimeCreatedDoesntUseUpTheStartPeriod(t *testing.T) {
	e := dockertest.New(t)
	c := e.AddContainer(docker.Container{
		Name:            "/" + docker.InstanceName(project, "web", 1),
		Config:          docker.Config{Labels: labels("web", 1, health.Label, `{"tcp":{"port":80},"interval":10000000,"start_period":1000000000}`)},
		State:           docker.State{Status: "created"},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{"bridge": {IPAddress: "172.17.0.2"}}},
	})
	e.Intercept(func(r *http.Request) error {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && !strings.HasSuffix(r.URL.Path, "/containers/json") {
			return errors.New("the read hangs up")
		}
		return nil
	})
	m := start(t, e, func(context.Context, *health.Check, string) (health.Result, error) {
		return health.Result{Passed: false, Output: "refused", At: time.Now()}, nil
	})
	time.Sleep(1500 * time.Millisecond) // longer than its start period, while created
	if err := e.Client().StartContainer(context.Background(), c.ID); err != nil {
		t.Fatal(err)
	}
	unhealthy := stateOf(docker.InstanceName(project, "web", 1), dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY)
	for until := time.Now().Add(500 * time.Millisecond); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
		byName := map[string]*dockwellv1.InstanceHealth{}
		for _, i := range m.Report() {
			byName[i.GetContainer()] = i
		}
		if unhealthy(byName) {
			t.Fatal("it read as unhealthy inside its start period, counted from when it was created")
		}
	}
	eventually(t, "it is unhealthy after its start period", m, unhealthy)
}

// What the agent's own check last said stops standing once it's too old, as a check
// that has stopped finishing says nothing of how the app is now.
func TestWhatACheckSaidLongAgoReadsAsNotKnown(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web", health.Label, `{"tcp":{"port":80},"interval":10000000}`)
	m := start(t, e, func(context.Context, *health.Check, string) (health.Result, error) {
		return health.Result{Passed: true, Output: "ok", At: time.Now().Add(-time.Hour)}, nil
	})
	eventually(t, "it stops claiming that", m, stateOf(docker.InstanceName(project, "web", 1), dockwellv1.HealthState_HEALTH_STATE_UNKNOWN))
}

// A check an interval shorter than the scan runs at its interval, not the scan's.
func TestAnIntervalShorterThanTheScanIsKept(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web", health.Label, `{"tcp":{"port":80},"interval":50000000}`) // 50 ms
	var probes atomic.Int32
	m := &health.Monitor{Client: e.Client(), Scan: 500 * time.Millisecond, Refresh: time.Hour, Probe: func(context.Context, *health.Check, string) (health.Result, error) {
		probes.Add(1)
		return health.Result{Passed: true, Output: "ok", At: time.Now()}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	time.Sleep(2 * time.Second)
	if got := probes.Load(); got < 20 {
		t.Errorf("a check at an interval of 50 ms ran %d times in 2 s, as a scan every 500 ms would have it", got)
	}
}

// A scan reads in full only so many containers, and gets round them all: what a
// command check last printed doesn't stand for ever past the first few.
func TestEveryContainerIsReadAgainInTurn(t *testing.T) {
	e := dockertest.New(t)
	const services = 30
	for i := range services {
		name := fmt.Sprintf("svc%02d", i)
		n := strings.TrimPrefix(add(e, name).Name, "/")
		e.Edit(n, func(c *docker.Container) { c.Config.Healthcheck = &docker.Healthcheck{Test: []string{"CMD", "true"}} })
		e.SetHealth(n, "healthy", "first")
	}
	m := start(t, e, nil)
	said := func(what string) func(map[string]*dockwellv1.InstanceHealth) bool {
		return func(by map[string]*dockwellv1.InstanceHealth) bool {
			if len(by) != services {
				return false
			}
			for _, i := range by {
				if i.GetLast().GetOutput() != what {
					return false
				}
			}
			return true
		}
	}
	eventually(t, "all read", m, said("first"))
	for i := range services {
		e.SetHealth(docker.InstanceName(project, fmt.Sprintf("svc%02d", i), 1), "healthy", "second")
	}
	eventually(t, "all read again", m, said("second"))
}

// A container restarted between two scans reads as running both times, and may have a
// new address, with another container at its old one. The list says where each is, so
// a check goes where it is now, without reading each in full.
func TestACheckGoesWhereTheListSaysEachIs(t *testing.T) {
	e := dockertest.New(t)
	const services = 30
	var names []string
	for i := range services {
		name := fmt.Sprintf("svc%02d", i)
		n := strings.TrimPrefix(add(e, name, health.Label, `{"tcp":{"port":80},"interval":5000000}`).Name, "/")
		e.Edit(n, func(c *docker.Container) {
			c.NetworkSettings.Networks["bridge"] = &docker.EndpointSettings{IPAddress: fmt.Sprintf("172.17.0.%d", 10+i)}
		})
		names = append(names, n)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	m := start(t, e, func(_ context.Context, _ *health.Check, address string) (health.Result, error) {
		mu.Lock()
		seen[address] = true
		mu.Unlock()
		return health.Result{Passed: true, Output: "ok", At: time.Now()}, nil
	})
	eventually(t, "all healthy", m, func(by map[string]*dockwellv1.InstanceHealth) bool {
		if len(by) != services {
			return false
		}
		for _, i := range by {
			if i.GetState() != dockwellv1.HealthState_HEALTH_STATE_HEALTHY {
				return false
			}
		}
		return true
	})
	for i, n := range names {
		e.Edit(n, func(c *docker.Container) {
			c.NetworkSettings.Networks["bridge"] = &docker.EndpointSettings{IPAddress: fmt.Sprintf("172.17.1.%d", 10+i)}
			c.State.StartedAt = time.Now()
		})
	}
	time.Sleep(700 * time.Millisecond) // a scan of this many, and what was under way ends
	mu.Lock()
	seen = map[string]bool{}
	mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for a := range seen {
		if strings.HasPrefix(a, "172.17.0.") {
			t.Errorf("a check still goes to %s, which that container no longer has", a)
		}
	}
	if len(seen) == 0 {
		t.Error("no check went anywhere")
	}
}

// A monitor that has read nothing has nothing to report, and sending an empty report
// would read as nothing running.
func TestAMonitorThatHasReadNothingHasNothingToSay(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web")
	e.Intercept(func(*http.Request) error { return errors.New("Cannot connect to the Docker daemon") })
	m := start(t, e, nil)
	time.Sleep(100 * time.Millisecond)
	if report := m.Report(); report != nil || !m.ScannedAt().IsZero() {
		t.Errorf("having read nothing, it reports %d instances, read at %s", len(report), m.ScannedAt())
	}
}

// A monitor that starts with Docker down or hung hasn't read it, and says so from
// its first moment, and on its pace after, so its server never reads as healthy
// before Docker has answered once. Once Docker answers, it doesn't.
func TestAMonitorThatHasReadNothingSaysDockerHasntAnswered(t *testing.T) {
	for name, answer := range map[string]func(*http.Request) error{
		"down": func(*http.Request) error { return errors.New("Cannot connect to the Docker daemon") },
		"hung": func(r *http.Request) error { <-r.Context().Done(); return r.Context().Err() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := dockertest.New(t)
			add(e, "web")
			var answering atomic.Bool
			e.Intercept(func(r *http.Request) error {
				if answering.Load() {
					return nil
				}
				return answer(r)
			})
			before := time.Now()
			m := &health.Monitor{Client: e.Client(), Scan: 5 * time.Millisecond, Refresh: 20 * time.Millisecond, CallTimeout: time.Hour}
			if name == "down" {
				m.CallTimeout = 0
			}
			since := m.DockerUnreadableSince()
			if since.Before(before) || since.After(time.Now()) {
				t.Errorf("before it has read anything, Docker is unreadable since %s, want since it started, at %s", since, before)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); m.Run(ctx) }()
			defer func() { cancel(); <-done }()
			// It goes on saying so, on its pace, though it has nothing else to say.
			for i := range 3 {
				select {
				case <-m.Changed():
				case <-time.After(5 * time.Second):
					t.Fatalf("with Docker %s, it said nothing for 5 s, the %d time", name, i+1)
				}
				m.Report()
				if got := m.DockerUnreadableSince(); !got.Equal(since) {
					t.Errorf("with Docker %s, it says it can't read it since %s, want %s", name, got, since)
				}
			}
			if name == "hung" {
				return // its list waits for its hour
			}
			answering.Store(true)
			deadline := time.Now().Add(10 * time.Second)
			for !m.DockerUnreadableSince().IsZero() || m.ScannedAt().IsZero() {
				if time.Now().After(deadline) {
					t.Fatal("with Docker answering again, it still says it can't read it")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

// Checks that hang hold a worker for their timeout. They can't hold them all, so one
// that would have said a service has died gets its turn.
func TestHungChecksDontHoldUpAServiceThatHasDied(t *testing.T) {
	e := dockertest.New(t)
	const hung = 40
	for i := range hung {
		add(e, fmt.Sprintf("hung%02d", i), health.Label, `{"tcp":{"port":81},"interval":1000000,"timeout":100000000}`)
	}
	add(e, "victim", health.Label, `{"tcp":{"port":80},"interval":1000000,"retries":1}`)
	var dead atomic.Bool
	m := &health.Monitor{Client: e.Client(), Scan: 10 * time.Millisecond, Refresh: time.Hour, Workers: 2, Probe: func(ctx context.Context, c *health.Check, _ string) (health.Result, error) {
		if c.TCP.Port == 81 {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return health.Result{}, ctx.Err()
			}
			return health.Result{Output: "got no answer", At: time.Now()}, nil
		}
		return health.Result{Passed: !dead.Load(), Output: "port 80", At: time.Now()}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	victim := docker.InstanceName(project, "victim", 1)
	eventually(t, "the victim is healthy", m, stateOf(victim, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
	// Until each has hung once, nothing is known of it. That's the first pass.
	eventually(t, "each hung check has hung once", m, func(by map[string]*dockwellv1.InstanceHealth) bool {
		for i := range hung {
			if by[docker.InstanceName(project, fmt.Sprintf("hung%02d", i), 1)].GetLast() == nil {
				return false
			}
		}
		return true
	})
	dead.Store(true)
	begun := time.Now()
	eventually(t, "the victim reads unhealthy", m, stateOf(victim, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY))
	if took := time.Since(begun); took > time.Second {
		t.Errorf("with %d hung checks on 2 workers, a service that died read healthy for %s; in turn with them all, it would be 2 s", hung, took)
	}
}

// An image's own environment isn't the spec's to keep secret, and masking it takes
// words such as "production" out of what a check says. What the spec set, the values
// of what the service uses among them, stays masked.
func TestOnlyWhatTheSpecSetIsMasked(t *testing.T) {
	env := []string{"APP_ENV=production", "DATABASE_PASSWORD=hunter2hunter2", "PATH=/usr/local/bin"}
	labels := map[string]string{docker.OwnPrefix + "set": `["env:DATABASE_PASSWORD"]`}
	said := "production can't reach the database with hunter2hunter2"
	if got := health.Clean(said, health.SpecEnv(env, labels)); got != "production can't reach the database with •••" {
		t.Errorf("with the label, it says %q", got)
	}
	// With no label, as a container someone made by hand, it can't tell.
	if got := health.Clean(said, health.SpecEnv(env, nil)); strings.Contains(got, "production") || strings.Contains(got, "hunter2") {
		t.Errorf("with no label, it says %q", got)
	}
}

// A paused container counts as running to Docker, which stops its checks, and each list
// goes on saying what they last said. It serves nothing, so it reads as paused, whatever
// checks it, for as long as it stays so, and goes back as it was after.
func TestAPausedContainerReadsAsPaused(t *testing.T) {
	pause := func(c *docker.Container) { c.State.Paused, c.State.Status = true, "paused" }
	unpause := func(c *docker.Container) { c.State.Paused, c.State.Status = false, "running" }
	for _, way := range []struct {
		name   string
		extra  []string
		docker bool
		before dockwellv1.HealthState
		after  dockwellv1.HealthState
	}{
		{name: "no check", before: dockwellv1.HealthState_HEALTH_STATE_NO_CHECK, after: dockwellv1.HealthState_HEALTH_STATE_NO_CHECK},
		{name: "Docker's check", docker: true, before: dockwellv1.HealthState_HEALTH_STATE_HEALTHY, after: dockwellv1.HealthState_HEALTH_STATE_HEALTHY},
		{
			name: "the agent's check", extra: []string{health.Label, `{"tcp":{"port":80},"interval":5000000}`},
			before: dockwellv1.HealthState_HEALTH_STATE_HEALTHY, after: dockwellv1.HealthState_HEALTH_STATE_HEALTHY,
		},
	} {
		t.Run(way.name, func(t *testing.T) {
			e := dockertest.New(t)
			name := strings.TrimPrefix(add(e, "web", way.extra...).Name, "/")
			if way.docker {
				e.Edit(name, func(c *docker.Container) { c.Config.Healthcheck = &docker.Healthcheck{Test: []string{"CMD", "true"}} })
				e.SetHealth(name, "healthy", "ok")
			}
			var checks atomic.Int32
			m := start(t, e, func(context.Context, *health.Check, string) (health.Result, error) {
				checks.Add(1)
				return health.Result{Passed: true, Output: "ok", At: time.Now()}, nil
			})
			eventually(t, "it reads as it does", m, stateOf(name, way.before))
			e.Edit(name, pause)
			got := eventually(t, "it reads as paused", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_PAUSED))
			if said := got[name].GetLast().GetOutput(); !strings.Contains(said, "paused") || got[name].GetLast().GetPassed() {
				t.Errorf("it says %q, passed %t", said, got[name].GetLast().GetPassed())
			}
			// Each list goes on confirming that, and no check changes it.
			settled := checks.Load()
			time.Sleep(100 * time.Millisecond)
			if got := m.Report()[0].GetState(); got != dockwellv1.HealthState_HEALTH_STATE_PAUSED {
				t.Errorf("paused for a while, it reads %s", got)
			}
			if got := checks.Load(); got > settled+1 {
				t.Errorf("%d checks of a paused container, where one could have been under way", got-settled)
			}
			e.Edit(name, unpause)
			eventually(t, "it goes back as it was", m, stateOf(name, way.after))
		})
	}
}

// What a check found out before the container paused says nothing of it now, though
// the list before said it ran, and only a read since has found it paused (#684).
func TestACheckUnderWayWhenAContainerPausesSaysNothing(t *testing.T) {
	e := dockertest.New(t)
	c := add(e, "web", health.Label, `{"tcp":{"port":80},"interval":1000000}`)
	name := strings.TrimPrefix(c.Name, "/")
	var began sync.Once
	asked, release := make(chan struct{}), make(chan struct{})
	var hold atomic.Bool
	m := &health.Monitor{Client: e.Client(), Scan: 300 * time.Millisecond, Refresh: 10 * time.Millisecond, Probe: func(context.Context, *health.Check, string) (health.Result, error) {
		if hold.Load() {
			began.Do(func() { close(asked) })
			<-release
		}
		return health.Result{Passed: true, Output: "ok", At: time.Now()}, nil
	}}
	// Once a check is held, the container pauses as the next read of it comes, which
	// is after a list that said it ran.
	var paused atomic.Bool
	e.Intercept(func(r *http.Request) error {
		if hold.Load() && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+c.ID+"/json") && paused.CompareAndSwap(false, true) {
			e.Edit(name, func(c *docker.Container) { c.State.Paused, c.State.Status = true, "paused" })
		}
		return nil
	})
	defer e.Intercept(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "it is healthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
	hold.Store(true)
	<-asked
	eventually(t, "it reads as paused", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_PAUSED))
	close(release)
	for end := time.Now().Add(100 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if got := m.Report()[0].GetState(); got != dockwellv1.HealthState_HEALTH_STATE_PAUSED {
			t.Fatalf("a check that passed before it paused made it read %s", got)
		}
	}
}

// What keeps restarting is unhealthy, by a read, and a list that says it is restarting
// says nothing different, though no read gets through.
func TestAContainerThatKeepsRestartingStaysUnhealthyWhenAReadFails(t *testing.T) {
	e := dockertest.New(t)
	c := add(e, "web")
	name := strings.TrimPrefix(c.Name, "/")
	m := start(t, e, nil)
	e.SetRestarting(name, 1)
	eventually(t, "it is unhealthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY))
	e.Intercept(func(r *http.Request) error {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, c.ID) {
			return errors.New("context deadline exceeded")
		}
		return nil
	})
	defer e.Intercept(nil)
	for end := time.Now().Add(100 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if got := m.Report()[0].GetState(); got != dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY {
			t.Fatalf("it reads %s", got)
		}
	}
}

// What the agent checked long ago is as good as nothing, while a container runs. One
// that doesn't run, no check looks at, and each list says so afresh, so what it reads
// holds for as long as the lists go on, though no inspect gets through.
func TestWhatNoCheckLooksAtHoldsAsLongAsTheListSaysIt(t *testing.T) {
	e := dockertest.New(t)
	c := add(e, "web", health.Label, `{"tcp":{"port":80},"interval":10000000}`)
	name := strings.TrimPrefix(c.Name, "/")
	m := start(t, e, func(context.Context, *health.Check, string) (health.Result, error) {
		return health.Result{Passed: true, Output: "ok", At: time.Now()}, nil
	})
	eventually(t, "it is healthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
	e.Intercept(func(r *http.Request) error {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, c.ID) {
			return errors.New("context deadline exceeded")
		}
		return nil
	})
	defer e.Intercept(nil)
	e.Stop(name)
	eventually(t, "it reads as not running", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING))
	was := m.Report()[0].GetConfirmedAt().AsTime()
	time.Sleep(50 * time.Millisecond)
	if now := m.Report()[0].GetConfirmedAt().AsTime(); !now.After(was) {
		t.Errorf("each list should confirm it, and it was confirmed at %s, then %s", was, now)
	}
}

// A list that works says a container has exited, or is paused, though an inspect of it
// doesn't get through. That is enough to stop reading it as healthy.
func TestWhatTheListSaysReachesTheStateWhenAReadFails(t *testing.T) {
	for _, way := range []struct {
		name  string
		state dockwellv1.HealthState
		says  string
		to    func(e *dockertest.Engine, name string)
	}{
		{"exited", dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING, "it is exited", func(e *dockertest.Engine, name string) { e.Stop(name) }},
		{"paused", dockwellv1.HealthState_HEALTH_STATE_PAUSED, "Use Unpause in Docker", func(e *dockertest.Engine, name string) {
			e.Edit(name, func(c *docker.Container) { c.State.Paused, c.State.Status = true, "paused" })
		}},
	} {
		t.Run(way.name, func(t *testing.T) {
			e := dockertest.New(t)
			c := add(e, "web")
			name := strings.TrimPrefix(c.Name, "/")
			e.Edit(name, func(c *docker.Container) { c.Config.Healthcheck = &docker.Healthcheck{Test: []string{"CMD", "true"}} })
			e.SetHealth(name, "healthy", "ok")
			m := start(t, e, nil)
			eventually(t, "it is healthy", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_HEALTHY))
			var refuse atomic.Bool
			refuse.Store(true)
			e.Intercept(func(r *http.Request) error {
				if refuse.Load() && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, c.ID) {
					return errors.New("context deadline exceeded")
				}
				return nil
			})
			defer refuse.Store(false)
			way.to(e, name)
			got := eventually(t, "it stops reading as healthy", m, stateOf(name, way.state))
			if said := got[name].GetLast().GetOutput(); !strings.Contains(said, way.says) {
				t.Errorf("it says %q, want %q", said, way.says)
			}
		})
	}
}

// A list says a container doesn't run before a read says how it exited. That goes out
// as soon as it's known, and not with the next report that would have gone anyway.
func TestHowAContainerExitedGoesOutAtOnce(t *testing.T) {
	e := dockertest.New(t)
	name := strings.TrimPrefix(add(e, "web").Name, "/")
	m := &health.Monitor{Client: e.Client(), Scan: 5 * time.Millisecond, Refresh: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "it reads as running", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NO_CHECK))
	e.Edit(name, func(c *docker.Container) { c.State = docker.State{Status: "exited", ExitCode: 137} })
	deadline := time.After(10 * time.Second)
	for {
		select {
		case <-m.Changed():
			if said := m.Report()[0].GetLast().GetOutput(); strings.Contains(said, "exit code 137") {
				return
			}
		case <-deadline:
			t.Fatalf("nothing told of how it exited, and it says %q", m.Report()[0].GetLast().GetOutput())
		}
	}
}

// The agent is told each list of the server's containers the monitor reads, with
// when, a container on its own too, so it notes how what it keeps a record of
// stands without a look of its own (ADR 0054).
func TestEachListIsTold(t *testing.T) {
	e := dockertest.New(t)
	add(e, "web")
	type told struct {
		at    time.Time
		names []string
	}
	got := make(chan told, 100)
	m := &health.Monitor{Client: e.Client(), Scan: 5 * time.Millisecond, Refresh: 10 * time.Millisecond}
	before := time.Now()
	m.OnList(func(_ context.Context, at time.Time, list []docker.ContainerSummary) {
		var names []string
		for _, c := range list {
			names = append(names, strings.Join(c.Names, ","))
		}
		select {
		case got <- told{at, names}:
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case first := <-got:
		if first.at.Before(before) || len(first.names) != 1 || !strings.Contains(first.names[0], "web") {
			t.Errorf("told %v at %v", first.names, first.at)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("told nothing")
	}
}

// What runs, by ID, is what the agent reads each container's figures for: one
// that stops goes from it, with no call of its own to Docker (#797).
func TestItSaysWhichContainersRun(t *testing.T) {
	e := dockertest.New(t)
	web := add(e, "web")
	name := docker.InstanceName(project, "web", 1)
	m := start(t, e, nil)
	eventually(t, "it reads web", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NO_CHECK))
	if got := m.Running(); len(got) != 1 || got[0] != web.ID {
		t.Fatalf("running = %v, want web's %s", got, web.ID)
	}
	e.Stop(name)
	eventually(t, "it reads as not running", m, stateOf(name, dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING))
	if got := m.Running(); len(got) != 0 {
		t.Errorf("running after web stopped = %v, want none", got)
	}
}
