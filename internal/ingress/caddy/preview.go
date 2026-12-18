// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/dockwell/dockwell/internal/ingress"
)

// Only the public host reaches the loopback server. In particular neither the
// request body nor a path, query, cookie or authorization header is needed.
func wakeHandler(dial, host string) handler {
	return handler{
		Handler: "reverse_proxy", Upstreams: []upstream{{Dial: dial}},
		Rewrite: &rewrite{Method: http.MethodGet, URI: "/wake?"},
		Headers: &headers{Request: &headerOps{Delete: []string{"*"}, Set: map[string][]string{"Host": {host}}}},
	}
}

// Strip only the exact runtime handler we write. Leave unfamiliar content
// alone for the usual hand-edit checks.
func withoutWaker(raw json.RawMessage) (json.RawMessage, string) {
	if !bytes.Contains(raw, []byte("/wake?")) {
		return raw, ""
	}
	var top map[string]json.RawMessage
	var h []json.RawMessage
	var first handler
	var match []matcher
	if json.Unmarshal(raw, &top) != nil || json.Unmarshal(top["handle"], &h) != nil || len(h) < 2 || json.Unmarshal(h[0], &first) != nil || len(first.Upstreams) != 1 || json.Unmarshal(top["match"], &match) != nil || len(match) == 0 || len(match[0].Host) != 1 {
		return raw, ""
	}
	dial := first.Upstreams[0].Dial
	addr, err := netip.ParseAddrPort(dial)
	if err != nil || !addr.Addr().IsLoopback() {
		return raw, ""
	}
	want, _ := json.Marshal(wakeHandler(dial, match[0].Host[0]))
	if !sameJSON(want, h[0]) {
		return raw, ""
	}
	top["handle"], _ = json.Marshal(h[1:])
	body, _ := json.Marshal(top)
	return body, dial
}

// PreviewRequests uses Caddy's per-host Prometheus counters on its private
// admin socket. Sum only the terminal proxy's series, once per request.
func (c *Caddy) PreviewRequests(ctx context.Context) (ingress.PreviewTraffic, error) {
	if err := c.previewMetrics(ctx); err != nil {
		return ingress.PreviewTraffic{}, err
	}
	c.previewMu.Lock()
	defer c.previewMu.Unlock()
	sample, err := c.previewTraffic(ctx)
	if err != nil {
		return ingress.PreviewTraffic{}, err
	}
	c.previewLast = sample
	sample.BeforeReload = c.previewActive
	c.previewActive = nil
	return sample, nil
}

// A request can arrive and its counter disappear entirely between samples.
// Retain activity, not every intermediate counter set. A failed scrape must
// never prevent an unrelated route or certificate update.
func (c *Caddy) beforePreviewReload(ctx context.Context) {
	c.previewMu.Lock()
	defer c.previewMu.Unlock()
	if c.previewLast.Counts == nil {
		return
	}
	sample, err := c.previewTraffic(ctx)
	if err != nil {
		return
	}
	for host := range sample.Counts {
		if sample.Active(host, c.previewLast.Generation, c.previewLast.Counts[host]) {
			if c.previewActive == nil {
				c.previewActive = map[string]bool{}
			}
			c.previewActive[host] = true
		}
	}
	c.previewLast = sample
}

func (c *Caddy) previewTraffic(ctx context.Context) (ingress.PreviewTraffic, error) {
	body, _, err := c.call(ctx, http.MethodGet, "/metrics", nil, nil)
	if err != nil {
		return ingress.PreviewTraffic{}, err
	}
	if len(body) >= maxConfigFile {
		return ingress.PreviewTraffic{}, errors.New("the request counts from Caddy were truncated")
	}
	traffic := ingress.PreviewTraffic{Counts: map[string]uint64{}}
	// A proxied request is counted under the route's first handler, which is
	// the step that logs its upstream (upstreamStep) in a route written since,
	// and the proxy in one written before: the larger of the two, by host, is
	// right whichever Caddy instruments.
	logged := map[string]uint64{}
	for raw := range bytes.Lines(body) {
		if value, ok := bytes.CutPrefix(raw, []byte("caddy_config_last_reload_success_timestamp_seconds ")); ok {
			traffic.Generation = strings.TrimSpace(string(value))
			continue
		}
		if !bytes.HasPrefix(raw, []byte("caddy_http_requests_total{")) {
			continue
		}
		labels, value, ok := strings.Cut(strings.TrimSpace(string(raw)), "} ")
		proxied, step := strings.Contains(labels, `handler="reverse_proxy"`), strings.Contains(labels, `handler="log_append"`)
		if !ok || !proxied && !step {
			continue
		}
		_, host, ok := strings.Cut(labels, `host="`)
		if !ok {
			continue
		}
		host, _, _ = strings.Cut(host, `"`)
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return ingress.PreviewTraffic{}, err
		}
		if step {
			logged[strings.ToLower(host)] += uint64(n)
		} else {
			traffic.Counts[strings.ToLower(host)] += uint64(n)
		}
	}
	for host, n := range logged {
		traffic.Counts[host] = max(traffic.Counts[host], n)
	}
	return traffic, nil
}

// Existing installations keep their last Caddy config across upgrades. Enable
// metrics only on servers running previews, at the app level where Caddy sees
// the configured hosts. The deprecated server setting groups them as _other.
func (c *Caddy) previewMetrics(ctx context.Context) error {
	const path = "/config/apps/http/metrics"
	raw, _, err := c.call(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	var metrics struct {
		PerHost bool `json:"per_host"`
	}
	if err := json.Unmarshal(raw, &metrics); err != nil {
		return err
	}
	if metrics.PerHost {
		return nil
	}
	_, _, err = c.call(ctx, http.MethodPost, path, []byte(`{"per_host":true}`), nil)
	if err == nil {
		c.keepRunning(ctx)
	}
	return err
}
