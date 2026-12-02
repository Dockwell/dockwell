// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"
)

func ownFleetSpikeProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
}

func TestFleetSpikeHTTPHelper(t *testing.T) {
	ip := os.Getenv("DOCKWELL_FLEET_SPIKE_ADDR")
	if ip == "" {
		t.Skip("the Docker fleet fixture starts this test inside a replica's network namespace")
	}
	name := os.Getenv("DOCKWELL_FLEET_SPIKE_NAME")
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", ip+":8082")
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, name)
	})}
	if err := s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
}

func fleetSpikeCaddyJSON(dir string, addrs ...string) []byte {
	var upstreams []map[string]string
	for _, u := range addrs {
		upstreams = append(upstreams, map[string]string{"dial": u})
	}
	file := map[string]any{"root": dir, "try_files": []string{"/serving{http.request.uri.path}/{http.request.header.Dockwell-Upstream}"}}
	health := map[string]any{
		"listen": []string{"127.0.0.1:1054"},
		"routes": []any{
			map[string]any{
				"match":  []any{map[string]any{"file": file, "path": []string{"/route"}}},
				"handle": []any{map[string]any{"handler": "static_response", "status_code": 200}},
			},
			map[string]any{"handle": []any{map[string]any{"handler": "static_response", "status_code": 503}}},
		},
	}
	visitors := map[string]any{
		"listen": []string{":18080"},
		"routes": []any{map[string]any{"handle": []any{map[string]any{
			"handler": "reverse_proxy", "upstreams": upstreams,
			"transport":      map[string]any{"protocol": "http", "dial_timeout": "1s", "keep_alive": map[string]string{"idle_timeout": "3s"}},
			"load_balancing": map[string]any{"selection_policy": map[string]string{"policy": "least_conn"}, "retries": 3, "try_duration": "3s"},
			"health_checks": map[string]any{"active": map[string]any{
				"upstream": "127.0.0.1:1054", "uri": "/route", "interval": "500ms", "timeout": "400ms",
				"headers": map[string][]string{"Dockwell-Upstream": {"{http.reverse_proxy.active.target_upstream}"}},
			}},
		}}}},
	}
	b, _ := json.Marshal(map[string]any{
		"admin": map[string]any{"disabled": true},
		"apps":  map[string]any{"http": map[string]any{"servers": map[string]any{"files": health, "visitors": visitors}}},
	})
	return b
}
