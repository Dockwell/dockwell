// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"syscall"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/netguard"
)

// ProbeTimeout is how long a probe waits for an answer: what a visitor would wait,
// and no more.
const ProbeTimeout = 5 * time.Second

// errLinkLocal refuses an address where a cloud keeps its metadata service (also used by app_ports.go).
var errLinkLocal = errors.New("that's a link-local address, where a cloud keeps its metadata service, so Dockwell doesn't ask it")

// probeDialer dials through the outbound guard at connect time so names that resolve
// to cloud metadata services, link-local, multicast, unspecified, broadcast, reserved
// or NAT64-encapsulated forbidden addresses are refused (N3). Private and loopback
// stay allowed here because Probe checks operator-named proxy URLs on private networks
// and local ports.
var probeDialer = netguard.Dialer(netguard.Options{Private: true, Loopback: true})

// Probe asks whether what a website sends to answers, from this server: a port as
// the ingress dials it, or a URL as a website's web server sends to it. It reads
// nothing of what answers but its status line.
func Probe(ctx context.Context, call *agentv1.ProbeCall) *agentv1.ProbeResult {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	if port := call.GetPort(); port != 0 {
		conn, err := probeDialer(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
		if err != nil {
			if errors.Is(err, syscall.ECONNREFUSED) {
				return &agentv1.ProbeResult{Said: fmt.Sprintf("nothing listens on port %d", port)}
			}
			return &agentv1.ProbeResult{Said: probeWords(err)}
		}
		_ = conn.Close()
		return &agentv1.ProbeResult{Answered: true, Said: fmt.Sprintf("something listens on port %d", port)}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, call.GetUrl(), http.NoBody)
	if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return &agentv1.ProbeResult{Said: "that isn't a URL to ask"}
	}
	req.Header.Set("User-Agent", "dockwell-probe")
	resp, err := probeClient(probeDialer, &tls.Config{MinVersion: tls.VersionTLS12}).Do(req)
	if err != nil {
		return &agentv1.ProbeResult{Said: probeWords(err)}
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
	_ = resp.Body.Close()
	return &agentv1.ProbeResult{Answered: resp.StatusCode < http.StatusInternalServerError, Said: resp.Status}
}

// probeClient is the client a probe asks with: through dial, which guards
// where it may connect, following no redirect and keeping no connection.
func probeClient(dial func(ctx context.Context, network, address string) (net.Conn, error), tlsConfig *tls.Config) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         dial,
			TLSClientConfig:     tlsConfig,
			TLSHandshakeTimeout: ProbeTimeout,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// FleetLook looks at a fleet domain at another server's address, as a visitor
// finds it (ADR 0147): for each path, one HTTPS GET with the domain's name, sent
// to the address through the probe's guarded dialer and client, its certificate
// checked against roots (nil is the system's) and its answer judged as the
// control plane judges its own looks. port is 443 unless a test's.
func FleetLook(ctx context.Context, call *agentv1.FleetLookCall, roots *x509.CertPool, port string) *agentv1.FleetLookResult {
	address, err := netip.ParseAddr(call.GetAddress())
	if err != nil || call.GetDomain() == "" {
		return &agentv1.FleetLookResult{Reason: "that isn't an address and a domain to look at"}
	}
	// As long as the control plane's own look waits, so the two judge alike.
	ctx, cancel := context.WithTimeout(ctx, ingress.LookWait)
	defer cancel()
	target := net.JoinHostPort(address.Unmap().String(), cmp.Or(port, "443"))
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return probeDialer(ctx, network, target)
	}
	client := probeClient(dial, &tls.Config{ServerName: call.GetDomain(), RootCAs: roots, MinVersion: tls.VersionTLS12})
	for _, path := range ingress.LookPaths(call.GetPaths()) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ingress.LookURL(call.GetDomain(), path), http.NoBody)
		if err != nil {
			return &agentv1.FleetLookResult{Reason: "that isn't a path to look at"}
		}
		req.Header.Set("User-Agent", "Dockwell-fleet-ingress-check")
		resp, err := client.Do(req)
		if err != nil {
			return &agentv1.FleetLookResult{Reason: probeWords(err)}
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if ok, why := ingress.LookAnswer(resp.StatusCode, resp.Header); !ok {
			return &agentv1.FleetLookResult{Reason: why}
		}
	}
	return &agentv1.FleetLookResult{Serving: true}
}

// LoopbackFleetLook is FleetLook for a server that asks nothing beyond itself, as
// under a test: it looks only at a loopback address, and answers nothing else.
func LoopbackFleetLook(ctx context.Context, call *agentv1.FleetLookCall) *agentv1.FleetLookResult {
	if a, err := netip.ParseAddr(call.GetAddress()); err != nil || !a.IsLoopback() {
		return nil
	}
	return FleetLook(ctx, call, nil, "")
}

// probeWords says why a probe found nothing, in a few words.
func probeWords(err error) string {
	var refused *netguard.Refused
	var dns *net.DNSError
	switch {
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &dns) && dns.IsNotFound:
		return "no such host: " + dns.Name
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return fmt.Sprintf("no answer in %d seconds", int(ProbeTimeout/time.Second))
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return "its certificate isn't valid: " + cert.Err.Error()
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err.Error()
	}
	return err.Error()
}

// LoopbackProbe is Probe for a server that asks nothing beyond itself, as under a
// test: a port on its loopback, and no URL elsewhere, as its name would be looked
// up. What it doesn't ask, it answers with nothing, which says nothing either way.
func LoopbackProbe(ctx context.Context, call *agentv1.ProbeCall) *agentv1.ProbeResult {
	if call.GetUrl() != "" {
		u, err := url.Parse(call.GetUrl())
		if err != nil {
			return nil
		}
		if ip, err := netip.ParseAddr(u.Hostname()); err != nil || !ip.IsLoopback() {
			return nil
		}
	}
	return Probe(ctx, call)
}
