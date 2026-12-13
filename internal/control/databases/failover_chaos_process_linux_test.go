// SPDX-License-Identifier: AGPL-3.0-only

package databases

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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/mesh"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	chaosProcessEnv = "DOCKWELL_FAILOVER_CHAOS_PROCESS"
	chaosPrimary    = "srv_primary"
	chaosReplica    = "srv_standby"
	chaosControl    = "srv_other"
	chaosEmpty      = "srv_empty"
	chaosDatabase   = "svc_database"
)

type chaosProcessConfig struct {
	Dir, Bridge, Scope, Docker string
	Evidence                   string
	Table                      string
	Peers                      map[string]string
	UDPPort                    uint16
	Engine                     spec.ReplicaEngine
}

// The processes simulate independent server firewalls on one disposable
// runner. Use separate nftables tables so tearing down one server's guards
// cannot remove another server's active fence.
func (c chaosProcessConfig) kernel(role string) *mesh.KernelLeaseGuard {
	return &mesh.KernelLeaseGuard{Tools: &hosttool.Runner{Root: filepath.Join(c.Dir, role, "tools")}}
}

func (c chaosProcessConfig) installNft(role string) error {
	dir := filepath.Join(c.Dir, role, "tools", "usr", "sbin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	nft, err := exec.LookPath("nft")
	if err != nil {
		return err
	}
	script := fmt.Sprintf("#!/bin/sh\n/usr/bin/sed 's/dockwell_db_lease/%s_%s_lease/g' | %q \"$@\"\n", c.Table, role, nft)
	return os.WriteFile(filepath.Join(dir, "nft"), []byte(script), 0o700)
}

func (c chaosProcessConfig) ip(role string) string {
	ip, _, _ := net.SplitHostPort(c.Peers[role])
	return ip
}

func (c chaosProcessConfig) gate(ctx context.Context, role, phase string) {
	path := filepath.Join(c.Dir, role+"-"+phase)
	if _, err := os.Stat(path + ".arm"); err != nil {
		return
	}
	if err := os.WriteFile(path+".hit", nil, 0o600); err != nil {
		panic(err)
	}
	<-ctx.Done()
}

func (c chaosProcessConfig) client(role string) *http.Client {
	dialer := &net.Dialer{Timeout: 500 * time.Millisecond}
	if role != "" {
		dialer.LocalAddr = &net.TCPAddr{IP: net.ParseIP(c.ip(role))}
	}
	return &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true}}
}

func chaosRequest(ctx context.Context, client *http.Client, addr, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, errors.Join(resource.ErrLost, err)
		}
		return nil, errors.Join(resource.ErrNotConnected, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err == nil && res.StatusCode != http.StatusOK {
		err = errors.New(strings.TrimSpace(string(b)))
		switch res.Header.Get("Chaos-Replica-Error") {
		case "relay-drain-pending":
			err = errors.Join(err, resource.ErrReplicaRelayDrainPending)
		case "drain-aborted":
			err = errors.Join(err, resource.ErrPostgresDrainAborted)
		}
	}
	return b, err
}

func chaosRPC(ctx context.Context, client *http.Client, addr, path string, in, out proto.Message) error {
	body, err := proto.Marshal(in)
	if err != nil {
		return err
	}
	b, err := chaosRequest(ctx, client, addr, path, body)
	if err != nil || out == nil {
		return err
	}
	return proto.Unmarshal(b, out)
}

func chaosHandle(mux *http.ServeMux, path string, in func() proto.Message, handle func(context.Context, proto.Message) (proto.Message, error)) {
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		req := in()
		if err == nil {
			err = proto.Unmarshal(body, req)
		}
		if err == nil {
			result, callErr := handle(r.Context(), req)
			err = callErr
			if err == nil {
				body, err = proto.Marshal(result)
			}
		}
		if err != nil {
			switch {
			case errors.Is(err, resource.ErrReplicaRelayDrainPending):
				w.Header().Set("Chaos-Replica-Error", "relay-drain-pending")
			case errors.Is(err, resource.ErrPostgresDrainAborted):
				w.Header().Set("Chaos-Replica-Error", "drain-aborted")
			}
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		_, _ = w.Write(body)
	})
}

type chaosAgentHello struct {
	Session string
	States  []*agentv1.DatabaseFailoverAgentState
}

type chaosLeaseState struct {
	Generation, Vetoed    uint64
	Armed, Expired, Valid bool
	RemainingMS           int64
	Role                  string
}

type chaosCoordinatorState struct {
	PrimaryHellos, StandbyHellos                uint64
	Countdown, Promoting, Held, Sync, Streaming bool
	Pause, Reason, Change                       string
	GrantAgeMS, WitnessAgeMS, PeerGrantAgeMS    int64
	StartupHoldMS                               int64
	SyncConfirmedAgeMS                          int64
	TimedCoverage                               bool
	LagSeconds, LagBytes                        int64
}

func chaosWriteJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

// TestFailoverChaosProcess runs one production runtime in a process of its
// own. The parent kills and restarts this test binary at selected boundaries.
func TestFailoverChaosProcess(t *testing.T) {
	role := os.Getenv(chaosProcessEnv)
	if role == "" {
		return
	}
	t.Setenv("DOCKWELL_TEST", "1")
	body, err := os.ReadFile(os.Getenv(chaosProcessEnv + "_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	var c chaosProcessConfig
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	client := c.client(role)
	if role == chaosControl {
		chaosServeControl(t, c, mux, client, log)
	} else {
		chaosServeAgent(t, c, role, mux, client, log)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", c.Peers[role])
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	t.Fatal(srv.Serve(listener))
}

type chaosFenceGate struct {
	*mesh.KernelLeaseGuard
	c    chaosProcessConfig
	role string
	ctx  context.Context
}

func (k chaosFenceGate) DropActive(ctx context.Context, addr string, port uint32) error {
	err := k.KernelLeaseGuard.DropActive(ctx, addr, port)
	if err == nil {
		k.c.gate(k.ctx, k.role, "fence")
	}
	return err
}

func chaosServeAgent(t *testing.T, c chaosProcessConfig, role string, mux *http.ServeMux, client *http.Client, log *slog.Logger) {
	ctx := t.Context()
	dc := docker.New(c.Docker)
	data := filepath.Join(c.Dir, role)
	rt := &database.ReplicaRuntime{
		Client: dc, FenceDir: filepath.Join(data, "fences"), Users: &database.UserDriver{Client: dc, Dir: filepath.Join(data, "users")},
		Bridge: func(context.Context, string) (string, error) { return c.Bridge, nil },
		Address: func(_ context.Context, _ string, container *docker.Container) (string, error) {
			if ep := container.NetworkSettings.Networks[c.Bridge]; ep != nil && ep.IPAddress != "" {
				return ep.IPAddress, nil
			}
			return "", errors.New("container has no address on the chaos bridge")
		},
	}
	mgr, err := database.NewFailoverLeaseManager(filepath.Join(data, "leases"), rt)
	if err != nil {
		t.Fatal(err)
	}
	kernel := c.kernel(role)
	if err := kernel.Probe(ctx); err != nil {
		t.Fatalf("real lease guard is required: %v", err)
	}
	mgr.Kernel = chaosFenceGate{KernelLeaseGuard: kernel, c: c, role: role, ctx: ctx}
	mgr.Logger = log
	mgr.LocalMeshAddr = func() string { return c.ip(role) }
	mgr.UDPPort = c.UDPPort
	rt.Leases = mgr
	rt.InstallFence()
	// Keep the production 30 s TTL, 5 s renewals and 35 s witness cooldown.
	// Poll healthy standby position once per second so a new fixture proves
	// it saw a peer grant before the parent injects a fault.
	mgr.WitnessStatusEvery = time.Second
	detach := mgr.AttachStream(func(req *agentv1.ConnectRequest) error {
		rpcCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if req.GetDatabaseLeaseRenew() != nil {
			reply := &agentv1.DatabaseLeaseReply{}
			if err := chaosRPC(rpcCtx, client, c.Peers[chaosControl], "/stream/"+role, req, reply); err != nil {
				return err
			}
			if reply.GetGranted() {
				c.gate(ctx, role, "renew")
			}
			mgr.HandleControlReply(ctx, reply)
			return nil
		}
		return chaosRPC(rpcCtx, client, c.Peers[chaosControl], "/stream/"+role, req, nil)
	})
	t.Cleanup(detach)
	chaosHandle(mux, "/replica", func() proto.Message { return &agentv1.PostgresReplicaCall{} }, func(ctx context.Context, req proto.Message) (proto.Message, error) {
		call := req.(*agentv1.PostgresReplicaCall)
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_SEED {
			fault := filepath.Join(c.Dir, role+"-reject-seed.arm")
			if err := os.Remove(fault); err == nil {
				log.Info("refused one seed operation")
				return nil, errors.New("chaos interrupted seeding before the initial copy")
			}
		}
		res, err := rt.Call(ctx, call)
		log.Info("replica operation", "operation", call.GetOperation().String(), "generation", call.GetGeneration(), "ok", err == nil)
		if err == nil && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PROMOTE {
			// The Docker operation has changed the timeline, but the revision
			// hasn't heard the result yet.
			c.gate(t.Context(), role, "promote-reply")
		}
		return res, err
	})
	mux.HandleFunc("/lease", func(w http.ResponseWriter, _ *http.Request) {
		rec, _ := mgr.RecordSnapshot(chaosDatabase)
		valid, remaining := mgr.LeaseValid(chaosDatabase)
		chaosWriteJSON(w, chaosLeaseState{
			Generation: rec.Generation, Vetoed: rec.VetoedGeneration, Armed: rec.Armed,
			Expired: rec.LeaseExpired, Valid: valid, RemainingMS: remaining.Milliseconds(), Role: rec.Role,
		})
	})
	session := rand.Text()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, _ *http.Request) {
		chaosWriteJSON(w, chaosAgentHello{Session: session, States: mgr.HelloStates()})
	})
	chaosHandle(mux, "/apply-service", func() proto.Message { return &spec.Service{} }, func(ctx context.Context, req proto.Message) (proto.Message, error) {
		return nil, c.runService(ctx, dc, role, req.(*spec.Service))
	})
	go mgr.Run(ctx)
}

type chaosAgents struct {
	config chaosProcessConfig
	client *http.Client
	online func(string) bool
}

func (a chaosAgents) Agent(server string) (resource.Agent, bool) {
	return chaosServiceAgent{config: a.config, client: a.client, server: server}, a.online(server)
}

// The real revision engine owns the placement and replica steps. This driver
// starts its requested service on the reviewed address and volume on the
// shared Docker daemon, distinguishing the two servers by container name.
type chaosServiceAgent struct {
	realDockerNoopAgent
	config chaosProcessConfig
	client *http.Client
	server string
}

func (a chaosServiceAgent) Plan(ctx context.Context, desired []resource.Desired) ([]resource.Step, error) {
	steps, err := a.realDockerNoopAgent.Plan(ctx, desired)
	for i := range desired {
		if s, ok := desired[i].Spec.(*spec.Service); ok && s.GetApp().GetPostgresPrimaryAddress() != "" {
			steps[i].Action = resource.ActionUpdate
		}
	}
	return steps, err
}

func (a chaosServiceAgent) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if s, ok := desired.(*spec.Service); ok && step.Action == resource.ActionUpdate {
		return chaosRPC(ctx, a.client, a.config.Peers[a.server], "/apply-service", s, nil)
	}
	return nil
}

type chaosPlanner struct {
	replicaChangeAPI
}

var chaosActor = revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}

func (chaosPlanner) Planned(_ context.Context, propose func(revision.By) (*revision.Plan, error)) (*v1.Change, error) {
	plan, err := propose(chaosActor)
	if err != nil {
		return nil, err
	}
	return &v1.Change{Id: plan.Change}, nil
}

func chaosKinds() *resource.Registry {
	return resource.NewRegistry(scope.ProjectType{}, scope.EnvironmentType{}, pgreplica.Type{}, &service.Driver{}, &volume.Driver{}, &network.Driver{},
		&database.UserDriver{}, &database.LogicalDriver{}, variable.Type{}, variable.SecretType{})
}

func chaosServeControl(t *testing.T, c chaosProcessConfig, mux *http.ServeMux, client *http.Client, log *slog.Logger) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(c.Dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	kinds := chaosKinds()
	keeper := secretstest.Keeper(db, kinds)
	h := New(chaosPlanner{}, nil, nil, db, keeper, log)
	h.FailoverWith(func() string { return chaosControl }, func() {})
	h.failover.beforeRecordPromotion = func(ctx context.Context) { c.gate(ctx, chaosControl, "outcome") }
	h.replicaConnected = func(role string) bool {
		probeCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		_, err := chaosRequest(probeCtx, client, c.Peers[role], "/health", nil)
		return err == nil
	}
	h.replicaRPC = func(callCtx context.Context, role string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PROMOTE {
			c.gate(ctx, chaosControl, "revision")
		}
		res := &agentv1.PostgresReplicaResult{}
		if err := chaosRPC(callCtx, client, c.Peers[role], "/replica", call, res); err != nil {
			return nil, err
		}
		return res, nil
	}
	engine := revision.New(db, kinds, chaosAgents{c, client, h.replicaConnected}, keeper, log)
	h.ReplicasWith(engine, func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{
			{ServerId: chaosControl, Address: c.ip(chaosControl) + "/32"},
			{ServerId: chaosPrimary, Address: c.ip(chaosPrimary) + "/32", Peers: []*v1.ServerMeshPeer{{ServerId: chaosReplica, Name: chaosReplica, Path: "direct", Running: true}}},
			{ServerId: chaosReplica, Address: c.ip(chaosReplica) + "/32", Peers: []*v1.ServerMeshPeer{{ServerId: chaosPrimary, Name: chaosPrimary, Path: "direct", Running: true}}},
		}}, nil
	})
	for _, role := range []string{chaosPrimary, chaosReplica} {
		chaosHandle(mux, "/stream/"+role, func() proto.Message { return &agentv1.ConnectRequest{} }, func(ctx context.Context, req proto.Message) (proto.Message, error) {
			msg := req.(*agentv1.ConnectRequest)
			if grant := msg.GetDatabaseLeaseRenew(); grant != nil {
				return h.HandleLeaseRenew(ctx, role, grant), nil
			}
			if witness := msg.GetDatabaseWitnessReport(); witness != nil {
				h.HandleWitnessReport(ctx, role, witness)
			}
			return nil, nil
		})
	}
	var primaryHellos, standbyHellos atomic.Uint64
	mux.HandleFunc("/decision", func(w http.ResponseWriter, _ *http.Request) {
		h.failover.mu.Lock()
		defer h.failover.mu.Unlock()
		now := h.failover.nowMono()
		s := h.failover.dbLocked(chaosDatabase)
		age := func(at time.Time) int64 {
			if at.IsZero() {
				return -1
			}
			return now.Sub(at).Milliseconds()
		}
		witness := s.lastWitness
		var timedCoverage bool
		if witness != nil {
			timedCoverage = !s.engineLag.timedCoverage(c.Engine, witness.GetReceivedLsn(), witness.ReceivedGtids, witness.GetCacheReplId()).IsZero()
		}
		chaosWriteJSON(w, chaosCoordinatorState{
			Countdown: !s.countdownStartedAt.IsZero(), Promoting: s.promoting, Held: s.heldBackOutage, Sync: !s.syncConfirmedSince.IsZero(), Streaming: s.hasStreamingSample,
			Pause: s.pauseReasonCode, Reason: s.pauseReason, Change: s.activeChangeID,
			GrantAgeMS: age(s.lastGrantAt), WitnessAgeMS: age(s.lastWitnessAt), PeerGrantAgeMS: s.lastWitness.GetLastGrantAgeMs(),
			PrimaryHellos: primaryHellos.Load(), StandbyHellos: standbyHellos.Load(),
			StartupHoldMS:      h.failover.startupHoldRemaining(now, chaosWaitSeconds).Milliseconds(),
			SyncConfirmedAgeMS: age(s.lastSyncConfirmedAt),
			TimedCoverage:      timedCoverage,
			LagSeconds:         s.lastStreamingLagSec, LagBytes: s.lastStreamingLagBytes,
		})
	})
	chaosHandle(mux, "/arm", func() proto.Message { return &spec.PostgresReplica{} }, func(ctx context.Context, req proto.Message) (proto.Message, error) {
		_, err := h.applyFailoverLease(ctx, c.Scope, nil, req.(*spec.PostgresReplica))
		return nil, err
	})
	chaosHandle(mux, "/rebuild", func() proto.Message { return &v1.RebuildDatabaseReplicaRequest{} }, func(ctx context.Context, req proto.Message) (proto.Message, error) {
		res, err := h.RebuildDatabaseReplica(ctx, connect.NewRequest(req.(*v1.RebuildDatabaseReplicaRequest)))
		if err != nil {
			return nil, err
		}
		if err := engine.Start(ctx, res.Msg.GetChange().GetId(), chaosActor); err != nil {
			return nil, err
		}
		return res.Msg, nil
	})
	resume := func() {
		if err := engine.Resume(ctx); err != nil {
			log.Error("resume failover fixture revisions", "error", err)
		}
	}
	chaosHandle(mux, "/remove-empty", func() proto.Message { return &v1.Change{} }, func(ctx context.Context, _ proto.Message) (proto.Message, error) {
		plan, err := engine.RemoveServer(ctx, revision.RemoveServer{Server: chaosEmpty, Summary: "Remove an empty server"}, chaosActor)
		if err != nil {
			return nil, err
		}
		return &v1.Change{Id: plan.Change}, engine.Start(ctx, plan.Change, chaosActor)
	})
	go h.RunFailoverCoordinator(ctx)
	go h.RunReplicaJobs(ctx)
	go func() {
		sessions := make(map[string]string)
		for ctx.Err() == nil {
			for _, role := range []string{chaosPrimary, chaosReplica} {
				callCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				raw, err := chaosRequest(callCtx, client, c.Peers[role], "/hello", nil)
				cancel()
				var hello chaosAgentHello
				if err != nil || json.Unmarshal(raw, &hello) != nil || hello.Session == "" {
					delete(sessions, role)
					continue
				}
				// A process can restart between two successful polls.
				if sessions[role] == hello.Session {
					continue
				}
				sessions[role] = hello.Session
				h.AdoptAgentHello(ctx, role, hello.States)
				go resume()
				if role == chaosPrimary {
					primaryHellos.Add(1)
				} else {
					standbyHellos.Add(1)
				}
			}
			time.Sleep(time.Second)
		}
	}()
	go resume()
}

type chaosProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *chaosProcess) kill() error {
	err := p.cmd.Process.Kill()
	<-p.done
	return err
}

func (c chaosProcessConfig) start(t *testing.T, role string) *chaosProcess {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log, err := openChaosLog(filepath.Join(c.Evidence, role+".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.Command(exe, "-test.run=^TestFailoverChaosProcess$", "-test.v")
	cmd.Env = append(os.Environ(), chaosProcessEnv+"="+role, chaosProcessEnv+"_CONFIG="+filepath.Join(c.Dir, "config.json"))
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	p := &chaosProcess{cmd: cmd, done: make(chan struct{})}
	started := make(chan error)
	go func() {
		// Linux ties Pdeathsig to the thread which starts the process. Keep
		// that thread alive until the child has exited.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(p.done)
		err := cmd.Start()
		started <- err
		if err == nil {
			_ = cmd.Wait()
		}
	}()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.kill() })
	return p
}

func (c chaosProcessConfig) runService(ctx context.Context, dc *docker.Client, role string, svc *spec.Service) error {
	app := svc.GetApp()
	project := docker.Project(c.Scope)
	name := docker.ScopedName(project, "db-"+role)
	if existing, err := dc.InspectContainer(ctx, name); err == nil {
		if existing.State.Running {
			return nil
		}
		return dc.StartContainer(ctx, existing.ID)
	} else if !docker.IsNotFound(err) {
		return err
	}
	var env []string
	for k, v := range app.GetEnv() {
		env = append(env, k+"="+v)
	}
	for key, name := range svc.GetSecrets() {
		if name == chaosSecret {
			env = append(env, key+"="+chaosPassword)
		}
	}
	mount := app.GetMounts()[0]
	cid, err := dc.CreateContainer(ctx, name, &docker.CreateRequest{
		Config: docker.Config{Image: app.GetImage(), Cmd: app.GetCommand(), Env: env, Labels: map[string]string{
			docker.LabelProject: project, docker.LabelService: "db", docker.LabelNumber: "1",
		}},
		HostConfig: docker.HostConfig{NetworkMode: c.Bridge, RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"}, Mounts: []docker.Mount{{
			Type: "volume", Source: docker.ScopedName(project, mount.GetVolume()), Target: mount.GetTarget(),
		}}},
		NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{
			c.Bridge: {IPAMConfig: &docker.EndpointIPAM{IPv4Address: app.GetPostgresPrimaryAddress()}},
		}},
	})
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	return dc.StartContainer(ctx, cid)
}

// Keep the protocol's loopback addresses disjoint from the database bridge.
func chaosActorAddress(engine, role int) string {
	return "127.77." + strconv.Itoa(engine) + "." + strconv.Itoa(role+1)
}
