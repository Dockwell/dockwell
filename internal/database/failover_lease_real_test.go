// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
)

func TestDatabaseFailoverLeaseAndRestartOnRealDocker(t *testing.T) {
	const image = replicaFixtureImage
	client := dockertest.Real(t)
	ctx := t.Context()
	env := id.New(id.Environment)
	project := docker.Project(env)
	dockertest.Cleanup(t, client, project)
	if err := client.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	vol := docker.ScopedName(project, "failover-data")
	t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), vol) })
	cid, err := client.CreateContainer(ctx, docker.ContainerName(project, "db"), &docker.CreateRequest{
		Config: docker.Config{
			Image: image,
			Env:   []string{"POSTGRES_PASSWORD=fixture-postgres-password"},
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			Mounts:        []docker.Mount{{Type: "volume", Source: vol, Target: "/var/lib/postgresql/data"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveContainer(context.Background(), cid, true) })
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatal(err)
	}

	rt := &ReplicaRuntime{
		Client:   client,
		FenceDir: t.TempDir(),
		Address: func(context.Context, string, *docker.Container) (string, error) {
			return "10.112.1.10", nil
		},
	}
	var clock atomic.Int64
	clock.Store(int64(10 * time.Second))
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return time.Duration(clock.Load()) }
	rt.Leases = mgr
	rt.InstallFence()

	before, err := client.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	p := &spec.PostgresReplica{
		DatabaseId:    "svc_real_failover",
		Service:       "db",
		Slot:          "dw_rep_abcdef1234567890abcdef12",
		PrimaryVolume: vol,
		Port:          5432,
		FirstUser:     "postgres",
	}
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     1,
		LeaseKey:       testLeaseKey(t),
	}); err != nil {
		t.Fatalf("ARM_LEASE on real Docker failed: %v", err)
	}
	afterArm, err := client.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	if !afterArm.State.Running || afterArm.State.StartedAt != before.State.StartedAt || afterArm.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("ARM_LEASE must set restart=no without restarting container: before=%+v after=%+v", before.State, afterArm.State)
	}

	// M2: stop container while lease is valid; supervisor restarts it on real Docker.
	if err := client.StopContainer(ctx, cid, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	mgr.superviseOnce(ctx)
	restarted, err := client.InspectContainer(ctx, cid)
	if err != nil || !restarted.State.Running {
		t.Fatalf("M2 supervisor did not restart primary on real Docker: running=%v err=%v", restarted.State.Running, err)
	}

	// Lease expiry at 27 s stops container and Layer 3 blocks StartContainer.
	clock.Store(int64(37 * time.Second))
	mgr.stepPrimaries(ctx)
	fenced, err := client.InspectContainer(ctx, cid)
	if err != nil || fenced.State.Running {
		t.Fatalf("Layer 1 self-fence did not stop real Docker primary: running=%v err=%v", fenced.State.Running, err)
	}
	if err := client.StartContainer(ctx, cid); !errors.Is(err, ErrFailoverLeaseRequired) {
		t.Fatalf("Layer 3 GuardStart did not block start on real Docker: %v", err)
	}

	// Disarm restores restart policy to unless-stopped and allows start again.
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope:      env,
		Replica:    p,
		Operation:  agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE,
		Generation: 2,
	}); err != nil {
		t.Fatalf("DISARM_LEASE failed: %v", err)
	}
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatalf("StartContainer failed after disarm: %v", err)
	}
	final, err := client.InspectContainer(ctx, cid)
	if err != nil || !final.State.Running || !strings.EqualFold(final.HostConfig.RestartPolicy.Name, "unless-stopped") {
		t.Fatalf("unexpected final container state after disarm: running=%v policy=%q err=%v", final.State.Running, final.HostConfig.RestartPolicy.Name, err)
	}
}
