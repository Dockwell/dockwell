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
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// An agent from before slice 3 reads the grants of the grant file it knows,
// which hold none of Datadog's, syslog's or JSON lines': it would send those
// as OTLP.
func TestDrainSliceTwoAgentReadsOnlyWhatItCanSend(t *testing.T) {
	d, _, logsGrant := exportFixture(t)
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	metrics := logsGrant
	metrics.ID = "drn_metrics"
	metrics.Spec = &r.DrainSpec{Sources: []string{drain.SourceContainerMetrics}, Allow: logsGrant.Spec.GetAllow()}
	metrics.Connection = &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com/v1/logs"}}
	dd := logsGrant
	dd.ID = "drn_datadog"
	dd.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "k"}}
	sys := logsGrant
	sys.ID = "drn_syslog"
	sys.Connection = &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: "logs.example.com", Port: 6514}}
	snap := drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{dd, logsGrant, metrics, sys}}
	if err := d.saveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	// What slice 2's newDrains reads.
	var slice2 struct {
		Grants, More []drain.Grant
	}
	if err := d.store.OpenLocal(d.path("grant"), "grant", d.server, &slice2); err != nil || len(slice2.Grants) != 1 || slice2.Grants[0].ID != logsGrant.ID || len(slice2.More) != 1 || slice2.More[0].ID != metrics.ID {
		t.Fatal(err, slice2)
	}
	var now drainSnapshot
	if err := d.loadSnapshot(&now); err != nil || len(now.Grants) != 4 || len(now.More)+len(now.Third) != 0 {
		t.Fatal(err, len(now.Grants))
	}
}

// Datadog takes lines up to 18 hours old: an older one is dropped as
// TOO_OLD and counted before anything is sent.
func TestDrainDatadogLinesPastItsTimeLimit(t *testing.T) {
	d, eng, g := exportFixture(t)
	g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "k"}}
	d.api = map[string]bool{}
	labels := map[string]string{docker.LabelService: "api", docker.LabelProject: docker.Project("env_shop"), docker.LabelNumber: "1"}
	c := eng.AddContainer(docker.Container{Name: "/api", Config: docker.Config{Labels: labels}})
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.bind(ctx, container.Target{Scope: "env_shop", Service: "api"}, c.ID, "test", nil); err != nil {
		t.Fatal(err)
	}
	eng.PrintAt("api", time.Now().Add(-19*time.Hour), docker.Stdout, "old")
	eng.PrintAt("api", time.Now().Add(-17*time.Hour), docker.Stdout, "recent enough")
	eng.PrintAt("api", time.Now(), docker.Stdout, "now")
	x := exportRun{d: d, g: g}
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	batch := drain.NewBatch(&d.memory, false)
	defer batch.Close()
	batch.ResetFor(g.Connection, false)
	live, _, err := d.sources(ctx, g.Spec, &drainInventory{})
	if err != nil || len(live) != 1 {
		t.Fatal(err, len(live))
	}
	var positions []batched
	x.collect(ctx, live[0], cur, "", 1<<20, batch, &positions)
	if cur.Counts.GetTooOld() != 1 || batch.Len() != 2 || cur.Counts.GetSent() != 0 {
		t.Fatal("too old", cur.Counts, batch.Len())
	}
}

// datadogSink records the series requests a Datadog drain makes, as Datadog
// would take them, and answers 202.
type datadogSink struct {
	srv    *httptest.Server
	mu     sync.Mutex
	series []map[string]any
}

func newDatadogSink(t *testing.T) *datadogSink {
	t.Helper()
	s := &datadogSink{}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/v2/series" || req.Header.Get("DD-API-KEY") != "the-key" {
			t.Errorf("request to %s", req.URL)
		}
		z, err := gzip.NewReader(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var body struct {
			Series []map[string]any `json:"series"`
		}
		if err := json.NewDecoder(z).Decode(&body); err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		s.series = append(s.series, body.Series...)
		s.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"errors":[]}`)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// client sends every request to the sink, as it would go to Datadog.
func (s *datadogSink) client() *http.Client {
	c := s.srv.Client()
	base := c.Transport
	u, _ := url.Parse(s.srv.URL)
	c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.URL.Host = u.Host
		return base.RoundTrip(req)
	})
	return c
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Datadog takes points up to an hour old: a minute older is dropped as
// TOO_OLD, counted, and never sent; a fresh one goes as gauges and counts.
func TestDrainDatadogMinutesPastItsTimeLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		ago  time.Duration
		sent bool
	}{{"old", 3 * time.Hour, false}, {"fresh", 5 * time.Minute, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, id := newMetricsStand(t, drain.SourceContainerMetrics, drain.SourceHostMetrics)
			sink := newDatadogSink(t)
			s.g.Connection = &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "the-key"}}
			s.usage = []*v.ContainerUsage{{ContainerId: id, CpuPercent: 50, MemoryBytes: 100, MemoryLimitBytes: 200}}
			s.base = time.Now().Add(-tc.ago).Truncate(time.Minute)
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
			for i := range 7 {
				s.at(t, s.base.Add(time.Duration(i)*10*time.Second))
			}
			if !tc.sent {
				s.waitState(t, func(m *v.DrainMetrics) bool { return m.GetTooOld() > 0 })
				sink.mu.Lock()
				defer sink.mu.Unlock()
				if len(sink.series) != 0 || s.state().GetSent() != 0 {
					t.Fatal("a minute past the limit was sent", len(sink.series))
				}
				return
			}
			s.waitState(t, func(m *v.DrainMetrics) bool { return m.GetSent() > 0 })
			sink.mu.Lock()
			defer sink.mu.Unlock()
			types := map[string]float64{}
			for _, series := range sink.series {
				types[series["metric"].(string)] = series["type"].(float64)
			}
			if types["container.cpu.usage"] != 3 || types["container.cpu.usage.max"] != 3 || types["system.network.io"] != 1 || s.state().GetTooOld() != 0 {
				t.Fatal(types)
			}
		})
	}
}

// A syslog connection that drops after a batch was written counts that
// batch as GAP_UNKNOWN, with its times: no receipt says it arrived.
func TestDrainSyslogDropCountsAGap(t *testing.T) {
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
			n := accepted.Add(1)
			go func() {
				defer c.Close()
				rd := bufio.NewReader(c)
				for {
					size, err := rd.ReadString(' ')
					if err != nil {
						return
					}
					m, _ := strconv.Atoi(strings.TrimSpace(size))
					if _, err := io.CopyN(io.Discard, rd, int64(m)); err != nil {
						return
					}
					if n == 1 {
						// The first connection drops after its first record.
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
	cur := &drainCursor{Service: "svc_api", Counts: &v.DrainCounts{}}
	x.p.Sources["c1"] = cur
	b := drain.NewBatch(&d.memory, false)
	defer b.Close()
	send := func(times ...int64) {
		t.Helper()
		b.ResetFor(g.Connection, false)
		var positions []batched
		for _, at := range times {
			b.Append(drain.Record{At: at, Level: "info", Text: "line", Service: "api", Host: "web-2"})
			positions = append(positions, batched{Position: logs.Position{Identity: drain.Identity{Time: at}}, at: at})
		}
		if !x.deliver(t.Context(), cur, b, positions, 0, len(times), true) {
			t.Fatal("not delivered")
		}
	}
	send(100, 200)
	// The receiver has dropped the connection: the next batch's write
	// finds it, once the reset arrives, and goes again on a new one.
	deadline := time.Now().Add(5 * time.Second)
	for cur.Counts.GetGaps() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no gap counted", cur.Counts)
		}
		send(300)
	}
	if cur.Counts.GetGapStart() == 0 || cur.Counts.GetGapEnd() < cur.Counts.GetGapStart() || cur.Counts.GetGapEnd() > 300 || accepted.Load() < 2 {
		t.Fatal(cur.Counts, accepted.Load())
	}
}
