// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// R2: host series whose names change every minute, as new volumes and veth
// interfaces do, keep no more heap than the folder and buffer charge.
func TestChurningSeriesStayWithinTheirCharge(t *testing.T) {
	if testing.Short() {
		t.Skip("measures the heap")
	}
	for _, pad := range []int{0, 240} {
		runtime.GC()
		var start, end runtime.MemStats
		runtime.ReadMemStats(&start)
		const runs = 20
		used := 0
		folders := make([]Folder, runs)
		buffers := make([]Buffer, runs)
		for k := range runs {
			a := &Allowance{Cap: Share([]Shape{{Metrics: true}})}
			f, b := &folders[k], &buffers[k]
			f.Budget, b.Budget = a, a
			for i := range 91 {
				st := hostStats(time.Hour, 8, 8, 8, 1)
				for _, d := range st.DiskIo {
					d.Device = fmt.Sprint(i/6, d.Device)
				}
				for _, d := range st.NetworkIo {
					d.Interface = fmt.Sprint(i/6, d.Interface)
				}
				for _, d := range st.Disks {
					d.MountPoint = fmt.Sprint("/", i/6, d.MountPoint, strings.Repeat("x", pad))
				}
				if m := f.Add(Sample{Wall: time.Unix(1800000000+int64(i)*10, 0), Mono: time.Duration(i) * 10 * time.Second, Every: 10 * time.Second, Host: st, Own: []Own{{Source: SourceHostMetrics}}}); m != nil {
					b.Push(m)
				}
			}
			used += a.Used()
		}
		runtime.GC()
		runtime.ReadMemStats(&end)
		kept := int64(end.HeapAlloc) - int64(start.HeapAlloc)
		t.Logf("pad %d: kept %d bytes, charged %d, minutes %d", pad, kept/runs, used/runs, len(buffers[0].Minutes))
		if kept > int64(used) {
			t.Error("more heap retained than charged")
		}
		runtime.KeepAlive(folders)
		runtime.KeepAlive(buffers)
	}
}

// R5: whatever frame size and windows a receiver advertises, the client
// writes DATA frames no larger than H2Bytes reserves for them.
func TestGRPCFramesFollowTheCharge(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	server.EnableHTTP2 = true
	server.StartTLS()
	server.Close() // its certificate and its client alone
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: server.TLS.Certificates, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var largest atomic.Int64
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				preface := make([]byte, len(http2.ClientPreface))
				if _, err := io.ReadFull(conn, preface); err != nil {
					return
				}
				fr := http2.NewFramer(conn, conn)
				fr.SetMaxReadFrameSize(1 << 20)
				_ = fr.WriteSettings(http2.Setting{ID: http2.SettingMaxFrameSize, Val: 256 << 10}, http2.Setting{ID: http2.SettingInitialWindowSize, Val: 512 << 10})
				_ = fr.WriteWindowUpdate(0, 512<<10)
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return
					}
					switch f := f.(type) {
					case *http2.SettingsFrame:
						if !f.IsAck() {
							_ = fr.WriteSettingsAck()
						}
					case *http2.DataFrame:
						if n := int64(len(f.Data())); n > largest.Load() {
							largest.Store(n)
						}
					}
				}
			}()
		}
	}()
	transport := server.Client().Transport.(*http.Transport).Clone()
	bound(transport)
	s := &Sender{Spec: &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://" + l.Addr().String(), Protocol: "grpc"}}, Client: &http.Client{Transport: transport, Timeout: 2 * time.Second}}
	for _, n := range []int{5, 220 << 10} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		s.call(ctx, true, make([]byte, n), false, make([]byte, 16<<10), 10)
		cancel()
	}
	if largest.Load() == 0 || largest.Load() > H2Bytes/3 {
		t.Fatalf("request frame %d > its share of the charge %d", largest.Load(), H2Bytes/3)
	}
}

// R6: a receiver that negotiates no protocol in TLS gets nothing: neither
// the key nor the payload.
func TestGRPCSendsNothingWithoutALPN(t *testing.T) {
	var asked atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	server.TLS = &tls.Config{NextProtos: []string{}}
	server.StartTLS()
	defer server.Close()
	transport := server.Client().Transport.(*http.Transport).Clone()
	bound(transport)
	s := &Sender{Spec: &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: server.URL, Protocol: "grpc", Headers: []*r.DrainHeader{{Name: "Authorization", Value: "Bearer k"}}}}, Client: &http.Client{Transport: transport}, Zip: &Compressor{}}
	if res := s.Send(t.Context(), metricsBatch(t), 0, 1, 0); !res.Retry {
		t.Fatal(res)
	}
	if asked.Load() != 0 {
		t.Fatal("a receiver without h2 got the request, its key and its payload")
	}
}
