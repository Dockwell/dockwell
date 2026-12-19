// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/testport"
)

func startRealReceiver(t *testing.T, key, flag, ready string, config func(int, string) string) (int, func() []byte) {
	t.Helper()
	bin := os.Getenv(key)
	if bin == "" {
		t.Skip(key + " not set")
	}
attempts:
	for attempt := 1; ; attempt++ {
		port := testport.Free(t)
		dir := t.TempDir()
		cfg := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(cfg, []byte(config(port, dir)), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), bin, flag+cfg)
		cmd.Dir = dir
		out := syncBuffer{changed: make(chan struct{}, 1)}
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var waitErr error
		go func() {
			waitErr = cmd.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			<-done
		})

		deadline := time.NewTimer(30 * time.Second)
		for {
			select {
			case <-done:
				deadline.Stop()
				said := out.Bytes()
				if attempt < 3 && bytes.Contains(said, []byte("bind: address already in use")) {
					t.Logf("receiver hit a port collision on attempt %d, retrying: %s", attempt, tail(said))
					continue attempts
				}
				t.Fatalf("receiver exited during startup: %v, receiver said %s", waitErr, tail(said))
			case <-out.changed:
				// A TCP probe could reach the process that took our port.
				if bytes.Contains(out.Bytes(), []byte(ready)) {
					deadline.Stop()
					return port, out.Bytes
				}
			case <-deadline.C:
				t.Fatalf("receiver did not start, receiver said %s", tail(out.Bytes()))
			}
		}
	}
}

func realReceiver(t *testing.T, key, flag, ready, path string, config func(int, string) string) {
	t.Helper()
	port, output := startRealReceiver(t, key, flag, ready, config)
	target, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(target))
	defer proxy.Close()
	spec := &r.ConnectionSpec{}
	if key == "DOCKWELL_TEST_LOKI" {
		spec.Loki = &r.ConnectionLoki{Url: proxy.URL + path}
	} else {
		spec.Otlp = &r.ConnectionOtlp{Url: proxy.URL + path}
	}
	s := Sender{Spec: spec, Client: proxy.Client(), Zip: &Compressor{}}
	var last Result
	for range 120 {
		last = s.Check(t.Context())
		if last.Sent == 1 && !last.Legacy {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("check %+v, receiver said %s", last, tail(output()))
}

func TestDrainOnRealLoki(t *testing.T) {
	realReceiver(t, "DOCKWELL_TEST_LOKI", "-config.file=", "Loki started", "/loki/api/v1/push", func(port int, dir string) string {
		return fmt.Sprintf(`auth_enabled: false
server:
  http_listen_address: 127.0.0.1
  http_listen_port: %d
  grpc_listen_address: 127.0.0.1
  grpc_listen_port: %d
common:
  path_prefix: %s
  instance_addr: 127.0.0.1
  replication_factor: 1
  ring:
    kvstore:
      store: inmemory
  storage:
    filesystem:
      chunks_directory: chunks
      rules_directory: rules
schema_config:
  configs:
    - from: 2024-01-01
      store: tsdb
      object_store: filesystem
      schema: v13
      index:
        prefix: index_
        period: 24h
analytics:
  reporting_enabled: false
`, port, testport.Free(t), dir)
	})
}

func TestDrainOnRealCollector(t *testing.T) {
	realReceiver(t, "DOCKWELL_TEST_OTELCOL", "--config=", "Everything is ready.", "/v1/logs", func(port int, _ string) string {
		return fmt.Sprintf(`receivers:
  otlp:
    protocols:
      http:
        endpoint: 127.0.0.1:%d
exporters:
  debug:
    verbosity: detailed
service:
  telemetry:
    metrics:
      level: none
  pipelines:
    logs:
      receivers: [otlp]
      exporters: [debug]
`, port)
	})
}

// selfSigned writes a certificate for 127.0.0.1 and returns a pool that
// trusts it, for a receiver that terminates TLS itself, as a collector's gRPC
// receiver does.
func selfSigned(t *testing.T, dir string) *x509.CertPool {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "collector"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: priv}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

// TestDrainOnRealCollectorOverGRPC sends logs and a minute of metrics to the
// pinned Collector's gRPC receiver, and reads a refusal from one with no
// metrics pipeline. The pinned receiver answers no partial success, so
// TestGRPCReceipts counts that from a synthetic answer (ADR 0141 section 10).
func TestDrainOnRealCollectorOverGRPC(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_OTELCOL") == "" {
		t.Skip("DOCKWELL_TEST_OTELCOL not set")
	}
	dir := t.TempDir()
	pool := selfSigned(t, dir)
	collector := func(pipelines string) (*Sender, func() []byte) {
		port, output := startRealReceiver(t, "DOCKWELL_TEST_OTELCOL", "--config=", "Everything is ready.", func(port int, _ string) string {
			return fmt.Sprintf(`receivers:
  otlp:
    protocols:
      grpc:
        endpoint: 127.0.0.1:%d
        tls:
          cert_file: %s
          key_file: %s
exporters:
  debug:
    verbosity: detailed
service:
  telemetry:
    metrics:
      level: none
  pipelines:
%s`, port, filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), pipelines)
		})
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
		bound(transport)
		client := &http.Client{Timeout: 15 * time.Second, Transport: transport}
		spec := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: fmt.Sprintf("https://127.0.0.1:%d", port), Protocol: "grpc"}}
		return &Sender{Spec: spec, Client: client, Zip: &Compressor{}}, output
	}
	s, output := collector(`    logs:
      receivers: [otlp]
      exporters: [debug]
    metrics:
      receivers: [otlp]
      exporters: [debug]
`)
	var check Result
	for range 40 {
		if check = s.CheckSources(t.Context(), true, true); check.Sent == 1 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if check.Sent != 1 {
		t.Fatalf("check %+v, collector said %s", check, tail(output()))
	}
	// A minute of a host's metrics, as an agent builds it.
	var f Folder
	start := time.Now().Truncate(time.Minute).Add(-2 * time.Minute)
	var mono time.Duration
	m := minute(t, &f, start, &mono, func(i int) Sample {
		return Sample{Host: hostStats(time.Hour, 1, 1, 1, uint64(10*i)), Devices: map[string]string{"/data0": "/dev/sda1"}, Own: []Own{{Source: SourceHostMetrics}}}
	})
	b := NewBatch(&Memory{}, false)
	defer b.Close()
	b.ResetMetrics(FormatOTLP)
	for i, g := range m.Groups {
		b.AppendGroup(m.At, Host{Name: "web-2"}.Attributes(g.Resource), g.Points, m.Points(i, i+1))
	}
	if res := s.Send(t.Context(), b, 0, b.Len(), 0); res.Sent != m.Points(0, len(m.Groups)) || res.Rejected != 0 {
		t.Fatalf("send %+v, collector said %s", res, tail(output()))
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		said := string(output())
		if strings.Contains(said, "system.filesystem.usage") && strings.Contains(said, "dockwell.drain.dropped") && strings.Contains(said, "web-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the collector never logged the minute: %s", tail(output()))
		}
	}
	// A collector with no metrics pipeline refuses metrics for good.
	logsOnly, output2 := collector(`    logs:
      receivers: [otlp]
      exporters: [debug]
`)
	var res Result
	for range 40 {
		if res = logsOnly.CheckSources(t.Context(), false, true); !res.Retry {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if res.Sent != 0 || res.Retry || res.Code != "rejected" {
		t.Fatalf("metrics to a logs-only collector %+v: %s", res, tail(output2()))
	}
}

func tail(b []byte) []byte { return b[max(0, len(b)-1800):] }

type syncBuffer struct {
	mu      sync.Mutex
	b       []byte
	changed chan struct{}
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = append(s.b, p...)
	select {
	case s.changed <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (s *syncBuffer) Bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.b)
}
