// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/drain/otlp"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// datadogLines is a Datadog log intake: it answers each request with the
// next status, then 202, and keeps the lines it accepted.
type datadogLines struct {
	srv      *httptest.Server
	mu       sync.Mutex
	lines    []map[string]any
	statuses []int
}

func newDatadogLines(t *testing.T, statuses ...int) *datadogLines {
	t.Helper()
	s := &datadogLines{statuses: statuses}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.statuses) > 0 {
			status := s.statuses[0]
			s.statuses = s.statuses[1:]
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(status)
			return
		}
		z, _ := gzip.NewReader(req.Body)
		var lines []map[string]any
		_ = json.NewDecoder(z).Decode(&lines)
		s.lines = append(s.lines, lines...)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// printed is a line a container prints, and when.
type printed struct {
	at   time.Time
	text string
}

// collectDatadog makes a Datadog export of one service at info and above,
// with lines printed in order, and collects them into a batch.
// frozen holds a run's clock at now, and has each retry's wait move it an hour
// on, with no real wait, so a test of the time limits doesn't race a slow
// runner.
func frozen(x *exportRun, now time.Time) {
	clock := now
	x.clock = func() time.Time { return clock }
	x.pause = func(ctx context.Context, _ time.Duration) bool {
		clock = clock.Add(time.Hour)
		return ctx.Err() == nil
	}
}

func collectDatadog(t *testing.T, sink *datadogLines, lines ...printed) (*exportRun, *drainCursor, *drain.Batch, []batched) {
	t.Helper()
	d, eng, g := exportFixture(t)
	g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}
	g.Spec.MinLevel = "info"
	d.api = map[string]bool{}
	labels := map[string]string{docker.LabelService: "api", docker.LabelProject: docker.Project("env_shop"), docker.LabelNumber: "1"}
	c := eng.AddContainer(docker.Container{Name: "/api", Config: docker.Config{Labels: labels}})
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.bind(ctx, container.Target{Scope: "env_shop", Service: "api"}, c.ID, "test", nil); err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		eng.PrintAt("api", l.at, docker.Stdout, l.text)
	}
	x := &exportRun{d: d, g: g, path: filepath.Join(d.dir, "checkpoint"), sender: drain.Sender{Spec: g.Connection, Client: (&datadogSink{srv: sink.srv}).client(), Zip: &d.zip}}
	// The endpoint's time limits go by a clock the test holds at its newest
	// line, and each retry's wait moves it on an hour, whatever a runner's
	// speed.
	var newest time.Time
	for _, l := range lines {
		if l.at.After(newest) {
			newest = l.at
		}
	}
	frozen(x, newest)
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	live, _, err := d.sources(ctx, g.Spec, &drainInventory{})
	if err != nil || len(live) != 1 {
		t.Fatal(err, len(live))
	}
	// Read from the container's start, as for a container that starts later.
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources[live[0].Container] = cur
	batch := drain.NewBatch(&d.memory, false)
	t.Cleanup(batch.Close)
	batch.ResetFor(g.Connection, false)
	var positions []batched
	x.collect(ctx, live[0], cur, "", 1<<20, batch, &positions)
	return x, cur, batch, positions
}

// R1: a record keeps its own time for the expiry check, whatever lines
// filtered after it move the batch's position to: a record that ages past 18
// hours during a retry isn't sent.
func TestDrainRecordKeepsItsOwnTime(t *testing.T) {
	sink := newDatadogLines(t, http.StatusTooManyRequests)
	now := time.Now()
	x, cur, batch, positions := collectDatadog(t, sink,
		printed{now.Add(-drain.DatadogLogAge + 400*time.Millisecond), "INFO aging"},
		printed{now, "DEBUG filtered after it"})
	if batch.Len() != 1 {
		t.Fatal("batch", batch.Len())
	}
	if !x.deliver(t.Context(), cur, batch, positions, 0, 1, true) {
		t.Fatal("not delivered")
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if cur.Counts.GetTooOld() != 1 || cur.Counts.GetSent() != 0 || len(sink.lines) != 0 || cur.Counts.GetFiltered() != 1 {
		t.Fatal(cur.Counts, sink.lines)
	}
}

// R4: a line filtered after a batch's record counts once that record is
// delivered, with the position past it: a checkpoint saved before then
// holds neither, so a restart reads it again and counts it once.
func TestDrainFilteredCountsWithItsPosition(t *testing.T) {
	sink := newDatadogLines(t)
	now := time.Now()
	x, cur, batch, positions := collectDatadog(t, sink,
		printed{now.Add(-time.Minute), "INFO sent"},
		printed{now, "DEBUG filtered after it"})
	// Any save while the batch waits, as a gap's or another source's.
	if err := x.p.save(x.path); err != nil {
		t.Fatal(err)
	}
	var restored drainCheckpoint
	if err := restored.load(x.path, x.g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	for _, c := range restored.Sources {
		if c.Counts.GetFiltered() != 0 {
			t.Fatalf("a filtered line was saved before its position: %v", c)
		}
	}
	if !x.deliver(t.Context(), cur, batch, positions, 0, batch.Len(), true) {
		t.Fatal("not delivered")
	}
	if cur.Counts.GetFiltered() != 1 || cur.Counts.GetSent() != 1 || cur.Position.Time != now.UnixNano() {
		t.Fatal(cur.Counts, cur.Position)
	}
}

// R2: a syslog gap counts on a cursor that's saved, even when the source
// written before the drop left the inventory between the write and the
// reset.
func TestDrainSyslogGapAfterItsSourceLeft(t *testing.T) {
	d, _, g := exportFixture(t)
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	cert := srv.TLS.Certificates[0]
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	srv.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			first := accepted.Add(1) == 1
			go func() {
				defer c.Close()
				rd := bufio.NewReader(c)
				for {
					size, err := rd.ReadString(' ')
					if err != nil {
						return
					}
					n, _ := strconv.Atoi(strings.TrimSpace(size))
					if _, err := io.CopyN(io.Discard, rd, int64(n)); err != nil {
						return
					}
					if first {
						if tc, ok := c.(*tls.Conn).NetConn().(*net.TCPConn); ok {
							_ = tc.SetLinger(0)
						}
						return
					}
				}
			}()
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	g.Connection = &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: host, Port: uint32(p), Ca: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}))}}
	x := exportRun{d: d, g: g, path: filepath.Join(d.dir, "checkpoint"), sender: drain.Sender{Spec: g.Connection, Dial: (&net.Dialer{}).DialContext}}
	defer x.sender.Close()
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	gone := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	stays := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources["gone"], x.p.Sources["stays"] = gone, stays
	b := drain.NewBatch(&d.memory, false)
	defer b.Close()
	send := func(cur *drainCursor, at int64) {
		t.Helper()
		b.ResetFor(g.Connection, false)
		b.Append(drain.Record{At: at, Level: "info", Text: "line", Service: "api", Host: "web-2"})
		if !x.deliver(t.Context(), cur, b, []batched{{Position: logs.Position{Identity: drain.Identity{Time: at}}, at: at}}, 0, 1, true) {
			t.Fatal("not delivered")
		}
	}
	send(gone, 100)
	// The written source's container is gone before the reset is seen.
	if err := x.inventory(nil, drainInventory{live: map[string]bool{"stays": true}, archived: map[string]bool{}}); err != nil {
		t.Fatal(err)
	}
	for at := int64(200); at < 5000; at += 100 {
		send(stays, at)
		var restored drainCheckpoint
		if err := restored.load(x.path, g, "srv_one"); err != nil {
			t.Fatal(err)
		}
		gaps := uint64(0)
		for _, c := range restored.Sources {
			gaps += c.Counts.GetGaps()
		}
		if gaps == 1 {
			return
		}
		if accepted.Load() > 1 {
			t.Fatalf("the drop was seen, and %d gaps were saved", gaps)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the drop was never seen")
}

// R3: a refused batch's halves are checked against Datadog's point limits
// too: a minute that ages past an hour while the refusal is split goes in
// neither half, and counts as TOO_OLD.
func TestDrainDatadogSplitHalvesExpire(t *testing.T) {
	d, _, g := exportFixture(t)
	g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}
	g.Spec.Sources = []string{drain.SourceHostMetrics}
	clock := time.Now()
	var series atomic.Int32
	sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if series.Add(1) == 1 {
			// Refused whole, and an hour passes before the halves go.
			clock = clock.Add(time.Hour)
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
	at := drain.MinuteOf(clock.Add(-30 * time.Minute))
	minute := &drain.Minute{At: at}
	if !b.ResetMetrics(drain.FormatDatadog) {
		t.Fatal("no room")
	}
	for i := range 2 {
		points := []otlp.Point{{Series: &otlp.Series{Name: "system.uptime", Unit: "s"}, Value: float64(i), Max: float64(i)}}
		minute.Groups = append(minute.Groups, drain.Group{Points: points})
		if !b.AppendGroup(at, [][2]string{{"host.name", "web-2"}}, points, 2) {
			t.Fatal("refused")
		}
		m.refs = append(m.refs, metricGroup{minute: at, group: i, source: drain.SourceHostMetrics, weight: 2})
	}
	m.buf.Minutes = []*drain.Minute{minute}
	done, ok := m.deliver(t.Context(), 0, 2, true)
	if !ok || done != 2 {
		t.Fatal(done, ok)
	}
	if n := series.Load(); n != 1 || m.p.TooOld[drain.SourceHostMetrics] != 4 || m.p.Sent[drain.SourceHostMetrics] != 0 {
		t.Fatalf("%d requests, too old %v, sent %v", n, m.p.TooOld, m.p.Sent)
	}
}

// A batched record, with its own time and its passed lines' counts, fits
// what WorkerBytes reserves for each record's place in the batch.
func TestDrainBatchedRecordFitsItsReservation(t *testing.T) {
	if size, room := unsafe.Sizeof(batched{}), uintptr(drain.WorkerBytes-drain.TLSBytes)/drain.MaxRecords; size > room {
		t.Fatalf("%d bytes a record, %d reserved", size, room)
	}
}
