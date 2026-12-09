// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
)

// A service that reads a database on another server starts only once the private
// network holds its paths (ADR 0134): its runtime makes its environment's bridge,
// then waits for the paths the step names before it makes the container, so its
// first connection gets through. A path that doesn't come leaves nothing made, and
// a server with no private network refuses the step.
func TestAServiceWaitsForItsPortPathsBeforeItStarts(t *testing.T) {
	ref := resource.Ref{Kind: service.Kind, Scope: env, Name: "web"}
	desired := &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.27"}}}
	keys := []string{env + "/db"}
	run := func(t *testing.T, wait func(context.Context, []string) error) (*dockertest.Engine, error) {
		t.Helper()
		e := dockertest.New(t)
		images(e)
		bridged := false
		d := &container.Docker{
			Client: e.Client(),
			MeshBridge: func(ctx context.Context, _ string) (string, error) {
				if !bridged {
					bridged = true
					e.AddNetwork(docker.Network{ID: "face", Name: "managed", Driver: "bridge"})
				}
				return "managed", nil
			},
		}
		if wait != nil {
			d.MeshPortPaths = func(ctx context.Context, got []string) error {
				if _, err := e.Client().NetworkNamed(ctx, "managed"); err != nil {
					t.Errorf("the wait came before the bridge: %v", err)
				}
				if _, err := e.Client().InspectContainer(ctx, service.ContainerName(ref)); !docker.IsNotFound(err) {
					t.Errorf("web was made before its paths were held: %v", err)
				}
				return wait(ctx, got)
			}
		}
		local := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: d}})}
		steps, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: desired}})
		if err != nil {
			t.Fatal(err)
		}
		steps[0].PortPaths = keys
		return e, local.Apply(t.Context(), steps[0], desired)
	}

	var asked []string
	e, err := run(t, func(_ context.Context, got []string) error { asked = got; return nil })
	if err != nil || !slices.Equal(asked, keys) {
		t.Fatalf("with its paths held, web: %v, after waiting for %v", err, asked)
	}
	if c, err := e.Client().InspectContainer(t.Context(), service.ContainerName(ref)); err != nil || !c.State.Running {
		t.Fatalf("web doesn't run once its paths are held: %v", err)
	}

	e, err = run(t, func(context.Context, []string) error {
		return errors.New("the path for link db didn't open at both ends within 60 s. Open private network to check it")
	})
	if err == nil || !strings.Contains(err.Error(), "web doesn't start: the path for link db didn't open") {
		t.Fatalf("a path that doesn't come: %v", err)
	}
	if _, err := e.Client().InspectContainer(t.Context(), service.ContainerName(ref)); !docker.IsNotFound(err) {
		t.Fatalf("web was made though its path didn't come: %v", err)
	}

	if _, err := run(t, nil); err == nil || !strings.Contains(err.Error(), "web reads a database on another server, and this server has no private network to reach it") {
		t.Fatalf("a server with no private network: %v", err)
	}
}
