// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/dockwell/dockwell/internal/ingress"
)

// A real connected UDP socket on the HTTPS port blocks Caddy's HTTP/3 listener,
// so Holders must detect it and Caddy must refuse to start when it is present (H6).
func TestConnectedUDPHolderBlocksRealCaddy(t *testing.T) {
	bin := needCaddy(t)
	httpPort, httpsPort := freePort(t), freePort(t)

	// Open a connected UDP socket bound to 127.0.0.1:httpsPort (kernel state 01).
	conn, err := net.DialUDP("udp4",
		&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: httpsPort},
		&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9},
	)
	if err != nil {
		t.Fatalf("DialUDP 127.0.0.1:%d: %v", httpsPort, err)
	}
	defer func() { _ = conn.Close() }()

	// Holders must classify this connected UDP socket as holding UDP httpsPort.
	held, err := (&ingress.Holders{PID: -1}).Of(t.Context(), []ingress.Port{{Number: httpsPort, UDP: true}})
	if err != nil {
		t.Fatalf("Holders.Of(UDP %d) = %v", httpsPort, err)
	}
	if len(held) == 0 || !slices.Contains(held[0].Addresses, netip.MustParseAddr("127.0.0.1")) {
		t.Fatalf("Holders.Of(UDP %d) = %+v, want connected UDP holder on 127.0.0.1", httpsPort, held)
	}

	// Real Caddy attempting a wildcard bind on :httpsPort fails to start because
	// HTTP/3 cannot bind the UDP port held by the connected socket.
	dir := shortDir(t)
	proc := &process{bin: bin, dir: dir}
	c := &Caddy{
		Dir: dir, Runtime: proc, HTTPPort: httpPort, HTTPSPort: httpsPort,
		issuerForTest:    map[string]any{"module": "internal"},
		startWaitForTest: 5 * time.Second,
	}
	t.Cleanup(func() { proc.stop(syscall.SIGKILL) })
	err = c.Start(t.Context(), nil, false)
	if err == nil {
		t.Fatal("real Caddy started despite connected UDP holder on HTTPS port")
	}
}

// Test-only HTTPListen/HTTPSListen overrides let CI run real Caddy beside a
// 127.0.0.2 listener, serving HTTPS (TCP and HTTP/3) on IPv4 and IPv6 as well
// as HTTP->HTTPS 308 redirects, and keeping those listeners across route reloads.
func TestListenOverrideBesideLoopbackAliasOnRealCaddy(t *testing.T) {
	bin := needCaddy(t)
	httpPort, httpsPort := freePort(t), freePort(t)
	httpPortStr, httpsPortStr := strconv.Itoa(httpPort), strconv.Itoa(httpsPort)

	// Hold 127.0.0.2 on TCP HTTP, TCP HTTPS, and UDP HTTPS to mirror a runner proxy.
	aliasHTTP, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.2", httpPortStr))
	if err != nil {
		t.Fatalf("bind alias HTTP: %v", err)
	}
	defer func() { _ = aliasHTTP.Close() }()
	aliasHTTPS, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.2", httpsPortStr))
	if err != nil {
		t.Fatalf("bind alias HTTPS TCP: %v", err)
	}
	defer func() { _ = aliasHTTPS.Close() }()
	aliasUDP, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.2", httpsPortStr))
	if err != nil {
		t.Fatalf("bind alias HTTPS UDP: %v", err)
	}
	defer func() { _ = aliasUDP.Close() }()

	// Require IPv6 assertions whenever the host supports IPv6 loopback.
	hasV6 := false
	if probe, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		hasV6 = true
		_ = probe.Close()
	}

	httpListen := []string{net.JoinHostPort("127.0.0.1", httpPortStr)}
	httpsListen := []string{net.JoinHostPort("127.0.0.1", httpsPortStr)}
	if hasV6 {
		httpListen = append(httpListen, "tcp6/"+net.JoinHostPort("::", httpPortStr))
		httpsListen = append(httpsListen, "tcp6/"+net.JoinHostPort("::", httpsPortStr))
	}

	dir := shortDir(t)
	proc := &process{bin: bin, dir: dir}
	c := &Caddy{
		Dir: dir, Runtime: proc,
		HTTPPort: httpPort, HTTPSPort: httpsPort,
		HTTPListen: httpListen, HTTPSListen: httpsListen,
		issuerForTest: map[string]any{"module": "internal"},
	}
	t.Cleanup(func() { proc.stop(syscall.SIGKILL) })
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	if err := c.Start(ctx, nil, false); err != nil {
		out, _ := os.ReadFile(filepath.Join(dir, "caddy.out"))
		t.Fatalf("Start with listen override failed: %v\n%s", err, out)
	}

	rc := &realCaddy{Caddy: c, proc: proc, http: httpPort, tls: httpsPort}
	put(t, rc, aRoute("dockwell.env.www", "app.example.net", "", backend(t, "web")))
	res := rc.waitServing(t, "app.example.net", "/who")
	defer func() { _ = res.Body.Close() }()
	if got := who(t, res); got["name"] != "web" {
		t.Fatalf("IPv4 TCP HTTPS answered %v, want web", got)
	}

	// HTTP -> HTTPS 308 redirect on 127.0.0.1:httpPort.
	noFollow := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/who", httpPort), http.NoBody)
	req.Host = "app.example.net"
	redir, err := noFollow.Do(req)
	if err != nil {
		t.Fatalf("HTTP redirect request failed: %v", err)
	}
	_ = redir.Body.Close()
	if redir.StatusCode != http.StatusPermanentRedirect {
		t.Errorf("HTTP redirect status = %d, want 308", redir.StatusCode)
	}

	// Exercise HTTP/3 over IPv4 loopback.
	checkH3 := func(dialAddr string) {
		t.Helper()
		tr := &http3.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "app.example.net", NextProtos: []string{http3.NextProtoH3}},
			Dial: func(ctx context.Context, _ string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
				return quic.DialAddr(ctx, dialAddr, tlsCfg, cfg)
			},
		}
		defer func() { _ = tr.Close() }()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://app.example.net/who", http.NoBody)
		res, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("HTTP/3 to %s failed: %v", dialAddr, err)
		}
		if got := who(t, res); got["name"] != "web" {
			t.Errorf("HTTP/3 to %s answered %v, want web", dialAddr, got)
		}
	}
	checkH3(net.JoinHostPort("127.0.0.1", httpsPortStr))

	// Mandatory IPv6 checks (TCP HTTPS and HTTP/3) on IPv6-capable hosts.
	if hasV6 {
		v6Client := &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "app.example.net"},
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "tcp6", net.JoinHostPort("::1", httpsPortStr))
				},
			},
		}
		res, err := v6Client.Get("https://app.example.net/who")
		if err != nil {
			t.Fatalf("IPv6 TCP HTTPS failed: %v", err)
		}
		if got := who(t, res); got["name"] != "web" {
			t.Errorf("IPv6 TCP HTTPS answered %v, want web", got)
		}
		checkH3(net.JoinHostPort("::1", httpsPortStr))
	}

	// Adding a second route must preserve the explicit override listen lists (never falling back to wildcard).
	put(t, rc, aRoute("dockwell.env.api", "api.example.net", "", backend(t, "api")))
	res2 := rc.waitServing(t, "api.example.net", "/who")
	defer func() { _ = res2.Body.Close() }()
	if got := who(t, res2); got["name"] != "api" {
		t.Fatalf("second route answered %v, want api", got)
	}
	servers, _, up, err := c.readServers(t.Context())
	if err != nil || !up {
		t.Fatalf("readServers = up:%v err:%v", up, err)
	}
	for name, want := range map[string][]string{serverName: httpsListen, httpServerName: httpListen} {
		var srv struct {
			Listen []string `json:"listen"`
		}
		if err := json.Unmarshal(servers[name], &srv); err != nil {
			t.Fatalf("unmarshal server %s: %v", name, err)
		}
		if !slices.Equal(srv.Listen, want) {
			t.Errorf("server %s listen = %v, want %v", name, srv.Listen, want)
		}
	}
}
