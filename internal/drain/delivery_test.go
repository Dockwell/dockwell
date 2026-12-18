// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain/loki"
)

func TestWire(t *testing.T) {
	rec := Record{At: 123, Level: "error", Text: "message", Service: "api", Project: "shop", Environment: "prod", UID: "id", Stream: "stdout"}
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	if !b.Append(rec) {
		t.Fatal("record refused")
	}
	var decoded logs.LogsData
	if err := proto.Unmarshal(b.raw, &decoded); err != nil {
		t.Fatal(err)
	}
	row := decoded.GetResourceLogs()[0]
	line := row.GetScopeLogs()[0].GetLogRecords()[0]
	if row.GetResource().GetAttributes()[0].GetValue().GetStringValue() != "api" || line.GetTimeUnixNano() != 123 || line.GetBody().GetStringValue() != "message" || line.GetSeverityNumber() != 17 || line.GetAttributes()[0].GetValue().GetStringValue() != "id" {
		t.Fatal("bad OTLP record")
	}
	b.Reset(FormatLoki, false)
	for range 2 {
		b.Append(rec)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		defer gz.Close()
		var data struct{ Streams []loki.Stream }
		if err = json.NewDecoder(gz).Decode(&data); err != nil {
			t.Error(err)
			return
		}
		if len(data.Streams) != 1 || data.Streams[0].Labels["service_name"] != "api" || data.Streams[0].Values[0][1] != "message" || data.Streams[0].Values[0][0] != "123" || len(data.Streams[0].Labels) != 5 {
			t.Error("bad Loki stream")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	s := Sender{Spec: &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: server.URL}}, Client: server.Client(), Zip: &Compressor{}}
	if got := s.Send(t.Context(), b, 1, 2, 0); got.Sent != 1 {
		t.Fatal(got)
	}
}

func TestReceipts(t *testing.T) {
	if Ack(FormatLoki, false, 260, 1, nil).Code != "loki_blocked" {
		t.Fatal("Loki stopped ingestion")
	}
	for _, status := range []int{200, 201, 260, 429, 500, 503, 302} {
		if result := Ack(FormatLoki, false, status, 4, nil); !result.Retry || result.Sent != 0 {
			t.Fatal(status, result)
		}
	}
	for _, status := range []int{401, 403} {
		if !Ack(FormatOTLP, false, status, 2, nil).Auth || !Ack(FormatLoki, false, status, 2, nil).Auth {
			t.Fatal(status)
		}
	}
	if v := Ack(FormatOTLP, false, 200, 4, []byte{10, 2, 8, 1}); v.Sent != 3 || v.Rejected != 1 || v.Retry {
		t.Fatal(v)
	}
	if !Ack(FormatOTLP, false, 200, 4, []byte{10, 2, 8, 5}).Retry || !Ack(FormatOTLP, false, 200, 4, []byte{10}).Retry {
		t.Fatal("invalid receipt advanced")
	}
	if v := Ack(FormatLoki, false, 400, 4, []byte("entry too far behind: private text")); v.Code != "too_old" || v.Rejected != 4 {
		t.Fatal(v)
	}
	if Delay(1, "124", time.Now()) != 124*time.Second {
		t.Fatal("Retry-After ignored")
	}
}

func TestMaskBeforeCut(t *testing.T) {
	m, err := NewMasker([]string{"abc/def \"xy", "123456789", "345678901", "short"})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"abc/def \"xy", `abc/def \"xy`, "abc%2Fdef+%22xy", "12345678901"} {
		if text, cut := m.Line([]byte(input), false); text != "[masked]" || cut {
			t.Errorf("%q => %q", input, text)
		}
	}
	if text, _ := m.Line([]byte("short another-service"), false); text != "short another-service" {
		t.Fatal(text)
	}
	if text, _ := m.Line(append(bytes.Repeat([]byte("x"), (16<<10)-4), []byte("123456789")...), false); strings.Contains(text, "123") {
		t.Fatal("cut leaked bytes")
	}
	if _, err = NewMasker([]string{strings.Repeat("a", 512<<10)}); err == nil {
		t.Fatal("oversized matcher")
	}
	if text, _ := m.Line([]byte("partial"), true); text != "" {
		t.Fatal("sent a partial line")
	}
}

func TestNoRedirect(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/" {
			t.Error("redirect followed")
		}
		_, _ = io.Copy(io.Discard, req.Body)
		http.Redirect(w, req, "/other", http.StatusFound)
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = Client(nil).CheckRedirect
	s := Sender{Spec: &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: server.URL}}, Client: client, Zip: &Compressor{}}
	if !s.Check(t.Context()).Retry {
		t.Fatal("redirect accepted")
	}
}

func TestDrainBudget(t *testing.T) {
	var mem Memory
	if (&Batch{}).Append(Record{Text: "not reserved"}) {
		t.Fatal("accepted a line without a reservation")
	}
	a, b := NewBatch(&mem, false), NewBatch(&mem, false)
	if a == nil || b == nil {
		t.Fatal("two batches did not fit")
	}
	if a.raw != nil || a.wire != nil || a.receipt != nil || a.ends != nil {
		t.Fatal("idle batch materialized its buffers")
	}
	var zip Compressor
	a.Reset(FormatLoki, false)
	raw := strings.Repeat("\x01", 16<<10)
	for a.Append(Record{At: 123, Text: raw, Level: "info"}) {
	}
	if a.Len() == 0 || cap(a.raw) > MaxPayload || cap(a.wire) > MaxPayload {
		t.Fatal("grew beyond reservation")
	}
	n := int(Budget - mem.Used())
	if !mem.Take(n) || mem.Take(1) || NewBatch(&mem, true) != nil {
		t.Fatal("budget overflow")
	}
	if _, err := zip.encode(a, a.raw, true, false); !errors.Is(err, errBudget) {
		t.Fatal("unreserved compressor", err)
	}
	mem.Give(n)
	if _, err := zip.encode(a, a.raw, true, false); err != nil {
		t.Fatal(err)
	}
	if mem.Used() > Budget {
		t.Fatal("over budget")
	}
	a.Close()
	b.Close()
	zip.Reset()
	if mem.Used() != 0 {
		t.Fatal("memory leak", mem.Used())
	}
}

func TestDrainEncodingUsesReservedBatch(t *testing.T) {
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	rec := Record{At: 123, Level: "warn", Text: strings.Repeat("\x00\n\"\\界x", 2048), Service: "api", UID: "id", Stream: "stdout"}
	for _, isLoki := range []bool{false, true} {
		f := FormatOTLP
		if isLoki {
			f = FormatLoki
		}
		allocs := testing.AllocsPerRun(10, func() {
			b.Reset(f, false)
			if !b.Append(rec) {
				t.Fatal("wide record refused")
			}
		})
		if allocs != 0 {
			t.Fatalf("Loki=%t, got %g extra allocations per append", isLoki, allocs)
		}
		var text string
		if isLoki {
			var stream loki.Stream
			if err := json.Unmarshal(b.raw, &stream); err != nil {
				t.Fatal(err)
			}
			text, _ = stream.Values[0][1].(string)
		} else {
			var data logs.LogsData
			if err := proto.Unmarshal(b.raw, &data); err != nil {
				t.Fatal(err)
			}
			text = data.GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[0].GetBody().GetStringValue()
		}
		if text != rec.Text {
			t.Fatal("escaped record changed")
		}
	}
}

func TestMultilineSecret(t *testing.T) {
	m, err := NewMasker([]string{"-----BEGIN PRIVATE KEY-----\r\nabcdefgh\nshort\n-----END PRIVATE KEY-----\n"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Line([]byte("header abcdefgh short"), false); got != "header [masked] short" {
		t.Fatal(got)
	}
}
