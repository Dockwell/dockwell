// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"

	"github.com/dockwell/dockwell/internal/ingress"
)

// ProbeWait bounds one look at whether a server serves a domain, as an
// agent's look for it is bounded.
const ProbeWait = ingress.LookWait

// ProbeDomain says whether a server serves a domain as a visitor finds it: an HTTPS
// request with the domain's name, to the server's address, for each of the domain's
// fleet routes' paths, gets a certificate valid for the domain and an answer from
// the route. Not a 502, 503 or 504, which is what a route with nothing behind it,
// or one held or closed, answers, and not the proxy's own answer for what no route
// covers, which says so in NoSiteHeader (ADR 0120). roots are what the certificate
// is checked against; nil is the system's. port is 443 unless a test's.
func ProbeDomain(ctx context.Context, address, port, domain string, paths []string, roots *x509.CertPool) bool {
	if port == "" {
		port = "443"
	}
	ctx, cancel := context.WithTimeout(ctx, ProbeWait)
	defer cancel()
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(address, port))
		},
		TLSClientConfig: &tls.Config{ServerName: domain, RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range ingress.LookPaths(paths) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ingress.LookURL(domain, path), http.NoBody)
		if err != nil {
			return false
		}
		req.Header.Set("User-Agent", "Dockwell-fleet-ingress-check")
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		_ = res.Body.Close()
		if ok, _ := ingress.LookAnswer(res.StatusCode, res.Header); !ok {
			return false
		}
	}
	return true
}
