// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// vultrKey is the made-up key Vultr's stand-in takes (ADR 0146).
const vultrKey = "e2e-vultr-key"

// serveVultr serves Vultr's stand-in at addr (DOCKWELL_TEST_VULTR): the reads
// that connecting an account makes, as govultr describes them. It has no
// instances, and creates none: a control plane under test is never a
// released build, so it can't plan one.
func serveVultr(addr string) {
	meta := map[string]any{"total": 0, "links": map[string]string{"next": "", "prev": ""}}
	reads := map[string]any{
		"/account": map[string]any{"account": map[string]any{"name": "E2E", "email": "ops@example.org"}},
		"/regions": map[string]any{"regions": []any{map[string]any{"id": "fra", "city": "Frankfurt"}}, "meta": meta},
		"/plans": map[string]any{"plans": []any{map[string]any{
			"id": "vc2-2c-4gb", "vcpu_count": 2, "ram": 4096, "disk": 80, "monthly_cost": 20, "locations": []string{"fra"},
		}}, "meta": meta},
		"/os":        map[string]any{"os": []any{map[string]any{"id": 2284, "name": "Ubuntu 24.04 LTS x64", "arch": "x64", "family": "ubuntu"}}, "meta": meta},
		"/instances": map[string]any{"instances": []any{}, "meta": meta},
		"/ssh-keys":  map[string]any{"ssh_keys": []any{}, "meta": meta},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+vultrKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Invalid API token.","status":401}`))
			return
		}
		body, ok := reads[strings.TrimPrefix(r.URL.Path, "/v2")]
		if !ok || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found","status":404}`))
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listen(addr, "FAKEDOCKER_VULTR")) }()
}
