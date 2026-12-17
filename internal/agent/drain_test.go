// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

func exportFixture(t *testing.T) (*drainManager, *dockertest.Engine, drain.Grant) {
	t.Helper()
	dir := t.TempDir()
	cache, err := desired.Open(dir, "srv_one", nil)
	if err != nil {
		t.Fatal(err)
	}
	eng := dockertest.New(t)
	d := &drainManager{ctx: t.Context(), store: cache, dir: dir, docker: eng.Client(), server: "srv_one", allowed: map[string]bool{"svc_api": true}, statuses: map[string]*v.DrainStatus{}}
	t.Cleanup(d.close)
	g := drain.Grant{ID: "drn_test", Spec: &r.DrainSpec{Allow: []*r.DrainAllow{{Service: "svc_api", ServiceName: "api", Environment: "env_shop", Servers: []string{"srv_one"}}}, ConnectionRevision: 1, Pace: 1 << 20}, Connection: &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://logs.example.com", Password: "stand-ingest-secret"}}}
	return d, eng, g
}

func TestDrainBindingAndTwins(t *testing.T) {
	d, eng, g := exportFixture(t)
	target := container.Target{Service: "api", Scope: "env_shop", Number: 1, Scoped: true}
	labels := map[string]string{docker.LabelService: "api", docker.LabelProject: docker.Project(target.Scope), docker.LabelNumber: "1"}
	ctr := eng.AddContainer(docker.Container{Name: "original", Config: docker.Config{Labels: labels}})
	check := func(spec *r.DrainSpec, want int, reason string) {
		t.Helper()
		sources, code, err := d.sources(t.Context(), spec)
		if len(sources) != want || code != reason || err != nil {
			t.Fatalf("got %d candidates, %s, %v", len(sources), code, err)
		}
	}
	check(g.Spec, 0, "unbound")
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.bind(resource.WithValues(ctx, map[string]string{"key": "first-password"}), target, ctr.ID, "image", nil); err != nil {
		t.Fatal(err)
	}
	check(g.Spec, 1, "")
	check(&r.DrainSpec{}, 0, "")
	twin := eng.AddContainer(docker.Container{Name: "copy", Config: docker.Config{Labels: labels}})
	check(g.Spec, 0, "ambiguous")
	if err := d.bind(ctx, target, twin.ID, "image", nil); err != nil {
		t.Fatal(err)
	}
	check(g.Spec, 0, "ambiguous")
	d.unbind(twin.ID)
	box, err := os.ReadFile(filepath.Join(d.dir, "bindings", ctr.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(d.dir, "bindings", twin.ID), box, 0o600); err != nil {
		t.Fatal(err)
	}
	check(g.Spec, 0, "ambiguous")
	d.unbind(ctr.ID)
	check(g.Spec, 0, "unbound")
}

func TestDrainRevisionHistory(t *testing.T) {
	d, _, _ := exportFixture(t)
	b := drainBinding{Service: "svc_api"}
	now := time.Now()
	for i, value := range []string{"first-password", "second-password", "third-password"} {
		b.Revision = i + 1
		if err := d.rememberSecrets(b, []string{value}, now); err != nil {
			t.Fatal(err)
		}
	}
	b.Revision = 2
	m, err := d.matcher(b)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := m.Line([]byte("first-password second-password third-password"), false); text != "[masked] [masked] third-password" {
		t.Fatal(text)
	}
	b.Service = "svc_other"
	if _, err = d.matcher(b); err == nil {
		t.Fatal("borrowed a matcher")
	}
	b.Service = "svc_api"
	for n := 4; n <= 12; n++ {
		b.Revision = n
		if err = d.rememberSecrets(b, []string{"newer-password"}, now); err != nil {
			t.Fatal(err)
		}
	}
	h, err := d.history(b.Service)
	if err != nil || len(h) != 8 {
		t.Fatal(err, len(h))
	}
	b.Revision = 2
	if _, err = d.matcher(b); err == nil {
		t.Fatal("forgotten revision still matched")
	}
	if err = d.pruneHistory(now.Add(31 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err = d.history(b.Service); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	b.Revision = 13
	if err = d.rememberSecrets(b, []string{strings.Repeat("s", 256<<10)}, now); err != nil {
		t.Fatal(err)
	}
	if _, err = d.matcher(b); err == nil {
		t.Fatal("oversize revision still matched")
	}
}

func TestDrainHistoryServerLimit(t *testing.T) {
	d, _, _ := exportFixture(t)
	now := time.Now()
	// Each record fits on its own. The seventeenth would put the server over.
	for i := range 17 {
		service := "svc_" + strconv.Itoa(i)
		d.allowed[service] = true
		if err := d.writeHistory(service, []secretRevision{{Revision: 1, At: now.Add(time.Duration(i) * time.Second), Values: []string{strings.Repeat("s", 250<<10)}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.pruneHistory(now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.history("svc_0"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("oldest service still has a history", err)
	}
	files, err := os.ReadDir(filepath.Join(d.dir, "masking"))
	if err != nil || len(files) != 16 {
		t.Fatal(len(files), err)
	}
	var total int64
	for _, f := range files {
		info, err := f.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	if total > 4<<20 {
		t.Fatal("sealed histories exceed the server limit", total)
	}
}

func TestDrainFilteredCheckpoints(t *testing.T) {
	d, _, g := exportFixture(t)
	now := time.Now()
	x := exportRun{path: filepath.Join(d.dir, "checkpoint"), lastWrite: now}
	if err := x.p.load(x.path, g); err != nil {
		t.Fatal(err)
	}
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources["container"] = cur
	check := func(elapsed time.Duration, passed, want uint64) {
		t.Helper()
		x.p.pending += int(passed)
		cur.Counts.Filtered += passed
		cur.Position.Time += int64(passed)
		if err := x.saveFiltered(now.Add(elapsed)); err != nil {
			t.Fatal(err)
		}
		var restored drainCheckpoint
		if err := restored.load(x.path, g); err != nil {
			t.Fatal(err)
		}
		saved := restored.Sources["container"]
		if want == 0 && saved == nil {
			return
		}
		if saved == nil || saved.Position.Time != int64(want) || saved.Counts.GetFiltered() != want {
			t.Fatalf("after %v, saved %v, want %d", elapsed, saved, want)
		}
	}
	check(time.Second, 9999, 0)
	check(2*time.Second, 1, 10000)
	check(31*time.Second, 8, 10000)
	check(32*time.Second, 0, 10008)
}

func TestDrainCheckpointAndAuthenticationStop(t *testing.T) {
	d, _, g := exportFixture(t)
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status := []int{400, 204, 401}
		n := int(requests.Add(1))
		if n > len(status) {
			t.Error("continued after key refusal")
			return
		}
		w.WriteHeader(status[n-1])
	}))
	defer server.Close()
	g.Connection.Loki.Url = server.URL
	x := exportRun{d: d, g: g, path: filepath.Join(d.dir, "checkpoint"), sender: drain.Sender{Spec: g.Connection, Client: server.Client(), Zip: &d.zip}}
	if err := x.p.load(x.path, g); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(x.path)
	if err != nil || len(data) == 0 {
		t.Fatal("first position missing", err)
	}
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources["first"] = cur
	x.p.Sources["gone"] = &drainCursor{Service: "svc_removed", Counts: &v.DrainCounts{}}
	b := &drain.Batch{Loki: true}
	var positions []logs.Position
	for n := range 4 {
		b.Append(drain.Record{At: int64(n + 1), Text: "event"})
		positions = append(positions, logs.Position{Identity: drain.Identity{Time: int64(n + 1)}})
	}
	if x.deliver(t.Context(), cur, b, positions, 0, 4, true) {
		t.Fatal("ignored 401")
	}
	var restored drainCheckpoint
	if err = restored.load(x.path, g); err != nil {
		t.Fatal(err)
	}
	if restored.Blocked != 1 || len(restored.Sources) != 1 || restored.Sources["first"].Position.Time != 2 || requests.Load() != 3 {
		t.Fatal("bad checkpoint", restored)
	}
}

func TestDrainGrantExpiresAndForgets(t *testing.T) {
	d, _, g := exportFixture(t)
	if !drain.Admits(2) || drain.Admits(3) {
		t.Fatal("reservation")
	}
	snap := drainSnapshot{Expires: time.Now().Add(2 * time.Second).Unix(), Grants: []drain.Grant{g}}
	if err := d.install(snap); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(d.path("grant"))
	if err != nil || bytes.Contains(data, []byte(g.Connection.GetLoki().GetPassword())) {
		t.Fatal("unsealed key", err)
	}
	var restored drainSnapshot
	if err = d.store.OpenLocal(d.path("grant"), "grant", d.server, &restored); err != nil || len(restored.Grants) != 1 || !slices.Equal(restored.Grants[0].Spec.GetAllow()[0].GetServers(), []string{"srv_one"}) {
		t.Fatal("grant could not resume", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		if _, err = os.Stat(d.path("grant")); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("expired key retained")
	}
	if _, err = os.Stat(d.path(g.ID + ".pos")); err != nil {
		t.Fatal("position lost", err)
	}
	if err = d.install(drainSnapshot{}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(d.path(g.ID + ".pos")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("position retained after removal")
	}
}

func TestDrainArchiveAndAPI(t *testing.T) {
	d, eng, g := exportFixture(t)
	d.api = map[string]bool{}
	d.archive = &logs.Archive{Dir: t.TempDir(), Client: d.docker, Bind: d.archiveBinding}
	project := docker.Project("env_shop")
	labels := map[string]string{docker.LabelService: "api", docker.LabelProject: project, docker.LabelNumber: "1"}
	c := eng.AddContainer(docker.Container{Name: "/original", Config: docker.Config{Labels: labels}})
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	const key = "secret-across-cut"
	if err := d.bind(ctx, container.Target{Scope: "env_shop", Service: "api"}, c.ID, "test", map[string]string{"KEY": key}); err != nil {
		t.Fatal(err)
	}
	eng.Print("original", docker.Stdout, "one", strings.Repeat("x", 16380)+key)
	x := exportRun{d: d, g: g}
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	var positions []logs.Position
	batch := &drain.Batch{Loki: true}
	live, _, err := d.sources(ctx, g.Spec)
	if err != nil || len(live) != 1 {
		t.Fatal(err, len(live))
	}
	if _, reason := x.collect(ctx, live[0], cur, "", 1, batch, &positions); reason != "api" || len(positions) != 1 {
		t.Fatal(reason, positions)
	}
	cur.Position = positions[0]
	keep := d.archive.Begin(ctx, c, false)
	if keep == nil {
		t.Fatal("archive unavailable")
	}
	keep.Finish(ctx, c)
	if err := d.docker.RemoveContainer(ctx, c.ID, true); err != nil {
		t.Fatal(err)
	}
	d.unbind(c.ID)
	other := &r.DrainSpec{Allow: []*r.DrainAllow{{Service: "svc_other", ServiceName: "api", Environment: "env_shop", Servers: []string{"srv_one"}}}}
	if sources, _, err := d.sources(ctx, other); err != nil || len(sources) != 0 {
		t.Fatal("another service read a kept log", err)
	}
	kept, _, err := d.sources(ctx, g.Spec)
	if err != nil || len(kept) != 1 || kept[0].kept == nil {
		t.Fatal("archive lost its binding", err, len(kept))
	}
	batch.Reset(true, false)
	positions = positions[:0]
	if n, why := x.collect(ctx, kept[0], cur, "", 1<<20, batch, &positions); why != "" || n != 16<<10 || len(positions) != 1 || cur.Counts.GetCut() != 1 {
		t.Fatal("archive handoff", n, why, positions, cur.Counts)
	}
	k := kept[0].kept
	k.HoleFrom = time.Unix(0, cur.Position.Time)
	k.HoleTo = k.HoleFrom.Add(time.Nanosecond)
	for range 2 {
		batch.Reset(true, false)
		positions = positions[:0]
		x.collect(ctx, kept[0], cur, "", 1<<20, batch, &positions)
	}
	if x.failed != "gap" || cur.Counts.GetGaps() != 1 || cur.Counts.GetGapEnd() != k.HoleTo.UnixNano() {
		t.Fatal("archive hole", x.failed, cur.Counts)
	}
}

// A daemon can keep its data root unreadable to the agent. Exercise the
// authenticated source selection and both outcomes of the API path there.
func TestDrainBindingsAndDriversOnRealDocker(t *testing.T) {
	client := dockertest.Real(t)
	d, _, g := exportFixture(t)
	d.docker = client
	d.api = map[string]bool{}
	env := dockertest.Scope(t)
	g.Spec.Allow[0].Environment = env
	project := docker.Project(env)
	dockertest.Cleanup(t, client, project)
	const image = "alpine:3.21"
	if err := client.PullImage(t.Context(), image, nil); err != nil {
		t.Fatal(err)
	}
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	create := func(name, driver string) string {
		t.Helper()
		id, err := client.CreateContainer(ctx, project+"-"+name, &docker.CreateRequest{
			Config: docker.Config{Image: image, Cmd: []string{"sh", "-c", "echo first; echo second"}, Labels: map[string]string{
				docker.LabelProject: project, docker.LabelService: "api", docker.LabelNumber: "1",
			}},
			HostConfig: docker.HostConfig{LogConfig: &docker.LogConfig{Type: driver}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := client.StartContainer(ctx, id); err != nil {
			t.Fatal(err)
		}
		for range 100 {
			c, err := client.InspectContainer(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if !c.State.Running {
				return id
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("writer did not finish")
		return ""
	}
	for _, driver := range []string{"local", "none"} {
		id := create("api", driver)
		if sources, why, err := d.sources(ctx, g.Spec); err != nil || len(sources) != 0 || why != "unbound" {
			t.Fatal("name inherited an old binding", why, err)
		}
		if err := d.bind(ctx, container.Target{Scope: env, Service: "api"}, id, image, nil); err != nil {
			t.Fatal(err)
		}
		twin := create("twin", driver)
		if sources, why, err := d.sources(ctx, g.Spec); err != nil || len(sources) != 0 || why != "ambiguous" {
			t.Fatal("twin admitted", why, err)
		}
		if err := client.RemoveContainer(ctx, twin, true); err != nil {
			t.Fatal(err)
		}
		sources, _, err := d.sources(ctx, g.Spec)
		if err != nil || len(sources) != 1 {
			t.Fatal(err, len(sources))
		}
		x := exportRun{d: d, g: g}
		cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
		var positions []logs.Position
		_, why := x.collect(ctx, sources[0], cur, "", 1<<20, &drain.Batch{Loki: true}, &positions)
		if driver == "local" && (why != "api" || len(positions) != 2) || driver == "none" && (why != "unreadable" || len(positions) != 0) {
			t.Fatal(driver, why, len(positions))
		}
		if err := client.RemoveContainer(ctx, id, true); err != nil {
			t.Fatal(err)
		}
		d.unbind(id)
	}
}
