// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/ingress"
)

func TestFleetFilesSurviveCaddyRestartOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	c.FleetHealthPort = freePort(t)
	first := fleetTestApp(t, "first")
	second := fleetTestApp(t, "second")
	r := ingress.Route{
		ID: "dockwell.env_fleet.example", Domain: "fleet.example.com",
		Balance: &ingress.Balance{}, Upstreams: []string{first},
		FleetCandidates: []string{first, second},
	}
	put(t, c, r)
	client := c.client(r.Domain)
	t.Cleanup(client.CloseIdleConnections)
	readFleetApp(t, client, r.Domain, "first")
	before := fleetConfig(t, c)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		for ctx.Err() == nil {
			res, err := client.Post("https://"+r.Domain+"/", "text/plain", io.NopCloser(strings.NewReader("x")))
			if err != nil {
				done <- err
				return
			}
			got, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil {
				done <- err
				return
			}
			if res.StatusCode != http.StatusOK || (string(got) != "first" && string(got) != "second") {
				done <- fmt.Errorf("POST got %s, %q", res.Status, got)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		done <- nil
	}()
	defer stop()
	r.Upstreams = []string{second}
	put(t, c, r)
	readFleetApp(t, client, r.Domain, "second")
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if after := fleetConfig(t, c); after != before {
		t.Fatal("health files replaced the Caddy config")
	}
	c.proc.stop(syscall.SIGKILL)
	client.CloseIdleConnections()
	if err := c.proc.Run(t.Context(), filepath.Join(c.bootDir(), bootstrapName)); err != nil {
		t.Fatal(err)
	}
	readFleetApp(t, client, r.Domain, "second")
}

func TestFleetHealthPortRefusalKeepsTheOldRouteOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	c.FleetHealthPort = freePort(t)
	first := fleetTestApp(t, "first")
	r := ingress.Route{ID: "dockwell.env_fleet.example", Domain: "fleet.example.com", Balance: &ingress.Balance{}, Upstreams: []string{first}}
	put(t, c, r)
	client := c.client(r.Domain)
	t.Cleanup(client.CloseIdleConnections)
	readFleetApp(t, client, r.Domain, "first")
	port, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", c.fleetHealthAddress())
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	before := fleetConfig(t, c)
	r.FleetCandidates = []string{first}
	if err := c.PutRoute(t.Context(), r); err == nil {
		t.Fatal("Caddy accepted a fleet health listener on a busy port")
	}
	readFleetApp(t, client, r.Domain, "first")
	if after := fleetConfig(t, c); after != before {
		t.Fatal("the failed fleet load changed the Caddy config")
	}
}

func TestFleetHealthPortClaimedAfterProbeOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	first := fleetTestApp(t, "first")
	r := ingress.Route{ID: "dockwell.env_fleet.example", Domain: "fleet.example.com", Balance: &ingress.Balance{}, Upstreams: []string{first}}
	put(t, c, r)
	if err := c.chooseFleetPort(); err != nil {
		t.Fatal(err)
	}
	claimed := c.fleetHealthAddress()
	port, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", claimed)
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	r.FleetCandidates = []string{first}
	put(t, c, r)
	if c.fleetHealthAddress() == claimed {
		t.Fatal("the newly installed listener kept the occupied port")
	}
	client := c.client(r.Domain)
	defer client.CloseIdleConnections()
	readFleetApp(t, client, r.Domain, "first")
	routes, err := c.Routes(t.Context())
	if err != nil || len(routes) != 1 || routes[0].Edited || routes[0].Balance.HealthDial != c.fleetHealthAddress() {
		t.Fatalf("active check did not follow the retried listener: %v, %v", routes, err)
	}
	installed, config := c.fleetHealthAddress(), fleetConfig(t, c)
	c.fleetPort.Store(0) // a fresh agent has no process-local port
	put(t, c, r)
	if c.fleetHealthAddress() != installed || fleetConfig(t, c) != config {
		t.Fatal("first operation after agent restart displaced the live listener")
	}
}

func TestFleetLegacyChurnAndRetirementKeepIdleClientsOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	c.FleetHealthPort = freePort(t)
	legacy, direct, replacement := fleetTestApp(t, "old"), fleetTestApp(t, "direct"), fleetTestApp(t, "replacement")
	r := ingress.Route{ID: "dockwell.env_fleet.web", Domain: "fleet.example.com", Balance: &ingress.Balance{}, Remote: []string{legacy}}
	put(t, c, r)
	client := c.client(r.Domain)
	defer client.CloseIdleConnections()
	readFleetApp(t, client, r.Domain, "old")
	var directReady atomic.Bool
	manager := func() *ingress.Manager {
		return &ingress.Manager{
			Dir: c.Dir, Proxy: c.Caddy, PathsReady: func() bool { return true },
			AcceptFleet: func(ap netip.AddrPort) bool { return ap.Addr().IsLoopback() },
			FleetProbe:  func(_ context.Context, dial string) bool { return dial != direct || directReady.Load() },
		}
	}
	m := manager()
	f := ingress.Fleet{Routes: []ingress.FleetRoute{{
		Environment: "env_fleet", Name: "web", Service: "app", Port: 8080, Candidates: []string{direct},
		Upstreams: []ingress.FleetUpstream{{Server: "replica", Address: legacy, FleetAddress: direct}},
	}}}
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	readFleetApp(t, client, r.Domain, "old")
	before := fleetConfig(t, c)
	conn := c.rawConn(t, r.Domain)
	reader := bufio.NewReader(conn)
	request := func() string {
		t.Helper()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", r.Domain); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("idle connection got %s, %q, %v", res.Status, body, err)
		}
		return string(body)
	}
	expect := func(want string) {
		t.Helper()
		if got := request(); got != want {
			t.Fatalf("idle client reached %s, want %s", got, want)
		}
	}
	expect("old")
	// A new manager has no probes yet. Restoring its on-disk policy must
	// leave the old config and serving files live while the mesh is unknown.
	directReady.Store(true)
	m = manager()
	var inspected atomic.Bool
	m.PathsReady, m.PathsInspected = inspected.Load, inspected.Load
	if err := m.PutFleet(t.Context(), f); err == nil {
		t.Fatal("the restarted agent acknowledged an unchecked policy")
	}
	expect("old")
	if fleetConfig(t, c) != before {
		t.Fatal("an unchecked policy reloaded Caddy")
	}
	inspected.Store(true)
	f.Routes[0].Upstreams[0].Address = replacement
	f.Routes[0].Upstreams[0].Container = "new-incarnation"
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	config := fleetConfig(t, c)
	saved, _, err := c.lastConfig()
	if err != nil {
		t.Fatal(err)
	}
	for i, copy := range []string{config, string(saved), string(c.readGood())} {
		if copy == "" || strings.Contains(copy, legacy) || strings.Contains(copy, replacement) {
			t.Fatalf("config copy %d after cutover: empty=%t legacy=%t replacement=%t", i, copy == "", strings.Contains(copy, legacy), strings.Contains(copy, replacement))
		}
	}
	files, err := filepath.Glob(filepath.Join(c.bootDir(), fleetServingDir, "*", legacy))
	if err != nil || len(files) != 0 {
		t.Fatalf("Caddy kept a serving marker for the retired endpoint: %v %v", files, err)
	}
	// Simulate an unrelated reload before the controller records retirement.
	// Both old listeners still answer, so any reintroduced dial can misroute.
	if _, _, err := c.call(t.Context(), http.MethodPost, "/load", saved, http.Header{"Cache-Control": {"must-revalidate"}}); err != nil {
		t.Fatal(err)
	}
	conn = c.rawConn(t, r.Domain)
	reader = bufio.NewReader(conn)
	expect("direct")
	f.Routes[0].AddressOnlyRetired = true
	f.Routes[0].Upstreams[0].Address = ""
	f.Routes[0].Upstreams[0].Container = "next-incarnation"
	if err := m.PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	expect("direct")
	if after := fleetConfig(t, c); after != config {
		t.Fatal("retirement acknowledgement or subsequent replica churn reloaded Caddy")
	}
}

func fleetTestApp(t *testing.T, name string) string {
	t.Helper()
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, name)
	}))
	t.Cleanup(app.Close)
	return strings.TrimPrefix(app.URL, "http://")
}

func fleetConfig(t *testing.T, c *realCaddy) string {
	t.Helper()
	b, _, err := c.call(t.Context(), http.MethodGet, "/config/", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func readFleetApp(t *testing.T, client *http.Client, domain, body string) {
	t.Helper()
	var last string
	for until := time.Now().Add(8 * time.Second); time.Now().Before(until); {
		res, err := client.Get("https://" + domain + "/")
		if err == nil {
			got, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err == nil && res.StatusCode == http.StatusOK && string(got) == body {
				return
			}
			last = fmt.Sprintf("%d %q %v", res.StatusCode, got, err)
		} else {
			last = err.Error()
		}
		time.Sleep(75 * time.Millisecond)
	}
	t.Fatalf("wanted response %q: %s", body, last)
}

func TestForgetFleetKeepsOrdinaryRoutesOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	c.FleetHealthPort = freePort(t)
	app := fleetTestApp(t, "app")
	fleet := ingress.Route{ID: "dockwell.env_fleet.example", Domain: "fleet.example.com", Balance: &ingress.Balance{}, Upstreams: []string{app}, FleetCandidates: []string{app}}
	ordinary := ingress.Route{ID: "dockwell.env_local.example", Domain: "ordinary.example.com", Upstreams: []string{app}}
	put(t, c, fleet)
	put(t, c, ordinary)
	m := &ingress.Manager{Dir: c.Dir, Proxy: c.Caddy}
	if err := m.ForgetFleet(t.Context()); err != nil {
		t.Fatal(err)
	}
	client := c.client(ordinary.Domain)
	defer client.CloseIdleConnections()
	readFleetApp(t, client, ordinary.Domain, "app")
	routes, err := c.Routes(t.Context())
	if err != nil || len(routes) != 1 || routes[0].ID != ordinary.ID {
		t.Fatalf("removing the fleet left the wrong routes: %v %v", routes, err)
	}
	for _, file := range []string{"fleet.json", "boot/serving"} {
		if _, err := os.Stat(filepath.Join(c.Dir, file)); !os.IsNotExist(err) {
			t.Fatalf("removing the fleet left %s: %v", file, err)
		}
	}
}

func TestFleetCutoverBatchesStaggeredChecksOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	c.FleetHealthPort = freePort(t)
	var f ingress.Fleet
	var direct []string
	for _, name := range []string{"first", "second"} {
		old, next := fleetTestApp(t, name+" old"), fleetTestApp(t, name+" direct")
		direct = append(direct, next)
		fr := ingress.FleetRoute{
			Environment: "env_fleet", Name: name, Service: name, Port: 8080,
			Candidates: []string{next}, Upstreams: []ingress.FleetUpstream{{Server: name, Address: old, FleetAddress: next}},
		}
		f.Routes = append(f.Routes, fr)
		put(t, c, ingress.Route{ID: fr.ID(), Domain: name + ".example.com", Balance: &ingress.Balance{}, Remote: []string{old}})
	}
	var first, second atomic.Bool
	readiness := map[string]*atomic.Bool{direct[0]: &first, direct[1]: &second}
	manager := func() *ingress.Manager {
		return &ingress.Manager{
			Dir: c.Dir, Proxy: c.Caddy, PathsReady: func() bool { return true },
			AcceptFleet: func(ap netip.AddrPort) bool { return ap.Addr().IsLoopback() },
			FleetProbe: func(_ context.Context, a string) bool {
				ready := readiness[a]
				return ready == nil || ready.Load()
			},
		}
	}
	original := fleetConfig(t, c)
	first.Store(true)
	if err := manager().PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if got := fleetConfig(t, c); got != original {
		t.Fatal("the first ready pair reloaded the old ingress before the common cutover")
	}
	second.Store(true)
	if err := manager().PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	installed := fleetConfig(t, c)
	for _, r := range f.Routes {
		if strings.Contains(installed, r.Upstreams[0].Address) || !strings.Contains(installed, r.Upstreams[0].FleetAddress) {
			t.Fatalf("cutover did not remove %s's legacy candidate", r.Name)
		}
	}
	if err := manager().PutFleet(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if got := fleetConfig(t, c); got != installed {
		t.Fatal("an already retired pair reloaded Caddy")
	}
}
