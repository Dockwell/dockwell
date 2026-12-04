// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
)

func TestPostgresReplicaStreamsAndFencesOnRealDocker(t *testing.T) {
	const image = replicaFixtureImage
	client := dockertest.Real(t)
	ctx := t.Context()
	// A real environment ID: the replica runtime parses it, and dockertest.Scope's
	// random hex can start past the 7 a ULID allows.
	env := id.New(id.Environment)
	project := docker.Project(env)
	bridge := docker.ScopedName(project, "replica")
	dockertest.Cleanup(t, client, project)
	if err := client.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	network, err := client.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge",
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.244.0/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveNetwork(context.Background(), network) })
	address := func(_ context.Context, _ string, c *docker.Container) (string, error) {
		if ip := c.NetworkSettings.Networks[bridge]; ip != nil && ip.IPAddress != "" {
			return ip.IPAddress, nil
		}
		return "", errors.New("no address on the fixture bridge")
	}

	runtime := &ReplicaRuntime{Client: client, FenceDir: t.TempDir(), Address: address, Bridge: func(context.Context, string) (string, error) { return bridge, nil }}
	runtime.InstallFence()
	newContainer := func(service, volume string, envVars []string) string {
		t.Helper()
		cid, err := client.CreateContainer(ctx, docker.ContainerName(project, service), &docker.CreateRequest{
			Config: docker.Config{Image: image, Env: envVars, Labels: map[string]string{
				docker.LabelProject: project, docker.LabelService: service, docker.LabelNumber: "1",
			}},
			HostConfig: docker.HostConfig{
				NetworkMode: bridge, RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
				Mounts: []docker.Mount{{Type: "volume", Source: volume, Target: "/var/lib/postgresql/data"}},
			},
			NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.RemoveContainer(context.Background(), cid, true) })
		if err := client.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		return cid
	}
	oldVolume := docker.ScopedName(project, "original-data")
	t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), oldVolume) })
	primary := newContainer("db", oldVolume, []string{"POSTGRES_PASSWORD=fixture-postgres-password"})
	waitFor := func(what string, f func() bool) {
		t.Helper()
		deadline := time.Now().Add(50 * time.Second)
		for time.Now().Before(deadline) {
			if f() {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	// Over TCP: the image's first start runs a temporary server on the socket
	// alone while it initialises, then restarts, so a socket answer can come from
	// the server about to go away.
	waitFor("PostgreSQL to start", func() bool {
		_, err := runtime.replicaExec(ctx, primary, "postgres", []string{
			"sh", "-ceu",
			`PGPASSWORD="${POSTGRES_PASSWORD:-}" PGCONNECT_TIMEOUT=2 exec psql -h 127.0.0.1 -XqAt -U postgres -d postgres -c 'SELECT 1'`,
		}, "")
		return err == nil
	})
	say := func(cid, sql string) string {
		t.Helper()
		s, err := runtime.psql(ctx, cid, "postgres", sql)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	say(primary, "CREATE TABLE replica_test (n int); INSERT INTO replica_test VALUES (1)")
	p := &spec.PostgresReplica{
		Service: "db", DatabaseId: "svc_fixture", PrimaryServer: "srv_primary", Server: "srv_standby",
		Image: image, FirstUser: "postgres", Password: strings.Repeat("p", 32),
	}
	call := func(op agentv1.PostgresReplicaCall_Operation, address string) *agentv1.PostgresReplicaResult {
		t.Helper()
		out, err := runtime.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: op, ReplicaAddress: address})
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return out
	}
	src := call(agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, "")
	p.PrimaryContainer, p.PrimaryAddress, p.Port, p.Major = src.GetContainer(), src.GetAddress(), src.GetPort(), src.GetMajor()
	p.PrimaryVolume, p.WalLimitMib = src.GetPrimaryVolume(), src.GetWalLimitMib()
	makeStandby := func(serial int) string {
		t.Helper()
		p.Slot = fmt.Sprintf("dw_rep_%024x", serial)
		reviewed := call(agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, "")
		p.ReviewedWalCapMib, p.WalLimitMib = reviewed.CurrentRetention, reviewed.GetWalLimitMib()
		vol, slot := replicaVolume(env, p), p.GetSlot()
		t.Cleanup(func() {
			_ = client.RemoveContainer(context.Background(), slot, true)
			_ = client.RemoveVolume(context.Background(), vol)
		})
		standby := call(agentv1.PostgresReplicaCall_OPERATION_PREPARE, "")
		call(agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, standby.GetAddress())
		call(agentv1.PostgresReplicaCall_OPERATION_SEED, "")
		waitFor("streaming WAL", func() bool {
			return call(agentv1.PostgresReplicaCall_OPERATION_STATUS, "").GetState() == "streaming"
		})
		return standby.GetContainer()
	}
	cid := makeStandby(1)
	if limit := say(primary, "SELECT setting FROM pg_settings WHERE name = 'max_slot_wal_keep_size'"); limit != strconv.FormatUint(uint64(p.GetWalLimitMib()), 10) {
		t.Fatalf("primary WAL retention = %s, want %d MiB", limit, p.GetWalLimitMib())
	}
	// A second add can lower the cluster cap after this standby's plan was
	// stored. The first standby's status must read the changed setting too.
	say(primary, "ALTER SYSTEM SET max_slot_wal_keep_size = '32MB';\nSELECT pg_reload_conf();")
	waitFor("the updated cluster-wide WAL cap", func() bool {
		status := call(agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, "")
		return status.CurrentRetention != nil && status.GetCurrentRetention() == 32
	})
	say(primary, fmt.Sprintf("ALTER SYSTEM SET max_slot_wal_keep_size = '%dMB';\nSELECT pg_reload_conf();", p.GetWalLimitMib()))
	otherVolume := docker.ScopedName(project, "unapproved")
	t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), otherVolume) })
	other := newContainer("unapproved", otherVolume, []string{"POSTGRES_PASSWORD=fixture-postgres-password"})
	rejected, err := runtime.replicaExec(ctx, other, "postgres", []string{"sh", "-ceu", `IFS= read -r PGPASSWORD
export PGPASSWORD PGCONNECT_TIMEOUT=5
if result=$(psql "host=$1 port=$2 user=$3 dbname=replication replication=true sslmode=disable" -w -c IDENTIFY_SYSTEM 2>&1); then exit 1; fi
printf '%s' "$result" | grep -F "pg_hba.conf rejects replication connection"`, "replication-hba", p.GetPrimaryAddress(), strconv.FormatUint(uint64(p.GetPort()), 10), p.GetSlot()}, p.GetPassword()+"\n")
	if err != nil || rejected == "" {
		t.Fatalf("replication login was not explicitly rejected from another private address: %v", err)
	}
	say(primary, "INSERT INTO replica_test VALUES (2)")
	waitFor("streamed rows", func() bool {
		set, err := runtime.psql(ctx, cid, "postgres", "SELECT sum(n) FROM replica_test")
		return err == nil && set == "3"
	})
	if _, err := runtime.psql(ctx, cid, "postgres", "INSERT INTO replica_test VALUES (3)"); err == nil {
		t.Fatal("the standby accepted a write")
	}
	waitFor("primary lag metrics", func() bool {
		read := call(agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, "")
		return read.LagBytes != nil && read.LagSeconds != nil && read.GetLagBytes() == 0
	})
	call(agentv1.PostgresReplicaCall_OPERATION_STOP, "")
	call(agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, "")
	call(agentv1.PostgresReplicaCall_OPERATION_REMOVE, "")
	if got := say(primary, fmt.Sprintf("SELECT count(*) FROM pg_replication_slots WHERE slot_name = '%[1]s'", p.GetSlot())); got != "0" {
		t.Fatalf("slot still exists: %s", got)
	}
	if got := say(primary, fmt.Sprintf("SELECT count(*) FROM pg_roles WHERE rolname = '%[1]s'", p.GetSlot())); got != "0" {
		t.Fatalf("replication role still exists: %s", got)
	}
	if got := say(primary, fmt.Sprintf("SELECT count(*) FROM pg_hba_file_rules WHERE '%[1]s' = ANY(user_name)", p.GetSlot())); got != "0" {
		t.Fatalf("HBA entry still exists: %s", got)
	}
	makeStandby(2)
	waitFor("the promotion standby to catch up", func() bool {
		read := call(agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, "")
		return read.LagBytes != nil && read.GetLagBytes() == 0
	})
	say(primary, "INSERT INTO replica_test VALUES (10)")
	call(agentv1.PostgresReplicaCall_OPERATION_FENCE, "")
	call(agentv1.PostgresReplicaCall_OPERATION_FENCE, "")
	call(agentv1.PostgresReplicaCall_OPERATION_PROMOTE, "")
	// A fresh runtime must consult the same durable fence before starting the old
	// instance, even when the control plane is away.
	restarted := &ReplicaRuntime{Client: client, FenceDir: runtime.FenceDir}
	restarted.InstallFence()
	if err := client.StartContainer(ctx, primary); !errors.Is(err, errPrimaryFenced) {
		t.Fatalf("starting the fenced primary = %v", err)
	}
	if old, err := client.InspectContainer(ctx, primary); err != nil || old.State.Running || old.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("old primary still has a way to run: %v, error %v", old, err)
	}
	if _, err := client.InspectVolume(ctx, oldVolume); err != nil {
		t.Fatalf("old primary volume was lost: %v", err)
	}
	if err := client.RemoveContainer(ctx, primary, false); err != nil {
		t.Fatal(err)
	}
	newPrimary := newContainer("db", replicaVolume(env, p), []string{"PGDATA=/var/lib/postgresql/data/dockwell-data"})
	waitFor("promoted PostgreSQL to accept writes", func() bool {
		_, err := runtime.psql(ctx, newPrimary, "postgres", "UPDATE replica_test SET n = 5 WHERE n = 2")
		return err == nil
	})
	if set := say(newPrimary, "SELECT sum(n) FROM replica_test"); set != "16" {
		t.Fatalf("promoted PostgreSQL sees %s, want 16", set)
	}
	p.PrimaryContainer = ""
	src = call(agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, "")
	p.PrimaryContainer, p.PrimaryAddress = src.GetContainer(), src.GetAddress()
	p.PrimaryVolume, p.WalLimitMib = src.GetPrimaryVolume(), src.GetWalLimitMib()
	makeStandby(3)
	say(newPrimary, "INSERT INTO replica_test VALUES (11)")
	call(agentv1.PostgresReplicaCall_OPERATION_FENCE, "")
	call(agentv1.PostgresReplicaCall_OPERATION_PROMOTE, "")
	if err := client.RemoveContainer(ctx, newPrimary, false); err != nil {
		t.Fatal(err)
	}
	failback := newContainer("db", replicaVolume(env, p), []string{"PGDATA=/var/lib/postgresql/data/dockwell-data"})
	waitFor("failed-back PostgreSQL to accept writes", func() bool {
		_, err := runtime.psql(ctx, failback, "postgres", "INSERT INTO replica_test VALUES (13)")
		return err == nil
	})
	if set := say(failback, "SELECT sum(n) FROM replica_test"); set != "40" {
		t.Fatalf("failed-back PostgreSQL sees %s, want 40", set)
	}
	if _, err := client.InspectVolume(ctx, oldVolume); err != nil {
		t.Fatalf("failed-back promotion lost the first primary's data: %v", err)
	}
}
