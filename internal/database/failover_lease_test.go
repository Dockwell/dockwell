// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
)

type fakeLeaseKernel struct {
	mu         sync.Mutex
	probeErr   error
	guarded    map[string]time.Duration
	active     map[string]time.Duration
	guardCalls int
	refreshCnt int
	dropCalls  int
	unguardCnt int
}

func newFakeLeaseKernel() *fakeLeaseKernel {
	return &fakeLeaseKernel{
		guarded: make(map[string]time.Duration),
		active:  make(map[string]time.Duration),
	}
}

func (k *fakeLeaseKernel) key(addr string, port uint32) string {
	return addr + ":" + string(rune(port))
}

func (k *fakeLeaseKernel) Probe(context.Context) error { return k.probeErr }

func (k *fakeLeaseKernel) Guard(_ context.Context, addr string, port uint32, ttl time.Duration) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.guardCalls++
	k.guarded[k.key(addr, port)] = ttl
	if ttl > 0 {
		k.active[k.key(addr, port)] = ttl
	} else {
		delete(k.active, k.key(addr, port))
	}
	return nil
}

func (k *fakeLeaseKernel) Refresh(_ context.Context, addr string, port uint32, ttl time.Duration) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.refreshCnt++
	k.active[k.key(addr, port)] = ttl
	return nil
}

func (k *fakeLeaseKernel) DropActive(_ context.Context, addr string, port uint32) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dropCalls++
	delete(k.active, k.key(addr, port))
	return nil
}

func (k *fakeLeaseKernel) Unguard(_ context.Context, addr string, port uint32) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.unguardCnt++
	delete(k.guarded, k.key(addr, port))
	delete(k.active, k.key(addr, port))
	return nil
}

func (k *fakeLeaseKernel) isActive(addr string, port uint32) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.active[k.key(addr, port)]
	return ok
}

func (k *fakeLeaseKernel) isGuarded(addr string, port uint32) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.guarded[k.key(addr, port)]
	return ok
}

func testLeaseKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func makeTestPrimaryFixture(t *testing.T, restartPolicy string) (string, *docker.Client, *ReplicaRuntime, string, string) {
	t.Helper()
	ctx := t.Context()
	env := id.New(id.Environment)
	project := docker.Project(env)
	engine := dockertest.New(t)
	engine.AddLocalImage(strings.Replace(replicaFixtureImage, ":17.11@", "@", 1), dockertest.Image{})
	client := engine.Client()
	t.Cleanup(client.Close)
	vol := docker.ScopedName(project, "pgdata")
	if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: vol, Driver: "local"}); err != nil {
		t.Fatal(err)
	}
	cid, err := client.CreateContainer(ctx, docker.ContainerName(project, "orders-db"), &docker.CreateRequest{
		Config: docker.Config{
			Image: replicaFixtureImage,
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "orders-db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			Mounts:        []docker.Mount{{Type: "volume", Source: vol, Target: "/var/lib/postgresql/data"}},
			RestartPolicy: docker.RestartPolicy{Name: restartPolicy},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatal(err)
	}
	rt := &ReplicaRuntime{
		Client:   client,
		FenceDir: t.TempDir(),
		Address: func(context.Context, string, *docker.Container) (string, error) {
			return "10.112.1.10", nil
		},
		exec: func(context.Context, string, []string, docker.ExecOptions, docker.Streams) (int, error) {
			return 0, nil
		},
	}
	return env, client, rt, cid, vol
}

func TestFailoverUDPCodecAndAuth(t *testing.T) {
	key := testLeaseKey(t)
	otherKey := testLeaseKey(t)
	var nonce [16]byte
	copy(nonce[:], "0123456789abcdef")

	pkt := leasePacket{
		Kind:       leaseKindRequest,
		DBHash:     hashDatabaseID("svc_orders"),
		Generation: 7,
		Nonce:      nonce,
	}
	raw, err := encodeLeasePacket(pkt, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != leasePacketSize {
		t.Fatalf("packet length = %d, want %d", len(raw), leasePacketSize)
	}
	got, err := decodeLeasePacketHeader(raw)
	if err != nil {
		t.Fatalf("valid packet failed decode: %v", err)
	}
	if !verifyLeasePacketMAC(raw, key) {
		t.Fatal("valid packet MAC verification failed")
	}
	if got.Kind != pkt.Kind || got.DBHash != pkt.DBHash || got.Generation != pkt.Generation || got.Nonce != pkt.Nonce {
		t.Fatalf("decoded packet mismatch: %+v vs %+v", got, pkt)
	}

	if verifyLeasePacketMAC(raw, otherKey) {
		t.Fatal("wrong key verified packet MAC")
	}
	tampered := bytes.Clone(raw)
	tampered[12] ^= 0x01
	if verifyLeasePacketMAC(tampered, key) {
		t.Fatal("tampered packet verified MAC")
	}
	if _, err := decodeLeasePacketHeader(raw[:10]); err == nil {
		t.Fatal("short packet decoded")
	}
}

func TestFailoverLeaseArmDisarmAndReload(t *testing.T) {
	ctx := t.Context()
	env, client, rt, cid, vol := makeTestPrimaryFixture(t, "always")
	dir := t.TempDir()
	mgr, err := NewFailoverLeaseManager(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	kernel := newFakeLeaseKernel()
	mgr.Kernel = kernel
	rt.Leases = mgr
	rt.InstallFence()

	key := testLeaseKey(t)
	p := &spec.PostgresReplica{
		DatabaseId:    "svc_orders",
		Service:       "orders-db",
		Slot:          "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol,
		Port:          5432,
		FirstUser:     "postgres",
	}
	res, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     3,
		LeaseKey:       key,
		PeerMeshIp:     "10.111.255.2/32",
	})
	if err != nil {
		t.Fatalf("ARM_LEASE failed: %v", err)
	}
	if res.GetContainer() != cid || res.GetAddress() != "10.112.1.10" {
		t.Fatalf("unexpected arm result: %+v", res)
	}

	c, err := client.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	if !c.State.Running || c.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("expected running container with restart=no, got running=%v policy=%q", c.State.Running, c.HostConfig.RestartPolicy.Name)
	}
	if !kernel.isGuarded("10.112.1.10", 5432) || !kernel.isActive("10.112.1.10", 5432) {
		t.Fatal("kernel guard not armed and active")
	}
	pol, _, armed := mgr.ArmedRestartPolicy(docker.Project(env), "orders-db")
	if !armed || pol != spec.RestartPolicy_RESTART_POLICY_ALWAYS {
		t.Fatalf("ArmedRestartPolicy = (%v, %v), want ALWAYS, true", pol, armed)
	}

	sentinel, err := os.ReadFile(filepath.Join(dir, failoverArmedPrimariesFile))
	if err != nil || strings.TrimSpace(string(sentinel)) != "orders-db" {
		t.Fatalf("armed-primaries sentinel = %q, err=%v", sentinel, err)
	}

	// Reload from sealed disk state: generation and armed status survive, lease
	// must be renewed before GuardStart allows a start (Layer 3).
	reloaded, err := NewFailoverLeaseManager(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	states := reloaded.HelloStates()
	if len(states) != 1 || states[0].GetDatabaseId() != "svc_orders" || states[0].GetHighestGeneration() != 3 || !states[0].GetLeaseArmed() {
		t.Fatalf("unexpected reloaded HelloStates: %+v", states)
	}
	if err := reloaded.CheckStart(ctx, c); !errors.Is(err, ErrFailoverLeaseRequired) {
		t.Fatalf("reloaded CheckStart before renew = %v, want ErrFailoverLeaseRequired", err)
	}

	// Disarm restores saved restart policy ("always"), clears sentinel, unguards
	// kernel, and keeps HighestGeneration high-water mark (M1).
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope:      env,
		Replica:    p,
		Operation:  agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE,
		Generation: 4,
	}); err != nil {
		t.Fatalf("DISARM_LEASE failed: %v", err)
	}
	c, err = client.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	if c.HostConfig.RestartPolicy.Name != "always" {
		t.Fatalf("disarm did not restore saved policy always, got %q", c.HostConfig.RestartPolicy.Name)
	}
	if kernel.isGuarded("10.112.1.10", 5432) {
		t.Fatal("kernel guard still present after disarm")
	}
	if _, err := os.Stat(filepath.Join(dir, failoverArmedPrimariesFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("armed-primaries sentinel still exists after disarm: %v", err)
	}
	states = mgr.HelloStates()
	if len(states) != 1 || states[0].GetHighestGeneration() != 4 || states[0].GetLeaseArmed() {
		t.Fatalf("unexpected post-disarm HelloStates: %+v", states)
	}
}

func TestFailoverLeaseGenerationMonotonicityAndVeto(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Kernel = newFakeLeaseKernel()
	rt.Leases = mgr

	p := &spec.PostgresReplica{
		DatabaseId:    "svc_orders",
		Service:       "orders-db",
		Slot:          "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol,
		Port:          5432,
	}
	vetoRes, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope:      env,
		Replica:    p,
		Operation:  agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE,
		Generation: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vetoRes.GetVetoedGeneration() != 5 {
		t.Fatalf("vetoed generation = %d, want 5", vetoRes.GetVetoedGeneration())
	}

	// Refuses arming at generation <= 5.
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     5,
		LeaseKey:       testLeaseKey(t),
	}); err == nil {
		t.Fatal("ARM_LEASE accepted vetoed generation 5")
	}

	// Accepts generation 6.
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     6,
		LeaseKey:       testLeaseKey(t),
	}); err != nil {
		t.Fatalf("ARM_LEASE rejected generation 6: %v", err)
	}
	states := mgr.HelloStates()
	if len(states) != 1 || states[0].GetHighestGeneration() != 6 || states[0].GetVetoedGeneration() != 5 {
		t.Fatalf("unexpected HelloStates: %+v", states)
	}
}

func TestFailoverLeaseExpirySelfFenceAndRecovery(t *testing.T) {
	ctx := t.Context()
	env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
	var clock atomic.Int64
	clock.Store(int64(100 * time.Second))

	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return time.Duration(clock.Load()) }
	kernel := newFakeLeaseKernel()
	mgr.Kernel = kernel
	mgr.RenewTimeout = 2 * time.Second
	rt.Leases = mgr
	rt.InstallFence()

	p := &spec.PostgresReplica{
		DatabaseId:    "svc_orders",
		Service:       "orders-db",
		Slot:          "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol,
		Port:          5432,
		FirstUser:     "postgres",
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     1,
		LeaseKey:       testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}

	// Advance past 27 s self-fence threshold (lease deadline = 130 s, margin = 3 s -> 127 s).
	clock.Store(int64(127 * time.Second))
	mgr.stepPrimaries(ctx)

	c, err := client.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	if c.State.Running {
		t.Fatal("primary container still running after Layer 1 self-fence at 27 s")
	}
	if kernel.isActive("10.112.1.10", 5432) {
		t.Fatal("kernel guard active set was not dropped during self-fence")
	}
	// Layer 3 blocks starting the container while lease is expired.
	if err := client.StartContainer(ctx, cid); !errors.Is(err, ErrFailoverLeaseRequired) {
		t.Fatalf("StartContainer while expired = %v, want ErrFailoverLeaseRequired", err)
	}

	// Attach a slow control stream whose reply arrives after RTT > 2 s: must be rejected!
	detachSlow := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		renew := req.GetDatabaseLeaseRenew()
		if renew == nil {
			return nil
		}
		go func() {
			clock.Add(int64(3 * time.Second))
			mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
				DatabaseId:        renew.GetDatabaseId(),
				Generation:        renew.GetGeneration(),
				Nonce:             renew.GetNonce(),
				Granted:           true,
				CurrentGeneration: renew.GetGeneration(),
			})
		}()
		return nil
	})
	mgr.stepPrimaries(ctx)
	detachSlow()
	if valid, _ := mgr.LeaseValid("svc_orders"); valid {
		t.Fatal("renewal with RTT > 2 s should have been rejected")
	}

	// Now attach a healthy control stream that replies within RTT <= 2 s before veto:
	// lease recovers and container can start again.
	detachFast := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		renew := req.GetDatabaseLeaseRenew()
		if renew == nil {
			return nil
		}
		go mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
			DatabaseId:        renew.GetDatabaseId(),
			Generation:        renew.GetGeneration(),
			Nonce:             renew.GetNonce(),
			Granted:           true,
			CurrentGeneration: renew.GetGeneration(),
		})
		return nil
	})
	defer detachFast()
	clock.Add(int64(2 * time.Second))
	mgr.stepPrimaries(ctx)

	if valid, rem := mgr.LeaseValid("svc_orders"); !valid || rem <= 0 {
		t.Fatalf("lease did not recover after fast renewal: valid=%v rem=%v", valid, rem)
	}
	if !kernel.isActive("10.112.1.10", 5432) {
		t.Fatal("kernel guard was not re-activated after lease recovery")
	}
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatalf("StartContainer failed after lease recovery: %v", err)
	}
}

func TestFailoverLeaseRevocationPermanentFence(t *testing.T) {
	ctx := t.Context()
	env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	kernel := newFakeLeaseKernel()
	mgr.Kernel = kernel
	rt.Leases = mgr
	rt.InstallFence()

	p := &spec.PostgresReplica{
		DatabaseId:    "svc_orders",
		Service:       "orders-db",
		Slot:          "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol,
		Port:          5432,
		FirstUser:     "postgres",
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     2,
		LeaseKey:       testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}

	// Control plane replies revoked=true with current_generation=3.
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		renew := req.GetDatabaseLeaseRenew()
		if renew == nil {
			return nil
		}
		go mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
			DatabaseId:        renew.GetDatabaseId(),
			Generation:        renew.GetGeneration(),
			Nonce:             renew.GetNonce(),
			Revoked:           true,
			CurrentGeneration: 3,
		})
		return nil
	})
	defer detach()

	mgr.renewPrimary(ctx, func() *FailoverLeaseRecord {
		rec, _ := mgr.RecordSnapshot("svc_orders")
		return &rec
	}())

	c, err := client.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	if c.State.Running {
		t.Fatal("primary container still running after revocation")
	}
	rec, ok := mgr.RecordSnapshot("svc_orders")
	if !ok || !rec.LocallyFenced || rec.Armed || rec.HighestGeneration != 3 {
		t.Fatalf("unexpected record after revocation: %+v", rec)
	}
	// Permanent promotion fence markers block any future start of this container or volume.
	if err := client.StartContainer(ctx, cid); err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("expected permanent fence error on StartContainer, got %v", err)
	}
}

func TestFailoverLeaseSuperviseDockerRestartsWhenValid(t *testing.T) {
	ctx := t.Context()
	env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
	var clock atomic.Int64
	clock.Store(int64(10 * time.Second))

	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return time.Duration(clock.Load()) }
	mgr.Kernel = newFakeLeaseKernel()
	var desiredStopped atomic.Bool
	mgr.IsDesiredStoppedContainer = func(id string) bool { return id == cid && desiredStopped.Load() }
	rt.Leases = mgr
	rt.InstallFence()

	p := &spec.PostgresReplica{
		DatabaseId:    "svc_orders",
		Service:       "orders-db",
		Slot:          "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol,
		Port:          5432,
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     1,
		LeaseKey:       testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate Docker daemon restart leaving container stopped while desired=stopped: must NOT restart.
	if err := client.StopContainer(ctx, cid, time.Second); err != nil {
		t.Fatal(err)
	}
	desiredStopped.Store(true)
	mgr.superviseOnce(ctx)
	c, _ := client.InspectContainer(ctx, cid)
	if c.State.Running {
		t.Fatal("supervisor restarted container that was desired-stopped")
	}

	// Now desired=running and lease valid -> supervisor restarts primary container (M2).
	desiredStopped.Store(false)
	mgr.superviseOnce(ctx)
	c, _ = client.InspectContainer(ctx, cid)
	if !c.State.Running {
		t.Fatal("supervisor did not restart stopped armed primary while lease was valid")
	}

	// When lease expires, supervisor must NOT restart it.
	if err := client.StopContainer(ctx, cid, time.Second); err != nil {
		t.Fatal(err)
	}
	clock.Store(int64(50 * time.Second))
	mgr.superviseOnce(ctx)
	c, _ = client.InspectContainer(ctx, cid)
	if c.State.Running {
		t.Fatal("supervisor restarted primary container after lease expiry")
	}
}

func TestFailoverLeasePeerUDPRenewalAndVeto(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	key := testLeaseKey(t)
	env, _, primaryRT, _, vol := makeTestPrimaryFixture(t, "unless-stopped")

	standbyMgr, err := NewFailoverLeaseManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	standbyMgr.LocalMeshAddr = func() string { return "127.0.0.1" }
	standbyMgr.UDPPort = 0 // OS picks a free UDP port? Use a free ephemeral port explicitly.

	// Find a free loopback UDP port for this test.
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(udpConn.LocalAddr().(*net.UDPAddr).Port)
	_ = udpConn.Close()

	standbyMgr.UDPPort = port
	p := &spec.PostgresReplica{
		DatabaseId:    "svc_orders",
		Service:       "orders-db",
		Slot:          "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol,
		Port:          5432,
	}
	if _, err := standbyMgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby",
		Generation:     2,
		LeaseKey:       key,
		PeerMeshIp:     "127.0.0.1/32",
	}); err != nil {
		t.Fatal(err)
	}
	standbyMgr.reconcileUDP(ctx)
	defer standbyMgr.closeUDP()
	if standbyMgr.BoundUDPAddr() == "" {
		t.Fatal("standby did not bind UDP lease listener")
	}

	primaryMgr, err := NewFailoverLeaseManager(t.TempDir(), primaryRT)
	if err != nil {
		t.Fatal(err)
	}
	primaryMgr.Kernel = newFakeLeaseKernel()
	primaryMgr.UDPPort = port
	primaryRT.Leases = primaryMgr
	primaryRT.InstallFence()

	if _, err := primaryMgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope:          env,
		Replica:        p,
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary",
		Generation:     2,
		LeaseKey:       key,
		PeerMeshIp:     "127.0.0.1/32",
	}); err != nil {
		t.Fatal(err)
	}

	// Primary has NO control-plane stream attached, so renewal MUST succeed via standby UDP!
	rec, _ := primaryMgr.RecordSnapshot("svc_orders")
	primaryMgr.renewPrimary(ctx, &rec)
	if valid, _ := primaryMgr.LeaseValid("svc_orders"); !valid {
		t.Fatal("primary failed to renew lease from standby over UDP")
	}

	// Standby must record lastGrantAt >= 0.
	vetoRes, err := standbyMgr.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope:      env,
		Replica:    p,
		Operation:  agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE,
		Generation: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vetoRes.GetLastGrantAgeMs() < 0 {
		t.Fatalf("standby did not record lastGrantAt before replying: %d", vetoRes.GetLastGrantAgeMs())
	}

	// After veto on standby, next primary UDP renewal receives revocation and fences primary!
	primaryMgr.renewPrimary(ctx, &rec)
	after, _ := primaryMgr.RecordSnapshot("svc_orders")
	if !after.LocallyFenced {
		t.Fatalf("primary was not locally fenced after standby UDP veto: %+v", after)
	}
}
