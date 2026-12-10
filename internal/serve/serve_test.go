// SPDX-License-Identifier: AGPL-3.0-only

package serve

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/testport"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := Listen(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func TestShutdownEndsLongRunningRequests(t *testing.T) {
	started := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done() // a stream that only ends when told to
	})
	ln := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, h, Options{Name: "test", Logger: discard(), StreamGrace: 50 * time.Millisecond})
	}()
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/stream", http.NoBody)
		if res, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()
	<-started

	begin := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v, want a clean shutdown", err)
		}
		if took := time.Since(begin); took > 2*time.Second {
			t.Errorf("shutdown took %v; the stream should have been cancelled after the grace period", took)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't return; the open stream held up shutdown")
	}
}

func TestServesHTTP2OverTLS(t *testing.T) {
	ca, err := pki.NewCA("ins_test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.IssueServing([]string{"127.0.0.1"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ln := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.Proto)
		}), Options{Name: "test", Logger: discard(), TLS: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	var p http.Protocols
	p.SetHTTP2(true)
	client := &http.Client{Transport: &http.Transport{
		Protocols:       &p,
		TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS13},
	}}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+ln.Addr().String()+"/", http.NoBody)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if string(body) != "HTTP/2.0" {
		t.Errorf("protocol = %q, want HTTP/2.0", body)
	}
}

func TestListenWrapsErrors(t *testing.T) {
	ln := listen(t)
	defer ln.Close()
	if _, err := Listen(t.Context(), ln.Addr().String()); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("busy port: got %v, want an error wrapping EADDRINUSE", err)
	}
	_, err := Listen(t.Context(), "no-port-here")
	var addrErr *net.AddrError
	if !errors.As(err, &addrErr) {
		t.Errorf("malformed address: got %v, want a *net.AddrError", err)
	}
}

func TestRecoverKeepsServing(t *testing.T) {
	h := Recover(discard(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", http.NoBody))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
}

func TestLevelFor(t *testing.T) {
	for _, tt := range []struct {
		code connect.Code
		err  error
		want slog.Level
	}{
		{connect.CodeInternal, nil, slog.LevelError},
		{connect.CodeUnimplemented, nil, slog.LevelError},
		{connect.CodeInvalidArgument, nil, slog.LevelInfo},
		{connect.CodeNotFound, nil, slog.LevelInfo},
		{connect.CodeCanceled, context.Canceled, slog.LevelDebug},
		{connect.CodeDeadlineExceeded, context.DeadlineExceeded, slog.LevelInfo},
	} {
		if got := levelFor(tt.code, tt.err); got != tt.want {
			t.Errorf("levelFor(%v) = %v, want %v", tt.code, got, tt.want)
		}
	}
}

// Once requests are cancelled, whatever stays open holds nothing worth
// waiting for: a handler that ignores cancellation, or a connection that
// began just as shutdown did. It is closed soon after, not waited on until
// the timeout.
func TestShutdownDoesntWaitOnWhatIgnoresCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-release // ignores the request's context
	})
	ln := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, h, Options{Name: "test", Logger: discard(), StreamGrace: 50 * time.Millisecond, ShutdownTimeout: 10 * time.Second})
	}()
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/stream", http.NoBody)
		if res, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()
	<-started

	begin := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve = %v, want a clean shutdown", err)
		}
		if took := time.Since(begin); took > 3*time.Second {
			t.Errorf("shutdown took %v; it should close what's left soon after cancelling requests", took)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Serve waited on a handler that ignores cancellation")
	}
}

// logged is what the interceptor logged, by level and message.
type logged struct {
	mu    sync.Mutex
	lines []string
}

func (l *logged) Enabled(context.Context, slog.Level) bool { return true }
func (l *logged) Handle(_ context.Context, r slog.Record) error {
	var code string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "code" {
			code = a.Value.String()
		}
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, r.Level.String()+" "+r.Message+" "+code)
	return nil
}
func (l *logged) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logged) WithGroup(string) slog.Handler      { return l }

func (l *logged) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// A call its caller left isn't a failure, so it logs at debug, and a bare
// context.Canceled answers canceled, not unknown. Only the request's own context
// says the caller left: a handler's own deadline or cancel, a fault wrapping one,
// and a fault of the server's own while the caller left all log as they would
// (#112).
func TestACanceledCallIsNoFailure(t *testing.T) {
	logs := &logged{}
	opts := connect.WithInterceptors(logInterceptor{logger: slog.New(logs)})
	// A call whose name starts with Left waits until the test ends its request's
	// context, as the caller going away does, then answers as it says.
	var mu sync.Mutex
	leave := map[string]context.CancelFunc{}
	entered := make(chan string, 1)
	mux := http.NewServeMux()
	unary := func(name string, answer func(ctx context.Context) error) {
		mux.Handle("/test.v1.Test/"+name, connect.NewUnaryHandler("/test.v1.Test/"+name,
			func(ctx context.Context, _ *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
				if strings.HasPrefix(name, "Left") {
					entered <- name
					<-ctx.Done()
				}
				return nil, answer(ctx)
			}, opts))
	}
	unary("LeftBare", func(context.Context) error { return fmt.Errorf("can't list services: %w", context.Canceled) })
	unary("LeftFault", func(context.Context) error { return errors.New("the store is broken") })
	unary("OwnDeadline", func(ctx context.Context) error {
		c, cancel := context.WithTimeout(ctx, time.Millisecond)
		defer cancel()
		<-c.Done()
		return fmt.Errorf("the agent didn't answer: %w", c.Err())
	})
	unary("OwnCancel", func(ctx context.Context) error {
		c, cancel := context.WithCancel(ctx)
		cancel()
		return fmt.Errorf("a worker stopped: %w", c.Err())
	})
	unary("InternalWrapsCanceled", func(context.Context) error {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("store: %w", context.Canceled))
	})
	unary("UnavailableWrapsCanceled", func(context.Context) error {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("agent lost: %w", context.Canceled))
	})
	// A log view's stream, which reading fails with canceled as its client resets
	// it, wrapping nothing of context's.
	mux.Handle("/test.v1.Test/LeftStream", connect.NewClientStreamHandler("/test.v1.Test/LeftStream",
		func(ctx context.Context, s *connect.ClientStream[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			if s.Receive() {
				entered <- "LeftStream"
			}
			<-ctx.Done()
			return nil, connect.NewError(connect.CodeCanceled, errors.New("stream reset by the client"))
		}, opts))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		mu.Lock()
		leave[strings.TrimPrefix(r.URL.Path, "/test.v1.Test/")] = cancel
		mu.Unlock()
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	call := func(name string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = connect.NewClient[emptypb.Empty, emptypb.Empty](srv.Client(), srv.URL+"/test.v1.Test/"+name).
				CallUnary(t.Context(), connect.NewRequest(&emptypb.Empty{}))
		}()
		if strings.HasPrefix(name, "Left") {
			<-entered
			mu.Lock()
			leave[name]()
			mu.Unlock()
		}
		<-done
	}

	cases := []struct{ name, want string }{
		{"LeftBare", "DEBUG rpc canceled canceled"},
		{"LeftFault", "ERROR rpc failed unknown"},
		{"OwnDeadline", "ERROR rpc failed unknown"},
		{"OwnCancel", "ERROR rpc failed unknown"},
		{"InternalWrapsCanceled", "ERROR rpc failed internal"},
		{"UnavailableWrapsCanceled", "INFO rpc failed unavailable"},
	}
	var want []string
	for _, c := range cases {
		call(c.name)
		want = append(want, c.want)
	}
	stream := connect.NewClient[emptypb.Empty, emptypb.Empty](srv.Client(), srv.URL+"/test.v1.Test/LeftStream").CallClientStream(t.Context())
	if err := stream.Send(&emptypb.Empty{}); err != nil {
		t.Fatal(err)
	}
	<-entered
	mu.Lock()
	leave["LeftStream"]()
	mu.Unlock()
	_, _ = stream.CloseAndReceive()
	want = append(want, "DEBUG rpc canceled canceled")

	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(logs.all(), want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := logs.all()
	for i, c := range cases {
		if i >= len(got) || got[i] != c.want {
			t.Errorf("%s logged %q, want %q", c.name, at(got, i), c.want)
		}
	}
	if at(got, len(cases)) != want[len(cases)] {
		t.Errorf("a stream its client reset logged %q, want %q", at(got, len(cases)), want[len(cases)])
	}
}

func at(list []string, i int) string {
	if i < len(list) {
		return list[i]
	}
	return ""
}

// A listener Serve stops serving is free once Serve returns, though processes start
// all the while: a child between its fork and its exec holds a copy of the listener,
// which would keep its port taken past the close (#756).
func TestAPortIsFreeOnceServeReturnsWhileProcessesStart(t *testing.T) {
	t.Parallel()
	bin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true to start")
	}
	forks, stopForks := context.WithCancel(t.Context())
	var started sync.WaitGroup
	for range 8 {
		started.Go(func() {
			for forks.Err() == nil {
				_ = exec.CommandContext(forks, bin).Run()
			}
		})
	}
	defer started.Wait()
	defer stopForks()
	logger := slog.New(slog.DiscardHandler)
	for range 50 {
		ln := testport.Listen(t, "127.0.0.1")
		addr := ln.Addr().String()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- Serve(ctx, ln, http.NotFoundHandler(), Options{Name: "test", Logger: logger}) }()
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		again, err := Listen(t.Context(), addr)
		if err != nil {
			t.Fatalf("the port isn't free once Serve returned: %v", err)
		}
		_ = again.Close()
	}
}

// A listener whose descriptor another holder still has, as a child between its
// fork and its exec does, frees its port as it closes (#756).
func TestAClosedListenerFreesItsPortThoughACopyIsHeld(t *testing.T) {
	t.Parallel()
	ln := testport.Listen(t, "127.0.0.1")
	addr := ln.Addr().String()
	raw, err := ln.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	held := -1
	if err := raw.Control(func(fd uintptr) { held, err = syscall.Dup(int(fd)) }); err != nil || held < 0 {
		t.Fatalf("can't copy the listener's descriptor: %v", err)
	}
	defer func() { _ = syscall.Close(held) }()
	if err := (forkSafe{ln}).Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Listen(t.Context(), addr)
	if err != nil {
		t.Fatalf("the port is held by a copy of a closed listener: %v", err)
	}
	_ = again.Close()
}

// DOCKWELL_TEST_HTTP_LISTEN and DOCKWELL_TEST_HTTPS_LISTEN are honored only
// when DOCKWELL_TEST is set, preserve address families on wildcard binds,
// coexist with a 127.0.0.2 listener, and release cleanly on Close.
func TestListenOverrideOnlyUnderDockwellTest(t *testing.T) {
	t.Parallel()

	// Without DOCKWELL_TEST enabled, override env vars must be ignored by both
	// testOverrideFor and listenWithEnv itself (C4).
	for name, env := range map[string]map[string]string{
		"unset":               {envTestHTTPSListen: "not-an-ip"},
		"DOCKWELL_TEST=0":     {envTest: "0", envTestHTTPSListen: "not-an-ip"},
		"DOCKWELL_TEST=false": {envTest: "false", envTestHTTPSListen: "not-an-ip"},
		"specific host":       {envTest: "1", envTestHTTPSListen: "not-an-ip"},
	} {
		addr := ":443"
		if name == "specific host" {
			addr = "127.0.0.1:443"
		}
		getenv := func(k string) string { return env[k] }
		if _, _, _, ok := testOverrideFor(addr, getenv); ok {
			t.Errorf("%s: testOverrideFor(%q) matched unexpectedly", name, addr)
		}
		// Calling listenWithEnv directly must NOT enter listenOverride (which would
		// fail parsing "not-an-ip" with an error naming DOCKWELL_TEST_HTTPS_LISTEN).
		ln, err := listenWithEnv(t.Context(), addr, getenv)
		if ln != nil {
			_ = ln.Close()
		}
		if err != nil && strings.Contains(err.Error(), envTestHTTPSListen) {
			t.Errorf("%s: listenWithEnv entered override path despite gate: %v", name, err)
		}
	}

	// Verify DOCKWELL_TEST=1 DOES enter listenOverride and fails on invalid IP.
	if ln, err := listenWithEnv(t.Context(), ":443", func(k string) string {
		if k == envTest {
			return "1"
		}
		if k == envTestHTTPSListen {
			return "not-an-ip"
		}
		return ""
	}); err == nil || !strings.Contains(err.Error(), envTestHTTPSListen) {
		if ln != nil {
			_ = ln.Close()
		}
		t.Errorf("DOCKWELL_TEST=1 with invalid override = %v, want error naming %s", err, envTestHTTPSListen)
	}

	// Verify testOverrideFor preserves IPv4-only for 0.0.0.0 and dual-stack for "" and "::".
	env := func(k string) string {
		switch k {
		case envTest:
			return "1"
		case envTestHTTPSListen:
			return "127.0.0.1,::"
		}
		return ""
	}
	for _, tc := range []struct {
		addr     string
		ipv4Only bool
	}{
		{":443", false},
		{"[::]:443", false},
		{"0.0.0.0:443", true},
	} {
		_, _, ipv4Only, ok := testOverrideFor(tc.addr, env)
		if !ok || ipv4Only != tc.ipv4Only {
			t.Errorf("testOverrideFor(%q) = ipv4Only:%v ok:%v, want %v true", tc.addr, ipv4Only, ok, tc.ipv4Only)
		}
	}

	// Check whether host supports IPv6 loopback.
	hasV6 := false
	if probe, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		hasV6 = true
		_ = probe.Close()
	}
	raw := "127.0.0.1"
	if hasV6 {
		raw = "127.0.0.1,::"
	}

	// Live bind test beside a real 127.0.0.2 listener. The kernel picks the
	// alias's port, so nothing else holds it there; another test may still hold
	// the same port on 127.0.0.1 or ::, so try a few ports before failing.
	var (
		port  int
		alias net.Listener
		ln    net.Listener
	)
	for attempt := 1; ; attempt++ {
		a, err := net.Listen("tcp4", "127.0.0.2:0")
		if err != nil {
			t.Fatalf("bind alias 127.0.0.2: %v", err)
		}
		port = a.Addr().(*net.TCPAddr).Port
		l, err := listenOverride(t.Context(), ":"+strconv.Itoa(port), envTestHTTPSListen, raw, false)
		if err == nil {
			alias, ln = a, l
			break
		}
		_ = a.Close()
		if !errors.Is(err, syscall.EADDRINUSE) || attempt == 5 {
			t.Fatalf("listenOverride beside 127.0.0.2:%d failed: %v", port, err)
		}
	}
	defer func() { _ = alias.Close() }()
	portStr := strconv.Itoa(port)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}), Options{Name: "override-test", Logger: discard(), StreamGrace: 50 * time.Millisecond})
	}()

	checkGet := func(target string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+target+"/", http.NoBody)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if string(body) != "ok" {
			t.Errorf("GET %s = %q, want ok", target, body)
		}
	}
	checkGet(net.JoinHostPort("127.0.0.1", portStr))
	if hasV6 {
		checkGet(net.JoinHostPort("::1", portStr))
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve shutdown: %v", err)
	}
	// Every sub-listener must be released immediately after shutdown.
	rebind, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", portStr))
	if err != nil {
		t.Fatalf("127.0.0.1:%d still held after Serve shutdown: %v", port, err)
	}
	_ = rebind.Close()
	if hasV6 {
		rebind6, err := net.Listen("tcp6", net.JoinHostPort("::", portStr))
		if err != nil {
			t.Fatalf("[::]:%d still held after Serve shutdown: %v", port, err)
		}
		_ = rebind6.Close()
	}
}
