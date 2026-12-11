// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"fmt"
	"net"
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

func TestAutomaticDatabaseFailoverOnRealDocker(t *testing.T) {
	const image = replicaFixtureImage
	client := dockertest.Real(t)
	ctx := t.Context()
	env := id.New(id.Environment)
	project := docker.Project(env)
	bridge := docker.ScopedName(project, "failover")
	dockertest.Cleanup(t, client, project)
	if err := client.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	network, err := client.CreateNetwork(ctx, &docker.NetworkCreate{
		Name: bridge, Driver: "bridge",
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.115.245.0/26"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.RemoveNetwork(context.Background(), network) })
	address := func(_ context.Context, _ string, c *docker.Container) (string, error) {
		if ip := c.NetworkSettings.Networks[bridge]; ip != nil && ip.IPAddress != "" {
			return ip.IPAddress, nil
		}
		return "", errors.New("no address on failover bridge")
	}

	// Distinct agent clients and lease managers for primary P and standby R on real Docker.
	standbyClient := dockertest.Real(t)
	primaryRT := &ReplicaRuntime{Client: client, FenceDir: t.TempDir(), Address: address, Bridge: func(context.Context, string) (string, error) { return bridge, nil }}
	standbyRT := &ReplicaRuntime{Client: standbyClient, FenceDir: t.TempDir(), Address: address, Bridge: func(context.Context, string) (string, error) { return bridge, nil }}

	var pClock, rClock atomic.Int64
	pClock.Store(int64(10 * time.Second))
	rClock.Store(int64(10 * time.Second))

	primaryMgr, err := NewFailoverLeaseManager(t.TempDir(), primaryRT)
	if err != nil {
		t.Fatal(err)
	}
	primaryMgr.Clock = func() time.Duration { return time.Duration(pClock.Load()) }
	primaryMgr.startedAt = time.Duration(pClock.Load())
	primaryMgr.LocalMeshAddr = func() string { return "127.0.0.1" }
	primaryRT.Leases = primaryMgr
	primaryRT.InstallFence()

	udpProbe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	peerPort := uint16(udpProbe.LocalAddr().(*net.UDPAddr).Port)
	_ = udpProbe.Close()

	standbyMgr, err := NewFailoverLeaseManager(t.TempDir(), standbyRT)
	if err != nil {
		t.Fatal(err)
	}
	standbyMgr.Clock = func() time.Duration { return time.Duration(rClock.Load()) }
	standbyMgr.startedAt = time.Duration(rClock.Load())
	standbyMgr.LocalMeshAddr = func() string { return "127.0.0.1" }
	standbyMgr.UDPPort = peerPort
	standbyRT.Leases = standbyMgr

	newContainer := func(dc *docker.Client, service, volume string, envVars []string) string {
		t.Helper()
		cid, err := dc.CreateContainer(ctx, docker.ContainerName(project, service), &docker.CreateRequest{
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
		t.Cleanup(func() { _ = dc.RemoveContainer(context.Background(), cid, true) })
		if err := dc.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		return cid
	}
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

	oldVolume := docker.ScopedName(project, "primary-v1")
	t.Cleanup(func() { _ = client.RemoveVolume(context.Background(), oldVolume) })
	primaryCID := newContainer(client, "db", oldVolume, []string{"POSTGRES_PASSWORD=fixture-postgres-password"})
	waitFor("PostgreSQL primary ready", func() bool {
		_, err := primaryRT.replicaExec(ctx, primaryCID, "postgres", []string{
			"sh", "-ceu", `PGPASSWORD="${POSTGRES_PASSWORD:-}" PGCONNECT_TIMEOUT=2 exec psql -h 127.0.0.1 -XqAt -U postgres -d postgres -c 'SELECT 1'`,
		}, "")
		return err == nil
	})
	if _, err := primaryRT.psql(ctx, primaryCID, "postgres", "CREATE TABLE failover_rows (n int); INSERT INTO failover_rows VALUES (10)"); err != nil {
		t.Fatal(err)
	}

	p := &spec.PostgresReplica{
		Service: "db", DatabaseId: "svc_auto_fo", PrimaryServer: "srv_p", Server: "srv_r",
		Image: image, FirstUser: "postgres", Password: strings.Repeat("q", 32),
		Slot: "dw_rep_111111111111111111111111",
	}
	src, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY})
	if err != nil {
		t.Fatal(err)
	}
	p.PrimaryContainer, p.PrimaryAddress, p.Port, p.Major = src.GetContainer(), src.GetAddress(), src.GetPort(), src.GetMajor()
	p.PrimaryVolume, p.WalLimitMib, p.ReviewedWalCapMib = src.GetPrimaryVolume(), src.GetWalLimitMib(), src.CurrentRetention

	standbyVol := replicaVolume(env, p)
	t.Cleanup(func() {
		_ = client.RemoveContainer(context.Background(), p.GetSlot(), true)
		_ = client.RemoveVolume(context.Background(), standbyVol)
	})
	prep, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PREPARE})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, ReplicaAddress: prep.GetAddress()}); err != nil {
		t.Fatal(err)
	}
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_SEED}); err != nil {
		t.Fatal(err)
	}
	waitFor("standby streaming", func() bool {
		st, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_STATUS})
		return err == nil && st.GetState() == "streaming"
	})

	// Arm write lease on standby (UDP listener) then primary (pointing at standby's UDP port).
	key := testLeaseKey(t)
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby", Generation: 1, LeaseKey: key, PeerMeshIp: "127.0.0.1",
	}); err != nil {
		t.Fatalf("arm standby lease: %v", err)
	}
	standbyMgr.reconcileUDP(ctx)
	t.Cleanup(standbyMgr.closeUDP)
	primaryMgr.UDPPort = peerPort
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: key, PeerMeshIp: "127.0.0.1",
	}); err != nil {
		t.Fatalf("arm primary lease: %v", err)
	}
	t.Cleanup(primaryMgr.closeUDP)

	// Control plane away: primary renews via UDP peer lease with standby and keeps accepting writes.
	pClock.Store(int64(30 * time.Second))
	rClock.Store(int64(30 * time.Second))
	primaryMgr.stepPrimaries(ctx)
	if _, err := primaryRT.psql(ctx, primaryCID, "postgres", "INSERT INTO failover_rows VALUES (20)"); err != nil {
		t.Fatalf("primary must remain writable when control plane is away and peer renews lease: %v", err)
	}
	waitFor("row 20 replicated", func() bool {
		got, err := standbyRT.psql(ctx, prep.GetContainer(), "postgres", "SELECT sum(n) FROM failover_rows")
		return err == nil && got == "30"
	})

	// Simulate primary partition: sever UDP renewal (point peer to closed port), advance 27 s -> self-fence stops primary!
	standbyMgr.closeUDP()
	pClock.Store(int64(58 * time.Second))
	primaryMgr.stepPrimaries(ctx)
	stopped, err := client.InspectContainer(ctx, primaryCID)
	if err != nil || stopped.State.Running {
		t.Fatalf("primary must self-fence at 27 s when isolated: running=%v err=%v", stopped.State.Running, err)
	}
	if err := client.StartContainer(ctx, primaryCID); !errors.Is(err, ErrFailoverLeaseRequired) {
		t.Fatalf("GuardStart must block isolated primary restart: %v", err)
	}

	// Advance standby clock past 35 s barrier, veto gen 1 with fsync, and promote standby!
	rClock.Store(int64(70 * time.Second))
	veto, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, Generation: 1,
	})
	if err != nil {
		t.Fatalf("OPERATION_VETO_LEASE failed: %v", err)
	}
	if veto.GetVetoedGeneration() != 1 || veto.GetLastGrantAgeMs() < 35_000 || veto.GetAgentUptimeMs() < 35_000 {
		t.Fatalf("unexpected veto barrier reply: %+v", veto)
	}
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PROMOTE}); err != nil {
		t.Fatalf("OPERATION_PROMOTE failed: %v", err)
	}

	// Returning old primary (already self-fenced/stopped during the outage) gets
	// permanently fenced by OPERATION_FENCE with PrimaryAway=true; container is
	// removed, old volume is sealed and preserved, and mounting oldVolume again
	// is refused by Layer 3 fencing.
	p.PrimaryAway = true
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_FENCE}); err != nil {
		t.Fatalf("OPERATION_FENCE on returning primary failed: %v", err)
	}
	if _, err := client.InspectContainer(ctx, primaryCID); !docker.IsNotFound(err) {
		t.Fatalf("OPERATION_FENCE with PrimaryAway=true must remove old primary container, inspect err=%v", err)
	}
	if _, err := client.InspectVolume(ctx, oldVolume); err != nil {
		t.Fatalf("fenced old primary volume must be retained: %v", err)
	}
	if _, err := client.CreateContainer(ctx, docker.ScopedName(project, "old-primary-retry"), &docker.CreateRequest{
		Config: docker.Config{Image: image, Env: []string{"POSTGRES_PASSWORD=fixture-postgres-password"}},
		HostConfig: docker.HostConfig{
			NetworkMode: bridge,
			Mounts:      []docker.Mount{{Type: "volume", Source: oldVolume, Target: "/var/lib/postgresql/data"}},
		},
	}); !errors.Is(err, errPrimaryFenced) {
		t.Fatalf("mounting fenced old primary volume must stay permanently refused, got %v", err)
	}
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, Generation: 2,
	}); err != nil {
		t.Fatalf("OPERATION_DISARM_LEASE on returning primary failed: %v", err)
	}

	// Managed primary container starts on promoted volume on standby's Docker client and serves writes.
	newPrimaryCID := newContainer(standbyClient, "db", standbyVol, []string{"POSTGRES_PASSWORD=fixture-postgres-password", "PGDATA=/var/lib/postgresql/data/dockwell-data"})
	waitFor("promoted primary accepts writes", func() bool {
		_, err := standbyRT.psql(ctx, newPrimaryCID, "postgres", "INSERT INTO failover_rows VALUES (30)")
		return err == nil
	})
	if got, err := standbyRT.psql(ctx, newPrimaryCID, "postgres", "SELECT sum(n) FROM failover_rows"); err != nil || got != "60" {
		t.Fatalf("promoted primary sum(n) = %q (err=%v), want 60", got, err)
	}

	// Rebuild old primary server as a fresh standby on a new slot & volume, keeping old fenced volume intact.
	rebuildSpec := &spec.PostgresReplica{
		Service: "db", DatabaseId: "svc_auto_fo", PrimaryServer: "srv_r", Server: "srv_p",
		Image: image, FirstUser: "postgres", Password: strings.Repeat("r", 32),
		Slot: fmt.Sprintf("dw_rep_%024x", 2),
	}
	newSrc, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: rebuildSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY})
	if err != nil {
		t.Fatalf("inspect new primary for rebuild: %v", err)
	}
	rebuildSpec.PrimaryContainer, rebuildSpec.PrimaryAddress, rebuildSpec.Port, rebuildSpec.Major = newSrc.GetContainer(), newSrc.GetAddress(), newSrc.GetPort(), newSrc.GetMajor()
	rebuildSpec.PrimaryVolume, rebuildSpec.WalLimitMib, rebuildSpec.ReviewedWalCapMib = newSrc.GetPrimaryVolume(), newSrc.GetWalLimitMib(), newSrc.CurrentRetention
	rebuildVol := replicaVolume(env, rebuildSpec)
	t.Cleanup(func() {
		_ = client.RemoveContainer(context.Background(), rebuildSpec.GetSlot(), true)
		_ = client.RemoveVolume(context.Background(), rebuildVol)
	})
	rebuiltPrep, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: rebuildSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_PREPARE})
	if err != nil {
		t.Fatalf("rebuild PREPARE failed: %v", err)
	}
	if _, err := standbyRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: rebuildSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, ReplicaAddress: rebuiltPrep.GetAddress()}); err != nil {
		t.Fatalf("rebuild AUTHORIZE failed: %v", err)
	}
	if _, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: rebuildSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_SEED}); err != nil {
		t.Fatalf("rebuild SEED failed: %v", err)
	}
	waitFor("rebuilt standby streaming and caught up", func() bool {
		st, err := primaryRT.Call(ctx, &agentv1.PostgresReplicaCall{Scope: env, Replica: rebuildSpec, Operation: agentv1.PostgresReplicaCall_OPERATION_STATUS})
		if err != nil || st.GetState() != "streaming" {
			return false
		}
		got, err := primaryRT.psql(ctx, rebuiltPrep.GetContainer(), "postgres", "SELECT sum(n) FROM failover_rows")
		return err == nil && got == "60"
	})
}
