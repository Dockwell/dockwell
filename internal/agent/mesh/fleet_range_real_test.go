// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// realSocket is the real engine's socket, as dockertest.Real finds it.
func realSocket() string {
	if v := os.Getenv(dockertest.EnvReal); v != "" && v != "1" {
		return v
	}
	return docker.DefaultSocket
}

// failingProxy is the real engine behind a socket of its own, which fails the
// n-th request whose method and path match, as the engine would refuse it.
func failingProxy(t *testing.T, method, path string, n int32) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "proxy.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	target := realSocket()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.Out.URL.Scheme, r.Out.URL.Host = "http", "docker" },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", target)
		}},
	}
	var seen atomic.Int32
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == method && strings.Contains(r.URL.Path, path) && seen.Add(1) == n {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, `{"message":"refused by the test"}`, http.StatusInternalServerError)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return socket
}

// A bridge the private network leased in the fleet range moves out on a real
// engine with everything on it as it was: each container keeps its ID, name,
// restart policy and state, answers to its alias on the moved bridge, where the
// others find it, and one that was stopped starts there. A restarting one refuses
// the move by name, and a step Docker refuses puts everything back (#1060's
// review, M1 and M4).
func TestABridgeMovesOutOfTheFleetRangeOnRealDocker(t *testing.T) {
	d := dockertest.Real(t)
	ctx := t.Context()
	const image = "busybox:1.37"
	if err := d.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	// A server slot no other test's block uses.
	_, block := fleet.Server(netip.MustParsePrefix(fleet.DefaultOverlay), netip.MustParsePrefix(fleet.DefaultPool), 239)
	held := fleet.FleetRange(block)
	project := strings.ToLower(dockertest.Scope(t))
	name := fleet.DefaultBridgePrefix + project
	stand := func(t *testing.T, socket string) *Manager {
		client := docker.New(socket)
		t.Cleanup(client.Close)
		return &Manager{
			Dir: t.TempDir(), Docker: client, running: true,
			desired:        &agentv1.MeshDesired{ContainerBlock: block.String()},
			bridgesChanged: func(context.Context, *docker.NetworkCreate) error { return nil },
		}
	}
	m := stand(t, realSocket())
	// The bridge as an older lease made it, in the range.
	req := &docker.NetworkCreate{Name: name, Driver: "bridge", Labels: map[string]string{docker.LabelProject: project}}
	m.leaseRequest(req, project, held)
	netID, err := d.CreateNetwork(ctx, req)
	if err != nil {
		if strings.Contains(err.Error(), "option") {
			t.Skipf("skipped: this Docker refuses the private network's bridge options: %v", err)
		}
		t.Fatal(err)
	}
	if err := m.setLease(name, held.String()); err != nil {
		t.Fatal(err)
	}
	var made []string
	t.Cleanup(func() {
		done, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, id := range made {
			_ = d.RemoveContainer(done, id, true)
		}
		_ = d.RemoveNetwork(done, name)
	})
	run := func(suffix string, cmd []string, restart string, aliases ...string) string {
		t.Helper()
		id, err := d.CreateContainer(ctx, project+"-"+suffix, &docker.CreateRequest{
			Config: docker.Config{Image: image, Cmd: cmd, Labels: map[string]string{docker.LabelProject: project}},
			HostConfig: docker.HostConfig{
				NetworkMode: name, RestartPolicy: docker.RestartPolicy{Name: restart},
			},
			NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{name: {Aliases: aliases}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, id)
		return id
	}
	serve := []string{"sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"}
	web := run("web", serve, "unless-stopped", "web")
	api := run("api", serve, "", "api")
	exited := run("jobs", []string{"true"}, "", "jobs")
	created := run("later", serve, "", "later")
	paused := run("held", serve, "", "held")
	for _, id := range []string{web, api, exited, paused} {
		if err := d.StartContainer(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.PauseContainer(ctx, paused); err != nil {
		t.Fatal(err)
	}
	waitState(t, d, exited, func(c *docker.Container) bool { return !c.State.Running && c.State.Status == "exited" })
	all := map[string]string{web: "web", api: "api", exited: "jobs", created: "later", paused: "held"}
	move := func() *dockwellv1.DockerNetworkMove {
		out := &dockwellv1.DockerNetworkMove{EngineId: netID, Name: name, Subnet: held.String()}
		for _, id := range slices.Sorted(maps.Keys(all)) {
			c := mustInspect(t, d, id)
			out.Containers = append(out.Containers, &dockwellv1.DockerNetworkMoveContainer{
				ContainerId: id, Name: project + "-" + all[id], Restarts: c.State.Running && !c.State.Paused,
			})
		}
		return out
	}
	before := map[string]*docker.Container{}
	for id := range all {
		c, err := d.InspectContainer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		before[id] = c
	}
	// Each ends as it was, on network network, answering to its alias there.
	same := func(t *testing.T, network string) {
		t.Helper()
		for ctr, alias := range all {
			c, err := d.InspectContainer(ctx, ctr)
			if err != nil {
				t.Fatal(err)
			}
			was := before[ctr]
			ep := c.NetworkSettings.Networks[name]
			if c.Name != was.Name || c.HostConfig.RestartPolicy != was.HostConfig.RestartPolicy ||
				c.State.Running != was.State.Running || c.State.Paused != was.State.Paused || c.State.Status != was.State.Status {
				t.Errorf("%s came back as %s %+v %+v, was %s %+v %+v", alias, c.Name, c.HostConfig.RestartPolicy, c.State, was.Name, was.HostConfig.RestartPolicy, was.State)
			}
			if ep == nil || ep.NetworkID != "" && ep.NetworkID != network || !slices.Contains(ep.Aliases, alias) {
				t.Errorf("%s is on %+v, want %s answering to %s", alias, ep, network, alias)
			}
		}
	}

	t.Run("a restarting container refuses it", func(t *testing.T) {
		loop := run("loop", []string{"sh", "-c", "exit 1"}, "always", "loop")
		if err := d.StartContainer(ctx, loop); err != nil {
			t.Fatal(err)
		}
		all[loop] = "loop"
		// Docker counts it as restarting between its tries, so the check is retried
		// until it lands in one (#1060's re-check, N13).
		var err error
		for range 100 {
			waitState(t, d, loop, func(c *docker.Container) bool { return c.State.Restarting })
			if err = m.CheckFleetRangeMove(ctx, move()); err != nil && strings.Contains(err.Error(), "keeps restarting") {
				break
			}
		}
		delete(all, loop)
		if err == nil || !strings.Contains(err.Error(), "keeps restarting") {
			t.Fatalf("a crash-looping container on the bridge said %v", err)
		}
		if err := d.RemoveContainer(ctx, loop, true); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a refused step puts everything back", func(t *testing.T) {
		failing := stand(t, failingProxy(t, http.MethodPost, "/disconnect", 3))
		failing.Dir = m.Dir
		if next, err := failing.MoveOutOfFleetRange(ctx, move()); err == nil || next.IsValid() {
			t.Fatalf("a move Docker refused gave %v, %v", next, err)
		}
		same(t, netID)
		if _, err := os.Stat(failing.file(moveJournalFile)); !os.IsNotExist(err) {
			t.Errorf("the rolled-back move left its journal: %v", err)
		}
		if leases, err := failing.allocations(); err != nil || leases[name] != held.String() {
			t.Errorf("the rolled-back move left the lease at %v, %v, want %s", leases, err, held)
		}
	})

	t.Run("it moves", func(t *testing.T) {
		next, err := m.MoveOutOfFleetRange(ctx, move())
		if err != nil {
			t.Fatal(err)
		}
		if next.Overlaps(held) || !block.Contains(next.Addr()) {
			t.Fatalf("it moved to %v", next)
		}
		moved, err := d.NetworkNamed(ctx, name)
		if err != nil || moved.ID == netID || moved.IPAM.Config[0].Subnet != next.String() {
			t.Fatalf("the bridge is %+v, %v", moved, err)
		}
		same(t, moved.ID)
		// With its dot, BusyBox asks for the name as it is, not with the runner's
		// search domains (#1060's re-check, N6).
		var out strings.Builder
		if code, err := d.Exec(ctx, api, []string{"nslookup", "web."}, docker.Streams{Stdout: &out, Stderr: &out}); err != nil || code != 0 {
			t.Errorf("api didn't find web on the moved bridge: %d, %v\n%s", code, err, out.String())
		}
		if err := d.StartContainer(ctx, exited); err != nil {
			t.Fatalf("the stopped container didn't start on the moved bridge: %v", err)
		}
		if c := mustInspect(t, d, exited); c.NetworkSettings.Networks[name] == nil || c.NetworkSettings.Networks[name].NetworkID != moved.ID {
			t.Errorf("the stopped container started on %+v", c.NetworkSettings.Networks)
		}
	})
}

func mustInspect(t *testing.T, d *docker.Client, id string) *docker.Container {
	t.Helper()
	c, err := d.InspectContainer(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func waitState(t *testing.T, d *docker.Client, id string, done func(*docker.Container) bool) {
	t.Helper()
	for range 200 {
		if done(mustInspect(t, d, id)) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("container %s never reached the state the test waits for: %+v", id, mustInspect(t, d, id).State)
}
