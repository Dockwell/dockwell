// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// TestFailoverArmedContainerKeepsRestartNoOnRecreate verifies that recreating
// or updating a failover-armed database container keeps Docker's restart policy
// at "no" (Layer 3 isolated-reboot guard, ADR 0137) while Read reports the
// saved desired restart policy so reconciliation does not see drift.
func TestFailoverArmedContainerKeepsRestartNoOnRecreate(t *testing.T) {
	ctx := t.Context()
	e := dockertest.New(t)
	images(e)

	kept := &volume.Kept{}
	rt := &container.Docker{
		Client:     e.Client(),
		Settle:     time.Millisecond,
		Poll:       time.Millisecond,
		Soak:       -1,
		HealthWait: time.Second,
		Deleted:    kept,
		FailoverRestartPolicy: func(project, svc string) (resourcev1.RestartPolicy, uint32, bool) {
			if project == docker.Project(env) && svc == "orders-db" {
				return resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED, 0, true
			}
			return resourcev1.RestartPolicy_RESTART_POLICY_UNSPECIFIED, 0, false
		},
	}
	c := container.Driver{Runtime: rt}
	reg := resource.NewRegistry(&c, &service.Driver{Containers: c},
		&volume.Driver{Runtime: &volume.Docker{Client: rt.Client, Kept: kept}})
	local := resource.Local{Drivers: reg}

	volRef := resource.Ref{Kind: volume.Kind, Scope: env, Name: "pgdata"}
	apply(t, local, volRef, &resourcev1.Volume{Driver: "local"})

	ref := resource.Ref{Kind: service.Kind, Scope: env, Name: "orders-db"}
	app := &resourcev1.Container{
		Image:   "postgres:17",
		Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
		Mounts: []*resourcev1.Mount{{
			Source: &resourcev1.Mount_Volume{Volume: "pgdata"},
			Target: "/var/lib/postgresql/data",
		}},
	}
	spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: app}}
	apply(t, local, ref, spec)

	got, err := rt.Client.ServiceContainer(ctx, docker.Project(env), "orders-db")
	if err != nil {
		t.Fatal(err)
	}
	if got.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("created armed container restart policy = %q, want \"no\"", got.HostConfig.RestartPolicy.Name)
	}

	// Planning again must see no drift because Read maps armed "no" back to saved policy.
	steps, err := local.Plan(ctx, []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	if steps[0].Action != resource.ActionNone {
		t.Fatalf("armed container planned drift action %v, want ActionNone", steps[0].Action)
	}

	// Trigger a recreate via env change and verify the recreated container still has restart "no".
	app.Env = map[string]string{"POSTGRES_INITDB_ARGS": "--data-checksums"}
	apply(t, local, ref, spec)
	got, err = rt.Client.ServiceContainer(ctx, docker.Project(env), "orders-db")
	if err != nil {
		t.Fatal(err)
	}
	if got.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("recreated armed container restart policy = %q, want \"no\"", got.HostConfig.RestartPolicy.Name)
	}
}
