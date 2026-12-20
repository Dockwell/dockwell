// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders/desectest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/dotest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/route53test"
)

// The made-up tokens deSEC's and DigitalOcean's stand-ins take (ADR 0143):
// one that writes, and for deSEC one whose account is out of requests.
const (
	desecToken      = "e2e-desec-token"        //nolint:gosec // a test's made-up token
	desecSpentToken = "e2e-desec-spent-token"  //nolint:gosec // a test's made-up token
	doToken         = "e2e-digitalocean-token" //nolint:gosec // a test's made-up token
)

func listen(addr, env string) net.Listener {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		log.Fatalf("can't serve the stand-in at the address %s names: %v", env, err)
	}
	return ln
}

// serveDeSEC serves deSEC's stand-in at addr (DOCKWELL_TEST_DESEC), with
// desec.example.org at deSEC's usual minimum TTL of 3600 s.
func serveDeSEC(addr string) *desectest.API {
	api := desectest.New(desecToken, "desec.example.org")
	api.Tokens[desecSpentToken] = desectest.Token{Account: "acct-spent"}
	api.Domains["spent.example.org"] = &desectest.Domain{Name: "spent.example.org", MinimumTTL: 3600, Account: "acct-spent"}
	api.Throttle("account:acct-spent", 24*time.Hour)
	srv := &http.Server{Handler: api, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listen(addr, "FAKEDOCKER_DESEC")) }()
	return api
}

// serveDigitalOcean serves DigitalOcean's stand-in at addr
// (DOCKWELL_TEST_DIGITALOCEAN), with do.example.org.
func serveDigitalOcean(addr string) *dotest.API {
	api := dotest.New(doToken, "do.example.org")
	srv := &http.Server{Handler: droplets{dns: api}, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listen(addr, "FAKEDOCKER_DIGITALOCEAN")) }()
	return api
}

func serveRoute53(addr string) {
	srv := &http.Server{Handler: route53test.New("aws.example.org"), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listen(addr, "FAKEDOCKER_ROUTE53")) }()
}
