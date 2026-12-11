// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	volumes "github.com/dockwell/dockwell/internal/resource/volume"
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
	now := time.Now()
	managed := &volumes.Docker{Client: client, Kept: &volumes.Kept{}, Now: func() time.Time { return now }}
	if err := managed.Delete(ctx, volumes.Target{Name: volume}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateContainer(ctx, docker.ContainerName(project, "renamed-db"), req); !errors.Is(err, errPrimaryFenced) ||
		!strings.Contains(err.Error(), volume) || !strings.Contains(err.Error(), "Install the database under a different name") {
		t.Fatalf("a retained volume did not explain its fence and how to proceed: %v", err)
	}
	target := volumes.Target{Name: volume}
	// How long until it goes, which reads the same in every time zone, as a UTC date wouldn't.
	date := "remove the volume, in about "
	if _, err := managed.Restores(ctx, target); !errors.Is(err, errPrimaryFenced) || !strings.Contains(err.Error(), date) {
		t.Fatalf("restoring the kept volume at review did not explain its fence and date: %v", err)
	}
	if err := managed.Create(ctx, target, &spec.Volume{}, true); !errors.Is(err, errPrimaryFenced) || !strings.Contains(err.Error(), date) {
		t.Fatalf("a create that was already planned did not explain its fence and date: %v", err)
	}
	if _, kept, err := managed.Kept.Since(volume); err != nil || !kept {
		t.Fatalf("the refused restore stopped tracking the volume for pruning: %t, %v", kept, err)
	}
	now = now.Add(volumes.KeepFor)
	if err := managed.Prune(ctx, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: volume, Driver: "local"}); err != nil {
		t.Fatal(err)
	}
	newID, err := client.CreateContainer(ctx, docker.ContainerName(project, "renamed-db"), req)
	if err != nil {
		t.Fatalf("an intentionally replaced volume kept the retired volume fence: %v", err)
	}
	if err := client.StartContainer(ctx, newID); err != nil {
		t.Fatalf("the database on the replacement volume cannot start: %v", err)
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

func TestVolumeRemovedOnTheHostCanBeRecreated(t *testing.T) {
	for _, path := range []string{"container first", "volume first", "managed delete"} {
		t.Run(path, func(t *testing.T) {
			engine := dockertest.New(t)
			engine.AddLocalImage(strings.Replace(replicaFixtureImage, ":17.11@", "@", 1), dockertest.Image{})
			client, host := engine.Client(), engine.Client()
			t.Cleanup(client.Close)
			t.Cleanup(host.Close)
			ctx := t.Context()
			const name = "retired-data"
			volume := &docker.VolumeCreate{Name: name, Driver: "local"}
			if _, err := host.CreateVolume(ctx, volume); err != nil {
				t.Fatal(err)
			}
			runtime := &ReplicaRuntime{Client: client, FenceDir: t.TempDir()}
			runtime.InstallFence()
			marker := runtime.marker("volume", name, "")
			if err := runtime.mark(marker); err != nil {
				t.Fatal(err)
			}
			if err := host.RemoveVolume(ctx, name); err != nil {
				t.Fatal(err)
			}
			switch path {
			case "volume first":
				if _, err := client.CreateVolume(ctx, volume); err != nil {
					t.Fatal(err)
				}
			case "managed delete":
				managed := &volumes.Docker{Client: client, Kept: &volumes.Kept{}}
				if err := managed.Delete(ctx, volumes.Target{Name: name}); err != nil {
					t.Fatal(err)
				}
				if fenced, err := marked(marker); err != nil || fenced {
					t.Fatalf("the delete plan left the missing volume fenced: %t, %v", fenced, err)
				}
			}
			cid, err := client.CreateContainer(ctx, "replacement", &docker.CreateRequest{
				Config:     docker.Config{Image: replicaFixtureImage},
				HostConfig: docker.HostConfig{Mounts: []docker.Mount{{Type: "volume", Source: name, Target: "/var/lib/postgresql/data"}}},
			})
			if err != nil {
				t.Fatalf("new database could not mount a replacement volume: %v", err)
			}
			if err := client.StartContainer(ctx, cid); err != nil {
				t.Fatalf("new database could not start: %v", err)
			}
		})
	}
}

func TestPostgresReviewedWALCapRejectsSmallerBudgetAndSecondLowering(t *testing.T) {
	var current int64 = 200
	var freeMiB int64 = 1000
	var changes int
	runtime := &ReplicaRuntime{exec: func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		args, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		sql := string(args)
		var reply string
		switch {
		case cmd[3] == "wal-space":
			reply = strconv.FormatInt(freeMiB*1024, 10)
		case strings.Contains(sql, "current_setting('data_directory')"):
			reply = fmt.Sprintf("/pgdata|%d", current)
		case strings.HasPrefix(sql, "ALTER SYSTEM SET"):
			if _, err := fmt.Sscanf(sql, "ALTER SYSTEM SET max_slot_wal_keep_size = '%dMB'", &current); err != nil {
				return 0, err
			}
			changes++
		case strings.HasPrefix(sql, "SELECT setting"):
			reply = strconv.FormatInt(current, 10)
		default:
			return 0, fmt.Errorf("unexpected SQL %q", sql)
		}
		_, err = io.WriteString(streams.Stdout, reply)
		return 0, err
	}}
	reviewed := int64(200)
	first := &spec.PostgresReplica{FirstUser: "postgres", WalLimitMib: 128, ReviewedWalCapMib: &reviewed}
	second := &spec.PostgresReplica{FirstUser: "postgres", WalLimitMib: 128, ReviewedWalCapMib: &reviewed}
	apply := func(p *spec.PostgresReplica) error { return runtime.boundWAL(t.Context(), "primary", p) }
	if err := apply(first); err == nil || !strings.Contains(err.Error(), "available space") || changes != 0 {
		t.Fatalf("the disk filled after review: error %v, %d changes", err, changes)
	}
	freeMiB = 2000
	if err := apply(first); err != nil || changes != 1 || current != 128 {
		t.Fatalf("the first reviewed add: error %v, %d changes, cap %d", err, changes, current)
	}
	if err := apply(second); err == nil || !strings.Contains(err.Error(), "changed after review") || changes != 1 {
		t.Fatalf("a second add claimed the same lowering: error %v, %d changes", err, changes)
	}
	t.Run("writes consume part of the review reserve", func(t *testing.T) {
		current, freeMiB = -1, 5000
		limit, capAtReview, err := runtime.walBudget(t.Context(), "primary", "postgres", true)
		if err != nil || limit != 450 || capAtReview != -1 {
			t.Fatalf("review with 5,000 MiB free = %d MiB from %d, %v", limit, capAtReview, err)
		}
		freeMiB -= 10
		plan := &spec.PostgresReplica{FirstUser: "postgres", WalLimitMib: limit, ReviewedWalCapMib: &capAtReview}
		if err := apply(plan); err != nil || current != int64(limit) || changes != 2 {
			t.Fatalf("normal writes after review stopped the add or changed its cap: %v, cap %d, %d changes", err, current, changes)
		}
	})
}

func TestVolumePruneRetriesFenceCleanupAfterDockerAlreadyDeletedData(t *testing.T) {
	engine := dockertest.New(t)
	client, unguarded := engine.Client(), engine.Client()
	t.Cleanup(client.Close)
	t.Cleanup(unguarded.Close)
	ctx := t.Context()
	const name = "fixture-volume"
	runtime := &ReplicaRuntime{Client: client, FenceDir: t.TempDir()}
	runtime.InstallFence()
	if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: name, Driver: "local"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	managed := &volumes.Docker{Client: client, Kept: &volumes.Kept{}, Now: func() time.Time { return now }}
	if err := managed.Delete(ctx, volumes.Target{Name: name}); err != nil {
		t.Fatal(err)
	}
	// Simulate the agent stopping after Docker deletes the data and before
	// it clears the marker. Make the first attempt at cleanup fail too.
	if err := unguarded.RemoveVolume(ctx, name); err != nil {
		t.Fatal(err)
	}
	marker := runtime.marker("volume", name, "")
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(marker, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(volumes.KeepFor)
	logger := slog.New(slog.DiscardHandler)
	if err := managed.Prune(ctx, logger); err == nil {
		t.Fatal("the prune completed while the fence still existed")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := managed.Prune(ctx, logger); err != nil {
		t.Fatal(err)
	}
	if err := runtime.checkFenced("", []string{name}); err != nil {
		t.Fatalf("pruning did not clear the fence: %v", err)
	}
}

func TestPostgresReplicaStatusTimeoutIsUnknown(t *testing.T) {
	scope, p, runtime := runningPostgresStandby(t)
	runtime.exec = func(context.Context, string, []string, docker.ExecOptions, docker.Streams) (int, error) {
		return 0, context.DeadlineExceeded
	}
	status, err := runtime.status(t.Context(), scope, p)
	if !errors.Is(err, context.DeadlineExceeded) || status != nil {
		t.Fatalf("a slow PostgreSQL status call reported %v, %v", status, err)
	}
}

func TestPostgresPromotionDoesNotWaitForASlowCheckpoint(t *testing.T) {
	scope, p, runtime := runningPostgresStandby(t)
	promoted := false
	runtime.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		if len(cmd) < 4 || cmd[3] != "psql" {
			return 0, nil
		}
		query, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		sql := strings.TrimSpace(string(query))
		switch {
		case strings.Contains(strings.ToUpper(sql), "CHECKPOINT"):
			return 1, nil // A checkpoint exceeding psql's 10 s statement timeout.
		case sql == "SELECT pg_is_in_recovery()":
			_, err = io.WriteString(streams.Stdout, "t")
		case sql == "SELECT pg_promote(true, 8)":
			promoted = true
			_, err = io.WriteString(streams.Stdout, "t")
		case strings.Contains(sql, "SELECT pg_reload_conf()"):
			_, err = io.WriteString(streams.Stdout, "t")
		case sql == "SHOW hba_file":
			_, err = io.WriteString(streams.Stdout, "/var/lib/postgresql/data/pg_hba.conf")
		}
		return 0, err
	}
	if err := runtime.promote(t.Context(), scope, p); err != nil || !promoted {
		t.Fatalf("promotion did not finish: database promoted=%t, error=%v", promoted, err)
	}
	if err := runtime.promote(t.Context(), scope, p); err != nil {
		t.Fatalf("retry after losing the promotion reply: %v", err)
	}
}

func runningPostgresStandby(t *testing.T) (string, *spec.PostgresReplica, *ReplicaRuntime) {
	t.Helper()
	scope := dockertest.Scope(t)
	p := &spec.PostgresReplica{DatabaseId: "svc_fixture", Slot: "dw_rep_1234567890abcdef12345678", Image: replicaFixtureImage, FirstUser: "postgres"}
	engine := dockertest.New(t)
	engine.AddContainer(docker.Container{Name: "/" + p.GetSlot(), Config: docker.Config{
		Image: p.GetImage(), Labels: map[string]string{replicaLabel: scope + "/" + p.GetDatabaseId()},
	}, State: docker.State{Status: "running", Running: true, StartedAt: time.Now().Add(-time.Hour)}})
	client := engine.Client()
	t.Cleanup(client.Close)
	return scope, p, &ReplicaRuntime{Client: client, FenceDir: t.TempDir(), Address: func(context.Context, string, *docker.Container) (string, error) {
		return "192.0.2.62", nil
	}}
}
