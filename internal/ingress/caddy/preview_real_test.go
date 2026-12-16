// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/ingress"
)

// On real Caddy, a preview route strips any Domain attribute from Set-Cookie
// response headers (so cookies stay host-only and cannot leak to sibling previews
// or the parent zone), forces X-Robots-Tag: noindex, and reads back cleanly
// without drift (ADR 0139, section 4).
func TestPreviewCookieIsolationAndNoindexOnRealCaddy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "sid=abc123; Path=/; Domain=.preview.example.com; HttpOnly; Secure")
		w.Header().Add("Set-Cookie", "prefs=dark; domain=foo.preview.example.com; SameSite=Lax")
		w.Header().Add("Set-Cookie", "plain=ok; Path=/")
		w.Header().Set("X-Robots-Tag", "index, follow")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(upstream.Close)
	dial := strings.TrimPrefix(upstream.URL, "http://")

	c := startCaddy(t)
	const domain = "branch-login.preview.example.com"
	r := ingress.Route{
		ID:        "dockwell.env_prv1.web",
		Domain:    domain,
		Upstreams: []string{dial},
		Preview:   true,
	}
	put(t, c, r)

	res := c.waitServing(t, domain, "/")
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("X-Robots-Tag"); got != "noindex" {
		t.Errorf("X-Robots-Tag = %q, want noindex", got)
	}
	cookies := res.Header.Values("Set-Cookie")
	if len(cookies) != 3 {
		t.Fatalf("Set-Cookie headers = %v, want 3 cookies", cookies)
	}
	for _, sc := range cookies {
		if strings.Contains(strings.ToLower(sc), "domain=") {
			t.Errorf("Set-Cookie still carries Domain attribute: %q", sc)
		}
	}
	if !strings.Contains(cookies[0], "sid=abc123") || !strings.Contains(cookies[0], "HttpOnly") {
		t.Errorf("first Set-Cookie lost value or attributes: %q", cookies[0])
	}
	if !strings.Contains(cookies[1], "prefs=dark") || !strings.Contains(cookies[1], "SameSite=Lax") {
		t.Errorf("second Set-Cookie lost value or attributes: %q", cookies[1])
	}
	if cookies[2] != "plain=ok; Path=/" {
		t.Errorf("third Set-Cookie changed unexpectedly: %q", cookies[2])
	}
	routes, err := c.Routes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, got := range routes {
		if got.ID != r.ID {
			continue
		}
		found = true
		if got.Edited || !got.Preview || got.Domain != domain || len(got.Upstreams) != 1 || got.Upstreams[0] != dial {
			t.Errorf("Caddy's %s read back as %+v, want Preview=true Edited=false Domain=%s Upstreams=[%s]", r.ID, got, domain, dial)
		}
	}
	if !found {
		t.Fatalf("Caddy did not return route %s", r.ID)
	}
}

func TestPreviewWakerOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	const host = "sleep.preview.example.com"
	r := ingress.Route{ID: "dockwell.env_sleep.web", Domain: host, Preview: true, Upstreams: []string{seenApp(t)}}
	put(t, c, r)
	res := c.waitServing(t, host, "/")
	_ = res.Body.Close()
	counts, err := c.PreviewRequests(t.Context())
	if err != nil || counts.Counts[host] == 0 || counts.Generation == "" {
		b, _, _ := c.call(t.Context(), "GET", "/metrics", nil, nil)
		for _, l := range strings.Split(string(b), "\n") {
			if strings.Contains(l, "reload") {
				t.Log(l)
			}
		}
		t.Fatalf("counts %v: %v", counts, err)
	}
	wake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != host || req.URL.RawQuery != "" || req.Method != http.MethodGet || req.URL.Path != "/wake" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Errorf("unexpected wake request %v", req)
		}
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer wake.Close()
	m := &ingress.Manager{Proxy: c.Caddy}
	r.Waker = strings.TrimPrefix(wake.URL, "http://")
	if err := m.PreviewWaker(t.Context(), "env_sleep", r.Waker); err != nil {
		t.Fatal(err)
	}
	routes, err := c.Routes(t.Context())
	if err != nil || len(routes) != 1 || routes[0].Edited || routes[0].Waker != r.Waker {
		t.Fatalf("sleeping routes %+v: %v", routes, err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+host+"/account?private", strings.NewReader("private"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer private")
	req.Header.Set("Cookie", "session=private")
	res, err = c.client(host).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "5" {
		t.Fatalf("waker: %v", res)
	}
	if err := m.PreviewWaker(t.Context(), "env_sleep", ""); err != nil {
		t.Fatal(err)
	}
	res = c.waitServing(t, host, "/")
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("restored: %v", res)
	}
}

func TestPreviewActivityAcrossUnrelatedReloadOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	const host = "activity.preview.example.com"
	r := ingress.Route{ID: "dockwell.env_activity.web", Domain: host, Preview: true, Upstreams: []string{seenApp(t)}}
	put(t, c, r)
	read := func() ingress.PreviewTraffic {
		for range 4 {
			res := c.waitServing(t, host, "/")
			_ = res.Body.Close()
		}
		got, err := c.PreviewRequests(t.Context())
		if err != nil || got.Counts[host] != 4 {
			t.Fatalf("traffic: %+v, %v", got, err)
		}
		return got
	}
	before := read()
	put(t, c, ingress.Route{ID: "dockwell.env_other.web", Domain: "other.preview.example.com", Preview: true, Upstreams: r.Upstreams})
	after := read()
	if !after.Active(host, before.Generation, before.Counts[host]) || after.Active(host, after.Generation, 4) {
		t.Fatalf("lost activity across reload: %+v -> %+v", before, after)
	}
}

func TestPreviewActivityBeforeReloadWithoutLaterRequestOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	const host = "before.preview.example.com"
	r := ingress.Route{ID: "dockwell.env_before.web", Domain: host, Preview: true, Upstreams: []string{seenApp(t)}}
	put(t, c, r)
	m := &ingress.Manager{Proxy: c.Caddy}
	sample := func() ingress.PreviewTraffic {
		t.Helper()
		traffic, err := m.PreviewRequests(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return traffic
	}
	before := sample()
	res := c.waitServing(t, host, "/")
	_ = res.Body.Close()
	for _, name := range []string{"one", "two"} {
		put(t, c, ingress.Route{ID: "dockwell.env_" + name + ".web", Domain: name + ".preview.example.com", Preview: true, Upstreams: r.Upstreams})
	}
	after := sample()
	if after.Counts[host] != 0 || !after.Active(host, before.Generation, before.Counts[host]) {
		t.Fatalf("lost pre-reload request: %+v", after)
	}
	if sample().Active(host, after.Generation, 0) {
		t.Fatal("counted the request twice")
	}
}
