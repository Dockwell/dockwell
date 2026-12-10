// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/signin"
	"github.com/dockwell/dockwell/internal/ingress"
)

func TestCaddyAgentChecksRenderShortKeepAlivePools(t *testing.T) {
	dial := "unix//run/dockwell/signin.sock"
	r := ingress.Route{
		ID: "dockwell.shop.private", SignIn: dial, Setup: dial,
		RateLimit: &ingress.RateLimit{RequestsPerMinute: 60, Dial: dial},
	}
	for _, tc := range []struct {
		name string
		step handler
		asks int
	}{
		{"sign-in", signInGate(r, true), 3},
		{"rate limit", rateLimitAsk(r, true), 1},
		{"setup", setupAsk(r, true), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := json.Marshal(tc.step)
			if err != nil {
				t.Fatal(err)
			}
			if got := bytes.Count(rendered, []byte(`"keep_alive":{"idle_timeout":"750ms","max_idle_conns_per_host":2}`)); got != tc.asks {
				t.Errorf("got %d short idle pools, want %d", got, tc.asks)
			}
		})
	}
}

func TestSignedInRequestWaitsForAgentOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	const domain = "restart.example.com"
	route := ingress.Route{ID: "dockwell.shop.restart", Domain: domain, Upstreams: []string{seenApp(t)}, SignIn: c.SignInDial()}
	policy := &resourcev1.RouteSignIn{
		Emails: []string{"mira@example.com"},
		Filled: &resourcev1.RouteSignInProvider{Issuer: "https://auth.example.com", ClientId: "example"},
	}
	keep := &signin.Keep{Dir: t.TempDir()}
	if err := keep.Put(route.ID, domain, "", policy); err != nil {
		t.Fatal(err)
	}
	r, _ := keep.Route(route.ID)
	now := time.Now()
	value, err := signin.SealSession(r.Key, signin.Session{
		Route: r.ID, Email: "mira@example.com", Subject: "ci", Made: now, Ends: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	name, _ := signin.Names(r.ID)
	addr := "https://" + domain + "/"
	browser := c.browser(t, domain)
	browser.Jar = nil
	cookie := map[string]string{"Cookie": name + "=" + value}

	path := SignInSocket(c.Dir)
	// The previous agent ignores the session-check header and still serves
	// this config using the existing forward-auth exchange.
	previous := &signin.Server{Routes: keep.Route}
	stop, err := startAgentCheckSocket(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(signin.SessionCheckHeader)
		previous.ServeHTTP(w, r)
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	put(t, c, route)
	c.waitServing(t, domain, "/").Body.Close()
	if got := visit(t, browser, http.MethodGet, addr, cookie); got.status != http.StatusOK {
		t.Fatalf("signed-in route before restart: %d", got.status)
	}
	stop()
	restored := &signin.Keep{Dir: keep.Dir}
	if err := restored.Restore(route.ID, domain, "", policy); err != nil {
		t.Fatal(err)
	}
	// A POST gets the same session wait as a navigation and still reaches the app.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, addr, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: name, Value: value})
	res, stop := throughAgentRestart(t, browser, req, path, &signin.Server{Routes: restored.Route})
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		t.Fatalf("signed-in request during restart: %d, want 200", res.StatusCode)
	}
	if got := who(t, res); got["user"] != "mira@example.com" || got["subject"] != "ci" || got["cookie"] != "" {
		t.Fatalf("app received %v after the restart", got)
	}
	invalid := map[string]string{"Cookie": name + "=invalid"}
	if got := visit(t, browser, http.MethodPost, addr, invalid); got.status != http.StatusUnauthorized {
		t.Fatalf("invalid session after restart: %d, want 401", got.status)
	}
	stop()

	start := time.Now()
	if got := visit(t, browser, http.MethodGet, addr, cookie); got.status != http.StatusBadGateway {
		t.Fatalf("with the agent down: %d, want 502", got.status)
	}
	if duration := time.Since(start); duration < 10*time.Second || duration > 12*time.Second {
		t.Errorf("the unavailable socket took %v, want about 10 s", duration)
	}
	start = time.Now()
	if got := visit(t, browser, http.MethodGet, "https://"+domain+signin.Prefix+"out", cookie); got.status != http.StatusBadGateway {
		t.Fatalf("sign-out with the agent down: %d, want 502", got.status)
	}
	if duration := time.Since(start); duration > 2*time.Second {
		t.Errorf("sign-out waited for socket retries: %v", duration)
	}
}

func TestRateLimitedRequestWaitsForAgentOnRealCaddy(t *testing.T) {
	c, up := startReal(t)
	r := ingress.Route{
		ID: "dockwell.shop.limit", Domain: "limit.example.com", Upstreams: []string{up}, Plain: true, PlainForAnyone: true,
		RateLimit: &ingress.RateLimit{RequestsPerMinute: 1, Dial: c.SignInDial()},
	}
	if err := c.PutRoute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	path := SignInSocket(c.Dir)
	client := &http.Client{Timeout: 12 * time.Second}
	request := func() *http.Request {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", c.HTTPPort), http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = r.Domain
		return req
	}
	assertStatus := func(res *http.Response, want int) {
		t.Helper()
		_, _ = io.Copy(io.Discard, res.Body)
		if res.StatusCode != want || (want == http.StatusTooManyRequests && res.Header.Get("Retry-After") == "") {
			t.Fatalf("rate check got %d with Retry-After=%q, want %d", res.StatusCode, res.Header.Get("Retry-After"), want)
		}
	}
	hit := func(want int) {
		t.Helper()
		res, err := client.Do(request())
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		assertStatus(res, want)
	}
	stop, err := startAgentCheckSocket(path, &signin.Server{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	hit(http.StatusOK)
	hit(http.StatusTooManyRequests)
	stop()

	// A new agent starts with an empty set of buckets. Once its one token has
	// gone to the waiting request, the next request must be refused again.
	res, _ := throughAgentRestart(t, client, request(), path, &signin.Server{})
	defer res.Body.Close()
	assertStatus(res, http.StatusOK)
	hit(http.StatusTooManyRequests)
}

func TestProtectedRoutesShareTheAgentSocketOnRealCaddy(t *testing.T) {
	c, up := startReal(t)
	var routes []ingress.Route
	for i := range 40 {
		routes = append(routes, ingress.Route{
			ID: fmt.Sprintf("dockwell.shop.limit%d", i), Domain: fmt.Sprintf("limit%d.example.com", i),
			Upstreams: []string{up}, Plain: true, PlainForAnyone: true,
			RateLimit: &ingress.RateLimit{RequestsPerMinute: 60, Dial: c.SignInDial()},
		})
	}
	if err := c.PutRoutes(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	stop, err := startAgentCheckSocket(SignInSocket(c.Dir), &signin.Server{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	client := &http.Client{Timeout: 2 * time.Second}
	for _, r := range routes {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", c.HTTPPort), http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = r.Domain
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", r.Domain, err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s got %d, want 200", r.Domain, res.StatusCode)
		}
	}
}

func TestCaddyDoesNotReplayAnAgentCheckItAlreadySent(t *testing.T) {
	c, up := startReal(t)
	r := ingress.Route{
		ID: "dockwell.shop.limit", Domain: "limit.example.com", Upstreams: []string{up},
		Plain: true, PlainForAnyone: true, RateLimit: &ingress.RateLimit{RequestsPerMinute: 60, Dial: c.SignInDial()},
	}
	if err := c.PutRoute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	var asks atomic.Int32
	stop, err := startAgentCheckSocket(SignInSocket(c.Dir), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asks.Add(1) == 1 {
			panic("the agent ended the connection after receiving the check")
		}
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", c.HTTPPort), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = r.Domain
	client := &http.Client{Timeout: 12 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadGateway || asks.Load() != 1 {
		t.Fatalf("status %d after %d checks, want 502 from one check", res.StatusCode, asks.Load())
	}
}

func startAgentCheckSocket(path string, server http.Handler) (func(), error) {
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = signin.Serve(ln, server, 10*time.Second, slog.New(slog.DiscardHandler))
	}()
	return func() {
		_ = ln.Close()
		<-done
	}, nil
}

// Send the HTTP request while the listener is down. Restart the agent after
// Caddy has had time to try the socket.
func throughAgentRestart(t *testing.T, client *http.Client, req *http.Request, path string, server *signin.Server) (*http.Response, func()) {
	t.Helper()
	sent := make(chan struct{}, 1)
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) {
		select {
		case sent <- struct{}{}:
		default:
		}
	}}
	requestDone := make(chan struct{})
	type restarted struct {
		stop func()
		err  error
	}
	ready := make(chan restarted, 1)
	go func() {
		select {
		case <-sent:
			time.Sleep(350 * time.Millisecond)
			stop, err := startAgentCheckSocket(path, server)
			ready <- restarted{stop, err}
		case <-requestDone:
			ready <- restarted{}
		}
	}()
	res, err := client.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil {
		close(requestDone)
	}
	listener := <-ready
	if listener.stop != nil {
		t.Cleanup(listener.stop)
	}
	if err != nil || listener.err != nil {
		if res != nil {
			_ = res.Body.Close()
		}
		t.Fatalf("request error %v, restart error %v", err, listener.err)
	}
	return res, listener.stop
}
