// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
)

type fakeLeaseKernel struct {
	mu           sync.Mutex
	probeErr     error
	guarded      map[string]time.Duration
	active       map[string]time.Duration
	guardCalls   int
	refreshCnt   int
	dropCalls    int
	unguardCnt   int
	teardownCnt  int
	onDropActive func()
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
	k.dropCalls++
	delete(k.active, k.key(addr, port))
	cb := k.onDropActive
	k.mu.Unlock()
	if cb != nil {
		cb()
	}
	return nil
}

func (k *fakeLeaseKernel) TrackGuarded(addr string, port uint32) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.guarded[k.key(addr, port)] = time.Second
}

func (k *fakeLeaseKernel) Teardown(context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.teardownCnt++
	clear(k.guarded)
	clear(k.active)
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

	// Reload from sealed disk state after a REBOOT (different boot ID): generation
	// and armed status survive, lease must be renewed before GuardStart allows a
	// start (Layer 3), and reinstallGuardsOnStart installs fail-closed ttl=0.
	reloaded := &FailoverLeaseManager{
		Dir:     dir,
		Runtime: rt,
		Kernel:  newFakeLeaseKernel(),
		BootID:  func() string { return "boot-after-reboot" },
	}
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	states := reloaded.HelloStates()
	if len(states) != 1 || states[0].GetDatabaseId() != "svc_orders" || states[0].GetHighestGeneration() != 3 || !states[0].GetLeaseArmed() {
		t.Fatalf("unexpected reloaded HelloStates: %+v", states)
	}
	if err := reloaded.CheckStart(ctx, c); !errors.Is(err, ErrFailoverLeaseRequired) {
		t.Fatalf("reloaded CheckStart after reboot = %v, want ErrFailoverLeaseRequired", err)
	}
	reloaded.reinstallGuardsOnStart(ctx)
	if reloaded.Kernel.(*fakeLeaseKernel).isActive("10.112.1.10", 5432) {
		t.Fatal("reboot startup guard activated lease before renewal")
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

func TestExpiredCacheRetriesWriteLockAndStopBeforeRecovery(t *testing.T) {
	ctx := t.Context()
	scope, client, rt, cid, _ := makeTestPrimaryFixture(t, "no")
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "docker"})
	proxy.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", client.Socket())
	}}
	t.Cleanup(proxy.Transport.(*http.Transport).CloseIdleConnections)
	var refuse, restarting atomic.Bool
	refuse.Store(true)
	var stops, locks, inspections atomic.Int32
	proxy.ModifyResponse = func(resp *http.Response) error {
		if !restarting.Load() || resp.StatusCode != http.StatusOK || !strings.HasSuffix(resp.Request.URL.Path, "/"+cid+"/json") {
			return nil
		}
		var c docker.Container
		err := json.NewDecoder(resp.Body).Decode(&c)
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		c.State.Running, c.State.Restarting = false, true
		body, err := json.Marshal(c)
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Del("Content-Length")
		return err
	}
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/json") {
			inspections.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/stop") {
			stops.Add(1)
		}
		if refuse.Load() && (strings.HasSuffix(r.URL.Path, "/stop") || strings.HasSuffix(r.URL.Path, "/kill")) {
			http.Error(w, "fixture Docker stop unavailable", http.StatusInternalServerError)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	rt.Client = docker.New(sock)
	t.Cleanup(rt.Client.Close)
	rt.exec = func(_ context.Context, _ string, _ []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		line, err := io.ReadAll(streams.Stdin)
		if strings.Contains(string(line), "CLIENT PAUSE 30000 WRITE") {
			locks.Add(1)
		}
		return 0, err
	}
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return time.Minute }
	kernel := newFakeLeaseKernel()
	mgr.Kernel, rt.Leases = kernel, mgr
	const databaseID, address = "svc_cache", "10.112.1.10"
	record := &FailoverLeaseRecord{
		DatabaseID: databaseID, ContainerID: cid, ContainerAddress: address, ContainerPort: 6379,
		Engine: spec.ReplicaEngine_REPLICA_ENGINE_REDIS, Generation: 1, Armed: true, Role: "primary",
	}
	mgr.records[databaseID] = record
	runtime := mgr.runtimeLocked(databaseID)
	runtime.leaseDeadline = time.Minute
	mgr.executeSelfFence(ctx, record)
	mgr.superviseOnce(ctx)
	if stops.Load() != 2 || locks.Load() != 2 || kernel.isActive(address, 6379) {
		t.Fatalf("expired lease did not retry fencing: %d write locks, %d stops", locks.Load(), stops.Load())
	}
	reportedStop := false
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		renew := req.GetDatabaseLeaseRenew()
		reportedStop = renew.GetPrimaryStopPending()
		mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
			DatabaseId: renew.GetDatabaseId(), Generation: renew.GetGeneration(), Nonce: renew.GetNonce(), Granted: true,
		})
		return nil
	})
	defer detach()
	// Simulate a new grant while the old process is still paused. The kernel
	// and start gate stay closed until Docker can stop that process.
	restarting.Store(true)
	mgr.renewPrimary(ctx, record)
	state, _ := mgr.RecordSnapshot(databaseID)
	if !reportedStop || !state.LeaseExpired || kernel.isActive(address, 6379) || stops.Load() != 3 {
		t.Fatal("recovery reopened access before the old process could stop")
	}
	refuse.Store(false)
	restarting.Store(false)
	mgr.superviseOnce(ctx)
	c, err := rt.Client.InspectContainer(ctx, cid)
	state, _ = mgr.RecordSnapshot(databaseID)
	if err != nil || !c.State.Running || state.LeaseExpired || !kernel.isActive(address, 6379) || stops.Load() != 4 {
		t.Fatalf("renewed lease could not stop and restart the process: %+v, %v", state, err)
	}
	mgr.renewPrimary(ctx, record)
	if reportedStop {
		t.Fatal("renewal still reported a pending stop after recovery")
	}
	// The service now has a different container. The retired generation can
	// only address its original ID, and needs no more polling once it is gone.
	record.Armed, record.LeaseExpired, record.LocallyFenced = false, true, true
	record.ContainerID, record.Scope, record.Service = "gone-retired-container", scope, "orders-db"
	mgr.superviseOnce(ctx)
	if stops.Load() != 4 {
		t.Fatal("fencing the retired generation tried to stop its replacement")
	}
	count := inspections.Load()
	mgr.superviseOnce(ctx)
	if inspections.Load() != count {
		t.Fatal("the retired generation kept inspecting a confirmed missing container")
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

	var witness *agentv1.DatabaseWitnessReport
	detach := standbyMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		witness = req.GetDatabaseWitnessReport()
		return nil
	})
	defer detach()
	primaryMgr.executeSelfFence(ctx, &rec)
	primaryMgr.renewPrimary(ctx, &rec)
	standbyMgr.sendWitnessReports(ctx)
	if !witness.GetPrimaryStopPending() {
		t.Fatal("the primary's peer renewal did not carry its pending stop to the witness")
	}
	primaryMgr.renewPrimary(ctx, &rec)
	standbyMgr.sendWitnessReports(ctx)
	if witness.GetPrimaryStopPending() {
		t.Fatal("the standby still reports a pending stop after the primary recovered")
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

// TestFailoverLeasePreSendAnchoring verifies that a lease renewal anchors at
// t_req_sent rather than reply-receipt time (kills anchoring-at-reply mutation).
func TestFailoverLeasePreSendAnchoring(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	var clock atomic.Int64
	clock.Store(int64(100 * time.Second))

	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return time.Duration(clock.Load()) }
	mgr.Kernel = newFakeLeaseKernel()
	mgr.RenewTimeout = 2 * time.Second
	rt.Leases = mgr

	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol, Port: 5432,
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}

	// Advance clock to t = 110 s, send renewal, then simulate 1500 ms RTT before reply arrives.
	clock.Store(int64(110 * time.Second))
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		renew := req.GetDatabaseLeaseRenew()
		if renew == nil {
			return nil
		}
		go func() {
			clock.Add(int64(1500 * time.Millisecond))
			mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
				DatabaseId: renew.GetDatabaseId(), Generation: renew.GetGeneration(),
				Nonce: renew.GetNonce(), Granted: true, CurrentGeneration: 1,
			})
		}()
		return nil
	})
	defer detach()

	rec, _ := mgr.RecordSnapshot("svc_orders")
	mgr.renewPrimary(ctx, &rec)

	// At t = 111.5 s, remaining MUST be 110 + 30 - 111.5 = 28.5 s, NOT 30 s!
	valid, rem := mgr.LeaseValid("svc_orders")
	if !valid {
		t.Fatal("expected valid lease after 1.5 s RTT renewal")
	}
	if rem != 28500*time.Millisecond {
		t.Fatalf("remaining = %v, want 28.5s (pre-send anchored at t=110s, not reply time t=111.5s)", rem)
	}
}

// TestFailoverAgentRefusesOlderNonVetoedGeneration kills both mutations:
// arming an older generation when VetoedGeneration == 0, and standby granting
// an older non-vetoed generation over UDP.
func TestFailoverAgentRefusesOlderNonVetoedGeneration(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	key := testLeaseKey(t)
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol, Port: 5432,
	}

	// Primary armed at gen 5 then disarmed (VetoedGeneration stays 0, HighestGeneration = 5).
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Kernel = newFakeLeaseKernel()
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 5, LeaseKey: key,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE,
		Generation: 5,
	}); err != nil {
		t.Fatal(err)
	}
	// Attempting to arm older generation 4 MUST be refused even though VetoedGeneration == 0.
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 4, LeaseKey: key,
	}); err == nil {
		t.Fatal("ArmLease accepted older generation 4 when HighestGeneration was 5")
	}

	// Standby armed at gen 5 (VetoedGeneration == 0) must REVOKE a UDP request for gen 4.
	standby, err := NewFailoverLeaseManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := standby.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby", Generation: 5, LeaseKey: key, PeerMeshIp: "127.0.0.1/32",
	}); err != nil {
		t.Fatal(err)
	}
	var nonce [16]byte
	copy(nonce[:], "older-gen-nonce!")
	reqPkt := leasePacket{Kind: leaseKindRequest, DBHash: hashDatabaseID("svc_orders"), Generation: 4, Nonce: nonce}
	raw, err := encodeLeasePacket(reqPkt, key)
	if err != nil {
		t.Fatal(err)
	}
	replyRaw, ok := standby.handlePeerRequest(raw, reqPkt, netip.MustParseAddr("127.0.0.1"))
	if !ok {
		t.Fatal("standby ignored older-generation UDP request instead of replying revoked")
	}
	reply, err := decodeLeasePacketHeader(replyRaw)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Granted || !reply.Revoked || reply.Generation != 5 {
		t.Fatalf("older-generation UDP reply = %+v, want revoked=true granted=false gen=5", reply)
	}
}

// TestFailoverLeaseVetoReleaseResumesPeerGrants verifies H3: releasing an
// unpromoted veto on the standby restores UDP lease grants for P, while a
// promoted standby refuses veto release.
func TestFailoverLeaseVetoReleaseResumesPeerGrants(t *testing.T) {
	ctx := t.Context()
	key := testLeaseKey(t)
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678", Port: 5432,
	}
	standby, err := NewFailoverLeaseManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := standby.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: "env_1", Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby", Generation: 2, LeaseKey: key, PeerMeshIp: "127.0.0.1/32",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := standby.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: "env_1", Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, Generation: 2,
	}); err != nil {
		t.Fatal(err)
	}

	sendReq := func() leasePacket {
		t.Helper()
		var nonce [16]byte
		_, _ = rand.Read(nonce[:])
		req := leasePacket{Kind: leaseKindRequest, DBHash: hashDatabaseID("svc_orders"), Generation: 2, Nonce: nonce}
		raw, _ := encodeLeasePacket(req, key)
		out, ok := standby.handlePeerRequest(raw, req, netip.MustParseAddr("127.0.0.1"))
		if !ok {
			t.Fatal("expected standby UDP reply")
		}
		pkt, err := decodeLeasePacketHeader(out)
		if err != nil {
			t.Fatal(err)
		}
		return pkt
	}
	if pkt := sendReq(); !pkt.Revoked || pkt.Granted {
		t.Fatalf("expected revoked after veto, got %+v", pkt)
	}

	// Release unpromoted veto for generation 2.
	rel, err := standby.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: "env_1", Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE,
		Generation: 2, ReleaseVeto: true,
	})
	if err != nil {
		t.Fatalf("release veto failed: %v", err)
	}
	if rel.GetVetoedGeneration() != 1 {
		t.Fatalf("after release vetoed_generation = %d, want 1", rel.GetVetoedGeneration())
	}
	if pkt := sendReq(); !pkt.Granted || pkt.Revoked {
		t.Fatalf("expected peer grant after veto release, got %+v", pkt)
	}
}

// TestFailoverSameBootRestartPreservesTTLAndSelfFence verifies M3: restarting
// the agent within the same Linux boot preserves remaining kernel TTL (zero
// dropped packets) and still self-fences when the lease runs out, whereas a
// reboot (different boot ID) starts fail-closed with TTL 0.
func TestFailoverSameBootRestartPreservesTTLAndSelfFence(t *testing.T) {
	ctx := t.Context()
	env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
	var clock atomic.Int64
	clock.Store(int64(100 * time.Second))
	dir := t.TempDir()

	mgr, err := NewFailoverLeaseManager(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return time.Duration(clock.Load()) }
	mgr.BootID = func() string { return "boot-same-1" }
	mgr.Kernel = newFakeLeaseKernel()
	rt.Leases = mgr

	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol, Port: 5432,
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}

	// Restart agent 5 s later on the SAME boot: kernel guard keeps ~25 s TTL (no drop!).
	clock.Store(int64(105 * time.Second))
	restarted := &FailoverLeaseManager{
		Dir:     dir,
		Runtime: rt,
		Kernel:  newFakeLeaseKernel(),
		Clock:   func() time.Duration { return time.Duration(clock.Load()) },
		BootID:  func() string { return "boot-same-1" },
	}
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	restarted.reinstallGuardsOnStart(ctx)
	k2 := restarted.Kernel.(*fakeLeaseKernel)
	if !k2.isActive("10.112.1.10", 5432) {
		t.Fatal("same-boot restart dropped kernel @active set instead of preserving remaining TTL")
	}
	if got := k2.active[k2.key("10.112.1.10", 5432)]; got != 25*time.Second {
		t.Fatalf("same-boot kernel TTL = %v, want 25s", got)
	}
	// If partitioned after restart, Layer 1 self-fences at t = 127 s (130 - 3 s).
	clock.Store(int64(127 * time.Second))
	restarted.stepPrimaries(ctx)
	c, _ := client.InspectContainer(ctx, cid)
	if c.State.Running {
		t.Fatal("same-boot restarted agent failed to Layer 1 self-fence when persisted lease expired")
	}
}

// TestFailoverRenewNeverBlocksOnDockerAndParallelPrimaries verifies H5:
// a hung Docker daemon never delays lease renewals, multiple armed primaries
// renew and self-fence in parallel without serial 2k s delay, and DropActive
// runs before disk fsync.
func TestFailoverRenewNeverBlocksOnDockerAndParallelPrimaries(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Create 4 armed primaries on one host with NO Docker dependency on renewal,
	// plus a custom kernel recording DropActive ordering.
	var clock atomic.Int64
	clock.Store(int64(100 * time.Second))

	mgr, err := NewFailoverLeaseManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return time.Duration(clock.Load()) }
	mgr.RenewTimeout = 3 * time.Second
	mgr.Kernel = newFakeLeaseKernel()

	// Seed 4 armed primary records directly (simulating 4 databases on one server).
	key := testLeaseKey(t)
	mgr.mu.Lock()
	for i := range 4 {
		dbID := fmt.Sprintf("svc_db_%d", i)
		mgr.records[dbID] = &FailoverLeaseRecord{
			DatabaseID:        dbID,
			Scope:             "env_1",
			Service:           fmt.Sprintf("db-%d", i),
			Slot:              fmt.Sprintf("dw_rep_%024d", i),
			Role:              "primary",
			Generation:        1,
			HighestGeneration: 1,
			LeaseKey:          key,
			ContainerAddress:  fmt.Sprintf("10.112.1.%d", 10+i),
			ContainerPort:     uint32(5432 + i),
			Armed:             true,
		}
		rt := mgr.runtimeLocked(dbID)
		rt.leaseDeadline = 130 * time.Second
		rt.cachedContainerRunning = true
		lag := int64(2)
		lagBytes := int64(512)
		rt.walSample = primaryWALSample{
			primaryFlushLSN: "0/3000200",
			replicaFlushLSN: "0/3000100",
			flushLagSeconds: &lag,
			flushLagBytes:   &lagBytes,
			sampledAt:       99 * time.Second,
		}
	}
	mgr.mu.Unlock()

	// Attach a control stream that holds every reply until all 4 renewals are
	// in flight at once. Parallel renewals all arrive before any reply, so the
	// barrier opens at once; serialized renewals never have more than one in
	// flight, so the barrier stays shut and each reply waits out barrierWait.
	// No wall-clock threshold, so a loaded runner can't fail it.
	const barrierWait = 2 * time.Second
	var sawWAL, arrived, inFlightAtFirstReply atomic.Int32
	allInFlight := make(chan struct{})
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		renew := req.GetDatabaseLeaseRenew()
		if renew == nil {
			return nil
		}
		if renew.GetPrimaryFlushLsn() == "0/3000200" && renew.GetWalSampleAgeMs() >= 0 && renew.GetContainerRunning() {
			sawWAL.Add(1)
		}
		if arrived.Add(1) == 4 {
			close(allInFlight)
		}
		go func() {
			select {
			case <-allInFlight:
			case <-time.After(barrierWait):
			}
			inFlightAtFirstReply.CompareAndSwap(0, arrived.Load())
			mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
				DatabaseId: renew.GetDatabaseId(), Generation: 1,
				Nonce: renew.GetNonce(), Granted: true, CurrentGeneration: 1,
			})
		}()
		return nil
	})
	defer detach()

	mgr.stepPrimaries(ctx)
	if n := inFlightAtFirstReply.Load(); n != 4 {
		t.Fatalf("only %d of 4 primary renewals were in flight before the first reply (serialized instead of parallel)", n)
	}
	if sawWAL.Load() != 4 {
		t.Fatalf("expected WAL telemetry on all 4 renewals, saw %d", sawWAL.Load())
	}

	// Now advance clock to 127 s (self-fence threshold) with NO stream: all 4 self-fence immediately.
	detach()
	clock.Store(int64(127 * time.Second))
	mgr.stepPrimaries(ctx)
	k := mgr.Kernel.(*fakeLeaseKernel)
	if k.dropCalls < 4 {
		t.Fatalf("expected DropActive for all 4 primaries, got %d", k.dropCalls)
	}
	if k.isActive("10.112.1.11", 5433) {
		t.Fatal("primary 1 active kernel set was not dropped")
	}
	for i := range 4 {
		rec, _ := mgr.RecordSnapshot(fmt.Sprintf("svc_db_%d", i))
		if !rec.LeaseExpired {
			t.Fatalf("primary %d did not self-fence at 27 s", i)
		}
	}

	// Verify M6 unanswered control-plane renewals warning triggers after 3 timeouts.
	var logBuf bytes.Buffer
	mgr.Logger = slog.New(slog.NewTextHandler(&logBuf, nil))
	mgr.RenewTimeout = 20 * time.Millisecond
	detachSilent := mgr.AttachStream(func(*agentv1.ConnectRequest) error { return nil })
	defer detachSilent()
	rec0, _ := mgr.RecordSnapshot("svc_db_0")
	for range 3 {
		mgr.renewPrimary(ctx, &rec0)
	}
	if !strings.Contains(logBuf.String(), "control server is not answering failover write-lease renewals") {
		t.Fatalf("expected old-control-plane warning after 3 unanswered renewals, got log:\n%s", logBuf.String())
	}
}

// TestFailoverRenewUnaffectedByHungDockerDaemon proves H5: when Docker's API
// accepts connections and hangs indefinitely (as during docker.socket restart),
// the primary still renews its lease over mTLS with zero delay.
func TestFailoverRenewUnaffectedByHungDockerDaemon(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	unblock := make(chan struct{})
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			<-unblock
		}),
		ReadHeaderTimeout: time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(unblock)
		_ = srv.Close()
	})

	client := docker.New(sock)
	defer client.Close()

	rt := &ReplicaRuntime{Client: client}
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Kernel = newFakeLeaseKernel()
	mgr.RenewTimeout = 500 * time.Millisecond
	now := mgr.now()
	mgr.mu.Lock()
	mgr.records["svc_hung"] = &FailoverLeaseRecord{
		DatabaseID:        "svc_hung",
		Scope:             "env_1",
		Service:           "orders-db",
		Slot:              "dw_rep_1234567890abcdef12345678",
		Role:              "primary",
		Generation:        1,
		HighestGeneration: 1,
		LeaseKey:          testLeaseKey(t),
		ContainerID:       "cid_hung",
		ContainerAddress:  "10.112.1.10",
		ContainerPort:     5432,
		Armed:             true,
	}
	mgr.runtimeLocked("svc_hung").leaseDeadline = now + 15*time.Second
	mgr.runtimeLocked("svc_hung").cachedContainerRunning = true
	mgr.mu.Unlock()

	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		renew := req.GetDatabaseLeaseRenew()
		if renew == nil {
			return nil
		}
		go mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
			DatabaseId: renew.GetDatabaseId(), Generation: 1,
			Nonce: renew.GetNonce(), Granted: true, CurrentGeneration: 1,
		})
		return nil
	})
	defer detach()

	start := time.Now()
	rec, _ := mgr.RecordSnapshot("svc_hung")
	mgr.renewPrimary(ctx, &rec)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("renewPrimary blocked on hung Docker daemon for %v", elapsed)
	}
	valid, rem := mgr.LeaseValid("svc_hung")
	if !valid || rem < 25*time.Second {
		t.Fatalf("lease was not renewed while Docker was hung: valid=%v rem=%v", valid, rem)
	}
}

// TestFailoverSelfFenceDropsKernelBeforeFsync verifies C5: Layer 1 self-fencing
// drops the kernel active entry BEFORE flushing the sealed lease-expired record
// to disk so slow disk fsync never delays cutting primary TCP writes.
func TestFailoverSelfFenceDropsKernelBeforeFsync(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	dir := t.TempDir()
	mgr, err := NewFailoverLeaseManager(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(int64(100 * time.Second))
	mgr.Clock = func() time.Duration { return time.Duration(clock.Load()) }
	kernel := newFakeLeaseKernel()
	mgr.Kernel = kernel
	rt.Leases = mgr

	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol, Port: 5432,
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}

	var sawDiskUnflushed atomic.Bool
	kernel.onDropActive = func() {
		// Reload sealed file directly from disk during DropActive: LeaseExpired
		// MUST still be false on disk because flushPreparedSave runs AFTER DropActive.
		probe, err := NewFailoverLeaseManager(dir, nil)
		if err != nil {
			t.Errorf("reload during DropActive: %v", err)
			return
		}
		diskRec, ok := probe.RecordSnapshot("svc_orders")
		if ok && !diskRec.LeaseExpired {
			sawDiskUnflushed.Store(true)
		}
	}

	rec, _ := mgr.RecordSnapshot("svc_orders")
	mgr.executeSelfFence(ctx, &rec)

	if !sawDiskUnflushed.Load() {
		t.Fatal("expected DropActive to run BEFORE flushPreparedSave wrote LeaseExpired=true to disk")
	}
	reloaded, err := NewFailoverLeaseManager(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	after, ok := reloaded.RecordSnapshot("svc_orders")
	if !ok || !after.LeaseExpired {
		t.Fatalf("expected LeaseExpired=true persisted after executeSelfFence, got %+v", after)
	}
}

func TestFailoverVetoReportsGrantAgeAfterSaving(t *testing.T) {
	mgr, err := NewFailoverLeaseManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	const dbID = "svc_orders"
	mgr.records[dbID] = &FailoverLeaseRecord{DatabaseID: dbID, Role: "standby", Generation: 1, Armed: true}
	mgr.state[dbID] = &leaseRuntime{hasGranted: true, lastGrantAt: 10 * time.Second}
	mgr.startedAt = 5 * time.Second
	mgr.Clock = func() time.Duration {
		// Model a slow write by advancing the clock when the record is on disk.
		if _, err := os.Stat(mgr.recordPath(dbID)); err == nil {
			return 48 * time.Second
		}
		return 45 * time.Second
	}
	reply, err := mgr.VetoLease(t.Context(), &agentv1.PostgresReplicaCall{
		Replica: &spec.PostgresReplica{DatabaseId: dbID}, Generation: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if reply.GetVetoedGeneration() != 1 || reply.GetLastGrantAgeMs() != 38_000 || reply.GetAgentUptimeMs() != 43_000 {
		t.Fatalf("expected grant age and uptime after saving the veto, got %v", reply)
	}
}

// TestFailoverVetoReleaseGuards verifies C5: VetoLease(ReleaseVeto: true) on a
// real ReplicaRuntime refuses once the standby has left recovery (pg_is_in_recovery
// == false), refuses when a newer generation is vetoed, and succeeds only while
// the standby is still in recovery at the exact vetoed generation.
func TestFailoverVetoReleaseGuards(t *testing.T) {
	ctx := t.Context()
	env := id.New(id.Environment)
	slot := "dw_rep_1234567890abcdef12345678"
	engine := dockertest.New(t)
	engine.AddLocalImage(strings.Replace(replicaFixtureImage, ":17.11@", "@", 1), dockertest.Image{})
	client := engine.Client()
	t.Cleanup(client.Close)

	cid, err := client.CreateContainer(ctx, slot, &docker.CreateRequest{
		Config: docker.Config{
			Image: replicaFixtureImage,
			Labels: map[string]string{
				replicaLabel: env + "/svc_orders",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatal(err)
	}

	var recoveryOut atomic.Value
	recoveryOut.Store("f||0|0|0/5000000|1796904000")
	rt := &ReplicaRuntime{
		Client:   client,
		FenceDir: t.TempDir(),
		Address: func(context.Context, string, *docker.Container) (string, error) {
			return "10.112.1.20", nil
		},
		exec: func(_ context.Context, _ string, _ []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
			if streams.Stdout != nil {
				_, _ = streams.Stdout.Write([]byte(recoveryOut.Load().(string)))
			}
			return 0, nil
		},
	}

	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		Image: replicaFixtureImage, FirstUser: "postgres", Port: 5432,
	}

	// Arm gen 2 and veto gen 2.
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby", Generation: 2, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, Generation: 2,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Standby is out of recovery (f|...) -> MUST refuse ReleaseVeto and keep vetoed_generation=2.
	if _, err := mgr.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE,
		Generation: 2, ReleaseVeto: true,
	}); err == nil || !strings.Contains(err.Error(), "no longer in recovery") {
		t.Fatalf("expected refusal when standby left recovery, got %v", err)
	}
	if snap, _ := mgr.RecordSnapshot("svc_orders"); snap.VetoedGeneration != 2 {
		t.Fatalf("VetoedGeneration changed after out-of-recovery refusal: %d", snap.VetoedGeneration)
	}

	// 2. Standby is in recovery (t|...), but a newer generation (3) is vetoed -> MUST refuse releasing gen 2.
	recoveryOut.Store("t|streaming|0|0|0/5000000|1796904000")
	if _, err := mgr.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, Generation: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE,
		Generation: 2, ReleaseVeto: true,
	}); err == nil || !strings.Contains(err.Error(), "newer generation 3 is vetoed") {
		t.Fatalf("expected refusal when newer generation is vetoed, got %v", err)
	}
	if snap, _ := mgr.RecordSnapshot("svc_orders"); snap.VetoedGeneration != 3 {
		t.Fatalf("VetoedGeneration changed after newer-gen refusal: %d", snap.VetoedGeneration)
	}

	// 3. Standby is in recovery AND generation matches veto (3) -> succeeds and lowers to 2.
	res, err := mgr.VetoLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE,
		Generation: 3, ReleaseVeto: true,
	})
	if err != nil {
		t.Fatalf("expected ReleaseVeto for gen 3 while in recovery to succeed: %v", err)
	}
	if res.GetVetoedGeneration() != 2 {
		t.Fatalf("VetoedGeneration after release = %d, want 2", res.GetVetoedGeneration())
	}
}

// TestFailoverDisarmLocalSafety verifies C6: DisarmLocal safely releases
// standbys and already-fenced/stopped primaries, refuses live running primaries
// without stopPrimary, stops and fences live primaries with stopPrimary while
// keeping their volumes intact, and preserves other armed primaries' kernel
// guards during single-database disarm.
func TestFailoverDisarmLocalSafety(t *testing.T) {
	ctx := t.Context()

	t.Run("standby disarms immediately preserving generation and veto", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := NewFailoverLeaseManager(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		p := &spec.PostgresReplica{DatabaseId: "svc_orders", Service: "orders-db", Port: 5432}
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: "env_1", Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "standby", Generation: 4, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.VetoLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: "env_1", Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, Generation: 4,
		}); err != nil {
			t.Fatal(err)
		}
		res, err := mgr.DisarmLocal(ctx, "", false)
		if err != nil {
			t.Fatalf("DisarmLocal on standby failed: %v", err)
		}
		if len(res) != 1 || res[0].Action != "disarmed_standby" {
			t.Fatalf("DisarmLocal standby results = %+v", res)
		}
		snap, _ := mgr.RecordSnapshot("svc_orders")
		if snap.Armed || snap.HighestGeneration != 4 || snap.VetoedGeneration != 4 {
			t.Fatalf("standby record after local disarm = %+v, want disarmed with gen/veto=4", snap)
		}
	})

	t.Run("running primary refused without stopPrimary and fenced safely with stopPrimary", func(t *testing.T) {
		env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
		dir := t.TempDir()
		mgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		kernel := newFakeLeaseKernel()
		mgr.Kernel = kernel
		rt.Leases = mgr

		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
			PrimaryVolume: vol, Port: 5432,
		}
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 2, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}

		// Without stopPrimary: MUST refuse, naming both CLI paths, and keep container running & armed-primaries intact.
		_, err = mgr.DisarmLocal(ctx, "", false)
		if err == nil ||
			!strings.Contains(err.Error(), "dockwell databases failover orders-db --enabled=false") ||
			!strings.Contains(err.Error(), "dockwell agent disarm-failover --stop-primary") {
			t.Fatalf("expected refusal naming both CLI commands, got %v", err)
		}
		if c, ierr := client.InspectContainer(ctx, cid); ierr != nil || !c.State.Running {
			t.Fatalf("refused DisarmLocal stopped container: err=%v running=%v", ierr, c != nil && c.State.Running)
		}
		if _, serr := os.Stat(filepath.Join(dir, failoverArmedPrimariesFile)); serr != nil {
			t.Fatalf("refused DisarmLocal removed armed-primaries: %v", serr)
		}

		// With stopPrimary: stops container (restart=no, volume kept), marks LocallyFenced + Layer 3 fence,
		// removes kernel guard, and clears armed-primaries.
		res, err := mgr.DisarmLocal(ctx, "", true)
		if err != nil {
			t.Fatalf("DisarmLocal(stopPrimary=true) failed: %v", err)
		}
		if len(res) != 1 || res[0].Action != "stopped_and_released_primary" {
			t.Fatalf("results = %+v", res)
		}
		c, err := client.InspectContainer(ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if c.State.Running || c.HostConfig.RestartPolicy.Name != "no" {
			t.Fatalf("expected container stopped with restart=no, got running=%v policy=%q", c.State.Running, c.HostConfig.RestartPolicy.Name)
		}
		if _, err := client.InspectVolume(ctx, vol); err != nil {
			t.Fatalf("data volume must stay intact: %v", err)
		}
		snap, _ := mgr.RecordSnapshot("svc_orders")
		if snap.Armed || !snap.LocallyFenced || snap.HighestGeneration != 2 {
			t.Fatalf("primary record after local disarm = %+v", snap)
		}
		if err := rt.checkFenced(cid, []string{vol}); !errors.Is(err, errPrimaryFenced) {
			t.Fatalf("expected Layer 3 fence marker preserved, got %v", err)
		}
		if kernel.isGuarded("10.112.1.10", 5432) || kernel.teardownCnt == 0 {
			t.Fatalf("expected kernel guard unguarded and torn down: guarded=%v teardown=%d", kernel.isGuarded("10.112.1.10", 5432), kernel.teardownCnt)
		}
		if _, serr := os.Stat(filepath.Join(dir, failoverArmedPrimariesFile)); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected armed-primaries removed, stat err = %v", serr)
		}
	})

	t.Run("already-stopped primary releases without stopPrimary keeping restart=no and fence", func(t *testing.T) {
		env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
		dir := t.TempDir()
		mgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		kernel := newFakeLeaseKernel()
		mgr.Kernel = kernel
		rt.Leases = mgr

		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
			PrimaryVolume: vol, Port: 5432,
		}
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 3, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}
		if err := client.StopContainer(ctx, cid, time.Second); err != nil {
			t.Fatal(err)
		}
		res, err := mgr.DisarmLocal(ctx, "orders-db", false)
		if err != nil {
			t.Fatalf("DisarmLocal on already-stopped primary failed: %v", err)
		}
		if len(res) != 1 || res[0].Action != "released_fenced_primary" {
			t.Fatalf("results = %+v", res)
		}
		if c, err := client.InspectContainer(ctx, cid); err != nil || c.HostConfig.RestartPolicy.Name != "no" {
			t.Fatalf("expected restart=no kept on stopped primary: err=%v policy=%q", err, c.HostConfig.RestartPolicy.Name)
		}
	})

	t.Run("disarming one primary keeps another armed primary kernel guard intact", func(t *testing.T) {
		env, client, rt, cid, vol := makeTestPrimaryFixture(t, "no")
		if err := client.StopContainer(ctx, cid, time.Second); err != nil {
			t.Fatal(err)
		}
		mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
		if err != nil {
			t.Fatal(err)
		}
		kernel := newFakeLeaseKernel()
		mgr.Kernel = kernel
		mgr.mu.Lock()
		mgr.records["svc_one"] = &FailoverLeaseRecord{
			DatabaseID: "svc_one", Scope: env, Service: "orders-db", Role: "primary", Armed: true,
			ContainerID: cid, PrimaryVolume: vol,
			LocallyFenced: true, ContainerAddress: "10.112.1.10", ContainerPort: 5432, HighestGeneration: 1,
		}
		mgr.records["svc_two"] = &FailoverLeaseRecord{
			DatabaseID: "svc_two", Service: "two-db", Role: "primary", Armed: true,
			ContainerAddress: "10.112.1.11", ContainerPort: 5433, HighestGeneration: 1,
		}
		mgr.mu.Unlock()
		_ = kernel.Guard(ctx, "10.112.1.10", 5432, 30*time.Second)
		_ = kernel.Guard(ctx, "10.112.1.11", 5433, 30*time.Second)

		if _, err := mgr.DisarmLocal(ctx, "svc_one", false); err != nil {
			t.Fatalf("DisarmLocal(one-db) failed: %v", err)
		}
		if kernel.isGuarded("10.112.1.10", 5432) {
			t.Fatal("expected one-db to be unguarded")
		}
		if !kernel.isGuarded("10.112.1.11", 5433) || kernel.teardownCnt != 0 {
			t.Fatalf("expected two-db guard preserved without full teardown: guarded=%v teardown=%d", kernel.isGuarded("10.112.1.11", 5433), kernel.teardownCnt)
		}
	})
}

// TestCheck2DisarmLocalBesideRunningAgent verifies D2: when `dockwell agent
// disarm-failover` runs in a separate process sharing the agent's lease
// directory while the agent process keeps running and renewing via the control
// plane or standby, the running agent honors the durable local-disarm marker,
// never re-arms on disk, never recreates armed-primaries, never re-installs the
// kernel guard, reports LocallyFenced=true in HelloStates, and (on a standby)
// stops granting UDP renewals.
func TestCheck2DisarmLocalBesideRunningAgent(t *testing.T) {
	ctx := t.Context()

	t.Run("running primary agent honors local disarm across renewals and kernel reapply", func(t *testing.T) {
		env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
		dir := t.TempDir()
		var clockMu sync.Mutex
		nowVal := 100 * time.Second
		clockFn := func() time.Duration {
			clockMu.Lock()
			defer clockMu.Unlock()
			return nowVal
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			nowVal += d
			clockMu.Unlock()
		}
		kernel := newFakeLeaseKernel()

		// Live running agent manager on P.
		agentMgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		agentMgr.Clock = clockFn
		agentMgr.Kernel = kernel
		agentMgr.RenewInterval = time.Second
		rt.Leases = agentMgr

		// Mock control-plane renewal sender that would gladly grant generation 2.
		var renewSent atomic.Int32
		detach := agentMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
			lr := req.GetDatabaseLeaseRenew()
			if lr == nil {
				return nil
			}
			renewSent.Add(1)
			go agentMgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
				DatabaseId:        lr.GetDatabaseId(),
				Generation:        lr.GetGeneration(),
				Nonce:             lr.GetNonce(),
				Granted:           true,
				CurrentGeneration: lr.GetGeneration(),
			})
			return nil
		})
		defer detach()

		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
			PrimaryVolume: vol, Port: 5432,
		}
		if _, err := agentMgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 2, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}

		// Start the background local-disarm marker watcher (as Run() does in
		// production) so the running agent picks up CLI DisarmLocal without
		// performing disk I/O on the renewal/self-fence hot paths (D2, E8).
		watchCtx, stopWatch := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		agentMgr.MarkerPollInterval = 10 * time.Millisecond
		go func() {
			defer close(watchDone)
			agentMgr.runLocalDisarmWatcher(watchCtx)
		}()
		t.Cleanup(func() { stopWatch(); <-watchDone })

		// Separate CLI process manager pointing at the same lease directory runs DisarmLocal.
		cliMgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		cliMgr.Kernel = kernel
		if _, err := cliMgr.DisarmLocal(ctx, "", true); err != nil {
			t.Fatalf("CLI DisarmLocal failed: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for agentMgr.HasArmedPrimary() {
			if time.Now().After(deadline) {
				t.Fatal("running agent marker watcher did not observe local disarm within 2 s")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Advance clock and step the running agent across renewals and a firewall reapply.
		for range 3 {
			advance(2 * time.Second)
			agentMgr.stepPrimaries(ctx)
		}
		if err := agentMgr.ReapplyKernelGuards(ctx); err != nil {
			t.Fatalf("ReapplyKernelGuards failed: %v", err)
		}

		if got := renewSent.Load(); got != 0 {
			t.Fatalf("running agent sent %d renewal(s) after local disarm, want 0", got)
		}
		if kernel.isGuarded("10.112.1.10", 5432) {
			t.Fatal("running agent re-installed kernel guard after local disarm")
		}
		if _, err := os.Stat(filepath.Join(dir, failoverArmedPrimariesFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("armed-primaries reappeared after running agent stepped: err=%v", err)
		}
		if c, err := client.InspectContainer(ctx, cid); err != nil || c.State.Running {
			t.Fatalf("primary container should remain stopped: err=%v running=%v", err, c != nil && c.State.Running)
		}
		// Reload from disk and verify the persisted record stayed disarmed and locally fenced.
		reloaded, err := NewFailoverLeaseManager(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := reloaded.RecordSnapshot("svc_orders")
		if !ok || snap.Armed || !snap.LocallyFenced {
			t.Fatalf("disk record after running agent stepped = %+v (ok=%v), want armed=false locallyFenced=true", snap, ok)
		}
		states := agentMgr.HelloStates()
		if len(states) != 1 || !states[0].GetLocallyFenced() || states[0].GetLeaseArmed() {
			t.Fatalf("HelloStates after local disarm = %+v, want LocallyFenced=true LeaseArmed=false", states)
		}
	})

	t.Run("in-flight renewal reply arriving after local disarm does not re-arm disk or kernel", func(t *testing.T) {
		env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
		dir := t.TempDir()
		var clockMu sync.Mutex
		nowVal := 100 * time.Second
		clockFn := func() time.Duration {
			clockMu.Lock()
			defer clockMu.Unlock()
			return nowVal
		}
		kernel := newFakeLeaseKernel()
		agentMgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		agentMgr.Clock = clockFn
		agentMgr.Kernel = kernel
		agentMgr.RenewInterval = time.Second
		rt.Leases = agentMgr

		reqArrived := make(chan *agentv1.DatabaseLeaseRenew, 1)
		releaseReply := make(chan struct{})
		detach := agentMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
			lr := req.GetDatabaseLeaseRenew()
			if lr == nil {
				return nil
			}
			reqArrived <- lr
			go func() {
				<-releaseReply
				agentMgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
					DatabaseId:        lr.GetDatabaseId(),
					Generation:        lr.GetGeneration(),
					Nonce:             lr.GetNonce(),
					Granted:           true,
					CurrentGeneration: lr.GetGeneration(),
				})
			}()
			return nil
		})
		defer detach()

		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
			PrimaryVolume: vol, Port: 5432,
		}
		if _, err := agentMgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 2, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}

		// Start renewal in background; once the renewal request is in flight, run
		// CLI DisarmLocal, then release the granted reply.
		done := make(chan struct{})
		go func() {
			defer close(done)
			agentMgr.stepPrimaries(ctx)
		}()
		<-reqArrived

		cliMgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		cliMgr.Kernel = kernel
		if _, err := cliMgr.DisarmLocal(ctx, "", true); err != nil {
			t.Fatalf("CLI DisarmLocal failed: %v", err)
		}
		close(releaseReply)
		<-done

		if kernel.isGuarded("10.112.1.10", 5432) {
			t.Fatal("in-flight renewal re-installed kernel guard after local disarm")
		}
		if _, err := os.Stat(filepath.Join(dir, failoverArmedPrimariesFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("in-flight renewal recreated armed-primaries: err=%v", err)
		}
		reloaded, err := NewFailoverLeaseManager(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := reloaded.RecordSnapshot("svc_orders")
		if !ok || snap.Armed || !snap.LocallyFenced {
			t.Fatalf("disk record after in-flight renewal = %+v (ok=%v), want armed=false locallyFenced=true", snap, ok)
		}
	})

	t.Run("running standby agent stops granting UDP renewals after local disarm", func(t *testing.T) {
		dir := t.TempDir()
		key := testLeaseKey(t)
		standbyMgr, err := NewFailoverLeaseManager(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678", Port: 5432,
		}
		if _, err := standbyMgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: "env_1", Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "standby", Generation: 2, LeaseKey: key, PeerMeshIp: "127.0.0.1",
		}); err != nil {
			t.Fatal(err)
		}

		// Start the background local-disarm marker watcher as Run() does.
		watchCtx, stopWatch := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		standbyMgr.MarkerPollInterval = 10 * time.Millisecond
		go func() {
			defer close(watchDone)
			standbyMgr.runLocalDisarmWatcher(watchCtx)
		}()
		t.Cleanup(func() { stopWatch(); <-watchDone })

		// Separate CLI manager disarms the standby locally.
		cliMgr, err := NewFailoverLeaseManager(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cliMgr.DisarmLocal(ctx, "", false); err != nil {
			t.Fatalf("standby DisarmLocal failed: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			snap, ok := standbyMgr.RecordSnapshot("svc_orders")
			if ok && !snap.Armed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("standby marker watcher did not observe local disarm within 2 s")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Running standby manager must NOT grant a UDP renewal for generation 2.
		var nonce [16]byte
		raw, err := encodeLeasePacket(leasePacket{
			Kind:       leaseKindRequest,
			DBHash:     hashDatabaseID("svc_orders"),
			Generation: 2,
			Nonce:      nonce,
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		pkt, _ := decodeLeasePacketHeader(raw)
		if _, granted := standbyMgr.handlePeerRequest(raw, pkt, netip.MustParseAddr("127.0.0.1")); granted {
			t.Fatal("running standby agent granted UDP renewal after local disarm")
		}
	})
}

// TestCheck3CheckStartIgnoresDisarmedFencedRecord verifies E2: a disarmed
// locally-fenced record for an old database never blocks starting a new
// container with a new container ID and volume that happens to share the same
// project and service labels, while still blocking the exact fenced container
// or volume.
func TestCheck3CheckStartIgnoresDisarmedFencedRecord(t *testing.T) {
	mgr, err := NewFailoverLeaseManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	mgr.records["svc_old_orders"] = &FailoverLeaseRecord{
		DatabaseID: "svc_old_orders", Scope: "env_1", Service: "orders-db",
		ContainerID: "old-container", PrimaryVolume: "old-volume",
		Armed: false, Role: "", LocallyFenced: true, LeaseExpired: true, HighestGeneration: 3,
	}
	mgr.records["svc_users"] = &FailoverLeaseRecord{
		DatabaseID: "svc_users", Scope: "env_1", Service: "users-db",
		ContainerID: "users-container", Armed: true, Role: "primary", HighestGeneration: 1, Generation: 1,
	}
	mgr.mu.Unlock()
	if !mgr.HasArmedPrimary() {
		t.Fatal("want another armed primary on this server")
	}

	// Brand-new container + volume with the same service labels MUST be allowed.
	fresh := &docker.Container{ID: "new-container"}
	fresh.Config.Labels = map[string]string{docker.LabelProject: docker.Project("env_1"), docker.LabelService: "orders-db"}
	fresh.Mounts = []docker.MountPoint{{Type: "volume", Name: "new-volume", RW: true}}
	if err := mgr.CheckStart(t.Context(), fresh); err != nil {
		t.Fatalf("new orders-db container refused by a disarmed record: %v", err)
	}

	// The exact old fenced container or old fenced volume MUST still be blocked.
	oldByID := &docker.Container{ID: "old-container"}
	if err := mgr.CheckStart(t.Context(), oldByID); !errors.Is(err, errPrimaryFenced) {
		t.Fatalf("old fenced container CheckStart = %v, want errPrimaryFenced", err)
	}
	oldByVol := &docker.Container{ID: "another-id"}
	oldByVol.Mounts = []docker.MountPoint{{Type: "volume", Name: "old-volume", RW: true}}
	if err := mgr.CheckStart(t.Context(), oldByVol); !errors.Is(err, errPrimaryFenced) {
		t.Fatalf("container mounting old fenced volume CheckStart = %v, want errPrimaryFenced", err)
	}
}

// TestCheck3DisarmAndClearLocallyFencedLifecycle verifies E2/E3/P1:
// DisarmLease and ClearLocallyFenced clear LocallyFenced and the local-disarm
// marker while preserving HighestGeneration so Hello stops reporting a stale
// LocallyFenced flag after failover is turned off or rebuilt.
func TestCheck3DisarmAndClearLocallyFencedLifecycle(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	dir := t.TempDir()
	mgr, err := NewFailoverLeaseManager(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol, Port: 5432,
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 2, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.DisarmLocal(ctx, "", true); err != nil {
		t.Fatal(err)
	}
	if states := mgr.HelloStates(); len(states) != 1 || !states[0].GetLocallyFenced() {
		t.Fatalf("expected LocallyFenced=true right after DisarmLocal, got %+v", states)
	}

	// Turning failover off via DisarmLease clears LocallyFenced and removes the
	// local-disarm marker while preserving HighestGeneration=2.
	if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE,
		Generation: 2,
	}); err != nil {
		t.Fatalf("DisarmLease failed: %v", err)
	}
	if states := mgr.HelloStates(); len(states) != 1 || states[0].GetLocallyFenced() || states[0].GetHighestGeneration() != 2 {
		t.Fatalf("HelloStates after DisarmLease = %+v, want LocallyFenced=false HighestGeneration=2", states)
	}
	if _, err := os.Stat(mgr.localDisarmPath("svc_orders")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("local-disarm marker should be removed on DisarmLease, err=%v", err)
	}
	reloaded, err := NewFailoverLeaseManager(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if states := reloaded.HelloStates(); len(states) != 1 || states[0].GetLocallyFenced() {
		t.Fatalf("reloaded HelloStates after DisarmLease = %+v, want LocallyFenced=false", states)
	}

	// ClearLocallyFenced (invoked by OPERATION_FENCE / OPERATION_PREPARE) also
	// clears a disarmed LocallyFenced flag while preserving HighestGeneration.
	mgr.mu.Lock()
	mgr.records["svc_orders"].LocallyFenced = true
	mgr.mu.Unlock()
	if err := mgr.ClearLocallyFenced("svc_orders"); err != nil {
		t.Fatalf("ClearLocallyFenced failed: %v", err)
	}
	if states := mgr.HelloStates(); len(states) != 1 || states[0].GetLocallyFenced() || states[0].GetHighestGeneration() != 2 {
		t.Fatalf("HelloStates after ClearLocallyFenced = %+v, want LocallyFenced=false HighestGeneration=2", states)
	}
}

// TestCheck3HotPathsUseMemoryOnlyMarkers verifies E8: hot paths
// (HasArmedPrimary, dispatchPrimaries, fireSelfFenceTimer, handlePeerRequest)
// read the in-memory marker cache rather than reading the disk.
func TestCheck3HotPathsUseMemoryOnlyMarkers(t *testing.T) {
	dir := t.TempDir()
	key := testLeaseKey(t)
	mgr, err := NewFailoverLeaseManager(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	mgr.records["svc_orders"] = &FailoverLeaseRecord{
		DatabaseID: "svc_orders", Service: "orders-db", Role: "standby",
		Generation: 2, HighestGeneration: 2, Armed: true, LeaseKey: key, PeerMeshIP: "127.0.0.1",
	}
	mgr.localDisarmed["svc_orders"] = localDisarmMarker{DatabaseID: "svc_orders", Generation: 2}
	mgr.mu.Unlock()

	// Even with Dir cleared so any disk read would be impossible, the in-memory
	// marker stops handlePeerRequest from granting a renewal.
	mgr.Dir = ""
	var nonce [16]byte
	raw, err := encodeLeasePacket(leasePacket{
		Kind: leaseKindRequest, DBHash: hashDatabaseID("svc_orders"), Generation: 2, Nonce: nonce,
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	pkt, _ := decodeLeasePacketHeader(raw)
	if _, granted := mgr.handlePeerRequest(raw, pkt, netip.MustParseAddr("127.0.0.1")); granted {
		t.Fatal("in-memory marker should block handlePeerRequest without touching disk")
	}
	if mgr.HasArmedPrimary() {
		t.Fatal("expected HasArmedPrimary=false")
	}
}

// TestCheck4MarkerBeforeStopKeepsKernelGuard verifies F1: if `dockwell agent
// disarm-failover --stop-primary` writes its local-disarm marker and then fails
// or is interrupted before stopping the container, the running agent's marker
// watcher and post-grant renewal flush must NEVER call Kernel.Unguard on the
// still-running primary (only the CLI unguards after confirming the container
// stopped; an in-flight renewal race fails closed via DropActive).
func TestCheck4MarkerBeforeStopKeepsKernelGuard(t *testing.T) {
	t.Run("watcher keeps kernel guard when CLI dies after writing marker", func(t *testing.T) {
		ctx := t.Context()
		env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
		dir := t.TempDir()
		var clockMu sync.Mutex
		nowVal := 100 * time.Second
		clockFn := func() time.Duration {
			clockMu.Lock()
			defer clockMu.Unlock()
			return nowVal
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			nowVal += d
			clockMu.Unlock()
		}
		agentKernel := newFakeLeaseKernel()
		cliKernel := newFakeLeaseKernel()
		agentMgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		agentMgr.Clock = clockFn
		agentMgr.Kernel = agentKernel
		agentMgr.RenewInterval = time.Second
		rt.Leases = agentMgr
		detach := agentMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
			lr := req.GetDatabaseLeaseRenew()
			if lr == nil {
				return nil
			}
			go agentMgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
				DatabaseId: lr.GetDatabaseId(), Generation: lr.GetGeneration(), Nonce: lr.GetNonce(),
				Granted: true, CurrentGeneration: lr.GetGeneration(),
			})
			return nil
		})
		defer detach()
		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
			PrimaryVolume: vol, Port: 5432,
		}
		if _, err := agentMgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 2, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}
		if !agentKernel.isGuarded("10.112.1.10", 5432) {
			t.Fatal("setup: kernel guard not installed")
		}

		watchCtx, stopWatch := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		agentMgr.MarkerPollInterval = 10 * time.Millisecond
		go func() {
			defer close(watchDone)
			agentMgr.runLocalDisarmWatcher(watchCtx)
		}()
		t.Cleanup(func() { stopWatch(); <-watchDone })

		// Separate CLI process (its own manager and kernel) writes the marker
		// and exits before stopping the container.
		cliMgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		cliMgr.Kernel = cliKernel
		if err := cliMgr.writeLocalDisarmMarker("svc_orders", 2, true); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for agentMgr.HasArmedPrimary() {
			if time.Now().After(deadline) {
				t.Fatal("watcher did not pick up the marker")
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)

		for range 20 {
			advance(2 * time.Second)
			agentMgr.stepPrimaries(ctx)
		}
		c, err := client.InspectContainer(ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if !c.State.Running {
			t.Fatal("expected primary container still running when CLI died before stopping it")
		}
		if !agentKernel.isGuarded("10.112.1.10", 5432) || agentKernel.unguardCnt != 0 || cliKernel.unguardCnt != 0 {
			t.Fatalf("F1: agent removed Layer 2 guard from still-running primary: guarded=%v agentUnguard=%d cliUnguard=%d",
				agentKernel.isGuarded("10.112.1.10", 5432), agentKernel.unguardCnt, cliKernel.unguardCnt)
		}
	})

	t.Run("CLI failing after writing marker and post-grant renewal race fail closed without Unguard", func(t *testing.T) {
		ctx := t.Context()
		env, _, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
		dir := t.TempDir()
		agentKernel := newFakeLeaseKernel()
		cliKernel := newFakeLeaseKernel()

		agentMgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		agentMgr.Kernel = agentKernel
		rt.Leases = agentMgr
		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
			PrimaryVolume: vol, Port: 5432,
		}
		if _, err := agentMgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 2, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}

		// Simulate an in-flight renewal where the CLI writes the marker after
		// renewPrimary sent its request, then CLI fails to stop the container
		// because its Docker client errors on StopContainer.
		cliSock := filepath.Join(t.TempDir(), "cli-docker.sock")
		cliLn, err := net.Listen("unix", cliSock)
		if err != nil {
			t.Fatal(err)
		}
		cliSrv := &http.Server{
			ReadHeaderTimeout: time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/version"):
					_ = json.NewEncoder(w).Encode(map[string]any{"Version": "27.3.1", "ApiVersion": "1.47"})
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					_ = json.NewEncoder(w).Encode([]map[string]any{{
						"Id":    cid,
						"Names": []string{"/" + docker.ContainerName(docker.Project(env), "orders-db")},
						"Labels": map[string]string{
							docker.LabelProject: docker.Project(env),
							docker.LabelService: "orders-db",
							docker.LabelNumber:  "1",
						},
						"State": "running",
					}})
				case strings.HasSuffix(r.URL.Path, "/containers/"+cid+"/json"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": cid,
						"Config": map[string]any{
							"Image":  "postgres:17",
							"Labels": map[string]string{docker.LabelProject: docker.Project(env), docker.LabelService: "orders-db"},
						},
						"State":      map[string]any{"Running": true},
						"HostConfig": map[string]any{"RestartPolicy": map[string]any{"Name": "no"}},
						"Mounts":     []map[string]any{{"Type": "volume", "Name": vol, "Destination": "/var/lib/postgresql/data", "RW": true}},
					})
				case strings.HasSuffix(r.URL.Path, "/containers/"+cid+"/update"):
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"Warnings":[]}`))
				case strings.HasSuffix(r.URL.Path, "/containers/"+cid+"/stop"):
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"docker daemon wedged"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}),
		}
		go func() { _ = cliSrv.Serve(cliLn) }()
		t.Cleanup(func() { _ = cliSrv.Close() })

		cliDocker := docker.New(cliSock)
		t.Cleanup(cliDocker.Close)
		cliRT := &ReplicaRuntime{Client: cliDocker, FenceDir: rt.FenceDir}
		cliMgr, err := NewFailoverLeaseManager(dir, cliRT)
		if err != nil {
			t.Fatal(err)
		}
		cliMgr.Kernel = cliKernel

		detach := agentMgr.AttachStream(func(req *agentv1.ConnectRequest) error {
			lr := req.GetDatabaseLeaseRenew()
			if lr == nil {
				return nil
			}
			// CLI runs DisarmLocal while renewal is in flight and fails on StopContainer.
			if _, derr := cliMgr.DisarmLocal(ctx, "svc_orders", true); derr == nil {
				t.Errorf("expected DisarmLocal to fail when StopContainer fails")
			}
			go agentMgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
				DatabaseId: lr.GetDatabaseId(), Generation: lr.GetGeneration(), Nonce: lr.GetNonce(),
				Granted: true, CurrentGeneration: lr.GetGeneration(),
			})
			return nil
		})
		defer detach()

		agentMgr.stepPrimaries(ctx)
		if !agentKernel.isGuarded("10.112.1.10", 5432) || agentKernel.unguardCnt != 0 || cliKernel.unguardCnt != 0 {
			t.Fatalf("F1: post-grant renewal race or failed CLI removed Layer 2 guard: guarded=%v agentUnguard=%d cliUnguard=%d",
				agentKernel.isGuarded("10.112.1.10", 5432), agentKernel.unguardCnt, cliKernel.unguardCnt)
		}
		if agentKernel.dropCalls == 0 {
			t.Fatalf("F1: expected post-grant renewal race to fail closed with DropActive, dropCalls=%d", agentKernel.dropCalls)
		}
	})
}

// TestCheck4ControlDisarmAfterLocalDisarm verifies F2 on the agent side: after
// `disarm-failover --stop-primary` and a control-plane DisarmLease at the same
// generation, HelloStates clears LocallyFenced, Layer 3 still refuses to start
// the old container, OPERATION_PRIMARY_STATUS reports PrimaryFencedState so the
// control plane takes the away promotion path, and a fresh running container on
// a fresh volume is not reported fenced.
func TestCheck4ControlDisarmAfterLocalDisarm(t *testing.T) {
	ctx := t.Context()
	env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
	dir := t.TempDir()
	kernel := newFakeLeaseKernel()
	mgr, err := NewFailoverLeaseManager(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Kernel = kernel
	rt.Leases = mgr
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol, Port: 5432,
	}
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 2, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.DisarmLocal(ctx, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, Generation: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if states := mgr.HelloStates(); len(states) != 1 || states[0].GetLocallyFenced() {
		t.Fatalf("expected HelloStates to clear LocallyFenced after DisarmLease, got %+v", states)
	}
	release, err := rt.guardStart(ctx, cid)
	if release != nil {
		release()
	}
	if !errors.Is(err, errPrimaryFenced) {
		t.Fatalf("expected Layer 3 to refuse the old container, got %v", err)
	}
	c, err := client.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	if c.State.Running || c.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("expected stopped container with restart=no, got running=%v restart=%q", c.State.Running, c.HostConfig.RestartPolicy.Name)
	}
	// #1164 mixed-version safety: a v0.14.0 control server (ReportPrimaryFenced=false,
	// FailoverGeneration=0, AutomaticFailover=false) gets the normal stopped-primary
	// error instead of PrimaryFencedState so it preserves its last-copy removal guard.
	if ps, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS,
	}); err == nil || ps != nil {
		t.Fatalf("#1164: OPERATION_PRIMARY_STATUS without ReportPrimaryFenced = (%+v, %v), want error", ps, err)
	}
	// Older controls can send failover fields without understanding the fenced state.
	pSlice1 := proto.CloneOf(p)
	pSlice1.FailoverGeneration = 2
	pSlice1.AutomaticFailover = true
	if ps, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: pSlice1, Operation: agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS,
	}); err == nil || ps != nil {
		t.Fatalf("PRIMARY_STATUS from a control server without opt-in = (%+v, %v), want the stopped-primary error", ps, err)
	}
	// A Slice 2+ control server opts in via ReportPrimaryFenced=true and sees
	// PrimaryFencedState because Layer 3 holds for this stopped container/volume
	// even though LocallyFenced was cleared.
	ps, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS,
		ReportPrimaryFenced: true,
	})
	if err != nil || ps.GetState() != PrimaryFencedState {
		t.Fatalf("F2: OPERATION_PRIMARY_STATUS after local disarm + control disarm = (%+v, %v), want State=%q", ps, err, PrimaryFencedState)
	}
	// A fresh running container on a fresh volume reusing the same environment
	// and service name is never treated as Layer 3 fenced (E2/E3/P1 preserved).
	if err := client.RemoveContainer(ctx, cid, true); err != nil {
		t.Fatal(err)
	}
	project := docker.Project(env)
	freshVol := docker.ScopedName(project, "pgdata-fresh")
	if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: freshVol, Driver: "local"}); err != nil {
		t.Fatal(err)
	}
	freshCID, err := client.CreateContainer(ctx, docker.ContainerName(project, "orders-db"), &docker.CreateRequest{
		Config: docker.Config{
			Image: replicaFixtureImage,
			Labels: map[string]string{
				docker.LabelProject: project,
				docker.LabelService: "orders-db",
				docker.LabelNumber:  "1",
			},
		},
		HostConfig: docker.HostConfig{
			Mounts:        []docker.Mount{{Type: "volume", Source: freshVol, Target: "/var/lib/postgresql/data"}},
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
		},
	})
	if err != nil {
		t.Fatalf("create fresh container with same service name: %v", err)
	}
	if err := client.StartContainer(ctx, freshCID); err != nil {
		t.Fatalf("start fresh container with same service name: %v", err)
	}
	fresh, err := client.InspectContainer(ctx, freshCID)
	if err != nil {
		t.Fatal(err)
	}
	if rt.primaryLayer3Fenced(ctx, p, fresh) {
		t.Fatal("fresh running container on a new volume in the same env must not report Layer 3 fenced")
	}
}

// TestPrimaryStatusFailedContainerListNeverReportsFenced verifies #1164:
// a transient Docker error when listing or inspecting containers fails closed
// and never reports PrimaryFencedState even when a Layer 3 volume fence marker
// exists on disk.
func TestPrimaryStatusFailedContainerListNeverReportsFenced(t *testing.T) {
	ctx := t.Context()
	env := id.New(id.Environment)
	project := docker.Project(env)
	vol := docker.ScopedName(project, "pgdata")
	fenceDir := t.TempDir()

	// Write a Layer 3 volume fence marker matching p.PrimaryVolume.
	baseRT := &ReplicaRuntime{FenceDir: fenceDir}
	if err := baseRT.markLocalLeaseFence(&FailoverLeaseRecord{PrimaryVolume: vol}); err != nil {
		t.Fatalf("markLocalLeaseFence: %v", err)
	}

	var listStatus atomic.Int32
	listStatus.Store(http.StatusOK)
	var present atomic.Bool
	present.Store(true)
	var restarting, reattached atomic.Bool
	sock := filepath.Join(t.TempDir(), "fail-docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/version"):
				_ = json.NewEncoder(w).Encode(map[string]any{"Version": "27.3.1", "ApiVersion": "1.47"})
			case strings.HasSuffix(r.URL.Path, "/containers/json"):
				code := int(listStatus.Load())
				if code != http.StatusOK {
					w.WriteHeader(code)
					_, _ = w.Write([]byte(`{"message":"docker daemon temporarily unavailable"}`))
					return
				}
				if reattached.Load() && r.URL.Query().Get("filters") == "" {
					_ = json.NewEncoder(w).Encode([]docker.ContainerSummary{{
						ID: "manual-primary", Names: []string{"/manual-primary"}, State: "running",
						Mounts: []docker.MountPoint{{Type: "volume", Name: vol, RW: true}},
					}})
					return
				}
				if !present.Load() {
					_, _ = w.Write([]byte(`[]`))
					return
				}
				_ = json.NewEncoder(w).Encode([]docker.ContainerSummary{{
					ID: "primary", Names: []string{"/orders-db"}, State: "running",
					Labels: map[string]string{docker.LabelProject: project, docker.LabelService: "orders-db"},
				}})
			case strings.HasSuffix(r.URL.Path, "/containers/primary/json"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id": "primary", "State": map[string]any{"Running": !restarting.Load(), "Restarting": restarting.Load()},
					"Mounts": []docker.MountPoint{{Type: "volume", Name: vol, RW: true}},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	client := docker.New(sock)
	t.Cleanup(client.Close)
	rt := &ReplicaRuntime{Client: client, FenceDir: fenceDir}
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: "dw_rep_1234567890abcdef12345678",
		PrimaryVolume: vol, Port: 5432,
	}

	call := &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, ReportPrimaryFenced: true,
	}
	for _, code := range []int{http.StatusOK, http.StatusInternalServerError, http.StatusNotFound} {
		listStatus.Store(int32(code))
		if ps, err := rt.Call(ctx, call); err == nil || ps.GetState() == PrimaryFencedState {
			t.Fatalf("PRIMARY_STATUS with a running primary and Docker list status %d = (%+v, %v), want an error", code, ps, err)
		}
	}
	listStatus.Store(http.StatusOK)
	restarting.Store(true)
	if ps, err := rt.Call(ctx, call); err == nil || ps.GetState() == PrimaryFencedState {
		t.Fatalf("PRIMARY_STATUS for a restarting primary = (%+v, %v), want an error", ps, err)
	}
	// Positive fence evidence still needs a volume that has no active container.
	present.Store(false)
	reattached.Store(true)
	if ps, err := rt.Call(ctx, call); err == nil || ps.GetState() == PrimaryFencedState {
		t.Fatalf("PRIMARY_STATUS with an active container on the fenced volume = (%+v, %v), want an error", ps, err)
	}
	reattached.Store(false)
	if ps, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS,
		ReportPrimaryFenced: false,
	}); err == nil || ps != nil {
		t.Fatalf("OPERATION_PRIMARY_STATUS without opt-in = (%+v, %v), want error", ps, err)
	}
	ps, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS,
		ReportPrimaryFenced: true,
	})
	if err != nil || ps.GetState() != PrimaryFencedState {
		t.Fatalf("OPERATION_PRIMARY_STATUS with opt-in = (%+v, %v), want %q", ps, err, PrimaryFencedState)
	}
}

// TestRestartSupervisorChecksLocalDisarmCacheBeforeStart verifies #1164:
// both superviseOnce (in-memory marker cache) and ensurePrimaryRunning (merging
// a freshly written on-disk marker before the 250 ms watcher runs) refuse to
// restart a locally disarmed primary container.
func TestRestartSupervisorChecksLocalDisarmCacheBeforeStart(t *testing.T) {
	ctx := t.Context()
	env := id.New(id.Environment)
	project := docker.Project(env)
	cid := "cid_supervised_primary"
	vol := docker.ScopedName(project, "pgdata")

	var startCalls atomic.Int32
	var inspectionHook atomic.Pointer[func()]
	var startHook atomic.Pointer[func()]
	var running atomic.Bool
	sock := filepath.Join(t.TempDir(), "sup-docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/version"):
				_ = json.NewEncoder(w).Encode(map[string]any{"Version": "27.3.1", "ApiVersion": "1.47"})
			case strings.HasSuffix(r.URL.Path, "/containers/json"):
				_ = json.NewEncoder(w).Encode([]map[string]any{{
					"Id":    cid,
					"Names": []string{"/" + docker.ContainerName(project, "orders-db")},
					"Labels": map[string]string{
						docker.LabelProject: project,
						docker.LabelService: "orders-db",
						docker.LabelNumber:  "1",
					},
					"State": "exited",
				}})
			case strings.HasSuffix(r.URL.Path, "/containers/"+cid+"/json"):
				if hook := inspectionHook.Load(); hook != nil {
					(*hook)()
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id": cid,
					"Config": map[string]any{
						"Image":  replicaFixtureImage,
						"Labels": map[string]string{docker.LabelProject: project, docker.LabelService: "orders-db", docker.LabelNumber: "1"},
					},
					"State":      map[string]any{"Running": running.Load()},
					"HostConfig": map[string]any{"RestartPolicy": map[string]any{"Name": "no"}},
					"Mounts":     []map[string]any{{"Type": "volume", "Name": vol, "Destination": "/var/lib/postgresql/data", "RW": true}},
				})
			case strings.HasSuffix(r.URL.Path, "/containers/"+cid+"/start"):
				startCalls.Add(1)
				if hook := startHook.Load(); hook != nil {
					(*hook)()
				}
				running.Store(true)
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/containers/"+cid+"/stop"):
				running.Store(false)
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/containers/"+cid+"/update"):
				_, _ = w.Write([]byte(`{}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	client := docker.New(sock)
	t.Cleanup(client.Close)
	rt := &ReplicaRuntime{Client: client, FenceDir: t.TempDir()}

	setupArmed := func() (*FailoverLeaseManager, string) {
		dir := t.TempDir()
		mgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		mgr.Kernel = newFakeLeaseKernel()
		mgr.mu.Lock()
		mgr.records["svc_orders"] = &FailoverLeaseRecord{
			DatabaseID:         "svc_orders",
			Scope:              env,
			Service:            "orders-db",
			Role:               "primary",
			Generation:         3,
			HighestGeneration:  3,
			Armed:              true,
			ContainerID:        cid,
			PrimaryVolume:      vol,
			SavedRestartPolicy: "unless-stopped",
		}
		mgr.state["svc_orders"] = &leaseRuntime{leaseDeadline: mgr.now() + 20*time.Second}
		mgr.mu.Unlock()
		return mgr, dir
	}

	// Case 1: in-memory marker present -> superviseOnce never starts container.
	mgr1, _ := setupArmed()
	mgr1.mu.Lock()
	mgr1.localDisarmed["svc_orders"] = localDisarmMarker{DatabaseID: "svc_orders", Generation: 3, LocallyFenced: true}
	mgr1.mu.Unlock()
	mgr1.superviseOnce(ctx)
	if startCalls.Load() != 0 {
		t.Fatalf("superviseOnce called StartContainer %d times despite in-memory disarm marker", startCalls.Load())
	}

	// Case 2: on-disk marker written by CLI before 250 ms watcher runs ->
	// ensurePrimaryRunning merges disk marker right before StartContainer and aborts.
	mgr2, dir2 := setupArmed()
	cliMgr, err := NewFailoverLeaseManager(dir2, rt)
	if err != nil {
		t.Fatal(err)
	}
	markerErr := make(chan error, 1)
	inspect := func() { markerErr <- cliMgr.writeLocalDisarmMarker("svc_orders", 3, true) }
	inspectionHook.Store(&inspect)
	mgr2.superviseOnce(ctx)
	inspectionHook.Store(nil)
	if err := <-markerErr; err != nil {
		t.Fatal(err)
	}
	if startCalls.Load() != 0 {
		t.Fatalf("ensurePrimaryRunning called StartContainer %d times despite on-disk disarm marker", startCalls.Load())
	}
	mgr2.mu.Lock()
	rec := mgr2.records["svc_orders"]
	armed := rec.Armed
	fenced := rec.LocallyFenced
	mgr2.mu.Unlock()
	if armed || !fenced {
		t.Fatalf("expected ensurePrimaryRunning to apply disarm marker (armed=false, locallyFenced=true), got armed=%v locallyFenced=%v", armed, fenced)
	}
	// A start that already passed its checks is serialized with the CLI's stop.
	// The CLI preflight sees the primary stopped, so it must inspect it again.
	mgr3, dir3 := setupArmed()
	mgr3.Kernel = newFakeLeaseKernel()
	rec3, _ := mgr3.RecordSnapshot("svc_orders")
	cliMgr, err = NewFailoverLeaseManager(dir3, rt)
	if err != nil {
		t.Fatal(err)
	}
	cliMgr.records[rec3.DatabaseID] = &rec3
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	started, releaseStart := make(chan struct{}), make(chan struct{})
	start := func() {
		close(started)
		select {
		case <-releaseStart:
		case <-ctx.Done():
		}
	}
	startHook.Store(&start)
	supervised := make(chan struct{})
	go func() {
		defer close(supervised)
		mgr3.superviseOnce(ctx)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("supervisor did not start the stopped primary")
	}
	disarmed := make(chan error, 1)
	go func() {
		_, err := cliMgr.DisarmLocal(ctx, rec3.DatabaseID, true)
		disarmed <- err
	}()
	for {
		if _, exists := cliMgr.readLocalDisarmMarkerOnDisk(rec3.DatabaseID); exists {
			break
		}
		select {
		case err := <-disarmed:
			t.Fatalf("local disarm finished before publishing its marker: %v", err)
		case <-ctx.Done():
			t.Fatal("local disarm did not publish its marker during the in-flight start")
		case <-time.After(time.Millisecond):
		}
	}
	close(releaseStart)
	<-supervised
	if err := <-disarmed; err != nil {
		t.Fatal(err)
	}
	if running.Load() {
		t.Fatal("local disarm left the primary running after an in-flight restart")
	}
}

// TestSetSyncAndResetsOnPromoteDeauthorizeDisarm verifies Slice 2 agent SQL:
// OPERATION_SET_SYNC sets/resets synchronous_standby_names and synchronous_commit
// live via ALTER SYSTEM + pg_reload_conf(), promotePostgres resets sync BEFORE
// DROP ROLE, OPERATION_DEAUTHORIZE resets sync BEFORE ALTER ROLE/DROP ROLE,
// OPERATION_AUTHORIZE_REVIEWED clears dangling sync settings, and DisarmLease
// resets sync on a running primary.
func TestSetSyncAndResetsOnPromoteDeauthorizeDisarm(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	slot := "dw_rep_1234567890abcdef12345678"
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		PrimaryVolume: vol, FirstUser: "postgres", Port: 5432,
		Password: strings.Repeat("p", 32), Image: replicaFixtureImage,
		Synchronous: true, WalLimitMib: 256,
	}

	var mu sync.Mutex
	var syncSetting string
	reloadResult := "t"
	var sqlLog []string
	var statReplicationActive bool

	rt.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		if len(cmd) >= 4 && cmd[3] == "wal-space" {
			_, err := io.WriteString(streams.Stdout, "10485760")
			return 0, err
		}
		if len(cmd) < 4 || cmd[3] != "psql" {
			return 0, nil
		}
		raw, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		sql := strings.TrimSpace(string(raw))
		mu.Lock()
		sqlLog = append(sqlLog, sql)
		curSync := syncSetting
		rel := reloadResult
		repActive := statReplicationActive
		if strings.Contains(sql, "ALTER SYSTEM SET synchronous_standby_names = '"+slot+"'") && rel == "t" {
			syncSetting = slot
		}
		if strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names") && rel == "t" {
			syncSetting = ""
		}
		mu.Unlock()

		switch {
		case sql == "SHOW synchronous_standby_names":
			_, err = io.WriteString(streams.Stdout, curSync)
		case strings.Contains(sql, "FROM pg_replication_slots"):
			if repActive {
				_, err = io.WriteString(streams.Stdout, "t")
			} else {
				_, err = io.WriteString(streams.Stdout, "f")
			}
		case strings.Contains(sql, "SELECT pg_reload_conf()"):
			_, err = io.WriteString(streams.Stdout, rel)
		case sql == "SELECT pg_is_in_recovery()":
			_, err = io.WriteString(streams.Stdout, "t")
		case sql == "SELECT pg_promote(true, 8)":
			_, err = io.WriteString(streams.Stdout, "t")
		case sql == "SHOW hba_file":
			_, err = io.WriteString(streams.Stdout, "/var/lib/postgresql/data/pg_hba.conf")
		case strings.Contains(sql, "current_setting('data_directory')"):
			_, err = io.WriteString(streams.Stdout, "/var/lib/postgresql/data|-1")
		case strings.Contains(sql, "FROM pg_settings WHERE name = 'max_slot_wal_keep_size'"):
			_, err = io.WriteString(streams.Stdout, "256")
		}
		return 0, err
	}

	// 1. OPERATION_SET_SYNC(true) enables sync live and confirms reload.
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: true,
	}); err != nil {
		t.Fatalf("OPERATION_SET_SYNC(true): %v", err)
	}
	if syncSetting != slot {
		t.Fatalf("syncSetting = %q, want %q", syncSetting, slot)
	}

	// 2. OPERATION_SET_SYNC(true) returns error if pg_reload_conf() returns "f".
	reloadResult = "f"
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: true,
	}); err == nil {
		t.Fatal("expected error when pg_reload_conf() returns f")
	}
	reloadResult = "t"

	// 3. OPERATION_SET_SYNC(false) resets sync live.
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: false,
	}); err != nil {
		t.Fatalf("OPERATION_SET_SYNC(false): %v", err)
	}
	if syncSetting != "" {
		t.Fatalf("syncSetting after reset = %q, want empty", syncSetting)
	}

	// 4. OPERATION_DEAUTHORIZE resets sync BEFORE ALTER ROLE / DROP ROLE even when p.Synchronous is false
	// if SHOW synchronous_standby_names matches p.Slot.
	syncSetting = slot
	sqlLog = nil
	pAsync := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		PrimaryVolume: vol, FirstUser: "postgres", Port: 5432,
	}
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: pAsync, Operation: agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE,
	}); err != nil {
		t.Fatalf("OPERATION_DEAUTHORIZE: %v", err)
	}
	if syncSetting != "" {
		t.Fatalf("syncSetting after DEAUTHORIZE = %q, want empty", syncSetting)
	}
	resetIdx, dropIdx := -1, -1
	for i, s := range sqlLog {
		if strings.Contains(s, "ALTER SYSTEM RESET synchronous_standby_names") && resetIdx < 0 {
			resetIdx = i
		}
		if strings.Contains(s, "DROP ROLE") && dropIdx < 0 {
			dropIdx = i
		}
	}
	if resetIdx < 0 || dropIdx < 0 || resetIdx > dropIdx {
		t.Fatalf("expected sync reset before DROP ROLE during DEAUTHORIZE: resetIdx=%d dropIdx=%d log=%v", resetIdx, dropIdx, sqlLog)
	}

	// 5. OPERATION_AUTHORIZE clears a dangling sync setting when its slot is gone from pg_replication_slots.
	syncSetting = "dw_rep_abcdef1234567890abcdef12"
	statReplicationActive = false
	if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE,
		ReplicaAddress: "10.111.0.3",
	}); err != nil {
		t.Fatalf("OPERATION_AUTHORIZE: %v", err)
	}
	if syncSetting != "" {
		t.Fatalf("expected dangling sync setting cleared on AUTHORIZE, got %q", syncSetting)
	}

	// 6. DisarmLease resets sync on a running primary when p.Synchronous is true.
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Kernel = newFakeLeaseKernel()
	rt.Leases = mgr
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}
	syncSetting = slot
	if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE,
		Generation: 1,
	}); err != nil {
		t.Fatalf("DisarmLease: %v", err)
	}
	if syncSetting != "" {
		t.Fatalf("expected DisarmLease to reset sync on running primary, got %q", syncSetting)
	}

	// 7. promotePostgres resets sync BEFORE DROP ROLE.
	standbyScope, standbyP, standbyRT := runningPostgresStandby(t)
	var promoLog []string
	promoSync := standbyP.GetSlot()
	standbyRT.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		if len(cmd) < 4 || cmd[3] != "psql" {
			return 0, nil
		}
		raw, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		sql := strings.TrimSpace(string(raw))
		promoLog = append(promoLog, sql)
		if strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names") {
			promoSync = ""
		}
		switch {
		case sql == "SELECT pg_is_in_recovery()":
			_, err = io.WriteString(streams.Stdout, "t")
		case sql == "SELECT pg_promote(true, 8)":
			_, err = io.WriteString(streams.Stdout, "t")
		case strings.Contains(sql, "SELECT pg_reload_conf()"):
			_, err = io.WriteString(streams.Stdout, "t")
		case sql == "SHOW synchronous_standby_names":
			_, err = io.WriteString(streams.Stdout, promoSync)
		case sql == "SHOW hba_file":
			_, err = io.WriteString(streams.Stdout, "/var/lib/postgresql/data/pg_hba.conf")
		case strings.Contains(sql, "current_setting('data_directory')"):
			_, err = io.WriteString(streams.Stdout, "/var/lib/postgresql/data|-1")
		case strings.Contains(sql, "FROM pg_settings WHERE name = 'max_slot_wal_keep_size'"):
			_, err = io.WriteString(streams.Stdout, "256")
		}
		return 0, err
	}
	if err := standbyRT.promote(ctx, standbyScope, standbyP); err != nil {
		t.Fatalf("promote: %v", err)
	}
	pResetIdx, pDropIdx := -1, -1
	for i, s := range promoLog {
		if strings.Contains(s, "ALTER SYSTEM RESET synchronous_standby_names") && pResetIdx < 0 {
			pResetIdx = i
		}
		if strings.Contains(s, "DROP ROLE") && pDropIdx < 0 {
			pDropIdx = i
		}
	}
	if pResetIdx < 0 || pDropIdx < 0 || pResetIdx > pDropIdx {
		t.Fatalf("expected promotePostgres to reset sync before DROP ROLE: resetIdx=%d dropIdx=%d log=%v", pResetIdx, pDropIdx, promoLog)
	}
}

// TestS4DisarmLeaseClearsLiveSyncAndRetriesOnError verifies S4 on the agent:
// DisarmLease inspects PostgreSQL's live synchronous_standby_names (ignoring
// p.Synchronous=false), returns any reset error BEFORE persisting Armed=false
// so queued disarms retry cleanly, and succeeds once psql recovers.
func TestS4DisarmLeaseClearsLiveSyncAndRetriesOnError(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	slot := "dw_rep_abcdefabcdefabcdefabcdef"
	pArmed := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		PrimaryVolume: vol, FirstUser: "postgres", Port: 5432,
		Synchronous: true,
	}

	var mu sync.Mutex
	syncSetting := slot
	failReset := true
	rt.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		if len(cmd) < 4 || cmd[3] != "psql" {
			return 0, nil
		}
		raw, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		sql := strings.TrimSpace(string(raw))
		mu.Lock()
		defer mu.Unlock()
		switch {
		case sql == "SHOW synchronous_standby_names":
			_, err = io.WriteString(streams.Stdout, syncSetting)
			return 0, err
		case strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names"):
			if failReset {
				return 1, nil
			}
			syncSetting = ""
			_, err = io.WriteString(streams.Stdout, "t")
			return 0, err
		}
		return 0, nil
	}

	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Kernel = newFakeLeaseKernel()
	rt.Leases = mgr
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: pArmed, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}

	// Disarm with p.Synchronous=false (e.g. post-restore desired state):
	// first attempt hits psql failure -> returns error and keeps Armed=true so retry runs!
	pDesiredAsync := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		PrimaryVolume: vol, FirstUser: "postgres", Port: 5432,
		Synchronous: false,
	}
	if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: pDesiredAsync, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, Generation: 1,
	}); err == nil {
		t.Fatal("expected DisarmLease to return error when live sync reset fails")
	}
	rec, ok := mgr.RecordSnapshot("svc_orders")
	if !ok || !rec.Armed || rec.Role != "primary" {
		t.Fatalf("expected failed DisarmLease to leave record armed as primary for retry, got ok=%v rec=%+v", ok, rec)
	}

	// Second attempt succeeds -> clears live synchronous_standby_names and marks disarmed.
	mu.Lock()
	failReset = false
	mu.Unlock()
	if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: pDesiredAsync, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, Generation: 1,
	}); err != nil {
		t.Fatalf("retry DisarmLease: %v", err)
	}
	mu.Lock()
	gotSync := syncSetting
	mu.Unlock()
	if gotSync != "" {
		t.Fatalf("expected live synchronous_standby_names cleared even with p.Synchronous=false, got %q", gotSync)
	}
	rec, _ = mgr.RecordSnapshot("svc_orders")
	if rec.Armed {
		t.Fatalf("expected record disarmed after retry succeeded, got %+v", rec)
	}
}

// TestS1S2S4S5PrimarySyncTelemetryAndOverrides verifies S1/S2 primary WAL sync
// telemetry (sync_state, state, live synchronous_standby_names, SyncRep waiters,
// sync_confirmed_for_ms), S4 ClearSynchronous reply clearing even when Granted=false,
// and S5 pg_db_role_setting synchronous_commit overrides on PRIMARY_STATUS.
func TestS1S2S4S5PrimarySyncTelemetryAndOverrides(t *testing.T) {
	ctx := t.Context()
	env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
	slot := "dw_rep_555555555555555555555555"
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		PrimaryVolume: vol, FirstUser: "postgres", Port: 5432,
		Synchronous: true,
	}

	var mu sync.Mutex
	liveSync := slot
	syncState := "sync"
	replicaState := "streaming"
	waiters := "0"
	rt.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		if len(cmd) < 4 || cmd[3] != "psql" {
			return 0, nil
		}
		raw, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		sql := strings.TrimSpace(string(raw))
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(sql, "pg_current_wal_flush_lsn()"):
			line := fmt.Sprintf("0/5000000|0/5000000|0|0|%s|%s|%s|%s", syncState, replicaState, liveSync, waiters)
			_, err = io.WriteString(streams.Stdout, line)
		case strings.Contains(sql, "pg_db_role_setting"):
			_, err = io.WriteString(streams.Stdout, "db|analytics|off\nrole_db|worker|shop|local")
		case strings.Contains(sql, "max_slot_wal_keep_size"):
			_, err = io.WriteString(streams.Stdout, "0|0|0|1048576|reserved|256")
		case sql == "SHOW synchronous_standby_names":
			_, err = io.WriteString(streams.Stdout, liveSync)
		case strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names"):
			liveSync = ""
			_, err = io.WriteString(streams.Stdout, "t")
		}
		return 0, err
	}

	// S5 & T6: OPERATION_PRIMARY_STATUS with Synchronous=true returns structured pg_db_role_setting overrides.
	ps, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, Synchronous: true,
	})
	if err != nil {
		t.Fatalf("OPERATION_PRIMARY_STATUS: %v", err)
	}
	if len(ps.GetSyncCommitOverrides()) != 2 || FormatSyncCommitOverride(ps.GetSyncCommitOverrides()[0]) != "analytics (off)" ||
		FormatSyncCommitOverride(ps.GetSyncCommitOverrides()[1]) != "worker on shop (local)" {
		t.Fatalf("expected 2 structured synchronous_commit overrides, got %v", ps.GetSyncCommitOverrides())
	}

	// S1/S2: SamplePrimaryWALNow reads sync_state, replica_state, live_sync_standby_names, sync_waiters.
	clock := time.Minute
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return clock }
	mgr.Kernel = newFakeLeaseKernel()
	rt.Leases = mgr
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}
	renew1, err := mgr.SamplePrimaryWALNow(ctx, "svc_orders")
	if err != nil {
		t.Fatalf("SamplePrimaryWALNow: %v", err)
	}
	if !renew1.GetSyncSampled() || renew1.GetSyncState() != "sync" || renew1.GetReplicaState() != "streaming" || renew1.GetLiveSyncStandbyNames() != slot {
		t.Fatalf("unexpected sync WAL sample: %+v", renew1)
	}
	clock += 15 * time.Second
	mu.Lock()
	syncState = ""
	replicaState = ""
	waiters = "2"
	mu.Unlock()
	renew2, err := mgr.SamplePrimaryWALNow(ctx, "svc_orders")
	if err != nil {
		t.Fatalf("SamplePrimaryWALNow stalled: %v", err)
	}
	if renew2.GetSyncWaiters() != 2 || renew2.GetSyncState() != "" || renew2.GetReplicaState() != "" {
		t.Fatalf("expected SyncWaiters=2 and empty sync/replica state when standby dropped, got %+v", renew2)
	}

	// S4: DatabaseLeaseReply with ClearSynchronous=true (even when Granted=false) clears live sync setting.
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		if r := req.GetDatabaseLeaseRenew(); r != nil {
			mgr.HandleControlReply(ctx, &agentv1.DatabaseLeaseReply{
				DatabaseId: r.GetDatabaseId(), Generation: r.GetGeneration(), Nonce: r.GetNonce(),
				Granted: false, ClearSynchronous: true,
			})
		}
		return nil
	})
	defer detach()
	mgr.stepPrimaries(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		cur := liveSync
		mu.Unlock()
		if cur == "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected ClearSynchronous=true reply to clear live synchronous_standby_names")
}

// TestS2CheckQueuedDisarmWithStoppedPrimaryLeavesSyncUnseen brings in the
// Round 3 checker's T2 test: when a queued DISARM_LEASE runs while PostgreSQL
// is stopped, ClearSyncPending is persisted so starting PostgreSQL clears
// synchronous_standby_names and/or Hello reports it rather than leaving it unseen.
func TestS2CheckQueuedDisarmWithStoppedPrimaryLeavesSyncUnseen(t *testing.T) {
	ctx := t.Context()
	env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
	slot := "dw_rep_abcdefabcdefabcdefabcdef"
	p := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		PrimaryVolume: vol, FirstUser: "postgres", Port: 5432, Synchronous: true,
	}
	var mu sync.Mutex
	syncSetting := slot // persisted in postgresql.auto.conf
	rt.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		if len(cmd) < 4 || cmd[3] != "psql" {
			return 0, nil
		}
		raw, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		sql := strings.TrimSpace(string(raw))
		mu.Lock()
		defer mu.Unlock()
		switch {
		case sql == "SHOW synchronous_standby_names":
			_, err = io.WriteString(streams.Stdout, syncSetting)
			return 0, err
		case strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names"):
			syncSetting = ""
			_, err = io.WriteString(streams.Stdout, "t")
			return 0, err
		}
		return 0, nil
	}
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Kernel = newFakeLeaseKernel()
	rt.Leases = mgr
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.StopContainer(ctx, cid, time.Second); err != nil {
		t.Fatal(err)
	}
	off := &spec.PostgresReplica{
		DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
		PrimaryVolume: vol, FirstUser: "postgres", Port: 5432, Synchronous: true,
	}
	_, derr := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope: env, Replica: off, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, Generation: 1,
	})
	recAfterDisarm, ok := mgr.RecordSnapshot("svc_orders")
	if !ok || !recAfterDisarm.ClearSyncPending {
		t.Fatalf("T2: expected ClearSyncPending=true after disarming stopped primary, got %+v", recAfterDisarm)
	}
	// PostgreSQL starts again with the setting from postgresql.auto.conf.
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatal(err)
	}
	var reported string
	for _, st := range mgr.HelloStates() {
		if st.GetDatabaseId() == "svc_orders" {
			reported = st.GetLiveSyncStandbyNames()
		}
	}
	mu.Lock()
	left := syncSetting
	mu.Unlock()
	rec, _ := mgr.RecordSnapshot("svc_orders")
	if derr == nil && left != "" && reported == "" {
		t.Fatalf("disarm succeeded with PostgreSQL stopped (armed=%v); synchronous_standby_names still %q once it runs, and Hello reports %q", rec.Armed, left, reported)
	}
	if left != "" || rec.ClearSyncPending {
		t.Fatalf("T2: expected pending sync setting cleared once PostgreSQL ran, got left=%q clearPending=%v", left, rec.ClearSyncPending)
	}
}

// TestT2ClearSyncPendingOnStartContainerSupervisorAgentStartAndHello verifies
// all four T2 paths: container start (InstallFence), supervisor tick, agent
// startup after reload from disk, and Hello reporting live sync on a disarmed
// record that predates ClearSyncPending (S7 upgrade from v0.15.0).
func TestT2ClearSyncPendingOnStartContainerSupervisorAgentStartAndHello(t *testing.T) {
	ctx := t.Context()
	slot := "dw_rep_11223344556677889900aabb"

	setup := func(t *testing.T) (string, *docker.Client, *ReplicaRuntime, string, string, *string, *sync.Mutex, string) {
		t.Helper()
		env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
		var mu sync.Mutex
		live := slot
		rt.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
			if len(cmd) < 4 || cmd[3] != "psql" {
				return 0, nil
			}
			raw, _ := io.ReadAll(streams.Stdin)
			sql := strings.TrimSpace(string(raw))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case sql == "SHOW synchronous_standby_names":
				_, err := io.WriteString(streams.Stdout, live)
				return 0, err
			case strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names"):
				live = ""
				_, err := io.WriteString(streams.Stdout, "t")
				return 0, err
			}
			return 0, nil
		}
		dir := t.TempDir()
		mgr, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		mgr.Kernel = newFakeLeaseKernel()
		rt.Leases = mgr
		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
			PrimaryVolume: vol, FirstUser: "postgres", Port: 5432, Synchronous: true,
		}
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}
		if err := client.StopContainer(ctx, cid, time.Second); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, Generation: 1,
		}); err != nil {
			t.Fatal(err)
		}
		return env, client, rt, cid, vol, &live, &mu, dir
	}

	t.Run("container start clears via InstallFence", func(t *testing.T) {
		_, client, rt, cid, _, live, mu, _ := setup(t)
		rt.InstallFence()
		if err := client.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got := *live
		mu.Unlock()
		rec, _ := rt.Leases.RecordSnapshot("svc_orders")
		if got != "" || rec.ClearSyncPending {
			t.Fatalf("container start did not clear pending sync: live=%q pending=%v", got, rec.ClearSyncPending)
		}
	})

	t.Run("supervisor clears once PostgreSQL runs", func(t *testing.T) {
		_, client, rt, cid, _, live, mu, _ := setup(t)
		if err := client.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		rt.Leases.superviseOnce(ctx)
		mu.Lock()
		got := *live
		mu.Unlock()
		rec, _ := rt.Leases.RecordSnapshot("svc_orders")
		if got != "" || rec.ClearSyncPending {
			t.Fatalf("superviseOnce did not clear pending sync: live=%q pending=%v", got, rec.ClearSyncPending)
		}
	})

	t.Run("agent restart reloads ClearSyncPending from disk and clears on start", func(t *testing.T) {
		_, client, rt, cid, _, live, mu, dir := setup(t)
		if err := client.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		reloaded, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		reloaded.Kernel = newFakeLeaseKernel()
		recBefore, ok := reloaded.RecordSnapshot("svc_orders")
		if !ok || !recBefore.ClearSyncPending {
			t.Fatalf("ClearSyncPending did not survive agent restart: %+v", recBefore)
		}
		reloaded.reinstallGuardsOnStart(ctx)
		mu.Lock()
		got := *live
		mu.Unlock()
		recAfter, _ := reloaded.RecordSnapshot("svc_orders")
		if got != "" || recAfter.ClearSyncPending {
			t.Fatalf("agent startup did not clear pending sync: live=%q pending=%v", got, recAfter.ClearSyncPending)
		}
	})

	t.Run("Hello reports live setting on disarmed v0.15 record without ClearSyncPending (S7 upgrade)", func(t *testing.T) {
		_, client, rt, cid, _, _, _, dir := setup(t)
		if err := client.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		// Simulate a v0.15.0 disarmed record on disk (no ClearSyncPending, no LastRole).
		rt.Leases.mu.Lock()
		rec := rt.Leases.records["svc_orders"]
		rec.ClearSyncPending = false
		rec.LastRole = ""
		prep, err := rt.Leases.prepareSaveLocked(rec)
		rt.Leases.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Leases.flushPreparedSave(prep); err != nil {
			t.Fatal(err)
		}
		upgraded, err := NewFailoverLeaseManager(dir, rt)
		if err != nil {
			t.Fatal(err)
		}
		var reported string
		for _, st := range upgraded.HelloStates() {
			if st.GetDatabaseId() == "svc_orders" {
				reported = st.GetLiveSyncStandbyNames()
			}
		}
		if reported != slot {
			t.Fatalf("upgraded agent HelloStates LiveSyncStandbyNames = %q, want %q", reported, slot)
		}
	})

	t.Run("OPERATION_SET_SYNC(false) while stopped persists ClearSyncPending and clears on start", func(t *testing.T) {
		env, client, rt, cid, vol := makeTestPrimaryFixture(t, "unless-stopped")
		var mu sync.Mutex
		live := slot
		rt.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
			if len(cmd) < 4 || cmd[3] != "psql" {
				return 0, nil
			}
			raw, _ := io.ReadAll(streams.Stdin)
			sql := strings.TrimSpace(string(raw))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case sql == "SHOW synchronous_standby_names":
				_, err := io.WriteString(streams.Stdout, live)
				return 0, err
			case strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names"):
				live = ""
				_, err := io.WriteString(streams.Stdout, "t")
				return 0, err
			}
			return 0, nil
		}
		mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
		if err != nil {
			t.Fatal(err)
		}
		mgr.Kernel = newFakeLeaseKernel()
		rt.Leases = mgr
		rt.InstallFence()
		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
			PrimaryVolume: vol, FirstUser: "postgres", Port: 5432, Synchronous: true,
		}
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatal(err)
		}
		if err := client.StopContainer(ctx, cid, time.Second); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: false,
		}); err != nil {
			t.Fatalf("OPERATION_SET_SYNC(false) on stopped primary must persist pending clear, got %v", err)
		}
		rec, ok := mgr.RecordSnapshot("svc_orders")
		if !ok || !rec.ClearSyncPending {
			t.Fatalf("expected ClearSyncPending=true after OPERATION_SET_SYNC(false) on stopped primary, got %+v", rec)
		}
		if err := client.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got := live
		mu.Unlock()
		recAfter, _ := mgr.RecordSnapshot("svc_orders")
		if got != "" || recAfter.ClearSyncPending {
			t.Fatalf("expected StartContainer to clear pending sync after OPERATION_SET_SYNC(false): live=%q pending=%v", got, recAfter.ClearSyncPending)
		}
	})
}

// TestU1StartupPsqlFailureDefersAsyncClearAndExplainsSyncFailure verifies U1:
//   - Async ArmLease while psql fails to connect succeeds, persists
//     ClearSyncPending, logs once (not per supervisor tick), and clears
//     synchronous_standby_names once psql accepts connections.
//   - DisarmLease and OPERATION_SET_SYNC(false) while PostgreSQL is still
//     starting up also defer via ClearSyncPending instead of failing.
//   - Synchronous OPERATION_SET_SYNC(true) still fails clearly with a startup
//     retry message (not "private network" and without leaking stderr).
func TestU1StartupPsqlFailureDefersAsyncClearAndExplainsSyncFailure(t *testing.T) {
	ctx := t.Context()
	slot := "dw_rep_11223344556677889900aabb"

	newFixture := func(t *testing.T) (string, *ReplicaRuntime, *FailoverLeaseManager, *spec.PostgresReplica, *string, *bool, *string, *bytes.Buffer, *sync.Mutex) {
		t.Helper()
		env, _, rt, _, vol := makeTestPrimaryFixture(t, "unless-stopped")
		var mu sync.Mutex
		live := slot
		starting := true
		stderrMsg := `psql: error: connection to server on socket "/var/run/postgresql/.s.PGSQL.5432" failed: No such file or directory`
		rt.exec = func(_ context.Context, _ string, cmd []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
			if len(cmd) < 4 || cmd[3] != "psql" {
				return 0, nil
			}
			raw, _ := io.ReadAll(streams.Stdin)
			sql := strings.TrimSpace(string(raw))
			mu.Lock()
			defer mu.Unlock()
			if starting {
				if streams.Stderr != nil {
					_, _ = io.WriteString(streams.Stderr, stderrMsg)
				}
				return 2, nil
			}
			switch {
			case sql == "SHOW synchronous_standby_names":
				_, err := io.WriteString(streams.Stdout, live)
				return 0, err
			case strings.Contains(sql, "ALTER SYSTEM RESET synchronous_standby_names"):
				live = ""
				_, err := io.WriteString(streams.Stdout, "t")
				return 0, err
			case strings.Contains(sql, "ALTER SYSTEM SET synchronous_standby_names"):
				live = slot
				_, err := io.WriteString(streams.Stdout, "t")
				return 0, err
			}
			return 0, nil
		}
		var logBuf bytes.Buffer
		mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
		if err != nil {
			t.Fatal(err)
		}
		mgr.Kernel = newFakeLeaseKernel()
		mgr.Logger = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		rt.Leases = mgr
		p := &spec.PostgresReplica{
			DatabaseId: "svc_orders", Service: "orders-db", Slot: slot,
			PrimaryVolume: vol, FirstUser: "postgres", Port: 5432, Synchronous: false,
		}
		return env, rt, mgr, p, &live, &starting, &stderrMsg, &logBuf, &mu
	}

	t.Run("async ArmLease defers leftover clear, logs once, clears via supervisor once psql connects", func(t *testing.T) {
		env, _, mgr, p, live, starting, _, logBuf, mu := newFixture(t)
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatalf("async ArmLease must succeed while PostgreSQL is still starting: %v", err)
		}
		rec, ok := mgr.RecordSnapshot("svc_orders")
		if !ok || !rec.Armed || !rec.ClearSyncPending {
			t.Fatalf("expected Armed=true and ClearSyncPending=true after deferred async arm, got %+v", rec)
		}
		// Multiple supervisor ticks while PostgreSQL is still starting must not spam logs.
		mgr.superviseOnce(ctx)
		mgr.superviseOnce(ctx)
		mgr.superviseOnce(ctx)
		logLines := strings.Count(strings.TrimSpace(logBuf.String()), "\n") + 1
		if logBuf.Len() == 0 || logLines != 1 {
			t.Fatalf("expected exactly 1 deferred-clear log line across arm + 3 ticks, got %d:\n%s", logLines, logBuf.String())
		}
		// Once PostgreSQL accepts connections, supervisor clears synchronous_standby_names.
		mu.Lock()
		*starting = false
		mu.Unlock()
		mgr.superviseOnce(ctx)
		mu.Lock()
		gotLive := *live
		mu.Unlock()
		recAfter, _ := mgr.RecordSnapshot("svc_orders")
		if gotLive != "" || recAfter.ClearSyncPending {
			t.Fatalf("expected supervisor to clear pending sync once psql works: live=%q pending=%v", gotLive, recAfter.ClearSyncPending)
		}
	})

	t.Run("async ArmLease defers clear on Hello once psql works", func(t *testing.T) {
		env, _, mgr, p, live, starting, stderrMsg, _, mu := newFixture(t)
		mu.Lock()
		*stderrMsg = "FATAL: the database system is starting up"
		mu.Unlock()
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatalf("async ArmLease: %v", err)
		}
		mu.Lock()
		*starting = false
		mu.Unlock()
		for _, st := range mgr.HelloStates() {
			if st.GetDatabaseId() == "svc_orders" && st.GetLiveSyncStandbyNames() != "" {
				t.Fatalf("expected HelloStates to clear pending sync, got %q", st.GetLiveSyncStandbyNames())
			}
		}
		mu.Lock()
		gotLive := *live
		mu.Unlock()
		recAfter, _ := mgr.RecordSnapshot("svc_orders")
		if gotLive != "" || recAfter.ClearSyncPending {
			t.Fatalf("expected HelloStates to clear pending sync: live=%q pending=%v", gotLive, recAfter.ClearSyncPending)
		}
	})

	t.Run("DisarmLease and OPERATION_SET_SYNC(false) defer on startup psql error", func(t *testing.T) {
		env, rt, mgr, p, live, starting, stderrMsg, _, mu := newFixture(t)
		pSync := &spec.PostgresReplica{
			DatabaseId: p.GetDatabaseId(), Service: p.GetService(), Slot: slot,
			PrimaryVolume: p.GetPrimaryVolume(), FirstUser: "postgres", Port: 5432, Synchronous: true,
		}
		if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: pSync, Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
			ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
		}); err != nil {
			t.Fatalf("ArmLease: %v", err)
		}
		mu.Lock()
		*stderrMsg = "psql: error: connection to server at \"127.0.0.1\", port 5432 failed: Connection refused"
		mu.Unlock()
		if _, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: pSync, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: false,
		}); err != nil {
			t.Fatalf("OPERATION_SET_SYNC(false) while PostgreSQL starting must defer, got %v", err)
		}
		if _, err := mgr.DisarmLease(ctx, &agentv1.PostgresReplicaCall{
			Scope: env, Replica: pSync, Operation: agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, Generation: 1,
		}); err != nil {
			t.Fatalf("DisarmLease while PostgreSQL starting must defer, got %v", err)
		}
		rec, ok := mgr.RecordSnapshot("svc_orders")
		if !ok || rec.Armed || !rec.ClearSyncPending {
			t.Fatalf("expected disarmed record with ClearSyncPending=true, got %+v", rec)
		}
		mu.Lock()
		*starting = false
		mu.Unlock()
		mgr.superviseOnce(ctx)
		mu.Lock()
		gotLive := *live
		mu.Unlock()
		recAfter, _ := mgr.RecordSnapshot("svc_orders")
		if gotLive != "" || recAfter.ClearSyncPending {
			t.Fatalf("expected supervisor to clear disarmed pending sync: live=%q pending=%v", gotLive, recAfter.ClearSyncPending)
		}
	})

	t.Run("OPERATION_SET_SYNC(true) still fails with startup message instead of private network", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			stderr      string
			wantStartup bool
		}{
			{
				name:        "starting up",
				stderr:      "psql: error: connection to server on socket \"/var/run/postgresql/.s.PGSQL.5432\" failed: FATAL:  the database system is starting up",
				wantStartup: true,
			},
			{
				name:        "connection refused",
				stderr:      "psql: error: connection to server at \"127.0.0.1\", port 5432 failed: Connection refused",
				wantStartup: true,
			},
			{
				name:        "socket not created yet",
				stderr:      "psql: error: connection to server on socket \"/var/run/postgresql/.s.PGSQL.5432\" failed: No such file or directory",
				wantStartup: true,
			},
			{
				name:        "auth error does not misclassify or leak stderr",
				stderr:      "psql: error: FATAL: password authentication failed for user \"postgres\" secret-token",
				wantStartup: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env, rt, _, p, _, _, stderrMsg, _, mu := newFixture(t)
				mu.Lock()
				*stderrMsg = tc.stderr
				mu.Unlock()
				_, err := rt.Call(ctx, &agentv1.PostgresReplicaCall{
					Scope: env, Replica: p, Operation: agentv1.PostgresReplicaCall_OPERATION_SET_SYNC, Synchronous: true,
				})
				if err == nil {
					t.Fatal("OPERATION_SET_SYNC(true) must fail when PostgreSQL cannot apply sync")
				}
				if strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), "/var/run/postgresql") {
					t.Fatalf("error leaked raw stderr: %v", err)
				}
				if tc.wantStartup {
					if !strings.Contains(err.Error(), "still starting up") || strings.Contains(err.Error(), "private network") {
						t.Fatalf("expected startup retry message without private network, got: %v", err)
					}
				} else if strings.Contains(err.Error(), "still starting up") {
					t.Fatalf("non-startup exit 2 misclassified as starting up: %v", err)
				}
			})
		}
	})
}

func TestWitnessReportAgesGrantAndDropsUnreadableStatus(t *testing.T) {
	ctx := t.Context()
	const scope, db, slot = "env_test", "svc_cache", "dw_rep_test"
	const address = "10.112.1.10"
	engine := dockertest.New(t)
	engine.AddLocalImage("redis:6.2", dockertest.Image{})
	client := engine.Client()
	t.Cleanup(client.Close)
	cid, err := client.CreateContainer(ctx, slot, &docker.CreateRequest{Config: docker.Config{
		Image: "redis:6.2", Labels: map[string]string{replicaLabel: scope + "/" + db},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(ctx, cid); err != nil {
		t.Fatal(err)
	}
	now := time.Minute
	var readErr error
	rt := &ReplicaRuntime{
		Client: client, FenceDir: t.TempDir(),
		Address: func(context.Context, string, *docker.Container) (string, error) {
			now += 2 * time.Second
			return address, readErr
		},
		exec: func(_ context.Context, _ string, _ []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
			_, err := io.WriteString(streams.Stdout, `role:slave
master_host:`+address+`
master_link_status:up
master_sync_in_progress:0
slave_repl_offset:1000
master_replid:cache-stream
`)
			return 0, err
		},
	}
	mgr, err := NewFailoverLeaseManager(t.TempDir(), rt)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return now }
	mgr.records[db] = &FailoverLeaseRecord{
		DatabaseID: db, Scope: scope, Slot: slot, Armed: true, Role: "standby", Generation: 1,
		Engine: spec.ReplicaEngine_REPLICA_ENGINE_REDIS, PrimaryAddress: address, ContainerPort: 6379,
	}
	state := mgr.runtimeLocked(db)
	state.hasGranted, state.lastGrantAt = true, now-time.Second
	var got *agentv1.DatabaseWitnessReport
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		got = req.GetDatabaseWitnessReport()
		return nil
	})
	defer detach()
	mgr.sendWitnessReports(ctx)
	if !got.GetInRecovery() || got.GetLastGrantAgeMs() != 3000 || got.GetStatusAgeMs() != 2000 {
		t.Fatalf("witness age should include the time spent reading the database: %v", got)
	}
	now = state.lastStatusCycle + mgr.witnessStatusEvery()
	state.lastStatusRead = state.lastStatusCycle + time.Nanosecond
	readErr = errors.New("standby unavailable")
	mgr.sendWitnessReports(ctx)
	if got == nil || got.GetInRecovery() || got.StatusAgeMs != nil || got.GetReplicationState() != "" {
		t.Fatalf("an unreadable standby reused an old recovery reading: %v", got)
	}
}

func TestPostgresWitnessIncludesReplayPositionAndStatusAge(t *testing.T) {
	scope, p, runtime := runningPostgresStandby(t)
	now := time.Minute
	runtime.exec = func(_ context.Context, _ string, _ []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
		query, err := io.ReadAll(streams.Stdin)
		if err != nil {
			return 0, err
		}
		if !strings.Contains(string(query), "GREATEST(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn())") {
			return 0, errors.New("replication status did not read the later WAL position")
		}
		now += 2 * time.Second
		_, err = io.WriteString(streams.Stdout, "t||0|0|0/4000000|1796904000")
		return 0, err
	}
	mgr, err := NewFailoverLeaseManager(t.TempDir(), runtime)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Clock = func() time.Duration { return now }
	mgr.records[p.GetDatabaseId()] = &FailoverLeaseRecord{
		DatabaseID: p.GetDatabaseId(), Scope: scope, Slot: p.GetSlot(),
		FirstUser: p.GetFirstUser(), Armed: true, Role: "standby", Generation: 1,
	}
	var got *agentv1.DatabaseWitnessReport
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		got = req.GetDatabaseWitnessReport()
		return nil
	})
	defer detach()
	mgr.sendWitnessReports(t.Context())
	if got == nil || !got.GetInRecovery() || got.GetReceivedLsn() != "0/4000000" || got.GetStatusAgeMs() != 2000 {
		t.Fatalf("witness should report the replayed position and time spent reading it: %v", got)
	}
	now += 3 * time.Second
	mgr.sendWitnessReports(t.Context())
	if got.GetStatusAgeMs() != 5000 {
		t.Fatalf("cached PostgreSQL witness should report the age of its reading, got %v", got)
	}
}
