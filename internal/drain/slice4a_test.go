// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// ADR 0141 slice 4a: a server's own sources.

func TestJournalEntryDecodesWithoutAllocating(t *testing.T) {
	line := []byte(`{"__CURSOR":"s=7e1b;i=1f;b=b007;m=12;t=5f;x=9","__REALTIME_TIMESTAMP":"1765000000123456","__MONOTONIC_TIMESTAMP":"12","_BOOT_ID":"b007","MESSAGE":"Accepted publickey for root","PRIORITY":"6","_SYSTEMD_UNIT":"ssh.service","SYSLOG_IDENTIFIER":"sshd","_PID":"42"}`)
	p := NewJournalParser()
	var e JournalEntry
	if !p.Parse(line, &e) {
		t.Fatal("an entry didn't parse")
	}
	if string(e.SeqID) != "7e1b" || e.Seq != 0x1f || string(e.Boot) != "b007" || e.At != 1765000000123456000 ||
		string(e.Message) != "Accepted publickey for root" || string(e.Unit) != "ssh.service" || JournalLevel(e.Priority) != "info" {
		t.Fatalf("parsed %+v", e)
	}
	if n := testing.AllocsPerRun(100, func() { p.Parse(line, &e) }); n != 0 {
		t.Fatalf("decoding an entry allocated %v times", n)
	}
	escaped := []byte(`{"__CURSOR":"s=a;i=2","MESSAGE":"quote \" tab\t \u00e9 \ud83d\ude00","PRIORITY":"3"}`)
	if n := testing.AllocsPerRun(100, func() { p.Parse(escaped, &e) }); n != 0 {
		t.Fatalf("decoding an escaped entry allocated %v times", n)
	}
	if !p.Parse(escaped, &e) || string(e.Message) != "quote \" tab\t é 😀" || JournalLevel(e.Priority) != "error" {
		t.Fatalf("escaped message %q", e.Message)
	}
}

func TestJournalBinaryAndBadEntries(t *testing.T) {
	p := NewJournalParser()
	var e JournalEntry
	if !p.Parse([]byte(`{"__CURSOR":"s=a;i=3","MESSAGE":[104,105]}`), &e) || string(e.Message) != "hi" {
		t.Fatalf("bytes as text: %q", e.Message)
	}
	if !p.Parse([]byte(`{"__CURSOR":"s=a;i=3","MESSAGE":[255,0,1]}`), &e) || string(e.Message) != "a binary message of 3 bytes" {
		t.Fatalf("binary: %q", e.Message)
	}
	for _, bad := range []string{``, `{}`, `{"MESSAGE":"x"}`, `{"__CURSOR":"i=1"}`, `{"__CURSOR":"s=a;i=zz"}`, `{"__CURSOR":"s=a;i=1"`, `[1]`} {
		if p.Parse([]byte(bad), &e) {
			t.Errorf("%q parsed", bad)
		}
	}
	long := []byte(`{"__CURSOR":"s=a;i=1","MESSAGE":"` + strings.Repeat("x", MaxJournalLine) + `"}`)
	if p.Parse(long, &e) {
		t.Fatal("a line past MaxJournalLine parsed")
	}
	// Seven binary fields that decode to their words fit the scratch.
	many := `{"__CURSOR":"s=a;i=1","MESSAGE":[255],"PRIORITY":[255],"_SYSTEMD_UNIT":[255],"SYSLOG_IDENTIFIER":[255],"_BOOT_ID":[255]}`
	if !p.Parse([]byte(many), &e) || cap(p.scratch) != JournalScratch {
		t.Fatal("the scratch grew past its bound")
	}
}

func TestAccessRecordsMaskAndDrop(t *testing.T) {
	line := []byte(`{"level":"info","ts":1765000000.5,"logger":"http.log.access.dockwell_access","msg":"handled request","request":{"remote_ip":"10.0.0.9","client_ip":"203.0.113.77","proto":"HTTP/2.0","method":"GET","host":"shop.example.com","uri":"/cart?item=4&key=setup-secret&code=c&state=s&ref=mail"},"bytes_read":0,"duration":0.0125,"size":512,"status":404,"upstream":"10.233.0.4:8080"}`)
	p := NewAccessParser()
	var a Access
	if !p.Parse(line, false, false, &a) {
		t.Fatal("a request didn't parse")
	}
	var body map[string]any
	if err := json.Unmarshal(a.Body, &body); err != nil {
		t.Fatal(err, string(a.Body))
	}
	want := map[string]any{"host": "shop.example.com", "method": "GET", "path": "/cart", "status": 404.0, "size": 512.0, "duration_ms": 12.5, "upstream": "10.233.0.4:8080", "client": "203.0.113.0"}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
	if _, ok := body["query"]; ok || a.Level != "warn" || a.At != 1765000000500000000 {
		t.Fatalf("query sent by default, or level %s at %d", a.Level, a.At)
	}
	if !p.Parse(line, true, true, &a) {
		t.Fatal("a request didn't parse")
	}
	body = nil
	if err := json.Unmarshal(a.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["query"] != "item=4&ref=mail" || body["client"] != "203.0.113.77" {
		t.Fatalf("with queries and full addresses: %s", a.Body)
	}
	v6 := []byte(`{"ts":1,"request":{"client_ip":"2001:db8:aa:bb::1","method":"POST","host":"h","uri":"/"},"status":503}`)
	if !p.Parse(v6, false, false, &a) || !bytes.Contains(a.Body, []byte(`"client":"2001:db8:aa::"`)) || a.Level != "error" {
		t.Fatalf("IPv6 masked to its /48: %s", a.Body)
	}
	for _, bad := range []string{`{}`, `{"msg":"tls"}`, `{"status":200}`, `not json`} {
		if p.Parse([]byte(bad), false, false, &a) {
			t.Errorf("%q parsed as a request", bad)
		}
	}
	// A path past MaxMessage is cut within the body's room.
	huge := []byte(`{"ts":1,"request":{"method":"GET","host":"h","uri":"/` + strings.Repeat(`\u0001`, 2000) + `"},"status":200}`)
	if !p.Parse(huge, true, false, &a) || len(a.Body) > accessBody || cap(p.body) != accessBody {
		t.Fatalf("a body of %d bytes, room %d", len(a.Body), accessBody)
	}
}

func TestServerReadsFit(t *testing.T) {
	for src, n := range ServerReadNeeds {
		if n > ServerReadBytes {
			t.Errorf("%s needs %d, past ServerReadBytes %d", src, n, ServerReadBytes)
		}
	}
	// A server source's read is taken while the reading lock is held, where
	// the masking reservation is the peak the plan admits.
	if ServerReadBytes > MaskingBytes {
		t.Fatalf("ServerReadBytes %d is past MaskingBytes %d", ServerReadBytes, MaskingBytes)
	}
	if len(AllSources) > 9 {
		t.Fatalf("%d sources, and the drain's own series count 9 at most", len(AllSources))
	}
	shape := ShapeOf(&r.DrainSpec{Sources: []string{SourceSystemLog}}, &r.ConnectionSpec{Loki: &r.ConnectionLoki{}})
	if !shape.Logs {
		t.Fatal("a drain of the system log alone reserves no log reader")
	}
}

// A server's record at its bounds fits a batch in every format, labelled with
// its source. The probe batch carries only the check's fixed record, as
// TestEveryFormatsCheckFitsTheProbe holds.
func TestServerRecordsFitABatchAndLabel(t *testing.T) {
	ca, _ := testCA(t)
	for _, src := range ServerSourceList {
		for _, c := range []*r.ConnectionSpec{
			{Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com/v1/logs"}},
			{Loki: &r.ConnectionLoki{Url: "https://loki.example.com/loki/api/v1/push"}},
			{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com"}},
			{Syslog: &r.ConnectionSyslog{Host: "in.logs.betterstack.com", Port: 6514, Ca: ca}},
			{HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com"}},
		} {
			b := NewBatch(&Memory{}, false)
			b.ResetFor(c, false)
			rec := Record{At: time.Now().UnixNano(), Service: strings.Repeat("u", 256), Level: "info", Text: strings.Repeat("\"", MaxMessage), UID: strings.Repeat("u", 32), Host: strings.Repeat("h", 253), HostID: "srv_01", Source: src}
			if !b.Append(rec) {
				t.Errorf("%s to format %d: a record at its bounds doesn't fit a batch", src, FormatOf(c))
			}
			if FormatOf(c) == FormatLoki && !bytes.Contains(b.raw, []byte(`"dockwell_source":"`+LokiSource(src)+`"`)) {
				t.Errorf("%s: Loki's label isn't %s: %s", src, LokiSource(src), b.raw)
			}
			b.Close()
		}
	}
}

func TestLokiSourceLabels(t *testing.T) {
	var got []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body io.Reader = req.Body
		if req.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(req.Body)
			if err != nil {
				t.Error(err)
				return
			}
			body = zr
		}
		var push struct {
			Streams []struct {
				Stream map[string]string `json:"stream"`
			} `json:"streams"`
		}
		if err := json.NewDecoder(body).Decode(&push); err != nil {
			t.Error(err)
		}
		for _, s := range push.Streams {
			got = append(got, s.Stream["dockwell_source"])
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: srv.URL}}
	mem := &Memory{}
	b := NewBatch(mem, false)
	defer b.Close()
	b.ResetFor(c, false)
	for _, src := range []string{"", SourceLogs, SourceDockwellLogs, SourceSystemLog, SourceUnmanagedLogs, SourceAccessLogs} {
		if !b.Append(Record{At: 1, Level: "info", Text: "x", Service: "s", Source: src}) {
			t.Fatal("refused")
		}
	}
	var zip Compressor
	if res := (&Sender{Spec: c, Client: srv.Client(), Zip: &zip}).Send(t.Context(), b, 0, b.Len(), 0); res.Sent != b.Len() {
		t.Fatalf("sent %+v", res)
	}
	want := []string{"container", "container", "dockwell", "journal", "container", "access"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("labels %v, want %v", got, want)
	}
}
