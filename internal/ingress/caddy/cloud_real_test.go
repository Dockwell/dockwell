// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
)

func TestCloudEntryTrustsOnlyItsLoadBalancerOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	const domain = "app.example.com"
	put(t, c, aRoute("dockwell.env.www", domain, "", backend(t, "web")))
	res := c.waitServing(t, domain, "/who")
	_ = res.Body.Close()
	if err := c.SetProxyProtocol(t.Context(), []string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	client := func(source string, proxy bool) *http.Client {
		client := c.client(domain)
		tr, ok := client.Transport.(*http.Transport)
		if !ok {
			t.Fatal("the real Caddy fixture has no HTTP transport")
		}
		t.Cleanup(tr.CloseIdleConnections)
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}}
			conn, err := d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", c.tls))
			if err == nil && proxy {
				_, err = io.WriteString(conn, "PROXY TCP4 198.51.100.12 203.0.113.7 34567 443\r\n")
				if err != nil {
					_ = conn.Close()
				}
			}
			return conn, err
		}
		return client
	}
	url := "https://" + domain + "/who"
	res, err := client("127.0.0.1", true).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	seen := who(t, res)
	if seen["xff"] != "198.51.100.12" || seen["proto"] != "https" {
		t.Errorf("forwarded client and protocol = %q and %q", seen["xff"], seen["proto"])
	}
	if res, err := client("127.0.0.2", true).Get(url); err == nil {
		_ = res.Body.Close()
		t.Error("an untrusted source supplied a PROXY header")
	}
	res, err = client("127.0.0.2", false).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	if got := who(t, res)["xff"]; got != "127.0.0.2" {
		t.Errorf("direct client = %q, want 127.0.0.2", got)
	}
	if err := c.SetProxyProtocol(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if res, err := client("127.0.0.1", true).Get(url); err == nil {
		_ = res.Body.Close()
		t.Error("the previous load balancer could still supply a PROXY header")
	}
}

func TestCloudEntryTrustFollowsARecreatedHTTPListenerOnRealCaddy(t *testing.T) {
	c := startPlain(t)
	const domain = "app.example.net"
	const id = "dockwell.env.www"
	upstream := backend(t, "web")
	route := plainRoute(id, domain, upstream)
	route.PlainForAnyone = true
	put(t, c, route)
	if err := c.SetProxyProtocol(t.Context(), []string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteRoute(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	put(t, c, route)
	if direct := c.plainGet(t, domain, "/who", nil); direct.status != http.StatusOK {
		t.Fatalf("the recreated route did not answer directly: %d, %s", direct.status, direct.body)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		dialer := &net.Dialer{}
		conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", c.http))
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(conn, "PROXY TCP4 198.51.100.12 203.0.113.7 34567 80\r\n"); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/who", c.http), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = domain
	client := &http.Client{Transport: transport}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		t.Fatalf("recreated HTTP listener replied %d: %s", res.StatusCode, body)
	}
	if seen := who(t, res); seen["xff"] != "198.51.100.12" || seen["proto"] != "http" {
		t.Fatalf("recreated HTTP listener forwarded %v", seen)
	}
}
