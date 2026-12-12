// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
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
	failoverRedis7Image  = "redis:7.4-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe"
	failoverValkey8Image = "valkey/valkey:8.1.8-alpine@sha256:94365b275456ae14621001c03556c732b1d93a0cdeacc317d1bdd52eba680885"
	failoverValkeyImage  = "valkey/valkey:9.2.1@sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70"
)

func TestMySQLAutomaticFailoverOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, failoverMySQLImage, false)
}

func TestMariaDBAutomaticFailoverOnRealDocker(t *testing.T) {
	testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, failoverMariaDBImage, false)
}

func TestRedisAutomaticFailoverOnRealDocker(t *testing.T) {
	for _, tc := range []struct{ name, image string }{{"redis6", failoverRedisImage}, {"redis7", failoverRedis7Image}, {"redis8", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_REDIS, tc.image, false)
		})
	}
}

func TestValkeyAutomaticFailoverOnRealDocker(t *testing.T) {
	for _, tc := range []struct{ name, image string }{{"valkey8", failoverValkey8Image}, {"valkey9", failoverValkeyImage}} {
		t.Run(tc.name, func(t *testing.T) {
			testEngineAutomaticFailover(t, spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, tc.image, false)
		})
	}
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
	const password, address = "engine-test-password", "10.115.247.5"
	var catalogCommand []string
	if image == "" {
		image, catalogCommand = dockertest.CatalogRedis(t, password)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := primaryClient.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	env := id.New(id.Environment)
	project := docker.Project(env)
	dockertest.Cleanup(t, primaryClient, project)
	bridge := docker.ScopedName(project, "engine-failover")
	network, err := primaryClient.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge", IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.247.0/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primaryClient.RemoveNetwork(context.Background(), network) })

	var serial [12]byte
	if _, err := rand.Read(serial[:]); err != nil {
		t.Fatal(err)
	}
	p := &spec.PostgresReplica{
		DatabaseId: "svc_database", Service: "db", Engine: engine, Image: image,
		FirstUser: "root", Major: uint32(database.Major(image)), Port: 3306,
		PrimaryServer: "srv_primary", Server: "srv_standby", SourceServerId: 17, Retention: database.ReplicaBinlogSeconds,
		BinlogSizeLimit: database.ReplicaBinlogBytes, PrimaryAddress: address,
		PrimaryVolume: docker.ScopedName(project, "primary-data"), Slot: "dw_rep_" + hex.EncodeToString(serial[:]),
		Password: strings.Repeat("k", 32), SourcePassword: password,
	}
	cache := database.ReplicaCache(engine)
	mount, waitQuery, readQuery := "/var/lib/mysql", "SELECT 1", "SELECT SUM(n) FROM failover_db.rows_written"
	createData := "CREATE DATABASE failover_db; CREATE TABLE failover_db.rows_written (n int); INSERT INTO failover_db.rows_written VALUES (10)"
	writeData := "INSERT INTO failover_db.rows_written VALUES (20); SELECT SUM(n) FROM failover_db.rows_written"
	wantBefore, wantAfter := "10", "30"
	envVars := []string{"MYSQL_ROOT_PASSWORD=" + password}
	if engine == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB {
		envVars = []string{"MARIADB_ROOT_PASSWORD=" + password, "MARIADB_AUTO_UPGRADE=1"}
	}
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
	if catalogCommand != nil {
		command = catalogCommand
	}
	primaryCommand := database.ReplicaPrimaryCommand(p, command, false)
	if catalogCommand != nil {
		primaryCommand = catalogCommand
	}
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
exec "$tool" -h127.0.0.1 -uroot -N -B --raw --connect-timeout=2 -e "$1"`
		if cache {
			script = `tool=redis-cli; command -v valkey-cli >/dev/null 2>&1 && tool=valkey-cli
export REDISCLI_AUTH=$2
printf '%s\n' "$1" | "$tool" -e --raw`
		}
		code, err := c.Exec(ctx, cid, []string{"sh", "-ceu", script, "query", input, password}, docker.Streams{Stdout: &out, Stderr: &stderr})
		if err != nil || code != 0 {
			return strings.TrimSpace(out.String()), fmt.Errorf("database query exited %d with %s: %w", code, stderr.String(), err)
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
	oldVolume := p.GetPrimaryVolume()
	if _, err := primaryClient.CreateVolume(ctx, &docker.VolumeCreate{Name: oldVolume, Labels: map[string]string{docker.LabelProject: project}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primaryClient.RemoveVolume(context.Background(), oldVolume) })
	p.PrimaryContainer = start(primaryClient, docker.ContainerName(project, "db"), p.GetPrimaryVolume(), address, primaryCommand)
	wait("primary to open its TCP listener", time.Minute, func() bool {
		got, err := query(ctx, primaryClient, p.GetPrimaryContainer(), waitQuery)
		return err == nil && (!cache && got == "1" || cache && got == "PONG")
	})
	if got, err := query(ctx, primaryClient, p.GetPrimaryContainer(), createData); err != nil || cache && got != "OK" {
		t.Fatalf("write the data to seed: %q, %v", got, err)
	}
	revokeUser := (image == failoverRedisImage || image == failoverRedis7Image) && !tooFarBehind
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
	// The runtimes share a host and Docker Engine. Use a private test port
	// for the real peer lease exchange, as the PostgreSQL fixture does.
	udpProbe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	peerPort := uint16(udpProbe.LocalAddr().(*net.UDPAddr).Port)
	_ = udpProbe.Close()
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
		mgr.LocalMeshAddr = func() string { return "127.0.0.1" }
		mgr.UDPPort = peerPort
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
	if err != nil || !src.GetReplicationConfigured() || src.GetAddress() != address || src.GetPrimaryVolume() != oldVolume || src.GetPrimaryVolumeCreated() == "" {
		t.Fatalf("inspect configured primary: %v, %v", src, err)
	}
	p.PrimaryVolumeCreated = src.GetPrimaryVolumeCreated()
	// PREPARE owns creation and labels of the standby volume. Register
	// cleanup before it runs so a partial preparation is removed too.
	standbyName, standbyVolume := p.GetSlot(), docker.ScopedName(project, p.GetSlot())
	t.Cleanup(func() {
		_ = standbyClient.UnpauseContainer(context.Background(), standbyName)
		_ = standbyClient.RemoveContainer(context.Background(), standbyName, true)
		_ = standbyClient.RemoveVolume(context.Background(), standbyVolume)
	})
	prep, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_PREPARE)
	if err != nil {
		t.Fatalf("prepare standby: %v", err)
	}
	seeded := false
	if cache {
		defer func() {
			if !seeded && t.Failed() {
				dockertest.ReportCacheReplica(t, primaryClient, standbyClient, p.GetPrimaryContainer(), prep.GetContainer(), password)
			}
		}()
	}
	p.ReplicaAddress = prep.GetAddress()
	if p.GetReplicaAddress() == "" || p.GetReplicaAddress() == address || prep.GetContainer() == p.GetPrimaryContainer() {
		t.Fatalf("standby does not have its own placement: %v", prep)
	}
	if _, err := call(primary, agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE); err != nil {
		t.Fatalf("authorize standby: %v", err)
	}
	if _, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_SEED); err != nil {
		t.Fatalf("seed standby: %v", err)
	}
	if !cache {
		if _, err := call(primary, agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED); err != nil {
			t.Fatalf("finish standby seed: %v", err)
		}
	}
	var seedStatus *agentv1.PostgresReplicaResult
	var seedRead string
	var seedErr error
	for until := time.Now().Add(time.Minute); time.Now().Before(until); time.Sleep(250 * time.Millisecond) {
		seedStatus, seedErr = call(standby, agentv1.PostgresReplicaCall_OPERATION_STATUS)
		if seedErr == nil && seedStatus.GetState() == "streaming" && seedStatus.GetInRecovery() {
			seedRead, seedErr = query(ctx, standbyClient, prep.GetContainer(), readQuery)
			if seedErr == nil && seedRead == wantBefore {
				seeded = true
				break
			}
		}
	}
	if !seeded {
		t.Fatalf("replica did not receive seeded data: status %v, value %q, error %v", seedStatus, seedRead, seedErr)
	}

	f := newReplicaFixture(t, store.SQLite)
	f.FailoverWith(func() string { return "srv_other" }, func() {})
	f.failover.startedAt = f.failover.nowMono().Add(-2 * time.Minute)
	f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{
			{ServerId: "srv_primary", Address: "127.0.0.1/32", Peers: []*v1.ServerMeshPeer{{ServerId: "srv_standby", Running: true}}},
			{ServerId: "srv_standby", Address: "127.0.0.1/32", Peers: []*v1.ServerMeshPeer{{ServerId: "srv_primary", Running: true}}},
		}}, nil
	}
	svc := fixturePrimary()
	svc.GetApp().Image = image
	svc.GetApp().Command = primaryCommand
	svc.GetApp().PostgresPrimaryAddress = address
	svc.GetApp().Mounts[0] = &spec.Mount{Target: mount, Source: &spec.Mount_Volume{Volume: p.GetPrimaryVolume()}}
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, WaitSeconds: 45, MaxLagSeconds: 5, MaxLagBytes: 1 << 20}
	leaseKey := make([]byte, 32)
	if _, err := rand.Read(leaseKey); err != nil {
		t.Fatal(err)
	}
	p.AutomaticFailover, p.FailoverGeneration, p.FailoverLeaseKey = true, 1, leaseKey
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
		switch server {
		case "srv_primary":
			return primary.Call(ctx, ask)
		case "srv_standby":
			return standby.Call(ctx, ask)
		default:
			return nil, fmt.Errorf("unexpected failover server %s", server)
		}
	}
	if _, err := f.applyFailoverLease(ctx, env, nil, p); err != nil {
		t.Fatalf("arm automatic failover: %v", err)
	}
	if lease, ok := pm.RecordSnapshot(p.GetDatabaseId()); !ok || !lease.Armed || lease.Role != "primary" {
		t.Fatal("primary did not persist its armed lease")
	}
	if lease, ok := rm.RecordSnapshot(p.GetDatabaseId()); !ok || !lease.Armed || lease.Role != "standby" {
		t.Fatal("standby did not persist its armed lease")
	}
	if c, err := primaryClient.InspectContainer(ctx, p.GetPrimaryContainer()); err != nil || c.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("arming did not disable automatic Docker restart: %v", err)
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
		if got, err := query(ctx, standbyClient, prep.GetContainer(), "ACL SAVE"); err != nil || got != "OK" {
			t.Fatalf("save the stale ACL: %q, %v", got, err)
		}
		if got := auth(standbyClient, prep.GetContainer()); got != "OK" {
			t.Fatalf("the standby did not accept the stale fixture credentials: %s", got)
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
	primaryDone := make(chan struct{})
	wg.Go(func() {
		defer close(primaryDone)
		pm.Run(primaryCtx)
	})
	wg.Go(func() { rm.Run(ctx) })
	t.Cleanup(func() {
		stopPrimaryAgent()
		cancel()
		wg.Wait()
	})

	wait("primary telemetry, a streaming witness and a peer grant", 20*time.Second, func() bool {
		f.failover.mu.Lock()
		defer f.failover.mu.Unlock()
		state := f.failover.dbs[p.GetDatabaseId()]
		return state != nil && state.hasStreamingSample && !state.engineLag.at.IsZero() &&
			state.lastWitness != nil && state.lastWitness.GetLastGrantAgeMs() >= 0 &&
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
		if _, err := query(ctx, standbyClient, prep.GetContainer(), "STOP REPLICA IO_THREAD"); err != nil {
			t.Fatalf("stop the MySQL receiver: %v", err)
		}
		st, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_STATUS)
		covered, valid := parseFailoverGTIDs(st.GetReceivedGtids(), false)
		if err != nil || st.ReceivedGtids == nil || !valid {
			t.Fatalf("read the standby's frozen GTIDs: %v, %v", st, err)
		}
		if _, err := query(ctx, primaryClient, p.GetPrimaryContainer(), writeData); err != nil {
			t.Fatal(err)
		}
		head, err := query(ctx, primaryClient, p.GetPrimaryContainer(), "SELECT @@global.gtid_executed")
		if err != nil || head == "" {
			t.Fatalf("read the primary's unreplicated GTIDs: %q, %v", head, err)
		}
		wait("primary GTIDs beyond the last covered position", 15*time.Second, func() bool {
			f.failover.mu.Lock()
			defer f.failover.mu.Unlock()
			points := f.failover.dbs[p.GetDatabaseId()].engineLag.gtids
			if len(points) == 0 || points[len(points)-1].gtid != head {
				return false
			}
			for i := len(points) - 1; i >= 0; i-- {
				if sample, valid := parseFailoverGTIDs(points[i].gtid, false); valid && covered.covers(sample, false) {
					return points[len(points)-1].at.Sub(points[i].at) > 7*time.Second
				}
			}
			return false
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
			return err == nil && st.GetInRecovery() && st.ReceivedGtids != nil && valid && received.covers(committed, false)
		})
		if got, err := query(ctx, standbyClient, prep.GetContainer(), readQuery); err != nil || got != "10" {
			t.Fatalf("SQL applier did not leave a backlog: %q, %v", got, err)
		}
		wantBefore, wantAfter = "30", "50"
	}

	stopPrimaryAgent()
	select {
	case <-primaryDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the primary agent did not stop renewing leases")
	}
	f.up["srv_primary"] = false
	if err := primaryClient.SignalContainer(ctx, p.GetPrimaryContainer(), "SIGKILL"); err != nil {
		t.Fatal(err)
	}
	wait("the primary container to stop", 10*time.Second, func() bool {
		c, err := primaryClient.InspectContainer(ctx, p.GetPrimaryContainer())
		return err == nil && !c.State.Running && !c.State.Restarting
	})
	t.Log("stopped the primary and its lease renewals")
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
		var heldBack, countdown bool
		var code, reason string
		for until := time.Now().Add(45 * time.Second); time.Now().Before(until); time.Sleep(250 * time.Millisecond) {
			f.stepFailoverCoordinator(ctx)
			f.failover.mu.Lock()
			state := f.failover.dbs[p.GetDatabaseId()]
			heldBack, code, reason = state.heldBackOutage, state.pauseReasonCode, state.pauseReason
			countdown = !state.countdownStartedAt.IsZero()
			f.failover.mu.Unlock()
			if countdown || len(f.plans.started) != 0 || heldBack && code == "failover_lag_exceeded" {
				break
			}
		}
		if countdown || len(f.plans.started) != 0 || !heldBack || code != "failover_lag_exceeded" {
			t.Fatalf("expected hold-back above the reviewed lag bound: pause=%q reason=%q countdown=%t promotions=%d",
				code, reason, countdown, len(f.plans.started))
		}
		st, err := call(standby, agentv1.PostgresReplicaCall_OPERATION_STATUS)
		if err != nil || !st.GetInRecovery() || len(f.plans.started) != 0 {
			t.Fatalf("over-lagged replica was no longer read-only: %v, %v", st, err)
		}
		if lease, _ := rm.RecordSnapshot(p.GetDatabaseId()); lease.VetoedGeneration != 0 {
			t.Fatal("the coordinator vetoed the primary before the lag bound passed")
		}
		if cache {
			// Redis 6.2 can print a server error and exit zero when reading
			// commands from stdin. Assert the reply as well as the stored value.
			if got, err := query(ctx, standbyClient, prep.GetContainer(), "SET dockwell-test must-not-write"); !strings.HasPrefix(got, "READONLY ") {
				t.Fatalf("cache standby did not refuse writes: %q, %v", got, err)
			}
			if got, err := query(ctx, standbyClient, prep.GetContainer(), readQuery); err != nil || got != wantBefore {
				t.Fatalf("held-back cache returned %q, %v, want %q", got, err, wantBefore)
			}
		} else if got, err := query(ctx, standbyClient, prep.GetContainer(), "SELECT @@global.super_read_only"); err != nil || got != "1" {
			t.Fatalf("MySQL standby is not in super-read-only mode: %q, %v", got, err)
		}
		t.Log("coordinator held back the read-only standby at the reviewed lag bound")
		return
	}
	wait("the coordinator to promote automatically", 75*time.Second, func() bool {
		f.stepFailoverCoordinator(ctx)
		return len(f.plans.started) != 0
	})
	if promoted == nil || promoteErr != nil {
		t.Fatalf("automatic promotion did not complete: %v", promoteErr)
	}
	if len(f.plans.started) != 1 || !promoted.GetPrimaryAway() || promoted.GetFailoverGeneration() != p.GetFailoverGeneration()+1 {
		t.Fatalf("unexpected promotion change: %v, %v", f.plans.started, promoted)
	}
	if _, err := standbyClient.InspectContainer(ctx, prep.GetContainer()); !docker.IsNotFound(err) {
		t.Fatalf("the promotion did not retire the replica container: %v", err)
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
	recreate := &docker.CreateRequest{Config: docker.Config{Image: image}, HostConfig: docker.HostConfig{
		Mounts: []docker.Mount{{Type: "volume", Source: oldVolume, Target: mount}},
	}}
	if retiredCID, err := primaryClient.CreateContainer(ctx, docker.ScopedName(project, "retired"), recreate); err == nil || !strings.Contains(err.Error(), "fenced") {
		if retiredCID != "" {
			_ = primaryClient.RemoveContainer(ctx, retiredCID, true)
		}
		t.Fatalf("creating a container on the retired volume did not hit the fence: %v", err)
	}
	cid := start(standbyClient, docker.ScopedName(project, "promoted"), standbyVolume, p.GetReplicaAddress(),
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
