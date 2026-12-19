// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

const (
	testHZToken = "hz-publish-token-0123456789abcdefghijklmnop"
	testCFToken = "cf-publish-token-0123456789abcdefghijklmnop"
)

type testStand struct {
	db     *store.DB
	keeper *secrets.Keeper
	eng    *revision.Engine
	provs  *dnsproviders.Providers
	pub    *publish.Publisher
	hz     *hztest.API
	cf     *cftest.API
	now    time.Time
}

func newHetznerStand(t *testing.T, servers map[string]publish.Facts) *testStand {
	t.Helper()
	return newDNSStand(t, servers, store.SQLite)
}

func newDNSStand(t *testing.T, servers map[string]publish.Facts, backend store.Backend) *testStand {
	t.Helper()
	db, _ := storetest.Open(t, backend)
	logger := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	reg := resource.NewRegistry(dnsprovider.Type{})
	keeper := secretstest.Keeper(db, reg)
	eng := revision.New(db, reg, nil, keeper, logger)

	hz := hztest.New(testHZToken, "example.com")
	hzSrv := httptest.NewServer(hz)
	t.Cleanup(hzSrv.Close)

	cf := cftest.New(testCFToken, "example.com")
	cfSrv := httptest.NewServer(cf)
	t.Cleanup(cfSrv.Close)

	provs := dnsproviders.New(db, keeper)
	provs.Hetzner = func(token string) dnsproviders.API {
		return &dnsproviders.Hetzner{Token: token, Base: hzSrv.URL + "/v1", Client: hzSrv.Client(), PollInterval: time.Millisecond}
	}
	provs.Cloudflare = func(token string) dnsproviders.API {
		return &dnsproviders.Cloudflare{Token: token, Base: cfSrv.URL + "/client/v4", Client: cfSrv.Client()}
	}

	s := &testStand{
		db:     db,
		keeper: keeper,
		eng:    eng,
		provs:  provs,
		hz:     hz,
		cf:     cf,
		now:    time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	}
	s.pub = &publish.Publisher{
		DB:        db,
		Providers: provs,
		Install:   "inst_test",
		Server: func(_ context.Context, id string) (publish.Facts, error) {
			return servers[id], nil
		},
		ProjectOf: func(context.Context, string) (string, error) { return "prj_1", nil },
		Routes: func(context.Context, *store.Tx) (map[string]*resourcev1.Route, error) {
			return map[string]*resourcev1.Route{}, nil
		},
		Now: func() time.Time { return s.now },
	}
	return s
}

func (s *testStand) saveProvider(t *testing.T, _, name, kind, token string, zones []string) {
	t.Helper()
	var orgID string
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		org, err := tx.Organization(t.Context())
		orgID = org.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p, err := s.eng.Propose(t.Context(), revision.Proposal{
		Summary: "Connect " + name,
		Actor:   "usr_test",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: name},
			Spec: &resourcev1.DnsProvider{
				Provider: kind, Zones: zones, ApiToken: token, EveryProject: true,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.eng.Apply(t.Context(), p.Change); err != nil {
		t.Fatal(err)
	}
}

func (s *testStand) deleteProvider(t *testing.T, name string) {
	t.Helper()
	var orgID string
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		org, err := tx.Organization(t.Context())
		orgID = org.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p, err := s.eng.Propose(t.Context(), revision.Proposal{
		Summary: "Remove " + name,
		Actor:   "usr_test",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: name},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.eng.Apply(t.Context(), p.Change); err != nil {
		t.Fatal(err)
	}
}

func TestHetznerPublishAndCloudflareOnlyWaysRefused(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	// Check returns Hetzner ways (OWN_HTTPS + FRONT) and ProviderKind "hetzner".
	chk, err := s.pub.Check(t.Context(), publish.CheckAsk{Server: "srv_1", Project: "prj_1", Name: "app.example.com", Admin: true})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if chk.GetProvider() != "hetzner" || chk.GetProviderKind() != "hetzner" || chk.GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_FREE {
		t.Fatalf("Check = %+v", chk)
	}
	if chk.GetWay() != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS {
		t.Fatalf("Way = %v, want OWN_HTTPS", chk.GetWay())
	}
	for _, w := range chk.GetWays() {
		if w.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY || w.GetWay() == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL {
			t.Fatalf("Hetzner offered Cloudflare-only way: %+v", w)
		}
	}

	// Cloudflare-only ways are refused on Hetzner.
	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "app"}
	for _, badWay := range []resourcev1.RouteWay{resourcev1.RouteWay_ROUTE_WAY_PROXY, resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL} {
		_, err := s.pub.Plan(t.Context(), "chg_bad", []revision.PublishRoute{{
			ID: "rte_1", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
			After: &resourcev1.Route{
				Domain: "app.example.com",
				Publish: &resourcev1.RoutePublish{
					Provider: "hetzner", Way: badWay,
				},
			},
		}}, nil)
		if err == nil {
			t.Fatalf("expected %v to be refused on Hetzner", badWay)
		}
	}

	// OWN_HTTPS plans and applies cleanly, writing the A record at Hetzner.
	route := revision.PublishRoute{
		ID: "rte_1", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "app.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_1", []revision.PublishRoute{route}, nil)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	steps := stepsByRef[ref]
	if len(steps) != 1 || steps[0].Provider == nil || steps[0].Provider.Action != resource.ProviderCreateRecord {
		t.Fatalf("steps = %+v", steps)
	}
	if _, err := s.pub.Apply(t.Context(), "chg_1", route, *steps[0].Provider); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	rrsets := s.hz.RRSets("example.com")
	if len(rrsets) != 1 || rrsets[0].Name != "app" || rrsets[0].Type != "A" || len(rrsets[0].Records) != 1 || rrsets[0].Records[0].Value != "203.0.113.10" {
		t.Fatalf("Hetzner RRSets after publish = %+v", rrsets)
	}
}

// When two connected providers (Cloudflare and Hetzner) hold the same zone,
// Check asks the user to pick without hitting either provider's API; naming
// the chosen provider checks only that provider.
func TestTwoProvidersHoldingSameZoneAskWhichToUse(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	chk, err := s.pub.Check(t.Context(), publish.CheckAsk{Server: "srv_1", Project: "prj_1", Name: "app.example.com", Admin: true})
	if err != nil {
		t.Fatalf("Check ambiguous: %v", err)
	}
	if chk.GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER {
		t.Fatalf("State = %v, want AMBIGUOUS_PROVIDER", chk.GetState())
	}
	if len(chk.GetProviders()) != 2 {
		t.Fatalf("Providers = %+v, want 2 choices", chk.GetProviders())
	}
	if len(s.hz.Asked) != 0 || len(s.cf.Asked) != 0 {
		t.Fatalf("ambiguous Check should not hit either API; hz=%v cf=%v", s.hz.Asked, s.cf.Asked)
	}

	// Picking Hetzner checks Hetzner alone.
	picked, err := s.pub.Check(t.Context(), publish.CheckAsk{
		Server: "srv_1", Project: "prj_1", Name: "app.example.com", Provider: "hetzner", Admin: true,
	})
	if err != nil {
		t.Fatalf("Check picked hetzner: %v", err)
	}
	if picked.GetProvider() != "hetzner" || picked.GetProviderKind() != "hetzner" || picked.GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_FREE {
		t.Fatalf("picked = %+v", picked)
	}
	if len(s.cf.Asked) != 0 {
		t.Fatalf("picking hetzner should not hit Cloudflare: %v", s.cf.Asked)
	}
}

// Fleet domain records on Hetzner set 60 s TTL, withdraw a failing server's
// record within 3 looks while leaving healthy servers intact, NEVER remove the
// last remaining record when all servers fail, and restore a recovered server.
func TestHetznerFleetRecordsTTLWithdrawAndLastRecordNeverRemoved(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "hz-2", Public: []netip.Addr{netip.MustParseAddr("198.51.100.20")}},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "fleet"}
	route := revision.PublishRoute{
		ID: "rte_fleet", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "fleet.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}

	// Plan & apply fleet route -> records start held (withdrawn) until the keeper sees servers healthy.
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_fleet", []revision.PublishRoute{route}, nil)
	if err != nil {
		t.Fatalf("Plan fleet: %v", err)
	}
	steps := stepsByRef[ref]
	if len(steps) != 2 {
		t.Fatalf("fleet steps = %d, want 2", len(steps))
	}
	for _, st := range steps {
		if st.Provider.Record.TTL != publish.FleetTTL {
			t.Fatalf("planned TTL = %d, want %d", st.Provider.Record.TTL, publish.FleetTTL)
		}
		if _, err := s.pub.Apply(t.Context(), "chg_fleet", route, *st.Provider); err != nil {
			t.Fatalf("Apply fleet step: %v", err)
		}
	}

	// Run the real fleetingress.Records keeper backed by our real Publisher -> hztest.
	healthy := map[string]bool{"srv_1": true, "srv_2": true}
	keeper := &fleetingress.Records{
		DB:       s.db,
		Recorder: s.pub,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{
				ID: "rte_fleet", Environment: "env_1", Name: "fleet",
				Domain: "fleet.example.com", Ingress: []string{"srv_1", "srv_2"},
			}}, nil
		},
		Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			return healthy[server], true
		},
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{
				"srv_1": {netip.MustParseAddr("203.0.113.10")},
				"srv_2": {netip.MustParseAddr("198.51.100.20")},
			}
		},
		Now: func() time.Time { return s.now },
	}

	// Two consecutive healthy looks publish both servers to Hetzner with 60 s TTL.
	for range 2 {
		s.now = s.now.Add(5 * time.Second)
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatalf("keeper.Look initial: %v", err)
		}
	}
	rrsets := s.hz.RRSets("example.com")
	if len(rrsets) != 1 || rrsets[0].TTL != 60 || len(rrsets[0].Records) != 2 {
		t.Fatalf("after initial looks, RRSets = %+v, want 1 RRSet with TTL 60 and 2 records", rrsets)
	}

	// Server 2 fails: after 3 looks (~30 s), srv_2's address leaves Hetzner DNS, srv_1 stays.
	healthy["srv_2"] = false
	for range 3 {
		s.now = s.now.Add(10 * time.Second)
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatalf("keeper.Look srv_2 down: %v", err)
		}
	}
	rrsets = s.hz.RRSets("example.com")
	if len(rrsets) != 1 || len(rrsets[0].Records) != 1 || rrsets[0].Records[0].Value != "203.0.113.10" {
		t.Fatalf("after srv_2 fails, RRSets = %+v, want only srv_1 (203.0.113.10)", rrsets)
	}

	// Now srv_1 ALSO fails: the LAST record must NEVER be removed from Hetzner DNS!
	healthy["srv_1"] = false
	for range 5 {
		s.now = s.now.Add(10 * time.Second)
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatalf("keeper.Look all down: %v", err)
		}
	}
	rrsets = s.hz.RRSets("example.com")
	if len(rrsets) != 1 || len(rrsets[0].Records) != 1 || rrsets[0].Records[0].Value != "203.0.113.10" {
		t.Fatalf("last healthy record was removed! RRSets = %+v", rrsets)
	}

	// Both recover: past the hold-down and two healthy looks, srv_2 is restored back to Hetzner DNS with 60 s TTL.
	healthy["srv_1"] = true
	healthy["srv_2"] = true
	s.now = s.now.Add(3 * time.Minute)
	for range 2 {
		s.now = s.now.Add(5 * time.Second)
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatalf("keeper.Look recovery: %v", err)
		}
	}
	rrsets = s.hz.RRSets("example.com")
	if len(rrsets) != 1 || rrsets[0].TTL != 60 || len(rrsets[0].Records) != 2 {
		t.Fatalf("after recovery, RRSets = %+v, want 2 records with TTL 60", rrsets)
	}
	var vals []string
	for _, r := range rrsets[0].Records {
		vals = append(vals, r.Value)
	}
	slices.Sort(vals)
	if !slices.Equal(vals, []string{"198.51.100.20", "203.0.113.10"}) {
		t.Fatalf("recovered values = %v", vals)
	}
	if !strings.HasPrefix(rrsets[0].Records[0].Comment, "dockwell inst_test ") {
		t.Fatalf("record comment missing ownership marker: %+v", rrsets[0].Records[0])
	}
}

// H1: Cloudflare split-token install where tunnel_api_token has ZERO zone access
// still plans and applies tunnel routes because RecordsPointingAt uses the
// primary DNS record token, never the tunnel token.
func TestCloudflareSplitTokenUsesRecordTokenForCNAMEs(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "web-1", WaysOut: []string{"198.51.100.1"}},
	})
	const tunnelTok = "cf-tunnel-only-token-0123456789abcdefghij"
	// Primary token has zone reads/writes only (no tunnel rights).
	s.cf.Tokens[testCFToken] = cftest.Token{Reads: []string{"example.com"}, Writes: []string{"example.com"}}
	// Tunnel token has tunnel rights ONLY and ZERO zone access!
	s.cf.Tokens[tunnelTok] = cftest.Token{Rights: []string{"Cloudflare Tunnel Write"}}
	s.cf.AddTunnel(&cftest.Tunnel{
		ID:         "tun_1",
		Name:       "web-1",
		Connectors: []cftest.Connector{{ID: "conn_1", OriginIPs: []string{"198.51.100.1"}}},
	})
	s.pub.Tunnels = func(context.Context, string) ([]*dockwellv1.CloudflaredTunnel, error) {
		return []*dockwellv1.CloudflaredTunnel{{
			TunnelId:    "tun_1",
			AccountTag:  cftest.Account,
			ConnectorId: "conn_1",
			Reaches:     "http://127.0.0.1:80",
		}}, nil
	}
	var orgID string
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		org, err := tx.Organization(t.Context())
		orgID = org.ID
		return err
	})
	p, err := s.eng.Propose(t.Context(), revision.Proposal{
		Summary: "Connect split-token Cloudflare",
		Actor:   "usr_test",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cloudflare"},
			Spec: &resourcev1.DnsProvider{
				Provider: "cloudflare", Zones: []string{"example.com"},
				ApiToken: testCFToken, TunnelApiToken: tunnelTok, EveryProject: true,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.eng.Apply(t.Context(), p.Change); err != nil {
		t.Fatal(err)
	}

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "wiki"}
	route := revision.PublishRoute{
		ID: "rte_split", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain: "wiki.example.com",
			Publish: &resourcev1.RoutePublish{
				Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, Tunnel: "tun_1",
			},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_split", []revision.PublishRoute{route}, nil)
	if err != nil {
		t.Fatalf("split-token Plan failed (RecordsPointingAt likely used tunnel token): %v", err)
	}
	if len(stepsByRef[ref]) == 0 {
		t.Fatalf("expected tunnel + CNAME steps, got none")
	}
}

// H2: Operator replaces a managed Hetzner A record with the same IP under a
// different comment -> Withdraw, Readdress, and deleteRecord leave it untouched.
func TestHetznerOperatorReplacementNeverDeleted(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "hz-2", Public: []netip.Addr{netip.MustParseAddr("198.51.100.20")}},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "fleet"}
	route := revision.PublishRoute{
		ID: "rte_h2", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "h2.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_h2", []revision.PublishRoute{route}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_h2", route, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_h2")
		return err
	})
	for _, r := range rows {
		if err := s.pub.PutBack(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Reload published receipts.
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_h2")
		return err
	})
	var row1 store.CloudflareRecord
	for _, r := range rows {
		if r.Content == "203.0.113.10" {
			row1 = r
		}
	}
	// Operator replaces 203.0.113.10 under a hand comment!
	s.hz.ReplaceRecordComment("example.com", "h2", "A", "203.0.113.10", "managed by hand")

	// Withdraw must NOT delete the operator's replacement and lets go cleanly (H2, C4).
	if err := s.pub.Withdraw(t.Context(), row1.ID); !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		t.Fatalf("Withdraw = %v, want ErrOwnershipChanged", err)
	}
	rrsets := s.hz.RRSets("example.com")
	if len(rrsets) != 1 || len(rrsets[0].Records) != 2 {
		t.Fatalf("Withdraw deleted operator replacement! RRSets = %+v", rrsets)
	}
	// Re-seed row2 as an edited-comment record to verify Readdress also leaves
	// an operator's replacement untouched while creating the new address.
	var row2 store.CloudflareRecord
	for _, r := range rows {
		if r.Content == "198.51.100.20" {
			row2 = r
		}
	}
	s.hz.ReplaceRecordComment("example.com", "h2", "A", "198.51.100.20", "managed by hand 2")
	if err := s.pub.Readdress(t.Context(), row2.ID, "203.0.113.99"); err != nil {
		t.Fatalf("Readdress: %v", err)
	}
	rrsets = s.hz.RRSets("example.com")
	foundManual := false
	for _, rec := range rrsets[0].Records {
		if rec.Value == "198.51.100.20" && rec.Comment == "managed by hand 2" {
			foundManual = true
		}
	}
	if !foundManual {
		t.Fatalf("Readdress removed operator's manual replacement: %+v", rrsets)
	}
}

// H3: Converting a single-server Hetzner 3,600 s A record to fleet serving (60 s)
// changes TTL in place via change_ttl without dropping the live value, retains
// the fleet receipt under the same ID, and is resumable.
func TestHetznerFleetTTLConversionInPlaceKeepsReceipt(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "hz-2", Public: []netip.Addr{netip.MustParseAddr("198.51.100.20")}},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "app"}
	single := revision.PublishRoute{
		ID: "rte_h3", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "h3.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_single", []revision.PublishRoute{single}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_single", single, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	// Confirm live RRSet starts at zone default 3600 s.
	if rrs := s.hz.RRSets("example.com"); len(rrs) != 1 || rrs[0].TTL != 3600 {
		t.Fatalf("single-server RRSet = %+v, want TTL 3600", rrs)
	}

	// Now convert to fleet serving on srv_1 + srv_2!
	s.hz.Asked = nil
	fleet := revision.PublishRoute{
		ID: "rte_h3", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		Before:  single.After,
		After: &resourcev1.Route{
			Domain:  "h3.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_fleet", []revision.PublishRoute{fleet}, nil)
	if err != nil {
		t.Fatalf("Plan fleet conversion: %v", err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_fleet", fleet, *st.Provider); err != nil {
			t.Fatalf("Apply fleet conversion step: %v", err)
		}
	}
	// Must NEVER have called remove_records during TTL conversion!
	for _, asked := range s.hz.Asked {
		if strings.Contains(asked, "remove_records") {
			t.Fatalf("TTL conversion called remove_records (dropped live value): %v", s.hz.Asked)
		}
	}
	// Live RRSet has TTL 60 and 203.0.113.10 intact.
	if rrs := s.hz.RRSets("example.com"); len(rrs) != 1 || rrs[0].TTL != 60 || len(rrs[0].Records) != 1 {
		t.Fatalf("after conversion, RRSets = %+v, want TTL 60 and 1 live record", rrs)
	}
	// Store must hold BOTH fleet receipts: published srv_1 (TTL 60, Fleet=true) and held srv_2!
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_h3")
		return err
	})
	if len(rows) != 2 {
		t.Fatalf("receipts after TTL conversion = %+v, want 2 (srv_1 published + srv_2 held)", rows)
	}
	var got1 bool
	for _, r := range rows {
		if r.Content == "203.0.113.10" && r.Fleet && r.ServerID == "srv_1" && r.TTL == 60 && r.State == store.CloudflarePublished {
			got1 = true
		}
	}
	if !got1 {
		t.Fatalf("srv_1 fleet receipt lost or not updated: %+v", rows)
	}
}

// H4: Operator deletes 1 of 2 published A values at Hetzner and drift marks it
// gone -> when the second server fails, Dockwell NEVER removes the last live A value.
func TestHetznerDriftGoneDoesNotAllowRemovingLastLiveValue(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "hz-2", Public: []netip.Addr{netip.MustParseAddr("198.51.100.20")}},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "fleet"}
	route := revision.PublishRoute{
		ID: "rte_h4", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "h4.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_h4", []revision.PublishRoute{route}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_h4", route, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	healthy := map[string]bool{"srv_1": true, "srv_2": true}
	keeper := &fleetingress.Records{
		DB:       s.db,
		Recorder: s.pub,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{
				ID: "rte_h4", Environment: "env_1", Name: "fleet",
				Domain: "h4.example.com", Ingress: []string{"srv_1", "srv_2"},
			}}, nil
		},
		Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			return healthy[server], true
		},
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{
				"srv_1": {netip.MustParseAddr("203.0.113.10")},
				"srv_2": {netip.MustParseAddr("198.51.100.20")},
			}
		},
		Now: func() time.Time { return s.now },
	}
	for range 2 {
		s.now = s.now.Add(5 * time.Second)
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// Operator removes srv_1's A value at Hetzner, and drift sync runs.
	s.hz.RemoveRecordValue("example.com", "h4", "A", "203.0.113.10")
	if err := s.pub.Sync(t.Context(), "hetzner"); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	// Now srv_2 fails its health checks: its A record is the ONLY live A value
	// at Hetzner, so it MUST NOT be removed!
	healthy["srv_2"] = false
	for range 4 {
		s.now = s.now.Add(10 * time.Second)
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatalf("keeper.Look: %v", err)
		}
	}
	rrs := s.hz.RRSets("example.com")
	if len(rrs) != 1 || len(rrs[0].Records) != 1 || rrs[0].Records[0].Value != "198.51.100.20" {
		t.Fatalf("last live Hetzner A record was removed after drift! RRSets = %+v", rrs)
	}
	// Even a direct Withdraw call on the last live value must refuse to delete it.
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_h4")
		return err
	})
	for _, r := range rows {
		if r.Content == "198.51.100.20" {
			if err := s.pub.Withdraw(t.Context(), r.ID); !errors.Is(err, dnsproviders.ErrLastLiveRecord) {
				t.Fatalf("direct Withdraw = %v, want ErrLastLiveRecord", err)
			}
		}
	}
	if rrs := s.hz.RRSets("example.com"); len(rrs) != 1 || len(rrs[0].Records) != 1 {
		t.Fatalf("direct Withdraw removed last live value: %+v", rrs)
	}
}

// H5: Changing a fleet route's provider from Cloudflare (with a held receipt) to
// Hetzner moves the receipt to Hetzner and writes to Hetzner on PutBack.
func TestFleetProviderChangeMovesHeldReceiptToNewProvider(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "fleet"}
	onCF := revision.PublishRoute{
		ID: "rte_h5", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain:  "h5.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_cf", []revision.PublishRoute{onCF}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_cf", onCF, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}

	// Unified scope rule: switching directly while the Cloudflare held receipt
	// exists is refused; removing the route deletes the Cloudflare receipt so
	// adding it again on Hetzner writes only to Hetzner on PutBack (H5).
	onHZ := revision.PublishRoute{
		ID: "rte_h5", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		Before:  onCF.After,
		After: &resourcev1.Route{
			Domain:  "h5.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	if _, err := s.pub.Plan(t.Context(), "chg_hz_refused", []revision.PublishRoute{onHZ}, nil); !errors.Is(err, revision.ErrLiveProviderMove) {
		t.Fatalf("direct switch with held Cloudflare receipt = %v, want ErrLiveProviderMove", err)
	}
	delCF := revision.PublishRoute{
		ID: "rte_h5", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		Before:  onCF.After,
		After:   nil,
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_cf_del", []revision.PublishRoute{delCF}, nil)
	if err != nil {
		t.Fatalf("Plan remove Cloudflare route: %v", err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_cf_del", delCF, *st.Provider); err != nil {
			t.Fatalf("Apply remove Cloudflare route: %v", err)
		}
	}
	freshHZ := revision.PublishRoute{
		ID: "rte_h5", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After:   onHZ.After,
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_hz", []revision.PublishRoute{freshHZ}, nil)
	if err != nil {
		t.Fatalf("Plan Hetzner route after removal: %v", err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_hz", freshHZ, *st.Provider); err != nil {
			t.Fatalf("Apply Hetzner route after removal: %v", err)
		}
	}
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_h5")
		return err
	})
	if len(rows) != 1 || rows[0].Provider != "hetzner" {
		t.Fatalf("receipts after provider switch = %+v, want 1 hetzner receipt", rows)
	}
	// PutBack writes to Hetzner, NOT Cloudflare!
	if err := s.pub.PutBack(t.Context(), rows[0].ID); err != nil {
		t.Fatalf("PutBack on hetzner: %v", err)
	}
	if rrs := s.hz.RRSets("example.com"); len(rrs) != 1 || rrs[0].Name != "h5" {
		t.Fatalf("Hetzner did not receive PutBack write: %+v", rrs)
	}
	if cfRecs := s.cf.Records("example.com"); len(cfRecs) != 0 {
		t.Fatalf("Cloudflare received write after switch to Hetzner: %+v", cfRecs)
	}
}

// H7: A Hetzner 429 throttles Hetzner checks alone; Cloudflare checks immediately
// afterward succeed without WAITING.
func TestHetznerRateLimitDoesNotThrottleCloudflare(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	s.hz.TooMany = func(string) bool { return true }
	hzChk, err := s.pub.Check(t.Context(), publish.CheckAsk{
		Server: "srv_1", Project: "prj_1", Name: "app.example.com", Provider: "hetzner", Admin: true,
	})
	if err != nil {
		t.Fatalf("Hetzner Check on 429: %v", err)
	}
	if hzChk.GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_WAITING {
		t.Fatalf("Hetzner Check state = %v, want WAITING", hzChk.GetState())
	}

	// Cloudflare check immediately after MUST succeed (not WAITING!).
	cfChk, err := s.pub.Check(t.Context(), publish.CheckAsk{
		Server: "srv_1", Project: "prj_1", Name: "app.example.com", Provider: "cloudflare", Admin: true,
	})
	if err != nil {
		t.Fatalf("Cloudflare Check after Hetzner 429: %v", err)
	}
	if cfChk.GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_FREE {
		t.Fatalf("Cloudflare Check was throttled by Hetzner 429: state = %v", cfChk.GetState())
	}
}

// M5: Custom-named Hetzner provider ("team-dns") carries ProviderKind="hetzner"
// on planned ProviderSteps and uses "made in Hetzner" in cleanup prose.
func TestCustomNamedHetznerProviderCarriesExplicitProviderKind(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_team", "team-dns", "hetzner", testHZToken, []string{"example.com"})
	// Seed a manual record at Hetzner and take it on.
	s.hz.AddRecord("example.com", "custom", "A", "203.0.113.10", "", 3600)
	chk, err := s.pub.Check(t.Context(), publish.CheckAsk{
		Server: "srv_1", Project: "prj_1", Name: "custom.example.com", Provider: "team-dns", Admin: true,
	})
	if err != nil || chk.GetRecordId() == "" {
		t.Fatalf("Check seeded record = %+v, %v", chk, err)
	}
	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "custom"}
	takeOn := revision.PublishRoute{
		ID: "rte_m5", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain: "custom.example.com",
			Publish: &resourcev1.RoutePublish{
				Provider:  "team-dns",
				Way:       resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
				TakesOver: []*resourcev1.TakeOver{{RecordId: chk.GetRecordId()}},
			},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_m5_take", []revision.PublishRoute{takeOn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(stepsByRef[ref]) != 1 || stepsByRef[ref][0].Provider.ProviderKind != "hetzner" {
		t.Fatalf("take-on step ProviderKind = %+v, want hetzner", stepsByRef[ref])
	}
	if _, err := s.pub.Apply(t.Context(), "chg_m5_take", takeOn, *stepsByRef[ref][0].Provider); err != nil {
		t.Fatal(err)
	}
	// Plan deletion: cleanup step must carry ProviderKind="hetzner" and say "made in Hetzner".
	del := revision.PublishRoute{
		ID: "rte_m5", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: takeOn.After,
		After:  nil,
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_m5_del", []revision.PublishRoute{del}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(stepsByRef[ref]) != 1 {
		t.Fatalf("delete steps = %+v, want 1", stepsByRef[ref])
	}
	ps := stepsByRef[ref][0].Provider
	if ps.ProviderKind != "hetzner" {
		t.Fatalf("delete step ProviderKind = %q, want hetzner", ps.ProviderKind)
	}
	if !strings.Contains(ps.Was, "made in Hetzner") || strings.Contains(ps.Was, "Cloudflare") {
		t.Fatalf("delete step Was = %q, want 'made in Hetzner' and no Cloudflare", ps.Was)
	}
}

// Issue #1156 (D1/D2/D6): Moving a fleet route whose records are live (or
// potentially live, such as unreadable) at one provider to another provider is
// Unified scope rule (E2, E3, E5, #1156): moving a domain to a different
// (providerKind, zoneID) scope is refused at plan time while ANY receipt for
// that domain exists at another scope in ANY state (published, unreadable,
// changed, gone, or held), before destination write/read-only checks run.
// Removing the domain deletes its receipts so a fresh route can publish on the
// new provider with zero writes to the old provider (H5).
func TestScopeRuleRefusesEveryReceiptStateAndChecksBeforeDestinationWrite(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	// Make the Hetzner destination zone secondary (read-only) to prove the
	// cross-scope refusal runs BEFORE destination write/read-only checks (E5).
	s.hz.DeleteZone("example.com")
	s.hz.AddZone("example.com", "secondary", 3600)
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	cfZone := "example.com"
	handID := s.cf.Put(cfZone, cftest.Record{
		Type: "A", Name: "c1.example.com", Content: "198.51.100.55", TTL: 300, Proxied: false,
	})
	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "c1"}
	onCF := revision.PublishRoute{
		ID: "rte_c1", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain: "c1.example.com",
			Fleet:  &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{
				Provider:  "cloudflare",
				Way:       resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
				TakesOver: []*resourcev1.TakeOver{{RecordId: handID}},
			},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_c1_cf", []revision.PublishRoute{onCF}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_c1_cf", onCF, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	onHZ := revision.PublishRoute{
		ID: "rte_c1", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		Before:  onCF.After,
		After: &resourcev1.Route{
			Domain:  "c1.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	var cfRows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		cfRows, err = tx.CloudflareRecordsOf(t.Context(), "rte_c1")
		return err
	})
	if len(cfRows) != 1 {
		t.Fatalf("expected 1 Cloudflare receipt, got %+v", cfRows)
	}
	// Every receipt state must be refused with structured LiveProviderMoveError
	// BEFORE the secondary/read-only Hetzner destination check runs (E3, E5).
	for _, st := range []string{
		store.CloudflarePublished,
		store.CloudflareUnreadable,
		store.CloudflareChanged,
		store.CloudflareGone,
		store.CloudflareWithdrawn,
		store.CloudflareWithdrawing,
	} {
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.MarkCloudflareRecord(t.Context(), cfRows[0].ID, st, time.Now())
		}); err != nil {
			t.Fatal(err)
		}
		_, err = s.pub.Plan(t.Context(), "chg_c1_hz_"+st, []revision.PublishRoute{onHZ}, nil)
		var moveErr *revision.LiveProviderMoveError
		if !errors.As(err, &moveErr) || !errors.Is(err, revision.ErrLiveProviderMove) {
			t.Fatalf("state=%s: Plan = %v, want *revision.LiveProviderMoveError (not read-only destination error)", st, err)
		}
		if moveErr.Domain != "c1.example.com" || moveErr.FromKind != "cloudflare" || moveErr.ToKind != "hetzner" {
			t.Fatalf("state=%s: structured metadata = %+v", st, moveErr)
		}
		if strings.Contains(strings.ToLower(err.Error()), "secondary") {
			t.Fatalf("state=%s: destination read-only error leaked ahead of scope refusal: %q", st, err.Error())
		}
	}
	if len(s.cf.Records(cfZone)) != 1 {
		t.Fatalf("Cloudflare live record was disturbed by refused plans: %+v", s.cf.Records(cfZone))
	}

	// E2: Deleting rte_c1 and creating rte_c2 for the same hostname on Hetzner
	// in the same change is also refused by the unified scope rule.
	delOld := revision.PublishRoute{
		ID: "rte_c1", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"}, Before: onCF.After, After: nil,
	}
	newOnHZ := revision.PublishRoute{
		ID: "rte_c2", Ref: resource.Ref{Kind: "route", Scope: "env_1", Name: "c2"}, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain:  "c1.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	if _, err := s.pub.Plan(t.Context(), "chg_replace_route", []revision.PublishRoute{delOld, newOnHZ}, nil); !errors.Is(err, revision.ErrLiveProviderMove) {
		t.Fatalf("delete+create across scopes in one change = %v, want ErrLiveProviderMove", err)
	}

	// Held-only route is also refused while its Cloudflare receipt exists.
	refHeld := resource.Ref{Kind: "route", Scope: "env_1", Name: "heldmove"}
	heldCF := revision.PublishRoute{
		ID: "rte_heldmove", Ref: refHeld, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain:  "heldmove.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_held_cf", []revision.PublishRoute{heldCF}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[refHeld] {
		if _, err := s.pub.Apply(t.Context(), "chg_held_cf", heldCF, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	heldHZ := revision.PublishRoute{
		ID: "rte_heldmove", Ref: refHeld, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		Before:  heldCF.After,
		After: &resourcev1.Route{
			Domain:  "heldmove.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	if _, err := s.pub.Plan(t.Context(), "chg_held_hz", []revision.PublishRoute{heldHZ}, nil); !errors.Is(err, revision.ErrLiveProviderMove) {
		t.Fatalf("Plan moving held receipt from Cloudflare to Hetzner = %v, want ErrLiveProviderMove", err)
	}

	// Removing the held route deletes its Cloudflare receipt; adding it again
	// on a primary Hetzner zone succeeds with zero writes to Cloudflare (H5).
	delHeld := revision.PublishRoute{
		ID: "rte_heldmove", Ref: refHeld, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"}, Before: heldCF.After, After: nil,
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_held_del", []revision.PublishRoute{delHeld}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[refHeld] {
		if _, err := s.pub.Apply(t.Context(), "chg_held_del", delHeld, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	s.hz.DeleteZone("example.com")
	s.hz.AddZone("example.com", "primary", 3600)
	s.now = s.now.Add(2 * time.Minute)
	cfCallsBefore := len(s.cf.Calls())
	freshHZ := revision.PublishRoute{
		ID: "rte_heldmove2", Ref: refHeld, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain:  "heldmove.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_held_fresh_hz", []revision.PublishRoute{freshHZ}, nil)
	if err != nil {
		t.Fatalf("Plan on Hetzner after removing Cloudflare route = %v", err)
	}
	for _, st := range stepsByRef[refHeld] {
		if _, err := s.pub.Apply(t.Context(), "chg_held_fresh_hz", freshHZ, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range s.cf.Calls()[cfCallsBefore:] {
		if strings.HasPrefix(call, "POST ") || strings.HasPrefix(call, "PUT ") || strings.HasPrefix(call, "DELETE ") {
			t.Fatalf("Cloudflare received write during fresh Hetzner publish: %s", call)
		}
	}
	var heldRows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		heldRows, err = tx.CloudflareRecordsOf(t.Context(), "rte_heldmove2")
		return err
	})
	if len(heldRows) != 1 || heldRows[0].Provider != "hetzner" {
		t.Fatalf("held rows after remove + fresh Hetzner publish = %+v, want 1 hetzner held row", heldRows)
	}
}

// C4 & M5: An edited Hetzner ownership comment is never treated as absent.
// Teardown lets go with a clear status message and Activity event (preserving
// ProviderKind in ReadEvent), drift marks it changed (not gone), and automated
// fleet withdrawal lets go once without retrying on subsequent unhealthy looks.
func TestHetznerEditedCommentLetsGoWithActivityAndStopsKeeperRetries(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "hz-2", Public: []netip.Addr{netip.MustParseAddr("203.0.113.11")}},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	// Part A: Single-server teardown after comment edit returns non-empty status
	// message, preserves the operator's record, and records ActionLetGo with ProviderKind.
	refA := resource.Ref{Kind: "route", Scope: "env_1", Name: "c4a"}
	routeA := revision.PublishRoute{
		ID: "rte_c4a", Ref: refA, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "c4a.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_c4a", []revision.PublishRoute{routeA}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pub.Apply(t.Context(), "chg_c4a", routeA, *stepsByRef[refA][0].Provider); err != nil {
		t.Fatal(err)
	}
	// Operator edits the comment at Hetzner.
	s.hz.ReplaceRecordComment("example.com", "c4a", "A", "203.0.113.10", "edited-by-operator")

	// Drift must mark it changed, NOT gone, and emit ActionLetGo with Drift=true (not ActionGone) (D8).
	if err := s.pub.Sync(t.Context(), "hetzner"); err != nil {
		t.Fatalf("Sync after comment edit: %v", err)
	}
	var drifted []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		drifted, err = tx.CloudflareRecordsOf(t.Context(), "rte_c4a")
		return err
	})
	if len(drifted) != 1 || drifted[0].State != store.CloudflareChanged {
		t.Fatalf("drift state after Hetzner comment edit = %+v, want CloudflareChanged (not gone)", drifted)
	}
	var driftLetGo, driftGone int
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		all, err := tx.ListEvents(t.Context(), 50)
		for i := range all {
			if all[i].Subject != "rte_c4a" {
				continue
			}
			if all[i].Action == publish.ActionGone {
				driftGone++
			}
			if all[i].Action == publish.ActionLetGo {
				if ev, ok := publish.ReadEvent(&all[i]); ok && ev.GetDrift() && ev.GetProviderKind() == "hetzner" {
					driftLetGo++
				}
			}
		}
		return err
	})
	if driftLetGo != 1 || driftGone != 0 {
		t.Fatalf("drift events for edited Hetzner comment: letGo(drift=true)=%d, gone=%d; want (1, 0)", driftLetGo, driftGone)
	}

	// Teardown must return a non-empty let-go message, keep the live record, and write ActionLetGo.
	delA := revision.PublishRoute{
		ID: "rte_c4a", Ref: refA, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: routeA.After, After: nil,
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_c4a_del", []revision.PublishRoute{delA}, nil)
	if err != nil {
		t.Fatal(err)
	}
	said, err := s.pub.Apply(t.Context(), "chg_c4a_del", delA, *stepsByRef[refA][0].Provider)
	if err != nil {
		t.Fatalf("Apply delete after comment edit: %v", err)
	}
	if !strings.Contains(said, "Dockwell let go") {
		t.Fatalf("teardown status message = %q, want non-empty message saying Dockwell let go", said)
	}
	// Live record must remain at Hetzner.
	foundEdited := false
	for _, rr := range s.hz.RRSets("example.com") {
		if rr.Name == "c4a" && rr.Type == "A" && len(rr.Records) == 1 && rr.Records[0].Comment == "edited-by-operator" {
			foundEdited = true
		}
	}
	if !foundEdited {
		t.Fatalf("teardown deleted operator-edited record: %+v", s.hz.RRSets("example.com"))
	}
	// Activity event must decode with ProviderKind == "hetzner" (M5 + C4).
	var events []store.Event
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		all, err := tx.ListEvents(t.Context(), 50)
		for i := range all {
			if all[i].Action == publish.ActionLetGo {
				events = append(events, all[i])
			}
		}
		return err
	})
	if len(events) == 0 {
		t.Fatalf("expected ActionLetGo Activity event, found none")
	}
	ev, ok := publish.ReadEvent(&events[0])
	if !ok || ev.GetProviderKind() != "hetzner" || ev.GetName() != "c4a.example.com" {
		t.Fatalf("ReadEvent(ActionLetGo) = %+v, %v; want ProviderKind=hetzner, Name=c4a.example.com", ev, ok)
	}

	// Part B: Fleet keeper automated withdrawal lets go ONCE and never retries on subsequent unhealthy looks.
	refB := resource.Ref{Kind: "route", Scope: "env_1", Name: "c4b"}
	routeB := revision.PublishRoute{
		ID: "rte_c4b", Ref: refB, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "c4b.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_c4b", []revision.PublishRoute{routeB}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[refB] {
		if _, err := s.pub.Apply(t.Context(), "chg_c4b", routeB, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	s1Healthy := true
	keeper := &fleetingress.Records{
		DB:       s.db,
		Recorder: s.pub,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{
				ID: "rte_c4b", Domain: "c4b.example.com", Ingress: []string{"srv_1", "srv_2"},
			}}, nil
		},
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{
				"srv_1": {netip.MustParseAddr("203.0.113.10")},
				"srv_2": {netip.MustParseAddr("203.0.113.11")},
			}
		},
		Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			if server == "srv_1" {
				return s1Healthy, true
			}
			return true, true
		},
	}
	// Publish both servers first.
	for range 2 {
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// Operator edits srv_1's record comment, then srv_1 goes unhealthy.
	s.hz.ReplaceRecordComment("example.com", "c4b", "A", "203.0.113.10", "hand-pinned")
	s1Healthy = false
	for range 3 {
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// srv_1's receipt must be gone from DB (let go) and its live value kept at Hetzner.
	var remaining []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		remaining, err = tx.CloudflareRecordsOf(t.Context(), "rte_c4b")
		return err
	})
	if len(remaining) != 1 || remaining[0].Content != "203.0.113.11" {
		t.Fatalf("after let-go withdrawal, remaining receipts = %+v, want only srv_2", remaining)
	}
	callsBefore := len(s.hz.Calls())
	// Further unhealthy ticks must issue ZERO Hetzner API calls for the let-go record.
	for range 3 {
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.hz.Calls()) != callsBefore {
		t.Fatalf("keeper retried after letting go of operator-edited record: calls went from %d to %d", callsBefore, len(s.hz.Calls()))
	}
}

// C5: Converting a live proxied Cloudflare record to fleet serving updates its
// receipt metadata in place without deleting and recreating the record, and
// Cloudflare keeps main's identity/comment behavior.
func TestCloudflareFleetConversionUpdatesReceiptInPlaceAndMatchesMainIdentity(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "c5"}
	single := revision.PublishRoute{
		ID: "rte_c5", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "c5.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_c5_1", []revision.PublishRoute{single}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_c5_1", single, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	recsBefore := s.cf.Records("example.com")
	if len(recsBefore) != 1 {
		t.Fatalf("expected 1 Cloudflare record, got %+v", recsBefore)
	}
	origID := recsBefore[0].ID

	// Convert to fleet serving: must keep the exact same Cloudflare record ID
	// with zero DELETE or POST calls to Cloudflare.
	fleet := revision.PublishRoute{
		ID: "rte_c5", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		Before:  single.After,
		After: &resourcev1.Route{
			Domain:  "c5.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_c5_2", []revision.PublishRoute{fleet}, nil)
	if err != nil {
		t.Fatal(err)
	}
	callsBefore := len(s.cf.Calls())
	var writesBefore int
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		all, err := tx.ListEvents(t.Context(), 50)
		for i := range all {
			if all[i].Subject == "rte_c5" && all[i].Action == publish.ActionWrite {
				writesBefore++
			}
		}
		return err
	})
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_c5_2", fleet, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range s.cf.Calls()[callsBefore:] {
		if strings.HasPrefix(call, "DELETE ") || strings.HasPrefix(call, "POST ") {
			t.Fatalf("Cloudflare fleet conversion mutated DNS instead of updating receipt in place: %s", call)
		}
	}
	// D4: Metadata-only conversion emits ZERO provider-write Activity events, matching main.
	var writesAfter int
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		all, err := tx.ListEvents(t.Context(), 50)
		for i := range all {
			if all[i].Subject == "rte_c5" && all[i].Action == publish.ActionWrite {
				writesAfter++
			}
		}
		return err
	})
	if writesAfter != writesBefore {
		t.Fatalf("metadata-only Cloudflare fleet conversion emitted %d provider-write events, want 0", writesAfter-writesBefore)
	}
	recsAfter := s.cf.Records("example.com")
	if len(recsAfter) != 1 || recsAfter[0].ID != origID {
		t.Fatalf("Cloudflare record ID changed from %q to %+v", origID, recsAfter)
	}
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_c5")
		return err
	})
	if len(rows) != 1 || rows[0].ID != origID || !rows[0].Fleet || rows[0].ServerID != "srv_1" {
		t.Fatalf("receipt after in-place Cloudflare fleet conversion = %+v", rows)
	}
}

// C6: A scoped Cloudflare Sync joining a global drift blocked by a Hetzner 429
// returns only Cloudflare's result (nil), and a skipped/errored Hetzner provider
// never advances its readAt timestamp.
func TestScopedSyncJoinsOnlyOwnProviderAndSkippedProviderReadAtStaysUnchanged(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	// Publish one record on Cloudflare and one on Hetzner.
	for _, tc := range []struct {
		id, name, domain, prov string
	}{
		{"rte_c6_cf", "c6cf", "c6cf.example.com", "cloudflare"},
		{"rte_c6_hz", "c6hz", "c6hz.example.com", "hetzner"},
	} {
		ref := resource.Ref{Kind: "route", Scope: "env_1", Name: tc.name}
		rt := revision.PublishRoute{
			ID: tc.id, Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
			After: &resourcev1.Route{
				Domain:  tc.domain,
				Publish: &resourcev1.RoutePublish{Provider: tc.prov, Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			},
		}
		stepsByRef, err := s.pub.Plan(t.Context(), "chg_"+tc.id, []revision.PublishRoute{rt}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range stepsByRef[ref] {
			if _, err := s.pub.Apply(t.Context(), "chg_"+tc.id, rt, *st.Provider); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Make Hetzner return 429 on drift reads, and join a Cloudflare Sync onto an
	// in-flight global drift.
	s.hz.TooMany = func(string) bool { return true }
	joined := make(chan struct{})
	s.pub.OnJoin(func(prov string) {
		if prov == "cloudflare" {
			close(joined)
		}
	})
	cfStarted := make(chan struct{})
	cfRelease := make(chan struct{})
	var once sync.Once
	s.cf.Limit(func(asked string) bool {
		if strings.Contains(asked, "/dns_records") {
			once.Do(func() {
				close(cfStarted)
				<-cfRelease
			})
		}
		return false
	})

	driftDone := make(chan error, 1)
	go func() { driftDone <- s.pub.Drift(t.Context()) }()
	<-cfStarted

	syncDone := make(chan error, 1)
	go func() { syncDone <- s.pub.Sync(t.Context(), "cloudflare") }()
	<-joined
	close(cfRelease)

	if err := <-syncDone; err != nil {
		t.Fatalf("scoped Cloudflare Sync joining global drift with Hetzner 429 returned error: %v", err)
	}
	if err := <-driftDone; err == nil {
		t.Fatalf("global Drift expected Hetzner 429 error, got nil")
	}
	_, cfReadAt, err := s.pub.Managed(t.Context(), "cloudflare")
	if err != nil || cfReadAt == nil {
		t.Fatalf("Cloudflare Managed readAt = %v, %v; want non-nil after completed read", cfReadAt, err)
	}
	_, hzReadAt, err := s.pub.Managed(t.Context(), "hetzner")
	if err != nil || hzReadAt != nil {
		t.Fatalf("Hetzner Managed readAt = %v, %v; want nil after 429 failure", hzReadAt, err)
	}

	// Next global drift skips throttled Hetzner; Hetzner readAt must STILL stay nil!
	s.cf.Limit(nil)
	if err := s.pub.Drift(t.Context()); err != nil {
		t.Fatalf("second global Drift with throttled Hetzner skipped = %v, want nil", err)
	}
	_, hzReadAt, err = s.pub.Managed(t.Context(), "hetzner")
	if err != nil || hzReadAt != nil {
		t.Fatalf("Hetzner Managed readAt advanced when skipped! got %v, %v", hzReadAt, err)
	}
}

// C5 + Additional checks: Cloudflare keeps main's identity rules (matching by
// zone ID across Cloudflare connections), ignores comment differences on
// Cloudflare, and keeps main's withdrawal path without Hetzner-only guards.
func TestCloudflareKeepsMainIdentityCommentAndWithdrawalRules(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf1", "cf-one", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_cf2", "cf-two", "cloudflare", testCFToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "cfmain"}
	rt := revision.PublishRoute{
		ID: "rte_cfmain", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain: "cfmain.example.com",
			Fleet:  &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{
				Provider: "cf-one",
				Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
			},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_cfmain", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_cfmain", rt, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	// Publish the held fleet receipt so the live A record exists at Cloudflare.
	var rows []store.CloudflareRecord
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_cfmain")
		return err
	}); err != nil || len(rows) != 1 {
		t.Fatalf("CloudflareRecordsOf = %+v, %v", rows, err)
	}
	if err := s.pub.PutBack(t.Context(), rows[0].ID); err != nil {
		t.Fatalf("PutBack on cf-one: %v", err)
	}

	// Second Cloudflare connection to the same Cloudflare zone ID must see the
	// receipt written by cf-one as Dockwell's own (matching by zone ID as on main).
	chk, err := s.pub.Check(t.Context(), publish.CheckAsk{
		Server: "srv_1", Project: "prj_1", Name: "cfmain.example.com", Provider: "cf-two", Admin: true,
	})
	if err != nil {
		t.Fatalf("Check through second Cloudflare connection: %v", err)
	}
	if chk.GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_OURS {
		t.Fatalf("Check state through second Cloudflare connection = %v, want OURS", chk.GetState())
	}

	// Edit the record's comment at Cloudflare directly, then withdraw the only
	// live Cloudflare record: on Cloudflare (as on main), withdrawal succeeds
	// without Hetzner-only comment rejection or keep-one sibling requirement.
	recs := s.cf.Records("example.com")
	if len(recs) != 1 {
		t.Fatalf("Cloudflare records = %+v, want 1", recs)
	}
	s.cf.EditInPlace("example.com", recs[0].ID, func(r *cftest.Record) {
		r.Comment = "edited by operator"
	})

	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_cfmain")
		return err
	}); err != nil || len(rows) != 1 {
		t.Fatalf("CloudflareRecordsOf after PutBack = %+v, %v", rows, err)
	}
	if err := s.pub.Withdraw(t.Context(), rows[0].ID); err != nil {
		t.Fatalf("Cloudflare Withdraw = %v, want nil (main behavior)", err)
	}
	if got := s.cf.Records("example.com"); len(got) != 0 {
		t.Fatalf("Cloudflare records after Withdraw = %+v, want 0", got)
	}
}

// D3: Changing between two Cloudflare connections for the same zone ID is NOT a
// provider move; the receipt transfers in place to cf-two with zero DNS writes,
// and revoking cf-one's token before a server IP change proves the keeper uses
// cf-two to readdress the live record.
func TestCloudflareConnectionChangeSameZoneIDKeepsWorkingAndReaddresses(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	const cfToken2 = "cf-publish-token-second-0123456789abcdefghi"
	s.cf.SetToken(cfToken2, &cftest.Token{Reads: []string{"example.com"}, Writes: []string{"example.com"}})
	s.saveProvider(t, "dnp_cf1", "cf-one", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_cf2", "cf-two", "cloudflare", cfToken2, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "d3"}
	onCF1 := revision.PublishRoute{
		ID: "rte_d3", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain:  "d3.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cf-one", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_d3_1", []revision.PublishRoute{onCF1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_d3_1", onCF1, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_d3")
		return err
	})
	if err := s.pub.PutBack(t.Context(), rows[0].ID); err != nil {
		t.Fatal(err)
	}

	// Switch connection name from cf-one to cf-two for the SAME Cloudflare zone ID.
	onCF2 := revision.PublishRoute{
		ID: "rte_d3", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		Before:  onCF1.After,
		After: &resourcev1.Route{
			Domain:  "d3.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cf-two", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_d3_2", []revision.PublishRoute{onCF2}, nil)
	if err != nil {
		t.Fatalf("Plan switching cf-one -> cf-two on same Cloudflare zone = %v, want nil", err)
	}
	callsBefore := len(s.cf.Calls())
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_d3_2", onCF2, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range s.cf.Calls()[callsBefore:] {
		if strings.HasPrefix(call, "DELETE ") || strings.HasPrefix(call, "POST ") {
			t.Fatalf("cf-one -> cf-two mutated Cloudflare DNS: %s", call)
		}
	}
	// Assert the receipt itself was reassigned to cf-two, then revoke cf-one's token.
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_d3")
		return err
	})
	if len(rows) != 1 || rows[0].Provider != "cf-two" {
		t.Fatalf("receipt after cf-one -> cf-two = %+v, want provider=cf-two", rows)
	}
	s.cf.SetToken(testCFToken, nil)

	// Now change srv_1's IP address and run the keeper: DNS must update via cf-two!
	srvIP := netip.MustParseAddr("198.51.100.77")
	keeper := &fleetingress.Records{
		DB:       s.db,
		Recorder: s.pub,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{
				ID: "rte_d3", Domain: "d3.example.com", Ingress: []string{"srv_1"},
			}}, nil
		},
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{"srv_1": {srvIP}}
		},
		Healthy: func(context.Context, string, string, []string, fleetingress.Family) (bool, bool) {
			return true, true
		},
	}
	if err := keeper.Look(t.Context()); err != nil {
		t.Fatal(err)
	}
	recs := s.cf.Records("example.com")
	if len(recs) != 1 || recs[0].Content != "198.51.100.77" {
		t.Fatalf("after server IP change following cf-one -> cf-two, Cloudflare records = %+v, want [198.51.100.77]", recs)
	}
}

// D4: On Cloudflare, drift marking an edited unhealthy server's record as
// changed still lets the fleet keeper withdraw it when a healthy sibling exists
// (preserving main behavior; Hetzner-only skip rules stay on Hetzner).
func TestCloudflareKeeperWithdrawsAfterDriftChanged(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "cf-2", Public: []netip.Addr{netip.MustParseAddr("203.0.113.11")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "d4"}
	rt := revision.PublishRoute{
		ID: "rte_d4", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "d4.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_d4", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_d4", rt, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	s1Healthy := true
	keeper := &fleetingress.Records{
		DB:       s.db,
		Recorder: s.pub,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{
				ID: "rte_d4", Domain: "d4.example.com", Ingress: []string{"srv_1", "srv_2"},
			}}, nil
		},
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{
				"srv_1": {netip.MustParseAddr("203.0.113.10")},
				"srv_2": {netip.MustParseAddr("203.0.113.11")},
			}
		},
		Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			if server == "srv_1" {
				return s1Healthy, true
			}
			return true, true
		},
	}
	for range 2 {
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	// Operator edits srv_1's A record content in place at Cloudflare, then drift runs.
	var editedID string
	for _, r := range s.cf.Records("example.com") {
		if r.Content == "203.0.113.10" {
			editedID = r.ID
		}
	}
	if editedID == "" {
		t.Fatalf("missing srv_1 Cloudflare record: %+v", s.cf.Records("example.com"))
	}
	s.cf.EditInPlace("example.com", editedID, func(r *cftest.Record) {
		r.Content = "198.51.100.99"
	})
	if err := s.pub.Sync(t.Context(), "cloudflare"); err != nil {
		t.Fatalf("Cloudflare Sync after edit: %v", err)
	}
	var row store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		row, err = tx.CloudflareRecordByID(t.Context(), editedID)
		return err
	})
	if row.State != store.CloudflareChanged {
		t.Fatalf("drifted Cloudflare row state = %q, want changed", row.State)
	}

	// srv_1 goes unhealthy; on Cloudflare (as on main), the keeper MUST still withdraw it.
	s1Healthy = false
	for range 3 {
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	recs := s.cf.Records("example.com")
	if len(recs) != 1 || recs[0].Content != "203.0.113.11" {
		t.Fatalf("Cloudflare keeper failed to withdraw drifted-changed record: records = %+v, want only srv_2", recs)
	}
}

// C9: Drift drains queued probe cleanups by pinned connection name and zone
// independently of cloudflare_records inventory (even for a custom-named
// provider with zero managed records).
func TestDriftDrainsQueuedProbeForCustomNamedProviderWithZeroReceipts(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_team", "team-dns", "hetzner", testHZToken, []string{"example.com"})
	s.hz.AddRecord("example.com", "_dockwell-check-c9", "TXT", `"probe-val-c9"`, "", 60)

	zones, err := s.pub.Providers.APIFor("hetzner", testHZToken)
	if err != nil {
		t.Fatal(err)
	}
	found, err := zones.Zones(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("Zones = %+v, %v", found, err)
	}
	s.pub.Providers.QueueProbeCleanups("team-dns", "hetzner", []dnsproviders.PendingProbeCleanup{{
		Zone:  found[0],
		Name:  "_dockwell-check-c9.example.com",
		Value: "probe-val-c9",
	}})

	// Zero rows exist in cloudflare_records, yet Drift must drain team-dns's queued probe.
	if err := s.pub.Drift(t.Context()); err != nil {
		t.Fatalf("Drift = %v", err)
	}
	if left := s.pub.Providers.PendingProbeCleanups(); len(left) != 0 {
		t.Fatalf("queued probe survived Drift on custom-named provider with zero receipts: %+v", left)
	}
	for _, rr := range s.hz.RRSets("example.com") {
		if rr.Name == "_dockwell-check-c9" {
			t.Fatalf("stranded probe TXT still present at Hetzner after Drift: %+v", rr)
		}
	}
}

// E7: Switching between two equivalent Cloudflare connections in the same scope
// (same zone ID) reassigns BOTH never-published held receipts AND already-withdrawn
// receipts in place so PutBack succeeds through the new connection after the old
// connection's token is revoked.
func TestCloudflareEquivalentConnectionSwitchReassignsHeldAndWithdrawnReceipts(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "cf-2", Public: []netip.Addr{netip.MustParseAddr("203.0.113.11")}},
	})
	const cfToken2 = "cf-publish-token-e7-0123456789abcdefghijklm"
	s.cf.SetToken(cfToken2, &cftest.Token{Reads: []string{"example.com"}, Writes: []string{"example.com"}})
	s.saveProvider(t, "dnp_cf1", "cf-one", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_cf2", "cf-two", "cloudflare", cfToken2, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "e7"}
	onCF1 := revision.PublishRoute{
		ID: "rte_e7", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "e7.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cf-one", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_e7_1", []revision.PublishRoute{onCF1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_e7_1", onCF1, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	// srv_1 stays a never-published held receipt ("held:...").
	// srv_2 is published via PutBack, then withdrawn via Withdraw (an already-withdrawn receipt).
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_e7")
		return err
	})
	var heldID, withdrawnID string
	for _, r := range rows {
		if r.ServerID == "srv_1" {
			heldID = r.ID
		}
		if r.ServerID == "srv_2" {
			withdrawnID = r.ID
		}
	}
	if !strings.HasPrefix(heldID, "held:") || withdrawnID == "" {
		t.Fatalf("initial receipts = %+v", rows)
	}
	if err := s.pub.PutBack(t.Context(), withdrawnID); err != nil {
		t.Fatal(err)
	}
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_e7")
		return err
	})
	for _, r := range rows {
		if r.ServerID == "srv_2" {
			withdrawnID = r.ID
		}
	}
	if err := s.pub.Withdraw(t.Context(), withdrawnID); err != nil {
		t.Fatal(err)
	}

	// Switch the route from cf-one to cf-two (same Cloudflare zone ID).
	onCF2 := revision.PublishRoute{
		ID: "rte_e7", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		Before:  onCF1.After,
		After: &resourcev1.Route{
			Domain:  "e7.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cf-two", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_e7_2", []revision.PublishRoute{onCF2}, nil)
	if err != nil {
		t.Fatalf("Plan switching held+withdrawn route to cf-two = %v", err)
	}
	eventsBefore := 0
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		evs, err := tx.ListEvents(t.Context(), 100)
		eventsBefore = len(evs)
		return err
	})
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_e7_2", onCF2, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	// Both receipts must still exist, both reassigned to cf-two, with zero new write events.
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_e7")
		return err
	})
	if len(rows) != 2 {
		t.Fatalf("receipts dropped during equivalent Cloudflare switch: got %d (%+v), want 2", len(rows), rows)
	}
	for _, r := range rows {
		if r.Provider != "cf-two" || r.State != store.CloudflareWithdrawn {
			t.Fatalf("receipt %s after switch = provider %q state %q, want cf-two/withdrawn", r.ID, r.Provider, r.State)
		}
	}
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		evs, err := tx.ListEvents(t.Context(), 100)
		if len(evs) != eventsBefore {
			t.Fatalf("reassignment emitted %d Activity events, want 0", len(evs)-eventsBefore)
		}
		return err
	})
	// Revoke cf-one's token and verify PutBack publishes BOTH receipts via cf-two!
	s.cf.SetToken(testCFToken, nil)
	for _, r := range rows {
		if err := s.pub.PutBack(t.Context(), r.ID); err != nil {
			t.Fatalf("PutBack(%s) via cf-two after revoking cf-one = %v", r.ID, err)
		}
	}
	if recs := s.cf.Records("example.com"); len(recs) != 2 {
		t.Fatalf("Cloudflare records after PutBack of held+withdrawn via cf-two = %+v, want 2", recs)
	}
}

// C5: Removing a Cloudflare route whose live record was externally edited stays
// quiet as on main (no cloudflare.let_go Activity event) and leaves the edited
// record untouched at Cloudflare.
func TestCloudflareRouteRemovalExternallyEditedRecordStaysQuietNoLetGo(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "c5quiet"}
	rt := revision.PublishRoute{
		ID: "rte_c5quiet", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "c5quiet.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_c5q_1", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pub.Apply(t.Context(), "chg_c5q_1", rt, *stepsByRef[ref][0].Provider); err != nil {
		t.Fatal(err)
	}
	recs := s.cf.Records("example.com")
	if len(recs) != 1 {
		t.Fatalf("Cloudflare records = %+v, want 1", recs)
	}
	// Operator edits the record's IP externally at Cloudflare.
	s.cf.EditInPlace("example.com", recs[0].ID, func(r *cftest.Record) {
		r.Content = "198.51.100.99"
	})
	delRt := revision.PublishRoute{
		ID: "rte_c5quiet", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: rt.After, After: nil,
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_c5q_del", []revision.PublishRoute{delRt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pub.Apply(t.Context(), "chg_c5q_del", delRt, *stepsByRef[ref][0].Provider); err != nil {
		t.Fatalf("Apply delete after external edit = %v", err)
	}
	// Record must remain at Cloudflare with the operator's IP, and ZERO let_go events may be recorded.
	recs = s.cf.Records("example.com")
	if len(recs) != 1 || recs[0].Content != "198.51.100.99" {
		t.Fatalf("Cloudflare edited record was not preserved: %+v", recs)
	}
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		evs, err := tx.ListEvents(t.Context(), 50)
		for _, ev := range evs {
			if ev.Action == publish.ActionLetGo {
				t.Fatalf("Cloudflare removal emitted unexpected cloudflare.let_go event: %+v", ev)
			}
		}
		return err
	})
}

// C5: Global drift groups Cloudflare rows by zone ID alone (reading the zone
// once under its first receipt's connection, matching main), so a second
// Cloudflare connection whose token is unreadable does not mark its rows
// unreadable while the equivalent zone is readable through the first connection.
func TestGlobalDriftGroupsCloudflareRowsByZoneID(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	const badToken = "cf-revoked-token-0123456789abcdefghijklmnop"
	s.saveProvider(t, "dnp_cf1", "cf-one", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_cf2", "cf-two", "cloudflare", badToken, []string{"example.com"})

	zones, err := s.provs.APIFor("cloudflare", testCFToken)
	if err != nil {
		t.Fatal(err)
	}
	found, err := zones.Zones(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("Zones = %+v, %v", found, err)
	}
	zoneID := found[0].ID
	comment1 := "dockwell inst_test rte_g1"
	comment2 := "dockwell inst_test rte_g2"
	id1 := s.cf.Put("example.com", cftest.Record{Type: "A", Name: "a.example.com", Content: "203.0.113.10", TTL: 60, Comment: comment1})
	id2 := s.cf.Put("example.com", cftest.Record{Type: "A", Name: "b.example.com", Content: "203.0.113.11", TTL: 60, Comment: comment2})
	if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
		if err := tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
			ID: id1, Provider: "cf-one", ZoneID: zoneID, Zone: "example.com", Name: "a.example.com", Type: "A",
			Content: "203.0.113.10", TTL: 60, Comment: comment1, RouteID: "rte_g1", ChangeID: "chg_1", State: store.CloudflarePublished, CreatedAt: s.now,
		}); err != nil {
			return err
		}
		return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
			ID: id2, Provider: "cf-two", ZoneID: zoneID, Zone: "example.com", Name: "b.example.com", Type: "A",
			Content: "203.0.113.11", TTL: 60, Comment: comment2, RouteID: "rte_g2", ChangeID: "chg_2", State: store.CloudflarePublished, CreatedAt: s.now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	callsBefore := len(s.cf.Calls())
	if err := s.pub.Drift(t.Context()); err != nil {
		t.Fatalf("global Drift = %v", err)
	}
	dnsReads := 0
	for _, c := range s.cf.Calls()[callsBefore:] {
		if strings.Contains(c, "/dns_records") {
			dnsReads++
		}
	}
	if dnsReads != 1 {
		t.Fatalf("global Drift read Cloudflare zone %d times, want 1 (grouped by zone ID)", dnsReads)
	}
	var row2 store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		row2, err = tx.CloudflareRecordByID(t.Context(), id2)
		return err
	})
	if row2.State != store.CloudflarePublished {
		t.Fatalf("cf-two row state after global Drift = %q, want published (grouped with cf-one)", row2.State)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// E4: Hetzner fleet withdrawal records CloudflareWithdrawing before calling
// Hetzner, so an ambiguous timeout after Hetzner deletes the record reconciles
// to withdrawn on drift (never gone) and restores cleanly on recovery via
// either drift+PutBack or direct PutBack; if Hetzner did not delete it, drift
// reconciles it back to published with zero drift events.
func TestHetznerWithdrawalTimeoutReconcilesOnDriftAndRecovery(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "hz-2", Public: []netip.Addr{netip.MustParseAddr("198.51.100.20")}},
	})
	// Wrap Hetzner client so we can fail remove_records AFTER Hetzner executes it,
	// or BEFORE Hetzner receives it.
	var mu sync.Mutex
	failAfterRemove := false
	failBeforeRemove := false
	baseFactory := s.provs.Hetzner
	s.provs.Hetzner = func(token string) dnsproviders.API {
		hz := baseFactory(token).(*dnsproviders.Hetzner)
		orig := hz.Client.(*http.Client)
		wrapped := *orig
		origRT := orig.Transport
		if origRT == nil {
			origRT = http.DefaultTransport
		}
		wrapped.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			after := failAfterRemove
			before := failBeforeRemove
			mu.Unlock()
			if strings.Contains(req.URL.Path, "/actions/remove_records") {
				if before {
					return nil, context.DeadlineExceeded
				}
				resp, err := origRT.RoundTrip(req)
				if err == nil && after {
					_ = resp.Body.Close()
					return nil, context.DeadlineExceeded
				}
				return resp, err
			}
			return origRT.RoundTrip(req)
		})
		hz.Client = &wrapped
		return hz
	}
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "e4"}
	rt := revision.PublishRoute{
		ID: "rte_e4", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "e4.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_e4", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_e4", rt, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	// Publish both held rows.
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_e4")
		return err
	})
	for _, r := range rows {
		if err := s.pub.PutBack(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	findSrv2 := func() store.CloudflareRecord {
		t.Helper()
		var list []store.CloudflareRecord
		if err := s.db.View(t.Context(), func(tx *store.Tx) error {
			var err error
			list, err = tx.CloudflareRecordsOf(t.Context(), "rte_e4")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, r := range list {
			if r.ServerID == "srv_2" {
				return r
			}
		}
		t.Fatalf("missing srv_2 receipt in %+v", list)
		return store.CloudflareRecord{}
	}

	// Path A: Hetzner executes remove_records, then response times out ->
	// receipt is CloudflareWithdrawing -> drift reconciles to CloudflareWithdrawn
	// (NOT CloudflareGone!) -> PutBack restores it.
	mu.Lock()
	failAfterRemove = true
	mu.Unlock()
	srv2 := findSrv2()
	if err := s.pub.Withdraw(t.Context(), srv2.ID); err == nil {
		t.Fatal("expected Withdraw timeout error when remove_records response drops")
	}
	mu.Lock()
	failAfterRemove = false
	mu.Unlock()
	if got := findSrv2().State; got != store.CloudflareWithdrawing {
		t.Fatalf("state after ambiguous Hetzner withdrawal timeout = %q, want withdrawing", got)
	}
	if err := s.pub.Sync(t.Context(), "hetzner"); err != nil {
		t.Fatalf("Sync after ambiguous withdrawal = %v", err)
	}
	if got := findSrv2().State; got != store.CloudflareWithdrawn {
		t.Fatalf("state after drift reconciled completed withdrawal = %q, want withdrawn (not gone)", got)
	}
	if err := s.pub.PutBack(t.Context(), findSrv2().ID); err != nil {
		t.Fatalf("PutBack after drift reconciliation = %v", err)
	}
	if got := findSrv2().State; got != store.CloudflarePublished {
		t.Fatalf("state after PutBack = %q, want published", got)
	}

	// Path B: Ambiguous timeout again, then server recovers BEFORE drift runs ->
	// direct PutBack on CloudflareWithdrawing recreates the missing record.
	mu.Lock()
	failAfterRemove = true
	mu.Unlock()
	if err := s.pub.Withdraw(t.Context(), findSrv2().ID); err == nil {
		t.Fatal("expected Withdraw timeout error in Path B")
	}
	mu.Lock()
	failAfterRemove = false
	mu.Unlock()
	if got := findSrv2().State; got != store.CloudflareWithdrawing {
		t.Fatalf("Path B state = %q, want withdrawing", got)
	}
	if err := s.pub.PutBack(t.Context(), findSrv2().ID); err != nil {
		t.Fatalf("direct PutBack on withdrawing row = %v", err)
	}
	if got := findSrv2().State; got != store.CloudflarePublished {
		t.Fatalf("Path B state after PutBack = %q, want published", got)
	}

	// Path C: Request fails BEFORE Hetzner deletes the record ->
	// receipt stays withdrawing -> drift sees it still live and reconciles back to published.
	mu.Lock()
	failBeforeRemove = true
	mu.Unlock()
	if err := s.pub.Withdraw(t.Context(), findSrv2().ID); err == nil {
		t.Fatal("expected Withdraw timeout error in Path C")
	}
	mu.Lock()
	failBeforeRemove = false
	mu.Unlock()
	if err := s.pub.Sync(t.Context(), "hetzner"); err != nil {
		t.Fatalf("Sync in Path C = %v", err)
	}
	if got := findSrv2().State; got != store.CloudflarePublished {
		t.Fatalf("Path C state after drift saw live record intact = %q, want published", got)
	}
}

// F1: On Hetzner, ordinary Withdraw keeps the last-live-record guard, while
// compromised-server emergency fallback (EntryFallback{Exclude, Emergency: true})
// calls WithdrawCompromised and removes the compromised server's last direct
// record and the entry record, leaving zero answers in DNS.
func TestHetznerCompromisedServerEmergencyFallbackRemovesLastDirectRecord(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {
			Name: "hz-1",
			Public: []netip.Addr{
				netip.MustParseAddr("203.0.113.10"),
				netip.MustParseAddr("2001:db8::10"),
			},
		},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "f1"}
	rt := revision.PublishRoute{
		ID: "rte_f1", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain:  "f1.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_f1", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_f1", rt, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_f1")
		return err
	})
	for _, r := range rows {
		if err := s.pub.PutBack(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Enable an IPv4-only Hetzner entry: A is withdrawn, AAAA stays live as the last AAAA record.
	asset := store.CloudAsset{
		Name:   "f1.example.com",
		Marker: "entry-f1",
		IPv4:   "198.51.100.200",
	}
	if err := s.pub.EntryDNS(t.Context(), asset, true, func(string) bool { return true }); err != nil {
		t.Fatalf("EntryDNS: %v", err)
	}
	var aaaaID string
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_f1")
		for _, r := range rows {
			if r.Type == "AAAA" {
				aaaaID = r.ID
			}
		}
		return err
	})
	if aaaaID == "" {
		t.Fatal("missing AAAA receipt")
	}
	// Ordinary Withdraw MUST still refuse to remove the last live AAAA record.
	if err := s.pub.Withdraw(t.Context(), aaaaID); !errors.Is(err, dnsproviders.ErrLastLiveRecord) {
		t.Fatalf("ordinary Withdraw on last live Hetzner AAAA = %v, want ErrLastLiveRecord", err)
	}
	// Compromised-server emergency fallback calls WithdrawCompromised and removes
	// BOTH the compromised server's last live AAAA AND the entry's A record.
	working, err := s.pub.FallbackEntryDNS(t.Context(), asset, publish.EntryFallback{
		Exclude:   "srv_1",
		Emergency: true,
	}, func(store.CloudflareRecord) bool { return false })
	if err != nil {
		t.Fatalf("FallbackEntryDNS emergency on Hetzner = %v, want nil", err)
	}
	if working {
		t.Fatal("expected working=false when no healthy server remains")
	}
	if rrs := s.hz.RRSets("example.com"); len(rrs) != 0 {
		t.Fatalf("records remained at Hetzner after compromised-server emergency fallback: %+v", rrs)
	}
}

// F2: Removing a DNS connection while records still name it is refused unless
// the same change removes those routes, and each record's provider kind comes
// from the row itself (never from looking up a connection name), so even if a
// connection name were ever reused as another kind, drift never misclassifies
// Cloudflare rows as Hetzner or marks them gone.
func TestRemovingProviderWithRecordsRefusedAndReceiptKindIndependentOfConnectionName(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_dns", "dns", "cloudflare", testCFToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "f2"}
	rt := revision.PublishRoute{
		ID: "rte_f2", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "f2.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "dns", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_f2_pub", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pub.Apply(t.Context(), "chg_f2_pub", rt, *stepsByRef[ref][0].Provider); err != nil {
		t.Fatal(err)
	}
	// Verify provider_kind was persisted directly on the row.
	var savedRows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		savedRows, err = tx.CloudflareRecordsOf(t.Context(), "rte_f2")
		return err
	})
	if len(savedRows) != 1 || savedRows[0].ProviderKind != "cloudflare" {
		t.Fatalf("stored receipt = %+v, want ProviderKind=cloudflare", savedRows)
	}

	// Removing connection "dns" alone while f2.example.com still holds records must be refused.
	delProv := revision.PublishProvider{
		Ref:    resource.Ref{Kind: dnsprovider.Kind, Scope: "org_1", Name: "dns"},
		ID:     "dnp_dns",
		Before: &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: testCFToken},
		After:  nil,
	}
	if _, err := s.pub.Plan(t.Context(), "chg_f2_del_prov", nil, []revision.PublishProvider{delProv}); err == nil || !strings.Contains(err.Error(), "f2.example.com") {
		t.Fatalf("removing provider with active records = %v, want refusal naming f2.example.com", err)
	}
	// Removing connection "dns" in the SAME change that removes f2.example.com's route is allowed.
	delRoute := revision.PublishRoute{
		ID: "rte_f2", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: rt.After, After: nil,
	}
	if _, err := s.pub.Plan(t.Context(), "chg_f2_del_both", []revision.PublishRoute{delRoute}, []revision.PublishProvider{delProv}); err != nil {
		t.Fatalf("removing provider together with its route = %v, want nil", err)
	}

	// Even if connection "dns" is removed out-of-band and reconnected as Hetzner,
	// first verify Plan refuses reconnecting "dns" as another kind while
	// Cloudflare records still name it; then apply out-of-band to prove the
	// stored Cloudflare receipt keeps ProviderKind="cloudflare":
	// 1) Drift marks it unreadable with provider_kind="cloudflare" (NOT gone as hetzner).
	// 2) Re-planning the route refuses Cloudflare -> Hetzner (never "Hetzner -> Hetzner").
	s.deleteProvider(t, "dns")
	recreateAsHZ := revision.PublishProvider{
		Ref:    resource.Ref{Kind: dnsprovider.Kind, Scope: "org_1", Name: "dns"},
		Before: nil,
		After:  &resourcev1.DnsProvider{Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: testHZToken, EveryProject: true},
	}
	if _, err := s.pub.Plan(t.Context(), "chg_f2_recreate_hz", nil, []revision.PublishProvider{recreateAsHZ}); err == nil || !strings.Contains(err.Error(), "Cloudflare") {
		t.Fatalf("reconnecting dns as Hetzner while Cloudflare records exist = %v, want refusal", err)
	}
	s.saveProvider(t, "dnp_dns", "dns", "hetzner", testHZToken, []string{"example.com"})
	if err := s.pub.Drift(t.Context()); err != nil {
		t.Fatalf("Drift after name reuse = %v", err)
	}
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		savedRows, err = tx.CloudflareRecordsOf(t.Context(), "rte_f2")
		return err
	})
	if len(savedRows) != 1 || savedRows[0].State != store.CloudflareUnreadable {
		t.Fatalf("row state after drift with mismatched provider kind = %+v, want unreadable (not gone)", savedRows)
	}
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		evs, err := tx.ListEvents(t.Context(), 50)
		for i := range evs {
			if evs[i].Action == publish.ActionGone && evs[i].Subject == "rte_f2" {
				if ev, ok := publish.ReadEvent(&evs[i]); ok && ev.GetProviderKind() != "cloudflare" {
					t.Fatalf("drift event misclassified Cloudflare row as %q", ev.GetProviderKind())
				}
			}
		}
		return err
	})
	replan := revision.PublishRoute{
		ID: "rte_f2", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: rt.After, After: rt.After,
	}
	_, err = s.pub.Plan(t.Context(), "chg_f2_replan", []revision.PublishRoute{replan}, nil)
	var moveErr *revision.LiveProviderMoveError
	if !errors.As(err, &moveErr) || moveErr.FromKind != "cloudflare" || moveErr.ToKind != "hetzner" {
		t.Fatalf("re-plan after name reuse = %v (moveErr=%+v), want Cloudflare -> Hetzner refusal", err, moveErr)
	}
}

// F3: Rotating a connection's token to a different Hetzner project whose zone
// ID differs is refused naming the zone that moved, and a same-connection
// cross-zone refusal never produces the self-contradictory "at Hetzner. Moving
// them to Hetzner" wording.
func TestTokenSwapMovingZoneIDRefusedAndSameConnectionRefusalWording(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	const hzTok2 = "hz-project2-token-0123456789abcdefghijklm"
	hz2 := hztest.New(hzTok2, "other.invalid")
	hz2.AddZone("example.com", "primary", 3600) // different zone ID than s.hz's example.com
	hz2Srv := httptest.NewServer(hz2)
	t.Cleanup(hz2Srv.Close)

	origFactory := s.provs.Hetzner
	s.provs.Hetzner = func(token string) dnsproviders.API {
		if token == hzTok2 {
			return &dnsproviders.Hetzner{Token: token, Base: hz2Srv.URL + "/v1", Client: hz2Srv.Client(), PollInterval: time.Millisecond}
		}
		return origFactory(token)
	}
	s.saveProvider(t, "dnp_hz", "hz", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "f3"}
	rt := revision.PublishRoute{
		ID: "rte_f3", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"},
		After: &resourcev1.Route{
			Domain:  "f3.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hz", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_f3_1", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_f3_1", rt, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}

	// Token swap to project 2 (different zone ID for example.com) MUST be refused naming example.com.
	swap := revision.PublishProvider{
		Ref:    resource.Ref{Kind: dnsprovider.Kind, Scope: "org_1", Name: "hz"},
		ID:     "dnp_hz",
		Before: &resourcev1.DnsProvider{Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: testHZToken, EveryProject: true},
		After:  &resourcev1.DnsProvider{Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hzTok2, EveryProject: true},
	}
	_, err = s.pub.Plan(t.Context(), "chg_f3_swap", nil, []revision.PublishProvider{swap})
	if !errors.Is(err, revision.ErrLiveProviderMove) {
		t.Fatalf("token swap moving zone ID = %v, want ErrLiveProviderMove", err)
	}
	if !strings.Contains(err.Error(), "example.com") {
		t.Fatalf("token swap refusal should name the moved zone example.com, got: %q", err.Error())
	}

	// Also verify same-connection cross-zone refusal in checkScopeRule never says
	// the self-contradictory "at Hetzner. Moving them to Hetzner".
	s.saveProvider(t, "dnp_hz", "hz", "hetzner", hzTok2, []string{"example.com"})
	replan := revision.PublishRoute{
		ID: "rte_f3", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1"}, Before: rt.After, After: rt.After,
	}
	_, err = s.pub.Plan(t.Context(), "chg_f3_replan", []revision.PublishRoute{replan}, nil)
	if !errors.Is(err, revision.ErrLiveProviderMove) {
		t.Fatalf("replan after zone ID mismatch = %v, want ErrLiveProviderMove", err)
	}
	if strings.Contains(err.Error(), "at Hetzner. Moving them to Hetzner") {
		t.Fatalf("self-contradictory refusal wording fired: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "another zone at Hetzner (hz)") {
		t.Fatalf("same-connection zone-mismatch refusal = %q, want 'another zone at Hetzner (hz)'", err.Error())
	}
}

// F5: Single-server Cloudflare route switching between two equivalent
// connections for the same zone ID reassigns the receipt in place to cf-two
// with zero DNS writes and zero Activity events, and revoking cf-one before
// route removal proves cleanup works through cf-two.
func TestSingleServerCloudflareEquivalentConnectionSwitchReassignsReceiptInPlace(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "cf-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	const cfToken2 = "cf-single-switch-token-0123456789abcdefgh"
	s.cf.SetToken(cfToken2, &cftest.Token{Reads: []string{"example.com"}, Writes: []string{"example.com"}})
	s.saveProvider(t, "dnp_cf1", "cf-one", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_cf2", "cf-two", "cloudflare", cfToken2, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "single"}
	onCF1 := revision.PublishRoute{
		ID: "rte_single", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "single.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "cf-one", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_s1", []revision.PublishRoute{onCF1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_s1", onCF1, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}

	onCF2 := revision.PublishRoute{
		ID: "rte_single", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: onCF1.After,
		After: &resourcev1.Route{
			Domain:  "single.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "cf-two", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_s2", []revision.PublishRoute{onCF2}, nil)
	if err != nil {
		t.Fatalf("Plan single-server cf-one -> cf-two = %v", err)
	}
	callsBefore := len(s.cf.Calls())
	eventsBefore := 0
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		evs, err := tx.ListEvents(t.Context(), 100)
		eventsBefore = len(evs)
		return err
	})
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_s2", onCF2, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range s.cf.Calls()[callsBefore:] {
		if strings.HasPrefix(call, "POST ") || strings.HasPrefix(call, "PUT ") || strings.HasPrefix(call, "DELETE ") {
			t.Fatalf("single-server cf-one -> cf-two mutated Cloudflare DNS: %s", call)
		}
	}
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		evs, err := tx.ListEvents(t.Context(), 100)
		if len(evs) != eventsBefore {
			t.Fatalf("single-server reassignment emitted %d Activity events, want 0", len(evs)-eventsBefore)
		}
		return err
	})
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_single")
		return err
	})
	if len(rows) != 1 || rows[0].Provider != "cf-two" {
		t.Fatalf("single-server receipt after cf-one -> cf-two = %+v, want provider=cf-two", rows)
	}

	// Revoke cf-one and remove the route: removal must succeed via cf-two!
	s.cf.SetToken(testCFToken, nil)
	delRt := revision.PublishRoute{
		ID: "rte_single", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: onCF2.After, After: nil,
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_s3", []revision.PublishRoute{delRt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_s3", delRt, *st.Provider); err != nil {
			t.Fatalf("delete single-server route via cf-two after revoking cf-one = %v", err)
		}
	}
	if recs := s.cf.Records("example.com"); len(recs) != 0 {
		t.Fatalf("Cloudflare records remaining after delete via cf-two: %+v", recs)
	}
}

// F5: Zone-ID half of the scope rule: moving a domain between two Hetzner
// connections with different zone IDs (two projects) is refused, while
// switching between two Hetzner connections sharing the same zone ID reassigns
// the receipt in place with zero provider writes.
func TestHetznerCrossProjectZoneIDRefusedAndSameProjectReassigned(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	const (
		hzSameTok  = "hz-same-project-token-0123456789abcdefgh"
		hzOtherTok = "hz-other-project-token-0123456789abcdefg"
	)
	hzOther := hztest.New(hzOtherTok, "other.invalid")
	hzOther.AddZone("example.com", "primary", 3600) // distinct zone ID (2 vs 1)
	hzOtherSrv := httptest.NewServer(hzOther)
	t.Cleanup(hzOtherSrv.Close)

	origFactory := s.provs.Hetzner
	s.provs.Hetzner = func(token string) dnsproviders.API {
		switch token {
		case hzOtherTok:
			return &dnsproviders.Hetzner{Token: token, Base: hzOtherSrv.URL + "/v1", Client: hzOtherSrv.Client(), PollInterval: time.Millisecond}
		case hzSameTok:
			return origFactory(testHZToken)
		default:
			return origFactory(token)
		}
	}
	s.saveProvider(t, "dnp_hz1", "hz-one", "hetzner", testHZToken, []string{"example.com"})
	s.saveProvider(t, "dnp_hz_same", "hz-same", "hetzner", hzSameTok, []string{"example.com"})
	s.saveProvider(t, "dnp_hz2", "hz-two", "hetzner", hzOtherTok, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "zoneid"}
	onHZ1 := revision.PublishRoute{
		ID: "rte_zoneid", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		After: &resourcev1.Route{
			Domain:  "zoneid.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "hz-one", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_z1", []revision.PublishRoute{onHZ1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_z1", onHZ1, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}

	// Cross-project Hetzner move (same kind "hetzner", DIFFERENT zone ID): REFUSED!
	onHZ2 := revision.PublishRoute{
		ID: "rte_zoneid", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: onHZ1.After,
		After: &resourcev1.Route{
			Domain:  "zoneid.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "hz-two", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	_, err = s.pub.Plan(t.Context(), "chg_z_cross", []revision.PublishRoute{onHZ2}, nil)
	if !errors.Is(err, revision.ErrLiveProviderMove) {
		t.Fatalf("cross-project Hetzner move (different zone ID) = %v, want ErrLiveProviderMove", err)
	}
	if !strings.Contains(err.Error(), "Hetzner (hz-one)") || !strings.Contains(err.Error(), "Hetzner (hz-two)") {
		t.Fatalf("cross-project refusal wording = %q, want disambiguated connection names", err.Error())
	}

	// Same-project Hetzner switch (same kind "hetzner", SAME zone ID): reassigned in place with ZERO writes!
	onHZSame := revision.PublishRoute{
		ID: "rte_zoneid", Ref: ref, Environment: "env_1", Project: "prj_1", Server: "srv_1",
		Before: onHZ1.After,
		After: &resourcev1.Route{
			Domain:  "zoneid.example.com",
			Publish: &resourcev1.RoutePublish{Provider: "hz-same", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_z_same", []revision.PublishRoute{onHZSame}, nil)
	if err != nil {
		t.Fatalf("same-project Hetzner switch = %v, want nil", err)
	}
	callsBefore := len(s.hz.Calls())
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_z_same", onHZSame, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range s.hz.Calls()[callsBefore:] {
		if strings.HasPrefix(call, "POST ") || strings.HasPrefix(call, "DELETE ") {
			t.Fatalf("same-project Hetzner switch mutated DNS: %s", call)
		}
	}
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_zoneid")
		return err
	})
	if len(rows) != 1 || rows[0].Provider != "hz-same" {
		t.Fatalf("receipt after same-project Hetzner switch = %+v, want provider=hz-same", rows)
	}
}

// F6: Readdress on a Hetzner CloudflareWithdrawing row whose record is already
// gone at Hetzner reconciles the row to withdrawn and updates only the store,
// never briefly re-publishing an unhealthy server's new address.
func TestReaddressOnWithdrawingRowAlreadyGoneAtHetznerDoesNotRepublish(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
		"srv_2": {Name: "hz-2", Public: []netip.Addr{netip.MustParseAddr("198.51.100.20")}},
	})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "f6"}
	rt := revision.PublishRoute{
		ID: "rte_f6", Ref: ref, Environment: "env_1", Project: "prj_1",
		Servers: []string{"srv_1", "srv_2"},
		After: &resourcev1.Route{
			Domain:  "f6.example.com",
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	stepsByRef, err := s.pub.Plan(t.Context(), "chg_f6", []revision.PublishRoute{rt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_f6", rt, *st.Provider); err != nil {
			t.Fatal(err)
		}
	}
	var rows []store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_f6")
		return err
	})
	for _, r := range rows {
		if err := s.pub.PutBack(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	var srv2Row store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		rows, err = tx.CloudflareRecordsOf(t.Context(), "rte_f6")
		for _, r := range rows {
			if r.ServerID == "srv_2" {
				srv2Row = r
			}
		}
		return err
	})
	// Simulate an ambiguous Hetzner withdrawal that deleted the record at Hetzner
	// while leaving the receipt in CloudflareWithdrawing.
	s.hz.RemoveRecordValue("example.com", "f6", "A", "198.51.100.20")
	if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.MarkCloudflareRecord(t.Context(), srv2Row.ID, store.CloudflareWithdrawing, s.now)
	}); err != nil {
		t.Fatal(err)
	}

	callsBefore := len(s.hz.Calls())
	if err := s.pub.Readdress(t.Context(), srv2Row.ID, "198.51.100.88"); err != nil {
		t.Fatalf("Readdress on withdrawing row already gone at Hetzner = %v", err)
	}
	for _, call := range s.hz.Calls()[callsBefore:] {
		if strings.HasPrefix(call, "POST ") || strings.HasPrefix(call, "DELETE ") {
			t.Fatalf("Readdress on already-gone withdrawing row wrote to Hetzner: %s", call)
		}
	}
	var after store.CloudflareRecord
	_ = s.db.View(t.Context(), func(tx *store.Tx) error {
		after, err = tx.CloudflareRecordByID(t.Context(), srv2Row.ID)
		return err
	})
	if after.State != store.CloudflareWithdrawn || after.Content != "198.51.100.88" {
		t.Fatalf("row after Readdress = state %q content %q, want withdrawn / 198.51.100.88", after.State, after.Content)
	}
}
