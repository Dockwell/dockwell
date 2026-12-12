// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	chaosPassword   = "fixture-failover-password"
	chaosSecret     = "CHAOS_DATABASE_PASSWORD"
	chaosLagSeconds = 5
	chaosLagBytes   = 1 << 20
)

type chaosEngine struct {
	name, image, user, mount string
	kind                     spec.ReplicaEngine
	port                     uint32
}

var chaosEngines = []chaosEngine{
	{"postgres", realDockerPostgresImage, "postgres", "/var/lib/postgresql/data", spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED, 5432},
	{"mysql", failoverMySQLImage, "root", "/var/lib/mysql", spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, 3306},
	{"valkey", failoverValkey8Image, "default", "/data", spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, 6379},
}

func (e chaosEngine) cache() bool    { return database.ReplicaCache(e.kind) }
func (e chaosEngine) postgres() bool { return e.kind == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED }

func (e chaosEngine) readyQuery() string {
	if e.cache() {
		return "PING"
	}
	return "SELECT 1"
}

func (e chaosEngine) initQuery() string {
	switch {
	case e.cache():
		return "SET chaos-ready yes"
	case e.postgres():
		return "CREATE TABLE chaos_writes (n bigint PRIMARY KEY)"
	default:
		return "CREATE DATABASE chaos; CREATE TABLE chaos.chaos_writes (n bigint PRIMARY KEY)"
	}
}

func (e chaosEngine) writeQuery(n int64) string {
	switch {
	case e.cache():
		return fmt.Sprintf("SET chaos:%d %d", n, n)
	case e.postgres():
		return fmt.Sprintf("INSERT INTO chaos_writes VALUES (%d)", n)
	default:
		return fmt.Sprintf("INSERT INTO chaos.chaos_writes VALUES (%d)", n)
	}
}

type chaosStand struct {
	t                     *testing.T
	config                chaosProcessConfig
	client                *http.Client
	docker                *docker.Client
	probe, project, table string
	engine                chaosEngine
	syncMode              bool
	db                    *store.DB
	actors                map[string]*chaosProcess
	replica               *spec.PostgresReplica
	started               time.Time
	timeline              *os.File

	mu       sync.Mutex
	snapshot chaosEvidence
}

type chaosWrite struct {
	Address string
	ID      int64
	OK      bool
	Error   string
}

type chaosEvidence struct {
	Stage                     string
	Decision                  chaosCoordinatorState
	Leases                    map[string]chaosLeaseState
	Probe                     []chaosWrite
	LastAcknowledged          map[string]int64
	ConfirmedAcknowledgements []int64
	Changes                   []chaosChange
	Alerts                    []chaosAlert
	Overlap                   []chaosWrite
}

type chaosChange struct {
	ID, State, Summary, Error string
	AutomaticFailover         bool
}

type chaosAlert struct {
	Title, Detail string
	Variant       string
	Subject       string
	Severity      int32
}

func newChaosStand(t *testing.T, engine chaosEngine, engineIndex int, synchronous bool) *chaosStand {
	t.Helper()
	dir, err := os.MkdirTemp("", "chaos-failover-"+strings.ReplaceAll(t.Name(), "/", "-")+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("evidence in %s", dir)
	file, err := os.OpenFile(filepath.Join(dir, "timeline.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	dc := dockertest.Real(t)
	socket := os.Getenv(dockertest.EnvReal)
	if socket == "1" {
		socket = docker.DefaultSocket
	}
	scopeID := id.New(id.Environment)
	project := docker.Project(scopeID)
	table := "chaos_" + strings.ToLower(scopeID[len(scopeID)-12:])
	c := chaosProcessConfig{Dir: dir, Bridge: docker.ScopedName(project, "failover-chaos"), Scope: scopeID, Docker: socket, Table: table, Peers: map[string]string{}}
	for i, role := range []string{chaosControl, chaosPrimary, chaosReplica} {
		ip := chaosActorAddress(engineIndex, i)
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", ip+":0")
		if err != nil {
			t.Fatal(err)
		}
		c.Peers[role] = listener.Addr().String()
		_ = listener.Close()
	}
	for _, role := range []string{chaosPrimary, chaosReplica} {
		if err := c.installNft(role); err != nil {
			t.Fatal(err)
		}
	}
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(c.ip(chaosReplica))})
	if err != nil {
		t.Fatal(err)
	}
	c.UDPPort = uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	_ = udp.Close()
	body, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &chaosStand{
		t: t, config: c, docker: dc, engine: engine, syncMode: synchronous, client: c.client(""), project: project,
		table: table, timeline: file, started: time.Now(),
		actors: map[string]*chaosProcess{}, snapshot: chaosEvidence{LastAcknowledged: map[string]int64{}, Leases: map[string]chaosLeaseState{}},
	}
	t.Cleanup(func() {
		defer file.Close()
		if t.Failed() {
			path := filepath.Join(dir, "failure-"+engine.name+".json")
			payload, err := json.MarshalIndent(s.snapshot, "", "  ")
			if err == nil {
				err = os.WriteFile(path, payload, 0o600)
			}
			if err != nil {
				t.Errorf("write failure evidence: %v", err)
			}
		}
	})
	db, err := store.Open(t.Context(), filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s.db = db
	fixture := newReplicaFixtureOnStore(t, db)
	if err := db.Revise(t.Context(), func(tx *store.RevisionTx) error {
		if _, err := tx.Organization(t.Context()); err == nil {
			return nil
		}
		return tx.CreateOrganization(t.Context(), store.Organization{ID: "org_1", Name: "default", CreatedAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}

	s.stage("create disposable Docker bridge and database")
	ctx := t.Context()
	if _, err := dc.InspectImage(ctx, engine.image); docker.IsNotFound(err) {
		if err := dc.PullImage(ctx, engine.image, nil); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	// The real standby authorization accepts only private IPv4 addresses.
	subnet := fmt.Sprintf("10.115.248.%d/26", engineIndex*64)
	primaryIP := fmt.Sprintf("10.115.248.%d", engineIndex*64+10)
	network, err := dc.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: c.Bridge, Driver: "bridge", Internal: true,
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: subnet}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.cleanupDocker(network) })
	t.Cleanup(func() {
		s.clearFaults()
		for _, role := range []string{chaosPrimary, chaosReplica} {
			if err := c.kernel(role).Teardown(context.Background()); err != nil {
				t.Errorf("remove %s lease guard from the disposable runner: %v", role, err)
			}
		}
	})
	controlStarted := time.Now()
	for _, role := range []string{chaosControl, chaosPrimary, chaosReplica} {
		s.restart(role)
	}

	svc := fixturePrimary()
	app := svc.GetApp()
	app.Image, app.PostgresPrimaryAddress = engine.image, primaryIP
	app.Mounts[0].Target = engine.mount
	const volumeName = "primary-data"
	app.Mounts[0].Source = &spec.Mount_Volume{Volume: volumeName}
	app.Env = map[string]string{}
	svc.Secrets = map[string]string{}
	p := fixtureReplica()
	p.Engine, p.Image, p.FirstUser, p.Port, p.Major = engine.kind, engine.image, engine.user, engine.port, uint32(database.Major(engine.image))
	p.PrimaryAddress, p.PrimaryVolume = primaryIP, docker.ScopedName(project, volumeName)
	p.SourcePassword = chaosPassword
	var serial [12]byte
	if _, err := rand.Read(serial[:]); err != nil {
		t.Fatal(err)
	}
	p.Slot = "dw_rep_" + hex.EncodeToString(serial[:])
	s.replica = p
	switch {
	case engine.postgres():
		svc.Secrets["POSTGRES_PASSWORD"] = chaosSecret
		p.SourcePassword = ""
	case engine.cache():
		svc.Secrets["VALKEY_PASSWORD"] = chaosSecret
		p.Retention = database.ReplicaBacklogBytes
		app.Command = []string{"valkey-server", "--requirepass", chaosPassword, "--appendonly", "yes"}
		app.Command = database.ReplicaPrimaryCommand(p, app.Command, false)
	default:
		svc.Secrets["MYSQL_ROOT_PASSWORD"] = chaosSecret
		app.Env["MYSQL_ROOT_HOST"] = "%"
		p.SourceServerId, p.Retention, p.BinlogSizeLimit = 17, database.ReplicaBinlogSeconds, database.ReplicaBinlogBytes
		app.Command = database.ReplicaPrimaryCommand(p, nil, false)
	}
	if _, err := dc.CreateVolume(ctx, &docker.VolumeCreate{Name: p.PrimaryVolume, Labels: map[string]string{docker.LabelProject: project}}); err != nil {
		t.Fatal(err)
	}
	if err := c.runService(ctx, dc, chaosPrimary, svc); err != nil {
		t.Fatal(err)
	}
	s.probe, err = dc.CreateContainer(ctx, docker.ScopedName(project, "client"), &docker.CreateRequest{
		Config:           docker.Config{Image: engine.image, Entrypoint: []string{"sleep"}, Cmd: []string{"infinity"}, Labels: map[string]string{docker.LabelProject: project}},
		HostConfig:       docker.HostConfig{NetworkMode: c.Bridge},
		NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{c.Bridge: {}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dc.StartContainer(ctx, s.probe); err != nil {
		t.Fatal(err)
	}
	s.wait("primary answers TCP from another container", time.Minute, func() bool {
		_, err := s.query(ctx, p.PrimaryAddress, engine.readyQuery())
		return err == nil
	})
	if _, err := s.query(ctx, p.PrimaryAddress, engine.initQuery()); err != nil {
		t.Fatal(err)
	}

	p.PrimaryContainer = ""
	src := s.call(chaosPrimary, p, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY)
	p.PrimaryContainer, p.PrimaryAddress, p.Port, p.Major = src.GetContainer(), src.GetAddress(), src.GetPort(), src.GetMajor()
	p.PrimaryVolume, p.PrimaryVolumeCreated = src.GetPrimaryVolume(), src.GetPrimaryVolumeCreated()
	p.WalLimitMib, p.ReviewedWalCapMib = src.GetWalLimitMib(), src.CurrentRetention
	prep := s.call(chaosReplica, p, agentv1.PostgresReplicaCall_OPERATION_PREPARE)
	p.ReplicaAddress = prep.GetAddress()
	authorize := agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE
	if engine.postgres() {
		authorize = agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED
	}
	s.call(chaosPrimary, p, authorize)
	s.call(chaosReplica, p, agentv1.PostgresReplicaCall_OPERATION_SEED)
	if database.ReplicaSQL(engine.kind) {
		s.call(chaosPrimary, p, agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED)
	}
	s.wait("standby is streaming and answers over TCP", time.Minute, func() bool {
		status, err := s.tryCall(chaosReplica, p, agentv1.PostgresReplicaCall_OPERATION_STATUS)
		if err != nil || !status.GetInRecovery() || status.GetState() != "streaming" {
			return false
		}
		_, err = s.query(ctx, p.ReplicaAddress, engine.readyQuery())
		return err == nil
	})

	fixture.now = time.Now
	mode := spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC
	if synchronous {
		mode = spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC
	}
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, Mode: mode, WaitSeconds: 45, MaxLagSeconds: chaosLagSeconds, MaxLagBytes: chaosLagBytes}
	p.AutomaticFailover, p.Synchronous, p.FailoverGeneration = true, synchronous, 1
	p.FailoverLeaseKey = make([]byte, 32)
	if _, err := rand.Read(p.FailoverLeaseKey); err != nil {
		t.Fatal(err)
	}
	fixture.save(t, "project", "org_1", "shop", "prj_shop", &spec.Project{DisplayName: "Chaos"}, "")
	fixture.save(t, "environment", "prj_shop", "production", c.Scope, &spec.Environment{DisplayName: "Chaos"}, "")
	fixture.save(t, string(variable.SecretKind), c.Scope, chaosSecret, "sec_password", &spec.Secret{Value: chaosPassword}, "")
	fixture.save(t, "volume", c.Scope, volumeName, "vol_primary", &spec.Volume{Driver: "local"}, chaosPrimary)
	// Keep an ordinary placement in the environment on the original primary so
	// it remains a candidate for the reviewed rebuild after the database moves.
	fixture.save(t, "network", c.Scope, "rebuild", "net_rebuild", &spec.Network{Driver: "bridge"}, chaosPrimary)
	fixture.save(t, "service", c.Scope, "db", chaosDatabase, svc, chaosPrimary)
	fixture.save(t, string(pgreplica.Kind), c.Scope, "dbr_1", "dbr_1", p, chaosReplica)
	s.stage("arm the real lease managers")
	s.controlRPC("/arm", p, nil)
	s.beginEvidence()
	s.wait("armed primary commits, standby rejects writes, and C sees a peer grant", time.Minute, func() bool {
		o := s.observation()
		return o.Decision.Streaming && o.Decision.GrantAgeMS >= 0 && o.Decision.WitnessAgeMS >= 0 && o.Decision.PeerGrantAgeMS >= 0 &&
			o.Leases[chaosPrimary].Valid && o.LastAcknowledged[p.PrimaryAddress] > 0 &&
			(!synchronous || (o.Decision.Sync && len(o.ConfirmedAcknowledgements) >= 3))
	})
	// Make sure the initial probe did not treat an auth or routing error as
	// proof that the standby is read-only.
	_, err = s.query(ctx, p.ReplicaAddress, engine.writeQuery(-1))
	if err == nil || !chaosReadOnly(err) {
		t.Fatalf("initial standby TCP write must explicitly be refused as read-only: %v", err)
	}
	// The production startup hold runs concurrently with seeding and probing.
	s.wait("production control-plane startup hold", time.Minute, func() bool {
		return time.Since(controlStarted) >= 62*time.Second
	})
	return s
}

func chaosReadOnly(err error) bool {
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "read-only") || strings.Contains(lower, "read only") || strings.Contains(lower, "readonly")
}

func (s *chaosStand) cleanupDocker(network string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	containers, err := s.docker.ListContainers(ctx, map[string][]string{"network": {network}})
	if err != nil {
		s.t.Errorf("list chaos bridge containers: %v", err)
	}
	remove := func(id string) {
		_ = s.docker.UnpauseContainer(ctx, id)
		if err := s.docker.RemoveOneOff(ctx, id); err != nil && !docker.IsNotFound(err) {
			s.t.Errorf("remove chaos database container: %v", err)
		}
	}
	for i := range containers {
		remove(containers[i].ID)
	}
	for _, role := range []string{chaosPrimary, chaosReplica} {
		remove(docker.ScopedName(s.project, "db-"+role))
	}
	if s.replica != nil {
		remove(s.replica.GetSlot())
	}
	volumes, err := s.docker.ListVolumes(ctx, docker.LabelProject)
	if err != nil {
		s.t.Errorf("list chaos volumes: %v", err)
	}
	for _, volume := range volumes {
		if volume.Labels[docker.LabelProject] == s.project {
			_ = s.docker.RemoveVolume(ctx, volume.Name)
		}
	}
	if err := s.docker.RemoveNetwork(ctx, network); err != nil && !docker.IsNotFound(err) {
		s.t.Errorf("remove chaos bridge: %v", err)
	}
}

func (s *chaosStand) query(ctx context.Context, address, query string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := []string{"timeout", "4s"}
	switch {
	case s.engine.postgres():
		args = append(args, "env", "PGPASSWORD="+chaosPassword, "PGCONNECT_TIMEOUT=2", "psql", "-h", address, "-XqAt", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres", "-c", query)
	case s.engine.cache():
		args = append(args, "sh", "-ceu", `export REDISCLI_AUTH=$2; printf '%s\n' "$3" | valkey-cli -h "$1" --raw -e`, "probe", address, chaosPassword, query)
	default:
		args = append(args, "env", "MYSQL_PWD="+chaosPassword, "mysql", "-h", address, "-uroot", "-N", "-B", "--raw", "--connect-timeout=2", "-e", query)
	}
	var stdout, stderr bytes.Buffer
	code, err := s.docker.Exec(ctx, s.probe, args, docker.Streams{Stdout: &stdout, Stderr: &stderr})
	// mysql 8.4 and the cache CLI may return server errors on stdout.
	out := strings.TrimSpace(stdout.String())
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, fmt.Errorf("exit %d: %s", code, strings.TrimSpace(stderr.String()+" "+out))
	}
	if s.engine.cache() && strings.HasPrefix(query, "SET ") && out != "OK" {
		return out, fmt.Errorf("SET returned %q", out)
	}
	if s.engine.postgres() && strings.Contains(stderr.String(), "WARNING") {
		return out, errors.New(strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (s *chaosStand) tryCall(role string, p *spec.PostgresReplica, op replicaOperation) (*agentv1.PostgresReplicaResult, error) {
	ctx, cancel := context.WithTimeout(s.t.Context(), 80*time.Second)
	defer cancel()
	res := &agentv1.PostgresReplicaResult{}
	err := chaosRPC(ctx, s.client, s.config.Peers[role], "/replica", &agentv1.PostgresReplicaCall{
		Scope: s.config.Scope, Replica: p, Operation: op, ReplicaAddress: p.GetReplicaAddress(), ReportFailoverPosition: true,
	}, res)
	return res, err
}

func (s *chaosStand) call(role string, p *spec.PostgresReplica, op replicaOperation) *agentv1.PostgresReplicaResult {
	s.t.Helper()
	res, err := s.tryCall(role, p, op)
	if err != nil {
		s.t.Fatalf("%s %s: %v", role, op, err)
	}
	return res
}

func (s *chaosStand) controlRPC(path string, in, out proto.Message) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 20*time.Second)
	defer cancel()
	if err := chaosRPC(ctx, s.client, s.config.Peers[chaosControl], path, in, out); err != nil {
		s.t.Fatalf("control plane %s: %v", path, err)
	}
}

func (s *chaosStand) restart(role string) {
	s.t.Helper()
	s.actors[role] = s.config.start(s.t, role)
	s.wait(role+" starts", 10*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(s.t.Context(), 300*time.Millisecond)
		defer cancel()
		_, err := chaosRequest(ctx, s.client, s.config.Peers[role], "/health", nil)
		return err == nil
	})
}

func (s *chaosStand) kill(role string) {
	s.t.Helper()
	if err := s.actors[role].kill(); err != nil {
		s.t.Fatalf("SIGKILL %s: %v", role, err)
	}
	s.event("killed", role)
}

func (s *chaosStand) wait(label string, limit time.Duration, check func() bool) {
	s.t.Helper()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		o := s.observation()
		if len(o.Overlap) > 0 {
			s.t.Fatalf("two database copies acknowledged writes in the same probe: %+v", o.Overlap)
		}
		if check() {
			return
		}
		select {
		case <-s.t.Context().Done():
			s.t.Fatal(s.t.Context().Err())
		case <-deadline.C:
			s.t.Fatalf("timed out waiting for %s; stage=%s decision=%+v probes=%+v changes=%+v alerts=%+v",
				label, o.Stage, o.Decision, o.Probe, o.Changes, o.Alerts)
		case <-tick.C:
		}
	}
}

func (s *chaosStand) observation() chaosEvidence {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snapshot
	snapshot.LastAcknowledged = maps.Clone(snapshot.LastAcknowledged)
	snapshot.ConfirmedAcknowledgements = slices.Clone(snapshot.ConfirmedAcknowledgements)
	return snapshot
}

func (s *chaosStand) event(kind string, value any) {
	_ = json.NewEncoder(s.timeline).Encode(map[string]any{"at": time.Now().UTC(), "elapsed_ms": time.Since(s.started).Milliseconds(), kind: value})
}

func (s *chaosStand) stage(stage string) {
	s.t.Log(stage)
	s.mu.Lock()
	s.snapshot.Stage = stage
	s.mu.Unlock()
	s.event("stage", stage)
}

func (s *chaosStand) beginEvidence() {
	ctx, cancel := context.WithCancel(s.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.writeContinuously(ctx)
	}()
	s.t.Cleanup(func() {
		cancel()
		<-done
		if o := s.observation(); len(o.Overlap) > 0 {
			s.t.Errorf("two writable copies: %+v", o.Overlap)
		}
	})
}

func (s *chaosStand) writeContinuously(ctx context.Context) {
	var n int64
	for ctx.Err() == nil {
		sample := s.observation()
		decision := chaosCoordinatorState{}
		leases := map[string]chaosLeaseState{}
		var data sync.WaitGroup
		data.Go(func() { s.readJSON(ctx, chaosControl, "/decision", &decision) })
		var p, r chaosLeaseState
		data.Go(func() { s.readJSON(ctx, chaosPrimary, "/lease", &p) })
		data.Go(func() { s.readJSON(ctx, chaosReplica, "/lease", &r) })
		addresses := s.copyAddresses(ctx)
		writes := make([]chaosWrite, len(addresses))
		for i, ip := range addresses {
			n++
			writes[i] = chaosWrite{Address: ip, ID: n}
			data.Go(func() {
				_, err := s.query(ctx, ip, s.engine.writeQuery(writes[i].ID))
				writes[i].OK = err == nil
				if err != nil {
					writes[i].Error = err.Error()
				}
			})
		}
		changes, openAlerts := s.durableEvidence(ctx)
		data.Wait()
		leases[chaosPrimary], leases[chaosReplica] = p, r
		var succeeded []chaosWrite
		s.mu.Lock()
		for _, write := range writes {
			if !write.OK {
				continue
			}
			succeeded = append(succeeded, write)
			s.snapshot.LastAcknowledged[write.Address] = write.ID
			if write.Address == s.replica.PrimaryAddress && s.syncMode && sample.Decision.Sync {
				s.snapshot.ConfirmedAcknowledgements = append(s.snapshot.ConfirmedAcknowledgements, write.ID)
			}
		}
		if len(succeeded) > 1 {
			s.snapshot.Overlap = succeeded
		}
		s.snapshot.Decision, s.snapshot.Leases, s.snapshot.Probe = decision, leases, writes
		s.snapshot.Changes, s.snapshot.Alerts = changes, openAlerts
		s.mu.Unlock()
		s.event("sample", map[string]any{"writes": writes, "decision": decision, "leases": leases, "changes": changes, "alerts": openAlerts})
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (s *chaosStand) copyAddresses(ctx context.Context) []string {
	// The fixed addresses are probed even while an old container is stopped or
	// missing. Find a rebuilt standby on its newly assigned address too.
	p := s.replica
	addrs := []string{p.PrimaryAddress, p.ReplicaAddress}
	containers, err := s.docker.ListContainers(ctx, map[string][]string{"network": {s.config.Bridge}})
	if err != nil {
		return addrs
	}
	additional := map[string]bool{p.PrimaryAddress: true, p.ReplicaAddress: true}
	for i := range containers {
		row := &containers[i]
		if row.ID == s.probe {
			continue
		}
		c, err := s.docker.InspectContainer(ctx, row.ID)
		if err != nil {
			continue
		}
		if ep := c.NetworkSettings.Networks[s.config.Bridge]; ep != nil && ep.IPAddress != "" && !additional[ep.IPAddress] {
			addrs = append(addrs, ep.IPAddress)
			additional[ep.IPAddress] = true
		}
	}
	return addrs
}

func (s *chaosStand) readJSON(ctx context.Context, role, path string, out any) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	b, err := chaosRequest(ctx, s.client, s.config.Peers[role], path, nil)
	return err == nil && json.Unmarshal(b, out) == nil
}

func (s *chaosStand) durableEvidence(ctx context.Context) ([]chaosChange, []chaosAlert) {
	var changes []chaosChange
	var openAlerts []chaosAlert
	_ = s.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListChanges(ctx, store.ChangePage{}, 15)
		if err != nil {
			return err
		}
		for i := range rows {
			c := &rows[i]
			if c.Summary != "Replica fixture" {
				changes = append(changes, chaosChange{c.ID, c.State, c.Summary, c.Error, isAutoFailoverChange(*c)})
			}
		}
		for _, key := range []string{"failover-held:", "failover-completed:", "failover-sync-stalled:"} {
			a, err := tx.OpenAlertFor(ctx, store.DatabaseFailoverAlertRule, key+chaosDatabase)
			if err == nil {
				var facts alerts.Facts
				_ = json.Unmarshal([]byte(a.Facts), &facts)
				openAlerts = append(openAlerts, chaosAlert{a.Title, a.Detail, facts.Variant, a.SubjectID, a.Severity})
			}
		}
		return nil
	})
	return changes, openAlerts
}

func (s *chaosStand) nft(script string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nft: %w: %s", err, out)
	}
	return nil
}

func (s *chaosStand) clearFaults() {
	_ = s.nft(s.faultReset())
}

func (s *chaosStand) faultReset() string {
	return fmt.Sprintf("table inet %s {}\ndelete table inet %s\ntable bridge %s {}\ndelete table bridge %s\n", s.table, s.table, s.table, s.table)
}

func (s *chaosStand) links(cp, cr, pr bool) {
	s.t.Helper()
	var b strings.Builder
	b.WriteString(s.faultReset())
	fmt.Fprintf(&b, "add table inet %s\nadd chain inet %s cut { type filter hook output priority -10; }\n", s.table, s.table)
	fmt.Fprintf(&b, "add table bridge %s\nadd chain bridge %s cut { type filter hook forward priority -10; }\n", s.table, s.table)
	cut := func(a, c string) {
		fmt.Fprintf(&b, "add rule inet %s cut ip saddr %s ip daddr %s drop\n", s.table, s.config.ip(a), s.config.ip(c))
		fmt.Fprintf(&b, "add rule inet %s cut ip saddr %s ip daddr %s drop\n", s.table, s.config.ip(c), s.config.ip(a))
	}
	if !cp {
		cut(chaosControl, chaosPrimary)
	}
	if !cr {
		cut(chaosControl, chaosReplica)
	}
	if !pr {
		cut(chaosPrimary, chaosReplica)
		p, r := s.replica.PrimaryAddress, s.replica.ReplicaAddress
		fmt.Fprintf(&b, "add rule bridge %s cut ip saddr %s ip daddr %s drop\n", s.table, p, r)
		fmt.Fprintf(&b, "add rule bridge %s cut ip saddr %s ip daddr %s drop\n", s.table, r, p)
	}
	if err := s.nft(b.String()); err != nil {
		s.t.Fatal(err)
	}
	s.event("links", map[string]bool{"control_primary": cp, "control_replica": cr, "primary_replica": pr})
}

func (s *chaosStand) armGate(role, point string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.config.Dir, role+"-"+point+".arm"), nil, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *chaosStand) awaitGate(role, point string, within time.Duration) {
	s.t.Helper()
	gate := filepath.Join(s.config.Dir, role+"-"+point)
	s.wait(role+" reaches "+point, within, func() bool {
		_, err := os.Stat(gate + ".hit")
		return err == nil
	})
	if err := os.Remove(gate + ".arm"); err != nil {
		s.t.Fatal(err)
	}
	s.event("gate", role+" "+point)
}

func (s *chaosStand) readLagBound() (store.DatabaseFailoverState, error) {
	var row store.DatabaseFailoverState
	err := s.db.View(s.t.Context(), func(tx *store.Tx) error {
		var err error
		row, err = tx.GetDatabaseFailoverState(s.t.Context(), chaosDatabase)
		return err
	})
	return row, err
}

func (s *chaosStand) checkSyncACKs() {
	s.t.Helper()
	if !s.syncMode {
		return
	}
	acks := s.observation().ConfirmedAcknowledgements
	if len(acks) < 3 {
		s.t.Fatal("no confirmed synchronous writer workload")
	}
	ids := make([]string, len(acks))
	for i, ack := range acks {
		ids[i] = strconv.FormatInt(ack, 10)
	}
	q := "SELECT n FROM chaos_writes WHERE n IN (" + strings.Join(ids, ",") + ") ORDER BY n"
	got, err := s.query(s.t.Context(), s.replica.ReplicaAddress, q)
	if err != nil || got != strings.Join(ids, "\n") {
		s.t.Fatalf("new primary lost acknowledged synchronous commits: got %q, want %v, error %v", got, acks, err)
	}
	s.event("sync_acknowledgements_survived", acks)
}
