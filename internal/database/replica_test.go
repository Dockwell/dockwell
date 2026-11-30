// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"strings"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

const replicaFixtureImage = "postgres:17.11@sha256:748a18a54d3842d43bc156f0840d78029b8d349e0feca98c12b9c4ce3404a6b3"

func TestMySQLReplicaNeedsAutoPurgeSupport(t *testing.T) {
	for _, version := range []string{"8.0.28", "8.0.28-log"} {
		if err := checkMySQLReplicaVersion(version); err == nil || !strings.Contains(err.Error(), "Upgrade to MySQL 8.0.29 or later") {
			t.Fatalf("MySQL %s was not refused with the minimum version: %v", version, err)
		}
	}
	for _, version := range []string{"8.0.29", "8.4.11-log"} {
		if err := checkMySQLReplicaVersion(version); err != nil {
			t.Fatalf("MySQL %s supports automatic binary log purge: %v", version, err)
		}
	}
}

func TestPostgresReplicaPrepareCreatesAndReusesItsPlacement(t *testing.T) {
	const image = replicaFixtureImage
	const bridge = "replica-fixture"
	ctx := t.Context()
	scope := dockertest.Scope(t)
	engine := dockertest.New(t)
	engine.AddLocalImage(strings.Replace(image, ":17.11@", "@", 1), dockertest.Image{})
	engine.AddNetwork(docker.Network{Name: bridge, Driver: "bridge", IPAM: docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.112.1.0/26"}}}})
	client := engine.Client()
	t.Cleanup(client.Close)
	runtime := &ReplicaRuntime{
		Client: client,
		Bridge: func(context.Context, string) (string, error) { return bridge, nil },
		Address: func(context.Context, string, *docker.Container) (string, error) {
			return "10.112.1.62", nil
		},
	}
	p := &spec.PostgresReplica{
		Service: "db", DatabaseId: "svc_fixture", PrimaryServer: "srv_primary", Server: "srv_standby",
		Image: image, FirstUser: "postgres", Password: strings.Repeat("p", 32),
		Major: 17, Port: 5432, PrimaryContainer: "original", PrimaryAddress: "10.112.0.2",
		Slot: "dw_rep_1234567890abcdef12345678",
	}
	first, err := runtime.prepare(ctx, scope, p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := runtime.prepare(ctx, scope, p)
	if err != nil {
		t.Fatal(err)
	}
	if first.GetContainer() == "" || first.GetContainer() != second.GetContainer() {
		t.Fatalf("preparing twice produced different containers: %v, %v", first, second)
	}
	c, err := client.InspectContainer(ctx, first.GetContainer())
	if err != nil || !c.State.Running || c.HostConfig.RestartPolicy.Name != "unless-stopped" {
		t.Fatalf("the standby does not run: %v, %v", c, err)
	}
	if v, err := client.InspectVolume(ctx, replicaVolume(scope, p)); err != nil || v.Labels[replicaLabel] == "" {
		t.Fatalf("the standby has no labelled data volume: %v, %v", v, err)
	}
}

func TestPostgresReplicaFencesReturningPrimaryByVolume(t *testing.T) {
	ctx := t.Context()
	scope := dockertest.Scope(t)
	project := docker.Project(scope)
	engine := dockertest.New(t)
	engine.AddLocalImage(strings.Replace(replicaFixtureImage, ":17.11@", "@", 1), dockertest.Image{})
	client := engine.Client()
	t.Cleanup(client.Close)
	volume := docker.ScopedName(project, "old-pgdata")
	if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: volume, Driver: "local"}); err != nil {
		t.Fatal(err)
	}
	req := &docker.CreateRequest{
		Config: docker.Config{Image: replicaFixtureImage, Labels: map[string]string{
			docker.LabelProject: project, docker.LabelService: "db", docker.LabelNumber: "1",
		}},
		HostConfig: docker.HostConfig{
			Mounts:        []docker.Mount{{Type: "volume", Source: volume, Target: "/var/lib/postgresql/data"}},
			RestartPolicy: docker.RestartPolicy{Name: "always"},
		},
	}
	cid, err := client.CreateContainer(ctx, docker.ContainerName(project, "db"), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatal(err)
	}
	runtime := &ReplicaRuntime{Client: client, FenceDir: t.TempDir()}
	retired := &spec.PostgresReplica{
		Service: "db", DatabaseId: "svc_fixture", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryContainer: "older-container", PrimaryVolume: volume, PrimaryAway: true,
	}
	for range 2 {
		if err := runtime.fence(ctx, scope, retired); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.InspectContainer(ctx, cid); !docker.IsNotFound(err) {
		t.Fatalf("the retired container remains: %v", err)
	}
	if _, err := client.InspectVolume(ctx, volume); err != nil {
		t.Fatalf("the retired volume was lost: %v", err)
	}
	restarted := &ReplicaRuntime{Client: client, FenceDir: runtime.FenceDir}
	restarted.InstallFence()
	req.Labels[docker.LabelService] = "renamed-db"
	if _, err := client.CreateContainer(ctx, docker.ContainerName(project, "renamed-db"), req); !errors.Is(err, errPrimaryFenced) {
		t.Fatalf("a new service can mount the fenced volume: %v", err)
	}
	if err := client.RemoveVolume(ctx, volume); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: volume, Driver: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateContainer(ctx, docker.ContainerName(project, "renamed-db"), req); err != nil {
		t.Fatalf("an intentionally replaced volume kept the retired volume fence: %v", err)
	}

	req.Labels[docker.LabelService] = "db"
	req.HostConfig.Mounts[0].Source = docker.ScopedName(project, "new-pgdata")
	if err := restarted.clearPriorFences(&spec.PostgresReplica{DatabaseId: retired.GetDatabaseId(), PrimaryVolume: req.HostConfig.Mounts[0].Source}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateContainer(ctx, docker.ContainerName(project, "db"), req); err != nil {
		t.Fatalf("a freshly seeded volume cannot assume the database's name: %v", err)
	}
}
