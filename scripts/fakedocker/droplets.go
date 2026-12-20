// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

// droplets answers the reads of DigitalOcean's Droplet API that connecting an
// account makes, by its OpenAPI description, beside the DNS stand-in at the
// same address (ADR 0146). It has no Droplets, and creates none: a control
// plane under test is never a released build, so it can't plan one.
type droplets struct{ dns http.Handler }

func (d droplets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v2")
	reads := map[string]any{
		"/account": map[string]any{"account": map[string]any{
			"uuid": "e2e-user", "email": "ops@example.org", "team": map[string]string{"uuid": "e2e-team", "name": "E2E"},
		}},
		"/regions": map[string]any{"regions": []any{map[string]any{"slug": "fra1", "name": "Frankfurt 1", "available": true}}},
		"/sizes": map[string]any{"sizes": []any{map[string]any{
			"slug": "s-2vcpu-2gb", "memory": 2048, "vcpus": 2, "disk": 60, "price_monthly": 18, "price_hourly": 0.02679,
			"regions": []string{"fra1"}, "available": true,
		}}},
		"/images": map[string]any{"images": []any{map[string]any{
			"slug": "ubuntu-24-04-x64", "name": "24.04 (LTS) x64", "distribution": "Ubuntu", "status": "available", "regions": []string{"fra1"},
		}}},
		"/actions":      map[string]any{"actions": []any{}},
		"/droplets":     map[string]any{"droplets": []any{}},
		"/account/keys": map[string]any{"ssh_keys": []any{}},
	}
	body, ok := reads[path]
	if !ok || r.Method != http.MethodGet {
		d.dns.ServeHTTP(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+doToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"id":"unauthorized","message":"Unable to authenticate you."}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ratelimit-remaining", "4999")
	if out, ok := body.(map[string]any); ok {
		out["links"] = map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(body)
}
