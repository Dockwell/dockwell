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

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/drain"
)

// H1: Datadog's 18-hour limit is checked before every attempt, not only as a
// batch is collected: a line that ages past it while a retry waits is
// dropped and counted as TOO_OLD, and the rest are sent.
func TestDrainDatadogLinesExpireDuringARetry(t *testing.T) {
	d, _, g := exportFixture(t)
	var (
		mu    sync.Mutex
		posts [][]map[string]any
	)
	var calls atomic.Int32
	sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		z, _ := gzip.NewReader(req.Body)
		var lines []map[string]any
		_ = json.NewDecoder(z).Decode(&lines)
		mu.Lock()
		posts = append(posts, lines)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer sink.Close()
	g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}
	client := (&datadogSink{srv: sink}).client()
	x := exportRun{d: d, g: g, path: filepath.Join(d.dir, "checkpoint"), sender: drain.Sender{Spec: g.Connection, Client: client, Zip: &d.zip}}
	if err := x.p.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources["c1"] = cur
	b := drain.NewBatch(&d.memory, false)
	defer b.Close()
	b.ResetFor(g.Connection, false)
	now := time.Now()
	frozen(&x, now)
	// The first ages past 18 hours during the wait; the others don't.
	times := []int64{now.Add(-drain.DatadogLogAge + 400*time.Millisecond).UnixNano(), now.Add(-time.Hour).UnixNano(), now.UnixNano()}
	var positions []batched
	for i, at := range times {
		b.Append(drain.Record{At: at, Level: "info", Text: "line " + strconv.Itoa(i), Service: "api", Host: "web-2"})
		positions = append(positions, batched{Position: logs.Position{Identity: drain.Identity{Time: at}}, at: at})
	}
	if !x.deliver(t.Context(), cur, b, positions, 0, len(times), true) {
		t.Fatal("not delivered")
	}
	mu.Lock()
	defer mu.Unlock()
	if cur.Counts.GetTooOld() != 1 || cur.Counts.GetSent() != 2 || len(posts) != 1 || len(posts[0]) != 2 || posts[0][0]["message"] != "line 1" {
		t.Fatal(cur.Counts, posts)
	}
	if cur.Position.Time != times[2] {
		t.Fatal("the position didn't move past the batch", cur.Position)
	}
}

// H2: a syslog gap is saved as soon as it's seen, with the batch that saw it
// still unsent, so a stop during the retry that follows keeps both.
func TestDrainSyslogGapSurvivesAStop(t *testing.T) {
	d, _, g := exportFixture(t)
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	cert := srv.TLS.Certificates[0]
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	srv.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	// One connection, which drops after its first record; then nothing
	// listens, so the batch after the drop waits in its retry.
	go func() {
		c, err := ln.Accept()
		_ = ln.Close()
		if err != nil {
			return
		}
		defer c.Close()
		rd := bufio.NewReader(c)
		size, err := rd.ReadString(' ')
		if err != nil {
			return
		}
		n, _ := strconv.Atoi(strings.TrimSpace(size))
		_, _ = io.CopyN(io.Discard, rd, int64(n))
		if tc, ok := c.(*tls.Conn).NetConn().(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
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
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources["c1"] = cur
	b := drain.NewBatch(&d.memory, false)
	defer b.Close()
	sent := int64(0)
	for at := int64(100); at < 10_000; at += 100 {
		b.ResetFor(g.Connection, false)
		b.Append(drain.Record{At: at, Level: "info", Text: "line", Service: "api", Host: "web-2"})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		ok := x.deliver(ctx, cur, b, []batched{{Position: logs.Position{Identity: drain.Identity{Time: at}}, at: at}}, 0, 1, true)
		cancel()
		if !ok {
			// Stopped in the retry after the drop.
			break
		}
		sent = at
	}
	if sent == 0 {
		t.Fatal("nothing was sent before the drop")
	}
	var restored drainCheckpoint
	if err := restored.load(x.path, g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	got := restored.Sources["c1"]
	if got == nil || got.Counts.GetGaps() != 1 || got.Position.Time != sent || got.Counts.GetGapEnd() > sent {
		t.Fatalf("restored %v, sent through %d", got, sent)
	}
}

// M1: a group with no room in an empty batch is left out of its minute, and
// the minute says it's short, as slice 2's are, rather than "sending".
func TestDrainDatadogGroupLeftOutIsShort(t *testing.T) {
	s, id := newMetricsStand(t, drain.SourceContainerMetrics)
	sink := newDatadogSink(t)
	s.g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}
	// A service whose name alone is past a batch.
	s.g.Spec.Allow[0].ServiceName = strings.Repeat("a", drain.MaxPayload)
	s.usage = []*v.ContainerUsage{{ContainerId: id, CpuPercent: 50, MemoryBytes: 100, MemoryLimitBytes: 200}}
	s.base = time.Now().Add(-5 * time.Minute).Truncate(time.Minute)
	b := drain.NewBatch(&s.d.memory, false)
	var lock sync.Mutex
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		cancel()
		<-done
		b.Close()
	}()
	go func() {
		defer close(done)
		sender := drain.Sender{Spec: s.g.Connection, Client: sink.client(), Zip: &s.d.zip}
		s.d.exportMetrics(ctx, s.g, &sender, b, &lock, s.base.Add(-time.Hour).UnixNano(), cancel)
	}()
	for s.loop.Readers() == 0 {
		time.Sleep(time.Millisecond)
	}
	// Samples go on until the minute that lost its group is settled; each
	// sample publishes the state it left.
	// Sending runs beside the samples, so each sample waits a little for it.
	for i := range 30 {
		s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
		for range 20 {
			if st := s.state(); st.GetRejected() > 0 && st.GetCode() == "limit" {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Fatal("a minute that lost a group read as", s.state())
}

// The lead's decision: a panic in a connection check fails that check, and
// leaves the agent running.
func TestDrainCheckPanicFailsTheCheck(t *testing.T) {
	d, _, _ := exportFixture(t)
	defer func(was func(*drainManager, context.Context, *r.ConnectionSpec, bool, bool) *a.DrainCheckResult) {
		drainProbe = was
	}(drainProbe)
	drainProbe = func(*drainManager, context.Context, *r.ConnectionSpec, bool, bool) *a.DrainCheckResult {
		var batch *drain.Batch
		batch.Append(drain.Record{Text: "a panicking encoder"})
		return &a.DrainCheckResult{Passed: true}
	}
	res := d.safeProbe(t.Context(), &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}, false, false)
	if res.GetPassed() || res.GetCode() != "internal" {
		t.Fatal(res)
	}
}
