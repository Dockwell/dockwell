// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
)

// hetznerToken and hetznerReadOnlyToken are the made-up API tokens Hetzner's
// stand-in takes for example.com and example.org (ADR 0136).
const (
	hetznerToken         = "e2e-hetzner-token"    //nolint:gosec // a test's made-up token
	hetznerReadOnlyToken = "e2e-hetzner-ro-token" //nolint:gosec // a test's made-up token
)

// serveHetzner serves a stand-in for Hetzner Cloud's DNS API at addr, which the
// control plane writes DNS through in place of Hetzner's (DOCKWELL_TEST_HETZNER).
func serveHetzner(addr string) *hztest.API {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		log.Fatalf("can't serve Hetzner's stand-in at the address FAKEDOCKER_HETZNER names: %v", err)
	}
	api := hztest.New(hetznerToken, "example.com", "example.org")
	api.Tokens[hetznerReadOnlyToken] = hztest.Token{Write: false}
	srv := &http.Server{Handler: api, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return api
}
