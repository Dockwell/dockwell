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
