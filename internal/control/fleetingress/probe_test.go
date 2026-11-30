// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dockwell/dockwell/internal/ingress"
)

// A server serves a domain when an HTTPS request with its name gets the domain's
// certificate and the route's answer; one whose route has nothing it can reach, as
// with the private network broken, answers 502; one without the domain's
// certificate, as before it's given it, fails the handshake (the review's H2).
func TestAServerServesADomainOnlyWithItsCertificateAndAnAnswer(t *testing.T) {
	serve := func(status int) (address, port string, roots *x509.CertPool) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(srv.Close)
		host, p, err := net.SplitHostPort(srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		pool.AddCert(srv.Certificate())
		return host, p, pool
	}
	a, p, roots := serve(http.StatusOK)
	// httptest's certificate is for example.com.
	if !ProbeDomain(t.Context(), a, p, "example.com", nil, roots) {
		t.Error("a server with the domain's certificate and an answer reads as not serving it")
	}
	if ProbeDomain(t.Context(), a, p, "shop.example.org", nil, roots) {
		t.Error("a server without the domain's certificate reads as serving it")
	}
	if ProbeDomain(t.Context(), a, p, "example.com", nil, x509.NewCertPool()) {
		t.Error("a certificate nobody trusts reads as serving the domain")
	}
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		a, p, roots := serve(status)
		if ProbeDomain(t.Context(), a, p, "example.com", nil, roots) {
			t.Errorf("a route answering %d reads as serving the domain", status)
		}
	}
	// An app's own answer, as a redirect or a 404, is an answer.
	for _, status := range []int{http.StatusFound, http.StatusNotFound, http.StatusInternalServerError} {
		a, p, roots := serve(status)
		if !ProbeDomain(t.Context(), a, p, "example.com", nil, roots) {
			t.Errorf("a route answering %d reads as not serving the domain", status)
		}
	}
	if ProbeDomain(t.Context(), "127.0.0.1", "1", "example.com", nil, roots) {
		t.Error("a port that takes no connection reads as serving the domain")
	}
}

// N10: the proxy's own answer for what no route covers isn't the route's, though
// it's a 404 as an app's can be, and each route of the domain answers at its path.
func TestTheProxysNoSiteAnswerIsntServing(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || r.URL.Path == "/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set(ingress.NoSiteHeader, "1")
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	if !ProbeDomain(t.Context(), host, port, "example.com", []string{"", "/api"}, roots) {
		t.Error("a server whose routes answer at their paths reads as not serving the domain")
	}
	if ProbeDomain(t.Context(), host, port, "example.com", []string{"", "/shop"}, roots) {
		t.Error("a server without one of the domain's routes reads as serving it")
	}
}
