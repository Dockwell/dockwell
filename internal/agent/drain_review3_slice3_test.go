// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/drain/otlp"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// R1, round 3: records aren't in time order. Docker's file reader completes
// a newer stderr line before an older stdout line that came in 16 KiB
// fragments, so the expired record sits behind a newer one. It's dropped
// and counted wherever it sits, and the newer one sent.
func TestDrainExpiredRecordBehindANewerOne(t *testing.T) {
	sink := newDatadogLines(t, http.StatusTooManyRequests)
	d, eng, g := exportFixture(t)
	g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}
	c := eng.AddContainer(docker.Container{Name: "api"})
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.bind(ctx, container.Target{Scope: "env_shop", Service: "api"}, c.ID, "image", nil); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(d.dir, "containers", c.ID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-drain.DatadogLogAge + 400*time.Millisecond)
	stamp := func(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }
	// A 16 KiB stdout fragment, a whole stderr line, then the stdout line's end.
	log := fmt.Sprintf("{\"log\":%q,\"stream\":\"stdout\",\"time\":%q}\n{\"log\":\"newer\\n\",\"stream\":\"stderr\",\"time\":%q}\n{\"log\":\"older end\\n\",\"stream\":\"stdout\",\"time\":%q}\n",
		strings.Repeat("a", 16<<10), stamp(old), stamp(now), stamp(now))
	if err := os.WriteFile(filepath.Join(folder, c.ID+"-json.log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	x := &exportRun{d: d, g: g, path: filepath.Join(d.dir, "checkpoint"), sender: drain.Sender{Spec: g.Connection, Client: (&datadogSink{srv: sink.srv}).client(), Zip: &d.zip}}
	frozen(x, now)
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	live, _, err := d.sources(ctx, g.Spec, &drainInventory{})
	if err != nil || len(live) != 1 {
		t.Fatal(err, len(live))
	}
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources[live[0].Container] = cur
	batch := drain.NewBatch(&d.memory, false)
	defer batch.Close()
	batch.ResetFor(g.Connection, false)
	var positions []batched
	if _, why := x.collect(ctx, live[0], cur, d.dir, 1<<20, batch, &positions); why != "" || batch.Len() != 2 || positions[0].at != now.UnixNano() || positions[1].at != old.UnixNano() {
		t.Fatal("not the reviewer's order", why, batch.Len(), positions)
	}
	if !x.deliver(t.Context(), cur, batch, positions, 0, 2, true) {
		t.Fatal("not delivered")
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if cur.Counts.GetTooOld() != 1 || cur.Counts.GetSent() != 1 || len(sink.lines) != 1 || sink.lines[0]["message"] != "newer" {
		t.Fatal(cur.Counts, len(sink.lines))
	}
	if cur.Position != positions[1].Position {
		t.Fatal("the position didn't pass the batch", cur.Position)
	}
}

// R3, round 3: every group is checked against both limits. A clock set back
// eleven minutes during a 413 puts the newest minute past the ten minutes
// ahead Datadog takes; it isn't sent from the middle of a half either.
func TestDrainDatadogPointsPastTheFutureLimit(t *testing.T) {
	d, _, g := exportFixture(t)
	g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}
	g.Spec.Sources = []string{drain.SourceHostMetrics}
	clock := time.Now()
	var requests atomic.Int32
	sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			clock = clock.Add(-11 * time.Minute)
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer sink.Close()
	b := drain.NewBatch(&d.memory, false)
	defer b.Close()
	m := &metricsRun{d: d, g: g, batch: b, path: filepath.Join(d.dir, "metrics.pos"), code: "sending", clock: func() time.Time { return clock }}
	m.sender = &drain.Sender{Spec: g.Connection, Client: (&datadogSink{srv: sink}).client(), Zip: &d.zip}
	if err := m.p.load(m.path, 0); err != nil {
		t.Fatal(err)
	}
	if !b.ResetMetrics(drain.FormatDatadog) {
		t.Fatal("no room")
	}
	// Three groups of a minute five minutes ago, then one of the last minute:
	// after the 413, the halves are two of the first, then one of each.
	older, newer := drain.MinuteOf(clock.Add(-5*time.Minute)), drain.MinuteOf(clock.Add(-time.Minute))
	for i, at := range []int64{older, older, older, newer} {
		points := []otlp.Point{{Series: &otlp.Series{Name: "system.uptime", Unit: "s"}, Value: float64(i), Max: float64(i)}}
		if !b.AppendGroup(at, [][2]string{{"host.name", "web-2"}}, points, 2) {
			t.Fatal("refused")
		}
		m.refs = append(m.refs, metricGroup{minute: at, group: i, source: drain.SourceHostMetrics, weight: 2})
	}
	m.buf.Minutes = []*drain.Minute{{At: older, Groups: make([]drain.Group, 3)}, {At: newer, Groups: make([]drain.Group, 1)}}
	if done, ok := m.deliver(t.Context(), 0, 4, true); !ok || done != 4 {
		t.Fatal(done, ok)
	}
	if m.p.TooOld[drain.SourceHostMetrics] != 2 || m.p.Sent[drain.SourceHostMetrics] != 6 {
		t.Fatalf("too old %v, sent %v", m.p.TooOld, m.p.Sent)
	}
}
