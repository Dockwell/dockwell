// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func metricsBatch(t *testing.T) *Batch {
	t.Helper()
	b := NewBatch(&Memory{}, false)
	t.Cleanup(b.Close)
	b.ResetMetrics(FormatOTLP)
	points := []otlpPoint{{Series: cpuUse, Value: 1, Max: 1}}
	if !b.AppendGroup(1_800_000_000, [][2]string{{"host.name", "web-2"}}, points, 2) {
		t.Fatal("no room")
	}
	return b
}

func TestGRPCSendsNothingWithoutH2(t *testing.T) {
	var asked atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer server.Close()
	transport := server.Client().Transport.(*http.Transport).Clone()
	bound(transport)
	s := &Sender{Spec: &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: server.URL, Protocol: "grpc", Headers: []*r.DrainHeader{{Name: "Authorization", Value: "Bearer k"}}}}, Client: &http.Client{Transport: transport}, Zip: &Compressor{}}
	if res := s.Send(t.Context(), metricsBatch(t), 0, 1, 0); !res.Retry {
		t.Fatal(res)
	}
	if asked.Load() != 0 {
		t.Fatal("an HTTP/1.1 receiver got the request, its key and its payload")
	}
}

func TestGRPCBoundsWhatAReceiverSends(t *testing.T) {
	// Status details are read in place: no allocation, whatever they hold,
	// and a header past the cap is ignored unread.
	kind := "type.googleapis.com/google.rpc.RetryInfo"
	anyMsg := append(append([]byte{0x0a, byte(len(kind))}, kind...), 0x12, 0x04, 0x0a, 0x02, 0x08, 0x07)
	valid := base64.RawStdEncoding.EncodeToString(append(bytes.Repeat([]byte{0x1a, 0x00}, 600), append([]byte{0x1a, byte(len(anyMsg))}, anyMsg...)...))
	huge := base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0x1a, 0x00}, 5600))
	if a := testing.AllocsPerRun(20, func() { retryInfo(valid); retryInfo(huge) }); a != 0 || retryInfo(valid) != 7*time.Second || retryInfo(huge) != -1 {
		t.Fatal(a, retryInfo(valid))
	}
	// A header list past 16 KiB is refused before it's kept.
	sink := newGRPCSink(t)
	s := sink.sender()
	b := metricsBatch(t)
	sink.answer = func(w http.ResponseWriter, _ string) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "8")
		w.Header().Set("Grpc-Status-Details-Bin", strings.Repeat("A", 20<<10))
		w.WriteHeader(http.StatusOK)
	}
	if res := s.Send(t.Context(), b, 0, 1, 0); !res.Retry || res.Wait > time.Hour {
		t.Fatalf("%+v", res)
	}
	// The client asks for 16 KiB frames, a 16 KiB stream window and a 64 KiB
	// connection window, as H2Bytes reserves.
	settings := h2Settings(t)
	if _, said := settings[http2.SettingHeaderTableSize]; !said {
		settings[http2.SettingHeaderTableSize] = 4 << 10 // the protocol's default
	}
	if settings[http2.SettingMaxFrameSize] != 16<<10 || settings[http2.SettingInitialWindowSize] != 16<<10 || settings[http2.SettingHeaderTableSize] != 4<<10 || settings[http2.SettingMaxHeaderListSize] > 32<<10 {
		t.Fatal(settings)
	}
}

// h2Settings is what a bounded client says in its first SETTINGS frame.
func h2Settings(t *testing.T) map[http2.SettingID]uint32 {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	server.EnableHTTP2 = true
	server.StartTLS()
	server.Close() // only its certificate and its client
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: server.TLS.Certificates, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan map[http2.SettingID]uint32, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		preface := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(conn, preface); err != nil {
			return
		}
		fr := http2.NewFramer(conn, conn)
		out := map[http2.SettingID]uint32{}
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				got <- out
				return
			}
			switch f := f.(type) {
			case *http2.SettingsFrame:
				_ = f.ForeachSetting(func(s http2.Setting) error { out[s.ID] = s.Val; return nil })
			case *http2.WindowUpdateFrame:
				out[0xff] += f.Increment
				got <- out
				return
			}
		}
	}()
	transport := server.Client().Transport.(*http.Transport).Clone()
	bound(transport)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+l.Addr().String()+"/", http.NoBody)
	go func() {
		if res, err := (&http.Client{Transport: transport}).Do(req); err == nil {
			_ = res.Body.Close()
		}
	}()
	select {
	case s := <-got:
		if s[0xff] > 64<<10 {
			t.Fatalf("the connection window grows by %d", s[0xff])
		}
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no SETTINGS frame")
		return nil
	}
}

func TestGRPCSuccessNeedsItsMessageAndTrailers(t *testing.T) {
	sink := newGRPCSink(t)
	s := sink.sender()
	b := metricsBatch(t)
	for name, answer := range map[string]func(http.ResponseWriter, string){
		"no message": func(w http.ResponseWriter, _ string) {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
		},
		"a cut gzip receipt": func(w http.ResponseWriter, _ string) {
			var z bytes.Buffer
			gz := gzip.NewWriter(&z)
			_, _ = gz.Write([]byte{0x0a, 0x02, 0x08, 0x01})
			_ = gz.Close()
			cut := z.Bytes()[:z.Len()-4]
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Encoding", "gzip")
			w.Header().Set("Trailer", "Grpc-Status")
			frame := []byte{1, 0, 0, 0, byte(len(cut))}
			_, _ = w.Write(append(frame, cut...))
			w.Header().Set("Grpc-Status", "0")
		},
	} {
		sink.answer = answer
		if res := s.Send(t.Context(), b, 0, 1, 0); !res.Retry || res.Sent != 0 {
			t.Fatalf("%s: %+v", name, res)
		}
	}
	// A success in the headers can't overrule a refused key in the trailers.
	sink.answer = func(w http.ResponseWriter, _ string) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.Header().Set("Trailer", "Grpc-Status")
		_, _ = w.Write([]byte{0, 0, 0, 0, 0})
		w.Header().Set("Grpc-Status", "16")
	}
	if res := s.Send(t.Context(), b, 0, 1, 0); !res.Auth {
		t.Fatalf("%+v", res)
	}
	// One point of the check's two refused fails the check.
	sink.answer = func(w http.ResponseWriter, path string) {
		if strings.Contains(path, "Metrics") {
			ok(w, []byte{0x0a, 0x02, 0x08, 0x01})
			return
		}
		ok(w, nil)
	}
	if res := s.CheckSources(t.Context(), false, true); res.Sent != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestRetryInfoAtMostAnHour(t *testing.T) {
	kind := "type.googleapis.com/google.rpc.RetryInfo"
	anyMsg := append(append([]byte{0x0a, byte(len(kind))}, kind...), 0x12, 0x06, 0x0a, 0x04, 0x08, 0x90, 0x9c, 0x01) // 20,000 s
	status := append([]byte{0x1a, byte(len(anyMsg))}, anyMsg...)
	if d := retryInfo(base64.RawStdEncoding.EncodeToString(status)); d != time.Hour {
		t.Fatal(d)
	}
	if d := retryInfo(strings.Repeat("A", maxDetails+4)); d != -1 {
		t.Fatal("a header past the cap was read")
	}
}
