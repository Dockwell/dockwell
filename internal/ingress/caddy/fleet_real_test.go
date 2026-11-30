// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/ingress"
)

// Fleet ingress on real Caddy (ADR 0120): a fleet route balances across its own
// replica and two on other servers, here three servers on loopback standing in for
// replicas reached over the private network.

// fleetRoute is a fleet route that dials its own replica and two others.
func fleetRoute(local string, remote ...string) ingress.Route {
	r := aRoute("dockwell.env.www", "app.example.net", "", local)
	r.Remote, r.Balance = remote, &ingress.Balance{}
	return r
}

// counted is a replica that counts what it served.
type counted struct {
	dial   string
	served atomic.Int64
	srv    *httptest.Server
}

func replica(t *testing.T, name string) *counted {
	t.Helper()
	c := &counted{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.served.Add(1)
		if r.URL.Path == "/slow" {
			time.Sleep(100 * time.Millisecond)
		}
		_, _ = io.WriteString(w, name)
	}))
	t.Cleanup(c.srv.Close)
	c.dial = strings.TrimPrefix(c.srv.URL, "http://")
	return c
}

func TestAFleetRouteBalancesAcrossReplicasOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	a, b, d := replica(t, "a"), replica(t, "b"), replica(t, "d")
	put(t, c, fleetRoute(a.dial, b.dial, d.dial))
	res := c.waitServing(t, "app.example.net", "/")
	_ = res.Body.Close()

	// It reads back as Dockwell wrote it: balanced, with every replica it dials.
	routes, err := c.Routes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(routes, func(r ingress.Route) bool { return r.ID == "dockwell.env.www" })
	if i < 0 || routes[i].Edited || routes[i].Balance == nil || routes[i].Balance.Sticky || len(routes[i].Upstreams) != 3 {
		t.Fatalf("the fleet route reads back as %+v", routes)
	}

	client := c.client("app.example.net")
	var failed atomic.Int64
	var work sync.WaitGroup
	for range 6 {
		work.Go(func() {
			for range 50 {
				res, err := client.Get("https://app.example.net/slow")
				if err != nil || res.StatusCode != http.StatusOK {
					failed.Add(1)
					if res != nil {
						_ = res.Body.Close()
					}
					continue
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
			}
		})
	}
	work.Wait()
	if failed.Load() != 0 {
		t.Errorf("%d of 300 requests failed", failed.Load())
	}
	// Least connections, with six at a time over three replicas, spreads them all.
	for _, r := range []*counted{a, b, d} {
		if n := r.served.Load(); n < 30 {
			t.Errorf("%s served %d of 300 requests; least connections should spread them (a %d, b %d, d %d)", r.dial, n, a.served.Load(), b.served.Load(), d.served.Load())
		}
	}
}

func TestAStickyFleetRouteSendsAVisitorBackOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	a, b := replica(t, "a"), replica(t, "b")
	r := fleetRoute(a.dial, b.dial)
	r.Balance.Sticky = true
	put(t, c, r)
	res := c.waitServing(t, "app.example.net", "/")
	_ = res.Body.Close()
	routes, err := c.Routes(t.Context())
	if err != nil || len(routes) == 0 || routes[0].Edited || routes[0].Balance == nil || !routes[0].Balance.Sticky {
		t.Fatalf("the sticky route reads back as %+v, %v", routes, err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := c.client("app.example.net")
	client.Jar = jar
	seen := map[string]int{}
	for range 20 {
		res, err := client.Get("https://app.example.net/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		seen[string(body)]++
	}
	if len(seen) != 1 {
		t.Errorf("a visitor with the cookie reached %v, want one replica", seen)
	}
}

// A replica leaves as a rollout or a drain takes it: the ingress stops sending to
// it, what's on its way there finishes, and only then does it stop. Under load,
// not one request fails, and the drained replica gets none after it's taken out.
func TestADrainedReplicaFailsNoRequestOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	a, b, d := replica(t, "a"), replica(t, "b"), replica(t, "d")
	put(t, c, fleetRoute(a.dial, b.dial, d.dial))
	res := c.waitServing(t, "app.example.net", "/")
	_ = res.Body.Close()

	client := c.client("app.example.net")
	stop := make(chan struct{})
	var sent, failed atomic.Int64
	var failures sync.Map
	var work sync.WaitGroup
	for k := range 8 {
		path := "/"
		if k%2 == 0 {
			path = "/slow"
		}
		work.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				sent.Add(1)
				res, err := client.Get("https://app.example.net" + path)
				switch {
				case err != nil:
					failed.Add(1)
					failures.Store(err.Error(), true)
				case res.StatusCode != http.StatusOK:
					failed.Add(1)
					failures.Store(res.Status, true)
				}
				if res != nil {
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
				}
			}
		})
	}
	time.Sleep(time.Second)
	if b.served.Load() == 0 {
		t.Fatal("the replica to drain served nothing before it was drained")
	}

	// Drained: out of what the route dials, then waited on until nothing is on its
	// way there, as the control plane waits on every ingress, then stopped.
	put(t, c, fleetRoute(a.dial, d.dial))
	deadline := time.Now().Add(30 * time.Second)
	for {
		n, err := c.InFlight(t.Context(), b.dial)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still had %d connections 30 s after it was drained", b.dial, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
	after := b.served.Load()
	b.srv.Close()
	time.Sleep(time.Second)
	close(stop)
	work.Wait()
	if n := failed.Load(); n != 0 {
		var why []string
		failures.Range(func(k, _ any) bool { why = append(why, k.(string)); return true })
		t.Errorf("%d of %d requests failed across the drain: %s", n, sent.Load(), strings.Join(why, "; "))
	}
	if b.served.Load() != after {
		t.Errorf("the drained replica served %d more after its connections had ended", b.served.Load()-after)
	}
	t.Logf("%d requests across the drain, none failed; a %d, b %d (drained), d %d", sent.Load(), a.served.Load(), b.served.Load(), d.served.Load())
}

// A replica that drops a request mid-way: a GET goes once more, to another, and
// succeeds, as it's safe to send twice; the one that failed is passed over.
func TestAFailedRequestIsRetriedOnAnotherReplicaOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	good := replica(t, "good")
	var dropped atomic.Int64
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dropped.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}
	}))
	t.Cleanup(bad.Close)
	put(t, c, fleetRoute(strings.TrimPrefix(bad.URL, "http://"), good.dial))
	// Its certificate first, through the good replica alone.
	put(t, c, fleetRoute(good.dial))
	res := c.waitServing(t, "app.example.net", "/")
	_ = res.Body.Close()
	put(t, c, fleetRoute(strings.TrimPrefix(bad.URL, "http://"), good.dial))
	client := c.client("app.example.net")
	var failed int
	for range 40 {
		res, err := client.Get("https://app.example.net/")
		if err != nil || res.StatusCode != http.StatusOK {
			failed++
			if failed == 1 {
				t.Logf("the first failure: %v, %v", err, res)
			}
		}
		if res != nil {
			_ = res.Body.Close()
		}
	}
	// Caddy passes the replica over once it has failed three times; until then a
	// retry may pick it again, as least connections finds both idle.
	if failed > failsOut {
		t.Errorf("%d of 40 GETs failed with a replica dropping requests; past its first %d failures each should go to the other", failed, failsOut)
	}
	if dropped.Load() == 0 {
		t.Error("no request reached the replica that drops them, so nothing was retried")
	}
}

// An app's own 500, as on one broken page, is the app's: no replica is passed over
// for it, and the rest of the route goes on answering 200 (the re-check's N7). A
// replica answering as a gateway does, 502, is passed over once it has three times,
// and the agent reads that it failed (ADR 0120).
func TestAnAppsOwn500sPassOverNoReplicaOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	page := func(name string) *counted {
		r := &counted{}
		r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			r.served.Add(1)
			if req.URL.Path == "/broken" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, name)
		}))
		t.Cleanup(r.srv.Close)
		r.dial = strings.TrimPrefix(r.srv.URL, "http://")
		return r
	}
	a, b := page("a"), page("b")
	put(t, c, fleetRoute(a.dial, b.dial))
	res := c.waitServing(t, "app.example.net", "/")
	_ = res.Body.Close()
	client := c.client("app.example.net")
	for range 10 {
		res, err := client.Get("https://app.example.net/broken")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	for i := range 50 {
		res, err := client.Post("https://app.example.net/", "text/plain", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("request %d after the broken page answered %d; the app's own 500s shouldn't pass a replica over", i, res.StatusCode)
		}
	}
	if fails, err := c.UpstreamFails(t.Context()); err != nil || fails[a.dial]+fails[b.dial] != 0 {
		t.Errorf("Caddy counts the app's own 500s as failures: %v, %v", fails, err)
	}

	// A replica answering 502 to everything, as a gateway in front of nothing does.
	var gateway atomic.Int64
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gateway.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(bad.Close)
	badDial := strings.TrimPrefix(bad.URL, "http://")
	put(t, c, fleetRoute(badDial, a.dial))
	var gatewayAnswers int
	for range 40 {
		res, err := client.Get("https://app.example.net/")
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode == http.StatusBadGateway {
			gatewayAnswers++
		}
		_ = res.Body.Close()
	}
	if gateway.Load() == 0 {
		t.Fatal("no request reached the replica answering 502")
	}
	if gatewayAnswers > failsOut {
		t.Errorf("%d of 40 requests got the 502; past its first %d it should be passed over", gatewayAnswers, failsOut)
	}
	if fails, err := c.UpstreamFails(t.Context()); err != nil || fails[badDial] == 0 {
		t.Errorf("Caddy's counts say nothing of the replica answering 502: %v, %v", fails, err)
	}
}
