// SPDX-License-Identifier: AGPL-3.0-only

package fleetlink

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestFleetConnectionRefusesADifferentIdentity(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	wire := netip.MustParseAddrPort(ln.Addr().String())
	original := Target{Address: wire.String(), Container: strings.Repeat("1", 64), Key: strings.Repeat("a", 64)}
	// Invert the port shift so the test uses a port the kernel just reserved.
	offset := uint32(original.Wire().Port()) + 65535 - uint32(wire.Port())
	original.Address = netip.AddrPortFrom(wire.Addr(), uint16((uint32(wire.Port())+65535-1-offset%65535)%65535+1)).String()
	if original.Wire() != wire {
		t.Fatal("the test target does not use the reserved endpoint")
	}
	dial, err := original.Connector()
	if err != nil {
		t.Fatal(err)
	}
	replacement := original
	replacement.Key = strings.Repeat("b", 64)
	for _, trial := range []struct {
		server Target
		pass   bool
	}{{replacement, false}, {original, true}} {
		cfg, err := trial.server.tlsConfig(true)
		if err != nil {
			t.Fatal(err)
		}
		received := make(chan string, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				received <- ""
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			peer := tls.Server(conn, cfg)
			if _, err := peer.Write([]byte{1}); err != nil {
				received <- ""
				return
			}
			payload, _ := io.ReadAll(peer)
			received <- string(payload)
		}()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		conn, err := dial(ctx)
		cancel()
		if err != nil && trial.pass {
			t.Fatal(err)
		}
		if err == nil {
			_, _ = io.WriteString(conn, "visitor")
			_ = conn.Close()
		}
		if payload := <-received; (payload == "visitor") != trial.pass || (err == nil) != trial.pass {
			t.Fatalf("matching identity %t received %q and returned %v", trial.pass, payload, err)
		}
	}
}
