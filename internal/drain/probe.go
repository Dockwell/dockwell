// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/url"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/netguard"
)

// Probe uses the delivery policy and protocol. A private address gets a TLS
// handshake alone until approval returns a live grant for this exact spec.
func Probe(ctx context.Context, spec *r.ConnectionSpec, metrics, noLogs bool, policy netguard.DrainPolicy, memory *Memory, zip *Compressor, approval func() context.Context) *a.DrainCheckResult {
	fail := &a.DrainCheckResult{Code: "policy"}
	u, err := url.Parse(Endpoint(spec))
	if err != nil || u.User != nil || u.Scheme != "https" && (u.Scheme != "tls" || spec.GetSyslog() == nil) {
		return fail
	}

	opts, err := policy.Options(ctx, true)
	if err != nil {
		return fail
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil || len(ips) == 0 {
		return fail
	}
	private := false
	for _, ip := range ips {
		if netguard.ForbiddenAtDial(ip, opts) != "" {
			return fail
		}
		private = private || netguard.ForbiddenAtDial(ip, netguard.Options{}) != ""
	}
	// What a worker holds for its connection, the gRPC framing and receipt
	// included.
	conn := TLSBytes + KindBytes(spec)
	if GRPC(spec) {
		conn += H2Bytes + ReceiptInflate
	}
	if !memory.Take(conn) {
		return &a.DrainCheckResult{Code: "limit"}
	}
	defer memory.Give(conn)
	// A private check may authenticate only against a current, approved
	// grant with exactly these credentials. Keep Private set even after
	// success so another plan still has to request approval.
	var approved context.Context
	if private {
		approved = approval()
	}
	if private && approved == nil {
		port := u.Port()
		if port == "" {
			port = "443"
		}
		conn, err := policy.Dialer(true)(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
		if err != nil {
			return fail
		}
		defer conn.Close()
		cfg := &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
		if ca := spec.GetSyslog().GetCa(); ca != "" && len(ca) <= MaxSyslogCA {
			cfg.RootCAs = x509.NewCertPool()
			cfg.RootCAs.AppendCertsFromPEM([]byte(ca))
		}
		hs, cancel := context.WithTimeout(ctx, HandshakeTimeout)
		defer cancel()
		if tls.Client(conn, cfg).HandshakeContext(hs) != nil {
			return fail
		}
		return &a.DrainCheckResult{Passed: true, Private: true, Code: "private"}
	}
	if approved != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(approved, cancel)
		defer stop()
		if approved.Err() != nil {
			return fail
		}
	}
	sender := Sender{Spec: spec, Client: ClientFor(spec, policy.Dialer(private)), Zip: zip, Memory: memory, Dial: policy.Dialer(private)}
	defer sender.Client.CloseIdleConnections()
	defer sender.Close()
	result := sender.CheckSources(ctx, !noLogs, metrics)
	if private && result.Sent == 1 {
		result.Code = "accepted"
	}
	return &a.DrainCheckResult{Passed: result.Sent == 1, Private: private, Code: result.Code, Reads: result.Reads, Legacy: result.Legacy}
}
