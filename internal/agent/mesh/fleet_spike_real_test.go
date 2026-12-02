// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/fleetaddr"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/testport"
)

func ownFleetSpikeProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	log, err := os.Create(filepath.Join(t.TempDir(), "process.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			if out, err := os.ReadFile(log.Name()); err == nil {
				t.Logf("%s\n%s", cmd.Path, out)
			}
		}
	})
}

func TestFleetSpikeHTTPHelper(t *testing.T) {
	ip := os.Getenv("DOCKWELL_FLEET_SPIKE_ADDR")
	if ip == "" {
		t.Skip("the Docker fleet fixture starts this test inside a replica's network namespace")
	}
	name := os.Getenv("DOCKWELL_FLEET_SPIKE_NAME")
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", ip+":8082")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Uint64
	s := &http.Server{ReadHeaderTimeout: time.Second, ConnState: func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/connections" {
			_, _ = fmt.Fprint(w, accepted.Load())
			return
		}
		if r.URL.Path == "/ws" {
			websocket.Handler(func(stream *websocket.Conn) {
				for {
					var message string
					if err := websocket.Message.Receive(stream, &message); err != nil {
						return
					}
					if err := websocket.Message.Send(stream, message); err != nil {
						return
					}
				}
			}).ServeHTTP(w, r)
			return
		}
		if notify := os.Getenv("DOCKWELL_FLEET_SPIKE_NOTIFY"); notify != "" && r.URL.Path == "/slow" {
			_ = os.WriteFile(notify, nil, 0o600)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, name)
	})}
	if err := s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
}

func fleetSpikeCaddyJSON(dir string, addrs ...string) []byte {
	var upstreams []map[string]string
	for _, u := range addrs {
		upstreams = append(upstreams, map[string]string{"dial": u})
	}
	file := map[string]any{"root": dir, "try_files": []string{"/serving{http.request.uri.path}/{http.request.header.Dockwell-Upstream}"}}
	health := map[string]any{
		"listen": []string{"127.0.0.1:1054"},
		"routes": []any{
			map[string]any{
				"match":  []any{map[string]any{"file": file, "path": []string{"/route"}}},
				"handle": []any{map[string]any{"handler": "static_response", "status_code": 200}},
			},
			map[string]any{"handle": []any{map[string]any{"handler": "static_response", "status_code": 503}}},
		},
	}
	visitors := map[string]any{
		"listen": []string{":18080"},
		"routes": []any{map[string]any{"handle": []any{map[string]any{
			"handler": "reverse_proxy", "upstreams": upstreams,
			"transport":      map[string]any{"protocol": "http", "dial_timeout": "1s", "keep_alive": map[string]string{"idle_timeout": "3s"}},
			"load_balancing": map[string]any{"selection_policy": map[string]string{"policy": "least_conn"}, "retries": 3, "try_duration": "3s"},
			"health_checks": map[string]any{"passive": map[string]any{"fail_duration": "3s", "max_fails": 3}, "active": map[string]any{
				"upstream": "127.0.0.1:1054", "uri": "/route", "interval": "500ms", "timeout": "400ms",
				"headers": map[string][]string{"Dockwell-Upstream": {"{http.reverse_proxy.active.target_upstream}"}},
			}},
		}}}},
	}
	b, _ := json.Marshal(map[string]any{
		"admin": map[string]any{"disabled": true},
		"apps":  map[string]any{"http": map[string]any{"servers": map[string]any{"files": health, "visitors": visitors}}},
	})
	return b
}

func TestFleetHealthFilesUnderLoadOnRealCaddy(t *testing.T) {
	bin := os.Getenv("DOCKWELL_TEST_CADDY")
	if bin == "" {
		t.Skip("set DOCKWELL_TEST_CADDY to the stock Caddy binary")
	}
	dir, err := os.MkdirTemp("", "dw-fleet-files-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	var addrs []string
	for _, name := range []string{"one", "two"} {
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, name)
		}))
		t.Cleanup(app.Close)
		addrs = append(addrs, strings.TrimPrefix(app.URL, "http://"))
	}
	files := make([]string, len(addrs))
	for i, addr := range addrs {
		files[i] = filepath.Join(dir, "serving", "route", addr)
	}
	if err := os.MkdirAll(filepath.Dir(files[0]), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files[0], nil, 0o600); err != nil {
		t.Fatal(err)
	}
	healthPort, visitorsPort := testport.Free(t), testport.Free(t)
	admin := filepath.Join(dir, "admin.sock")
	cfg := strings.NewReplacer(
		`"127.0.0.1:1054"`, fmt.Sprintf(`"127.0.0.1:%d"`, healthPort),
		`":18080"`, fmt.Sprintf(`"127.0.0.1:%d"`, visitorsPort),
		`"admin":{"disabled":true}`, fmt.Sprintf(`"admin":{"listen":%q}`, "unix/"+admin),
	).Replace(string(fleetSpikeCaddyJSON(dir, addrs...)))
	path := filepath.Join(dir, "caddy.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	start := func(resume bool) func() {
		t.Helper()
		args := []string{"run", "--config", path}
		if resume {
			args = append(args, "--resume")
		}
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
		log, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			_ = log.Close()
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
			_ = log.Close()
		})
		t.Cleanup(stop)
		return stop
	}
	stop := start(false)
	client := &http.Client{Timeout: 2 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	url := fmt.Sprintf("http://127.0.0.1:%d/", visitorsPort)
	send := func() (string, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, io.NopCloser(strings.NewReader("x")))
		if err != nil {
			return "", err
		}
		req.ContentLength = 1
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		p, err := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK {
			return "", fmt.Errorf("Caddy answered %s", res.Status)
		}
		return string(p), err
	}
	waitFor := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; {
			body, err := send()
			if body == want && err == nil {
				return
			}
			if time.Now().After(deadline) {
				raw, _ := os.ReadFile(filepath.Join(dir, "log"))
				t.Fatalf("wanted %q, got %q and %v\n%s", want, body, err, raw)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	waitFor("one")
	adminClient := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", admin)
		},
	}}
	t.Cleanup(adminClient.CloseIdleConnections)
	etag := func() string {
		t.Helper()
		res, err := adminClient.Get("http://caddy/config/apps/http/servers/visitors/routes/")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		s := res.Header.Get("Etag")
		if s == "" || res.StatusCode != http.StatusOK {
			t.Fatalf("GET of Caddy config returned %s and ETag %q", res.Status, s)
		}
		return s
	}
	before := etag()
	var sent atomic.Int64
	var failed atomic.Int64
	var first sync.Once
	var why string
	load, finish := context.WithCancel(t.Context())
	defer finish()
	var sending sync.WaitGroup
	for range 8 {
		sending.Go(func() {
			for load.Err() == nil {
				if body, err := send(); err != nil || body != "one" && body != "two" {
					failed.Add(1)
					first.Do(func() { why = fmt.Sprintf("body %q, error %v", body, err) })
				}
				sent.Add(1)
				time.Sleep(3 * time.Millisecond)
			}
		})
	}
	defer sending.Wait()
	defer finish()
	for flip := range 50 {
		next := (flip + 1) % 2
		if err := os.WriteFile(files[next], nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// Caddy must see the new file before removing the last healthy one.
		time.Sleep(700 * time.Millisecond)
		if err := os.Remove(files[1-next]); err != nil {
			t.Fatal(err)
		}
	}
	for until := time.Now().Add(15 * time.Second); sent.Load() < 10_000 && time.Now().Before(until); {
		time.Sleep(50 * time.Millisecond)
	}
	finish()
	sending.Wait()
	if sent.Load() < 10_000 || failed.Load() != 0 {
		t.Fatalf("%d requests, %d failures, first %s", sent.Load(), failed.Load(), why)
	}
	if after := etag(); after != before {
		t.Fatalf("the Caddy config changed across 50 membership flips: %q to %q", before, after)
	}
	t.Logf("%d non-replayable POSTs across 50 file flips with no Caddy config changes", sent.Load())
	stop()
	client.CloseIdleConnections()
	start(true)
	waitFor("one")
	for range 15 {
		time.Sleep(75 * time.Millisecond)
		if body, err := send(); body != "one" || err != nil {
			t.Fatalf("Caddy restarted without an agent and read the wrong serving set: %q %v", body, err)
		}
	}
	// A real admin PATCH runs the HTTP app again and closes an idle client.
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp4", fmt.Sprintf("127.0.0.1:%d", visitorsPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 1\r\n\r\nx"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the test connection returned %s before PATCH", resp.Status)
	}
	var config struct {
		Apps struct {
			HTTP struct {
				Servers map[string]map[string]any
			}
		}
	}
	if err := json.Unmarshal([]byte(cfg), &config); err != nil {
		t.Fatal(err)
	}
	server := config.Apps.HTTP.Servers["visitors"]
	server["max_header_bytes"] = 30000
	raw, err := json.Marshal(server)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://caddy/config/apps/http/servers/visitors", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	changed, err := adminClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = changed.Body.Close()
	if changed.StatusCode != http.StatusOK {
		t.Fatalf("Caddy did not accept the test change: %s", changed.Status)
	}
	var extra [1]byte
	if _, err := conn.Read(extra[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("Caddy kept the idle client across PATCH: %v", err)
	}
}

type fleetKernelCase struct {
	Dir, Docker, MeshDir string
	Group                string
	Target               fleetaddr.Target
	Wait                 bool
	Print                bool
	Marker               string
	CheckFence           bool
	Clear                bool
	MeshCleanup          bool
	Uninstall            bool
	Cold                 bool
}

func TestFleetKernelNamespaceHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_FLEET_KERNEL_FIXTURE")
	if raw == "" {
		t.Skip("the real Docker test starts this helper in the replica server")
	}
	var fixture fleetKernelCase
	if err := json.Unmarshal([]byte(raw), &fixture); err != nil {
		t.Fatal(err)
	}
	if err := fleetaddr.Probe(); err != nil {
		t.Fatalf("the fleet namespace self-test failed: %v", err)
	}
	kernel := &fleetaddr.Kernel{
		Dir: fixture.Dir, Client: docker.New(fixture.Docker), Tools: &hosttool.Runner{},
		ProxyGroup: func(context.Context) (string, error) { return fixture.Group, nil },
	}
	if fixture.MeshDir != "" {
		m := &Manager{Dir: fixture.MeshDir, Docker: kernel.Client}
		kernel.MeshAdmissions = m.FleetAdmissions
	}
	if fixture.Cold {
		m := &ingress.Manager{Dir: fixture.Dir, FleetKernel: kernel}
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.RunFleet(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			if _, err := os.Stat(filepath.Join(fixture.Dir, "fleet-stamps.json")); errors.Is(err, os.ErrNotExist) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("cold agent stopped retrying withdrawals before releasing the checkpoint")
			case <-tick.C:
			}
		}
	}
	if fixture.Uninstall {
		if fixture.MeshCleanup {
			m := &Manager{Dir: fixture.MeshDir, Docker: kernel.Client, Tools: kernel.Tools}
			if err := m.WithdrawFleetIngress(t.Context()); err != nil {
				t.Fatal(err)
			}
			saved, err := m.savedMeshPolicy()
			if err != nil || len(saved.GetIngress()) != 0 || len(saved.GetPeers()) == 0 {
				t.Fatalf("uninstall left fleet admissions or lost ordinary mesh peers: %+v %v", saved, err)
			}
		}
		if err := kernel.Uninstall(t.Context()); err != nil {
			t.Fatal(err)
		}
		fmt.Println("{}")
		return
	}
	if fixture.Clear {
		if err := kernel.Sync(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if fixture.Print {
			fmt.Println("{}")
		}
		return
	}
	if err := kernel.Sync(t.Context(), []fleetaddr.Target{fixture.Target}); err != nil {
		t.Fatal(err)
	}
	st, err := kernel.Status(t.Context(), []fleetaddr.Target{fixture.Target})
	if err != nil || len(st) != 1 || !st[0].Stamped {
		t.Fatalf("the replica did not acquire its fleet address: %+v %v", st, err)
	}
	if fixture.CheckFence {
		if st[0].Fence == "" {
			t.Fatal("the initial live fence was not reported")
		}
		result, err := kernel.Tools.Run(t.Context(), nftables.Tool, time.Second, nil, "delete", "table", "inet", "dockwell_fleet")
		if err != nil || result.Code != 0 {
			t.Fatalf("remove fixture fence: %v %+v", err, result)
		}
		stale, err := kernel.Status(t.Context(), []fleetaddr.Target{fixture.Target})
		if err != nil || len(stale) != 1 || stale[0].Target.Draining || stale[0].Fence != "" {
			t.Fatalf("a removed fence was reported live: %+v %v", stale, err)
		}
		if err := kernel.Sync(t.Context(), []fleetaddr.Target{fixture.Target}); err != nil {
			t.Fatal(err)
		}
		fresh, err := kernel.Status(t.Context(), []fleetaddr.Target{fixture.Target})
		if err != nil || len(fresh) != 1 || fresh[0].Fence == "" || fresh[0].Fence == st[0].Fence {
			t.Fatalf("a restored fence kept the old proof: %+v %v", fresh, err)
		}
	}
	if fixture.Marker != "" {
		if err := os.WriteFile(fixture.Marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if fixture.Print {
		if err := json.NewEncoder(os.Stdout).Encode(st[0]); err != nil {
			t.Fatal(err)
		}
	}
	if fixture.Wait {
		fmt.Println(os.Getpid())
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}

func fleetFixtureAgent(t *testing.T, exe, nodePID string, cfg *fleetKernelCase) int {
	t.Helper()
	cfg.Wait = true
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("nsenter", "-t", nodePID, "-n", "-p", "--", "unshare", "--mount", "--mount-proc",
		exe, "-test.run=^TestFleetKernelNamespaceHelper$")
	cmd.Env = append(os.Environ(), "DOCKWELL_FLEET_KERNEL_FIXTURE="+string(b), "GORACE=atexit_sleep_ms=0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		// nsenter forks into the target PID namespace. Reap the whole fixture
		// group even if its helper is stopped and still holds stdout open.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	line, err := bufio.NewReader(out).ReadString('\n')
	pid, parseErr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || parseErr != nil || pid < 2 {
		rest, _ := io.ReadAll(out)
		t.Fatalf("the fleet fixture agent did not start: %q %q %v %v", line, rest, err, parseErr)
	}
	return pid
}

func fleetAgentDisruptions(t *testing.T, url, notify string, disrupt func()) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	wsCtx, cancelWS := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWS()
	ws, err := websocket.NewConfig("ws://"+strings.TrimPrefix(url, "http://")+"/ws", url)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := ws.DialContext(wsCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	echo := func() {
		t.Helper()
		if err := stream.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := websocket.Message.Send(stream, "echo"); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := websocket.Message.Receive(stream, &got); err != nil || got != "echo" {
			t.Fatalf("the stream lost its echo: %q %v", got, err)
		}
	}
	echo()
	read, write := io.Pipe()
	defer write.Close()
	defer read.Close()
	post := func(path string, body io.Reader) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+path, body)
		if err != nil {
			return err
		}
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || string(b) != "replica-1" {
			return fmt.Errorf("POST got %s, %q", res.Status, b)
		}
		return err
	}
	upload := make(chan error, 1)
	go func() { upload <- post("/slow", read) }()
	for until := time.Now().Add(4 * time.Second); ; {
		if _, err := os.Stat(notify); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("the slow upload did not reach the replica")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var failed atomic.Int64
	var sent atomic.Int64
	load, stop := context.WithCancel(t.Context())
	var work sync.WaitGroup
	for range 6 {
		work.Go(func() {
			for load.Err() == nil {
				if err := post("/", io.NopCloser(strings.NewReader("x"))); err != nil {
					failed.Add(1)
				}
				sent.Add(1)
			}
		})
	}
	defer work.Wait()
	defer stop()
	disrupt()
	echo()
	_, _ = io.WriteString(write, "finished")
	_ = write.Close()
	if err := <-upload; err != nil {
		t.Fatal(err)
	}
	stop()
	work.Wait()
	if failed.Load() != 0 || sent.Load() == 0 {
		t.Fatalf("%d of %d POSTs failed across the agent disruptions", failed.Load(), sent.Load())
	}
	t.Logf("%d POSTs, a slow upload and a WebSocket survived the disruption", sent.Load())
}

type directDrainAgent struct {
	last   *agentv1.PutFleetCall
	sample func(fleetaddr.Target) (fleetaddr.Status, error)
	send   func(*agentv1.PutFleetCall) error
}

func (*directDrainAgent) BalancesFleet() bool { return true }
func (*directDrainAgent) FleetAddress() bool  { return true }

func (a *directDrainAgent) PutFleet(_ context.Context, call *agentv1.PutFleetCall) (uint64, error) {
	if a.send != nil {
		if err := a.send(call); err != nil {
			return 0, err
		}
	}
	a.last = call
	return call.GetGeneration(), nil
}

func (a *directDrainAgent) FleetStatus(context.Context) (*agentv1.FleetStatusResult, error) {
	res := &agentv1.FleetStatusResult{Generation: a.last.GetGeneration()}
	for _, f := range a.last.GetTargets() {
		if a.sample == nil {
			continue
		}
		t := fleetaddr.Target{
			Address: f.GetFleetAddress(), Environment: f.GetEnvironment(), Service: f.GetService(), Ports: f.GetPorts(),
			Draining: f.GetDraining(), DockerAddress: f.GetDockerAddress(), Container: f.GetContainerId(),
		}
		s, err := a.sample(t)
		if err != nil {
			return nil, err
		}
		res.Targets = append(res.Targets, &agentv1.FleetTargetStatus{
			FleetAddress: t.Address, Environment: t.Environment, Service: t.Service,
			Stamped: s.Stamped, Draining: s.Target.Draining, Fence: s.Fence, OpenSockets: uint32(max(0, min(s.Open, math.MaxInt32))), Problem: s.Problem,
			PeerAddresses: s.PeerAddresses,
		})
	}
	return res, nil
}

type dockerDrainAgents struct {
	from, to *directDrainAgent
	offline  bool
}

func (a *dockerDrainAgents) Connected() []string {
	if a.offline {
		return []string{"to"}
	}
	return []string{"from", "to"}
}

func (a *dockerDrainAgents) Balancer(server string) (fleetingress.Balancer, bool) {
	switch server {
	case "from":
		return a.from, !a.offline
	case "to":
		return a.to, true
	}
	return nil, false
}

type dockerDrainMesh struct {
	nodes map[string]fleetingress.Member
}

func (m dockerDrainMesh) Members() map[string]fleetingress.Member      { return m.nodes }
func (dockerDrainMesh) SetIngress(func(string) []*agentv1.MeshIngress) {}
func (dockerDrainMesh) Wake()                                          {}

type dockerDrainHealth map[string]fleetingress.Address

func (h dockerDrainHealth) Addresses(_ resource.Ref, server string) []fleetingress.Address {
	if a, ok := h[server]; ok {
		return []fleetingress.Address{a}
	}
	return nil
}

func (dockerDrainHealth) Replica(resource.Ref, string) dockwellv1.HealthState {
	return dockwellv1.HealthState_HEALTH_STATE_HEALTHY
}

func sampleFleetKernel(t *testing.T, exe, pid string, f fleetKernelCase) (fleetaddr.Status, error) {
	t.Helper()
	f.Print = true
	b, err := json.Marshal(f)
	if err != nil {
		return fleetaddr.Status{}, err
	}
	cmd := exec.CommandContext(t.Context(), "nsenter", "-t", pid, "-n", "-p", "--", "unshare", "--mount", "--mount-proc",
		exe, "-test.run=^TestFleetKernelNamespaceHelper$")
	cmd.Env = append(os.Environ(), "DOCKWELL_FLEET_KERNEL_FIXTURE="+string(b), "GORACE=atexit_sleep_ms=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fleetaddr.Status{}, fmt.Errorf("fleet kernel helper: %w\n%s", err, out)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	var status fleetaddr.Status
	err = json.Unmarshal([]byte(line), &status)
	return status, err
}
