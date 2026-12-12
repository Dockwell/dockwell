// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestSQLReplicasStreamAndFenceOnRealDocker(t *testing.T) {
	t.Run("mysql", func(t *testing.T) {
		testReplicaEngine(t, spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, "mysql:8.4.11@sha256:0f51e63e537a1f176423fa03ef559aabe6fa4372a53160a44bc7e75da7d15364", false)
	})
	t.Run("mariadb", func(t *testing.T) {
		testReplicaEngine(t, spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, "mariadb:12.3.3@sha256:d46e102fa8b9b72bfcdeb56f9dd538742092119dc8b11f31fe662605cd234cd9", false)
	})
}

func TestKeyValueReplicasStreamAndFenceOnRealDocker(t *testing.T) {
	t.Run("redis", func(t *testing.T) {
		testReplicaEngine(t, spec.ReplicaEngine_REPLICA_ENGINE_REDIS, "", false)
	})
	t.Run("valkey", func(t *testing.T) {
		testReplicaEngine(t, spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, "valkey/valkey:8.1.8-alpine@sha256:94365b275456ae14621001c03556c732b1d93a0cdeacc317d1bdd52eba680885", false)
	})
}

func TestCatalogRedisReplicaSeedsOnFirstStartOnRealDocker(t *testing.T) {
	testReplicaEngine(t, spec.ReplicaEngine_REPLICA_ENGINE_REDIS, "", true)
}

func testReplicaEngine(t *testing.T, engine spec.ReplicaEngine, image string, firstStartOnly bool) {
	t.Helper()
	client, ctx := dockertest.Real(t), t.Context()
	const password = "test-db-admin"
	var catalogCommand []string
	if image == "" {
		image, catalogCommand = dockertest.CatalogRedis(t, password)
	}
	if err := client.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	scope := id.New(id.Environment)
	project := docker.Project(scope)
	bridge := docker.ScopedName(project, "replica")
	network, err := client.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge", IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.245.0/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveNetwork(context.Background(), network) })
	r := &ReplicaRuntime{
		Client: client, FenceDir: t.TempDir(),
		Bridge: func(context.Context, string) (string, error) { return bridge, nil },
		Address: func(_ context.Context, _ string, c *docker.Container) (string, error) {
			if ip := c.NetworkSettings.Networks[bridge]; ip != nil && ip.IPAddress != "" {
				return ip.IPAddress, nil
			}
			return "", errors.New("fixture container has no private address")
		},
	}
	r.InstallFence()
	r.Users = &UserDriver{Client: client, Dir: t.TempDir()}
	p := &spec.PostgresReplica{
		Engine: engine, DatabaseId: "svc_fixture", Service: "database", PrimaryServer: "srv_primary", Server: "srv_standby",
		Image: image, Major: uint32(Major(image)), FirstUser: "root", Password: strings.Repeat("a", 32),
		SourcePassword: password, SourceServerId: 19, Retention: ReplicaBinlogSeconds,
		BinlogSizeLimit: ReplicaBinlogBytes,
	}
	var primaryID string
	if ReplicaSQL(engine) {
		evidence := sqlReplicaTestEvidence{client: client, replica: p}
		r.exec = evidence.exec
		defer func() {
			if t.Failed() {
				evidence.report(t, primaryID)
			}
		}()
	}
	cmd := []string(nil)
	env := []string{"MYSQL_ROOT_PASSWORD=" + p.GetSourcePassword()}
	var healthcheck *docker.Healthcheck
	if replicaMaria(p) {
		env = append(env, "MARIADB_AUTO_UPGRADE=1")
		healthcheck = &docker.Healthcheck{
			Test:     []string{"CMD", "healthcheck.sh", "--connect", "--innodb_initialized"},
			Interval: time.Second, Timeout: 5 * time.Second, Retries: 8, StartPeriod: 10 * time.Second,
		}
	}
	if !ReplicaSQL(engine) {
		p.FirstUser, p.Retention = "default", ReplicaBacklogBytes
		bin := "redis-server"
		if engine == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY {
			bin = "valkey-server"
		}
		cmd = []string{
			bin, "--requirepass", p.GetSourcePassword(), "--appendonly", "yes",
			"--enable-debug-command", "local", "--enable-module-command", "local",
		}
		if catalogCommand != nil {
			cmd = catalogCommand
			if !firstStartOnly {
				cmd = append(cmd, "--enable-debug-command", "local", "--enable-module-command", "local")
			}
		}
		env = []string{"REDISCLI_AUTH=" + p.GetSourcePassword()}
	}
	path, _, _ := standbyBoot(p)
	newPrimary := func(volume string, command []string) *docker.Container {
		t.Helper()
		if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: volume}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), volume) })
		cid, err := client.CreateContainer(ctx, docker.ContainerName(project, p.GetService()), &docker.CreateRequest{
			Config: docker.Config{Image: image, Env: env, Cmd: command, Healthcheck: healthcheck, Labels: map[string]string{
				docker.LabelProject: project, docker.LabelService: p.GetService(), docker.LabelNumber: "1",
			}},
			HostConfig: docker.HostConfig{
				NetworkMode: bridge, RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
				Mounts: []docker.Mount{{Type: "volume", Source: volume, Target: path}},
			},
			NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		primaryID = cid
		t.Cleanup(func() { _ = client.RemoveContainer(context.Background(), cid, true) })
		if err := client.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		c, err := client.InspectContainer(ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	waitFor := func(label string, check func() bool) {
		t.Helper()
		for until := time.Now().Add(65 * time.Second); time.Now().Before(until); time.Sleep(250 * time.Millisecond) {
			if check() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", label)
	}
	var cacheACL *agentv1.ReplicaCacheACL
	ask := func(op agentv1.PostgresReplicaCall_Operation, address string) (*agentv1.PostgresReplicaResult, error) {
		callCtx := ctx
		if ReplicaSQL(engine) && op == agentv1.PostgresReplicaCall_OPERATION_SEED {
			callCtx = context.WithValue(ctx, sqlReplicaSeedEvidenceKey{}, true)
		}
		call := &agentv1.PostgresReplicaCall{Scope: scope, Replica: p, Operation: op, ReplicaAddress: address}
		if op == agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL || op == agentv1.PostgresReplicaCall_OPERATION_PROMOTE {
			call.CacheAcl = cacheACL
		}
		return r.Call(callCtx, call)
	}
	call := func(op agentv1.PostgresReplicaCall_Operation, address string) *agentv1.PostgresReplicaResult {
		t.Helper()
		out, err := ask(op, address)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return out
	}
	inspect := func() {
		t.Helper()
		p.PrimaryContainer = ""
		var got *agentv1.PostgresReplicaResult
		waitFor("the writable primary", func() bool {
			got, _ = ask(agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, "")
			return got.GetReplicationConfigured()
		})
		p.PrimaryContainer, p.PrimaryAddress, p.Port = got.GetContainer(), got.GetAddress(), got.GetPort()
		p.PrimaryVolume, p.PrimaryVolumeCreated, p.SourceServerId = got.GetPrimaryVolume(), got.GetPrimaryVolumeCreated(), got.GetSourceServerId()
		if got.GetMajor() != p.GetMajor() || !firstStartOnly && got.GetCurrentRetention() != p.GetRetention() {
			t.Fatalf("source version or retention changed: %+v", got)
		}
	}
	query := func(c *docker.Container, sql, cache string) (string, error) {
		if ReplicaSQL(engine) {
			return r.sqlReplicaQuery(ctx, c.ID, sql)
		}
		return r.keyValueQuery(ctx, c, p.GetPort(), cache)
	}
	write := func(c *docker.Container, value int) error {
		_, err := query(c, fmt.Sprintf("UPDATE data.items SET value=%d", value), fmt.Sprintf("SET a:item %d", value))
		return err
	}
	read := func(c *docker.Container, want int) bool {
		out, err := query(c, "SELECT value FROM data.items", "GET a:item")
		return err == nil && out == strconv.Itoa(want)
	}
	seed := func(serial int) *docker.Container {
		t.Helper()
		p.Slot = fmt.Sprintf("dw_rep_%024x", serial)
		name, volume := p.GetSlot(), replicaVolume(scope, p)
		t.Cleanup(func() {
			_ = client.RemoveContainer(context.Background(), name, true)
			_ = client.RemoveVolume(context.Background(), volume)
		})
		target := call(agentv1.PostgresReplicaCall_OPERATION_PREPARE, "")
		streaming := false
		if ReplicaCache(engine) {
			defer func() {
				if t.Failed() && !streaming {
					dockertest.ReportCacheReplica(t, client, client, p.GetPrimaryContainer(), target.GetContainer(), password)
				}
			}()
		}
		p.ReplicaAddress = target.GetAddress()
		call(agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE, p.GetReplicaAddress())
		call(agentv1.PostgresReplicaCall_OPERATION_SEED, "")
		if ReplicaSQL(engine) {
			call(agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED, p.GetReplicaAddress())
			account, err := r.sqlReplicaQuery(ctx, p.GetPrimaryContainer(), fmt.Sprintf("SELECT Host FROM mysql.user WHERE User = '%s'", p.GetSlot()))
			if err != nil || account != p.GetReplicaAddress() {
				t.Fatalf("replication login has host %q, want %s: %v", account, p.GetReplicaAddress(), err)
			}
		} else if !firstStartOnly {
			// Let localhost reach the ACL check for these protected commands.
			const enableLocal = "printf '%s\\n' 'enable-debug-command local' 'enable-module-command local' >> /data/.dockwell-replica/replica.conf"
			if _, err := r.replicaExec(ctx, target.GetContainer(), "root", []string{"sh", "-ceu", enableLocal}, ""); err != nil {
				t.Fatal(err)
			}
			if err := client.RestartContainer(ctx, target.GetContainer(), 20*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		waitFor("streaming on the standby", func() bool {
			out, _ := ask(agentv1.PostgresReplicaCall_OPERATION_STATUS, "")
			return out.GetState() == "streaming"
		})
		streaming = true
		standby, err := client.InspectContainer(ctx, target.GetContainer())
		if err != nil {
			t.Fatal(err)
		}
		if replicaMaria(p) {
			if _, err := r.replicaExec(ctx, standby.ID, "root", []string{"healthcheck.sh", "--connect", "--innodb_initialized"}, ""); err != nil {
				t.Fatalf("MariaDB seed did not preserve the standby healthcheck credentials: %v", err)
			}
		}
		return standby
	}
	primaryCommand := ReplicaPrimaryCommand(p, cmd, false)
	if firstStartOnly {
		primaryCommand = cmd
	}
	old := newPrimary(docker.ScopedName(project, "original"), primaryCommand)
	inspect()
	if ReplicaSQL(engine) {
		_, err := r.sqlReplicaQuery(ctx, old.ID, "CREATE DATABASE data; CREATE TABLE data.items (value int) ENGINE=InnoDB; INSERT INTO data.items VALUES (1); CREATE USER 'reader'@'%' IDENTIFIED BY 'fixture-reader'; GRANT SELECT, UPDATE ON data.items TO 'reader'@'%';")
		if err != nil {
			t.Fatal(err)
		}
	} else if err := write(old, 1); err != nil {
		t.Fatal(err)
	}
	if !ReplicaSQL(engine) {
		if _, err := r.keyValueQuery(ctx, old, p.GetPort(), "SET item existing\nSET b:x private"); err != nil {
			t.Fatal(err)
		}
	}
	if firstStartOnly {
		standby := seed(1)
		if standby.RestartCount != 0 || !read(standby, 1) {
			dockertest.ReportCacheReplica(t, client, client, old.ID, standby.ID, password)
			t.Fatalf("the catalog Redis replica did not receive its data on the first start (restarts: %d)", standby.RestartCount)
		}
		return
	}
	for i := 1; i <= 2; i++ {
		standby := seed(i)
		if !ReplicaSQL(engine) && i == 1 {
			wide := &spec.DatabaseUser{Service: p.GetService(), Password: "REPLICA_READER", Shared: true, CacheReadOnly: true, CacheReplicaSlot: p.GetSlot()}
			makeTestCacheUser(t, r, scope, "unscoped", "fixture-readonly", wide)
			assertCacheLinkReadOnly(t, r, standby, p.GetPort(), "unscoped", "item", "existing")
			step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: scope, Name: "unscoped"}, Action: resource.ActionDelete}
			if err := r.Users.Apply(ctx, step, nil); err != nil {
				t.Fatal(err)
			}
			for _, app := range []string{"a", "b"} {
				user := &spec.DatabaseUser{Service: p.GetService(), Password: "APP_PASSWORD", Shared: true, KeyPrefix: app + ":", KeepsApart: true}
				makeTestCacheUser(t, r, scope, app, "fixture-"+app, user)
				p.Accounts = append(p.Accounts, &spec.PostgresReplicaAccount{Name: app, Kind: &spec.PostgresReplicaAccount_User{User: user}})
			}
			call(agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, "")
		}
		if !read(standby, i*10-9) {
			t.Fatal("consistent seed omitted existing data")
		}
		if replicaMaria(p) && i == 1 {
			if _, err := r.sqlReplicaQuery(ctx, old.ID, "CREATE EVENT data.fixture_event ON SCHEDULE EVERY 1 DAY DISABLE DO SET @fixture_event=1"); err != nil {
				t.Fatal(err)
			}
			waitFor("replicated MariaDB event definition", func() bool {
				count, err := r.sqlReplicaQuery(ctx, standby.ID, "SELECT COUNT(*) FROM information_schema.EVENTS WHERE EVENT_SCHEMA='data' AND EVENT_NAME='fixture_event'")
				return err == nil && count == "1"
			})
		}
		value := i*10 + 1
		if err := write(old, value-1); err != nil {
			t.Fatal(err)
		}
		waitFor("replicated marker", func() bool { return read(standby, value-1) })
		if ReplicaSQL(engine) {
			// Use an ordinary application account to verify copied users and grants.
			tool := "mysql"
			if replicaMaria(p) {
				tool = "mariadb"
			}
			script := `export MYSQL_PWD=fixture-reader
"$1" -h 127.0.0.1 -P "$2" -ureader -Ns -e 'SELECT value FROM data.items'
if "$1" -h 127.0.0.1 -P "$2" -ureader -e 'UPDATE data.items SET value=90'; then exit 1; fi`
			got, err := r.replicaExec(ctx, standby.ID, "root", []string{"sh", "-ceu", script, "readonly", tool, strconv.Itoa(int(p.GetPort()))}, "")
			if err != nil || got != strconv.Itoa(value-1) {
				t.Fatalf("standby did not enforce read-only SQL: %q, %v", got, err)
			}
			if err := write(standby, 90); err == nil {
				t.Fatal("the SQL standby accepted a privileged local write")
			}
			waitFor("SQL lag", func() bool {
				status, _ := ask(agentv1.PostgresReplicaCall_OPERATION_STATUS, "")
				return status != nil && status.LagSeconds != nil && status.GetLagSeconds() == 0
			})
		} else {
			if err := write(standby, 90); err == nil {
				t.Fatal("the cache standby accepted a write")
			}
			reader := fmt.Sprintf("reader_a_%d", i)
			user := &spec.DatabaseUser{Service: p.GetService(), Password: "REPLICA_READER", Shared: true, KeyPrefix: "a:", CacheReadOnly: true, CacheReplicaSlot: p.GetSlot()}
			makeTestCacheUser(t, r, scope, reader, "fixture-readonly", user)
			assertCacheLinkReadOnly(t, r, standby, p.GetPort(), reader, "a:item", strconv.Itoa(value-1))
			user.CacheReplicaSlot = ""
			p.Accounts = append(p.Accounts, &spec.PostgresReplicaAccount{Name: reader, Kind: &spec.PostgresReplicaAccount_User{User: user}})
			call(agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, "")
			waitFor("cache lag", func() bool {
				status, _ := ask(agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, "")
				return status != nil && status.LagBytes != nil && status.GetLagBytes() == 0
			})
		}
		if i == 1 {
			if ReplicaSQL(engine) {
				assertReplicaPasswordAbsentFromLogs(t, r, p, old)
				assertReplicaPasswordAbsentFromLogs(t, r, p, standby)
			}
			call(agentv1.PostgresReplicaCall_OPERATION_STOP, "")
			if ReplicaSQL(engine) {
				assertDetachedSQLPurges(t, r, p, old)
			}
			if err := client.StartContainer(ctx, standby.ID); err != nil {
				t.Fatal(err)
			}
			waitFor("read-only standby after restart", func() bool {
				status, _ := ask(agentv1.PostgresReplicaCall_OPERATION_STATUS, "")
				return status.GetState() == "streaming"
			})
			if err := write(standby, 90); err == nil {
				t.Fatal("the restarted standby accepted a write")
			}
			call(agentv1.PostgresReplicaCall_OPERATION_SEED, "")
		}
		drainWithDelayedApply(t, r, p, old, standby, func() error { return write(old, value) }, func() error {
			_, err := ask(agentv1.PostgresReplicaCall_OPERATION_FENCE, "")
			return err
		})
		if engine == spec.ReplicaEngine_REPLICA_ENGINE_REDIS && i == 1 {
			// Simulate the committed user ACL snapshot after a user change.
			// Review and promote while the original primary is still connected.
			cacheACL = &agentv1.ReplicaCacheACL{}
			for _, account := range p.GetAccounts() {
				user := account.GetUser()
				password := "fixture-" + account.GetName()
				if user.GetCacheReadOnly() {
					password = "fixture-readonly"
				}
				hash := sha256.Sum256([]byte(password))
				cacheACL.Users = append(cacheACL.Users, &agentv1.ReplicaCacheACL_User{
					Name: account.GetName(), PasswordHash: hex.EncodeToString(hash[:]),
					Shared: user.GetShared(), KeyPrefix: user.GetKeyPrefix(), ReadOnly: user.GetCacheReadOnly(),
				})
			}
			call(agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, "")
			// The connected promotion refreshes before fencing.
			call(agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, "")
			assertCacheLinkReadOnly(t, r, standby, p.GetPort(), "reader_a_1", "a:item", strconv.Itoa(value))
		}
		call(agentv1.PostgresReplicaCall_OPERATION_FENCE, "")
		call(agentv1.PostgresReplicaCall_OPERATION_PROMOTE, "")
		cacheACL = nil
		if err := client.StartContainer(ctx, old.ID); !errors.Is(err, errPrimaryFenced) {
			t.Fatalf("starting a fenced primary returned %v", err)
		}
		if err := client.RemoveContainer(ctx, old.ID, false); err != nil {
			t.Fatal(err)
		}
		if _, err := client.InspectVolume(ctx, p.GetPrimaryVolume()); err != nil {
			t.Fatal("the fence lost the retired data", err)
		}
		if healthcheck != nil && i == 2 {
			// Fail back as an imported MariaDB using the same healthcheck
			// without the catalog's automatic upgrade option.
			env = []string{"MYSQL_ROOT_PASSWORD=" + p.GetSourcePassword()}
		}
		old = newPrimary(replicaVolume(scope, p), ReplicaPrimaryCommand(p, cmd, true))
		inspect()
		if healthcheck != nil {
			waitFor("MariaDB healthcheck", func() bool {
				c, err := client.InspectContainer(ctx, old.ID)
				return err == nil && c.State.Health != nil && c.State.Health.Status == "healthy"
			})
		}
		if !ReplicaSQL(engine) {
			assertCacheLinkReadOnly(t, r, old, p.GetPort(), fmt.Sprintf("reader_a_%d", i), "a:item", strconv.Itoa(value))
			ctx := resource.WithValues(ctx, map[string]string{passwordUse: "wide-fixture-password"})
			step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: scope, Name: "wide_reader"}, Action: resource.ActionCreate}
			u := &spec.DatabaseUser{Service: p.GetService(), Password: "WIDE_PASSWORD", Shared: true}
			if err := r.Users.Apply(ctx, step, u); err == nil || !strings.Contains(err.Error(), "keep to their own keys") {
				t.Fatalf("promotion lost the keeps-apart refusal: %v", err)
			}
			scoped := fmt.Sprintf("scoped_%d", i)
			user := &spec.DatabaseUser{Service: p.GetService(), Password: "SCOPED_PASSWORD", Shared: true, KeyPrefix: fmt.Sprintf("scoped%d:", i), KeepsApart: true}
			makeTestCacheUser(t, r, scope, scoped, "fixture-scoped", user)
			p.Accounts = append(p.Accounts, &spec.PostgresReplicaAccount{Name: scoped, Kind: &spec.PostgresReplicaAccount_User{User: user}})
		}

		if !read(old, value) {
			t.Fatalf("promotion lost the last drained write %d", value)
		}
		if err := write(old, value); err != nil {
			t.Fatal(err)
		}
		p.PrimaryServer, p.Server = p.GetServer(), p.GetPrimaryServer()
	}
	// Exercise actual cleanup on each engine without adding a third full seed.
	p.Slot = fmt.Sprintf("dw_rep_%024x", 3)
	target := call(agentv1.PostgresReplicaCall_OPERATION_PREPARE, "")
	p.ReplicaAddress = target.GetAddress()
	call(agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE, p.GetReplicaAddress())
	call(agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, "")
	call(agentv1.PostgresReplicaCall_OPERATION_REMOVE, "")
	if _, err := client.InspectContainer(ctx, target.GetContainer()); !docker.IsNotFound(err) {
		t.Fatalf("removed standby still exists: %v", err)
	}
	if _, err := client.InspectVolume(ctx, replicaVolume(scope, p)); !docker.IsNotFound(err) {
		t.Fatalf("removed standby still has a data volume: %v", err)
	}
	if ReplicaSQL(engine) {
		out, err := r.sqlReplicaQuery(ctx, old.ID, fmt.Sprintf("SELECT COUNT(*) FROM mysql.user WHERE User='%s'", p.GetSlot()))
		if err != nil || out != "0" {
			t.Fatalf("removed source login still exists: %s, %v", out, err)
		}
	}
}

type sqlReplicaSeedEvidenceKey struct{}

type sqlReplicaTestEvidence struct {
	client     *docker.Client
	replica    *spec.PostgresReplica
	seedErrors []string
}

func (e *sqlReplicaTestEvidence) exec(ctx context.Context, cid string, cmd []string, opts docker.ExecOptions, streams docker.Streams) (int, error) {
	if ctx.Value(sqlReplicaSeedEvidenceKey{}) == nil {
		return e.client.ExecWith(ctx, cid, cmd, opts, streams)
	}
	var stderr bytes.Buffer
	streams.Stderr = &stderr
	code, err := e.client.ExecWith(ctx, cid, cmd, opts, streams)
	if code != 0 || err != nil {
		step := "seed marker"
		switch cmd[2] {
		case sqlReplicaSeed:
			step = "seed script"
		case sqlReplicaClient:
			step = "seed SQL"
		}
		if len(e.seedErrors) == 8 {
			e.seedErrors = e.seedErrors[1:]
		}
		e.seedErrors = append(e.seedErrors, e.scrub(fmt.Sprintf("%s (exit %d, error %v): %s", step, code, err, stderr.String())))
	}
	return code, err
}

var sqlReplicaCredentialLine = regexp.MustCompile(`(?im)^\s*\w*password\w*\s*[:=].*$|\b(?:identified (?:by|via)|authentication_string)\b.*$`)

func (e *sqlReplicaTestEvidence) scrub(out string) string {
	return sqlReplicaCredentialLine.ReplaceAllString(strings.NewReplacer(
		e.replica.GetSourcePassword(), "[redacted]", e.replica.GetPassword(), "[redacted]", "fixture-reader", "[redacted]",
	).Replace(out), "[redacted credential field]")
}

func (e *sqlReplicaTestEvidence) report(t *testing.T, primaryID string) {
	t.Helper()
	p := e.replica
	for _, failure := range e.seedErrors {
		t.Log(failure)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	status := "SHOW REPLICA STATUS\\G"
	if replicaMaria(p) {
		status = "SHOW ALL SLAVES STATUS\\G"
	}
	t.Logf("SQL fixture addresses: primary %s:%d, standby %s, account %s", p.GetPrimaryAddress(), p.GetPort(), p.GetReplicaAddress(), p.GetSlot())
	for _, c := range []struct{ role, id string }{{"primary", primaryID}, {"standby", p.GetSlot()}} {
		if c.id == "" {
			continue
		}
		logs, err := e.client.ContainerLogs(ctx, c.id, false, docker.LogOptions{Tail: 40})
		if err != nil {
			t.Logf("%s Docker logs: %v", c.role, err)
		} else {
			var out strings.Builder
			for entry, err := logs.Next(); !errors.Is(err, io.EOF); entry, err = logs.Next() {
				if err != nil {
					fmt.Fprintln(&out, err)
					break
				}
				fmt.Fprintln(&out, string(entry.Text))
			}
			_ = logs.Close()
			t.Logf("%s Docker logs:\n%s", c.role, e.scrub(out.String()))
		}
		for _, query := range []struct{ label, sql string }{
			{"settings", "SHOW GLOBAL VARIABLES WHERE Variable_name LIKE 'gtid%' OR Variable_name IN ('enforce_gtid_consistency','log_bin','server_id','server_uuid','read_only','super_read_only','skip_networking')"},
			{"replica status", status},
			{"replication account", fmt.Sprintf("SELECT User, Host, plugin FROM mysql.user WHERE User = '%s'", p.GetSlot())},
		} {
			var out bytes.Buffer
			code, err := e.client.ExecWith(ctx, c.id, []string{"sh", "-ceu", sqlReplicaClient, "sql-test-evidence", "--column-names", "-t"},
				docker.ExecOptions{User: "root"}, docker.Streams{Stdin: strings.NewReader(query.sql + "\n"), Stdout: &out, Stderr: &out})
			t.Logf("%s %s (exit %d, error %v):\n%s", c.role, query.label, code, err, e.scrub(out.String()))
		}
	}
}

func makeTestCacheUser(t *testing.T, r *ReplicaRuntime, scope, name, password string, user *spec.DatabaseUser) {
	t.Helper()
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: password})
	step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: scope, Name: name}, Action: resource.ActionCreate}
	if err := r.Users.Apply(ctx, step, user); err != nil {
		t.Fatal(err)
	}
}

func assertCacheLinkReadOnly(t *testing.T, r *ReplicaRuntime, c *docker.Container, port uint32, user, key, want string) {
	t.Helper()
	script := `IFS= read -r REDISCLI_AUTH
export REDISCLI_AUTH
tool=redis-cli
command -v valkey-cli >/dev/null 2>&1 && tool=valkey-cli
ask() { "$tool" -e --raw -p "$port" --user "$user" "$@"; }
deny() {
  if result=$(ask "$@" 2>&1); then exit 1; fi
  printf '%s\n' "$result" | grep -q NOPERM
}
port=$1 user=$2 key=$3
ask GET "$key"
if [ "$key" = a:item ]; then deny GET b:x; fi
deny SET "$key" wrong
deny SCAN 0
deny RANDOMKEY
deny DBSIZE
deny CLIENT TRACKING ON BCAST
deny CONFIG GET '*'
deny REPLICAOF NO ONE
deny FLUSHALL
deny SCRIPT LOAD 'return 1'
deny MODULE LIST
deny DEBUG HELP`
	out, err := r.replicaExec(t.Context(), c.ID, "root", []string{
		"sh", "-ceu", script, "reader", strconv.FormatUint(uint64(port), 10), user, key,
	}, "fixture-readonly\n")
	if err != nil || out != want {
		t.Fatalf("the read-only link did not preserve its prefix or permissions: %q, %v", out, err)
	}
}

func assertDetachedSQLPurges(t *testing.T, r *ReplicaRuntime, p *spec.PostgresReplica, primary *docker.Container) {
	t.Helper()
	ctx := t.Context()
	rotate := "FLUSH BINARY LOGS"
	logs := func() int {
		out, err := r.sqlReplicaQuery(ctx, primary.ID, "SHOW BINARY LOGS")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(out, "\n") + 1
	}
	if _, err := r.sqlReplicaQuery(ctx, primary.ID, strings.Repeat(rotate+"; ", 3)); err != nil {
		t.Fatal(err)
	}
	before := logs()
	if _, err := r.sqlReplicaQuery(ctx, primary.ID, "SET GLOBAL binlog_expire_logs_seconds=1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if _, err := r.sqlReplicaQuery(ctx, primary.ID, rotate); err != nil {
		t.Fatal(err)
	}
	if after := logs(); after >= before {
		t.Fatalf("with its standby stopped, the primary kept %d logs after expiry, from %d before", after, before)
	}
	if _, err := r.sqlReplicaQuery(ctx, primary.ID, fmt.Sprintf("SET GLOBAL binlog_expire_logs_seconds=%d", p.GetRetention())); err != nil {
		t.Fatal(err)
	}
}

func assertReplicaPasswordAbsentFromLogs(t *testing.T, r *ReplicaRuntime, p *spec.PostgresReplica, c *docker.Container) {
	t.Helper()
	ctx := t.Context()
	// MariaDB also creates GTID indexes such as dockwell-bin.000001.idx.
	files, err := r.replicaExec(ctx, c.ID, "root", []string{"sh", "-ceu", `cd /var/lib/mysql
for file in binlog.[0-9]* dockwell-bin.[0-9]* *relay-bin.[0-9]*; do
  case "${file##*.}" in ''|*[!0-9]*) continue ;; esac
  if [ -f "$file" ]; then printf '%s\n' "$file"; fi
done`}, "")
	if err != nil || files == "" {
		t.Fatalf("the SQL container did not report any binary or relay logs: %v", err)
	}
	logs := strings.Fields(files)
	if !replicaMaria(p) {
		assertMySQLReplicaPasswordAbsentFromLogs(t, r, p, c, logs)
		return
	}
	script := `IFS= read -r password
cd /var/lib/mysql
decoded=$(mktemp)
trap 'rm -f "$decoded"' EXIT
for file in "$@"; do
  mariadb-binlog --verbose "$file" > "$decoded" || { printf 'Could not decode %s\n' "$file" >&2; exit 1; }
  if grep -Fq "$password" "$decoded"; then printf 'Replication credential appears in %s\n' "$file" >&2; exit 1; fi
done`
	var stderr bytes.Buffer
	args := append([]string{"sh", "-ceu", script, "check-binlogs"}, logs...)
	code, err := r.Client.ExecWith(ctx, c.ID, args, docker.ExecOptions{User: "root"}, docker.Streams{Stdin: strings.NewReader(p.GetPassword() + "\n"), Stderr: &stderr})
	if err != nil || code != 0 {
		evidence := sqlReplicaTestEvidence{replica: p}
		t.Fatalf("checking MariaDB logs returned exit %d: %v\n%s", code, err, evidence.scrub(stderr.String()))
	}
}

// The pinned Oracle MySQL image installs the minimal server RPM, which omits
// mysqlbinlog. Use the matching decoder on the runner with the same log files.
func assertMySQLReplicaPasswordAbsentFromLogs(t *testing.T, r *ReplicaRuntime, p *spec.PostgresReplica, c *docker.Container, logs []string) {
	t.Helper()
	decoder := os.Getenv("DOCKWELL_TEST_MYSQLBINLOG")
	if decoder == "" {
		decoder = "mysqlbinlog"
	}
	ctx := t.Context()
	for _, file := range logs {
		var raw bytes.Buffer
		code, err := r.Client.ExecWith(ctx, c.ID, []string{"cat", "/var/lib/mysql/" + file}, docker.ExecOptions{User: "root"}, docker.Streams{Stdout: &raw})
		if err != nil || code != 0 {
			t.Fatalf("reading MySQL log %s returned exit %d: %v", file, code, err)
		}
		cmd := exec.CommandContext(ctx, decoder, "--verbose", "-")
		cmd.Stdin = &raw
		decoded, err := cmd.Output()
		if err != nil {
			t.Fatalf("decoding MySQL log %s with %s: %v", file, decoder, err)
		}
		if bytes.Contains(decoded, []byte(p.GetPassword())) {
			t.Fatalf("replication credential appears in MySQL log %s", file)
		}
	}
}

func drainWithDelayedApply(t *testing.T, r *ReplicaRuntime, p *spec.PostgresReplica, primary, standby *docker.Container, write, fence func() error) {
	t.Helper()
	ctx := t.Context()
	resume := func() error { return r.Client.UnpauseContainer(ctx, standby.ID) }
	if ReplicaSQL(p.GetEngine()) {
		stop, start := "STOP REPLICA SQL_THREAD", "START REPLICA SQL_THREAD"
		if replicaMaria(p) {
			stop, start = "STOP SLAVE SQL_THREAD", "START SLAVE SQL_THREAD"
		}
		if _, err := r.sqlReplicaQuery(ctx, standby.ID, stop); err != nil {
			t.Fatal(err)
		}
		resume = func() error {
			_, err := r.sqlReplicaQuery(ctx, standby.ID, start)
			return err
		}
	} else if err := r.Client.PauseContainer(ctx, standby.ID); err != nil {
		t.Fatal(err)
	}
	resumed := false
	defer func() {
		if !resumed {
			_ = resume()
		}
	}()
	if err := write(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- fence() }()
	active := false
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("fencing completed with apply still blocked: %v", err)
		default:
		}
		if ReplicaSQL(p.GetEngine()) {
			out, err := r.sqlReplicaQuery(ctx, standby.ID, fmt.Sprintf("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER='%s' AND COMMAND='Query'", sqlObserver(p.GetSlot())))
			active = err == nil && out == "1"
		} else {
			probe, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
			_, _ = r.keyValueQuery(probe, primary, p.GetPort(), "SET drain_probe 1")
			active = errors.Is(probe.Err(), context.DeadlineExceeded)
			cancel()
		}
		if active {
			break
		}
	}
	if !active {
		t.Fatal("fencing never waited inside its write gate")
	}
	if !ReplicaSQL(p.GetEngine()) {
		// A blocked write only proves CLIENT PAUSE. Keep apply paused until
		// we can verify that Dockwell has not fenced or begun its Docker stop.
		select {
		case err := <-done:
			t.Fatalf("fencing completed before the cache acknowledged its offset: %v", err)
		case <-time.After(time.Second):
		}
		for _, marker := range []string{r.fenceGeneration(p), r.marker("container", primary.ID, ""), r.marker("volume", p.GetPrimaryVolume(), "")} {
			if found, err := marked(marker); err != nil || found {
				t.Fatalf("fence marker appeared before the cache acknowledged its offset: %v", err)
			}
		}
		// Fencing disarms the restart policy before issuing the stop request.
		c, err := r.Client.InspectContainer(ctx, primary.ID)
		if err != nil || !c.State.Running || c.HostConfig.RestartPolicy.Name != "unless-stopped" {
			t.Fatalf("the cache primary entered its stop sequence before the standby acknowledged its offset: %v", err)
		}
	}
	if err := resume(); err != nil {
		t.Fatal(err)
	}
	resumed = true
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("fencing did not finish after the standby resumed")
	}
}
