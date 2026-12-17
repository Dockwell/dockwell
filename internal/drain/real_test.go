// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"fmt"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func realReceiver(t *testing.T, key, config, flag, path string, port int) {
	t.Helper()
	bin := os.Getenv(key)
	if bin == "" {
		t.Skip(key + " not set")
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, flag+cfg)
	cmd.Dir = dir
	output := filepath.Join(dir, "output")
	f, err := os.Create(output)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd.Stdout, cmd.Stderr = f, f
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	target, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	tls := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(target))
	defer tls.Close()
	spec := &r.ConnectionSpec{}
	if key == "DOCKWELL_TEST_LOKI" {
		spec.Loki = &r.ConnectionLoki{Url: tls.URL + path}
	} else {
		spec.Otlp = &r.ConnectionOtlp{Url: tls.URL + path}
	}
	s := Sender{Spec: spec, Client: tls.Client(), Zip: &Compressor{}}
	var last Result
	for range 120 {
		time.Sleep(250 * time.Millisecond)
		conn, err := net.DialTimeout("tcp", target.Host, 100*time.Millisecond)
		if err != nil {
			continue
		}
		_ = conn.Close()
		last = s.Check(t.Context())
		if last.Sent == 1 && !last.Legacy {
			return
		}
	}
	data, _ := os.ReadFile(output)
	t.Fatalf("check %+v, receiver said %s", last, data[max(0, len(data)-1800):])
}

func TestDrainOnRealLoki(t *testing.T) {
	port := freePort(t)
	config := fmt.Sprintf(`auth_enabled: false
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
`, port, freePort(t), t.TempDir())
	realReceiver(t, "DOCKWELL_TEST_LOKI", config, "-config.file=", "/loki/api/v1/push", port)
}

func TestDrainOnRealCollector(t *testing.T) {
	port := freePort(t)
	config := fmt.Sprintf(`receivers:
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
	realReceiver(t, "DOCKWELL_TEST_OTELCOL", config, "--config=", "/v1/logs", port)
}
