// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// #1246: even the inventory before the first log read needs a reservation.
func TestDrainContainerListNeedsRoom(t *testing.T) {
	d, engine, g := exportFixture(t)
	for i := range 256 {
		engine.AddContainer(docker.Container{Name: fmt.Sprintf("/wide-%03d", i), Config: docker.Config{Labels: map[string]string{"wide": strings.Repeat("x", 17000)}}})
	}
	if !d.memory.Take(drain.Budget) {
		t.Fatal("reserve budget")
	}
	var listed atomic.Int32
	engine.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			listed.Add(1)
			if d.memory.Used() != drain.Budget {
				t.Error("Docker list was opened without its charge")
			}
		}
		return nil
	})
	var seen drainInventory
	if _, code, err := d.sources(t.Context(), g.Spec, &seen); err == nil || code != "limit" || seen.live != nil || listed.Load() != 0 {
		t.Fatalf("listed Docker containers with no room left: %d live, %q, %v", len(seen.live), code, err)
	}
	d.memory.Give(drain.ListBytes)
	defer d.memory.Give(drain.Budget - drain.ListBytes)
	if out, code, err := d.sources(t.Context(), g.Spec, &seen); err != nil || code != "" || len(out) != 0 || len(seen.live) != 0 || listed.Load() != 1 {
		t.Fatal(len(out), code, err, len(seen.live))
	}
	engine.AddContainer(docker.Container{Name: "/too-large", Config: docker.Config{Labels: map[string]string{"wide": strings.Repeat("x", drain.ListObjectBytes)}}})
	if out, code, err := d.sources(t.Context(), g.Spec, &seen); err != nil || code != "limit" || len(out) != 0 || !seen.incomplete || seen.skipped != 1 {
		t.Fatal(code, err)
	}
}

func unmanagedFixture(t *testing.T) (*drainManager, *dockertest.Engine, drain.Grant, *lokiSink) {
	t.Helper()
	d, e, g := exportFixture(t)
	d.docker.Adopted = &docker.Adopted{Path: filepath.Join(d.dir, "adopted.json")}
	d.boot(false)
	g.Spec.Allow = nil
	g.Spec.Sources = []string{drain.SourceUnmanagedLogs}
	g.Spec.Install = true
	g.Spec.Servers = []*r.DrainServer{{Server: d.server, SourceApprovals: approvals(g.Spec.Sources)}}
	sink := newLokiSink(t)
	g.Connection.Loki.Url = sink.srv.URL
	return d, e, g, sink
}

func awaitDrainCode(t *testing.T, d *drainManager, g drain.Grant, code string) {
	t.Helper()
	until(t, code, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.statuses[g.ID].GetCode() == code
	})
}

func TestDrainWorkerUnmanagedAdoptDuringRetry(t *testing.T) {
	d, e, g, sink := unmanagedFixture(t)
	id := e.AddContainer(docker.Container{Name: "/first"}).ID
	e.AddContainer(docker.Container{Name: "/second"})
	var reads atomic.Int32
	e.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, id+"/logs") {
			reads.Add(1)
		}
		return nil
	})
	writeGrantAlone(t, d, g)
	e.Print("first", docker.Stdout, "waiting for retry")
	sink.status = 260 // Loki blocks ingestion.
	startWorkers(t, d, g, sink)
	awaitDrainCode(t, d, g, "loki_blocked")
	if err := d.docker.Adopted.Take(id, docker.Taken{Service: "api", Project: "env_shop"}); err != nil {
		t.Fatal(err)
	}
	if err := d.docker.Adopted.Forget(id); err != nil {
		t.Fatal(err)
	}
	before := reads.Load()
	sink.mu.Lock()
	sink.status = http.StatusNoContent
	sink.mu.Unlock()
	e.Print("first", docker.Stdout, "never send")
	e.Print("second", docker.Stdout, "after adoption")
	until(t, "another container after adoption", func() bool { return got(sink, "after adoption") })
	restartAgent(t, d)
	e.Print("second", docker.Stdout, "after restart")
	until(t, "another container after restart", func() bool { return got(sink, "after restart") })
	if before == 0 || reads.Load() != before || got(sink, "waiting for retry") || got(sink, "never send") {
		t.Fatal(before, reads.Load(), sink.seen())
	}
}

func TestDrainWorkerUnmanagedHoldSurvivesRestart(t *testing.T) {
	for _, code := range []string{"managed_full", "managed_read"} {
		t.Run(code, func(t *testing.T) {
			d, e, g, sink := unmanagedFixture(t)
			present := e.AddContainer(docker.Container{Name: "/stopped", State: docker.State{Status: "exited"}}).ID
			e.AddContainer(docker.Container{Name: "/other"})
			ids := []string{present}
			for i := 1; code == "managed_full" && i < maxManaged; i++ {
				ids = append(ids, e.AddContainer(docker.Container{Name: fmt.Sprintf("/taken-%d", i)}).ID)
			}
			var wide string
			if code == "managed_read" {
				wide = e.AddContainer(docker.Container{Name: "/wide", Config: docker.Config{Labels: map[string]string{"wide": strings.Repeat("x", drain.ListObjectBytes)}}}).ID
				if err := os.WriteFile(d.managedPath(), []byte("broken"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				d.managed.IDs = ids
				if !d.saveManaged() {
					t.Fatal("seed")
				}
			}
			d = restartAgent(t, d)
			var reads atomic.Int32
			e.Intercept(func(r *http.Request) error {
				if strings.HasSuffix(r.URL.Path, "/logs") {
					reads.Add(1)
				}
				return nil
			})
			writeGrantAlone(t, d, g)
			e.Print("other", docker.Stdout, "held")
			startWorkers(t, d, g, sink)
			awaitDrainCode(t, d, g, code)
			n := restartAgent(t, d)
			awaitDrainCode(t, n, g, code)
			extra := e.AddContainer(docker.Container{Name: "/extra"}).ID
			if err := n.docker.Adopted.Take(extra, docker.Taken{}); err != nil {
				t.Fatal(err)
			}
			if err := n.docker.Adopted.Forget(extra); err != nil {
				t.Fatal(err)
			}
			e.Print("extra", docker.Stdout, "released")
			if reads.Load() != 0 || len(sink.seen()) != 0 {
				t.Fatal(reads.Load(), sink.seen())
			}
			if code == "managed_read" {
				if err := n.docker.RemoveContainer(t.Context(), wide, true); err != nil {
					t.Fatal(err)
				}
				awaitDrainCode(t, n, g, "managed_rebuilt")
				e.AddContainer(docker.Container{Name: "/new"})
				e.Print("new", docker.Stdout, "created after rebuild")
				until(t, "new container after rebuild", func() bool { return got(sink, "created after rebuild") })
				if got(sink, "held") || got(sink, "released") {
					t.Fatal(sink.seen())
				}
			} else {
				for _, id := range ids[1:3] {
					if err := n.docker.RemoveContainer(t.Context(), id, true); err != nil {
						t.Fatal(err)
					}
				}
				until(t, "automatic resumption", func() bool { return got(sink, "held") })
				n.managedMu.Lock()
				defer n.managedMu.Unlock()
				if n.managedHold() != "" || !slices.Contains(n.managed.IDs, present) || !slices.Contains(n.managed.IDs, extra) || got(sink, "released") {
					t.Fatal(n.managedHold(), sink.seen())
				}
			}
		})
	}
}

func TestDrainWorkerUnmanagedBoundAndOutOfOrder(t *testing.T) {
	d, e, g, sink := unmanagedFixture(t)
	e.DockerRoot = d.dir
	file := func(name string) (string, string) {
		id := e.AddContainer(docker.Container{Name: "/" + name}).ID
		dir := filepath.Join(d.dir, "containers", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return id, filepath.Join(dir, id+"-json.log")
	}
	id, excluded := file("bound")
	_, path := file("free")
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.docker.Adopted.Take(id, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if err := d.bind(ctx, container.Target{Service: "api"}, id, "image", nil); err != nil {
		t.Fatal(err)
	}
	d.unbind(id)
	if err := d.docker.Adopted.Forget(id); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	writeGrantAlone(t, d, g)
	line := func(path, text string, at time.Time) {
		appendFile(t, path, fmt.Sprintf("{\"log\":%q,\"stream\":\"stdout\",\"time\":%q}\n", text+"\n", at.UTC().Format(time.RFC3339Nano)))
	}
	line(excluded, "managed", time.Now())
	line(path, "first", time.Now())
	startWorkers(t, d, g, sink)
	until(t, "first record", func() bool { return got(sink, "first") })
	restartAgent(t, d)
	line(path, "before grant", old)
	line(path, "last unmasked", time.Now())
	until(t, "last record", func() bool { return got(sink, "last unmasked") })
	if got(sink, "managed") || got(sink, "before grant") {
		t.Fatal(sink.seen())
	}
}

func TestDrainUnmanagedFirstByNameAndFreshApproval(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	for i := range 40 {
		e.AddContainer(docker.Container{Name: fmt.Sprintf("/c-%02d", i)})
	}
	for i, label := range []map[string]string{{docker.OwnPrefix + "key": "value"}, {docker.LabelProject: "env_other"}, {docker.LabelProject: "srv_other"}} {
		e.AddContainer(docker.Container{Name: fmt.Sprintf("/a-%d", i), Config: docker.Config{Labels: label}})
	}
	list, why, err := d.sources(t.Context(), g.Spec, &drainInventory{})
	if err != nil || why != "unmanaged_limit" || len(list) != 32 {
		t.Fatal(len(list), why, err)
	}
	for i, src := range list {
		if src.Name != fmt.Sprintf("c-%02d", i) {
			t.Fatal(i, src.Name)
		}
	}
	g.Spec.Servers[0].SourceApprovals = map[string]int64{drain.SourceUnmanagedLogs: 1}
	if list, _, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(list) != 0 {
		t.Fatal("old approval read containers", len(list), err)
	}
}

func TestDrainWorkerUnmanagedSaveFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	d, e, g, sink := unmanagedFixture(t)
	id := e.AddContainer(docker.Container{Name: "/external"}).ID
	dir := filepath.Dir(d.managedPath())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	e.AddContainer(docker.Container{Name: "/other"})
	if err := d.docker.Adopted.Take(id, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if err := d.docker.Adopted.Forget(id); err != nil {
		t.Fatal(err)
	}
	writeGrantAlone(t, d, g)
	e.Print("other", docker.Stdout, "only after repair")
	e.Print("external", docker.Stdout, "released")
	startWorkers(t, d, g, sink)
	awaitDrainCode(t, d, g, "managed_save")
	n := restartAgent(t, d)
	awaitDrainCode(t, n, g, "managed_save")
	if len(sink.seen()) != 0 {
		t.Fatal(sink.seen())
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	until(t, "resumption after repair", func() bool { return got(sink, "only after repair") })
	if got(sink, "released") {
		t.Fatal(sink.seen())
	}
}

func TestDrainUnmanagedPruneRequiresCompleteList(t *testing.T) {
	d, e, _, _ := unmanagedFixture(t)
	id := e.AddContainer(docker.Container{Name: "/external"}).ID
	if err := d.docker.Adopted.Take(id, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if err := d.docker.RemoveContainer(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	e.AddContainer(docker.Container{Name: "/wide", Config: docker.Config{Labels: map[string]string{"large": strings.Repeat("x", drain.ListObjectBytes)}}})
	d.managed.Overflow = true
	d.pruneManaged()
	ids, code := d.managed.IDs, d.managedHold()
	if code != "managed_full" || !slices.Equal(ids, []string{id}) {
		t.Fatal(ids, code)
	}
}

// Upgrading must exclude pre-existing adoptions and bindings even after
// their ordinary records have been removed.
func TestDrainUnmanagedUpgrade(t *testing.T) {
	d, e, g := exportFixture(t)
	adopted := e.AddContainer(docker.Container{Name: "/adopted"}).ID
	bound := e.AddContainer(docker.Container{Name: "/bound"}).ID
	// A previous installation already wrote a list, then an older agent
	// took on a container without knowing about that list.
	if err := d.store.SealLocal(d.managedPath(), "managed", d.server, []string{}); err != nil {
		t.Fatal(err)
	}
	d.docker.Adopted = &docker.Adopted{}
	if err := d.docker.Adopted.Take(adopted, docker.Taken{Service: "api"}); err != nil {
		t.Fatal(err)
	}
	if err := d.store.SealLocal(filepath.Join(d.dir, "bindings", bound), "binding", bound, drainBinding{Container: bound, Server: d.server, Service: "svc_api"}); err != nil {
		t.Fatal(err)
	}
	d.boot(false)
	if err := d.docker.Adopted.Forget(adopted); err != nil {
		t.Fatal(err)
	}
	d.unbind(bound)
	g.Spec.Sources = []string{drain.SourceUnmanagedLogs}
	g.Spec.Servers = []*r.DrainServer{{Server: d.server, SourceApprovals: approvals(g.Spec.Sources)}}
	list, code, err := d.sources(t.Context(), g.Spec, &drainInventory{})
	if err != nil || code != "" || len(list) != 0 {
		t.Fatal(list, code, err)
	}
	if err := os.Remove(d.managedPath()); err != nil {
		t.Fatal(err)
	}
	d = restartAgent(t, d)
	if list, code, err = d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "managed_rebuilt" || len(list) != 0 {
		t.Fatal("missing history was treated as new", list, code, err)
	}
}

func TestDrainWorkerSkipsWideSummary(t *testing.T) {
	d, e, g := exportFixture(t)
	d.docker.Adopted = &docker.Adopted{}
	d.boot(false)
	sink := newLokiSink(t)
	g.Connection.Loki.Url = sink.srv.URL
	g.Spec.Install = true
	g.Spec.Sources = []string{drain.SourceLogs, drain.SourceUnmanagedLogs}
	g.Spec.Servers = []*r.DrainServer{{Server: d.server, SourceApprovals: approvals(g.Spec.Sources)}}
	id := e.AddContainer(docker.Container{Name: "/api", Config: docker.Config{Labels: map[string]string{docker.LabelProject: "env_shop"}}}).ID
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.bindContainer(ctx, container.Target{Service: "api", Scope: "env_shop"}, id, "image", nil, true); err != nil {
		t.Fatal(err)
	}
	e.AddContainer(docker.Container{Name: "/wide", Config: docker.Config{Labels: map[string]string{"large": strings.Repeat("x", drain.ListObjectBytes)}}})
	e.AddContainer(docker.Container{Name: "/foreign"})
	writeGrantAlone(t, d, g)
	e.Print("api", docker.Stdout, "service line")
	e.Print("foreign", docker.Stdout, "external line")
	startWorkers(t, d, g, sink)
	until(t, "both sources around a wide summary", func() bool { return got(sink, "service line") && got(sink, "external line") })
}
