// SPDX-License-Identifier: AGPL-3.0-only

package agentapi_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/collect"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/logging"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/testport"
)

type stack struct {
	stopListener context.CancelFunc
	db           *store.DB
	auth         *identity.Authority
	hub          *fleet.Hub
	agents       *agentapi.Agents
	history      *samples
	url          string
	// addHost has the listener's certificate name one more host.
	addHost func(string)
}

// startStack runs the agent listener with short timers on a loopback port.
func startStack(t *testing.T, silence time.Duration) *stack {
	t.Helper()
	return startStackLogging(t, silence, slog.New(slog.DiscardHandler))
}

// startStackLogging is startStack with the control plane logging to logger.
func startStackLogging(t *testing.T, silence time.Duration, logger *slog.Logger) *stack {
	t.Helper()
	return startStackWith(t, silence, logger, true)
}

// startStackWith is startStackLogging that makes agents reachable for calls
// only withAgents. Without, streams only report.
func startStackWith(t *testing.T, silence time.Duration, logger *slog.Logger, withAgents bool, options ...agentapi.Option) *stack {
	t.Helper()
	dir := t.TempDir()
	key, err := seal.LoadOrCreate(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	auth, err := identity.Bootstrap(t.Context(), db, key, logger)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := fleet.New(t.Context(), db, logger)
	if err != nil {
		t.Fatal(err)
	}
	agents := agentapi.NewAgents(resource.NewRegistry(&container.Driver{}, &firewall.Driver{}, &service.Driver{}), logger)
	kept := &samples{}
	opts := []agentapi.Option{agentapi.WithStreamTiming(silence, 50*time.Millisecond), agentapi.WithHistory(kept)}
	if withAgents {
		opts = append(opts, agentapi.WithAgents(agents))
	}
	h := agentapi.NewHandler(auth, hub, logger, append(opts, options...)...)

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	listenerTLS, addHost := agentapi.TLSConfig(auth, []string{"127.0.0.1"})
	go func() {
		done <- serve.Serve(ctx, ln, h, serve.Options{
			Name: "agent listener", Logger: logger, TLS: listenerTLS,
			StreamGrace: 10 * time.Millisecond,
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("agent listener: %v", err)
		}
	})
	return &stack{stopListener: cancel, db: db, auth: auth, hub: hub, agents: agents, history: kept, url: "https://" + ln.Addr().String(), addHost: addHost}
}

// samples is what a server's history is handed, by server.
type samples struct {
	mu   sync.Mutex
	last map[string]*dockwellv1.ServerStats
}

func (*samples) Connected(string) {}

func (s *samples) Sample(server string, stats *dockwellv1.ServerStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = map[string]*dockwellv1.ServerStats{}
	}
	s.last[server] = stats
}

func (s *samples) of(server string) *dockwellv1.ServerStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last[server]
}

// enrollLocal makes an identity the way the control server's own agent gets one.
func (s *stack) enrollLocal(t *testing.T) *enroll.Identity {
	t.Helper()
	key, csr, err := pki.NewServerKey()
	if err != nil {
		t.Fatal(err)
	}
	joined, err := s.auth.EnrollLocal(t.Context(), csr, "hz-1")
	if err != nil {
		t.Fatal(err)
	}
	return enroll.New(joined.Server.ID, joined.Server.Name, s.url, key, joined.Cert, s.auth.CA().Certificate())
}

func fakeCollector() *collect.Collector {
	return &collect.Collector{
		Root: fstest.MapFS{
			"etc/os-release": {Data: []byte("PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nID=debian\n")},
			"proc/meminfo":   {Data: []byte("MemTotal: 4194304 kB\nMemAvailable: 1048576 kB\n")},
			"proc/stat":      {Data: []byte("cpu 1 0 1 8 0 0 0 0 0 0\n")},
		},
		Statfs:    func(string) (uint64, uint64, error) { return 0, 0, nil },
		Hostname:  func() (string, error) { return "hz-1", nil },
		Addresses: func() ([]net.Addr, error) { return nil, nil },
		Metadata:  collect.ClosedMetadata,
		STUN:      []string{},
	}
}

// waitFor polls the fleet until cond holds for the server.
func waitFor(t *testing.T, hub *fleet.Hub, id, what string, cond func(*dockwellv1.Server) bool) {
	t.Helper()
	waitForWithin(t, hub, id, what, 5*time.Second, cond)
}

// waitForWithin is waitFor, giving cond as long as within.
func waitForWithin(t *testing.T, hub *fleet.Hub, id, what string, within time.Duration, cond func(*dockwellv1.Server) bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		s, err := hub.Get(id)
		if err == nil && cond(s) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s; last state %v (%v)", what, s, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAgentStreamsToTheFleet(t *testing.T) {
	s := startStack(t, 5*time.Second)
	id := s.enrollLocal(t)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: fakeCollector()})
		close(done)
	}()

	waitFor(t, s.hub, id.ServerID, "the agent connects and reports", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED &&
			srv.GetInventory().GetOsName() == "Debian GNU/Linux 13 (trixie)" &&
			srv.GetStats().GetMemoryUsedBytes() == 3<<30
	})
	// The server's history gets each sample the fleet does (ADR 0065).
	if got := s.history.of(id.ServerID); got.GetMemoryUsedBytes() != 3<<30 || got.GetInterval() == nil {
		t.Errorf("the history was handed %v", got)
	}

	cancel()
	<-done
	waitFor(t, s.hub, id.ServerID, "the stream closes", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_UNREACHABLE
	})
}

func TestReturningAgentIsHiddenUntilAdmissionFinishes(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	begin := func(context.Context, string) (bool, func(), error) {
		return true, func() {}, nil
	}
	admit := agentapi.WithAdmission(begin, func(ctx context.Context, _ string) error {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	})
	logger := slog.New(slog.DiscardHandler)
	s := startStackWith(t, 5*time.Second, logger, true, admit)
	member := s.enrollLocal(t)
	dir := t.TempDir()
	startAgent := func() func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = agent.Run(ctx, agent.Config{Logger: logger, Dir: dir, Identity: member, Build: buildinfo.Read(), Collector: fakeCollector()})
		}()
		stop := func() { cancel(); <-done }
		t.Cleanup(stop)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the agent did not reach admission")
		}
		return stop
	}
	stop := startAgent()
	if _, online := s.agents.Agent(member.ServerID); !online {
		t.Fatal("engine cannot send stale cleanup calls")
	}
	if srv, _ := s.hub.Get(member.ServerID); srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED {
		t.Fatal("the returning agent is in fleet lists before cleanup")
	}
	if !s.hub.Admissions()[member.ServerID] {
		t.Fatal("the hub did not exclude the returning agent from fleet ingress")
	}
	stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, online := s.agents.Agent(member.ServerID); !online {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the cleanup stream stayed open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !s.hub.Admissions()[member.ServerID] {
		t.Fatal("dropping the cleanup stream exposed stale ingress")
	}
	startAgent()
	close(release)
	waitFor(t, s.hub, member.ServerID, "stale cleanup completes", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED && srv.GetStats() != nil && !s.hub.Admissions()[member.ServerID]
	})
}

// Scripts count connected servers from the control plane's JSON log, with
// scripts/connected.awk, because the API needs a session they don't have.
// This pins what they read: the messages, and the server attribute that
// carries the ID. Renaming any of them fails here, not silently there.
func TestConnectionsCanBeCountedFromTheLog(t *testing.T) {
	logs := &syncBuffer{}
	logger, err := logging.New(logs, logging.Options{Level: "info", Format: logging.FormatJSON})
	if err != nil {
		t.Fatal(err)
	}
	s := startStackLogging(t, 5*time.Second, logger)
	own := s.enrollLocal(t)
	tk, err := s.auth.CreateTicket(t.Context(), s.url, "cli:test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := enroll.Join(t.Context(), tk.Value, "hz-2", buildinfo.Read())
	if err != nil {
		t.Fatal(err)
	}
	// Two servers, so a count that lost track of which is which shows.
	start := func(id *enroll.Identity) (stop func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: fakeCollector()})
			close(done)
		}()
		waitFor(t, s.hub, id.ServerID, "the agent connects", func(srv *dockwellv1.Server) bool {
			return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED
		})
		waitForLog(t, logs, "server connected", id.ServerID)
		return func() { cancel(); <-done }
	}
	stopOwn := start(own)
	defer stopOwn()
	stopJoined := start(joined)
	countConnected(t, logs, "2")

	stopJoined()
	waitForLog(t, logs, "server disconnected", joined.ServerID)
	countConnected(t, logs, "1")
}

// waitForLog waits until the log has a record with msg whose "server"
// attribute is serverID.
func waitForLog(t *testing.T, logs *syncBuffer, msg, serverID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for line := range strings.Lines(logs.String()) {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg && rec["server"] == serverID {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the control plane never logged %q with server %s, which scripts/connected.awk counts:\n%s", msg, serverID, logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// countConnected runs scripts/connected.awk on the log, as the scripts do.
func countConnected(t *testing.T, logs *syncBuffer, want string) {
	t.Helper()
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("no awk to run scripts/connected.awk with")
	}
	path := filepath.Join(t.TempDir(), "control.log")
	if err := os.WriteFile(path, []byte(logs.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), awk, "-f", filepath.Join("..", "..", "..", "scripts", "connected.awk"), path).CombinedOutput()
	if err != nil {
		t.Fatalf("scripts/connected.awk: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("scripts/connected.awk counts %s connected, want %s, from:\n%s", got, want, logs.String())
	}
}

// syncBuffer collects log lines from any goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestAJoinedServerIsListedBeforeItsAgentConnects(t *testing.T) {
	s := startStack(t, 5*time.Second)
	tk, err := s.auth.CreateTicket(t.Context(), s.url, "cli:test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	id, err := enroll.Join(t.Context(), tk.Value, "hz-2", buildinfo.Read())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := s.hub.Get(id.ServerID)
	if err != nil {
		t.Fatalf("the fleet doesn't know the server that just joined: %v", err)
	}
	if srv.GetName() != "hz-2" || srv.GetConnection() != dockwellv1.Connection_CONNECTION_PENDING {
		t.Errorf("got %s %v, want hz-2 waiting for its agent", srv.GetName(), srv.GetConnection())
	}
}

func TestRevokingClosesAnOpenStream(t *testing.T) {
	s := startStack(t, 5*time.Second)
	id := s.enrollLocal(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: fakeCollector()})
	}()
	waitFor(t, s.hub, id.ServerID, "the agent connects", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED
	})

	if err := s.auth.Revoke(t.Context(), id.ServerID, "cli:test"); err != nil {
		t.Fatal(err)
	}
	// The stream closes and the server leaves the fleet, rather than
	// lingering as unreachable.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := s.hub.Get(id.ServerID)
		if errors.Is(err, fleet.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the revoked server is still in the fleet (%v)", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestASilentStreamIsClosed(t *testing.T) {
	s := startStack(t, 150*time.Millisecond)
	id := s.enrollLocal(t)
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stream := client.Connect(t.Context())
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); err != nil {
		t.Fatalf("no welcome: %v", err)
	}
	// Then say nothing: the control plane closes the stream.
	_, err = nextCall(stream)
	if connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Errorf("after silence = %v, want DeadlineExceeded", err)
	}
}

func TestAStreamMustSayHelloInTime(t *testing.T) {
	s := startStack(t, 150*time.Millisecond)
	id := s.enrollLocal(t)
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stream := client.Connect(t.Context())
	// Open the stream with an empty send of headers only, then say nothing.
	if err := stream.Send(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Errorf("a stream without a hello = %v, want DeadlineExceeded", err)
	}
}

func TestAnOutdatedCertificateCantConnect(t *testing.T) {
	s := startStack(t, 5*time.Second)
	old := s.enrollLocal(t)
	// Two renewals later, the first certificate is neither current nor the
	// one being replaced.
	serial := pki.SerialString(old.Cert())
	for range 2 {
		_, csr, err := pki.NewServerKey()
		if err != nil {
			t.Fatal(err)
		}
		cert, err := s.auth.Renew(t.Context(), old.ServerID, serial, csr)
		if err != nil {
			t.Fatal(err)
		}
		serial = pki.SerialString(cert)
	}
	client, release, err := old.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stream := client.Connect(t.Context())
	_ = stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{}}})
	if _, err := stream.Receive(); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("connecting with an outdated certificate = %v, want PermissionDenied", err)
	}
}

func TestRenewalsWorkWhileTheStreamIsOpen(t *testing.T) {
	s := startStack(t, 5*time.Second)
	id := s.enrollLocal(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: fakeCollector()})
	}()
	waitFor(t, s.hub, id.ServerID, "the agent connects", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED
	})
	// Each renewal must present the certificate before it, not the one the
	// stream's connection was made with.
	for i := range 3 {
		if err := id.Renew(t.Context()); err != nil {
			t.Fatalf("renewal %d: %v", i+1, err)
		}
	}
	waitFor(t, s.hub, id.ServerID, "the stream comes back on the new certificate", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED
	})
}

func TestAStreamMustStartWithHello(t *testing.T) {
	s := startStack(t, 5*time.Second)
	id := s.enrollLocal(t)
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stream := client.Connect(t.Context())
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Stats{Stats: &dockwellv1.ServerStats{}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("stats before a hello = %v, want InvalidArgument", err)
	}
}

// openStream connects to the agent listener as id's agent would, says
// hello with kinds, as an agent that writes a command's values in, and
// returns the stream once the control plane welcomes it.
func openStream(t *testing.T, id *enroll.Identity, kinds ...string) *connect.BidiStreamForClient[agentv1.ConnectRequest, agentv1.ConnectResponse] {
	t.Helper()
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream := client.Connect(ctx)
	t.Cleanup(func() { _ = stream.CloseRequest(); _ = stream.CloseResponse() })
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{Kinds: kinds, WritesReferences: true, ReadsTakenReferences: true}}}); err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Receive(); err != nil || msg.GetWelcome() == nil {
		t.Fatalf("the hello was answered with %v, %v, want a welcome", msg, err)
	}
	return stream
}

// A stream with no calls to wait for, as when the control plane reaches no
// agent over it, answers Draining at once: the agent moves to its renewed
// certificate without waiting out its drain limit.
func TestDrainingIsAnsweredWithoutCalls(t *testing.T) {
	s := startStackWith(t, 5*time.Second, slog.New(slog.DiscardHandler), false)
	stream := openStream(t, s.enrollLocal(t))
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Draining{Draining: &agentv1.Draining{}}}); err != nil {
		t.Fatal(err)
	}
	answered := make(chan *agentv1.ConnectResponse, 1)
	go func() {
		msg, _ := nextCall(stream)
		answered <- msg
	}()
	select {
	case msg := <-answered:
		if msg.GetDrained() == nil {
			t.Errorf("Draining was answered with %v, want Drained", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Draining wasn't answered; the agent would wait out its drain limit")
	}
}

// An agent from before a command could name a value is warned of as it connects,
// with what that holds back and how to fix it. One that writes a command's values in
// isn't.
func TestAnOlderAgentIsWarnedOfAsItConnects(t *testing.T) {
	const warning = "the agent is from before a command could name a value, so nothing on this server that names one is read, planned or applied until you update the agent"
	logs := &syncBuffer{}
	logger, err := logging.New(logs, logging.Options{Level: "info", Format: logging.FormatJSON})
	if err != nil {
		t.Fatal(err)
	}
	s := startStackLogging(t, 5*time.Second, logger)
	id := s.enrollLocal(t)
	records := func(msg string) (n int) {
		for line := range strings.Lines(logs.String()) {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg && rec["server"] == id.ServerID &&
				(msg != warning || rec["level"] == "WARN" && rec["agent"] == "v0.2.0") {
				n++
			}
		}
		return n
	}
	// say says hello, closes the stream once it is welcome, and waits for the
	// control plane to log the nth disconnect, which comes after whatever it logged
	// of that stream.
	say := func(hello *agentv1.Hello, nth int) {
		client, release, err := id.Client()
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream := client.Connect(ctx)
		if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: hello}}); err != nil {
			t.Fatal(err)
		}
		if msg, err := stream.Receive(); err != nil || msg.GetWelcome() == nil {
			t.Fatalf("the hello was answered with %v, %v, want a welcome", msg, err)
		}
		_ = stream.CloseRequest()
		_ = stream.CloseResponse()
		for deadline := time.Now().Add(5 * time.Second); records("server disconnected") < nth; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the control plane never logged the agent as gone:\n%s", logs.String())
			}
		}
	}
	older := buildinfo.Info{Version: "v0.2.0"}.Proto()
	say(&agentv1.Hello{Build: older}, 1)
	if n := records(warning); n != 1 {
		t.Errorf("an older agent connecting was warned of %d times, want once, with its version, as a warning:\n%s", n, logs.String())
	}
	say(&agentv1.Hello{Build: older, WritesReferences: true, ReadsTakenReferences: true}, 2)
	if n := records(warning); n != 1 || records("server connected") != 2 {
		t.Errorf("an agent that writes references in was warned of too:\n%s", logs.String())
	}
}

type heardAddress struct {
	mu    sync.Mutex
	heard []*agentv1.PublicAddress
}

func (h *heardAddress) SetPublicAddress(known *agentv1.PublicAddress) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.heard = append(h.heard, known)
}

func (h *heardAddress) last() *agentv1.PublicAddress {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.heard) == 0 {
		return nil
	}
	return h.heard[len(h.heard)-1]
}

// A real agent behind NAT, as on Oracle: what it finds out reaches the fleet, the
// fleet's word comes back to it over the stream, and a person setting the address
// goes the same way. Its own stream on loopback says nothing of where it is.
func TestAPublicAddressGoesRoundThroughARealStream(t *testing.T) {
	s := startStack(t, 5*time.Second)
	id := s.enrollLocal(t)
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/opc/v2/instance/id" || r.Header.Get("Authorization") != "Bearer Oracle" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ocid1.instance.oc1"))
	}))
	defer metadata.Close()
	collector := fakeCollector()
	collector.Metadata = metadata.URL
	// Metadata counts only where the machine's own firmware names that provider.
	if root, ok := collector.Root.(fstest.MapFS); ok {
		root["sys/class/dmi/id/chassis_asset_tag"] = &fstest.MapFile{Data: []byte("OracleCloud.com\n")}
	}
	collector.Addresses = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("10.0.0.25"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	heard := &heardAddress{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: collector, Public: heard, NoLookup: true})
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	waitFor(t, s.hub, id.ServerID, "the metadata service says it's Oracle", func(srv *dockwellv1.Server) bool {
		return srv.GetNetwork().GetProvider() == dockwellv1.CloudProvider_CLOUD_PROVIDER_ORACLE &&
			srv.GetNetwork().GetShape() == dockwellv1.NetworkShape_NETWORK_SHAPE_CLOUD_NAT
	})
	if srv, _ := s.hub.Get(id.ServerID); srv.GetNetwork().GetIpv4() != nil {
		t.Errorf("loopback or Oracle's metadata gave it an address: %v", srv.GetNetwork())
	}

	if _, err := s.hub.SetPublicAddress(t.Context(), id.ServerID, "203.0.113.50", false, fleet.Setting{Actor: "user:usr_1", Surface: "panel"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	want := &agentv1.PublicAddress{
		Addresses: []*agentv1.KnownAddress{{Address: "203.0.113.50", WayIn: true}},
		Provider:  dockwellv1.CloudProvider_CLOUD_PROVIDER_ORACLE,
	}
	for !proto.Equal(heard.last(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("the agent heard %v", heard.last())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A ticket can name where else to go, and a server that can't get through the
// first goes on: that's how one on the control server's own network joins when a
// public address doesn't come back in. It joins for good through the one that worked.
func TestATicketGoesOnToItsNextAddress(t *testing.T) {
	s := startStack(t, 5*time.Second)
	// An address nothing listens on, and that nothing else is given while the test runs.
	dead := "https://" + testport.Addr(t, "127.0.0.1")

	tk, err := s.auth.CreateTicket(t.Context(), dead, "cli:test", time.Hour, s.url)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := enroll.Join(t.Context(), tk.Value, "hz-2", buildinfo.Read())
	if err != nil {
		t.Fatal(err)
	}
	if joined.ControlURL != s.url {
		t.Errorf("it joined through %s, want %s", joined.ControlURL, s.url)
	}

	// Spent, it's refused, and that's no reason to try anywhere else.
	_, err = enroll.Join(t.Context(), tk.Value, "hz-3", buildinfo.Read())
	if err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("spending it again: %v", err)
	}

	nowhere, err := s.auth.CreateTicket(t.Context(), dead, "cli:test", time.Hour, dead)
	if err != nil {
		t.Fatal(err)
	}
	_, err = enroll.Join(t.Context(), nowhere.Value, "hz-4", buildinfo.Read())
	if err == nil || !strings.Contains(err.Error(), "can't reach the control plane at "+dead) || !strings.Contains(err.Error(), "Check that its port is open") {
		t.Errorf("with nowhere to go: %v", err)
	}
}

// A server joining checks the listener's certificate against the address it
// dials, and a public address is found after the listener starts.
func TestTheAgentListenerNamesAnAddressFoundLater(t *testing.T) {
	s := startStack(t, 5*time.Second)
	cfg, addHost := agentapi.TLSConfig(s.auth, []string{"127.0.0.1"})
	leaf := func() *x509.Certificate {
		t.Helper()
		cert, err := cfg.GetCertificate(nil)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	if err := leaf().VerifyHostname("203.0.113.50"); err == nil {
		t.Fatal("it names an address it was never given")
	}
	addHost("203.0.113.50")
	got := leaf()
	if err := got.VerifyHostname("203.0.113.50"); err != nil {
		t.Errorf("after adding it: %v", err)
	}
	if err := got.VerifyHostname("127.0.0.1"); err != nil {
		t.Errorf("it lost what it had: %v", err)
	}
}

// A server joins through an address found after the listener started, once its
// certificate names it, and not before: a joining server checks the name it dials.
func TestAJoinGoesThroughAnAddressTheListenerAddedLater(t *testing.T) {
	s := startStack(t, 5*time.Second)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(s.url, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	later := "https://localhost:" + port
	join := func() error {
		t.Helper()
		tk, err := s.auth.CreateTicket(t.Context(), later, "cli:test", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		_, err = enroll.Join(t.Context(), tk.Value, "hz-2", buildinfo.Read())
		return err
	}
	if err := join(); err == nil {
		t.Fatal("it joined through a name the certificate doesn't have")
	}
	s.addHost("localhost")
	if err := join(); err != nil {
		t.Errorf("once the certificate names it: %v", err)
	}
}

// An agent samples at the stream's heartbeat while nobody watches, and at once, then
// often, when someone starts to (ADR 0040).
func TestAgentsSampleOftenOnlyWhileWatched(t *testing.T) {
	s := startStack(t, time.Minute)
	id := s.enrollLocal(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: fakeCollector()})
		close(done)
	}()
	defer func() { cancel(); <-done }()

	waitFor(t, s.hub, id.ServerID, "the agent connects, at the pace for nobody watching", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED &&
			srv.GetStats().GetInterval().AsDuration() == fleet.IdleInterval
	})
	watch, stop := context.WithCancel(t.Context())
	defer stop()
	s.hub.Watch(watch)
	// Long before the next heartbeat would come.
	waitFor(t, s.hub, id.ServerID, "a sample comes at once, at the pace for watching", func(srv *dockwellv1.Server) bool {
		return srv.GetStats().GetInterval().AsDuration() == fleet.StatsInterval
	})
}

// Once the last page goes, agents slow down to the stream's heartbeat, over the
// stream itself, and the sample after says so (ADR 0040).
func TestAgentsSlowDownOnceNobodyWatches(t *testing.T) {
	t.Parallel() // the slower pace takes its own length to show
	s := startStack(t, time.Minute)
	s.hub.SlowDownAfter(50 * time.Millisecond)
	id := s.enrollLocal(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: fakeCollector()})
		close(done)
	}()
	defer func() { cancel(); <-done }()

	watch, stop := context.WithCancel(t.Context())
	s.hub.Watch(watch)
	waitFor(t, s.hub, id.ServerID, "a sample at the pace for watching", func(srv *dockwellv1.Server) bool {
		return srv.GetStats().GetInterval().AsDuration() == fleet.StatsInterval
	})
	stop()
	waitForWithin(t, s.hub, id.ServerID, "a sample at the pace for nobody watching", 2*fleet.IdleInterval, func(srv *dockwellv1.Server) bool {
		return srv.GetStats().GetInterval().AsDuration() == fleet.IdleInterval
	})
}

// An agent from before paces ignores Pace, and its samples say no pace. So it's
// welcomed at the pace for watching, whoever watches, and told no other, as before
// paces, and its samples are said to be at that pace, or the panel would take them
// for another and lose its trends. One that follows a pace hears each change
// (ADR 0040).
func TestAnAgentFromBeforePacesStaysAtThePaceForWatching(t *testing.T) {
	type agentStream struct {
		stream *connect.BidiStreamForClient[agentv1.ConnectRequest, agentv1.ConnectResponse]
		heard  chan *agentv1.ConnectResponse
	}
	open := func(id *enroll.Identity, follows bool) agentStream {
		t.Helper()
		client, release, err := id.Client()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		stream := client.Connect(t.Context())
		t.Cleanup(func() { _ = stream.CloseRequest(); _ = stream.CloseResponse() })
		if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{FollowsPace: follows}}}); err != nil {
			t.Fatal(err)
		}
		welcome, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		want := fleet.IdleInterval
		if !follows {
			want = fleet.StatsInterval
		}
		if got := welcome.GetWelcome().GetStatsInterval().AsDuration(); got != want {
			t.Errorf("with nobody watching, an agent that follows a pace (%v) is welcomed at %v, want %v", follows, got, want)
		}
		a := agentStream{stream: stream, heard: make(chan *agentv1.ConnectResponse, 16)}
		go func() {
			for {
				msg, err := stream.Receive()
				if err != nil {
					return
				}
				a.heard <- msg
			}
		}()
		return a
	}
	paced := func(a agentStream, within time.Duration) *agentv1.Pace {
		deadline := time.After(within)
		for {
			select {
			case msg := <-a.heard:
				if p := msg.GetPace(); p != nil {
					return p
				}
			case <-deadline:
				return nil
			}
		}
	}

	t.Run("from before paces", func(t *testing.T) {
		s := startStack(t, time.Minute)
		id := s.enrollLocal(t)
		a := open(id, false)
		// Its samples say no pace, as it's from before them.
		if err := a.stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Stats{Stats: &dockwellv1.ServerStats{Time: timestamppb.Now()}}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, s.hub, id.ServerID, "its sample said to be at the pace for watching", func(srv *dockwellv1.Server) bool {
			return srv.GetStats().GetInterval().AsDuration() == fleet.StatsInterval
		})
		watch, stop := context.WithCancel(t.Context())
		defer stop()
		s.hub.Watch(watch)
		if p := paced(a, 200*time.Millisecond); p != nil {
			t.Errorf("an agent from before paces is told %v", p)
		}
	})
	t.Run("following a pace", func(t *testing.T) {
		s := startStack(t, time.Minute)
		s.hub.SlowDownAfter(50 * time.Millisecond)
		a := open(s.enrollLocal(t), true)
		watch, stop := context.WithCancel(t.Context())
		s.hub.Watch(watch)
		if p := paced(a, 5*time.Second); p.GetStatsInterval().AsDuration() != fleet.StatsInterval {
			t.Errorf("once someone watches, it's told %v", p)
		}
		stop()
		if p := paced(a, 5*time.Second); p.GetStatsInterval().AsDuration() != fleet.IdleInterval {
			t.Errorf("once nobody does, it's told %v", p)
		}
	})
}

// An agent made to say what one from before paces says, through Config.Hello, goes
// on at the pace for watching while nobody does.
func TestAnAgentThatSaysItsFromBeforePacesSamplesAtThePaceForWatching(t *testing.T) {
	s := startStack(t, time.Minute)
	id := s.enrollLocal(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	older := func(h *agentv1.Hello) { h.FollowsPace = false }
	go func() {
		_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: t.TempDir(), Identity: id, Build: buildinfo.Read(), Collector: fakeCollector(), Hello: older})
		close(done)
	}()
	defer func() { cancel(); <-done }()
	waitFor(t, s.hub, id.ServerID, "it samples at the pace for watching, with nobody watching", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED &&
			srv.GetStats().GetInterval().AsDuration() == fleet.StatsInterval
	})
}

// A stream may say nothing for a while before it's closed, and an agent is never
// told a pace slower than a third of that, so a slow uplink or a sample held up
// by TCP's backoff, or two, doesn't close it.
func TestNoPaceLeavesAStreamCloseToSilent(t *testing.T) {
	if 3*fleet.IdleInterval > agentapi.UnreachableAfter {
		t.Errorf("agents send a sample every %v while nobody watches, too close to the %v a stream may be silent", fleet.IdleInterval, agentapi.UnreachableAfter)
	}
	silence := 15 * time.Second
	s := startStack(t, silence)
	client, release, err := s.enrollLocal(t).Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stream := client.Connect(t.Context())
	defer func() { _ = stream.CloseRequest(); _ = stream.CloseResponse() }()
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{FollowsPace: true}}}); err != nil {
		t.Fatal(err)
	}
	welcome, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := welcome.GetWelcome().GetStatsInterval().AsDuration(); got > silence/3 {
		t.Errorf("a stream closed after %v of silence is welcomed at a pace of %v, want %v at most", silence, got, silence/3)
	}
}

// An unknown ContainerUsageUnread value from a newer agent is clamped to
// UNSPECIFIED before it enters history or fleet state (#1073 L6).
func TestUnknownContainerUsageUnreadClampedBeforeHistory(t *testing.T) {
	s := startStack(t, time.Minute)
	id := s.enrollLocal(t)
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stream := client.Connect(t.Context())
	defer func() { _ = stream.CloseRequest(); _ = stream.CloseResponse() }()
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{FollowsPace: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s.hub, id.ServerID, "connected", func(srv *dockwellv1.Server) bool {
		return srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED
	})

	// Send an unknown enum value (99) and verify both history and fleet state clamp it.
	t1 := timestamppb.New(time.Unix(1_800_000_001, 0))
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Stats{Stats: &dockwellv1.ServerStats{
		Time:             t1,
		ContainersUnread: dockwellv1.ContainerUsageUnread(99),
	}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s.hub, id.ServerID, "unknown unread sample recorded", func(srv *dockwellv1.Server) bool {
		return srv.GetStats().GetTime().AsTime().Equal(t1.AsTime())
	})
	srv, err := s.hub.Get(id.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.GetStats().GetContainersUnread(); got != dockwellv1.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_UNSPECIFIED {
		t.Errorf("fleet ContainersUnread = %v, want UNSPECIFIED", got)
	}
	if got := s.history.of(id.ServerID).GetContainersUnread(); got != dockwellv1.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_UNSPECIFIED {
		t.Errorf("history ContainersUnread = %v, want UNSPECIFIED", got)
	}

	// Known enum values pass through unchanged.
	t2 := timestamppb.New(time.Unix(1_800_000_002, 0))
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Stats{Stats: &dockwellv1.ServerStats{
		Time:             t2,
		ContainersUnread: dockwellv1.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_NO_CGROUP_V2,
	}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s.hub, id.ServerID, "known unread sample recorded", func(srv *dockwellv1.Server) bool {
		return srv.GetStats().GetTime().AsTime().Equal(t2.AsTime())
	})
	srv, err = s.hub.Get(id.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.GetStats().GetContainersUnread(); got != dockwellv1.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_NO_CGROUP_V2 {
		t.Errorf("fleet ContainersUnread = %v, want NO_CGROUP_V2", got)
	}
	if got := s.history.of(id.ServerID).GetContainersUnread(); got != dockwellv1.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_NO_CGROUP_V2 {
		t.Errorf("history ContainersUnread = %v, want NO_CGROUP_V2", got)
	}
}
