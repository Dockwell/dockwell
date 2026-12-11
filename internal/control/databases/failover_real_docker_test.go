// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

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
	f.save(t, "project", "", "shop", "prj_shop", &spec.Project{DisplayName: "Shop"}, "")
	f.save(t, "environment", "prj_shop", "production", env, &spec.Environment{DisplayName: "Production"}, "")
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
