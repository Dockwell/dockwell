// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// exportStand uses the real file reader, pacing, compression, TLS and
// checkpoints. Only Docker's socket and the receiver belong to the test.
type exportStand struct {
	d        *drainManager
	engine   *dockertest.Engine
	grant    drain.Grant
	sink     *httptest.Server
	received chan []string
}

func newExportStand(t *testing.T, ack func(http.ResponseWriter, *http.Request)) *exportStand {
	t.Helper()
	d, eng, g := exportFixture(t)
	d.api = map[string]bool{}
	eng.SetDockerRoot(d.dir)
	s := &exportStand{d: d, engine: eng, grant: g, received: make(chan []string, 64)}
	s.sink = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		defer gz.Close()
		var body struct {
			Streams []struct{ Values [][]json.RawMessage }
		}
		if err = json.NewDecoder(gz).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		var lines []string
		for _, stream := range body.Streams {
			for _, row := range stream.Values {
				var text string
				if err = json.Unmarshal(row[1], &text); err != nil {
					t.Error(err)
					return
				}
				lines = append(lines, text)
			}
		}
		select {
		case s.received <- lines:
		case <-req.Context().Done():
			return
		}
		ack(w, req)
	}))
	t.Cleanup(s.sink.Close)
	g.Connection.Loki.Url = s.sink.URL
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	var p drainCheckpoint
	if err := p.load(d.path(g.ID+".pos"), g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *exportStand) source(t *testing.T, name string) *os.File {
	t.Helper()
	id := "svc_" + name
	s.d.allowed[id] = true
	if name != "api" {
		s.grant.Spec.Allow = append(s.grant.Spec.Allow, &r.DrainAllow{Service: id, ServiceName: name, Environment: "env_shop", Servers: []string{"srv_one"}})
	}
	c := s.engine.AddContainer(docker.Container{Name: name})
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: id, Revision: 1})
	if err := s.d.bind(ctx, container.Target{Scope: "env_shop", Service: name}, c.ID, "image", nil); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(s.d.dir, "containers", c.ID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(folder, c.ID+"-json.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func writeExportLines(t *testing.T, f *os.File, prefix string, from, n int) {
	t.Helper()
	var out strings.Builder
	at := time.Now()
	for i := range n {
		fmt.Fprintf(&out, "{\"log\":\"%s-%04d\\n\",\"stream\":\"stdout\",\"time\":\"%s\"}\n", prefix, from+i, at.Add(time.Duration(i)).UTC().Format(time.RFC3339Nano))
	}
	if _, err := f.WriteString(out.String()); err != nil {
		t.Fatal(err)
	}
}

func (s *exportStand) next(t *testing.T) []string {
	t.Helper()
	select {
	case got := <-s.received:
		return got
	case <-time.After(12 * time.Second):
		t.Fatal("no batch arrived")
		return nil
	}
}

func TestDrainCrashMidBatch(t *testing.T) {
	if root := os.Getenv("DOCKWELL_DRAIN_CRASH_STAND"); root != "" {
		cache, err := desired.Open(root, "srv_one", nil)
		if err != nil {
			t.Fatal(err)
		}
		d := &drainManager{dir: root, server: "srv_one", store: cache, docker: docker.New(os.Getenv("DOCKWELL_DRAIN_SOCKET")), statuses: map[string]*v.DrainStatus{}, drainRuntime: &drainRuntime{api: map[string]bool{}}}
		var snap drainSnapshot
		if err := cache.OpenLocal(d.path("grant"), "grant", d.server, &snap); err != nil {
			t.Fatal(err)
		}
		client := drain.Client(nil)
		pool := x509.NewCertPool()
		cert, err := os.ReadFile(filepath.Join(root, "test.der"))
		if err != nil {
			t.Fatal(err)
		}
		ca, err := x509.ParseCertificate(cert)
		if err != nil {
			t.Fatal(err)
		}
		pool.AddCert(ca)
		client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		d.export(t.Context(), snap.Grants[0], client)
		return
	}
	hold := make(chan struct{})
	var calls atomic.Int32
	s := newExportStand(t, func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 2 {
			select {
			case <-hold:
			case <-req.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	defer close(hold)
	if err := os.WriteFile(filepath.Join(s.d.dir, "test.der"), s.sink.Certificate().Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f := s.source(t, "api")
	writeExportLines(t, f, "line", 0, 3000)
	if err := s.d.store.SealLocal(s.d.path("grant"), "grant", s.d.server, drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{s.grant}}); err != nil {
		t.Fatal(err)
	}
	start := func() *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDrainCrashMidBatch$")
		cmd.Env = append(os.Environ(), "DOCKWELL_DRAIN_CRASH_STAND="+s.d.dir, "DOCKWELL_DRAIN_SOCKET="+s.engine.Socket)
		cmd.Stderr = os.Stderr
		cmd.Stdout = os.Stdout
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		return cmd
	}
	cmd := start()
	first, inflight := s.next(t), s.next(t)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if cmd.Wait() == nil {
		t.Fatal("runner did not crash")
	}
	start()
	if replay := s.next(t); len(inflight) == 0 || len(inflight) > drain.MaxRecords || !slices.Equal(replay, inflight) {
		t.Fatal("replayed more or less than the batch in flight")
	}
	got := slices.Concat(first, inflight)
	for len(got) < 3000 {
		got = append(got, s.next(t)...)
	}
	if len(got) != 3000 {
		t.Fatal(len(got))
	}
	for i, line := range got {
		if line != fmt.Sprintf("line-%04d", i) {
			t.Fatalf("line %d was %q", i, line)
		}
	}
}

func TestDrainFairness(t *testing.T) {
	s := newExportStand(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	flood, quiet := s.source(t, "api"), s.source(t, "quiet")
	writeExportLines(t, flood, "flood", 0, 30000)
	s.grant.Spec.Pace = 32 << 10
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.d.export(ctx, s.grant, s.sink.Client()) }()
	defer func() { cancel(); <-done }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for i := range 30 {
		<-ticker.C
		writeExportLines(t, quiet, "quiet", i*10, 10)
	}
	n, busy := 0, 0
	timeout := time.After(4 * time.Second)
	for n < 300 {
		select {
		case batch := <-s.received:
			for _, line := range batch {
				if strings.HasPrefix(line, "flood-") {
					busy++
					continue
				}
				if want := fmt.Sprintf("quiet-%04d", n); line != want {
					t.Fatalf("got %q, want %q", line, want)
				}
				n++
			}
		case <-timeout:
			t.Fatalf("received %d/300 quiet lines beside %d flood lines", n, busy)
		}
	}
	if busy == 0 || busy >= 30000 {
		t.Fatal("expected a sustained competing backlog", busy)
	}
}
