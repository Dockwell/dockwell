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

	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/delivery"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/secrets"
)

func (d *drainManager) bind(ctx context.Context, t container.Target, id, image string, env map[string]string) error {
	return d.bindContainer(ctx, t, id, image, env, false)
}

func exportFixture(t testing.TB) (*drainManager, *dockertest.Engine, drain.Grant) {
	t.Helper()
	dir := t.TempDir()
	cache, err := desired.Open(dir, "srv_one", nil)
	if err != nil {
		t.Fatal(err)
	}
	eng := dockertest.New(t)
	d := &drainManager{drainRuntime: &drainRuntime{}, ctx: t.Context(), store: cache, dir: dir, docker: eng.Client(), server: "srv_one", allowed: map[string]bool{"svc_api": true}, statuses: map[string]*v.DrainStatus{}}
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
		sources, code, err := d.sources(t.Context(), spec, &drainInventory{})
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
	check(g.Spec, 0, "ambiguous")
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
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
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
		if err := restored.load(x.path, g, "srv_one"); err != nil {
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
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(x.path)
	if err != nil || len(data) == 0 {
		t.Fatal("first position missing", err)
	}
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources["first"] = cur
	x.p.Sources["gone"] = &drainCursor{Service: "svc_removed", Counts: &v.DrainCounts{}}
	b := testLokiBatch(t, d)
	var positions []batched
	for n := range 4 {
		b.Append(drain.Record{At: int64(n + 1), Text: "event"})
		positions = append(positions, batched{Position: logs.Position{Identity: drain.Identity{Time: int64(n + 1)}}, at: int64(n + 1)})
	}
	if x.deliver(t.Context(), cur, b, positions, 0, 4, true) {
		t.Fatal("ignored 401")
	}
	var restored drainCheckpoint
	if err = restored.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	if !d.stopped(g) || len(restored.Sources) != 1 || restored.Sources["first"].Position.Time != 2 || requests.Load() != 3 {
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
	var positions []batched
	batch := testLokiBatch(t, d)
	live, _, err := d.sources(ctx, g.Spec, &drainInventory{})
	if err != nil || len(live) != 1 {
		t.Fatal(err, len(live))
	}
	// A concurrent user can exhaust the shared budget. A refused reader
	// must neither claim an API slot nor consume the first log record.
	remaining := int(drain.Budget - d.memory.Used())
	if !d.memory.Take(remaining) || d.reader.Open(&d.memory) {
		t.Fatal("unreserved file reader")
	}
	if n, reason := x.collect(ctx, live[0], cur, "", 1, batch, &positions); reason != "limit" || n != 0 || len(positions) != 0 || len(d.api) != 0 || batch.Len() != 0 || cur.Position != (logs.Position{}) {
		t.Fatal("exhaustion advanced the reader", reason, n, cur.Position)
	}
	d.memory.Give(remaining)
	if _, reason := x.collect(ctx, live[0], cur, "", 1, batch, &positions); reason != "api" || len(positions) != 1 {
		t.Fatal(reason, positions)
	}
	if tty, ok := d.api[g.ID+"/"+c.ID]; !ok || tty {
		t.Fatal("non-TTY API source has no slot")
	}
	cur.Position = positions[0].Position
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
	if sources, _, err := d.sources(ctx, other, &drainInventory{}); err != nil || len(sources) != 0 {
		t.Fatal("another service read a kept log", err)
	}
	kept, _, err := d.sources(ctx, g.Spec, &drainInventory{})
	if err != nil || len(kept) != 1 || kept[0].kept == nil {
		t.Fatal("archive lost its binding", err, len(kept))
	}
	batch.Reset(drain.FormatLoki, false)
	positions = positions[:0]
	// The line's cut counts with it, once it's delivered.
	if n, why := x.collect(ctx, kept[0], cur, "", 1<<20, batch, &positions); why != "" || n != 16<<10 || len(positions) != 1 || positions[0].cut != 1 || cur.Counts.GetCut() != 0 {
		t.Fatal("archive handoff", n, why, positions, cur.Counts)
	}
	x.status("sending")
	if !slices.Equal(d.statuses[g.ID].GetKeptServices(), []string{"svc_api"}) || len(d.statuses[g.ID].GetSources()) != 0 {
		t.Fatal("archive read not reported separately")
	}
	k := kept[0].kept
	k.HoleFrom = time.Unix(0, cur.Position.Time)
	k.HoleTo = k.HoleFrom.Add(time.Nanosecond)
	for range 2 {
		batch.Reset(drain.FormatLoki, false)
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
		if sources, why, err := d.sources(ctx, g.Spec, &drainInventory{}); err != nil || len(sources) != 0 || why != "unbound" {
			t.Fatal("name inherited an old binding", why, err)
		}
		if err := d.bind(ctx, container.Target{Scope: env, Service: "api"}, id, image, nil); err != nil {
			t.Fatal(err)
		}
		twin := create("twin", driver)
		if sources, why, err := d.sources(ctx, g.Spec, &drainInventory{}); err != nil || len(sources) != 0 || why != "ambiguous" {
			t.Fatal("twin admitted", why, err)
		}
		if err := client.RemoveContainer(ctx, twin, true); err != nil {
			t.Fatal(err)
		}
		sources, _, err := d.sources(ctx, g.Spec, &drainInventory{})
		if err != nil || len(sources) != 1 {
			t.Fatal(err, len(sources))
		}
		x := exportRun{d: d, g: g}
		cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
		var positions []batched
		_, why := x.collect(ctx, sources[0], cur, "", 1<<20, testLokiBatch(t, d), &positions)
		if driver == "local" && (why != "api" || len(positions) != 2) || driver == "none" && (why != "unreadable" || len(positions) != 0) {
			t.Fatal(driver, why, len(positions))
		}
		if err := client.RemoveContainer(ctx, id, true); err != nil {
			t.Fatal(err)
		}
		d.unbind(id)
	}
}

func TestDrainFirstAuthorizationAfterRotation(t *testing.T) {
	d, _, g := exportFixture(t)
	d.allowed = nil
	ref := resource.Ref{Kind: "service", Name: "api", Scope: "env_shop"}
	spec, err := proto.Marshal(&r.Service{Runs: &r.Service_App{App: &r.Container{Image: "app:v2"}}})
	if err != nil {
		t.Fatal(err)
	}
	for i, key := range []string{"first-password", "second-password"} {
		if err := d.store.Keep(desired.Record{Ref: ref, ResourceID: "svc_api", Revision: int64(i + 1), Spec: spec, Values: map[string]string{"KEY": key}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.history("svc_api"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("kept secrets without authorization")
	}
	if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{g}}); err != nil {
		t.Fatal(err)
	}
	d.close()
	b := drainBinding{Service: "svc_api", Revision: 2}
	if _, err := d.matcher(b); err == nil {
		t.Fatal("masked an already rotated service without its predecessor")
	}
	b.Revision++
	if err := d.rememberSecrets(b, []string{"third-password"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	m, err := d.matcher(b)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := m.Line([]byte("first-password second-password third-password"), false); text != "first-password [masked] [masked]" {
		t.Fatal(text)
	}
}

func TestDrainSuccessfulCheckResumesMatchingKey(t *testing.T) {
	d, _, g := exportFixture(t)
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	path := d.path(g.ID + ".pos")
	p := drainCheckpoint{Blocked: g.Spec.GetConnectionRevision()}
	if err := p.load(path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{g}}); err != nil {
		t.Fatal(err)
	}
	d.workers.Wait()
	if d.statuses[g.ID].GetCode() != "key" {
		t.Fatal("expected durable stop")
	}
	other := proto.CloneOf(g.Connection)
	other.Loki.Password = "other-password"
	d.checked(g.Connection, &a.DrainCheckResult{Code: "key"}, true, false)
	d.checked(g.Connection, &a.DrainCheckResult{Passed: true, Private: true}, true, false)
	d.checked(other, &a.DrainCheckResult{Passed: true}, true, false)
	if d.statuses[g.ID].GetCode() != "key" {
		t.Fatal("another key unlocked the drain")
	}
	d.checked(g.Connection, &a.DrainCheckResult{Passed: true}, true, false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		code := d.statuses[g.ID].GetCode()
		d.mu.Unlock()
		if code == "sending" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("runner did not resume", code)
		}
		time.Sleep(time.Millisecond)
	}
	d.close()
	var saved drainCheckpoint
	if err := saved.load(path, g, "srv_one"); err != nil || saved.Blocked != 0 || saved.From != p.From {
		t.Fatal(err, saved)
	}
	if d.memory.Used() != 0 {
		t.Fatal("worker leaked reservations", d.memory.Used())
	}
}

func TestDrainIdleAndRelease(t *testing.T) {
	d, _, g := exportFixture(t)
	d.allowed, d.statuses, d.drainRuntime, d.empty = nil, nil, nil, true
	d.updateMesh(&a.MeshDesired{Address: "10.4.0.1"})
	if err := d.install(drainSnapshot{Control: []string{"192.0.2.1"}}); err != nil {
		t.Fatal(err)
	}
	empty := &a.DrainGrant{ControlAddresses: []string{"192.0.2.1"}}
	if n := testing.AllocsPerRun(100, func() {
		if err := d.grant(nil, empty); err != nil {
			t.Fatal(err)
		}
		if err := d.report(func(*a.ConnectRequest) error { t.Fatal("spurious idle report"); return nil }); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("empty grant and heartbeat allocated %v objects", n)
	}
	if d.drainRuntime != nil || d.statuses != nil || d.allowed != nil || d.memory.Used() != 0 || d.generation != 0 {
		t.Fatal("empty placement allocated a runner")
	}
	if _, err := os.Stat(d.path("")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unplaced server wrote runner state", err)
	}
	if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{g}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for d.memory.Used() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if d.memory.Used() == 0 {
		t.Fatal("no worker reservation")
	}
	if err := d.install(drainSnapshot{}); err != nil {
		t.Fatal(err)
	}
	if d.memory.Used() != 0 || d.drainRuntime != nil || d.statuses != nil {
		t.Fatal("forget left worker state")
	}
}

func TestDrainPrivateCheckNeedsLiveMatchingGrant(t *testing.T) {
	d, _, g := exportFixture(t)
	apply := func() {
		if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{g}}); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	if d.privateGrant(g.Connection) != nil {
		t.Fatal("a public plan authorized a private request")
	}
	// Update a clone. The first worker still owns the original.
	g.Spec = proto.CloneOf(g.Spec)
	g.Spec.PrivateDestination = true
	apply()
	approved := d.privateGrant(g.Connection)
	if approved == nil || approved.Err() != nil {
		t.Fatal("approved check refused")
	}
	other := proto.CloneOf(g.Connection)
	other.Loki.Password = "different-key"
	if d.privateGrant(other) != nil {
		t.Fatal("changed key inherited approval")
	}
	if err := d.install(drainSnapshot{}); err != nil {
		t.Fatal(err)
	}
	if approved.Err() == nil || d.privateGrant(g.Connection) != nil {
		t.Fatal("check outlived approval")
	}
}

func testLokiBatch(t *testing.T, d *drainManager) *drain.Batch {
	t.Helper()
	b := drain.NewBatch(&d.memory, false)
	if b == nil {
		t.Fatal("cannot reserve batch")
	}
	t.Cleanup(b.Close)
	b.Reset(drain.FormatLoki, false)
	return b
}

func TestDrainSkewedRenewNarrowForget(t *testing.T) {
	d, _, g := exportFixture(t)
	key, err := delivery.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	g.Spec.Allow[0].ApprovalRevision = 17
	future := time.Now().Add(drain.GrantLife + 2*time.Minute).Unix()
	apply := func(entries ...drain.Grant) {
		t.Helper()
		msg := &a.DrainGrant{Expires: future}
		for _, entry := range entries {
			ref := resource.Ref{Kind: "drain", Scope: d.server, Name: entry.ID}
			spec, err := drain.Pack(entry.Spec)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := drain.Pack(entry.Connection)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := secrets.SealValues(key.Public(), d.server, ref, map[string]string{"spec": spec, "connection": conn})
			if err != nil {
				t.Fatal(err)
			}
			msg.Desired = append(msg.Desired, &a.DesiredResource{Resource: &v.ResourceRef{Kind: "drain", Scope: d.server, Name: entry.ID}, Spec: sealed})
		}
		if err := d.grant(key, msg); err != nil {
			t.Fatal(err)
		}
	}
	other := g
	other.ID = "drn_other"
	other.Spec = proto.CloneOf(g.Spec)
	other.Spec.Allow = append(other.Spec.Allow, &r.DrainAllow{Service: "svc_second", Servers: []string{d.server}})
	apply(g, other)
	one, two := d.running[g.ID], d.running[other.ID]
	apply(g, other)
	if d.running[g.ID] != one || d.running[other.ID] != two {
		t.Fatal("renewal restarted workers")
	}
	other.Spec.Allow = other.Spec.Allow[:1]
	apply(g, other)
	if d.running[g.ID] != one || two.ctx.Err() == nil || d.allowed["svc_second"] {
		t.Fatal("narrowing did not replace only the changed worker")
	}
	var saved drainSnapshot
	if err := d.store.OpenLocal(d.path("grant"), "grant", d.server, &saved); err != nil || saved.Expires > time.Now().Add(drain.GrantLife).Unix() || len(saved.Grants) != 2 || len(saved.Grants[1].Spec.GetAllow()) != 1 || saved.Grants[1].Spec.GetAllow()[0].GetApprovalRevision() != 17 {
		t.Fatal("grant not narrowed and clamped", err)
	}
	apply()
	if _, err := os.Stat(d.path("grant")); !errors.Is(err, os.ErrNotExist) || d.drainRuntime != nil || one.ctx.Err() == nil || d.memory.Used() != 0 {
		t.Fatal("skew prevented forget", err)
	}
}

func TestDrainDeployPositionBound(t *testing.T) {
	d, _, g := exportFixture(t)
	x := exportRun{d: d, g: g, path: filepath.Join(d.dir, "checkpoint")}
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		src := drainSource{drainBinding: drainBinding{Service: "svc_api", Container: strconv.Itoa(i)}}
		if err := x.inventory([]drainSource{src}, drainInventory{live: map[string]bool{src.Container: true}}); err != nil {
			t.Fatal(err)
		}
		x.cursor(src).Counts.Sent++
		if err := x.p.save(x.path); err != nil {
			t.Fatal(err)
		}
	}
	x.status("sending")
	st := d.statuses[g.ID]
	info, err := os.Stat(x.path)
	if err != nil || info.Size() > 1024 || len(x.p.Sources) != 1 || len(st.GetSources()) != 1 || st.GetSources()[0].GetSent() != 1 {
		t.Fatal(err, info, st)
	}
	// A kept log is resumable even though it no longer appears in live status.
	archive := drainSource{drainBinding: drainBinding{Container: "1999", Service: "svc_api"}, kept: &logs.Kept{}}
	seen := drainInventory{live: map[string]bool{}, archived: map[string]bool{"1999": true}}
	if err := x.inventory([]drainSource{archive, archive}, seen); err != nil {
		t.Fatal(err)
	}
	x.status("sending")
	if len(d.statuses[g.ID].GetKeptServices()) != 0 {
		t.Fatal("listing alone started a read")
	}
	x.startKept(archive.Service)
	x.startKept(archive.Service)
	x.status("sending")
	if len(d.statuses[g.ID].GetSources()) != 0 || len(x.p.Sources) != 1 || !slices.Equal(d.statuses[g.ID].GetKeptServices(), []string{"svc_api"}) {
		t.Fatal("lost archived progress or reported a retired container")
	}
	many := make([]drainSource, 1025)
	for i := range many {
		many[i].Container = strconv.Itoa(2000 + i)
		x.cursor(many[i])
	}
	if err := x.inventory(append(many, archive), drainInventory{}); err != nil {
		t.Fatal(err)
	}
	x.status("sending")
	if len(d.statuses[g.ID].GetSources()) != 1024 || !slices.Equal(d.statuses[g.ID].GetKeptServices(), []string{"svc_api"}) {
		t.Fatal("live cap swallowed archived service")
	}
}

func TestDrainServiceAuthorizationWindows(t *testing.T) {
	d, _, g := exportFixture(t)
	path := filepath.Join(d.dir, "checkpoint")
	load := func() *exportRun {
		x := &exportRun{d: d, g: g, path: path}
		if err := x.p.load(path, g, "srv_one"); err != nil {
			t.Fatal(err)
		}
		return x
	}
	start := load().p.Since["svc_api"]
	svc := &r.DrainAllow{Service: "svc_new", Servers: []string{d.server}}
	for _, op := range []string{"added", "added back"} {
		before := time.Now()
		g.Spec.Allow = append(g.Spec.Allow, svc)
		x := load()
		src := drainSource{drainBinding: drainBinding{Service: "svc_new", Container: "same-id"}}
		cur := x.cursor(src)
		if cur.Position.Time < before.UnixNano() || x.p.Since["svc_api"] != start {
			t.Fatal(op, "incorrect approval boundary", x.p.Since)
		}
		var sent []string
		emit := logs.Resume(cur.Position, func(line logs.ExportLine) bool { sent = append(sent, string(line.Text)); return true })
		emit(before.Add(-time.Nanosecond), docker.Stdout, []byte("before"), false)
		emit(time.Now(), docker.Stdout, []byte("after"), false)
		if !slices.Equal(sent, []string{"after"}) {
			t.Fatal(op, sent)
		}
		if err := x.p.save(path); err != nil {
			t.Fatal(err)
		}
		if load().p.Since["svc_new"] != cur.Position.Time {
			t.Fatal("restart changed approval")
		}
		g.Spec.Allow = g.Spec.Allow[:1]
		if x = load(); x.p.Since["svc_new"] != 0 || len(x.p.Sources) != 0 {
			t.Fatal("removal kept access")
		}
	}
}

func TestDrainMissedRemoval(t *testing.T) {
	d, _, g := exportFixture(t)
	g.Spec.Allow[0].ApprovalRevision = 1
	g.Spec.Allow = append(g.Spec.Allow, &r.DrainAllow{Service: "svc_other", ApprovalRevision: 1})
	path := filepath.Join(d.dir, "checkpoint")
	load := func() *exportRun {
		x := &exportRun{d: d, g: g, path: path}
		if err := x.p.load(path, g, "srv_one"); err != nil {
			t.Fatal(err)
		}
		return x
	}
	src := drainSource{drainBinding: drainBinding{Service: "svc_api", Container: "same-id"}}
	other := drainSource{drainBinding: drainBinding{Service: "svc_other", Container: "uninterrupted"}}
	x := load()
	x.cursor(src).Counts.Sent = 3
	x.cursor(src).Position.Stream = "stdout"
	x.cursor(src).Position.Offset = 1024
	x.cursor(other).Counts.Sent = 4
	if err := x.p.save(path); err != nil {
		t.Fatal(err)
	}
	// Revision 2 removed svc_api, but the disconnected server never saw it.
	t2 := time.Now()
	g.Spec.Allow[0].ApprovalRevision = 3
	t3 := time.Now()
	x = load()
	cur := x.cursor(src)
	if cur.Position.Time < t3.UnixNano() || cur.Position.Offset != 0 || cur.Counts.GetSent() != 0 || x.cursor(other).Counts.GetSent() != 4 {
		t.Fatal("incorrect resume after reauthorization", x.p)
	}
	var sent []string
	emit := logs.Resume(cur.Position, func(line logs.ExportLine) bool { sent = append(sent, string(line.Text)); return true })
	emit(t2, docker.Stdout, []byte("unauthorized"), false)
	emit(time.Now(), docker.Stdout, []byte("approved"), false)
	if !slices.Equal(sent, []string{"approved"}) {
		t.Fatal(sent)
	}
	if load().p.Since[src.Service] != cur.Position.Time {
		t.Fatal("restart changed renewed approval")
	}
}

func TestDrainPositionSurvivesBindingFailure(t *testing.T) {
	d, eng, g := exportFixture(t)
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	c := eng.AddContainer(docker.Container{Name: "/stopped", Config: docker.Config{Labels: map[string]string{docker.LabelProject: docker.Project("env_shop"), docker.LabelService: "api"}}})
	if err := d.bind(ctx, container.Target{Service: "api", Scope: "env_shop"}, c.ID, "test", nil); err != nil {
		t.Fatal(err)
	}
	x := exportRun{d: d, g: g, path: filepath.Join(d.dir, "checkpoint")}
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	scan := func(want int, why string) {
		t.Helper()
		seen := drainInventory{tracked: x.p.Sources}
		sources, code, err := d.sources(ctx, g.Spec, &seen)
		if err != nil || len(sources) != want || code != why {
			t.Fatal(err, code, sources)
		}
		if err := x.inventory(sources, seen); err != nil {
			t.Fatal(err)
		}
	}
	scan(1, "")
	src := drainSource{drainBinding: drainBinding{Service: "svc_api", Container: c.ID}}
	x.cursor(src).Counts.Sent = 42
	if err := x.p.save(x.path); err != nil {
		t.Fatal(err)
	}
	check := func(binding string) {
		t.Helper()
		box, err := os.ReadFile(binding)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binding, []byte("unreadable"), 0o600); err != nil {
			t.Fatal(err)
		}
		scan(0, "ambiguous")
		if err := os.Remove(binding); err != nil {
			t.Fatal(err)
		}
		scan(0, "ambiguous")
		if err := os.WriteFile(binding, box, 0o600); err != nil {
			t.Fatal(err)
		}
		scan(1, "")
		if x.cursor(src).Counts.GetSent() != 42 {
			t.Fatal("lost cursor during failed open")
		}
	}
	check(filepath.Join(d.dir, "bindings", c.ID))
	d.archive = &logs.Archive{Dir: t.TempDir(), Client: d.docker, Bind: d.archiveBinding}
	eng.Print("stopped", docker.Stdout, "archived")
	keep := d.archive.Begin(ctx, c, false)
	if keep == nil {
		t.Fatal("archive unavailable")
	}
	keep.Finish(ctx, c)
	if err := d.docker.RemoveContainer(ctx, c.ID, true); err != nil {
		t.Fatal(err)
	}
	kept := d.archive.List(docker.Project("env_shop"), "api")
	if len(kept) != 1 {
		t.Fatal(kept)
	}
	check(kept[0].BindingPath())
	dir := filepath.Dir(kept[0].BindingPath())
	if err := os.Remove(filepath.Join(dir, "kept.json")); err != nil {
		t.Fatal(err)
	}
	scan(0, "ambiguous")
	if x.cursor(src).Counts.GetSent() != 42 {
		t.Fatal("incomplete archive inventory pruned cursor")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	scan(0, "")
	if len(x.p.Sources) != 0 {
		t.Fatal("retained cursor after removal from both inventories")
	}
}
