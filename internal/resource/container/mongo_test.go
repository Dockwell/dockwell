// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
)

var mongoExit48Log = []string{
	"MongoDB init process complete; ready for start up.",
	`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
	`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":48}}`,
}

var mongoBindFailureOnlyLog = []string{
	`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
	`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":48}}`,
}

var mongoFailedInitScriptLog = []string{
	"/usr/local/bin/docker-entrypoint.sh: running /docker-entrypoint-initdb.d/01-seed.sh",
	"seed script failed with exit 48",
}

func TestMongoDBFirstStartExit48RecoversWhenStopped(t *testing.T) {
	for _, tc := range []struct {
		name          string
		image         string
		entrypoint    []string
		cmd           []string
		exitCodes     []int
		printsByStart [][]string
		hostNetwork   bool
		noEntrypoint  bool
		localOnly     bool
		wantErr       bool
		wantRetries   int
	}{
		{
			name:          "recovers after one exit 48",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			wantRetries:   1,
		},
		{
			name:          "recovers after two exit 48s",
			image:         "mongo:9.0.8",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48, 48},
			printsByStart: [][]string{mongoExit48Log, mongoExit48Log},
			wantRetries:   2,
		},
		{
			name:          "recovers with index.docker.io official image",
			image:         "index.docker.io/library/mongo:8.0",
			entrypoint:    []string{"/usr/local/bin/docker-entrypoint.sh"},
			cmd:           []string{"--wiredTigerCacheSizeGB", "1"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			wantRetries:   1,
		},
		{
			name:          "fails after three exit 48s",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48, 48, 48},
			printsByStart: [][]string{mongoExit48Log, mongoExit48Log, mongoExit48Log},
			wantErr:       true,
			wantRetries:   2,
		},
		{
			name:          "fails when init script exits 48 without init banner",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoFailedInitScriptLog},
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "fails on initialized volume exiting 48 without init banner",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoBindFailureOnlyLog},
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "fails on host network even with full exit 48 log",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			hostNetwork:   true,
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "fails for custom local image tagged mongo without official digest",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			localOnly:     true,
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "fails when entrypoint is cleared",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			noEntrypoint:  true,
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "fails when entrypoint is sh -c instead of docker-entrypoint.sh",
			image:         "mongo:8.0",
			entrypoint:    []string{"sh", "-c"},
			cmd:           []string{"exec mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "does not retry another exit code",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{1},
			printsByStart: [][]string{mongoExit48Log},
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "does not retry non-MongoDB exit 48",
			image:         "postgres:17",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"postgres"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "does not retry non-server mongodump exit 48",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongodump"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			wantErr:       true,
			wantRetries:   0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := dockertest.New(t)
			img := dockertest.Image{
				Config:        docker.Config{Entrypoint: tc.entrypoint, Cmd: tc.cmd},
				ExitCodes:     tc.exitCodes,
				PrintsByStart: tc.printsByStart,
			}
			if tc.localOnly {
				e.AddLocalImage(tc.image, img)
			} else {
				e.Registry[tc.image] = img
			}
			rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
			l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
			ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo", Name: "db"}
			spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image:        tc.image,
				Command:      tc.cmd,
				Restart:      resourcev1.RestartPolicy_RESTART_POLICY_NO,
				HostNetwork:  tc.hostNetwork,
				NoEntrypoint: tc.noEntrypoint,
			}}}
			plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var retries []resource.FirstStartRetry
			ctx := resource.WithOutcome(t.Context(), func(o resource.Outcome) {
				if o.FirstStartRetry != nil {
					mu.Lock()
					retries = append(retries, *o.FirstStartRetry)
					mu.Unlock()
				}
			})
			err = l.Apply(ctx, plan[0], spec)
			if tc.wantErr {
				if err == nil {
					t.Fatal("Apply succeeded, want failure")
				}
			} else if err != nil {
				t.Fatalf("Apply failed: %v", err)
			}
			mu.Lock()
			got := append([]resource.FirstStartRetry(nil), retries...)
			mu.Unlock()
			if len(got) != tc.wantRetries {
				t.Fatalf("reported %d first-start retries (%+v), want %d", len(got), got, tc.wantRetries)
			}
			for i, r := range got {
				if r.ExitCode != 48 || r.Attempt != i+1 {
					t.Errorf("retry[%d] = %+v, want exit code 48 attempt %d", i, r, i+1)
				}
			}
		})
	}
}

func TestMongoDBFirstStartExit48NeverRetriesExplicitRestart(t *testing.T) {
	e := dockertest.New(t)
	const image = "mongo:8.0"
	e.Registry[image] = dockertest.Image{
		Config: docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
	}
	rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
	l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
	ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_explicit_restart", Name: "db"}
	spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
		Image:   image,
		Restart: resourcev1.RestartPolicy_RESTART_POLICY_NO,
	}}}

	// Initial deployment succeeds cleanly.
	plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Apply(t.Context(), plan[0], spec); err != nil {
		t.Fatalf("initial Apply failed: %v", err)
	}

	// Now make the next container start exit 48 even with full init+bind logs,
	// and perform an explicit Restart rollout (step.Restart != "").
	e.Registry[image] = dockertest.Image{
		Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes:     []int{48},
		PrintsByStart: [][]string{mongoExit48Log},
	}
	// Replace cached image behavior by removing the old tag and re-pulling on a
	// different tag or simulating the same image with an explicit restart step.
	const image2 = "mongo:8.0.1"
	e.Registry[image2] = dockertest.Image{
		Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes:     []int{48},
		PrintsByStart: [][]string{mongoExit48Log},
	}
	spec2 := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
		Image:   image2,
		Restart: resourcev1.RestartPolicy_RESTART_POLICY_NO,
	}}}
	var retries int
	ctx := resource.WithOutcome(t.Context(), func(o resource.Outcome) {
		if o.FirstStartRetry != nil {
			retries++
		}
	})
	step := resource.Step{Ref: ref, Action: resource.ActionReplace, Restart: "chg_explicit_restart"}
	if err := l.Apply(ctx, step, spec2); err == nil {
		t.Fatal("explicit restart Apply succeeded on exit 48, want failure")
	}
	if retries != 0 {
		t.Fatalf("explicit restart reported %d retries, want 0", retries)
	}
}

func TestMongoDBFirstStartExit48NeverRetriesAfterLatchedReadiness(t *testing.T) {
	e := dockertest.New(t)
	const image = "mongo:8.0"
	e.Registry[image] = dockertest.Image{
		Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		Starting:      true,
		PrintsByStart: [][]string{mongoExit48Log},
	}
	// Require a short soak after healthy so waitHealthy keeps polling after
	// readiness is first observed and latched.
	rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: 40 * time.Millisecond}
	l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
	ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_latched", Name: "db"}
	cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)
	spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
		Image:   image,
		Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
		Healthcheck: &resourcev1.Healthcheck{
			Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
		},
	}}}
	plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}

	var checking atomic.Bool
	var healthyPolls atomic.Int32
	e.Intercept(func(r *http.Request) error {
		if checking.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") {
			c := e.Container(cname)
			if c == nil || !c.State.Running {
				return nil
			}
			// Poll 1 inside waitHealthy observes healthy and latches readiness;
			// poll 2 (during soak) injects an exit-48 restart with full logs,
			// which must fail because readiness already latched.
			if healthyPolls.Add(1) == 2 {
				e.SetRestarting(cname, 48)
				e.ResumeRestart(cname)
				e.SetHealth(cname, "healthy", "ok")
			}
		}
		return nil
	})
	var retries int
	ctx := resource.WithActivities(t.Context(), func(a resource.Activity) {
		if a.Phase == resource.PhaseChecking && checking.CompareAndSwap(false, true) {
			e.SetHealth(cname, "healthy", "ok")
		}
	})
	ctx = resource.WithOutcome(ctx, func(o resource.Outcome) {
		if o.FirstStartRetry != nil {
			retries++
		}
	})
	if err := l.Apply(ctx, plan[0], spec); err == nil {
		t.Fatal("Apply succeeded after post-readiness restart, want failure")
	}
	if retries != 0 {
		t.Fatalf("reported %d retries after readiness passed, want 0", retries)
	}
}

func TestMongoDBFirstStartExit48RecoversWhenRestartPolicyRestartsIt(t *testing.T) {
	t.Run("observed while restarting and caches log check across backoff polls", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:9.0.8"
		e.Registry[image] = dockertest.Image{
			Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting:      true,
			PrintsByStart: [][]string{mongoExit48Log},
		}
		rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_restart", Name: "db"}
		cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
			Healthcheck: &resourcev1.Healthcheck{
				Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
			},
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}

		// Hold Restarting across several polls to verify backoff polls reuse
		// the per-exit cached verdict instead of rereading container logs.
		var triggered atomic.Bool
		var restartingPolls atomic.Int32
		var logReads atomic.Int32
		var startCalls atomic.Int32
		e.Intercept(func(r *http.Request) error {
			if strings.HasSuffix(r.URL.Path, "/logs") {
				logReads.Add(1)
			}
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start") {
				startCalls.Add(1)
			}
			if triggered.Load() && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/containers/") {
				if c := e.Container(cname); c != nil && c.State.Restarting {
					if restartingPolls.Add(1) >= 4 {
						e.ResumeRestart(cname)
						e.SetHealth(cname, "healthy", "ok")
					}
				}
			}
			return nil
		})
		var mu sync.Mutex
		var retries []resource.FirstStartRetry
		ctx := resource.WithActivities(t.Context(), func(a resource.Activity) {
			if a.Phase == resource.PhaseChecking && triggered.CompareAndSwap(false, true) {
				e.SetRestarting(cname, 48)
			}
		})
		ctx = resource.WithOutcome(ctx, func(o resource.Outcome) {
			if o.FirstStartRetry != nil {
				mu.Lock()
				retries = append(retries, *o.FirstStartRetry)
				mu.Unlock()
			}
		})
		if err := l.Apply(ctx, plan[0], spec); err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		mu.Lock()
		got := append([]resource.FirstStartRetry(nil), retries...)
		mu.Unlock()
		if len(got) != 1 || got[0].ExitCode != 48 || got[0].Attempt != 1 {
			t.Fatalf("reported retries = %+v, want one retry with code 48 attempt 1", got)
		}
		if reads := logReads.Load(); reads != 1 {
			t.Errorf("container log reads across backoff polls = %d, want 1 (cached per exit)", reads)
		}
		if starts := startCalls.Load(); starts != 1 {
			t.Errorf("StartContainer calls under restart policy = %d, want 1 (never started manually on retry)", starts)
		}
	})

	t.Run("restarted between polls with verified exit 48 in run log", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting:      true,
			PrintsByStart: [][]string{mongoExit48Log},
		}
		rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_between", Name: "db"}
		cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
			Healthcheck: &resourcev1.Healthcheck{
				Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
			},
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}

		var triggered atomic.Bool
		var mu sync.Mutex
		var retries []resource.FirstStartRetry
		ctx := resource.WithActivities(t.Context(), func(a resource.Activity) {
			if a.Phase == resource.PhaseChecking && triggered.CompareAndSwap(false, true) {
				e.SetRestarting(cname, 48)
				e.ResumeRestart(cname)
				e.SetHealth(cname, "healthy", "ok")
			}
		})
		ctx = resource.WithOutcome(ctx, func(o resource.Outcome) {
			if o.FirstStartRetry != nil {
				mu.Lock()
				retries = append(retries, *o.FirstStartRetry)
				mu.Unlock()
			}
		})
		if err := l.Apply(ctx, plan[0], spec); err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		mu.Lock()
		got := append([]resource.FirstStartRetry(nil), retries...)
		mu.Unlock()
		if len(got) != 1 || got[0].ExitCode != 48 || got[0].Attempt != 1 {
			t.Fatalf("reported retries = %+v, want one retry with code 48 attempt 1", got)
		}
	})

	t.Run("two distinct exits between polls (48 then 100) fails", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting:      true,
			PrintsByStart: [][]string{mongoExit48Log},
		}
		rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_two_exits", Name: "db"}
		cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
			Healthcheck: &resourcev1.Healthcheck{
				Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
			},
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}

		// Before the next inspect: run 1 exits 48 with init+bind log, Docker
		// restarts it, run 2 crashes with exit 100, Docker restarts it again
		// and run 3 comes up healthy. The earlier exit-48 log must NOT vouch
		// for run 2's exit 100.
		var triggered atomic.Bool
		ctx := resource.WithActivities(t.Context(), func(a resource.Activity) {
			if a.Phase == resource.PhaseChecking && triggered.CompareAndSwap(false, true) {
				e.SetRestarting(cname, 48)
				e.ResumeRestart(cname, "second run crashed with exit 100")
				e.SetRestarting(cname, 100)
				e.ResumeRestart(cname)
				e.SetHealth(cname, "healthy", "ok")
			}
		})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded after exit 48 + exit 100 between polls, want failure")
		}
	})

	t.Run("two exit 48s between polls where second lacks init banner fails", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting:      true,
			PrintsByStart: [][]string{mongoExit48Log},
		}
		rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_two_48s_no_banner", Name: "db"}
		cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
			Healthcheck: &resourcev1.Healthcheck{
				Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
			},
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}

		// Run 1 has the init banner + bind failure; run 2 only has a bind
		// failure (no init banner). Run 1's log must not vouch for run 2.
		var triggered atomic.Bool
		ctx := resource.WithActivities(t.Context(), func(a resource.Activity) {
			if a.Phase == resource.PhaseChecking && triggered.CompareAndSwap(false, true) {
				e.SetRestarting(cname, 48)
				e.ResumeRestart(cname, mongoBindFailureOnlyLog...)
				e.SetRestarting(cname, 48)
				e.ResumeRestart(cname)
				e.SetHealth(cname, "healthy", "ok")
			}
		})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded when second exit 48 lacked init banner, want failure")
		}
	})

	t.Run("restart count already over limit at first inspect fails", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting:      true,
			PrintsByStart: [][]string{mongoExit48Log},
		}
		rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_over_limit", Name: "db"}
		cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
			Healthcheck: &resourcev1.Healthcheck{
				Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
			},
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}

		// Right before waitHealthy's very first container inspect (after Start),
		// simulate 3 full restarts so RestartCount is already 3 (> limit 2) and
		// the container is healthy on inspect #1.
		var started, tripped atomic.Bool
		e.Intercept(func(r *http.Request) error {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start") {
				started.Store(true)
				return nil
			}
			if started.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") && tripped.CompareAndSwap(false, true) {
				for range 3 {
					e.SetRestarting(cname, 48)
					e.ResumeRestart(cname, mongoExit48Log...)
				}
				e.SetHealth(cname, "healthy", "ok")
			}
			return nil
		})
		if err := l.Apply(t.Context(), plan[0], spec); err == nil {
			t.Fatal("Apply succeeded when RestartCount was already 3 at first inspect, want failure")
		}
	})

	t.Run("bounded restart policy that gave up is never manually started", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			ExitCodes:     []int{48},
			PrintsByStart: [][]string{mongoExit48Log},
		}
		rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_on_failure", Name: "db"}
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_ON_FAILURE,
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}

		var startCalls atomic.Int32
		e.Intercept(func(r *http.Request) error {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start") {
				startCalls.Add(1)
			}
			return nil
		})
		if err := l.Apply(t.Context(), plan[0], spec); err == nil {
			t.Fatal("Apply succeeded by manually starting a container with on-failure policy, want failure")
		}
		if starts := startCalls.Load(); starts != 1 {
			t.Fatalf("StartContainer calls = %d, want 1 (must not manually start under restart policy)", starts)
		}
	})

	t.Run("restarted between polls without exit 48 still fails", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:   docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting: true,
			PrintsByStart: [][]string{{
				"MongoDB init process complete; ready for start up.",
				`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":100}}`,
			}},
		}
		rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_other", Name: "db"}
		cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
			Healthcheck: &resourcev1.Healthcheck{
				Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
			},
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}

		var triggered atomic.Bool
		ctx := resource.WithActivities(t.Context(), func(a resource.Activity) {
			if a.Phase == resource.PhaseChecking && triggered.CompareAndSwap(false, true) {
				e.SetRestarting(cname, 100)
				e.ResumeRestart(cname)
				e.SetHealth(cname, "healthy", "ok")
			}
		})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded after non-48 restart, want failure")
		}
	})
}

func TestIsMongoInitEntrypoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		entrypoint []string
		cmd        []string
		want       bool
	}{
		{"official default", []string{"docker-entrypoint.sh"}, []string{"mongod"}, true},
		{"official full path", []string{"/usr/local/bin/docker-entrypoint.sh"}, []string{"mongod"}, true},
		{"official empty cmd", []string{"docker-entrypoint.sh"}, nil, true},
		{"official flag only", []string{"docker-entrypoint.sh"}, []string{"--port", "27017"}, true},
		{"cleared entrypoint", nil, []string{"mongod"}, false},
		{"empty entrypoint slice", []string{}, []string{"mongod"}, false},
		{"shell wrapper entrypoint", []string{"sh", "-c"}, []string{"exec mongod"}, false},
		{"entrypoint with extra arg", []string{"docker-entrypoint.sh", "sh"}, []string{"mongod"}, false},
		{"non-server mongodump", []string{"docker-entrypoint.sh"}, []string{"mongodump"}, false},
		{"non-server mongos", []string{"docker-entrypoint.sh"}, []string{"mongos", "--configdb", "rs/a:27019"}, false},
		{"custom entrypoint", []string{"/custom-init.sh"}, []string{"mongod"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := container.IsMongoInitEntrypoint(tc.entrypoint, tc.cmd); got != tc.want {
				t.Errorf("IsMongoInitEntrypoint(%v, %v) = %t, want %t", tc.entrypoint, tc.cmd, got, tc.want)
			}
		})
	}
}

func TestMongoInitBindFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{
			name:  "real first-start exit 48 log",
			lines: mongoExit48Log,
			want:  true,
		},
		{
			name: "exit 48 after init without listener bind error",
			lines: []string{
				"MongoDB init process complete; ready for start up.",
				`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":48}}`,
			},
			want: false,
		},
		{
			name:  "bind failure without init banner (initialized volume)",
			lines: mongoBindFailureOnlyLog,
			want:  false,
		},
		{
			name:  "failed init script without init banner",
			lines: mongoFailedInitScriptLog,
			want:  false,
		},
		{
			name: "bind failure before init banner (wrong order)",
			lines: []string{
				`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
				"MongoDB init process complete; ready for start up.",
			},
			want: false,
		},
		{
			name: "bind failure on non-27017 port",
			lines: []string{
				"MongoDB init process complete; ready for start up.",
				`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27018 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
			},
			want: false,
		},
		{
			name: "clean temp shutdown exit 0 after init banner",
			lines: []string{
				"MongoDB init process complete; ready for start up.",
				`{"t":{"$date":"2026-12-10T23:03:26.004+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"SignalHandler","msg":"Shutting down","attr":{"exitCode":0}}`,
			},
			want: false,
		},
		{
			name:  "empty",
			lines: nil,
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := container.MongoInitBindFailureLines(tc.lines); got != tc.want {
				t.Errorf("MongoInitBindFailureLines() = %t, want %t", got, tc.want)
			}
		})
	}

	t.Run("stops scanning at line cap", func(t *testing.T) {
		lines := make([]string, 0, 2100)
		for i := range 2050 {
			lines = append(lines, fmt.Sprintf("noise line %d", i))
		}
		lines = append(lines, mongoExit48Log...)
		if container.MongoInitBindFailureLines(lines) {
			t.Fatal("matched past line cap, want bounded scan")
		}
	})

	t.Run("stops scanning at byte cap", func(t *testing.T) {
		chunk := strings.Repeat("x", 16<<10)
		lines := make([]string, 0, 80)
		for range 70 {
			lines = append(lines, chunk)
		}
		lines = append(lines, mongoExit48Log...)
		if container.MongoInitBindFailureLines(lines) {
			t.Fatal("matched past byte cap, want bounded scan")
		}
	})
}
