// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"context"
	"errors"
	"log/slog"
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
	db, _ := storetest.Open(t, store.SQLite)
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
		Routes: func(context.Context) (map[string]*resourcev1.Route, error) {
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

	// Switch the route's provider to Hetzner while the Cloudflare receipt is still held!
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
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_hz", []revision.PublishRoute{onHZ}, nil)
	if err != nil {
		t.Fatalf("Plan provider switch: %v", err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_hz", onHZ, *st.Provider); err != nil {
			t.Fatalf("Apply provider switch: %v", err)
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

// C1: A live fleet provider cutover is make-before-break: the source record stays
// live until the destination record is published and confirmed live, the keeper
// never writes through the source provider, failed source retirement resumes on
// the next tick, and backups are restored in their own original provider and zone.
func TestLiveFleetProviderCutoverIsMakeBeforeBreakWithResumableCleanupAndBackupRestore(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, map[string]publish.Facts{
		"srv_1": {Name: "hz-1", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}},
	})
	s.saveProvider(t, "dnp_cf", "cloudflare", "cloudflare", testCFToken, []string{"example.com"})
	s.saveProvider(t, "dnp_hz", "hetzner", "hetzner", testHZToken, []string{"example.com"})

	// Seed a hand-made Cloudflare record that Dockwell will replace and remember as a backup.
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
	// Confirm Cloudflare has the live Dockwell A record 203.0.113.10.
	totalDockwellAnswers := func() (cfCount, hzCount int) {
		for _, r := range s.cf.Records(cfZone) {
			if r.Name == "c1.example.com" && r.Type == "A" && r.Content == "203.0.113.10" {
				cfCount++
			}
		}
		for _, rr := range s.hz.RRSets("example.com") {
			if rr.Name == "c1" && rr.Type == "A" {
				for _, rec := range rr.Records {
					if rec.Value == "203.0.113.10" {
						hzCount++
					}
				}
			}
		}
		return cfCount, hzCount
	}
	if cfN, hzN := totalDockwellAnswers(); cfN != 1 || hzN != 0 {
		t.Fatalf("before cutover answers = (cf=%d, hz=%d), want (1, 0)", cfN, hzN)
	}

	// Cut over the live fleet route from Cloudflare to Hetzner.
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
	stepsByRef, err = s.pub.Plan(t.Context(), "chg_c1_hz", []revision.PublishRoute{onHZ}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stepsByRef[ref] {
		if _, err := s.pub.Apply(t.Context(), "chg_c1_hz", onHZ, *st.Provider); err != nil {
			t.Fatal(err)
		}
		// Invariant: at NO step during Apply may the domain drop to zero answers!
		cfN, hzN := totalDockwellAnswers()
		if cfN+hzN == 0 {
			t.Fatalf("cutover dropped live answers to zero during step %+v!", st.Provider)
		}
	}
	// Right after Apply (before keeper publishes Hetzner), Cloudflare MUST still be live!
	if cfN, hzN := totalDockwellAnswers(); cfN != 1 || hzN != 0 {
		t.Fatalf("immediately after cutover apply answers = (cf=%d, hz=%d), want (1, 0) make-before-break", cfN, hzN)
	}

	// Now run the fleet record keeper while Cloudflare transiently refuses deletes (429).
	// Hetzner must become live first, and source retirement must remain resumable.
	s.cf.Limit(func(asked string) bool { return strings.HasPrefix(asked, "DELETE ") })
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	keeper := &fleetingress.Records{
		DB:       s.db,
		Recorder: s.pub,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{
				ID: "rte_c1", Domain: "c1.example.com", Provider: "hetzner", Ingress: []string{"srv_1"},
			}}, nil
		},
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{"srv_1": {netip.MustParseAddr("203.0.113.10")}}
		},
		Healthy: func(context.Context, string, string, []string, fleetingress.Family) (bool, bool) {
			return true, true
		},
		Now: func() time.Time { return now },
	}
	// Two healthy looks publish Hetzner, then RetireSource hits Cloudflare 429 and defers.
	for range 2 {
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if cfN, hzN := totalDockwellAnswers(); cfN != 1 || hzN != 1 {
		t.Fatalf("during overlap with transient source error, answers = (cf=%d, hz=%d), want (1, 1)", cfN, hzN)
	}

	// Clear transient Cloudflare error and advance past retry backoff; keeper resumes
	// retiring Cloudflare AND restores the original Cloudflare backup 198.51.100.55!
	s.cf.Limit(nil)
	now = now.Add(time.Minute)
	if err := keeper.Look(t.Context()); err != nil {
		t.Fatal(err)
	}
	if cfN, hzN := totalDockwellAnswers(); cfN != 0 || hzN != 1 {
		t.Fatalf("after resumable cutover completion, answers = (cf=%d, hz=%d), want (0, 1)", cfN, hzN)
	}
	// Verify the hand-made Cloudflare backup 198.51.100.55 was restored in Cloudflare's zone!
	restoredBackup := false
	for _, r := range s.cf.Records(cfZone) {
		if r.Name == "c1.example.com" && r.Type == "A" && r.Content == "198.51.100.55" {
			restoredBackup = true
		}
	}
	if !restoredBackup {
		t.Fatalf("original Cloudflare backup 198.51.100.55 was not restored in Cloudflare: %+v", s.cf.Records(cfZone))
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

	// Drift must mark it changed, NOT gone.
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
				ID: "rte_c4b", Domain: "c4b.example.com", Provider: "hetzner", Ingress: []string{"srv_1", "srv_2"},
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
