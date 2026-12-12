// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	failoverMySQLImage   = "mysql:8.4.11@sha256:0f51e63e537a1f176423fa03ef559aabe6fa4372a53160a44bc7e75da7d15364"
	failoverMariaDBImage = "mariadb:12.3.3@sha256:d46e102fa8b9b72bfcdeb56f9dd538742092119dc8b11f31fe662605cd234cd9"
	failoverRedisImage   = "redis:6.2.0-alpine@sha256:5c0374e9d2af14c0fb5cf0406d6fe74220998f7ec0250de33344d8e2a3b46305"
	failoverValkeyImage  = "valkey/valkey:8.1.8-alpine@sha256:94365b275456ae14621001c03556c732b1d93a0cdeacc317d1bdd52eba680885"
)

func TestMySQLAutomaticFailoverOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, failoverMySQLImage, false)
}

func TestMariaDBAutomaticFailoverOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, failoverMariaDBImage, false)
}

func TestRedisAutomaticFailoverOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_REDIS, failoverRedisImage, false)
}

func TestValkeyAutomaticFailoverOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, failoverValkeyImage, false)
}

func TestSQLAutomaticFailoverHoldsBackOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, failoverMySQLImage, true)
}

func TestCacheAutomaticFailoverHoldsBackOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_REDIS, failoverRedisImage, true)
}

func testEngineAutomaticFailover(t *testing.T, engine spec.ReplicaEngine, image string, tooFarBehind bool) {
	t.Helper()
	primaryClient, standbyClient := dockertest.Real(t), dockertest.Real(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := primaryClient.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	env := id.New(id.Environment)
	project := docker.Project(env)
	bridge := docker.ScopedName(project, "engine-failover")
	network, err := primaryClient.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge", IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.244.0/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primaryClient.RemoveNetwork(context.Background(), network) })

	const password, address = "engine-test-password", "10.115.244.5"
	p := &spec.PostgresReplica{
		DatabaseId: "svc_database", Service: "db", Engine: engine, Image: image,
		FirstUser: "root", Major: uint32(database.Major(image)), Port: 3306,
		PrimaryServer: "srv_primary", Server: "srv_standby", SourceServerId: 17, Retention: database.ReplicaBinlogSeconds,
		BinlogSizeLimit: database.ReplicaBinlogBytes, PrimaryAddress: address,
		PrimaryVolume: docker.ScopedName(project, "primary-data"), Slot: "dw_rep_555555555555555555555555",
		Password: strings.Repeat("k", 32), SourcePassword: password,
	}
	cache := database.ReplicaCache(engine)
	mount, waitQuery, readQuery := "/var/lib/mysql", "SELECT 1", "SELECT n FROM failover_db.rows_written"
	createData := "CREATE DATABASE failover_db; CREATE TABLE failover_db.rows_written (n int); INSERT INTO failover_db.rows_written VALUES (10)"
	writeData := "INSERT INTO failover_db.rows_written VALUES (20); SELECT SUM(n) FROM failover_db.rows_written"
	wantBefore, wantAfter := "10", "30"
	envVars := []string{"MYSQL_ROOT_PASSWORD=" + password}
	var command []string
	if cache {
		p.FirstUser, p.Port, p.Retention = "default", 6379, database.ReplicaBacklogBytes
		bin := "redis-server"
		if engine == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY {
			bin = "valkey-server"
		}
		command = []string{bin, "--requirepass", password, "--appendonly", "yes"}
		envVars = []string{"REDISCLI_AUTH=" + password}
		mount, waitQuery, readQuery = "/data", "PING", "GET dockwell-test"
		createData, writeData, wantAfter = "SET dockwell-test 10", "INCRBY dockwell-test 20", "30"
	}
	primaryCommand := database.ReplicaPrimaryCommand(p, command, false)
	start := func(c *docker.Client, name, volume, addr string, args []string) string {
		t.Helper()
		cid, err := c.CreateContainer(ctx, name, &docker.CreateRequest{
			Config: docker.Config{Image: image, Cmd: args, Env: envVars, Labels: map[string]string{
				docker.LabelProject: project, docker.LabelService: "db", docker.LabelNumber: "1",
			}},
			HostConfig: docker.HostConfig{
				NetworkMode: bridge, RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
				Mounts: []docker.Mount{{Type: "volume", Source: volume, Target: mount}},
			},
			NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{
				bridge: {IPAMConfig: &docker.EndpointIPAM{IPv4Address: addr}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.RemoveContainer(context.Background(), cid, true) })
		if err := c.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		return cid
	}
	query := func(ctx context.Context, c *docker.Client, cid, input string) (string, error) {
		var out, stderr bytes.Buffer
		script := `tool=mysql; command -v mariadb >/dev/null 2>&1 && tool=mariadb
export MYSQL_PWD="${MYSQL_ROOT_PASSWORD:-${MARIADB_ROOT_PASSWORD:-}}"
if [ -z "$MYSQL_PWD" ]; then MYSQL_PWD=$(cat /var/lib/mysql/.dockwell-replica/root); fi
exec "$tool" -h127.0.0.1 -uroot -N -B --connect-timeout=2 -e "$1"`
		if cache {
			script = `tool=redis-cli; command -v valkey-cli >/dev/null 2>&1 && tool=valkey-cli
export REDISCLI_AUTH=$2
printf '%s\n' "$1" | "$tool" -e --raw`
		}
		code, err := c.Exec(ctx, cid, []string{"sh", "-ceu", script, "query", input, password}, docker.Streams{Stdout: &out, Stderr: &stderr})
		if err != nil || code != 0 {
			return "", fmt.Errorf("database query exited %d with %s: %w", code, stderr.String(), err)
		}
		return strings.TrimSpace(out.String()), nil
	}
	wait := func(label string, limit time.Duration, check func() bool) {
		t.Helper()
		for until := time.Now().Add(limit); time.Now().Before(until); time.Sleep(250 * time.Millisecond) {
			if check() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", label)
	}
	for _, volume := range []string{p.GetPrimaryVolume(), docker.ScopedName(project, p.GetSlot())} {
		_, err := primaryClient.CreateVolume(ctx, &docker.VolumeCreate{Name: volume})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = primaryClient.RemoveVolume(context.Background(), volume) })
	}
	p.PrimaryContainer = start(primaryClient, docker.ContainerName(project, "db"), p.GetPrimaryVolume(), address, primaryCommand)
	wait("primary to open its TCP listener", time.Minute, func() bool {
		_, err := query(ctx, primaryClient, p.GetPrimaryContainer(), waitQuery)
		return err == nil
	})
	if _, err := query(ctx, primaryClient, p.GetPrimaryContainer(), createData); err != nil {
		t.Fatal(err)
	}
	revokeUser := engine == spec.ReplicaEngine_REPLICA_ENGINE_REDIS && !tooFarBehind
	const user, userPassword = "revoked_app", "fixture-replica-password"
	auth := func(c *docker.Client, cid string) string {
		t.Helper()
		var out bytes.Buffer
		code, err := c.Exec(ctx, cid, []string{"sh", "-ceu", `unset REDISCLI_AUTH; printf 'AUTH %s %s\n' "$1" "$2" | redis-cli --raw`, "auth", user, userPassword}, docker.Streams{Stdout: &out})
		if err != nil || code != 0 {
			t.Fatalf("check cache authentication: exit %d, %v", code, err)
		}
		return strings.TrimSpace(out.String())
	}
	if revokeUser {
		if _, err := query(ctx, primaryClient, p.GetPrimaryContainer(), "ACL SETUSER "+user+" on >"+userPassword+" ~* +@all"); err != nil {
			t.Fatal(err)
		}
	}
	containerAddress := func(_ context.Context, _ string, c *docker.Container) (string, error) {
		if ep := c.NetworkSettings.Networks[bridge]; ep != nil && ep.IPAddress != "" {
			return ep.IPAddress, nil
		}
		return "", errors.New("no address on failover bridge")
	}
	makeRuntime := func(c *docker.Client) (*database.ReplicaRuntime, *database.FailoverLeaseManager) {
		t.Helper()
		rt := &database.ReplicaRuntime{
			Client: c, Address: containerAddress, FenceDir: t.TempDir(),
			Bridge: func(context.Context, string) (string, error) { return bridge, nil },
			Users:  &database.UserDriver{Client: c, Dir: t.TempDir()},
		}
		mgr, err := database.NewFailoverLeaseManager(t.TempDir(), rt)
		if err != nil {
			t.Fatal(err)
		}
		mgr.RenewInterval, mgr.WitnessStatusEvery, mgr.SuperviseInterval = time.Second, time.Second, time.Second
		rt.Leases = mgr
		rt.InstallFence()
		return rt, mgr
	}
	primary, pm := makeRuntime(primaryClient)
	standby, rm := makeRuntime(standbyClient)
	call := func(rt *database.ReplicaRuntime, op agentv1.PostgresReplicaCall_Operation) (*agentv1.PostgresReplicaResult, error) {
		return rt.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: op, ReplicaAddress: p.GetReplicaAddress(), ReportFailoverPosition: true})
	}
	src, err := call(primary, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY)
	if err != nil {
		t.Fatal(err)
	}
	p.PrimaryVolumeCreated = src.GetPrimaryVolumeCreated()
	prep, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_PREPARE)
	if err != nil {
		t.Fatal(err)
	}
	p.ReplicaAddress = prep.GetAddress()
	t.Cleanup(func() {
		_ = standbyClient.UnpauseContainer(context.Background(), prep.GetContainer())
		_ = standbyClient.RemoveContainer(context.Background(), prep.GetContainer(), true)
	})
	if _, err := call(primary, agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE); err != nil {
		t.Fatal(err)
	}
	if _, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_SEED); err != nil {
		t.Fatal(err)
	}
	if !cache {
		if _, err := call(primary, agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED); err != nil {
			t.Fatal(err)
		}
	}
	wait("replica to receive seeded data", time.Minute, func() bool {
		st, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_STATUS)
		return err == nil && st.GetState() == "streaming"
	})

	f := newReplicaFixture(t, store.SQLite)
	f.FailoverWith(func() string { return "srv_other" }, func() {})
	f.failover.startedAt = f.failover.nowMono().Add(-2 * time.Minute)
	f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{
			{ServerId: "srv_primary", Address: "10.111.255.2/32", Peers: []*v1.ServerMeshPeer{{ServerId: "srv_standby", Running: true}}},
			{ServerId: "srv_standby", Address: "10.111.255.3/32", Peers: []*v1.ServerMeshPeer{{ServerId: "srv_primary", Running: true}}},
		}}, nil
	}
	svc := fixturePrimary()
	svc.GetApp().Image = image
	svc.GetApp().Command = primaryCommand
	svc.GetApp().PostgresPrimaryAddress = address
	svc.GetApp().Mounts[0] = &spec.Mount{Target: mount, Source: &spec.Mount_Volume{Volume: p.GetPrimaryVolume()}}
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, WaitSeconds: 45, MaxLagSeconds: 5, MaxLagBytes: 1 << 20}
	p.AutomaticFailover, p.FailoverGeneration, p.FailoverLeaseKey = true, 1, bytes.Repeat([]byte{1}, 32)
	f.save(t, "project", "", "shop", "prj_shop", &spec.Project{DisplayName: "Shop"}, "")
	f.save(t, "environment", "prj_shop", "production", env, &spec.Environment{DisplayName: "Production"}, "")
	f.save(t, "volume", env, p.GetPrimaryVolume(), "vol_primary", &spec.Volume{}, "srv_primary")
	f.save(t, "service", env, "db", p.GetDatabaseId(), svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), env, "dbr_1", "dbr_1", p, "srv_standby")
	if revokeUser {
		saveReplicaCacheUser(t, f, env, p, user, userPassword)
	}
	drainRelay := engine == spec.ReplicaEngine_REPLICA_ENGINE_MYSQL && !tooFarBehind
	f.ask = func(server string, ask *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if server == "srv_primary" {
			return primary.Call(ctx, ask)
		}
		if drainRelay && ask.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PROMOTE {
			// Leave the relay logs unapplied as promotion starts. It has to wait
			// for the SQL thread before dropping the channel and its relay logs.
			started := make(chan error, 1)
			go func() {
				time.Sleep(2 * time.Second)
				_, err := query(ctx, standbyClient, prep.GetContainer(), "START REPLICA SQL_THREAD")
				started <- err
			}()
			result, err := standby.Call(ctx, ask)
			return result, errors.Join(err, <-started)
		}
		return standby.Call(ctx, ask)
	}
	if _, err := f.applyFailoverLease(ctx, env, nil, p); err != nil {
		t.Fatal(err)
	}
	if revokeUser {
		if got := auth(standbyClient, prep.GetContainer()); got != "OK" {
			t.Fatalf("seeded user could not sign in on the armed standby: %s", got)
		}
		if _, err := query(ctx, primaryClient, p.GetPrimaryContainer(), "ACL DELUSER "+user); err != nil {
			t.Fatal(err)
		}
		revokeReplicaCacheUser(t, f, env, user)
		if err := f.cacheReplicaUsersChanged(ctx, env, p.GetService()); err != nil {
			t.Fatal(err)
		}
		if got := auth(standbyClient, prep.GetContainer()); !strings.HasPrefix(got, "WRONGPASS") {
			t.Fatalf("standby accepted revoked credentials: %s", got)
		}
		// Restore a stale ACL locally to verify promotion rechecks the store
		// even when the refreshed copy was later replaced by an old backup.
		if _, err := query(ctx, standbyClient, prep.GetContainer(), "ACL SETUSER "+user+" on >"+userPassword+" ~* +@all"); err != nil {
			t.Fatal(err)
		}
	}
	for id, mgr := range map[string]*database.FailoverLeaseManager{"srv_primary": pm, "srv_standby": rm} {
		detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
			if renew := req.GetDatabaseLeaseRenew(); renew != nil {
				mgr.HandleControlReply(ctx, f.HandleLeaseRenew(ctx, id, renew))
			}
			if witness := req.GetDatabaseWitnessReport(); witness != nil {
				f.HandleWitnessReport(ctx, id, witness)
			}
			return nil
		})
		t.Cleanup(detach)
	}
	primaryCtx, stopPrimaryAgent := context.WithCancel(ctx)
	defer stopPrimaryAgent()
	var wg sync.WaitGroup
	wg.Go(func() { pm.Run(primaryCtx) })
	wg.Go(func() { rm.Run(ctx) })
	t.Cleanup(func() {
		stopPrimaryAgent()
		cancel()
		wg.Wait()
	})

	wait("primary telemetry and a streaming witness", 20*time.Second, func() bool {
		f.failover.mu.Lock()
		defer f.failover.mu.Unlock()
		state := f.failover.dbs[p.GetDatabaseId()]
		return state != nil && state.hasStreamingSample && !state.engineLag.at.IsZero() &&
			(!cache || state.engineLag.cache.CachePendingBytes != nil)
	})
	if tooFarBehind && cache {
		// Pause the replica while the primary queues a write larger than the
		// reviewed byte limit. The replication connection stays open.
		if err := standbyClient.PauseContainer(ctx, prep.GetContainer()); err != nil {
			t.Fatal(err)
		}
		if _, err := query(ctx, primaryClient, p.GetPrimaryContainer(), "EVAL \"return redis.call('SET','lag-fixture',string.rep('x',2097152))\" 0"); err != nil {
			t.Fatal(err)
		}
		wait("pending bytes beyond the cache bound", 8*time.Second, func() bool {
			f.failover.mu.Lock()
			defer f.failover.mu.Unlock()
			return f.failover.dbs[p.GetDatabaseId()].engineLag.cache.GetCachePendingBytes() > 1<<20
		})
	}
	if tooFarBehind && !cache {
		// Stop the receiver, then keep committing beyond the last fully
		// covered sample for longer than the reviewed lag limit.
		exit, err := standbyClient.Exec(ctx, prep.GetContainer(), []string{
			"sh", "-ceu",
			`MYSQL_PWD=$(cat /var/lib/mysql/.dockwell-replica/root) mysql -uroot -e 'STOP REPLICA IO_THREAD'`,
		}, docker.Streams{})
		if err != nil || exit != 0 {
			t.Fatalf("stop the MySQL receiver: exit %d, %v", exit, err)
		}
		if _, err := query(ctx, primaryClient, p.GetPrimaryContainer(), writeData); err != nil {
			t.Fatal(err)
		}
		time.Sleep(7 * time.Second)
		wait("primary GTIDs beyond the last covered position", 5*time.Second, func() bool {
			f.failover.mu.Lock()
			defer f.failover.mu.Unlock()
			points := f.failover.dbs[p.GetDatabaseId()].engineLag.gtids
			return len(points) > 1 && points[len(points)-1].at.Sub(points[0].at) > 5*time.Second
		})
	}
	if drainRelay {
		if _, err := query(ctx, standbyClient, prep.GetContainer(), "STOP REPLICA SQL_THREAD"); err != nil {
			t.Fatal(err)
		}
		if _, err := query(ctx, primaryClient, p.GetPrimaryContainer(), writeData); err != nil {
			t.Fatal(err)
		}
		head, err := query(ctx, primaryClient, p.GetPrimaryContainer(), "SELECT @@global.gtid_executed")
		if err != nil {
			t.Fatal(err)
		}
		committed, valid := parseFailoverGTIDs(head, false)
		if !valid {
			t.Fatal("primary did not report its committed GTIDs")
		}
		wait("the standby to receive the write without applying it", 10*time.Second, func() bool {
			st, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_STATUS)
			received, valid := parseFailoverGTIDs(st.GetReceivedGtids(), false)
			return err == nil && st.ReceivedGtids != nil && valid && received.covers(committed, false)
		})
		if got, err := query(ctx, standbyClient, prep.GetContainer(), readQuery); err != nil || got != "10" {
			t.Fatalf("SQL applier did not leave a backlog: %q, %v", got, err)
		}
		readQuery, wantBefore, wantAfter = "SELECT SUM(n) FROM failover_db.rows_written", "30", "50"
	}

	stopPrimaryAgent()
	f.up["srv_primary"] = false
	if err := primaryClient.SignalContainer(ctx, p.GetPrimaryContainer(), "SIGKILL"); err != nil {
		t.Fatal(err)
	}
	if tooFarBehind && cache {
		if err := standbyClient.UnpauseContainer(ctx, prep.GetContainer()); err != nil {
			t.Fatal(err)
		}
		wait("the cache can witness again after lag injection", 10*time.Second, func() bool {
			st, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_STATUS)
			return err == nil && st.GetInRecovery()
		})
	}
	var promoteErr error
	var promoted *spec.PostgresReplica
	f.plans.onStart = func(ctx context.Context, _ string, _ revision.By) error {
		for i := range f.plans.Edits {
			if next, ok := f.plans.Edits[i].Spec.(*spec.PostgresReplica); ok && next.GetPromoted() {
				promoted = next
				_, promoteErr = f.promoteReplicaFrom(ctx, env, p, next)
				return promoteErr
			}
		}
		return errors.New("promotion plan has no promoted replica")
	}
	if tooFarBehind {
		wait("the coordinator to refuse promotion above the reviewed lag bound", 45*time.Second, func() bool {
			f.stepFailoverCoordinator(ctx)
			f.failover.mu.Lock()
			defer f.failover.mu.Unlock()
			state := f.failover.dbs[p.GetDatabaseId()]
			return state.heldBackOutage && state.pauseReasonCode == "failover_lag_exceeded"
		})
		st, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_STATUS)
		if err != nil || !st.GetInRecovery() || len(f.plans.started) != 0 {
			t.Fatalf("over-lagged replica was no longer read-only: %v, %v", st, err)
		}
		return
	}
	wait("the coordinator to promote automatically", 75*time.Second, func() bool {
		f.stepFailoverCoordinator(ctx)
		return len(f.plans.started) != 0
	})
	if promoted == nil || promoteErr != nil {
		t.Fatalf("automatic promotion did not complete: %v", promoteErr)
	}
	f.up["srv_primary"] = true
	f.retryReplicaJobs(ctx)
	if fence := f.fenceOutcome(ctx, promoted); fence.State != "fenced" {
		t.Fatalf("the old primary did not receive a durable fence: %s", fence.State)
	}
	if _, err := primaryClient.InspectVolume(ctx, p.GetPrimaryVolume()); err != nil {
		t.Fatalf("the fence lost the old volume: %v", err)
	}
	if err := primaryClient.StartContainer(ctx, p.GetPrimaryContainer()); err == nil {
		t.Fatal("the old primary can still start after fencing")
	}
	cid := start(standbyClient, docker.ScopedName(project, "promoted"), docker.ScopedName(project, p.GetSlot()), p.GetReplicaAddress(),
		database.ReplicaPrimaryCommand(promoted, command, true))
	wait("promoted primary to serve the replicated data", time.Minute, func() bool {
		got, err := query(ctx, standbyClient, cid, readQuery)
		return err == nil && got == wantBefore
	})
	if got, err := query(ctx, standbyClient, cid, writeData); err != nil || got != wantAfter {
		t.Fatalf("write on new primary returned %q and %v, want %q", got, err, wantAfter)
	}
	if revokeUser {
		if got := auth(standbyClient, cid); !strings.HasPrefix(got, "WRONGPASS") {
			t.Fatalf("promoted cache accepted revoked credentials: %s", got)
		}
	}
}

func saveReplicaCacheUser(t *testing.T, f *replicaFixture, env string, p *spec.PostgresReplica, user, password string) {
	t.Helper()
	secret := user + "_password"
	f.save(t, string(variable.SecretKind), env, secret, "sec_"+user, &spec.Secret{Value: password}, "")
	f.save(t, string(database.UserKind), env, user, "dbu_"+user, &spec.DatabaseUser{
		Service: p.GetService(), Password: secret, Revisions: map[string]int64{database.CacheUserPasswordBinding: 1},
	}, p.GetPrimaryServer())
}

func revokeReplicaCacheUser(t *testing.T, f *replicaFixture, env, user string) {
	t.Helper()
	ctx := t.Context()
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		change := id.New(id.Change)
		if err := tx.CreateChange(ctx, store.Change{ID: change, Summary: "Revoke cache user", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: f.now()}); err != nil {
			return err
		}
		_, err := tx.AddRevision(ctx, store.NewRevision{Kind: string(database.UserKind), Scope: env, Name: user, ID: "dbu_" + user, Change: change, At: f.now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
