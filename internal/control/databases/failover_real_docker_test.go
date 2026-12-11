// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

type realDockerNoopAgent struct{}

func (realDockerNoopAgent) Plan(_ context.Context, desired []resource.Desired) ([]resource.Step, error) {
	steps := make([]resource.Step, len(desired))
	for i := range desired {
		steps[i] = resource.Step{Ref: desired[i].Ref, Action: resource.ActionNone}
	}
	return steps, nil
}

func (realDockerNoopAgent) Apply(_ context.Context, _ resource.Step, _ proto.Message) error {
	return nil
}

func (realDockerNoopAgent) Observe(_ context.Context, refs []resource.Ref) ([]proto.Message, error) {
	return make([]proto.Message, len(refs)), nil
}

type realDockerAgents struct {
	up map[string]bool
}

func (a realDockerAgents) Agent(server string) (resource.Agent, bool) {
	if !a.up[server] {
		return nil, false
	}
	return realDockerNoopAgent{}, true
}

func wireRealRevisionEngine(t *testing.T, f *replicaFixture) *revision.Engine {
	t.Helper()
	if err := f.store.Revise(t.Context(), func(tx *store.RevisionTx) error {
		if _, err := tx.Organization(t.Context()); err == nil {
			return nil
		}
		return tx.CreateOrganization(t.Context(), store.Organization{ID: "org_1", Name: "default", CreatedAt: f.now()})
	}); err != nil {
		t.Fatalf("create organization for real revision engine: %v", err)
	}
	kinds := resource.NewRegistry(scope.ProjectType{}, scope.EnvironmentType{}, pgreplica.Type{}, &service.Driver{}, &volume.Driver{}, &database.UserDriver{}, &database.LogicalDriver{}, variable.Type{}, variable.SecretType{})
	eng := revision.New(f.store, kinds, realDockerAgents{up: f.up}, f.keeper.(*secrets.Keeper), slog.New(slog.DiscardHandler))
	eng.ManagePostgresReplicas(f.applyReplica, f.checkPromotion)
	eng.PostgresSyncStallWith(f.checkPostgresSyncStall)
	f.replicaEngine = eng
	return eng
}

const realDockerPostgresImage = "postgres:17.11@sha256:748a18a54d3842d43bc156f0840d78029b8d349e0feca98c12b9c4ce3404a6b3"

// TestCoordinatorAutomaticFailoverOnRealDocker drives the real control-plane
// failover coordinator against real PostgreSQL 17 primary and standby
// containers, real ReplicaRuntime OPERATION_STATUS output, and real
// FailoverLeaseManager loops. Specifically, stopping the primary container
// after the standby is over a minute old causes real OPERATION_STATUS to report
// "broken" (dropped pg_stat_wal_receiver), proving H1 and H2 hold end-to-end.
func TestCoordinatorAutomaticFailoverOnRealDocker(t *testing.T) {
	client := dockertest.Real(t)
	standbyClient := dockertest.Real(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	env := id.New(id.Environment)
	project := docker.Project(env)
	bridge := docker.ScopedName(project, "fo-coord")
	dockertest.Cleanup(t, client, project)
	if err := client.PullImage(ctx, realDockerPostgresImage, nil); err != nil {
		t.Fatal(err)
	}
	network, err := client.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge",
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.246.0/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveNetwork(context.Background(), network) })

	address := func(_ context.Context, _ string, c *docker.Container) (string, error) {
		if ip := c.NetworkSettings.Networks[bridge]; ip != nil && ip.IPAddress != "" {
			return ip.IPAddress, nil
		}
		return "", errors.New("no address on coordinator failover bridge")
	}

	psql := func(cid, query string) (string, error) {
		var stdout, stderr bytes.Buffer
		exitCode, err := client.Exec(ctx, cid, []string{
			"sh", "-ceu",
			`PGPASSWORD="${POSTGRES_PASSWORD:-}" PGCONNECT_TIMEOUT=3 exec psql -h 127.0.0.1 -XqAt -U postgres -d postgres -c "$1"`,
			"_", query,
		}, docker.Streams{Stdout: &stdout, Stderr: &stderr})
		if err != nil {
			return "", err
		}
		if exitCode != 0 {
			return "", errors.New(strings.TrimSpace(stderr.String() + " " + stdout.String()))
		}
		return strings.TrimSpace(stdout.String()), nil
	}

	waitFor := func(what string, limit time.Duration, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	// Start real PostgreSQL 17 primary container on the failover bridge.
	oldVolume := docker.ScopedName(project, "primary-data")
	t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), oldVolume) })
	primaryCID, err := client.CreateContainer(ctx, docker.ContainerName(project, "db"), &docker.CreateRequest{
		Config: docker.Config{
			Image: realDockerPostgresImage,
			Env:   []string{"POSTGRES_PASSWORD=fixture-postgres-password"},
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			NetworkMode:   bridge,
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			Mounts:        []docker.Mount{{Type: "volume", Source: oldVolume, Target: "/var/lib/postgresql/data"}},
		},
		NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveContainer(context.Background(), primaryCID, true) })
	if err := client.StartContainer(ctx, primaryCID); err != nil {
		t.Fatal(err)
	}
	waitFor("real primary postgres ready", 45*time.Second, func() bool {
		_, err := psql(primaryCID, "SELECT 1")
		return err == nil
	})
	if _, err := psql(primaryCID, "CREATE TABLE failover_rows (n int); INSERT INTO failover_rows VALUES (10)"); err != nil {
		t.Fatal(err)
	}

	// Build separate real primary and standby agent runtimes + lease managers.
	primaryRT := &database.ReplicaRuntime{
		Client:   client,
		FenceDir: t.TempDir(),
		Address:  address,
		Bridge:   func(context.Context, string) (string, error) { return bridge, nil },
	}
	standbyRT := &database.ReplicaRuntime{
		Client:   standbyClient,
		FenceDir: t.TempDir(),
		Address:  address,
		Bridge:   func(context.Context, string) (string, error) { return bridge, nil },
	}

	udpProbe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	peerPort := uint16(udpProbe.LocalAddr().(*net.UDPAddr).Port)
	_ = udpProbe.Close()

	primaryMgr, err := database.NewFailoverLeaseManager(t.TempDir(), primaryRT)
	if err != nil {
		t.Fatal(err)
	}
	primaryMgr.LocalMeshAddr = func() string { return "127.0.0.1" }
	primaryMgr.UDPPort = peerPort
	primaryMgr.RenewInterval = 1 * time.Second
	primaryMgr.SuperviseInterval = 1 * time.Second
	primaryRT.Leases = primaryMgr
	primaryRT.InstallFence()

	standbyMgr, err := database.NewFailoverLeaseManager(t.TempDir(), standbyRT)
	if err != nil {
		t.Fatal(err)
	}
	standbyMgr.LocalMeshAddr = func() string { return "127.0.0.1" }
	standbyMgr.UDPPort = peerPort
	standbyMgr.WitnessStatusEvery = 1 * time.Second
	standbyRT.Leases = standbyMgr

	// Inspect primary, seed real streaming standby container.
	repSpec := &spec.PostgresReplica{
		DatabaseId:    "svc_database",
		Service:       "db",
		PrimaryServer: "srv_primary",
		Server:        "srv_standby",
		Image:         realDockerPostgresImage,
		FirstUser:     "postgres",
		Password:      strings.Repeat("k", 32),
		Slot:          "dw_rep_222222222222222222222222",
	}
	src, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY,
	})
	if err != nil {
		t.Fatal(err)
	}
	repSpec.PrimaryContainer = src.GetContainer()
	repSpec.PrimaryAddress = src.GetAddress()
	repSpec.Port = src.GetPort()
	repSpec.Major = src.GetMajor()
	repSpec.PrimaryVolume = src.GetPrimaryVolume()
	repSpec.WalLimitMib = src.GetWalLimitMib()
	repSpec.ReviewedWalCapMib = src.CurrentRetention

	standbyVol := docker.ScopedName(project, repSpec.GetSlot())
	t.Cleanup(func() {
		_ = client.RemoveContainer(context.Background(), repSpec.GetSlot(), true)
		_ = client.RemoveVolume(context.Background(), standbyVol)
	})
	prep, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_PREPARE,
	})
	if err != nil {
		t.Fatal(err)
	}
	standbyCID := prep.GetContainer()
	repSpec.ReplicaAddress = prep.GetAddress()
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, ReplicaAddress: prep.GetAddress(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_SEED,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor("real standby streaming", 45*time.Second, func() bool {
		st, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_STATUS,
		})
		return err == nil && st.GetState() == "streaming" && st.GetInRecovery() && st.GetReceivedLsn() != ""
	})
	standbyInspect, err := client.InspectContainer(ctx, standbyCID)
	if err != nil {
		t.Fatal(err)
	}
	standbyStartedAt := standbyInspect.State.StartedAt

	// Arm real failover leases on standby and primary, and wire the real
	// control-plane Handler + coordinator against both agents.
	leaseKey := make([]byte, 32)
	if _, err := rand.Read(leaseKey); err != nil {
		t.Fatal(err)
	}
	repSpec.AutomaticFailover = true
	repSpec.FailoverGeneration = 1
	repSpec.FailoverLeaseKey = leaseKey

	f := newReplicaFixture(t, store.SQLite)
	f.FailoverWith(func() string { return "srv_other" }, func() {})
	f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{
			Servers: []*v1.ServerMesh{
				{ServerId: "srv_other", Name: "ctrl-1", Address: "10.111.255.1/32"},
				{
					ServerId: "srv_primary", Name: "db-1", Address: "10.111.255.2/32",
					Peers: []*v1.ServerMeshPeer{
						{ServerId: "srv_standby", Name: "db-2", Running: true, Path: "direct"},
					},
				},
				{
					ServerId: "srv_standby", Name: "db-2", Address: "10.111.255.3/32",
					Peers: []*v1.ServerMeshPeer{
						{ServerId: "srv_primary", Name: "db-1", Running: true, Path: "direct"},
					},
				},
			},
		}, nil
	}
	f.failover.startedAt = f.failover.nowMono().Add(-120 * time.Second)

	svc := fixturePrimary()
	svc.GetApp().Image = realDockerPostgresImage
	svc.GetApp().Mounts[0].Source = &spec.Mount_Volume{Volume: oldVolume}
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
		WaitSeconds:   45,
		MaxLagSeconds: 30,
	}
	f.save(t, "project", "org_1", "shop", "prj_shop", &spec.Project{DisplayName: "Shop"}, "")
	f.save(t, "environment", "prj_shop", "production", env, &spec.Environment{DisplayName: "Production"}, "")
	f.save(t, "volume", env, oldVolume, "vol_primary", &spec.Volume{}, "srv_primary")
	f.save(t, "service", env, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), env, "dbr_1", "dbr_1", repSpec, "srv_standby")

	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch server {
		case "srv_primary":
			return primaryRT.Call(ctx, call)
		case "srv_standby":
			return standbyRT.Call(ctx, call)
		default:
			return nil, errors.New("unknown server " + server)
		}
	}

	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby", Generation: 1, LeaseKey: leaseKey, PeerMeshIp: "127.0.0.1",
	}); err != nil {
		t.Fatalf("arm standby lease: %v", err)
	}
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: leaseKey, PeerMeshIp: "127.0.0.1",
	}); err != nil {
		t.Fatalf("arm primary lease: %v", err)
	}

	var pToCUp atomic.Bool
	pToCUp.Store(true)
	detachP := primaryMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		if !pToCUp.Load() {
			return errors.New("C-P link down")
		}
		if renew := req.GetDatabaseLeaseRenew(); renew != nil {
			reply := f.HandleLeaseRenew(ctx, "srv_primary", renew)
			if reply != nil {
				primaryMgr.HandleControlReply(ctx, reply)
			}
		}
		return nil
	})
	defer detachP()

	detachR := standbyMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		if witness := req.GetDatabaseWitnessReport(); witness != nil {
			f.HandleWitnessReport(ctx, "srv_standby", witness)
		}
		return nil
	})
	defer detachR()

	primaryCtx, cancelPrimary := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		primaryMgr.Run(primaryCtx)
	}()
	go func() {
		defer wg.Done()
		standbyMgr.Run(ctx)
	}()
	t.Cleanup(func() {
		cancelPrimary()
		cancel()
		wg.Wait()
	})

	// Wait until C has received both primary WAL flush telemetry and streaming witness.
	waitFor("C observes primary WAL telemetry and streaming witness", 20*time.Second, func() bool {
		f.failover.mu.Lock()
		defer f.failover.mu.Unlock()
		st := f.failover.dbs["svc_database"]
		return st != nil && st.lastPrimaryFlushLSN != "" && st.hasStreamingSample && st.lastReceivedLSN != ""
	})

	// 1. Control-plane outage (C-P cut alone): P keeps renewing via UDP with R
	// and stays writable; coordinator pauses and never promotes.
	pToCUp.Store(false)
	f.up["srv_primary"] = false
	if _, err := psql(primaryCID, "INSERT INTO failover_rows VALUES (20)"); err != nil {
		t.Fatalf("primary must stay writable during C-P outage: %v", err)
	}
	time.Sleep(3 * time.Second)
	f.stepFailoverCoordinator(ctx)
	if len(f.plans.started) != 0 {
		t.Fatalf("C-P outage alone must never promote, started=%v", f.plans.started)
	}

	// Reconnect C-P and wait for row 20 to replicate and fresh WAL LSN to land on C.
	pToCUp.Store(true)
	f.up["srv_primary"] = true
	waitFor("row 20 replicated and C sees fresh WAL telemetry", 20*time.Second, func() bool {
		got, err := psql(standbyCID, "SELECT sum(n) FROM failover_rows")
		if err != nil || got != "30" {
			return false
		}
		f.stepFailoverCoordinator(ctx)
		listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		return err == nil && listed.Msg.GetFailover().GetState() == "armed"
	})

	// Wait until the standby container is over 62 s old so stopping the primary
	// makes real replica.go status return State="broken" (the exact H1 trigger).
	if waitMore := time.Until(standbyStartedAt.Add(62 * time.Second)); waitMore > 0 {
		t.Logf("waiting %v so standby container crosses 60 s age threshold for real 'broken' status", waitMore.Round(time.Second))
		time.Sleep(waitMore)
	}

	// Wire Start to actually execute promoteReplicaFrom (calling real OPERATION_PROMOTE).
	var startMu sync.Mutex
	var startErr error
	f.plans.onStart = func(ctx context.Context, _ string, _ revision.By) error {
		var nextRep *spec.PostgresReplica
		for _, ed := range f.plans.Edits {
			if r, ok := ed.Spec.(*spec.PostgresReplica); ok {
				nextRep = r
				break
			}
		}
		if nextRep == nil {
			err := errors.New("automatic failover plan missing PostgresReplica edit")
			startMu.Lock()
			startErr = err
			startMu.Unlock()
			return err
		}
		_, err := f.promoteReplicaFrom(ctx, env, repSpec, nextRep)
		startMu.Lock()
		startErr = err
		startMu.Unlock()
		return err
	}

	// 2. Kill primary server (stop primary agent lease renewals + stop real primary container).
	pToCUp.Store(false)
	f.up["srv_primary"] = false
	cancelPrimary()
	if err := client.StopContainer(ctx, primaryCID, 5*time.Second); err != nil {
		t.Fatalf("stop real primary container: %v", err)
	}

	// Confirm real standby OPERATION_STATUS now reports "broken" with InRecovery=true!
	waitFor("real standby reports broken after primary stops", 20*time.Second, func() bool {
		st, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_STATUS,
		})
		return err == nil && st.GetState() == "broken" && st.GetInRecovery() && st.GetReceivedLsn() != ""
	})

	// Step the real coordinator until automatic failover finishes countdown + 35 s barrier and promotes!
	waitFor("real coordinator automatically promotes broken-walreceiver standby", 90*time.Second, func() bool {
		f.stepFailoverCoordinator(ctx)
		return len(f.plans.started) > 0
	})
	startMu.Lock()
	gotStartErr := startErr
	startMu.Unlock()
	if gotStartErr != nil {
		t.Fatalf("promoteReplicaFrom failed during real automatic failover: %v", gotStartErr)
	}

	// OPERATION_PROMOTE promotes PostgreSQL and stops/removes the standby container
	// so the managed primary container can mount the promoted volume.
	if _, err := standbyClient.InspectContainer(ctx, standbyCID); !docker.IsNotFound(err) {
		t.Fatalf("expected standby container removed after OPERATION_PROMOTE, inspect err=%v", err)
	}
	promotedCID, err := standbyClient.CreateContainer(ctx, docker.ScopedName(project, "db-promoted"), &docker.CreateRequest{
		Config: docker.Config{
			Image: realDockerPostgresImage,
			Env: []string{
				"POSTGRES_PASSWORD=fixture-postgres-password",
				"PGDATA=/var/lib/postgresql/data/dockwell-data",
			},
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			NetworkMode:   bridge,
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			Mounts:        []docker.Mount{{Type: "volume", Source: standbyVol, Target: "/var/lib/postgresql/data"}},
		},
		NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {}}},
	})
	if err != nil {
		t.Fatalf("create promoted primary container: %v", err)
	}
	t.Cleanup(func() { _ = standbyClient.RemoveContainer(context.Background(), promotedCID, true) })
	if err := standbyClient.StartContainer(ctx, promotedCID); err != nil {
		t.Fatalf("start promoted primary container: %v", err)
	}

	// Confirm the promoted real PostgreSQL 17 primary exited recovery and accepts writes!
	waitFor("promoted real PostgreSQL primary accepts writes", 45*time.Second, func() bool {
		inRec, err := psql(promotedCID, "SELECT pg_is_in_recovery()")
		if err != nil || inRec != "f" {
			return false
		}
		_, err = psql(promotedCID, "INSERT INTO failover_rows VALUES (30)")
		return err == nil
	})
	if sum, err := psql(promotedCID, "SELECT sum(n) FROM failover_rows"); err != nil || sum != "60" {
		t.Fatalf("promoted real primary sum(n) = %q (err=%v), want 60", sum, err)
	}

	// Returning old primary trying to renew gen 1 must be explicitly revoked!
	rev := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte{9, 8, 7, 6},
	})
	if rev.GetGranted() || !rev.GetRevoked() {
		t.Fatalf("expected gen 1 renewal revoked after real failover, got %+v", rev)
	}
}

// TestSynchronousAutomaticFailoverZeroLossOnRealDocker verifies Slice 2 on real
// PostgreSQL 17 containers: arming synchronous mode sets synchronous_standby_names
// and synchronous_commit live, 20 acknowledged commits suffer zero write loss
// across an abrupt primary kill + automatic failover (even when reported lag is
// stale/high), and promotion resets synchronous_standby_names so the promoted
// primary immediately accepts new writes.
func TestSynchronousAutomaticFailoverZeroLossOnRealDocker(t *testing.T) {
	client := dockertest.Real(t)
	standbyClient := dockertest.Real(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	env := id.New(id.Environment)
	project := docker.Project(env)
	bridge := docker.ScopedName(project, "fo-sync-zero")
	dockertest.Cleanup(t, client, project)
	if err := client.PullImage(ctx, realDockerPostgresImage, nil); err != nil {
		t.Fatal(err)
	}
	network, err := client.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge",
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.246.64/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveNetwork(context.Background(), network) })

	address := func(_ context.Context, _ string, c *docker.Container) (string, error) {
		if ip := c.NetworkSettings.Networks[bridge]; ip != nil && ip.IPAddress != "" {
			return ip.IPAddress, nil
		}
		return "", errors.New("no address on sync zero-loss bridge")
	}
	psql := func(cid, query string) (string, error) {
		var stdout, stderr bytes.Buffer
		exitCode, err := client.Exec(ctx, cid, []string{
			"sh", "-ceu",
			`PGPASSWORD="${POSTGRES_PASSWORD:-}" PGCONNECT_TIMEOUT=3 exec psql -h 127.0.0.1 -XqAt -U postgres -d postgres -c "$1"`,
			"_", query,
		}, docker.Streams{Stdout: &stdout, Stderr: &stderr})
		if err != nil {
			return "", err
		}
		if exitCode != 0 {
			return "", errors.New(strings.TrimSpace(stderr.String() + " " + stdout.String()))
		}
		return strings.TrimSpace(stdout.String()), nil
	}
	waitFor := func(what string, limit time.Duration, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	oldVolume := docker.ScopedName(project, "primary-data")
	t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), oldVolume) })
	primaryCID, err := client.CreateContainer(ctx, docker.ContainerName(project, "db"), &docker.CreateRequest{
		Config: docker.Config{
			Image: realDockerPostgresImage,
			Env:   []string{"POSTGRES_PASSWORD=fixture-postgres-password"},
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			NetworkMode:   bridge,
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			Mounts:        []docker.Mount{{Type: "volume", Source: oldVolume, Target: "/var/lib/postgresql/data"}},
		},
		NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveContainer(context.Background(), primaryCID, true) })
	if err := client.StartContainer(ctx, primaryCID); err != nil {
		t.Fatal(err)
	}
	waitFor("real primary postgres ready", 45*time.Second, func() bool {
		_, err := psql(primaryCID, "SELECT 1")
		return err == nil
	})
	if _, err := psql(primaryCID, "CREATE TABLE sync_rows (n int PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	primaryRT := &database.ReplicaRuntime{
		Client: client, FenceDir: t.TempDir(), Address: address,
		Bridge: func(context.Context, string) (string, error) { return bridge, nil },
	}
	standbyRT := &database.ReplicaRuntime{
		Client: standbyClient, FenceDir: t.TempDir(), Address: address,
		Bridge: func(context.Context, string) (string, error) { return bridge, nil },
	}
	udpProbe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	peerPort := uint16(udpProbe.LocalAddr().(*net.UDPAddr).Port)
	_ = udpProbe.Close()

	primaryMgr, err := database.NewFailoverLeaseManager(t.TempDir(), primaryRT)
	if err != nil {
		t.Fatal(err)
	}
	primaryMgr.LocalMeshAddr = func() string { return "127.0.0.1" }
	primaryMgr.UDPPort = peerPort
	primaryMgr.RenewInterval = 1 * time.Second
	primaryMgr.SuperviseInterval = 1 * time.Second
	primaryMgr.WitnessStatusEvery = 1 * time.Second
	primaryRT.Leases = primaryMgr
	primaryRT.InstallFence()

	standbyMgr, err := database.NewFailoverLeaseManager(t.TempDir(), standbyRT)
	if err != nil {
		t.Fatal(err)
	}
	standbyMgr.LocalMeshAddr = func() string { return "127.0.0.1" }
	standbyMgr.UDPPort = peerPort
	standbyMgr.WitnessStatusEvery = 1 * time.Second
	standbyRT.Leases = standbyMgr

	repSpec := &spec.PostgresReplica{
		DatabaseId:    "svc_database",
		Service:       "db",
		PrimaryServer: "srv_primary",
		Server:        "srv_standby",
		Image:         realDockerPostgresImage,
		FirstUser:     "postgres",
		Password:      strings.Repeat("s", 32),
		Slot:          "dw_rep_333333333333333333333333",
	}
	src, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY,
	})
	if err != nil {
		t.Fatal(err)
	}
	repSpec.PrimaryContainer = src.GetContainer()
	repSpec.PrimaryAddress = src.GetAddress()
	repSpec.Port = src.GetPort()
	repSpec.Major = src.GetMajor()
	repSpec.PrimaryVolume = src.GetPrimaryVolume()
	repSpec.WalLimitMib = src.GetWalLimitMib()
	repSpec.ReviewedWalCapMib = src.CurrentRetention

	standbyVol := docker.ScopedName(project, repSpec.GetSlot())
	t.Cleanup(func() {
		_ = client.RemoveContainer(context.Background(), repSpec.GetSlot(), true)
		_ = client.RemoveVolume(context.Background(), standbyVol)
	})
	prep, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_PREPARE,
	})
	if err != nil {
		t.Fatal(err)
	}
	standbyCID := prep.GetContainer()
	repSpec.ReplicaAddress = prep.GetAddress()
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, ReplicaAddress: prep.GetAddress(),
	}); err != nil {
		t.Fatal(err)
	}
	// S6: enable synchronous_standby_names on db-1 BEFORE seeding db-2 via
	// pg_basebackup so db-2's postgresql.auto.conf actually inherits the setting
	// and post-promotion reset genuinely proves it clears synchronous_standby_names.
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: true,
	}); err != nil {
		t.Fatalf("OPERATION_SET_SYNC(true) before seed: %v", err)
	}
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_SEED,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor("real standby streaming", 45*time.Second, func() bool {
		st, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_STATUS,
		})
		return err == nil && st.GetState() == "streaming" && st.GetInRecovery() && st.GetReceivedLsn() != ""
	})
	// Confirm db-2's postgresql.auto.conf actually carries synchronous_standby_names
	// copied by pg_basebackup so the promotion reset assertion below cannot be vacuous.
	var autoConf bytes.Buffer
	if code, err := standbyClient.Exec(ctx, standbyCID, []string{
		"sh", "-ceu", `grep -F synchronous_standby_names /var/lib/postgresql/data/dockwell-data/postgresql.auto.conf`,
	}, docker.Streams{Stdout: &autoConf}); err != nil || code != 0 || !strings.Contains(autoConf.String(), repSpec.GetSlot()) {
		t.Fatalf("S6: expected seeded standby postgresql.auto.conf to contain %q, got code=%d err=%v out=%q", repSpec.GetSlot(), code, err, autoConf.String())
	}
	waitFor("primary pg_stat_replication confirms sync_state=sync", 30*time.Second, func() bool {
		got, err := psql(primaryCID, fmt.Sprintf("SELECT sync_state FROM pg_stat_replication WHERE application_name = '%s'", repSpec.GetSlot()))
		return err == nil && got == "sync"
	})

	// S6: prove commits truly wait for db-2 in synchronous mode (pausing db-2
	// blocks INSERT on SyncRep, unpausing releases it), and do NOT block in async mode.
	if err := standbyClient.PauseContainer(ctx, standbyCID); err != nil {
		t.Fatalf("pause standby container in sync mode: %v", err)
	}
	syncInsertDone := make(chan error, 1)
	go func() {
		_, err := psql(primaryCID, "INSERT INTO sync_rows VALUES (1)")
		syncInsertDone <- err
	}()
	waitFor("sync commit blocks on SyncRep while standby is paused", 15*time.Second, func() bool {
		got, err := psql(primaryCID, "SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'SyncRep'")
		return err == nil && got != "" && got != "0"
	})
	select {
	case err := <-syncInsertDone:
		t.Fatalf("S6: sync INSERT returned early while standby was paused: %v", err)
	default:
	}
	if err := standbyClient.UnpauseContainer(ctx, standbyCID); err != nil {
		t.Fatalf("unpause standby container in sync mode: %v", err)
	}
	select {
	case err := <-syncInsertDone:
		if err != nil {
			t.Fatalf("S6: sync INSERT failed after unpausing standby: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("S6: sync INSERT did not finish after unpausing standby")
	}

	// Async control check: disabling sync lets commits return immediately while standby is paused.
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: false,
	}); err != nil {
		t.Fatalf("OPERATION_SET_SYNC(false) for async control check: %v", err)
	}
	if err := standbyClient.PauseContainer(ctx, standbyCID); err != nil {
		t.Fatalf("pause standby container in async mode: %v", err)
	}
	asyncCtx, asyncCancel := context.WithTimeout(ctx, 5*time.Second)
	var asyncOut, asyncErr bytes.Buffer
	asyncCode, err := client.Exec(asyncCtx, primaryCID, []string{
		"sh", "-ceu",
		`PGPASSWORD="${POSTGRES_PASSWORD:-}" PGCONNECT_TIMEOUT=3 exec psql -h 127.0.0.1 -XqAt -U postgres -d postgres -c "INSERT INTO sync_rows VALUES (2)"`,
	}, docker.Streams{Stdout: &asyncOut, Stderr: &asyncErr})
	asyncCancel()
	if err != nil || asyncCode != 0 {
		_ = standbyClient.UnpauseContainer(context.Background(), standbyCID)
		t.Fatalf("S6: async INSERT must not block while standby is paused: code=%d err=%v out=%q stderr=%q", asyncCode, err, asyncOut.String(), asyncErr.String())
	}
	if err := standbyClient.UnpauseContainer(ctx, standbyCID); err != nil {
		t.Fatalf("unpause standby container after async check: %v", err)
	}

	leaseKey := make([]byte, 32)
	if _, err := rand.Read(leaseKey); err != nil {
		t.Fatal(err)
	}
	repSpec.AutomaticFailover = true
	repSpec.Synchronous = true
	repSpec.FailoverGeneration = 1
	repSpec.FailoverLeaseKey = leaseKey

	f := newReplicaFixture(t, store.SQLite)
	f.FailoverWith(func() string { return "srv_other" }, func() {})
	f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{
			Servers: []*v1.ServerMesh{
				{ServerId: "srv_other", Name: "ctrl-1", Address: "10.111.255.1/32"},
				{
					ServerId: "srv_primary", Name: "db-1", Address: "10.111.255.2/32",
					Peers: []*v1.ServerMeshPeer{{ServerId: "srv_standby", Name: "db-2", Running: true, Path: "direct"}},
				},
				{
					ServerId: "srv_standby", Name: "db-2", Address: "10.111.255.3/32",
					Peers: []*v1.ServerMeshPeer{{ServerId: "srv_primary", Name: "db-1", Running: true, Path: "direct"}},
				},
			},
		}, nil
	}
	f.failover.startedAt = f.failover.nowMono().Add(-120 * time.Second)

	svc := fixturePrimary()
	svc.GetApp().Image = realDockerPostgresImage
	svc.GetApp().Mounts[0].Source = &spec.Mount_Volume{Volume: oldVolume}
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		WaitSeconds:   45,
		MaxLagSeconds: 5,
	}
	f.save(t, "project", "org_1", "shop", "prj_shop", &spec.Project{DisplayName: "Shop"}, "")
	f.save(t, "environment", "prj_shop", "production", env, &spec.Environment{DisplayName: "Production"}, "")
	f.save(t, "volume", env, oldVolume, "vol_primary", &spec.Volume{}, "srv_primary")
	f.save(t, "service", env, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), env, "dbr_1", "dbr_1", repSpec, "srv_standby")
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch server {
		case "srv_primary":
			return primaryRT.Call(ctx, call)
		case "srv_standby":
			return standbyRT.Call(ctx, call)
		default:
			return nil, errors.New("unknown server " + server)
		}
	}

	// Arm leases with loopback peer address and turn synchronous replication on live.
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby", Generation: 1, LeaseKey: leaseKey, PeerMeshIp: "127.0.0.1",
	}); err != nil {
		t.Fatalf("arm standby lease: %v", err)
	}
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: leaseKey, PeerMeshIp: "127.0.0.1",
	}); err != nil {
		t.Fatalf("arm primary lease: %v", err)
	}
	if _, err := f.failoverSetSyncCall(ctx, "srv_primary", env, repSpec, true); err != nil {
		t.Fatalf("failoverSetSyncCall(true): %v", err)
	}
	if got, err := psql(primaryCID, "SHOW synchronous_standby_names"); err != nil || got != repSpec.GetSlot() {
		t.Fatalf("SHOW synchronous_standby_names = (%q, %v), want %q", got, err, repSpec.GetSlot())
	}
	if got, err := psql(primaryCID, "SHOW synchronous_commit"); err != nil || got != "on" {
		t.Fatalf("SHOW synchronous_commit = (%q, %v), want on", got, err)
	}

	var pToCUp atomic.Bool
	pToCUp.Store(true)
	detachP := primaryMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		if !pToCUp.Load() {
			return errors.New("C-P link down")
		}
		if renew := req.GetDatabaseLeaseRenew(); renew != nil {
			if reply := f.HandleLeaseRenew(ctx, "srv_primary", renew); reply != nil {
				primaryMgr.HandleControlReply(ctx, reply)
			}
		}
		return nil
	})
	defer detachP()
	detachR := standbyMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		if witness := req.GetDatabaseWitnessReport(); witness != nil {
			f.HandleWitnessReport(ctx, "srv_standby", witness)
		}
		return nil
	})
	defer detachR()

	primaryCtx, cancelPrimary := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		primaryMgr.Run(primaryCtx)
	}()
	go func() {
		defer wg.Done()
		standbyMgr.Run(ctx)
	}()
	t.Cleanup(func() {
		cancelPrimary()
		cancel()
		wg.Wait()
	})

	waitFor("C observes confirmed sync primary grant and streaming witness", 30*time.Second, func() bool {
		f.failover.mu.Lock()
		defer f.failover.mu.Unlock()
		st := f.failover.dbs["svc_database"]
		return st != nil && !st.lastGrantAt.IsZero() && !st.syncConfirmedSince.IsZero() && st.hasStreamingSample && st.lastReceivedLSN != ""
	})

	// Commit rows 3..20 synchronously against the confirmed synchronous primary (rows 1 and 2 committed above).
	for i := 3; i <= 20; i++ {
		if _, err := psql(primaryCID, fmt.Sprintf("INSERT INTO sync_rows VALUES (%d)", i)); err != nil {
			t.Fatalf("sync commit row %d: %v", i, err)
		}
	}
	// Capture one fresh primary WAL sample right before killing db-1 so sync confirmation is current.
	if freshRenew, serr := primaryMgr.SamplePrimaryWALNow(ctx, "svc_database"); serr == nil {
		freshRenew.Nonce = []byte("final-sync-renew")
		f.HandleLeaseRenew(ctx, "srv_primary", freshRenew)
	}

	var startMu sync.Mutex
	var startErr error
	f.plans.onStart = func(ctx context.Context, _ string, _ revision.By) error {
		var nextRep *spec.PostgresReplica
		for _, ed := range f.plans.Edits {
			if r, ok := ed.Spec.(*spec.PostgresReplica); ok {
				nextRep = r
				break
			}
		}
		if nextRep == nil {
			err := errors.New("automatic failover plan missing PostgresReplica edit")
			startMu.Lock()
			startErr = err
			startMu.Unlock()
			return err
		}
		_, err := f.promoteReplicaFrom(ctx, env, repSpec, nextRep)
		startMu.Lock()
		startErr = err
		startMu.Unlock()
		return err
	}

	// Abruptly kill primary (0 s timeout -> SIGKILL) right after the 20th commit.
	pToCUp.Store(false)
	f.up["srv_primary"] = false
	cancelPrimary()
	if err := client.StopContainer(ctx, primaryCID, 0); err != nil {
		t.Fatalf("kill real primary container: %v", err)
	}

	waitFor("sync coordinator automatically promotes standby", 120*time.Second, func() bool {
		f.stepFailoverCoordinator(ctx)
		return len(f.plans.started) > 0
	})
	startMu.Lock()
	gotStartErr := startErr
	startMu.Unlock()
	if gotStartErr != nil {
		t.Fatalf("promoteReplicaFrom failed during real sync automatic failover: %v", gotStartErr)
	}
	var sawSyncNote bool
	for _, n := range f.plans.Notes {
		if n.Reason == "automatic_failover_data_loss" && len(n.Names) >= 5 && n.Names[4] == "sync" {
			sawSyncNote = true
		}
	}
	if !sawSyncNote {
		t.Fatalf("expected confirmed synchronous zero-loss plan note, got %+v", f.plans.Notes)
	}
	if _, err := standbyClient.InspectContainer(ctx, standbyCID); !docker.IsNotFound(err) {
		t.Fatalf("expected standby container removed after OPERATION_PROMOTE, inspect err=%v", err)
	}

	promotedCID, err := standbyClient.CreateContainer(ctx, docker.ScopedName(project, "db-promoted"), &docker.CreateRequest{
		Config: docker.Config{
			Image: realDockerPostgresImage,
			Env: []string{
				"POSTGRES_PASSWORD=fixture-postgres-password",
				"PGDATA=/var/lib/postgresql/data/dockwell-data",
			},
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			NetworkMode:   bridge,
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			Mounts:        []docker.Mount{{Type: "volume", Source: standbyVol, Target: "/var/lib/postgresql/data"}},
		},
		NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {}}},
	})
	if err != nil {
		t.Fatalf("create promoted primary container: %v", err)
	}
	t.Cleanup(func() { _ = standbyClient.RemoveContainer(context.Background(), promotedCID, true) })
	if err := standbyClient.StartContainer(ctx, promotedCID); err != nil {
		t.Fatalf("start promoted primary container: %v", err)
	}

	waitFor("promoted real PostgreSQL primary ready", 45*time.Second, func() bool {
		inRec, err := psql(promotedCID, "SELECT pg_is_in_recovery()")
		return err == nil && inRec == "f"
	})
	// Zero committed-write loss: all 20 acknowledged rows (sum = 210) survived!
	if got, err := psql(promotedCID, "SELECT count(*), sum(n) FROM sync_rows"); err != nil || got != "20|210" {
		t.Fatalf("promoted primary sync_rows count|sum = (%q, %v), want 20|210 (zero loss)", got, err)
	}
	// Synchronous setting was reset on promotion so new writes never hang waiting on a gone standby.
	if got, err := psql(promotedCID, "SHOW synchronous_standby_names"); err != nil || got != "" {
		t.Fatalf("promoted primary SHOW synchronous_standby_names = (%q, %v), want empty", got, err)
	}
	if _, err := psql(promotedCID, "INSERT INTO sync_rows VALUES (100)"); err != nil {
		t.Fatalf("new write on promoted primary must commit immediately: %v", err)
	}
	if got, err := psql(promotedCID, "SELECT sum(n) FROM sync_rows"); err != nil || got != "310" {
		t.Fatalf("promoted primary sum after new write = (%q, %v), want 310", got, err)
	}
}

// TestSynchronousStallRecoveryAndRemovalResetOnRealDocker verifies Slice 2 on
// real PostgreSQL 17 containers: stopping a synchronous standby blocks primary
// commits on SyncRep, raises failover_sync_stalled after 30 s, Resume writes
// without standby clears synchronous_standby_names so the stalled commit
// finishes immediately and the alert resolves, and removing a synchronous
// standby (OPERATION_DEAUTHORIZE) also resets synchronous_standby_names before
// dropping the role so new writes never hang.
func TestSynchronousStallRecoveryAndRemovalResetOnRealDocker(t *testing.T) {
	client := dockertest.Real(t)
	standbyClient := dockertest.Real(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	env := id.New(id.Environment)
	project := docker.Project(env)
	bridge := docker.ScopedName(project, "fo-sync-stall")
	dockertest.Cleanup(t, client, project)
	if err := client.PullImage(ctx, realDockerPostgresImage, nil); err != nil {
		t.Fatal(err)
	}
	network, err := client.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge",
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.246.128/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveNetwork(context.Background(), network) })

	address := func(_ context.Context, _ string, c *docker.Container) (string, error) {
		if ip := c.NetworkSettings.Networks[bridge]; ip != nil && ip.IPAddress != "" {
			return ip.IPAddress, nil
		}
		return "", errors.New("no address on sync stall bridge")
	}
	psql := func(cctx context.Context, cid, query string) (string, error) {
		var stdout, stderr bytes.Buffer
		exitCode, err := client.Exec(cctx, cid, []string{
			"sh", "-ceu",
			`PGPASSWORD="${POSTGRES_PASSWORD:-}" PGCONNECT_TIMEOUT=3 exec psql -h 127.0.0.1 -XqAt -U postgres -d postgres -c "$1"`,
			"_", query,
		}, docker.Streams{Stdout: &stdout, Stderr: &stderr})
		if err != nil {
			return "", err
		}
		if exitCode != 0 {
			return "", errors.New(strings.TrimSpace(stderr.String() + " " + stdout.String()))
		}
		return strings.TrimSpace(stdout.String()), nil
	}
	waitFor := func(what string, limit time.Duration, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	oldVolume := docker.ScopedName(project, "primary-data")
	t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), oldVolume) })
	primaryCID, err := client.CreateContainer(ctx, docker.ContainerName(project, "db"), &docker.CreateRequest{
		Config: docker.Config{
			Image: realDockerPostgresImage,
			Env:   []string{"POSTGRES_PASSWORD=fixture-postgres-password"},
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			NetworkMode:   bridge,
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			Mounts:        []docker.Mount{{Type: "volume", Source: oldVolume, Target: "/var/lib/postgresql/data"}},
		},
		NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveContainer(context.Background(), primaryCID, true) })
	if err := client.StartContainer(ctx, primaryCID); err != nil {
		t.Fatal(err)
	}
	waitFor("real primary postgres ready", 45*time.Second, func() bool {
		_, err := psql(ctx, primaryCID, "SELECT 1")
		return err == nil
	})
	if _, err := psql(ctx, primaryCID, "CREATE TABLE stall_rows (n int PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	primaryRT := &database.ReplicaRuntime{
		Client: client, FenceDir: t.TempDir(), Address: address,
		Bridge: func(context.Context, string) (string, error) { return bridge, nil },
	}
	standbyRT := &database.ReplicaRuntime{
		Client: standbyClient, FenceDir: t.TempDir(), Address: address,
		Bridge: func(context.Context, string) (string, error) { return bridge, nil },
	}
	primaryMgr, err := database.NewFailoverLeaseManager(t.TempDir(), primaryRT)
	if err != nil {
		t.Fatal(err)
	}
	primaryMgr.LeaseDuration = 5 * time.Minute
	primaryRT.Leases = primaryMgr
	standbyMgr, err := database.NewFailoverLeaseManager(t.TempDir(), standbyRT)
	if err != nil {
		t.Fatal(err)
	}
	standbyRT.Leases = standbyMgr

	repSpec := &spec.PostgresReplica{
		DatabaseId:    "svc_database",
		Service:       "db",
		PrimaryServer: "srv_primary",
		Server:        "srv_standby",
		Image:         realDockerPostgresImage,
		FirstUser:     "postgres",
		Password:      strings.Repeat("t", 32),
		Slot:          "dw_rep_444444444444444444444444",
	}
	src, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY,
	})
	if err != nil {
		t.Fatal(err)
	}
	repSpec.PrimaryContainer = src.GetContainer()
	repSpec.PrimaryAddress = src.GetAddress()
	repSpec.Port = src.GetPort()
	repSpec.Major = src.GetMajor()
	repSpec.PrimaryVolume = src.GetPrimaryVolume()
	repSpec.WalLimitMib = src.GetWalLimitMib()
	repSpec.ReviewedWalCapMib = src.CurrentRetention

	standbyVol := docker.ScopedName(project, repSpec.GetSlot())
	t.Cleanup(func() {
		_ = client.RemoveContainer(context.Background(), repSpec.GetSlot(), true)
		_ = client.RemoveVolume(context.Background(), standbyVol)
	})
	prep, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_PREPARE,
	})
	if err != nil {
		t.Fatal(err)
	}
	standbyCID := prep.GetContainer()
	repSpec.ReplicaAddress = prep.GetAddress()
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, ReplicaAddress: prep.GetAddress(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_SEED,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor("real standby streaming", 45*time.Second, func() bool {
		st, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_STATUS,
		})
		return err == nil && st.GetState() == "streaming" && st.GetInRecovery()
	})

	leaseKey := make([]byte, 32)
	if _, err := rand.Read(leaseKey); err != nil {
		t.Fatal(err)
	}
	repSpec.AutomaticFailover = true
	repSpec.Synchronous = true
	repSpec.FailoverGeneration = 1
	repSpec.FailoverLeaseKey = leaseKey

	f := newReplicaFixture(t, store.SQLite)
	eng := wireRealRevisionEngine(t, f)
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curNow = curNow.Add(d)
		clockMu.Unlock()
	}
	f.now = getNow
	f.FailoverWith(func() string { return "srv_other" }, func() {})
	f.failover.monoNow = getNow
	f.failover.startedAt = getNow().Add(-120 * time.Second)
	f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{
			Servers: []*v1.ServerMesh{
				{ServerId: "srv_other", Name: "ctrl-1", Address: "10.111.255.1/32"},
				{
					ServerId: "srv_primary", Name: "db-1", Address: "10.111.255.2/32",
					Peers: []*v1.ServerMeshPeer{{ServerId: "srv_standby", Name: "db-2", Running: true, Path: "direct"}},
				},
				{
					ServerId: "srv_standby", Name: "db-2", Address: "10.111.255.3/32",
					Peers: []*v1.ServerMeshPeer{{ServerId: "srv_primary", Name: "db-1", Running: true, Path: "direct"}},
				},
			},
		}, nil
	}
	svc := fixturePrimary()
	svc.GetApp().Image = realDockerPostgresImage
	svc.GetApp().Mounts[0].Source = &spec.Mount_Volume{Volume: oldVolume}
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		WaitSeconds:   45,
		MaxLagSeconds: 30,
	}
	f.save(t, "project", "org_1", "shop", "prj_shop", &spec.Project{DisplayName: "Shop"}, "")
	f.save(t, "environment", "prj_shop", "production", env, &spec.Environment{DisplayName: "Production"}, "")
	f.save(t, "volume", env, oldVolume, "vol_primary", &spec.Volume{}, "srv_primary")
	f.save(t, "service", env, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), env, "dbr_1", "dbr_1", repSpec, "srv_standby")
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch server {
		case "srv_primary":
			return primaryRT.Call(ctx, call)
		case "srv_standby":
			return standbyRT.Call(ctx, call)
		default:
			return nil, errors.New("unknown server " + server)
		}
	}

	// Arm synchronous mode live and verify PostgreSQL applied it.
	if _, err := f.applyFailoverLease(ctx, env, &spec.PostgresReplica{DatabaseId: "svc_database", Service: "db", PrimaryServer: "srv_primary", Server: "srv_standby", Slot: repSpec.GetSlot(), FirstUser: "postgres"}, repSpec); err != nil {
		t.Fatalf("applyFailoverLease sync arm: %v", err)
	}
	if got, err := psql(ctx, primaryCID, "SHOW synchronous_standby_names"); err != nil || got != repSpec.GetSlot() {
		t.Fatalf("SHOW synchronous_standby_names = (%q, %v), want %q", got, err, repSpec.GetSlot())
	}

	// 1. Stop standby container -> primary INSERT blocks waiting on SyncRep.
	if err := standbyClient.StopContainer(ctx, standbyCID, 5*time.Second); err != nil {
		t.Fatalf("stop standby container: %v", err)
	}
	insertDone := make(chan error, 1)
	go func() {
		_, err := psql(ctx, primaryCID, "INSERT INTO stall_rows VALUES (1)")
		insertDone <- err
	}()
	waitFor("primary INSERT blocked on SyncRep", 15*time.Second, func() bool {
		got, err := psql(ctx, primaryCID, "SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'SyncRep'")
		return err == nil && got != "" && got != "0"
	})
	select {
	case err := <-insertDone:
		t.Fatalf("INSERT should have stayed blocked while synchronous standby is down, returned early: %v", err)
	default:
	}

	// 2. S2 & S6: keep db-2's agent CONNECTED and drive the stall purely from
	//    db-1's real PostgreSQL WAL/sync sample (pg_stat_replication + SyncRep waiters).
	f.up["srv_standby"] = true
	renewFromPrimary := func() {
		renew, rerr := primaryMgr.SamplePrimaryWALNow(ctx, "svc_database")
		if rerr != nil {
			t.Fatalf("SamplePrimaryWALNow: %v", rerr)
		}
		if !renew.GetSyncSampled() || renew.GetSyncWaiters() < 1 || renew.GetReplicaFlushLsn() != "" {
			t.Fatalf("S6: expected primary sample to report stalled sync (waiters>=1, empty replica flush), got %+v", renew)
		}
		renew.Nonce = []byte("1234567890123456")
		f.HandleLeaseRenew(ctx, "srv_primary", renew)
	}
	renewFromPrimary()
	f.stepFailoverCoordinator(ctx)
	advance(31 * time.Second)
	renewFromPrimary()
	f.stepFailoverCoordinator(ctx)

	_, openAlerts := testFailoverStoredAndAlerts(t, f)
	if stalled, ok := findOpenAlert(openAlerts, "failover-sync-stalled:svc_database"); !ok || !strings.Contains(stalled.Facts, `"variant":"failover_sync_stalled"`) {
		t.Fatalf("expected failover_sync_stalled alert after 30 s with standby agent still connected, got %+v", openAlerts)
	}

	// 3. S6: Resume writes without standby applied THROUGH the real revision
	//    engine (not calling applyFailoverLease directly) -> clears
	//    synchronous_standby_names, unblocks the stalled INSERT, and resolves alert.
	cfgResp, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
		Id: "svc_database", Enabled: false,
	}))
	if err != nil {
		t.Fatalf("ConfigureDatabaseFailover(enabled=false) during stall: %v", err)
	}
	if err := eng.Apply(ctx, cfgResp.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("apply Resume writes without standby through revision engine: %v", err)
	}
	if got, err := psql(ctx, primaryCID, "SHOW synchronous_standby_names"); err != nil || got != "" {
		t.Fatalf("SHOW synchronous_standby_names after Resume writes = (%q, %v), want empty", got, err)
	}
	select {
	case err := <-insertDone:
		if err != nil {
			t.Fatalf("stalled INSERT failed after Resume writes without standby: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stalled INSERT did not unblock after Resume writes without standby")
	}
	if got, err := psql(ctx, primaryCID, "SELECT count(*) FROM stall_rows"); err != nil || got != "1" {
		t.Fatalf("stall_rows count after unblock = (%q, %v), want 1", got, err)
	}
	_, openAlerts = testFailoverStoredAndAlerts(t, f)
	if _, ok := findOpenAlert(openAlerts, "failover-sync-stalled:svc_database"); ok {
		t.Fatalf("expected failover_sync_stalled alert resolved after Resume writes without standby, got %+v", openAlerts)
	}

	// 4. Standby removal reset: restart standby, re-enable sync, stop standby,
	//    run OPERATION_DEAUTHORIZE -> clears synchronous_standby_names before
	//    ALTER ROLE / DROP ROLE so deauthorize never hangs and new writes commit immediately.
	if err := standbyClient.StartContainer(ctx, standbyCID); err != nil {
		t.Fatalf("restart standby container: %v", err)
	}
	waitFor("standby streaming again", 45*time.Second, func() bool {
		st, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_STATUS,
		})
		return err == nil && st.GetState() == "streaming" && st.GetInRecovery()
	})
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: true,
	}); err != nil {
		t.Fatalf("re-enable OPERATION_SET_SYNC(true): %v", err)
	}
	if got, err := psql(ctx, primaryCID, "SHOW synchronous_standby_names"); err != nil || got != repSpec.GetSlot() {
		t.Fatalf("SHOW synchronous_standby_names after re-enable = (%q, %v), want %q", got, err, repSpec.GetSlot())
	}
	if err := standbyClient.StopContainer(ctx, standbyCID, 5*time.Second); err != nil {
		t.Fatalf("stop standby before removal: %v", err)
	}
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: repSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE,
	}); err != nil {
		t.Fatalf("OPERATION_DEAUTHORIZE on stopped sync standby must reset sync and succeed: %v", err)
	}
	if got, err := psql(ctx, primaryCID, "SHOW synchronous_standby_names"); err != nil || got != "" {
		t.Fatalf("SHOW synchronous_standby_names after DEAUTHORIZE = (%q, %v), want empty", got, err)
	}
	if _, err := psql(ctx, primaryCID, "INSERT INTO stall_rows VALUES (2)"); err != nil {
		t.Fatalf("new write after standby removal must commit immediately: %v", err)
	}
	if got, err := psql(ctx, primaryCID, "SELECT sum(n) FROM stall_rows"); err != nil || got != "3" {
		t.Fatalf("stall_rows sum after removal = (%q, %v), want 3", got, err)
	}
}
