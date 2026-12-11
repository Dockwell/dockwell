// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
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
		mounts        []*resourcev1.Mount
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
			name:          "recovers with index.docker.io official image",
			image:         "index.docker.io/library/mongo:8.0",
			entrypoint:    []string{"/usr/local/bin/docker-entrypoint.sh"},
			cmd:           []string{"--wiredTigerCacheSizeGB", "1"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			wantRetries:   1,
		},
		{
			name:          "fails after two exit 48s (only one retry allowed)",
			image:         "mongo:9.0.8",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48, 48},
			printsByStart: [][]string{mongoExit48Log, mongoExit48Log},
			wantErr:       true,
			wantRetries:   1,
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
			name:          "fails when custom path has same docker-entrypoint.sh basename",
			image:         "mongo:8.0",
			entrypoint:    []string{"/custom/docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			wantErr:       true,
			wantRetries:   0,
		},
		{
			name:          "fails when mount shadows /usr/local/bin/docker-entrypoint.sh",
			image:         "mongo:8.0",
			entrypoint:    []string{"docker-entrypoint.sh"},
			cmd:           []string{"mongod"},
			exitCodes:     []int{48},
			printsByStart: [][]string{mongoExit48Log},
			mounts: []*resourcev1.Mount{
				{Source: &resourcev1.Mount_HostPath{HostPath: "/tmp/fake-entrypoint.sh"}, Target: "/usr/local/bin/docker-entrypoint.sh", ReadOnly: true},
			},
			wantErr:     true,
			wantRetries: 0,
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
				Mounts:       tc.mounts,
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

// N1 probe 1: offline reconcile (Deploy.Reconcile set, no revision outcome
// callback) must never arm or retry a MongoDB exit 48.
func TestMongoDBFirstStartExit48NeverRetriesDuringOfflineReconcile(t *testing.T) {
	e := dockertest.New(t)
	const image = "mongo:8.0"
	e.Registry[image] = dockertest.Image{
		Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes:     []int{48},
		PrintsByStart: [][]string{mongoExit48Log},
	}
	var startCalls atomic.Int32
	e.Intercept(func(r *http.Request) error {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start") {
			startCalls.Add(1)
		}
		return nil
	})
	rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
	l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
	ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_reconcile", Name: "db"}
	spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
		Image:   image,
		Restart: resourcev1.RestartPolicy_RESTART_POLICY_NO,
	}}}
	plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}

	// Offline reconciler sets Deploy.Reconcile and has no WithOutcome callback.
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{Revision: 1, Change: "chg_1", Reconcile: "rec_1"})
	if err := l.Apply(ctx, plan[0], spec); err == nil {
		t.Fatal("offline reconcile Apply succeeded on exit 48, want failure")
	}
	if starts := startCalls.Load(); starts != 1 {
		t.Fatalf("offline reconcile StartContainer calls = %d, want 1", starts)
	}

	// Even if a caller attaches an outcome callback alongside Deploy.Reconcile,
	// reconcile must stay excluded.
	startCalls.Store(0)
	var retries int
	ctxWithOutcome := resource.WithOutcome(ctx, func(o resource.Outcome) {
		if o.FirstStartRetry != nil {
			retries++
		}
	})
	e2 := dockertest.New(t)
	e2.Registry[image] = dockertest.Image{
		Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes:     []int{48},
		PrintsByStart: [][]string{mongoExit48Log},
	}
	e2.Intercept(func(r *http.Request) error {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start") {
			startCalls.Add(1)
		}
		return nil
	})
	rt2 := &container.Docker{Client: e2.Client(), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
	l2 := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt2}})}
	plan2, err := l2.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	if err := l2.Apply(ctxWithOutcome, plan2[0], spec); err == nil {
		t.Fatal("reconcile Apply with outcome callback succeeded on exit 48, want failure")
	}
	if retries != 0 || startCalls.Load() != 1 {
		t.Fatalf("reconcile retries=%d starts=%d, want 0 and 1", retries, startCalls.Load())
	}
}

// N1 probe 2: creating a container into the paused state must not leave
// arming behind for a later Resume step on that same existing container.
func TestMongoDBFirstStartExit48NeverRetriesPausedCreateThenResume(t *testing.T) {
	e := dockertest.New(t)
	const image = "mongo:8.0"
	e.Registry[image] = dockertest.Image{
		Config:        docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		Starting:      true,
		PrintsByStart: [][]string{mongoExit48Log},
	}
	rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: 2 * time.Millisecond, HealthWait: 2 * time.Second, Soak: -1}
	l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
	ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_paused", Name: "db"}
	cname := docker.InstanceName(docker.Project(ref.Scope), "db", 1)

	pausedSpec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
		Image:           image,
		Restart:         resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
		DesiredRunState: resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED,
		Healthcheck: &resourcev1.Healthcheck{
			Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
		},
	}}}
	createPlan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: pausedSpec}})
	if err != nil {
		t.Fatal(err)
	}
	createCtx := resource.WithOutcome(t.Context(), func(resource.Outcome) {})
	if err := l.Apply(createCtx, createPlan[0], pausedSpec); err != nil {
		t.Fatalf("paused create Apply failed: %v", err)
	}

	// Now resume the existing container in a new revision step; if it restarts
	// with exit 48 even with full init+bind logs, Resume must NOT retry/absorb.
	runningSpec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
		Image:           image,
		Restart:         resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
		DesiredRunState: resourcev1.DesiredRunState_DESIRED_RUN_STATE_RUNNING,
		Healthcheck: &resourcev1.Healthcheck{
			Test: []string{"CMD-SHELL", "mongosh --eval 'db.adminCommand(\"ping\")'"},
		},
	}}}
	resumePlan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: runningSpec}})
	if err != nil {
		t.Fatal(err)
	}
	var triggered atomic.Bool
	var retries int
	resumeCtx := resource.WithActivities(t.Context(), func(a resource.Activity) {
		if a.Phase == resource.PhaseChecking && triggered.CompareAndSwap(false, true) {
			e.SetRestarting(cname, 48)
			e.ResumeRestart(cname)
			e.SetHealth(cname, "healthy", "ok")
		}
	})
	resumeCtx = resource.WithOutcome(resumeCtx, func(o resource.Outcome) {
		if o.FirstStartRetry != nil {
			retries++
		}
	})
	if err := l.Apply(resumeCtx, resumePlan[0], runningSpec); err == nil {
		t.Fatal("Resume after paused create absorbed exit 48, want failure")
	}
	if retries != 0 {
		t.Fatalf("Resume reported %d retries, want 0", retries)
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

	plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Apply(resource.WithOutcome(t.Context(), func(resource.Outcome) {}), plan[0], spec); err != nil {
		t.Fatalf("initial Apply failed: %v", err)
	}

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
	t.Run("observed while restarting and reads log once across backoff polls", func(t *testing.T) {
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
			t.Errorf("container log reads across backoff polls = %d, want 1", reads)
		}
		if starts := startCalls.Load(); starts != 1 {
			t.Errorf("StartContainer calls under restart policy = %d, want 1 (never started manually on retry)", starts)
		}
	})

	t.Run("restarted between polls with verified exit 48 in log", func(t *testing.T) {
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
		ctx = resource.WithOutcome(ctx, func(resource.Outcome) {})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded after exit 48 + exit 100 between polls, want failure")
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

		// Right before waitHealthy's first inspect, simulate 2 restarts so
		// RestartCount is already 2 (> limit 1) and healthy on inspect #1.
		var started, tripped atomic.Bool
		e.Intercept(func(r *http.Request) error {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start") {
				started.Store(true)
				return nil
			}
			if started.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") && tripped.CompareAndSwap(false, true) {
				for range 2 {
					e.SetRestarting(cname, 48)
					e.ResumeRestart(cname)
				}
				e.SetHealth(cname, "healthy", "ok")
			}
			return nil
		})
		ctx := resource.WithOutcome(t.Context(), func(resource.Outcome) {})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded when RestartCount was already 2 at first inspect, want failure")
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
		ctx := resource.WithOutcome(t.Context(), func(resource.Outcome) {})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded by manually starting a container with on-failure policy, want failure")
		}
		if starts := startCalls.Load(); starts != 1 {
			t.Fatalf("StartContainer calls = %d, want 1 (must not manually start under restart policy)", starts)
		}
	})

	t.Run("restarted between polls without exit 48 bind evidence still fails", func(t *testing.T) {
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
		ctx = resource.WithOutcome(ctx, func(resource.Outcome) {})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded after non-48 restart, want failure")
		}
	})
}

func TestIsMongoInitEntrypoint(t *testing.T) {
	stockImg := &docker.Image{Config: &docker.Config{
		Entrypoint: []string{"docker-entrypoint.sh"},
		Env:        []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
	}}
	customImg := &docker.Image{Config: &docker.Config{
		Entrypoint: []string{"/custom/docker-entrypoint.sh"},
	}}
	for _, tc := range []struct {
		name       string
		entrypoint []string
		cmd        []string
		img        *docker.Image
		env        []string
		mounts     []docker.MountPoint
		want       bool
	}{
		{"official default", []string{"docker-entrypoint.sh"}, []string{"mongod"}, stockImg, nil, nil, true},
		{"official full path", []string{"/usr/local/bin/docker-entrypoint.sh"}, []string{"mongod"}, stockImg, nil, nil, true},
		{"official empty cmd", []string{"docker-entrypoint.sh"}, nil, stockImg, nil, nil, true},
		{"official flag only", []string{"docker-entrypoint.sh"}, []string{"--port", "27017"}, stockImg, nil, nil, true},
		{"non-shadowing mounts", []string{"docker-entrypoint.sh"}, []string{"mongod"}, stockImg, nil, []docker.MountPoint{
			{Destination: "/data/db"}, {Destination: "/docker-entrypoint-initdb.d"},
		}, true},
		{"cleared entrypoint", nil, []string{"mongod"}, stockImg, nil, nil, false},
		{"empty entrypoint slice", []string{}, []string{"mongod"}, stockImg, nil, nil, false},
		{"shell wrapper entrypoint", []string{"sh", "-c"}, []string{"exec mongod"}, stockImg, nil, nil, false},
		{"entrypoint with extra arg", []string{"docker-entrypoint.sh", "sh"}, []string{"mongod"}, stockImg, nil, nil, false},
		{"non-server mongodump", []string{"docker-entrypoint.sh"}, []string{"mongodump"}, stockImg, nil, nil, false},
		{"non-server mongos", []string{"docker-entrypoint.sh"}, []string{"mongos", "--configdb", "rs/a:27019"}, stockImg, nil, nil, false},
		{"custom absolute path with same basename", []string{"/custom/docker-entrypoint.sh"}, []string{"mongod"}, stockImg, nil, nil, false},
		{"bare name without stock image config", []string{"docker-entrypoint.sh"}, []string{"mongod"}, customImg, nil, nil, false},
		{"bare name with custom PATH prefix", []string{"docker-entrypoint.sh"}, []string{"mongod"}, stockImg, []string{"PATH=/tmp:/usr/local/bin:/usr/bin"}, nil, false},
		{"mount shadows entrypoint file directly", []string{"/usr/local/bin/docker-entrypoint.sh"}, []string{"mongod"}, stockImg, nil, []docker.MountPoint{
			{Destination: "/usr/local/bin/docker-entrypoint.sh"},
		}, false},
		{"mount shadows /usr/local/bin", []string{"docker-entrypoint.sh"}, []string{"mongod"}, stockImg, nil, []docker.MountPoint{
			{Destination: "/usr/local/bin"},
		}, false},
		{"mount shadows /usr/local/sbin ahead of /usr/local/bin", []string{"docker-entrypoint.sh"}, []string{"mongod"}, stockImg, nil, []docker.MountPoint{
			{Destination: "/usr/local/sbin"},
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := container.IsMongoInitEntrypoint(tc.entrypoint, tc.cmd, tc.img, tc.env, tc.mounts); got != tc.want {
				t.Errorf("IsMongoInitEntrypoint(%v, %v) = %t, want %t", tc.entrypoint, tc.cmd, got, tc.want)
			}
		})
	}
}

func encodeDockerLogFrames(lines []string) []byte {
	var buf bytes.Buffer
	for _, line := range lines {
		payload := "2026-12-10T23:03:26.000000000Z " + line + "\n"
		var hdr [8]byte
		hdr[0] = byte(docker.Stdout)
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
		buf.Write(hdr[:])
		buf.WriteString(payload)
	}
	return buf.Bytes()
}

type countingReadCloser struct {
	r    io.Reader
	read atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *countingReadCloser) Close() error { return nil }

func TestMongoInitBindFailure(t *testing.T) {
	const byteCap = 1 << 20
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
			name:  "two init-complete bind failures rejected",
			lines: append(append([]string(nil), mongoExit48Log...), mongoExit48Log...),
			want:  false,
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
			raw := encodeDockerLogFrames(tc.lines)
			r := docker.NewLogReader(io.NopCloser(bytes.NewReader(raw)), false, byteCap)
			defer r.Close()
			if got := container.MongoInitBindFailure(r); got != tc.want {
				t.Errorf("MongoInitBindFailure() = %t, want %t", got, tc.want)
			}
		})
	}

	// N3: exercise the production matcher's line cap directly (total bytes stay
	// far below 1 MiB so removing the line cap fails this test).
	t.Run("stops scanning at line cap", func(t *testing.T) {
		lines := make([]string, 0, 2050)
		for i := range 2005 {
			lines = append(lines, fmt.Sprintf("n%d", i))
		}
		lines = append(lines, mongoExit48Log...)
		raw := encodeDockerLogFrames(lines)
		if len(raw) >= byteCap {
			t.Fatalf("fixture too large (%d bytes); must stay below byte cap to isolate line cap", len(raw))
		}
		r := docker.NewLogReader(io.NopCloser(bytes.NewReader(raw)), false, byteCap)
		defer r.Close()
		if container.MongoInitBindFailure(r) {
			t.Fatal("matched past line cap, want bounded scan")
		}
	})

	// N3: exercise the production matcher's wire-byte cap even on an uncapped
	// reader (removing wireBytes > mongoMaxLogBytes fails this test).
	t.Run("stops scanning at wire byte cap", func(t *testing.T) {
		chunk := strings.Repeat("x", 16<<10)
		lines := make([]string, 0, 75)
		for range 70 {
			lines = append(lines, chunk)
		}
		lines = append(lines, mongoExit48Log...)
		raw := encodeDockerLogFrames(lines)
		r := docker.NewLogReader(io.NopCloser(bytes.NewReader(raw)), false, 0)
		defer r.Close()
		if container.MongoInitBindFailure(r) {
			t.Fatal("matched past wire byte cap, want bounded scan")
		}
	})

	// N3: a fragmented oversized response (one >1.5 MiB line split across 16 KiB
	// frames without a newline, whose kept Text is only 16 KiB) must be stopped
	// by the pre-decode byte limit ahead of frame decoding and must NOT
	// authorize recovery.
	t.Run("fragmented oversized response stopped ahead of frame decoding", func(t *testing.T) {
		var buf bytes.Buffer
		// Valid init banner + bind failure first, followed by a single huge
		// fragmented line (100 x 16 KiB = 1.6 MiB without newline until the end)
		// so the response stream exceeds 1 MiB.
		buf.Write(encodeDockerLogFrames(mongoExit48Log))
		part := "2026-12-10T23:03:26.000000000Z " + strings.Repeat("A", 16<<10)
		for i := range 100 {
			payload := part
			if i == 99 {
				payload += "\n"
			}
			var hdr [8]byte
			hdr[0] = byte(docker.Stdout)
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
			buf.Write(hdr[:])
			buf.WriteString(payload)
		}
		src := &countingReadCloser{r: bytes.NewReader(buf.Bytes())}
		r := docker.NewLogReader(src, false, byteCap)
		defer r.Close()
		if container.MongoInitBindFailure(r) {
			t.Fatal("fragmented oversized response authorized recovery, want refusal")
		}
		if got := src.read.Load(); got > byteCap+1 {
			t.Fatalf("read %d bytes from response stream, want <= %d (pre-decode cap)", got, byteCap+1)
		}
	})

	// P2: verify end-to-end through Apply / ContainerLogs that MaxBytes on the
	// production ContainerLogs call bounds raw bytes served for a single
	// unterminated fragmented line (removing MaxBytes causes LogReader.Next to
	// drain the entire 8 MiB line instead of stopping around 1 MiB).
	t.Run("oversized fragmented log in Apply fails closed and stops stream at MaxBytes", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:    docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			ExitCodes: []int{48},
		}

		// Reverse proxy over a local Unix socket forwarding everything except
		// /logs to dockertest; /logs streams valid mongoExit48Log followed by
		// one 8 MiB unterminated fragmented line in 16 KiB frames while
		// counting raw bytes written until the client closes the connection.
		proxySock := filepath.Join(t.TempDir(), "docker-proxy.sock")
		ln, err := net.Listen("unix", proxySock)
		if err != nil {
			t.Fatal(err)
		}
		targetURL, _ := url.Parse("http://docker")
		rp := httputil.NewSingleHostReverseProxy(targetURL)
		rp.Transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", e.Socket)
			},
		}
		var logBytesServed atomic.Int64
		var logRequests atomic.Int32
		srv := &http.Server{
			ReadHeaderTimeout: 5 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs") && r.URL.Query().Get("tail") == "all" {
					logRequests.Add(1)
					w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
					w.WriteHeader(http.StatusOK)
					flusher, _ := w.(http.Flusher)
					head := encodeDockerLogFrames(mongoExit48Log)
					if n, err := w.Write(head); err == nil {
						logBytesServed.Add(int64(n))
						if flusher != nil {
							flusher.Flush()
						}
					} else {
						return
					}
					part := "2026-12-10T23:03:26.000000000Z " + strings.Repeat("z", 16<<10)
					var hdr [8]byte
					hdr[0] = byte(docker.Stdout)
					// 512 x 16 KiB = 8 MiB single unterminated line; only the
					// final chunk ends with a newline.
					for i := range 512 {
						if r.Context().Err() != nil {
							return
						}
						payload := part
						if i == 511 {
							payload += "\n"
						}
						binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
						n1, err := w.Write(hdr[:])
						logBytesServed.Add(int64(n1))
						if err != nil {
							return
						}
						n2, err := io.WriteString(w, payload)
						logBytesServed.Add(int64(n2))
						if err != nil {
							return
						}
						if flusher != nil {
							flusher.Flush()
						}
					}
					return
				}
				rp.ServeHTTP(w, r)
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })

		rt := &container.Docker{Client: docker.New(proxySock), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
		l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
		ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo_oversized", Name: "db"}
		spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   image,
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_NO,
		}}}
		plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}
		var retries int
		ctx := resource.WithOutcome(t.Context(), func(o resource.Outcome) {
			if o.FirstStartRetry != nil {
				retries++
			}
		})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded with oversized log exceeding byte cap, want failure")
		}
		if retries != 0 {
			t.Fatalf("reported %d retries on oversized log, want 0", retries)
		}
		if logRequests.Load() != 1 {
			t.Fatalf("expected 1 /logs request, got %d", logRequests.Load())
		}
		// With MaxBytes = 1 MiB wired on ContainerLogs, the client closes at
		// 1 MiB + 1 bytes; allow generous headroom for Unix socket buffering
		// while still failing decisively if MaxBytes is removed (which drains
		// all 8 MiB before returning a single line).
		if served := logBytesServed.Load(); served >= 3<<20 {
			t.Fatalf("/logs served %d bytes for an 8 MiB fragmented line, want < 3 MiB (MaxBytes not wired on ContainerLogs)", served)
		}
	})
}
