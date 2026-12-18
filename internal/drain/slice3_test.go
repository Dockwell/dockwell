// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/drain/datadog"
	"github.com/dockwell/dockwell/internal/drain/otlp"
	"github.com/dockwell/dockwell/internal/drain/syslog"
)

// Each row of ADR 0141 section 5's table for the kinds slice 3 adds.
func TestSliceThreeAcknowledgement(t *testing.T) {
	type row struct {
		f              Format
		metrics        bool
		status         int
		body           string
		sent, rejected int
		retry, auth    bool
	}
	for _, c := range []row{
		// Datadog logs: 202, and nothing else, is accepted.
		{f: FormatDatadog, status: 202, sent: 4},
		{f: FormatDatadog, status: 200, retry: true},
		{f: FormatDatadog, status: 408, retry: true},
		{f: FormatDatadog, status: 429, retry: true},
		{f: FormatDatadog, status: 500, retry: true},
		{f: FormatDatadog, status: 503, retry: true},
		{f: FormatDatadog, status: 400, rejected: 4},
		{f: FormatDatadog, status: 413, rejected: 4},
		{f: FormatDatadog, status: 401, auth: true},
		{f: FormatDatadog, status: 403, auth: true},
		{f: FormatDatadog, status: 0, retry: true},
		// Datadog metrics: 202 with no errors, or each named series refused.
		{f: FormatDatadog, metrics: true, status: 202, body: `{"errors":[]}`, sent: 4},
		{f: FormatDatadog, metrics: true, status: 202, body: ``, sent: 4},
		{f: FormatDatadog, metrics: true, status: 202, body: `{"errors":["Invalid metric name: a.b","point too old for \"c, d]\""]}`, sent: 2, rejected: 2},
		{f: FormatDatadog, metrics: true, status: 202, body: `{"errors":["x","y","z","w","v","u"]}`, sent: 0, rejected: 4},
		{f: FormatDatadog, metrics: true, status: 429, retry: true},
		{f: FormatDatadog, metrics: true, status: 413, rejected: 4},
		// JSON lines: any 2xx; 408, 429 and 5xx again; any other 4xx stops.
		{f: FormatJSONL, status: 200, sent: 4},
		{f: FormatJSONL, status: 204, sent: 4},
		{f: FormatJSONL, status: 408, retry: true},
		{f: FormatJSONL, status: 429, retry: true},
		{f: FormatJSONL, status: 502, retry: true},
		{f: FormatJSONL, status: 404, rejected: 4},
		{f: FormatJSONL, status: 422, rejected: 4},
		{f: FormatJSONL, status: 401, auth: true},
		{f: FormatJSONL, status: 302, retry: true},
	} {
		got := Ack(c.f, c.metrics, c.status, 4, []byte(c.body))
		if got.Sent != c.sent || got.Rejected != c.rejected || got.Retry != c.retry || got.Auth != c.auth {
			t.Errorf("format %d metrics %t status %d %q: %+v", c.f, c.metrics, c.status, c.body, got)
		}
		if strings.Contains(got.Code, "metric") || strings.Contains(got.Code, "point") {
			t.Errorf("provider text kept: %q", got.Code)
		}
	}
}

// Datadog's errors are counted in place, never past the batch, and a
// receipt cut at 16 KiB counts what it holds.
func TestDatadogErrorsCounted(t *testing.T) {
	for body, want := range map[string]int{
		`{"errors":[]}`:                 0,
		`{"errors": [ "a" ]}`:           1,
		`{"errors":["a,b","c]","d\\"]}`: 3,
		`{"errors":[{"x":[1,2]},"y"]}`:  2,
		`{"other":["a"]}`:               0,
		`{"errors":["a","b`:             2,
		`{"errors":null}`:               0,
	} {
		if got := datadog.Errors([]byte(body), 100); got != want {
			t.Errorf("%s: %d, want %d", body, got, want)
		}
	}
	long := `{"errors":[` + strings.Repeat(`"e",`, 10000) + `"e"]}`
	if got := datadog.Errors([]byte(long[:responseBytes]), 7); got != 7 {
		t.Fatalf("not bounded by the batch: %d", got)
	}
}

// A log record as Datadog's documentation sends one to /api/v2/logs:
//
//	[{"ddsource":"nginx","ddtags":"env:staging,version:5.1","hostname":"i-012345678",
//	  "message":"2019-11-19T14:37:58,995 INFO [process.name][20081] Hello World","service":"payment"}]
func TestDatadogLogMatchesTheDocumentedRequest(t *testing.T) {
	documented := `[{"ddsource":"nginx","ddtags":"env:staging,version:5.1","hostname":"i-012345678","message":"2019-11-19T14:37:58,995 INFO [process.name][20081] Hello World","service":"payment"}]`
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	b.Reset(FormatDatadog, false)
	for i, level := range []string{"warn", "fatal"} {
		if !b.Append(Record{At: 1_574_174_278_995_000_000 + int64(i), Level: level, Text: "Hello \"World\"\n", Service: "payment", Host: "i-012345678", Project: "shop,eu", Environment: "production", Replica: "abc", UID: "uid", Stream: "stdout", Container: "c1", Revision: "7"}) {
			t.Fatal("refused")
		}
	}
	open, closing := b.frame()
	body := open + string(b.raw) + closing
	var want, got []map[string]any
	if err := json.Unmarshal([]byte(documented), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || len(got) != 2 {
		t.Fatal(err, body)
	}
	for k, v := range want[0] {
		if reflect.TypeOf(got[0][k]) != reflect.TypeOf(v) {
			t.Errorf("%s is %T, want %T as documented", k, got[0][k], v)
		}
	}
	if got[0]["ddsource"] != "dockwell" || got[0]["status"] != "warning" || got[1]["status"] != "critical" || got[0]["message"] != "Hello \"World\"\n" || got[0]["timestamp"] != float64(1_574_174_278_995) {
		t.Fatal(got[0])
	}
	if got[0]["ddtags"] != "project:shop_eu,environment:production,replica:abc,source:container" || got[0]["container.id"] != "c1" || got[0]["log.record.uid"] != "uid" {
		t.Fatal(got[0])
	}
	// Sending from the second record starts past the separator.
	var sent []byte
	s := datadogSender(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/v2/logs" || req.Header.Get("DD-API-KEY") != "the-key" || req.Header.Get("Content-Encoding") != "gzip" {
			t.Errorf("request %s %v", req.URL, req.Header)
		}
		z, _ := gzip.NewReader(req.Body)
		sent, _ = io.ReadAll(z)
		w.WriteHeader(http.StatusAccepted)
	})
	if res := s.Send(t.Context(), b, 1, 2, 0); res.Sent != 1 {
		t.Fatal(res)
	}
	var tail []map[string]any
	if err := json.Unmarshal(sent, &tail); err != nil || len(tail) != 1 || tail[0]["status"] != "critical" {
		t.Fatal(err, string(sent))
	}
}

// datadogSender is a sender whose Datadog requests reach handler.
func datadogSender(t *testing.T, handler http.HandlerFunc) *Sender {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	return &Sender{Spec: &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.eu", ApiKey: "the-key"}}, Client: redirect(srv), Zip: &Compressor{}, Memory: &Memory{}}
}

// redirect is a client that sends every request to srv, as it would go to
// the provider's host.
func redirect(srv *httptest.Server) *http.Client {
	c := srv.Client()
	base := c.Transport
	u, _ := url.Parse(srv.URL)
	c.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.URL.Host = u.Host
		return base.RoundTrip(req)
	})
	return c
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A series as Datadog's documentation sends one to /api/v2/series:
//
//	{"series":[{"metric":"system.load.1","type":0,"points":[{"timestamp":1636629071,"value":0.7}],
//	  "resources":[{"name":"dummyhost","type":"host"}]}]}
//
// A gauge goes as type 3, twice, its average and its high as .max; a sum as
// a count, type 1, of the minute's increase, with interval 60.
func TestDatadogSeriesMatchTheDocumentedRequest(t *testing.T) {
	documented := `{"series":[{"metric":"system.load.1","type":0,"points":[{"timestamp":1636629071,"value":0.7}],"resources":[{"name":"dummyhost","type":"host"}]}]}`
	var f Folder
	t0 := time.Unix(1_800_000_000, 0)
	for i, rx := range []uint64{100, 160, 400} {
		f.Add(Sample{
			Wall: t0.Add(time.Duration(i) * 20 * time.Second), Mono: time.Duration(i) * 20 * time.Second, Every: 20 * time.Second,
			Host: testHost(rx),
		})
	}
	f.Add(Sample{Wall: t0.Add(60 * time.Second), Mono: 60 * time.Second, Every: 20 * time.Second, Host: testHost(400)})
	f.Add(Sample{Wall: t0.Add(80 * time.Second), Mono: 80 * time.Second, Every: 20 * time.Second, Host: testHost(1000)})
	f.Add(Sample{Wall: t0.Add(100 * time.Second), Mono: 100 * time.Second, Every: 20 * time.Second, Host: testHost(1000)})
	m := f.Add(Sample{Wall: t0.Add(120 * time.Second), Mono: 120 * time.Second, Every: 20 * time.Second, Host: testHost(1100)})
	if m == nil {
		t.Fatal("no minute")
	}
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	if !b.ResetMetrics(FormatDatadog) {
		t.Fatal("no room")
	}
	for i, g := range m.Groups {
		if !b.AppendGroup(m.At, Host{Name: "web-2", ID: "srv_1"}.Attributes(g.Resource), g.Points, m.Points(i, i+1)) {
			t.Fatal("refused")
		}
	}
	open, closing := b.frame()
	var want, got struct {
		Series []map[string]any `json:"series"`
	}
	_ = json.Unmarshal([]byte(documented), &want)
	if err := json.Unmarshal([]byte(open+string(b.raw)+closing), &got); err != nil {
		t.Fatal(err, string(b.raw))
	}
	for _, s := range got.Series {
		for k, v := range want.Series[0] {
			if reflect.TypeOf(s[k]) != reflect.TypeOf(v) {
				t.Errorf("%s is %T, want %T as documented", k, s[k], v)
			}
		}
	}
	byName := map[string][]map[string]any{}
	for _, s := range got.Series {
		byName[s["metric"].(string)] = append(byName[s["metric"].(string)], s)
	}
	cpu, high := byName["system.cpu.utilization"], byName["system.cpu.utilization.max"]
	if len(cpu) != 1 || len(high) != 1 || cpu[0]["type"] != float64(3) || high[0]["type"] != float64(3) {
		t.Fatal("gauge and its high", cpu, high)
	}
	if res := cpu[0]["resources"].([]any)[0].(map[string]any); res["name"] != "web-2" || res["type"] != "host" {
		t.Fatal(res)
	}
	tags := cpu[0]["tags"].([]any)
	if !slices.Contains(tags, any("host.id:srv_1")) || slices.ContainsFunc(tags, func(v any) bool { return strings.HasPrefix(v.(string), "host.name") }) {
		t.Fatal(tags)
	}
	var rx map[string]any
	for _, s := range byName["system.network.io"] {
		if slices.Contains(s["tags"].([]any), any("network.io.direction:receive")) {
			rx = s
		}
	}
	// The minute from 60 s to 120 s read 400, then 1000, after the last
	// minute's 400: an increase of 600.
	point := rx["points"].([]any)[0].(map[string]any)
	if rx["type"] != float64(1) || rx["interval"] != float64(60) || point["value"] != float64(600) || point["timestamp"] != float64(m.At+60) {
		t.Fatal("count", rx)
	}
	if len(byName["system.network.io.max"]) != 0 {
		t.Fatal("a count has no high")
	}
	if n := len(got.Series); n != m.Points(0, len(m.Groups)) {
		t.Fatalf("%d series, the minute counts %d points", n, m.Points(0, len(m.Groups)))
	}
}

// testHost is a server's sample with one interface's counters at rx, and an
// uptime that grows with them, so they're never read as a reboot.
func testHost(rx uint64) *v.ServerStats {
	return &v.ServerStats{CpuPercent: 10, MemoryTotalBytes: 100, MemoryUsedBytes: 50, Uptime: durationpb.New(time.Hour + time.Duration(rx)*time.Millisecond), NetworkIo: []*v.NetworkIOStats{{Interface: "eth0", RxBytes: rx, TxBytes: rx}}}
}

// A counter's first minute counts its increase from its first sample, and
// a reset its value since.
func TestSumIncreaseAcrossAReset(t *testing.T) {
	var f Folder
	t0 := time.Unix(1_800_000_000, 0)
	var minutes []*Minute
	for i, rx := range []uint64{500, 700, 900, 50, 80, 130, 140} {
		if m := f.Add(Sample{Wall: t0.Add(time.Duration(i) * 30 * time.Second), Mono: time.Duration(i) * 30 * time.Second, Every: 30 * time.Second, Host: testHost(rx)}); m != nil {
			minutes = append(minutes, m)
		}
	}
	var got []float64
	for _, m := range minutes {
		for _, p := range m.Groups[0].Points {
			if p.Name == "system.network.io" && p.Attributes[1][1] == "receive" {
				got = append(got, p.Max)
			}
		}
	}
	// 500 then 700; 900 then 50 (a reset: 50 since); 80 then 130.
	if !slices.Equal(got, []float64{200, 50, 80}) {
		t.Fatal(got)
	}
}

// RFC 5424's example 3, as RFC 5425 frames it:
//
//	<165>1 2003-10-11T22:14:15.003Z mymachine.example.com evntslog - ID47
//	  [exampleSDID@32473 iut="3" eventSource="Application" eventID="1011"] An application event log entry...
func TestSyslogMatchesTheRFC(t *testing.T) {
	documented := `<165>1 2003-10-11T22:14:15.003Z mymachine.example.com evntslog - ID47 [exampleSDID@32473 iut="3" eventSource="Application" eventID="1011"] An application event log entry...`
	at := time.Date(2003, 10, 11, 22, 14, 15, 3e6, time.UTC).UnixNano()
	frame, cut := syslog.Append(nil, &syslog.Record{At: at, Level: "warn", Host: "mymachine.example.com", App: "evntslog", Source: "container", Project: `shop"]\`, Environment: "production", Replica: "1"}, "An application event log entry...")
	if cut {
		t.Fatal("cut")
	}
	size, msg, ok := strings.Cut(string(frame), " ")
	if n, err := strconv.Atoi(size); !ok || err != nil || n != len(msg) {
		t.Fatalf("framing %q", frame)
	}
	want := strings.Fields(documented)
	fields := strings.Fields(msg)
	// PRI: user-level (1) and warning (4); version 1.
	if fields[0] != "<12>1" || fields[1] != "2003-10-11T22:14:15.003000Z" || fields[2] != want[2] || fields[3] != want[3] || fields[4] != "-" || fields[5] != "container" {
		t.Fatal(fields[:6], want[:6])
	}
	if !strings.Contains(msg, `[dockwell@32473 project="shop\"\]\\" environment="production" replica="1"] An application event log entry...`) {
		t.Fatal(msg)
	}
	// The 8,192-octet cut, on a character boundary.
	long := strings.Repeat("界", 4000)
	frame, cut = syslog.Append(nil, &syslog.Record{At: at, Host: "web-2", App: strings.Repeat("a", 100)}, long)
	size, msg, _ = strings.Cut(string(frame), " ")
	if n, _ := strconv.Atoi(size); !cut || n != len(msg) || n > syslog.MaxMessage || n < syslog.MaxMessage-3 || !strings.HasSuffix(msg, "界") {
		t.Fatal("cut", n, cut)
	}
	if strings.Contains(msg, strings.Repeat("a", 49)) {
		t.Fatal("APP-NAME past 48")
	}
}

// A TLS syslog receiver that drops the connection mid-batch: the batch is
// sent again on a new connection, and what went out before it is unknown.
func TestSyslogOverTLSDropsMidBatch(t *testing.T) {
	ca, cert := testCA(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var (
		mu       sync.Mutex
		received []string
		conns    int
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns++
			first := conns == 1
			mu.Unlock()
			go func() {
				defer c.Close()
				rd := bufio.NewReader(c)
				for {
					size, err := rd.ReadString(' ')
					if err != nil {
						return
					}
					n, _ := strconv.Atoi(strings.TrimSpace(size))
					msg := make([]byte, n)
					if _, err := io.ReadFull(rd, msg); err != nil {
						return
					}
					mu.Lock()
					received = append(received, string(msg))
					got := len(received)
					mu.Unlock()
					if first && got == 3 {
						// Drop the connection mid-batch, with a reset.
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
	spec := &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: host, Port: uint32(p), Ca: ca}}
	s := &Sender{Spec: spec, Dial: (&net.Dialer{}).DialContext}
	defer s.Close()
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	batch := func(names ...string) {
		b.ResetFor(spec, false)
		for _, n := range names {
			if !b.Append(Record{At: time.Now().UnixNano(), Level: "info", Text: n, Service: "api", Host: "web-2"}) {
				t.Fatal("refused")
			}
		}
	}
	batch("one", "two")
	if res := s.Send(t.Context(), b, 0, 2, 0); res.Sent != 2 || res.Unknown {
		t.Fatal(res)
	}
	batch("three", "four")
	var res Result
	for range 200 {
		res = s.Send(t.Context(), b, 0, 2, 0)
		if res.Retry {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !res.Retry || !res.Unknown || res.Sent != 0 {
		t.Fatal("drop not seen", res)
	}
	if res = s.Send(t.Context(), b, 0, 2, 0); res.Sent != 2 || res.Unknown {
		t.Fatal("not sent again on a new connection", res)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := slices.Clone(received)
		mu.Unlock()
		if len(got) >= 5 && strings.HasSuffix(got[len(got)-1], " four") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Without the connection's own CA, the public roots refuse the receiver.
	other := &Sender{Spec: &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: host, Port: uint32(p)}}, Dial: (&net.Dialer{}).DialContext}
	defer other.Close()
	if res := other.Send(t.Context(), b, 0, 2, 0); res.Sent != 0 || !res.Retry {
		t.Fatal("an untrusted receiver took records", res)
	}
}

// A receiver that never completes TLS holds the connection no longer than
// HandshakeTimeout.
func TestSyslogHandshakeIsBounded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// Hold each connection open, never answering, until the test ends.
	held := make(chan net.Conn, 16)
	accepting := make(chan struct{})
	defer func() {
		_ = ln.Close()
		<-accepting
		close(held)
		for c := range held {
			_ = c.Close()
		}
	}()
	go func() {
		defer close(accepting)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case held <- c:
			default:
				_ = c.Close()
			}
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	s := &Sender{Spec: &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: host, Port: uint32(p)}}, Dial: (&net.Dialer{}).DialContext}
	defer func(was time.Duration) { handshakeLimit = was }(handshakeLimit)
	handshakeLimit = 200 * time.Millisecond
	start := time.Now()
	if err := s.open(t.Context()); err == nil {
		t.Fatal("handshake passed")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

func testCA(t *testing.T) (string, tls.Certificate) {
	t.Helper()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	cert := srv.TLS.Certificates[0]
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})), cert
}

// A JSON lines body is signed exactly as docs/webhooks.md says, and each
// line is the schema docs/drains.md gives.
func TestJSONLinesSignedAsWebhooks(t *testing.T) {
	const secret = "s3cret"
	var (
		body   []byte
		header http.Header
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ = io.ReadAll(req.Body)
		header = req.Header.Clone()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	spec := &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Url: srv.URL + "/ingest", Header: "Authorization", Value: "Bearer tok", Secret: secret}}
	s := &Sender{Spec: spec, Client: srv.Client(), Zip: &Compressor{}, Memory: &Memory{}}
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	b.ResetFor(spec, false)
	for _, text := range []string{"one", "two\n\"quoted\""} {
		b.Append(Record{At: 1_800_000_000_123_456_789, Level: "error", Text: text, Service: "api", Project: "shop", Host: "web-2", UID: "u", Stream: "stderr"})
	}
	if res := s.Send(t.Context(), b, 0, 2, 0); res.Sent != 2 {
		t.Fatal(res)
	}
	if header.Get("Authorization") != "Bearer tok" || header.Get("Content-Encoding") != "" || header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatal(header)
	}
	// As docs/webhooks.md checks it.
	var ts, v1 string
	for _, part := range strings.Split(header.Get("Dockwell-Signature"), ",") {
		k, value, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts = value
		case "v1":
			v1 = value
		}
	}
	sent, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(sent, 0)).Abs() > 5*time.Minute {
		t.Fatal("t", ts)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	want, _ := hex.DecodeString(v1)
	if !hmac.Equal(mac.Sum(nil), want) {
		t.Fatal("signature")
	}
	lines := bytes.Split(bytes.TrimSuffix(body, []byte("\n")), []byte("\n"))
	if len(lines) != 2 {
		t.Fatal(string(body))
	}
	var rec struct {
		Type, Time, Level, Body string
		Resource, Attributes    map[string]string
	}
	if err := json.Unmarshal(lines[1], &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Type != "log" || rec.Time != "2027-01-15T08:00:00.123456789Z" || rec.Level != "error" || rec.Body != "two\n\"quoted\"" || rec.Resource["service.name"] != "api" || rec.Attributes["log.iostream"] != "stderr" {
		t.Fatal(rec)
	}
	// Metrics: a gauge's average and high on one line, a counter's value
	// and start.
	if !b.ResetMetrics(FormatJSONL) {
		t.Fatal("no room")
	}
	points := []otlp.Point{
		{Series: &otlp.Series{Name: "container.memory.usage", Unit: "By"}, Value: 10, Max: 12},
		{Series: &otlp.Series{Name: "system.network.io", Unit: "By", Sum: true, Attributes: [][2]string{{"network.io.direction", "receive"}}}, Value: 99, Max: 4, Start: 1_800_000_000_000_000_000},
	}
	if !b.AppendGroup(1_800_000_000, [][2]string{{"host.name", "web-2"}}, points, 3) {
		t.Fatal("refused")
	}
	if res := s.Send(t.Context(), b, 0, 1, 0); res.Sent != 3 {
		t.Fatal(res)
	}
	var lines2 []map[string]any
	for _, l := range bytes.Split(bytes.TrimSuffix(body, []byte("\n")), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(l, &m); err != nil {
			t.Fatal(err)
		}
		lines2 = append(lines2, m)
	}
	sort.Slice(lines2, func(i, j int) bool { return lines2[i]["name"].(string) < lines2[j]["name"].(string) })
	if g := lines2[0]; g["kind"] != "gauge" || g["avg"] != float64(10) || g["max"] != float64(12) || g["time"] != "2027-01-15T08:01:00Z" {
		t.Fatal(g)
	}
	if c := lines2[1]; c["kind"] != "counter" || c["value"] != float64(99) || c["start"] != "2027-01-15T08:00:00Z" {
		t.Fatal(c)
	}
	// Without a secret, nothing is signed.
	spec.HttpsJson.Secret = ""
	b.ResetFor(spec, false)
	b.Append(Record{At: 1, Text: "x"})
	s.Send(t.Context(), b, 0, 1, 0)
	if header.Get("Dockwell-Signature") != "" {
		t.Fatal("signed without a secret")
	}
}

// What slice 3 bounds by construction (ADR 0141 slice 3).
func TestSliceThreeBounds(t *testing.T) {
	if MaxPayload > DatadogLogsRequest || MaxRecords > DatadogLogsRecords {
		t.Fatal("a batch past Datadog's log intake")
	}
	// The worst a batch compresses to stays under Datadog's series limit:
	// random bytes, as Huffman-only can't shrink them.
	raw := make([]byte, MaxPayload-128)
	for i := range raw {
		raw[i] = byte(i*7919 ^ i>>3)
	}
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	b.Reset(FormatDatadog, false)
	b.Metrics = true
	z := &Compressor{}
	out, err := z.encode(b, raw, true, false)
	if err != nil || len(out) > DatadogSeriesCompressed {
		t.Fatal(err, len(out))
	}
	z.Reset()
	// Every record fits the batch's reservation however it's escaped, and
	// a syslog record is one frame at most.
	for _, f := range []Format{FormatDatadog, FormatJSONL, FormatSyslog} {
		b.Reset(f, false)
		wide := Record{Text: strings.Repeat("\x01", 16<<10), Service: strings.Repeat("\x02", 300), Host: strings.Repeat("\x03", 300), Project: strings.Repeat("\x04", 300), Level: "info"}
		before := cap(b.raw)
		n := 0
		for b.Append(wide) {
			n++
		}
		if n == 0 || cap(b.raw) != before && before != 0 || len(b.raw) > MaxPayload {
			t.Fatalf("format %d: %d records, %d bytes", f, n, len(b.raw))
		}
		if f == FormatSyslog && len(b.raw) > n*syslog.MaxFrame {
			t.Fatal("a frame past its bound")
		}
	}
	if syslog.MaxMessage != 8192 || HandshakeTimeout > 10*time.Second || DatadogLogAge != 18*time.Hour || DatadogPointAge != time.Hour || DatadogPointAhead != 10*time.Minute {
		t.Fatal("bounds moved")
	}
	// A kind's own working memory is reserved in the plan and on the agent
	// by the same figure.
	c := &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Ca: "x"}}
	d := &r.DrainSpec{}
	if Fixed([]Shape{ShapeOf(d, c)})-Fixed([]Shape{ShapeOf(d, &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{}})}) != SyslogCABytes {
		t.Fatal("syslog's CA isn't reserved")
	}
	if KindBytes(&r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Secret: "s"}}) != SignBytes || KindBytes(&r.ConnectionSpec{Datadog: &r.ConnectionDatadog{}}) != TLSBytes {
		t.Fatal("kind bytes")
	}
	if Fixed([]Shape{ShapeOf(d, c), ShapeOf(d, c)}) > Budget {
		t.Fatal("two syslog drains past the budget")
	}
}

// Datadog's key is checked at /api/v1/validate before a record is sent; a
// refused key sends nothing.
func TestDatadogCheckValidatesTheKey(t *testing.T) {
	var paths []string
	refuse := true
	s := datadogSender(t, func(w http.ResponseWriter, req *http.Request) {
		paths = append(paths, req.URL.Path)
		switch {
		case req.URL.Path == "/api/v1/validate" && refuse:
			w.WriteHeader(http.StatusForbidden)
		case req.URL.Path == "/api/v1/validate":
			_, _ = io.WriteString(w, `{"valid":true}`)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	})
	if res := s.CheckSources(t.Context(), true, true); !res.Auth || len(paths) != 1 {
		t.Fatal(res, paths)
	}
	refuse, paths = false, nil
	if res := s.CheckSources(t.Context(), true, true); res.Sent != 1 || !slices.Equal(paths, []string{"/api/v1/validate", "/api/v2/logs", "/api/v2/series"}) {
		t.Fatal(res, paths)
	}
}

// A check's one record fits the probe's small batch in every format, and a
// range with no records sends nothing rather than failing: a syslog check
// once found its record refused, and sent from an empty batch.
func TestEveryFormatsCheckFitsTheProbe(t *testing.T) {
	ca, _ := testCA(t)
	for _, c := range []*r.ConnectionSpec{
		{Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com/v1/logs"}},
		{Loki: &r.ConnectionLoki{Url: "https://loki.example.com/loki/api/v1/push"}},
		{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com"}},
		{Syslog: &r.ConnectionSyslog{Host: "in.logs.betterstack.com", Port: 6514, Ca: ca, Token: strings.Repeat("t", 256), TokenElement: "logtail@11993", TokenParam: "source_token"}},
		{HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com"}},
	} {
		b := NewBatch(&Memory{}, true)
		b.ResetFor(c, false)
		check := Record{At: time.Now().UnixNano(), Service: "dockwell.check", Level: "info", Text: "dockwell.check", UID: strings.Repeat("u", 26), Stream: "stdout", Check: true, Host: strings.Repeat("h", 253)}
		if !b.Append(check) {
			t.Errorf("format %d: the check doesn't fit a probe", FormatOf(c))
		}
		empty := NewBatch(&Memory{}, true)
		empty.ResetFor(c, false)
		if res := (&Sender{Spec: c}).Send(t.Context(), empty, 0, 1, 0); res.Sent != 0 || res.Retry {
			t.Errorf("format %d: an empty range sent %+v", FormatOf(c), res)
		}
		b.Close()
		empty.Close()
	}
	// The syslog bound holds whatever a record says.
	for _, rec := range []syslog.Record{
		{Host: strings.Repeat("h", 400), App: strings.Repeat("a", 100), Source: "container"},
		{Project: strings.Repeat("\"]", 300), Environment: strings.Repeat("e", 300), Replica: "1", UID: strings.Repeat("u", 300), Check: "c"},
		{Token: strings.Repeat("]", 300), TokenElement: "logtail@11993", TokenParam: "source_token"},
	} {
		for _, text := range []string{"", "short", strings.Repeat("x", 20000)} {
			out, _ := syslog.Append(nil, &rec, text)
			if len(out) > syslog.Size(&rec, text) {
				t.Fatalf("%d written, bound %d", len(out), syslog.Size(&rec, text))
			}
		}
	}
}
