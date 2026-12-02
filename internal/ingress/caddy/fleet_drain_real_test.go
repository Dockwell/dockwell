// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
)

// The whole drain on real Caddy (ADR 0120, the review's H1): the control plane's
// keeper takes a replica out of an ingress's list through its agent's manager, and
// waits on what that agent reads of Caddy's connections to it. Five slow requests,
// a WebSocket and a slow upload are on their way to the replica as the drain
// starts: the drain returns only once they've ended, and none fails.

// agentOf is an ingress server's agent, as the keeper reaches it: its manager.
type agentOf struct{ m *ingress.Manager }

func (agentOf) BalancesFleet() bool { return true }

func (a agentOf) PutFleet(ctx context.Context, call *agentv1.PutFleetCall) (uint64, error) {
	f := ingress.Fleet{Generation: call.GetGeneration(), Region: call.GetRegion()}
	for _, r := range call.GetRoutes() {
		fr := ingress.FleetRoute{Environment: r.GetEnvironment(), Name: r.GetName(), Service: r.GetService(), Port: r.GetPort(), Sticky: r.GetSticky(), LocalDraining: r.GetLocalDraining()}
		for _, u := range r.GetUpstreams() {
			fr.Upstreams = append(fr.Upstreams, ingress.FleetUpstream{Server: u.GetServerId(), Address: u.GetAddress(), Region: u.GetRegion(), Draining: u.GetDraining()})
		}
		f.Routes = append(f.Routes, fr)
	}
	return f.Generation, a.m.PutFleet(ctx, f)
}

func (a agentOf) FleetStatus(ctx context.Context) (*agentv1.FleetStatusResult, error) {
	gen, list, err := a.m.FleetStatus(ctx)
	if err != nil {
		return nil, err
	}
	out := &agentv1.FleetStatusResult{Generation: gen}
	for _, s := range list {
		out.Upstreams = append(out.Upstreams, &agentv1.FleetUpstreamStatus{
			Environment: s.Environment, Name: s.Name, Address: s.Address, ServerId: s.Server,
			Healthy: s.Healthy, InFlight: uint32(max(s.InFlight, 0)), Draining: s.Draining,
		})
	}
	return out, nil
}

type oneIngress struct{ a agentOf }

func (oneIngress) Connected() []string { return []string{"srv_a"} }
func (o oneIngress) Balancer(server string) (fleetingress.Balancer, bool) {
	return o.a, server == "srv_a"
}

// replicasAt says each replica's address on the private network, as its agent's
// health report does, which the test changes.
type replicasAt struct {
	mu sync.Mutex
	at map[string]string
}

func (r *replicasAt) Addresses(_ resource.Ref, server string) []fleetingress.Address {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.at[server]; ok {
		return []fleetingress.Address{{Address: a, Container: "ctr_" + server}}
	}
	return nil
}

func (*replicasAt) Replica(resource.Ref, string) dockwellv1.HealthState {
	return dockwellv1.HealthState_HEALTH_STATE_HEALTHY
}

type meshUp struct{}

func (meshUp) Members() map[string]fleetingress.Member {
	return map[string]fleetingress.Member{
		"srv_a": {Address: netip.MustParseAddr("10.111.255.1"), Running: true},
		"srv_b": {Address: netip.MustParseAddr("10.111.255.2"), Running: true},
		"srv_c": {Address: netip.MustParseAddr("10.111.255.3"), Running: true},
	}
}
func (meshUp) SetIngress(func(string) []*agentv1.MeshIngress) {}
func (meshUp) Wake()                                          {}

func TestControlFirstUpgradeDuringTrafficOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	remote, local := replica(t, "remote"), replica(t, "local")
	host, portText, err := net.SplitHostPort(remote.dial)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	ref := resource.Ref{Kind: "route", Scope: "env_a", Name: "www"}
	put(t, c, ingress.Route{ID: ingress.RouteID(ref), Domain: "fleet.example.net", Balance: &ingress.Balance{}, Remote: []string{remote.dial}})
	put(t, c, ingress.Route{ID: "dockwell.env_a.local", Domain: "local.example.net", Upstreams: []string{local.dial}})
	m := &ingress.Manager{
		Dir: shortDir(t), Proxy: c.Caddy, PathsReady: func() bool { return true },
		AcceptFleet: func(ap netip.AddrPort) bool { return ap.Addr().IsLoopback() },
	}
	keeper := &fleetingress.Keeper{
		Agents: oneIngress{agentOf{m}}, Mesh: meshUp{}, Health: &replicasAt{at: map[string]string{"srv_b": host}},
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{
				Environment: "env_a", Name: "www", Service: "web", Port: uint32(port), Slot: 1,
				Ingress: []string{"srv_a"}, Replicas: []string{"srv_b"},
			}}, nil
		},
	}
	domains := []struct{ name, backend string }{{"fleet.example.net", "remote"}, {"local.example.net", "local"}}
	for _, domain := range domains {
		res := c.waitServing(t, domain.name, "/")
		_ = res.Body.Close()
	}
	before := fleetConfig(t, c)
	started, finished := make(chan error, len(domains)), make(chan error, len(domains))
	traffic, stop := context.WithCancel(t.Context())
	defer stop()
	for _, domain := range domains {
		go func() {
			client := c.client(domain.name)
			defer client.CloseIdleConnections()
			for i := 0; i < 250 || traffic.Err() == nil; i++ {
				res, err := client.Post("https://"+domain.name+"/", "text/plain", io.NopCloser(strings.NewReader("x")))
				if err == nil {
					body, readErr := io.ReadAll(res.Body)
					_ = res.Body.Close()
					err = readErr
					if res.StatusCode != http.StatusOK || string(body) != domain.backend {
						err = fmt.Errorf("%s got %s and body %q", domain.name, res.Status, body)
					}
				}
				if i == 0 {
					started <- err
				}
				if err != nil {
					finished <- err
					return
				}
			}
			finished <- nil
		}()
	}
	for range domains {
		if err := <-started; err != nil {
			t.Fatal(err)
		}
	}
	keeper.Init()
	if err := keeper.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	stop()
	for range domains {
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}
	if after := fleetConfig(t, c); after != before {
		t.Fatal("the control-first upgrade reloaded Caddy")
	}
}

// slowReplica is a replica on one address that counts what's open on it.
type slowReplica struct {
	open, served atomic.Int64
	srv          *http.Server
}

func slowReplicaAt(t *testing.T, address string) *slowReplica {
	t.Helper()
	r := &slowReplica{}
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		r.open.Add(1)
		defer r.open.Add(-1)
		time.Sleep(3 * time.Second)
		r.served.Add(1)
		_, _ = io.WriteString(w, "slow done")
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, req *http.Request) {
		r.open.Add(1)
		defer r.open.Add(-1)
		n, err := io.Copy(io.Discard, req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.served.Add(1)
		_, _ = fmt.Fprintf(w, "%d", n)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, _ *http.Request) {
		r.open.Add(1)
		defer r.open.Add(-1)
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
		r.served.Add(1)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		r.served.Add(1)
		_, _ = io.WriteString(w, "ok")
	})
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Skipf("can't listen on %s: %v", address, err)
	}
	r.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = r.srv.Serve(l) }()
	t.Cleanup(func() { _ = r.srv.Close() })
	return r
}

func TestADrainWaitsForWhatsOnItsWayOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	port := freePort(t)
	b := slowReplicaAt(t, "127.0.0.2:"+strconv.Itoa(port))
	cc := slowReplicaAt(t, "127.0.0.3:"+strconv.Itoa(port))
	ref := resource.Ref{Kind: "route", Scope: "env_a", Name: "www"}
	m := &ingress.Manager{Dir: shortDir(t), Proxy: c.Caddy, AcceptFleet: func(ap netip.AddrPort) bool { return ap.Addr().IsLoopback() }, PathsReady: func() bool { return true }}
	// The route as its step put it: balanced, with the one replica it had then.
	put(t, c, ingress.Route{ID: ingress.RouteID(ref), Domain: "app.example.net", Balance: &ingress.Balance{}, Remote: []string{"127.0.0.2:" + strconv.Itoa(port)}})
	at := &replicasAt{at: map[string]string{"srv_b": "127.0.0.2"}}
	keeper := &fleetingress.Keeper{
		Agents: oneIngress{agentOf{m}}, Health: at, Mesh: meshUp{},
		Servers: func() []*dockwellv1.Server {
			return []*dockwellv1.Server{{Id: "srv_a", Name: "web-a"}, {Id: "srv_b", Name: "web-b"}, {Id: "srv_c", Name: "web-c"}}
		},
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{ID: "rte_1", Environment: "env_a", Name: "www", Domain: "app.example.net", Service: "web", Port: uint32(port), Ingress: []string{"srv_a"}}}, nil
		},
	}
	if err := keeper.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	res := c.waitServing(t, "app.example.net", "/")
	_ = res.Body.Close()

	client := c.client("app.example.net")
	var failed atomic.Int64
	var failures sync.Map
	var work sync.WaitGroup
	var lastEnd atomic.Int64
	ended := func() { lastEnd.Store(time.Now().UnixNano()) }
	for range 5 {
		work.Go(func() {
			defer ended()
			res, err := client.Get("https://app.example.net/slow")
			if err != nil || res.StatusCode != http.StatusOK {
				failed.Add(1)
				failures.Store(fmt.Sprintf("slow: %v %v", err, res), true)
				return
			}
			body, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if string(body) != "slow done" {
				failed.Add(1)
			}
		})
	}
	// An upload that takes 3 s to send.
	work.Go(func() {
		defer ended()
		read, write := io.Pipe()
		go func() {
			for range 15 {
				_, _ = write.Write([]byte(strings.Repeat("x", 4096)))
				time.Sleep(200 * time.Millisecond)
			}
			_ = write.Close()
		}()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://app.example.net/upload", read)
		res, err := client.Do(req)
		if err != nil || res.StatusCode != http.StatusOK {
			failed.Add(1)
			failures.Store(fmt.Sprintf("upload: %v %v", err, res), true)
			return
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if string(body) != strconv.Itoa(15*4096) {
			failed.Add(1)
			failures.Store("upload came short: "+string(body), true)
		}
	})
	// A WebSocket that echoes for 3 s, then closes.
	work.Go(func() {
		defer ended()
		ws := c.rawConn(t, "app.example.net")
		_, _ = fmt.Fprint(ws, "GET /ws HTTP/1.1\r\nHost: app.example.net\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: x\r\nSec-WebSocket-Version: 13\r\n\r\n")
		br := bufio.NewReader(ws)
		if status, err := br.ReadString('\n'); err != nil || !strings.Contains(status, "101") {
			failed.Add(1)
			failures.Store(fmt.Sprintf("ws upgrade: %q %v", status, err), true)
			return
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		for i := range 15 {
			msg := fmt.Sprintf("m%d\n", i)
			_ = ws.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(ws, msg); err != nil {
				failed.Add(1)
				failures.Store("ws write: "+err.Error(), true)
				return
			}
			if got, err := br.ReadString('\n'); err != nil || got != msg {
				failed.Add(1)
				failures.Store(fmt.Sprintf("ws echo: %q %v", got, err), true)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		_ = ws.Close()
	})
	for until := time.Now().Add(5 * time.Second); b.open.Load() < 7; {
		if time.Now().After(until) {
			t.Fatalf("only %d of the 7 were open on the replica to drain", b.open.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The replica on web-c comes up, then web-b's is drained.
	at.mu.Lock()
	at.at["srv_c"] = "127.0.0.3"
	at.mu.Unlock()
	started := time.Now()
	release := keeper.Drain(t.Context(), resource.Ref{Kind: "service", Scope: "env_a", Name: "web"}, "srv_b", false)
	drainedAt := time.Now()
	work.Wait()
	if n := failed.Load(); n != 0 {
		var why []string
		failures.Range(func(k, _ any) bool { why = append(why, k.(string)); return true })
		t.Fatalf("%d of the 7 on their way failed across the drain: %s", n, strings.Join(why, "; "))
	}
	if end := time.Unix(0, lastEnd.Load()); drainedAt.Before(end) {
		t.Fatalf("the drain returned %s before the last request on its way ended (it took %s)", end.Sub(drainedAt), drainedAt.Sub(started))
	}
	if b.open.Load() != 0 {
		t.Fatalf("the drain returned with %d still open on the replica", b.open.Load())
	}
	t.Logf("the drain waited %s for the 7 on their way", drainedAt.Sub(started))

	// The replica stops, as its step goes on; what comes next goes to web-c.
	_ = b.srv.Close()
	release()
	before := cc.served.Load()
	for range 20 {
		res, err := client.Get("https://app.example.net/")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("after the drain a request failed: %v %v", err, res)
		}
		_ = res.Body.Close()
	}
	if cc.served.Load()-before != 20 {
		t.Errorf("after the drain web-c served %d of 20", cc.served.Load()-before)
	}
}
