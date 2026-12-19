// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// Rollouts on a server with and without an active
// unmanaged-logs grant. Each rollout makes a new Dockwell-labelled
// container, binds it, then removes the old one, as a rollout does.
func TestDrainHistoryRollouts(t *testing.T) {
	for _, active := range []bool{true, false} {
		name := "no drain"
		if active {
			name = "active unmanaged-logs"
		}
		t.Run(name, func(t *testing.T) {
			d, e, g, sink := unmanagedFixture(t)
			if active {
				writeGrantAlone(t, d, g)
				startWorkers(t, d, g, sink)
			}
			ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
			labels := map[string]string{docker.LabelProject: "env_shop", docker.LabelService: "api", docker.OwnPrefix + "change": "c"}
			prev := ""
			for i := range 300 {
				id := e.AddContainer(docker.Container{Name: "/env_shop-api-1", Config: docker.Config{Labels: labels}}).ID
				if err := d.bindContainer(ctx, container.Target{Service: "api", Scoped: true}, id, "image", nil, true); err != nil {
					t.Fatalf("rollout %d failed: %v", i+1, err)
				}
				if prev != "" {
					d.unbind(prev)
					if err := d.docker.RemoveContainer(t.Context(), prev, true); err != nil {
						t.Fatal(err)
					}
				}
				prev = id
			}
			d.managedMu.Lock()
			defer d.managedMu.Unlock()
			if ids, code := d.managed.IDs, d.managedHold(); len(ids) != 0 || code != "" {
				t.Fatal("rollouts used history", len(ids), code)
			}
		})
	}
}

// A server with more than 256 live Dockwell containers and no drain at all.
func TestDrainHistoryManyLiveNoDrain(t *testing.T) {
	d, e, _, _ := unmanagedFixture(t)
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	labels := map[string]string{docker.LabelProject: "env_shop", docker.LabelService: "api"}
	for i := range 260 {
		id := e.AddContainer(docker.Container{Name: "/c", Config: docker.Config{Labels: labels}}).ID
		if err := d.bindContainer(ctx, container.Target{Service: "api", Scoped: true}, id, "image", nil, true); err != nil {
			t.Fatalf("live container %d failed to bind with no drain: %v", i+1, err)
		}
	}
	n := restartAgent(t, d)
	if len(n.managed.IDs) != 0 || n.managedHold() != "" {
		t.Fatal("imported labelled bindings", len(n.managed.IDs), n.managedHold())
	}
}

func TestDrainHistoryDamaged(t *testing.T) {
	d, e, _, _ := unmanagedFixture(t)
	if err := os.WriteFile(d.managedPath(), []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	d = restartAgent(t, d)
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	id := e.AddContainer(docker.Container{Name: "/env_shop-api-1", Config: docker.Config{Labels: map[string]string{docker.LabelProject: "env_shop"}}}).ID
	if err := d.bindContainer(ctx, container.Target{Service: "api"}, id, "image", nil, true); err != nil {
		t.Error(err)
	}
	foreign := e.AddContainer(docker.Container{Name: "/external"}).ID
	if err := d.docker.Adopted.Take(foreign, docker.Taken{}); err != nil {
		t.Error(err)
	}
}

func TestDrainHistoryStalledSend(t *testing.T) {
	d, e, g, sink := unmanagedFixture(t)
	id := e.AddContainer(docker.Container{Name: "/external"}).ID
	stalled, release := make(chan struct{}), make(chan struct{})
	sink.beforeReply = func() { close(stalled); <-release }
	writeGrantAlone(t, d, g)
	startWorkers(t, d, g, sink)
	e.Print("external", docker.Stdout, "stalled")
	defer close(release)
	select {
	case <-stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery")
	}
	done := make(chan error, 2)
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	go func() {
		done <- d.bindContainer(ctx, container.Target{Service: "api"}, strings.Repeat("b", 64), "image", nil, true)
	}()
	go func() { done <- d.docker.Adopted.Take(id, docker.Taken{}) }()
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(time.Second):
			t.Fatal("management waited for destination")
		}
	}
}

func TestDrainHistorySplit(t *testing.T) {
	sink := newDatadogLines(t, http.StatusBadRequest)
	now := time.Now()
	x, cur, b, positions := collectDatadog(t, sink, printed{now, "first"}, printed{now, "second"})
	cur.unmanagedID = strings.Repeat("a", 64)
	before := cur.Position
	// The clock runs twice per range (head and tail expiry). Hold only the first half.
	calls := 0
	x.clock = func() time.Time {
		calls++
		if calls == 3 || calls == 5 {
			x.d.managedMu.Lock()
			x.d.managed.Overflow = calls == 3
			x.d.managedMu.Unlock()
		}
		return now
	}
	if !x.deliver(t.Context(), cur, b, positions) || x.failed != "managed_full" || cur.Position != before || cur.Counts.Sent != 0 {
		t.Fatal(x.failed, cur.Position, cur.Counts)
	}
}

func TestDrainHistoryPruneReservation(t *testing.T) {
	d, e, _, _ := unmanagedFixture(t)
	ids := []string{}
	for i := range maxManaged {
		ids = append(ids, fmt.Sprintf("%064x", i))
	}
	d.managed.IDs = ids
	if !d.saveManaged() {
		t.Fatal("save")
	}
	e.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			if d.reading.TryLock() {
				d.reading.Unlock()
				t.Error("prune listed outside the shared reader")
			}
			if d.memory.Used() != drain.ListBytes || r.URL.Query().Get("all") != "1" {
				t.Error("unreserved or partial list")
			}
		}
		return nil
	})
	if err := d.docker.Adopted.Take(e.AddContainer(docker.Container{Name: "/new"}).ID, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if ids, code := d.managed.IDs, d.managedHold(); len(ids) != 1 || code != "" {
		t.Fatal(len(ids), code)
	}
}

func TestDrainHistoryBootLock(t *testing.T) {
	d, _, _ := exportFixture(t)
	d.managedMu.Lock()
	done := make(chan struct{})
	go func() { d.boot(false); close(done) }()
	select {
	case <-done:
		t.Error("boot imported history without managedMu")
	case <-time.After(100 * time.Millisecond):
	}
	d.managedMu.Unlock()
	<-done
}

func TestDrainHistoryMissingTime(t *testing.T) {
	d, e, g, sink := unmanagedFixture(t)
	id := e.AddContainer(docker.Container{Name: "/external"}).ID
	dir := filepath.Join(d.dir, "containers", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	x := startRun(t, d, g, sink)
	src, _, err := d.sources(t.Context(), g.Spec, &drainInventory{})
	if err != nil || len(src) != 1 {
		t.Fatal(src, err)
	}
	cur := x.cursor(src[0])
	appendFile(t, filepath.Join(dir, id+"-json.log"), "{\"log\":\"missing\\n\",\"stream\":\"stdout\"}\n")
	b := testLokiBatch(t, d)
	var positions []batched
	for range 2 {
		if _, code := x.collect(t.Context(), src[0], cur, d.dir, 1<<20, b, &positions); code != "" || b.Len() != 0 || cur.Counts.Cut != 1 || cur.Position.Stream != "stdout" {
			t.Fatal(code, b.Len(), cur.Counts, cur.Position)
		}
	}
}

// An overflow is durable, even when the service is released before there
// is room in the list. Only a drain sees the released ID as Dockwell's.
func TestDrainHistoryOverflowRelease(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	for i := range maxManaged {
		d.managed.IDs = append(d.managed.IDs, e.AddContainer(docker.Container{Name: fmt.Sprintf("/taken-%d", i)}).ID)
	}
	id := e.AddContainer(docker.Container{Name: "/external"}).ID
	a := d.docker.Adopted
	if err := a.Take(id, docker.Taken{Project: "env_shop", Service: "api"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Forget(id); err != nil {
		t.Fatal(err)
	}
	var saved managedRecord
	if err := d.store.OpenLocal(d.managedPath(), "managed", d.server, &saved); err != nil || !saved.Overflow || len(saved.IDs) != maxManaged {
		t.Fatal("missing overflow mark", err)
	}
	// Discard both caches as a fresh process does.
	d.docker.Adopted = &docker.Adopted{Path: a.Path}
	n := restartAgent(t, d)
	if err := n.docker.Adopted.WithExternal(id, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	c, err := n.docker.InspectContainer(t.Context(), id)
	if err != nil || c.Config.Labels[docker.LabelAdopted] != "" {
		t.Fatal("still adopted", err)
	}
	if found, err := n.docker.ListContainers(t.Context(), map[string][]string{"label": {docker.LabelProject + "=env_shop"}}); err != nil || len(found) != 0 {
		t.Fatal("released container passed service filter", err)
	}
	own := false
	if _, err := n.docker.EachContainerDigest(t.Context(), drain.ListObjectBytes, func(c docker.ContainerDigest) error {
		if c.ID == id {
			own = c.Own
		}
		return nil
	}); err != nil || !own {
		t.Fatal("released container lost exclusion", err)
	}
	for _, old := range saved.IDs[:2] {
		if err := n.docker.RemoveContainer(t.Context(), old, true); err != nil {
			t.Fatal(err)
		}
	}
	wide := e.AddContainer(docker.Container{Name: "/wide", Config: docker.Config{Labels: map[string]string{"large": strings.Repeat("x", drain.ListObjectBytes)}}}).ID
	if out, code, err := n.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || code != "managed_full" || !n.managed.Overflow {
		t.Fatal("partial list cleared hold", code, err)
	}
	if err := n.docker.RemoveContainer(t.Context(), wide, true); err != nil {
		t.Fatal(err)
	}
	if out, code, err := n.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || code != "managed_rebuilt" || n.managed.Overflow {
		t.Fatal("complete list did not recover", code, err)
	}
	if ok, _ := n.mayReadUnmanaged(id); ok {
		t.Fatal("released container became eligible")
	}
}

func TestDrainHistoryPruneConcurrentTake(t *testing.T) {
	d, e, _, _ := unmanagedFixture(t)
	d.managed.IDs = []string{strings.Repeat("f", 64)}
	d.managed.Overflow = true
	listed, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			close(listed)
			<-release
		}
		return nil
	})
	go func() { d.pruneManaged(); close(done) }()
	select {
	case <-listed:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("no list")
	}
	// This ID wasn't in the snapshot, or in Docker's response.
	id := strings.Repeat("a", 64)
	err := d.docker.Adopted.Take(id, docker.Taken{})
	close(release)
	<-done
	if err != nil || len(d.managed.IDs) != 1 || d.managed.IDs[0] != id || !d.managed.Overflow {
		t.Fatal(err, d.managed)
	}
}

func TestDrainHistoryNoDeliveryReservation(t *testing.T) {
	d, _, _, _ := unmanagedFixture(t)
	if !d.memory.Take(drain.Budget) {
		t.Fatal("reserve budget")
	}
	defer d.memory.Give(drain.Budget)
	if ok, code := d.mayReadUnmanaged(strings.Repeat("c", 64)); !ok || code != "" {
		t.Fatal("delivery tried to reserve the list again", code)
	}
}

func TestDrainUndatedCutKeepsGrant(t *testing.T) {
	d, e, g := exportFixture(t)
	id := e.AddContainer(docker.Container{Name: "/api"}).ID
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.bindContainer(ctx, container.Target{Service: "api", Scope: "env_shop"}, id, "image", nil, true); err != nil {
		t.Fatal(err)
	}
	src, _, err := d.sources(ctx, g.Spec, &drainInventory{})
	if err != nil || len(src) != 1 {
		t.Fatal(src, err)
	}
	dir := filepath.Join(d.dir, "containers", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	x := startRun(t, d, g, newLokiSink(t))
	cur := x.cursor(src[0])
	path := filepath.Join(dir, id+"-json.log")
	appendFile(t, path, "{\"log\":\"missing\\n\",\"stream\":\"stdout\"}\n")
	b := testLokiBatch(t, d)
	var positions []batched
	for range 2 {
		if _, code := x.collect(ctx, src[0], cur, d.dir, 1<<20, b, &positions); code != "" || cur.Counts.Cut != 1 || b.Len() != 0 {
			t.Fatal(code, cur.Counts, b.Len())
		}
		appendFile(t, path, "{\"log\":\"before the grant\\n\",\"stream\":\"stdout\",\"time\":\"2020-01-01T00:00:00Z\"}\n")
	}
}
