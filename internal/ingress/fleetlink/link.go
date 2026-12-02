// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetlink carries one authenticated TCP stream to one fleet replica.
package fleetlink

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"time"
)

// Target names one container and port, with the credential for that endpoint.
// Address is the application's address. Wire is what the mesh admits.
type Target struct {
	Address   string `json:"address"`
	Container string `json:"container"`
	Key       string `json:"key"`
}

// Valid reports whether the target includes a usable endpoint and credential.
func (t Target) Valid() bool {
	key, err := hex.DecodeString(t.Key)
	return t.Container != "" && err == nil && len(key) == ed25519.SeedSize && t.Wire().IsValid()
}

// Wire returns the address the mesh admits to the verified listener.
func (t Target) Wire() netip.AddrPort {
	addr, err := netip.ParseAddrPort(t.Address)
	if err != nil || !addr.Addr().Is4() || addr.Port() == 0 || t.Container == "" {
		return netip.AddrPort{}
	}
	// Shift the application's port by a container-specific offset. The shift is
	// nonzero and one-to-one across all of a container's application ports.
	sum := sha256.Sum256([]byte(t.Container))
	const ports = 65535
	offset := binary.BigEndian.Uint32(sum[:4])%(ports-1) + 1
	return netip.AddrPortFrom(addr.Addr(), uint16((uint32(addr.Port())-1+offset)%ports+1))
}

func (t Target) tlsConfig(server bool) (*tls.Config, error) {
	if !t.Valid() {
		return nil, errors.New("the fleet replica has no usable identity")
	}
	seed, _ := hex.DecodeString(t.Key)
	key := ed25519.NewKeyFromSeed(seed)
	public := key.Public().(ed25519.PublicKey)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotAfter:     time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	cert, err := x509.CreateCertificate(nil, template, template, public, key)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{{Certificate: [][]byte{cert}, PrivateKey: key}},
		SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 1 && public.Equal(state.PeerCertificates[0].PublicKey) {
				return nil
			}
			return errors.New("the fleet connection did not prove the expected replica identity")
		},
	}
	if server {
		cfg.ClientAuth = tls.RequireAnyClientCert
	} else {
		// The peer proves the pinned key during TLS. No DNS name or CA is involved.
		cfg.InsecureSkipVerify = true
	}
	return cfg, nil
}

// Connector prepares the outbound identity check once for all of a replica's
// connections. A visitor's bytes are sent only after the handshake succeeds.
func (t Target) Connector() (func(context.Context) (net.Conn, error), error) {
	cfg, err := t.tlsConfig(false)
	if err != nil {
		return nil, err
	}
	addr := t.Wire().String()
	dialer := &tls.Dialer{Config: cfg}
	return func(ctx context.Context) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, "tcp4", addr)
		if err != nil {
			return nil, err
		}
		// The other end acknowledges only after the app accepted a connection.
		// This makes the same dial usable as a health probe.
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetReadDeadline(deadline)
		}
		var ready [1]byte
		if _, err := io.ReadFull(conn, ready[:]); err != nil || ready[0] != 1 {
			_ = conn.Close()
			return nil, errors.New("the fleet replica did not open its application port")
		}
		_ = conn.SetReadDeadline(time.Time{})
		return conn, nil
	}, nil
}

// Relay copies a tunnel in both directions, preserving TCP half-closes.
func Relay(a, b net.Conn) {
	defer a.Close()
	defer b.Close()
	done := make(chan struct{})
	copyTo := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if half, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			_ = half.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	go func() {
		copyTo(a, b)
		close(done)
	}()
	copyTo(b, a)
	<-done
}
