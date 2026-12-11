// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"context"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestIsOfficialMongoImageProvenance(t *testing.T) {
	e := dockertest.New(t)
	c := e.Client()
	d := &Docker{Client: c}

	e.Registry["mongo:8.0"] = dockertest.Image{
		Config: docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
	}
	if err := c.PullImage(t.Context(), "mongo:8.0", nil); err != nil {
		t.Fatal(err)
	}
	officialImg, err := c.InspectImage(t.Context(), "mongo:8.0")
	if err != nil {
		t.Fatal(err)
	}

	e.AddLocalImage("mongo:local-custom", dockertest.Image{
		Config: docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
	})
	localImg, err := c.InspectImage(t.Context(), "mongo:local-custom")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		container *docker.Container
		want      bool
	}{
		{
			name: "official image ref and digest",
			container: &docker.Container{
				Image:  officialImg.ID,
				Config: docker.Config{Image: "mongo:8.0"},
			},
			want: true,
		},
		{
			name: "pinned workload image ID with kept reference label and official digest",
			container: &docker.Container{
				Image: officialImg.ID,
				Config: docker.Config{
					Image:  officialImg.ID,
					Labels: map[string]string{labelKeptImageRef: "mongo:8.0"},
				},
			},
			want: true,
		},
		{
			name: "image ID without kept reference label stays out",
			container: &docker.Container{
				Image:  officialImg.ID,
				Config: docker.Config{Image: officialImg.ID},
			},
			want: false,
		},
		{
			name: "renamed repo stays out",
			container: &docker.Container{
				Image:  officialImg.ID,
				Config: docker.Config{Image: "ghcr.io/acme/mongo:8.0"},
			},
			want: false,
		},
		{
			name: "custom local image tagged mongo without registry RepoDigest stays out",
			container: &docker.Container{
				Image:  localImg.ID,
				Config: docker.Config{Image: "mongo:local-custom"},
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := d.inspectOfficialMongoImage(t.Context(), tc.container); got != tc.want {
				t.Errorf("inspectOfficialMongoImage() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestExistingUnarmedMongoContainerIsNotRecoveredByHealthy(t *testing.T) {
	e := dockertest.New(t)
	c := e.Client()
	e.Registry["mongo:8.0"] = dockertest.Image{
		Config:    docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes: []int{48},
		PrintsByStart: [][]string{{
			"MongoDB init process complete; ready for start up.",
			`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
		}},
	}
	if err := c.PullImage(t.Context(), "mongo:8.0", nil); err != nil {
		t.Fatal(err)
	}
	project := docker.Project("env_unarmed")
	name := docker.InstanceName(project, "db", 1)
	id, err := c.CreateContainer(t.Context(), name, &docker.CreateRequest{
		Image: "mongo:8.0",
		Labels: map[string]string{
			docker.LabelProject: project,
			docker.LabelService: "db",
			docker.LabelNumber:  "1",
			docker.LabelOneoff:  "False",
		},
		HostConfig: docker.HostConfig{RestartPolicy: docker.RestartPolicy{Name: "no"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	d := &Docker{Client: c, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
	target := Target{Project: project, Service: "db", Name: name}
	if err := d.Healthy(t.Context(), target); err == nil {
		t.Fatal("Healthy succeeded on an unarmed existing container exiting 48, want failure")
	}
}

// P1: verify step-scoped arming directly at the driver level so removing
// either the step-token match, the OnStepEnd clear, the context-cancel clear,
// or the OutcomeFunc guard fails a test on its own.
func TestMongoFirstStartArmingIsScopedToStep(t *testing.T) {
	setupContainer := func(t *testing.T, scope string) (*Docker, Target, string, *docker.Container) {
		t.Helper()
		e := dockertest.New(t)
		c := e.Client()
		e.Registry["mongo:8.0"] = dockertest.Image{
			Config:    docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
			ExitCodes: []int{48},
			PrintsByStart: [][]string{{
				"MongoDB init process complete; ready for start up.",
				`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
			}},
		}
		if err := c.PullImage(t.Context(), "mongo:8.0", nil); err != nil {
			t.Fatal(err)
		}
		project := docker.Project(scope)
		name := docker.InstanceName(project, "db", 1)
		id, err := c.CreateContainer(t.Context(), name, &docker.CreateRequest{
			Image: "mongo:8.0",
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "db",
				docker.LabelNumber:  "1",
				docker.LabelOneoff:  "False",
			},
			HostConfig: docker.HostConfig{RestartPolicy: docker.RestartPolicy{Name: "no"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		inspected, err := c.InspectContainer(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.StartContainer(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		d := &Docker{Client: c, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
		return d, Target{Project: project, Service: "db", Name: name}, id, inspected
	}

	t.Run("step B cannot use arming from still-active step A", func(t *testing.T) {
		d, target, id, inspected := setupContainer(t, "env_step_token")
		stepA := resource.WithOutcome(resource.WithStep(t.Context()), func(resource.Outcome) {})
		defer resource.EndStep(stepA)
		d.armFirstStart(stepA, inspected, nil)
		if d.firstStartOf(stepA, id) == nil {
			t.Fatal("step A arming not visible to step A")
		}

		// While step A is still active and its map entry is still present,
		// a distinct step B must not see or use step A's arming.
		var retriesB int
		stepB := resource.WithOutcome(resource.WithStep(t.Context()), func(o resource.Outcome) {
			if o.FirstStartRetry != nil {
				retriesB++
			}
		})
		defer resource.EndStep(stepB)
		if d.firstStartOf(stepB, id) != nil {
			t.Fatal("step B saw step A's arming, want nil")
		}
		if err := d.Healthy(stepB, target); err == nil {
			t.Fatal("step B recovered exit 48 using step A's arming, want failure")
		}
		if retriesB != 0 {
			t.Fatalf("step B reported %d retries, want 0", retriesB)
		}
	})

	t.Run("EndStep clears arming map entry and prevents recovery", func(t *testing.T) {
		d, target, id, inspected := setupContainer(t, "env_step_end")
		var retries int
		stepA := resource.WithOutcome(resource.WithStep(t.Context()), func(o resource.Outcome) {
			if o.FirstStartRetry != nil {
				retries++
			}
		})
		d.armFirstStart(stepA, inspected, nil)
		if _, ok := d.firstStarts.Load(id); !ok {
			t.Fatal("expected firstStarts entry while step A is active")
		}

		resource.EndStep(stepA)
		if _, ok := d.firstStarts.Load(id); ok {
			t.Fatal("firstStarts entry still present after EndStep")
		}
		if err := d.Healthy(stepA, target); err == nil {
			t.Fatal("Healthy recovered exit 48 after EndStep, want failure")
		}
		if retries != 0 {
			t.Fatalf("reported %d retries after EndStep, want 0", retries)
		}
	})

	t.Run("context cancellation clears arming map entry", func(t *testing.T) {
		d, _, id, inspected := setupContainer(t, "env_step_cancel")
		cancelCtx, cancel := context.WithCancel(t.Context())
		stepC := resource.WithOutcome(resource.WithStep(cancelCtx), func(resource.Outcome) {})
		d.armFirstStart(stepC, inspected, nil)
		if _, ok := d.firstStarts.Load(id); !ok {
			t.Fatal("expected firstStarts entry before cancel")
		}
		cancel()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := d.firstStarts.Load(id); !ok {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("firstStarts entry still present after step context cancellation")
	})

	t.Run("step without outcome callback is never armed", func(t *testing.T) {
		d, target, id, inspected := setupContainer(t, "env_step_no_outcome")
		step := resource.WithStep(t.Context())
		defer resource.EndStep(step)
		d.armFirstStart(step, inspected, nil)
		if _, ok := d.firstStarts.Load(id); ok {
			t.Fatal("container was armed without an active revision outcome callback")
		}
		if err := d.Healthy(step, target); err == nil {
			t.Fatal("Healthy recovered exit 48 without outcome callback, want failure")
		}
	})
}
