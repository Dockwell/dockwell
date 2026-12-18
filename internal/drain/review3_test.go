// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// N4: a series keeps a copy of the name it was cut from, never the whole
// string the sample read, so a long mount path costs what's charged.
func TestLongMountNamesStayWithinTheirCharge(t *testing.T) {
	if testing.Short() {
		t.Skip("measures the heap")
	}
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
		for i := range 13 {
			st := hostStats(time.Hour, 8, 0, 0, 1)
			for j, d := range st.Disks {
				// Each sample reads its paths afresh, as the agent does.
				d.MountPoint = "/" + strings.Repeat(string(rune('a'+j)), 3600)
			}
			if m := f.Add(Sample{Wall: time.Unix(1800000000+int64(i)*10, 0), Mono: time.Duration(i) * 10 * time.Second, Every: 10 * time.Second, Host: st}); m != nil {
				b.Push(m)
			}
		}
		used += a.Used()
	}
	runtime.GC()
	runtime.ReadMemStats(&end)
	kept := int64(end.HeapAlloc) - int64(start.HeapAlloc)
	t.Logf("kept %d bytes, charged %d", kept/runs, used/runs)
	if kept > int64(used) {
		t.Errorf("long mount names keep %d bytes, charged %d", kept/runs, used/runs)
	}
	runtime.KeepAlive(folders)
	runtime.KeepAlive(buffers)
}

// N6: a receiver that stalls its TLS handshake holds the drain's one
// connection only for the handshake timeout, and a later send dials again.
func TestGRPCStalledHandshakeLetsGo(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			held = append(held, c) // never answers the handshake
		}
	}()
	transport := &http.Transport{MaxConnsPerHost: 1, MaxIdleConns: 1, TLSHandshakeTimeout: 300 * time.Millisecond, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	bound(transport)
	defer transport.CloseIdleConnections()
	s := &Sender{Spec: &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://" + ln.Addr().String(), Protocol: "grpc"}}, Client: &http.Client{Transport: transport}, Zip: &Compressor{}}
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		res := s.Send(ctx, metricsBatch(t), 0, 1, 0)
		cancel()
		if !res.Retry {
			t.Fatal(res)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for accepted.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := accepted.Load(); n < 2 {
		t.Fatalf("a stalled handshake kept the only connection: %d dialed", n)
	}
}
