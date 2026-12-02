// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
