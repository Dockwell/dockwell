// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"
)

// Syslog over TLS has no receipt (ADR 0141 section 5): a record written to
// the connection counts as sent. A write that fails sends its batch again on
// a new connection. What was written on the dropped one before it can't be
// known to have arrived, and the caller counts it as GAP_UNKNOWN.

// errNoCA is a connection's CA that holds no certificate.
var errNoCA = errors.New("the syslog CA holds no certificate")

// dialer is the dial a syslog connection uses: the sender's own, or its
// HTTP client's, which the drain's address policy built.
func (s *Sender) dialer() func(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.Dial != nil {
		return s.Dial
	}
	if s.Client != nil {
		if t, ok := s.Client.Transport.(*http.Transport); ok && t.DialContext != nil {
			return t.DialContext
		}
	}
	return (&net.Dialer{Timeout: HandshakeTimeout}).DialContext
}

// open dials the receiver and completes TLS within HandshakeTimeout,
// verifying its certificate against the public roots, or against the
// connection's own CA alone when it has one.
func (s *Sender) open(ctx context.Context) error {
	c := s.Spec.GetSyslog()
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.GetHost()}
	if ca := c.GetCa(); ca != "" {
		if len(ca) > MaxSyslogCA {
			return errNoCA
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(ca)) {
			return errNoCA
		}
		cfg.RootCAs = pool
	}
	ctx, cancel := context.WithTimeout(ctx, handshakeLimit)
	defer cancel()
	raw, err := s.dialer()(ctx, "tcp", net.JoinHostPort(c.GetHost(), strconv.FormatUint(uint64(c.GetPort()), 10)))
	if err != nil {
		return err
	}
	_ = raw.SetDeadline(time.Now().Add(handshakeLimit))
	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return err
	}
	_ = raw.SetDeadline(time.Time{})
	s.conn, s.wrote = tc, false
	return nil
}

// write sends framed records whole, and counts them sent once written. A
// broken connection is closed, the batch sent again on a new one, and
// Unknown says records went out on it before this batch.
func (s *Sender) write(ctx context.Context, frames []byte, count int) Result {
	if s.conn == nil {
		if err := s.open(ctx); err != nil {
			return Result{Code: "unreachable", Retry: true}
		}
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := s.conn.Write(frames); err != nil {
		unknown := s.wrote
		s.Close()
		return Result{Code: "unreachable", Retry: true, Unknown: unknown}
	}
	s.wrote = true
	return Result{Sent: count}
}

// handshakeLimit is HandshakeTimeout, shorter in a test.
var handshakeLimit = HandshakeTimeout

// writeTimeout bounds a syslog write to a receiver that stopped reading.
const writeTimeout = 15 * time.Second

// Close closes a syslog connection, if one is open.
func (s *Sender) Close() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn, s.wrote = nil, false
	}
}
