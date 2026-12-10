// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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
			Settle: 50 * time.Millisecond,
			Poll:   10 * time.Millisecond,
			Soak:   -1,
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

// Once a reader of a link across servers passes its own check, its runtime checks
// it reaches its database from the container itself (ADR 0134, step 5): a reader
// that doesn't fails its step, which rolls the change back, with words that say
// why. The wait for its paths comes before the lock on named networks, so another
// container joining one doesn't wait behind it (the review's L4).
func TestAReaderReachesItsDatabaseBeforeItsStepEnds(t *testing.T) {
	ref := resource.Ref{Kind: service.Kind, Scope: env, Name: "web"}
	other := resource.Ref{Kind: service.Kind, Scope: env, Name: "api"}
	desired := &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.27", ExternalNetworks: []string{"shared"}}}}
	keys := []string{env + "/db"}
	run := func(t *testing.T, check func(context.Context, []string, string) error) (*dockertest.Engine, error) {
		t.Helper()
		e := dockertest.New(t)
		images(e)
		e.AddNetwork(docker.Network{ID: "beef", Name: "shared", Driver: "bridge"})
		e.AddNetwork(docker.Network{ID: "face", Name: "managed", Driver: "bridge"})
		d := &container.Docker{
			Client:        e.Client(),
			Settle:        50 * time.Millisecond,
			Poll:          10 * time.Millisecond,
			Soak:          -1,
			MeshBridge:    func(context.Context, string) (string, error) { return "managed", nil },
			MeshPortCheck: check,
		}
		local := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: d}})}
		d.MeshPortPaths = func(ctx context.Context, _ []string) error {
			// Another container joining a named network goes ahead meanwhile.
			done := make(chan error, 1)
			go func() {
				steps, err := local.Plan(ctx, []resource.Desired{{Ref: other, Spec: desired}})
				if err == nil {
					err = local.Apply(ctx, steps[0], desired)
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("api, while web waits for its paths: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Error("api waited behind web's wait for its paths")
			}
			return nil
		}
		steps, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: desired}})
		if err != nil {
			t.Fatal(err)
		}
		steps[0].PortPaths = keys
		return e, local.Apply(t.Context(), steps[0], desired)
	}

	var asked []string
	var from string
	e, err := run(t, func(_ context.Context, got []string, container string) error {
		asked, from = got, container
		return nil
	})
	if err != nil || !slices.Equal(asked, keys) {
		t.Fatalf("a reader that reaches its database: %v, after checking %v", err, asked)
	}
	c, err := e.Client().InspectContainer(t.Context(), service.ContainerName(ref))
	if err != nil || !c.State.Running || c.ID != from {
		t.Fatalf("the check ran from %q, not web: %+v %v", from, c, err)
	}

	_, err = run(t, func(context.Context, []string, string) error {
		return errors.New("db didn't answer its link db within 30 s, so the change rolls back. Open private network to check the path")
	})
	var f *resource.Failure
	if !errors.As(err, &f) || f.Plain != "web doesn't reach its database: db didn't answer its link db within 30 s, so the change rolls back. Open private network to check the path" {
		t.Fatalf("a reader that doesn't reach its database: %v", err)
	}
}

func TestAStagedCacheHoldsItsLinkNetworkAlias(t *testing.T) {
	e := dockertest.New(t)
	images(e)
	const staged, other = "env_01KAT4ZR6E3V0Y5XBKZB5D9Q6N_cache-link", "env_01KAT4ZR6E3V0Y5XBKZB5D9Q6P_other-link"
	for _, name := range []string{staged, other} {
		e.AddNetwork(docker.Network{ID: name, Name: name, Driver: "bridge"})
	}
	d := &container.Docker{
		Client: e.Client(), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1,
		Joins: func(container.Target) []container.Join {
			return []container.Join{{Network: staged, Alias: "cache"}, {Network: other, Alias: "other"}}
		},
	}
	ref := resource.Ref{Kind: service.Kind, Scope: env, Name: "db"}
	local := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: d}})}
	desired := &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.27"}}}
	ctx := resource.WithFleetCacheStage(t.Context(), resource.FleetCacheStage{LinkNetworks: []string{staged}})
	if err := local.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionCreate}, desired); err != nil {
		t.Fatal(err)
	}
	c, err := e.Client().InspectContainer(ctx, service.ContainerName(ref))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.NetworkEndpoint(staged, ""); got == nil || len(got.Aliases) != 0 {
		t.Fatalf("staged link should be attached with no alias: %+v", got)
	}
	if got := c.NetworkEndpoint(other, ""); got == nil || !slices.Equal(got.Aliases, []string{"other"}) {
		t.Fatalf("unrelated link should keep its alias: %+v", got)
	}
}
