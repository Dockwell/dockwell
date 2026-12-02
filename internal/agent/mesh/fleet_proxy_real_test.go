// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/testport"
)

func TestFleetProxyParentOnRealDocker(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("the privileged Docker fixture can recreate the proxy's cgroup")
	}
	ctx := t.Context()
	client := docker.New(docker.DefaultSocket)
	dir := t.TempDir()
	runtime := &caddy.Container{Client: client, Dir: dir}
	if _, err := client.ContainerNamed(ctx, ingress.ContainerName); !docker.IsNotFound(err) {
		t.Fatalf("the fixture needs the managed proxy name to be free: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := errors.Join(runtime.Remove(ctx), caddy.RemoveEmptyParent(ctx, &hosttool.Runner{})); err != nil {
			t.Error(err)
		}
	})
	proxy := &caddy.Caddy{Dir: dir, Runtime: runtime, HTTPPort: testport.Free(t), FleetHealthPort: testport.Free(t)}
	if err := proxy.Start(ctx, nil, true); err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "replica")
	}))
	defer app.Close()
	dial := strings.TrimPrefix(app.URL, "http://")
	r := ingress.Route{
		ID: "dockwell.env_fleet.test", Domain: "fleet.test", Plain: true,
		Balance: &ingress.Balance{}, Upstreams: []string{dial}, FleetCandidates: []string{dial},
	}
	if err := proxy.PutRoutes(ctx, []ingress.Route{r}); err != nil {
		t.Fatal(err)
	}
	if err := proxy.CheckpointFleetConfig(ctx); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", proxy.HTTPPort), http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = r.Domain
		c := &http.Client{Timeout: time.Second}
		defer c.CloseIdleConnections()
		for until := time.Now().Add(5 * time.Second); ; {
			res, err := c.Do(req)
			if err == nil {
				body, readErr := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if res.StatusCode == http.StatusOK && readErr == nil && string(body) == "replica" {
					return
				}
				err = fmt.Errorf("%s, body %q: %w", res.Status, body, readErr)
			}
			if time.Now().After(until) {
				t.Fatalf("proxy did not serve from persisted files: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	check()
	runtime.StableCgroup = true
	if st, err := runtime.Status(ctx); err != nil || !st.CgroupMigration {
		t.Fatalf("the old proxy did not need a parent migration: %+v %v", st, err)
	}
	if err := proxy.Start(ctx, nil, true); err != nil {
		t.Fatal(err)
	}
	check()
	c, err := client.ContainerNamed(ctx, ingress.ContainerName)
	if err != nil {
		t.Fatal(err)
	}
	group, err := runtime.FleetCgroup(ctx)
	if err != nil || (group != "/dockwellproxy.slice" && group != "/dockwellproxy") {
		t.Fatalf("Docker didn't place Caddy under the stable parent: %q %v", group, err)
	}
	parent := filepath.Join(cgroupRoot, group)
	if err := client.StopContainer(ctx, c.ID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(parent); err != nil {
		t.Fatalf("Docker removed the proxy parent with its leaf: %v", err)
	}
	if err := client.StartContainer(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	check()
	if err := client.StopContainer(ctx, c.ID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	// A reboot discards cgroup objects. The Docker create metadata and unit
	// file survive it, and must suffice to start the same container again.
	if group == "/dockwellproxy.slice" {
		if out, err := exec.CommandContext(ctx, "systemctl", "stop", "dockwellproxy.slice").CombinedOutput(); err != nil {
			t.Fatalf("stop empty slice: %v %s", err, out)
		}
	} else if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the test did not clear the old parent: %v", err)
	}
	if err := client.StartContainer(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := runtime.FleetCgroup(ctx); err != nil || got != group {
		t.Fatalf("the proxy restart lost its parent: %q %v", got, err)
	}
	if _, err := os.Stat(parent); err != nil {
		t.Fatalf("Docker did not recreate the parent: %v", err)
	}
	check()
}
