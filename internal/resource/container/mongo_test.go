// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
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

func TestMongoDBFirstStartExit48RecoversWhenStopped(t *testing.T) {
	for _, tc := range []struct {
		name        string
		image       string
		cmd         []string
		exitCodes   []int
		wantErr     bool
		wantRetries int
	}{
		{
			name:        "recovers after one exit 48",
			image:       "mongo:8.0",
			cmd:         []string{"mongod"},
			exitCodes:   []int{48},
			wantRetries: 1,
		},
		{
			name:        "recovers after two exit 48s",
			image:       "mongo:9.0.8",
			cmd:         []string{"mongod"},
			exitCodes:   []int{48, 48},
			wantRetries: 2,
		},
		{
			name:        "fails after three exit 48s",
			image:       "mongo:8.0",
			cmd:         []string{"mongod"},
			exitCodes:   []int{48, 48, 48},
			wantErr:     true,
			wantRetries: 2,
		},
		{
			name:        "does not retry another exit code",
			image:       "mongo:8.0",
			cmd:         []string{"mongod"},
			exitCodes:   []int{1},
			wantErr:     true,
			wantRetries: 0,
		},
		{
			name:        "does not retry non-MongoDB exit 48",
			image:       "postgres:17",
			cmd:         []string{"postgres"},
			exitCodes:   []int{48},
			wantErr:     true,
			wantRetries: 0,
		},
		{
			name:        "does not retry non-server mongodump exit 48",
			image:       "mongo:8.0",
			cmd:         []string{"mongodump"},
			exitCodes:   []int{48},
			wantErr:     true,
			wantRetries: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := dockertest.New(t)
			e.Registry[tc.image] = dockertest.Image{
				Config:    docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: tc.cmd},
				ExitCodes: tc.exitCodes,
				Prints:    mongoExit48Log,
			}
			rt := &container.Docker{Client: e.Client(), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
			l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
			ref := resource.Ref{Kind: service.Kind, Scope: "env_mongo", Name: "db"}
			spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image:   tc.image,
				Command: tc.cmd,
				Restart: resourcev1.RestartPolicy_RESTART_POLICY_NO,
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

func TestMongoDBFirstStartExit48RecoversWhenRestartPolicyRestartsIt(t *testing.T) {
	t.Run("observed while restarting", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:9.0.8"
		e.Registry[image] = dockertest.Image{
			Config:   docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting: true,
			Prints:   mongoExit48Log,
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

		// Once waitHealthy enters PhaseChecking (with restarts=0 recorded), put the
		// container into Restarting with exit code 48; once waitHealthy absorbs it
		// and reports the retry, finish the restart so it comes up healthy.
		var triggered atomic.Bool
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
				e.ResumeRestart(cname)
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

	t.Run("restarted between polls with init exit 48 in log", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:   docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting: true,
			Prints:   mongoExit48Log,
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

		// Between poll 1 and poll 2 of waitHealthy, Docker restarts the container
		// and clears ExitCode to 0 while keeping RestartCount=1 and the init exit-48 log.
		var triggered atomic.Bool
		var mu sync.Mutex
		var retries []resource.FirstStartRetry
		ctx := resource.WithActivities(t.Context(), func(a resource.Activity) {
			if a.Phase == resource.PhaseChecking && triggered.CompareAndSwap(false, true) {
				e.SetRestarting(cname, 48)
				e.ResumeRestart(cname)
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

	t.Run("restarted between polls without exit 48 in log still fails", func(t *testing.T) {
		e := dockertest.New(t)
		const image = "mongo:8.0"
		e.Registry[image] = dockertest.Image{
			Config:   docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			Starting: true,
			Prints:   []string{"MongoDB init process complete; ready for start up.", `{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":100}}`},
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
			}
		})
		if err := l.Apply(ctx, plan[0], spec); err == nil {
			t.Fatal("Apply succeeded after non-48 restart, want failure")
		}
	})
}

func TestIsMongoServer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		image      string
		entrypoint []string
		cmd        []string
		want       bool
	}{
		{"official default", "mongo:8.0", []string{"docker-entrypoint.sh"}, []string{"mongod"}, true},
		{"official digest", "mongo:9.0.8@sha256:" + strings.Repeat("a", 64), nil, nil, true},
		{"official flag only", "docker.io/library/mongo:8.0", []string{"docker-entrypoint.sh"}, []string{"--port", "27017"}, true},
		{"non-server mongodump", "mongo:8.0", []string{"docker-entrypoint.sh"}, []string{"mongodump"}, false},
		{"non-server mongos", "mongo:8.0", []string{"docker-entrypoint.sh"}, []string{"mongos", "--configdb", "rs/a:27019"}, false},
		{"custom entrypoint", "mongo:8.0", []string{"/custom-init.sh"}, []string{"mongod"}, false},
		{"bitnami image", "bitnami/mongodb:8.0", nil, []string{"mongod"}, false},
		{"postgres image", "postgres:17", nil, []string{"postgres"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := container.IsMongoServer(tc.image, tc.entrypoint, tc.cmd); got != tc.want {
				t.Errorf("IsMongoServer(%q, %v, %v) = %t, want %t", tc.image, tc.entrypoint, tc.cmd, got, tc.want)
			}
		})
	}
}

func TestMongoInitExited48(t *testing.T) {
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
			name: "exit 48 after init without listener line",
			lines: []string{
				"MongoDB init process complete; ready for start up.",
				`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":48}}`,
			},
			want: true,
		},
		{
			name: "exit 48 without init banner",
			lines: []string{
				`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
				`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":48}}`,
			},
			want: false,
		},
		{
			name: "other exit code after init",
			lines: []string{
				"MongoDB init process complete; ready for start up.",
				`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":100}}`,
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
			if got := container.MongoInitExited48(tc.lines); got != tc.want {
				t.Errorf("MongoInitExited48() = %t, want %t", got, tc.want)
			}
		})
	}
}
