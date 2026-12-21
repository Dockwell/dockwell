// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/certificates"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/control/domains"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type dnsMoveStand struct {
	*publishStand
	second              string
	hz                  *hztest.API
	hzSrv               *httptest.Server
	del                 *dnsproviders.FakeDelegationReader
	dom                 *domains.Handler
	admin               context.Context
	viewer              context.Context
	addrs               map[string]netip.Addr
	hzAccounts          map[string]*httptest.Server
	first               string
	delegation          *swapDelegation
	cfHold              *requestHold
	keepImportWithdrawn *atomic.Bool
	// ing is move-2's routes, which a test can have refuse the next one, and
	// boots its host's packages, which reboot it.
	ing     *routesInMemory
	boots   *packages
	setupMu sync.Mutex // addrs, hzAccounts and first, read by the running control plane
	clockMu sync.Mutex
	now     time.Time
}

func (ms *dnsMoveStand) advance(d time.Duration) {
	ms.clockMu.Lock()
	ms.now = ms.now.Add(d)
	ms.clockMu.Unlock()
}

// A probe woken by Start can still be reading the old delegation. Wait for
// an observation made after the test switched DNS.
func (ms *dnsMoveStand) observeMove(t *testing.T, domain, delegation string) store.DNSProviderMove {
	t.Helper()
	ms.advance(time.Second)
	since := ms.curTime()
	var row *store.DNSProviderMove
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		var err error
		row, err = ms.f.server.publisher.EvaluateMove(t.Context(), domain)
		if err != nil {
			t.Fatal(err)
		}
		if row != nil && row.DelegationObservedAt != nil && !row.DelegationObservedAt.Before(since) &&
			(delegation == "" || row.DelegationState == delegation) {
			return *row
		}
	}
	t.Fatalf("no fresh %s delegation observation for %s: %+v", delegation, domain, row)
	return store.DNSProviderMove{}
}

// advanceObserved represents periodic conclusive probes during a long test
// interval without doing thousands of identical provider reads.
func (ms *dnsMoveStand) advanceObserved(t *testing.T, domain string, d time.Duration) {
	t.Helper()
	ms.advance(d)
	at := ms.curTime()
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		row, err := tx.DNSProviderMoveOf(t.Context(), domain)
		if err != nil {
			return err
		}
		row.DelegationConfirmedAt = &at
		row.DelegationObservedAt = &at
		return tx.PutDNSProviderMove(t.Context(), row)
	}); err != nil {
		t.Fatal(err)
	}
}

func (ms *dnsMoveStand) curTime() time.Time {
	ms.clockMu.Lock()
	defer ms.clockMu.Unlock()
	return ms.now
}

func newDNSMoveStand(t *testing.T) *dnsMoveStand {
	t.Helper()
	return newDNSMoveStandOn(t, store.SQLite)
}

func newDNSMoveStandOn(t *testing.T, backend store.Backend, prepare ...func(*dnsMoveStand, *Server)) *dnsMoveStand {
	t.Helper()
	hz := hztest.New(hetznerDNSToken, "example.com")
	hzSrv := httptest.NewServer(hz)
	t.Cleanup(hzSrv.Close)

	ms := &dnsMoveStand{
		hz:                  hz,
		hzSrv:               hzSrv,
		del:                 dnsproviders.NewFakeDelegationReader(),
		cfHold:              &requestHold{},
		addrs:               map[string]netip.Addr{},
		keepImportWithdrawn: new(atomic.Bool),
		now:                 time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
	}
	// The clock and the fakes go in before the control plane runs, as its watchers
	// read them from the start (check 9's P2).
	ms.delegation = &swapDelegation{inner: ms.del}
	beforeRun(t, func(srv *Server) {
		pub := srv.publisher
		pub.Now = ms.curTime
		// A move's alerts count by the same clock its probes stamp (ADR 0138, section 8).
		if srv.alerts != nil {
			srv.alerts.Now = ms.curTime
		}
		pub.Delegation = ms.delegation
		cloudflare := pub.Providers.Cloudflare
		pub.Providers.Cloudflare = func(token string) dnsproviders.API {
			api := cloudflare(token)
			if c, ok := api.(*dnsproviders.Cloudflare); ok {
				return &dnsproviders.Cloudflare{Token: c.Token, Base: c.Base, Client: heldDoer{next: c.Client, hold: ms.cfHold}}
			}
			return api
		}
		pub.Providers.Hetzner = func(token string) dnsproviders.API {
			if api, ok := ms.hetznerAccount(token); ok {
				return api
			}
			return &dnsproviders.Hetzner{Token: token, Base: hzSrv.URL + "/v1", Client: hzSrv.Client(), PollInterval: time.Millisecond}
		}
		readServer := pub.Server
		pub.Server = func(ctx context.Context, server string) (publish.Facts, error) {
			f, err := readServer(ctx, server)
			if addr, ok := ms.publicAddr(server); ok {
				f.Public = []netip.Addr{addr}
			}
			return f, err
		}
		// Simulate healthy Caddy ingress on our fake servers without dialing public IPs.
		srv.fleetIngress.records.Healthy = func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			return !ms.isFirst(server) || !ms.keepImportWithdrawn.Load(), true
		}
		for _, setup := range prepare {
			setup(ms, srv)
		}
	})
	s := newPublishStandOn(t, backend)
	ms.publishStand = s

	ing := &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}
	ms.boots = &packages{installed: map[string]string{}, boot: "boot-1"}
	// move-2's agent says the boot its packages say it's on, so a test can
	// reboot it.
	hello := s.f.agentHello
	s.f.agentHello = func(h *agentv1.Hello) {
		if hello != nil {
			hello(h)
		}
		ms.boots.mu.Lock()
		defer ms.boots.mu.Unlock()
		h.BootId = ms.boots.boot
	}
	s.f.addServerNamed(t, "move-2", func() []resource.Type {
		return []resource.Type{&host.Driver{Backend: ms.boots}, &route.Driver{Ingress: ing}}
	}, nil)
	s.f.agentHello = hello
	var second string
	deadline := time.Now().Add(10 * time.Second)
	for second == "" && time.Now().Before(deadline) {
		_ = s.f.store.View(t.Context(), func(tx *store.Tx) error {
			servers, err := tx.ListServers(t.Context())
			for i := range servers {
				if servers[i].Name == "move-2" {
					second = servers[i].ID
				}
			}
			return err
		})
	}
	if second == "" {
		t.Fatal("move-2 never joined")
	}
	ms.second, ms.ing = second, ing
	ms.setupMu.Lock()
	ms.first = s.server
	ms.addrs[s.server] = netip.MustParseAddr("203.0.113.10")
	ms.addrs[second] = netip.MustParseAddr("198.51.100.20")
	ms.setupMu.Unlock()

	// Make fleet servers report their public addresses in TrafficPath too.
	for srvID, ip := range ms.addrs {
		if _, err := s.f.config.Fleet.SetPublicAddress(t.Context(), srvID, ip.String(), false, fleet.Setting{}); err != nil {
			t.Fatal(err)
		}
	}

	pub := s.f.server.publisher
	ch := changes.New(s.f.engine, nil, s.f.store, nil)
	dom := domains.New(s.f.engine.Kinds(), s.f.store, nil, s.f.config.Fleet, nil)
	dom.DNS = pub.Providers
	dom.Cloudflare = pub
	dom.Changes = ch
	dom.Fleet = s.f.server.fleetIngress.view
	dom.Lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, nil }
	ms.dom = dom

	ms.admin = changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
		UserID: "usr_admin",
		Grants: []store.Grant{{ProjectID: store.Install, Role: store.RoleAdmin}},
	}))
	ms.viewer = changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
		UserID: "usr_viewer",
		Grants: []store.Grant{{ProjectID: s.project, Role: store.RoleViewer}},
	}))

	// Connect Hetzner DNS beside Cloudflare (already connected by newPublishStandOn).
	apply(t, s.person, propose(t, s.person, "Connect Hetzner DNS", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, EveryProject: true,
	})))
	return ms
}

// publicAddr is the public address the stand gives server, once it joined.
func (ms *dnsMoveStand) publicAddr(server string) (netip.Addr, bool) {
	ms.setupMu.Lock()
	defer ms.setupMu.Unlock()
	addr, ok := ms.addrs[server]
	return addr, ok
}

// isFirst says server is the stand's first one, whose fleet ingress
// keepImportWithdrawn holds unhealthy.
func (ms *dnsMoveStand) isFirst(server string) bool {
	ms.setupMu.Lock()
	defer ms.setupMu.Unlock()
	return server != "" && server == ms.first
}

// hetznerAccount is a second Hetzner account's stand-in for token, which a
// test adds with addHetznerAccount.
func (ms *dnsMoveStand) hetznerAccount(token string) (dnsproviders.API, bool) {
	ms.setupMu.Lock()
	defer ms.setupMu.Unlock()
	srv, ok := ms.hzAccounts[token]
	if !ok {
		return nil, false
	}
	return &dnsproviders.Hetzner{Token: token, Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}, true
}

// useDelegation has the running control plane read public delegation through
// r, until the next call.
func (ms *dnsMoveStand) useDelegation(r dnsproviders.DelegationReader) {
	ms.delegation.mu.Lock()
	ms.delegation.inner = r
	ms.delegation.mu.Unlock()
}

// swapDelegation is the stand's delegation reader, which a test swaps while
// the control plane runs.
type swapDelegation struct {
	mu    sync.Mutex
	inner dnsproviders.DelegationReader
}

func (s *swapDelegation) reader() dnsproviders.DelegationReader {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner
}

func (s *swapDelegation) Delegation(ctx context.Context, zone string) (dnsproviders.DelegationResult, error) {
	return s.reader().Delegation(ctx, zone)
}

func (s *swapDelegation) AuthoritativeLookup(ctx context.Context, ns, name, rrType string) (dnsproviders.AuthoritativeAnswer, error) {
	return s.reader().AuthoritativeLookup(ctx, ns, name, rrType)
}

func (s *swapDelegation) ZoneNSAndSOATTL(ctx context.Context, nameservers []string, zone string) (uint32, error) {
	return s.reader().ZoneNSAndSOATTL(ctx, nameservers, zone)
}

func (s *swapDelegation) ZoneDNSKEY(ctx context.Context, nameservers []string, zone string) (bool, error) {
	return s.reader().ZoneDNSKEY(ctx, nameservers, zone)
}

// requestHold holds the next GET to Cloudflare whose path ends as armed, until
// the test lets it go.
type requestHold struct {
	mu      sync.Mutex
	suffix  string
	entered chan struct{}
	release chan struct{}
}

// arm holds the next GET whose path ends in suffix: entered closes when it is
// held, and closing release lets it go.
func (h *requestHold) arm(suffix string) (entered, release chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.suffix, h.entered, h.release = suffix, make(chan struct{}), make(chan struct{})
	return h.entered, h.release
}

func (h *requestHold) wait(r *http.Request) error {
	h.mu.Lock()
	held := h.suffix != "" && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, h.suffix)
	entered, release := h.entered, h.release
	if held {
		h.suffix = ""
	}
	h.mu.Unlock()
	if !held {
		return nil
	}
	close(entered)
	select {
	case <-release:
		return nil
	case <-r.Context().Done():
		return r.Context().Err()
	}
}

// heldDoer reaches the Cloudflare stand-in through hold.
type heldDoer struct {
	next dnsproviders.Doer
	hold *requestHold
}

func (d heldDoer) Do(r *http.Request) (*http.Response, error) {
	if err := d.hold.wait(r); err != nil {
		return nil, err
	}
	return d.next.Do(r)
}

// addHetznerAccount serves another Hetzner account for token, holding its own
// copies of zones under IDs after first, which can differ from the stand's.
func (ms *dnsMoveStand) addHetznerAccount(t *testing.T, token string, first int64, zones ...string) {
	t.Helper()
	api := hztest.New(token)
	api.NumberZonesFrom(first)
	for _, zone := range zones {
		api.AddZone(zone, "primary", 3600)
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	ms.setupMu.Lock()
	defer ms.setupMu.Unlock()
	if ms.hzAccounts == nil {
		ms.hzAccounts = map[string]*httptest.Server{}
	}
	ms.hzAccounts[token] = srv
}

func (ms *dnsMoveStand) applyChange(t *testing.T, ch *dockwellv1.Change) *dockwellv1.Change {
	t.Helper()
	w := watch(t, ms.person, ch.GetId())
	if err := ms.applyWithPasskey(t, ch); err != nil {
		t.Fatalf("applyWithPasskey %s: %v", ch.GetSummary(), err)
	}
	return waitWatch(t, w).last()
}

// accessKinds are the host access kinds a plan's steps ask for, as the passkey
// sheet reads them.
func accessKinds(ch *dockwellv1.Change) []dockwellv1.HostAccessKind {
	var out []dockwellv1.HostAccessKind
	for _, s := range ch.GetPlan().GetServers() {
		for _, step := range s.GetSteps() {
			for _, a := range step.GetHostAccess() {
				if !slices.Contains(out, a.GetKind()) {
					out = append(out, a.GetKind())
				}
			}
		}
	}
	return out
}

// releaseStep is a release plan's step, as the panel reads it.
func releaseStep(ch *dockwellv1.Change) *dockwellv1.ProviderStep {
	for _, s := range ch.GetPlan().GetServers() {
		for _, step := range s.GetSteps() {
			if step.GetProvider().GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_RELEASE_DNS {
				return step.GetProvider()
			}
		}
	}
	return nil
}

func releaseHasUnverifiedCertificate(ch *dockwellv1.Change) bool {
	return slices.ContainsFunc(ch.GetPlan().GetServers(), func(s *dockwellv1.ServerPlan) bool {
		return slices.ContainsFunc(s.GetSteps(), func(step *dockwellv1.PlanStep) bool {
			return step.GetProvider().GetCertificateUnverified()
		})
	})
}

// Seed a live fleet domain on Cloudflare with live published records for both
// servers (simulating that fleet ingress has verified both servers).
func (ms *dnsMoveStand) seedLiveFleetDomainOnCloudflare(t *testing.T, name, domain string, takeover ...*resourcev1.TakeOver) {
	t.Helper()
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain:  domain,
			Service: "web",
			Port:    8080,
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, TakesOver: takeover},
		}}},
		Servers: []string{ms.server, ms.second},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Serve "+domain+" from every server", edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply fleet route: %v (%s)", got.GetState(), got.GetError())
	}
	ms.putBackFleetRecords(t, domain)
	if recs := ms.cf.Records("example.com"); len(recs) < 2 {
		t.Fatalf("expected 2 live Cloudflare records for %s, got %+v", domain, recs)
	}
}

// putBackFleetRecords puts back any held Cloudflare fleet receipt of domain, so
// every server on it is live in Cloudflare.
func (ms *dnsMoveStand) putBackFleetRecords(t *testing.T, domain string) {
	t.Helper()
	var heldIDs []string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		for i := range rows {
			if strings.EqualFold(rows[i].Name, domain) && rows[i].State == store.CloudflareWithdrawn {
				heldIDs = append(heldIDs, rows[i].ID)
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range heldIDs {
		if err := ms.f.server.publisher.PutBack(t.Context(), id); err != nil {
			t.Fatalf("PutBack %s: %v", id, err)
		}
	}
}

func (ms *dnsMoveStand) hzARecords(domain string) []hztest.Record {
	const zone = "example.com"
	rel := strings.TrimSuffix(strings.ToLower(domain), "."+zone)
	if strings.EqualFold(rel, zone) {
		rel = "@"
	}
	for _, rr := range ms.hz.RRSets(zone) {
		if strings.EqualFold(rr.Name, rel) && strings.EqualFold(rr.Type, "A") {
			return rr.Records
		}
	}
	return nil
}

func freshCheckReq(serverID, projectID string) *connect.Request[dockwellv1.CheckDomainRequest] {
	req := connect.NewRequest(&dockwellv1.CheckDomainRequest{
		ServerId:  serverID,
		ProjectId: projectID,
		Domain:    "pick.example.com",
	})
	req.Header().Set("Cache-Control", "no-cache")
	return req
}

// ADR 0138: Public NS delegation breaks overlapping provider ties automatically
// in CheckDomain, ListDnsProviders(domain), and PlanFleetDomain, and falls back
// to asking when delegation is unavailable, split, unrelated, or matches two
// providers (such as two Hetzner projects sharing fixed nameservers).
func TestDelegationPicksProviderAndFallsBackToAsking(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)

	// 1. Delegation unavailable -> CheckDomain asks, ListDnsProviders leaves
	// delegated_provider empty, PlanFleetDomain refuses asking for dns_provider.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone: "example.com", State: dnsproviders.DelegationUnavailable,
	})
	chk, err := ms.dom.CheckDomain(ms.admin, freshCheckReq(ms.server, ms.project))
	if err != nil {
		t.Fatalf("CheckDomain unavailable: %v", err)
	}
	if chk.Msg.GetCloudflare().GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER {
		t.Fatalf("CheckDomain unavailable state = %v, want AMBIGUOUS_PROVIDER", chk.Msg.GetCloudflare().GetState())
	}
	listed, err := ms.dom.ListDnsProviders(ms.admin, connect.NewRequest(&dockwellv1.ListDnsProvidersRequest{
		ProjectId: ms.project, Domain: "pick.example.com",
	}))
	if err != nil || listed.Msg.GetDelegatedProvider() != "" {
		t.Fatalf("ListDnsProviders unavailable = %q, err=%v; want empty", listed.Msg.GetDelegatedProvider(), err)
	}

	// 2. Delegation agrees on Hetzner -> CheckDomain picks Hetzner automatically,
	// ListDnsProviders sets delegated_provider="hetzner", and PlanFleetDomain
	// auto-picks Hetzner without asking.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: hztest.DefaultNameservers,
	})
	chk, err = ms.dom.CheckDomain(ms.admin, freshCheckReq(ms.server, ms.project))
	if err != nil {
		t.Fatalf("CheckDomain hetzner delegated: %v", err)
	}
	if cf := chk.Msg.GetCloudflare(); cf.GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_FREE || cf.GetProvider() != "hetzner" || cf.GetProviderKind() != "hetzner" {
		t.Fatalf("CheckDomain hetzner delegated = %+v, want FREE on hetzner", cf)
	}
	// Advance publisher clock past the 15 s delegation cache TTL so ListDnsProviders
	// reads the updated Hetzner delegation.
	ms.advance(20 * time.Second)
	listed, err = ms.dom.ListDnsProviders(ms.admin, connect.NewRequest(&dockwellv1.ListDnsProvidersRequest{
		ProjectId: ms.project, Domain: "pick.example.com",
	}))
	if err != nil || listed.Msg.GetDelegatedProvider() != "hetzner" {
		t.Fatalf("ListDnsProviders after cache TTL = %q, err=%v; want hetzner", listed.Msg.GetDelegatedProvider(), err)
	}

	// Unpublished route + PlanFleetDomain without dns_provider auto-picks Hetzner!
	routeEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "pick"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: "pick.example.com", Service: "web", Port: 8080,
		}}},
		Servers: []string{ms.server},
	}
	apply(t, ms.person, propose(t, ms.person, "Add pick.example.com", routeEdit))
	fleetPlan, err := ms.dom.PlanFleetDomain(ms.admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{
		Domain: "pick.example.com", Fleet: true,
	}))
	if err != nil {
		t.Fatalf("PlanFleetDomain with hetzner delegation: %v", err)
	}
	var pickedHetzner bool
	for _, st := range providerSteps(fleetPlan.Msg.GetChange()) {
		if st.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_CREATE_RECORD && st.GetProvider() == "hetzner" {
			pickedHetzner = true
		}
	}
	if !pickedHetzner {
		t.Fatalf("PlanFleetDomain did not auto-pick hetzner: %+v", providerSteps(fleetPlan.Msg.GetChange()))
	}
	_, _ = ms.person.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: fleetPlan.Msg.GetChange().GetId()}))

	// 3. Delegation split -> falls back to asking.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone: "example.com", State: dnsproviders.DelegationSplit,
	})
	chk, err = ms.dom.CheckDomain(ms.admin, freshCheckReq(ms.server, ms.project))
	if err != nil || chk.Msg.GetCloudflare().GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER {
		t.Fatalf("CheckDomain split = %+v, err=%v; want AMBIGUOUS_PROVIDER", chk.Msg.GetCloudflare(), err)
	}
	if _, err := ms.dom.PlanFleetDomain(ms.admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{
		Domain: "pick.example.com", Fleet: true,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("PlanFleetDomain split = %v, want InvalidArgument", err)
	}

	// 4. Two Hetzner connections sharing fixed nameservers -> still ambiguous
	// even when delegation agrees on Hetzner!
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: hztest.DefaultNameservers,
	})
	apply(t, ms.person, propose(t, ms.person, "Connect second Hetzner DNS", dnsEdit("hetzner-2", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, EveryProject: true,
	})))
	chk, err = ms.dom.CheckDomain(ms.admin, freshCheckReq(ms.server, ms.project))
	if err != nil || chk.Msg.GetCloudflare().GetState() != dockwellv1.CloudflareName_CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER {
		t.Fatalf("CheckDomain two Hetzner projects = %+v, err=%v; want AMBIGUOUS_PROVIDER", chk.Msg.GetCloudflare(), err)
	}
}

// ADR 0138: Full live fleet domain move lifecycle from Cloudflare to Hetzner
// across all persisted phases, including connection removal guard, split/delegated
// refusals, apply-time regression abort, Finish cleanup, and old connection removal.
func TestLiveFleetDnsMoveFullLifecycleAndGuards(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testLiveFleetDNSMoveFullLifecycleAndGuards)
}

func testLiveFleetDNSMoveFullLifecycleAndGuards(t *testing.T, backend store.Backend) {
	ms := newDNSMoveStandOn(t, backend)
	const domain = "live.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "live", domain)

	// Delegation currently points at Cloudflare.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
	})

	// Direct unstaged overwrite on a fleet route stays refused with dns_provider_move_unsupported
	// and sets Dockwell-Fleet=true so the panel offers Open Traffic path (D11).
	_, err := ms.dom.PlanFleetDomain(ms.admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{
		Domain: domain, Fleet: true, DnsProvider: "hetzner",
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodeFailedPrecondition || cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" || cerr.Meta().Get("Dockwell-Fleet") != "true" {
		t.Fatalf("direct fleet overwrite = %v, want dns_provider_move_unsupported with Dockwell-Fleet=true", err)
	}

	// Start move from Cloudflare to Hetzner.
	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain:      domain,
		Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
		DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("PlanDnsProviderMove START: %v", err)
	}
	// D22: Change summary uses provider display names, not raw connection names.
	if got := startResp.Msg.GetChange().GetSummary(); got != "Start moving live.example.com DNS from Cloudflare to Hetzner" {
		t.Fatalf("START summary = %q", got)
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START move: %v (%s)", got.GetState(), got.GetError())
	}

	// Both Cloudflare and Hetzner now hold live A records for both servers!
	if cfRecs := ms.cf.Records("example.com"); len(cfRecs) != 2 {
		t.Fatalf("Cloudflare records after START = %+v, want 2", cfRecs)
	}
	if hzRecs := ms.hzARecords(domain); len(hzRecs) != 2 {
		t.Fatalf("Hetzner records after START = %+v, want 2", hzRecs)
	}

	// D13: Non-admin viewer cannot force check_dns_move=true.
	if _, err := ms.dom.GetTrafficPath(ms.viewer, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer check_dns_move = %v, want PermissionDenied", err)
	}

	// Admin check_dns_move=true evaluates and TrafficPath shows DUAL_PUBLISHED
	// separating current (Cloudflare) and new (Hetzner) rows.
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatalf("GetTrafficPath after START: %v", err)
	}
	mv := tp.Msg.GetPath().GetDnsMove()
	if mv == nil || mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DUAL_PUBLISHED || !mv.GetCanCancel() || mv.GetCanFinish() {
		t.Fatalf("TrafficPath dnsMove after START = %+v, want DUAL_PUBLISHED canCancel=true canFinish=false", mv)
	}
	if len(tp.Msg.GetPath().GetEntry().GetRecords()) != 2 || tp.Msg.GetPath().GetEntry().GetProvider() != "cloudflare" {
		t.Fatalf("current entry = %+v, want 2 cloudflare records", tp.Msg.GetPath().GetEntry())
	}
	if len(mv.GetDestinationEntry().GetRecords()) != 2 || mv.GetDestinationEntry().GetProvider() != "hetzner" {
		t.Fatalf("destination entry = %+v, want 2 hetzner records", mv.GetDestinationEntry())
	}
	if !slices.Equal(mv.GetExpectedNameservers(), dnsproviders.HetznerDefaultNameservers) {
		t.Fatalf("expected nameservers = %v, want %v", mv.GetExpectedNameservers(), dnsproviders.HetznerDefaultNameservers)
	}

	// Removing either provider while move is active is refused.
	for _, prov := range []string{"cloudflare", "hetzner"} {
		_, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Remove " + prov,
			Edits:   []*dockwellv1.Edit{{Resource: &dockwellv1.ResourceRef{Kind: "dns.provider", Name: prov}, Delete: true}},
		}))
		if err == nil || !strings.Contains(err.Error(), domain) {
			t.Fatalf("removing %s during active move = %v, want refusal naming %s", prov, err, domain)
		}
	}

	// Finish in dual_published is refused, naming Hetzner nameservers.
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	})); err == nil || !strings.Contains(err.Error(), "helium.ns.hetzner.de") {
		t.Fatalf("Finish in dual_published = %v, want refusal naming expected NS", err)
	}

	// Delegation split -> D13 force-check throttle ignores calls within 10 s,
	// then advancing 11 s evaluates split so both Cancel and Finish are refused.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone: "example.com", State: dnsproviders.DelegationSplit,
	})
	throttledTP, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if throttledTP.Msg.GetPath().GetDnsMove().GetDelegationSplit() {
		t.Fatal("D13: back-to-back force check within 10 s should be throttled and return saved row")
	}
	ms.advance(11 * time.Second)
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DUAL_PUBLISHED || !mv.GetDelegationSplit() || mv.GetCanCancel() || mv.GetCanFinish() || mv.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT {
		t.Fatalf("split move state = %+v", mv)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	})); err == nil {
		t.Fatal("Cancel unexpectedly succeeded while delegation was split")
	}

	// Delegation agrees on Hetzner (without TTLs first -> 48h fallback), while
	// only 2 of 3 Hetzner nameservers answer with both server IPs -> DELEGATED.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
	})
	bothIPs := []string{"203.0.113.10", "198.51.100.20"}
	ms.del.SetAuthoritative("helium.ns.hetzner.de", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	ms.del.SetAuthoritative("hydrogen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{"203.0.113.10"}}) // missing second server

	ms.advance(11 * time.Second)
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DELEGATED || mv.GetCanCancel() || mv.GetCanFinish() ||
		mv.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS ||
		mv.GetDetailNameserver() != "oxygen.ns.hetzner.com" || mv.GetDetailAddress() != "198.51.100.20" {
		t.Fatalf("delegated move state = %+v, want DELEGATED AUTH_MISSING_ADDRESS oxygen.ns.hetzner.com 198.51.100.20", mv)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	})); err == nil {
		t.Fatal("Cancel unexpectedly succeeded after delegation moved to Hetzner")
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	})); err == nil || !strings.Contains(err.Error(), "oxygen.ns.hetzner.com") {
		t.Fatalf("Finish in DELEGATED = %v, want refusal naming oxygen.ns.hetzner.com", err)
	}

	// Third nameserver catches up -> VERIFIED, but D1 quiet period (48h fallback
	// while TTLs are unreadable) still blocks Finish!
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	ms.advance(11 * time.Second)
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	mv = tp.Msg.GetPath().GetDnsMove()
	if mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED || mv.GetCanCancel() || mv.GetCanFinish() || mv.GetFinishReadyAt() == nil || mv.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_QUIET_WAIT {
		t.Fatalf("verified during 48h quiet wait = %+v, want VERIFIED canFinish=false finishReadyAt!=nil QUIET_WAIT", mv)
	}
	deadline := mv.GetFinishReadyAt().AsTime()
	if gotWait := deadline.Sub(mv.GetDelegatedAt().AsTime()); gotWait != 48*time.Hour {
		t.Fatalf("fallback quiet wait = %v, want 48h", gotWait)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	})); err == nil || !strings.Contains(err.Error(), "cached resolvers") {
		t.Fatalf("Finish during quiet wait = %v, want quiet-wait refusal", err)
	}

	// An unreadable parent and a split with no evidence of the source leave
	// the deadline intact. Uncertainty still refuses Finish while it lasts.
	gaps := []dnsproviders.DelegationResult{
		{State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentState: dnsproviders.DelegationUnavailable},
		{State: dnsproviders.DelegationSplit, ParentState: dnsproviders.DelegationAgreed, ParentNameservers: dnsproviders.HetznerDefaultNameservers},
		{State: dnsproviders.DelegationUnavailable},
	}
	for i := range gaps {
		ms.advance(30 * time.Second)
		ms.del.SetDelegation("example.com", gaps[i])
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("Finish under inconclusive delegation = %v", err)
		}
	}

	// Later, shorter TTLs do not shorten a wait that has already started.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
		ParentTTL:   3600,
	})
	ms.del.SetZoneTTL("example.com", 1800)
	ms.advance(11 * time.Second)
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	mv = tp.Msg.GetPath().GetDnsMove()
	if mv.GetCanFinish() || !mv.GetFinishReadyAt().AsTime().Equal(deadline) {
		t.Fatalf("finish deadline = %v (canFinish=%v), want %v and false", mv.GetFinishReadyAt().AsTime(), mv.GetCanFinish(), deadline)
	}

	ms.advanceObserved(t, domain, deadline.Sub(ms.curTime()))
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED || mv.GetCanCancel() || !mv.GetCanFinish() || mv.GetFinishReadyAt() != nil {
		t.Fatalf("verified past quiet wait = %+v, want VERIFIED canFinish=true finishReadyAt=nil", mv)
	}

	// Apply-time safety re-check: Plan Finish while VERIFIED past quiet wait,
	// then regress oxygen.ns.hetzner.com BEFORE applying -> ApplyChange MUST
	// refuse without deleting any Cloudflare record!
	regressedFinish, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		t.Fatalf("PlanDnsProviderMove FINISH: %v", err)
	}
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{"203.0.113.10"}})
	if err := ms.applyWithPasskey(t, regressedFinish.Msg.GetChange()); err == nil || !strings.Contains(err.Error(), "oxygen.ns.hetzner.com") {
		t.Fatalf("regressed Finish ApplyChange = %v, want refusal naming oxygen.ns.hetzner.com", err)
	}
	_, _ = ms.person.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: regressedFinish.Msg.GetChange().GetId()}))
	if cfRecs := ms.cf.Records("example.com"); len(cfRecs) != 2 {
		t.Fatalf("regressed Finish deleted Cloudflare records: %+v", cfRecs)
	}

	// Restore oxygen.ns.hetzner.com, plan Finish, and apply cleanly.
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	finishResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		t.Fatalf("PlanDnsProviderMove FINISH (verified): %v", err)
	}
	if got := finishResp.Msg.GetChange().GetSummary(); got != "Finish moving live.example.com DNS to Hetzner" {
		t.Fatalf("FINISH summary = %q", got)
	}
	if got := ms.applyChange(t, finishResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply FINISH move: %v (%s)", got.GetState(), got.GetError())
	}

	// Cloudflare records are gone, Hetzner keeps both live records, move is
	// finished, TrafficPath shows Hetzner alone, and removing Cloudflare now succeeds!
	if cfRecs := ms.cf.Records("example.com"); len(cfRecs) != 0 {
		t.Fatalf("Cloudflare records after FINISH = %+v, want 0", cfRecs)
	}
	if hzRecs := ms.hzARecords(domain); len(hzRecs) != 2 {
		t.Fatalf("Hetzner records after FINISH = %+v, want 2", hzRecs)
	}
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	if tp.Msg.GetPath().GetDnsMove() != nil || tp.Msg.GetPath().GetEntry().GetProvider() != "hetzner" || len(tp.Msg.GetPath().GetEntry().GetRecords()) != 2 {
		t.Fatalf("TrafficPath after FINISH = %+v", tp.Msg.GetPath())
	}
	rmCf := propose(t, ms.person, "Remove old Cloudflare", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "dns.provider", Name: "cloudflare"}, Delete: true,
	})
	if got := ms.applyChange(t, rmCf); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("remove old Cloudflare after FINISH: %v (%s)", got.GetState(), got.GetError())
	}
}

// ADR 0138: Cancel in dual_published deletes destination records while keeping
// source live; Cancel aborts at apply time if public delegation flipped to the
// destination between plan and apply; same-NS Hetzner-to-Hetzner moves stay
// refused with dns_provider_move_unsupported.
func TestLiveFleetDnsMoveCancelApplyGuardAndSameNSRefusal(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "cancel.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "cancel", domain)

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
	})

	// Start move, then Cancel while delegation still points at Cloudflare.
	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("START: %v", err)
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START: %v (%s)", got.GetState(), got.GetError())
	}
	cancelResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	}))
	if err != nil {
		t.Fatalf("CANCEL: %v", err)
	}
	if got := ms.applyChange(t, cancelResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply CANCEL: %v (%s)", got.GetState(), got.GetError())
	}
	if hzRecs := ms.hzARecords(domain); len(hzRecs) != 0 {
		t.Fatalf("Hetzner records after CANCEL = %+v, want 0", hzRecs)
	}
	if cfRecs := ms.cf.Records("example.com"); len(cfRecs) != 2 {
		t.Fatalf("Cloudflare records after CANCEL = %+v, want 2", cfRecs)
	}

	// Re-start move, plan Cancel while delegation is Cloudflare, then flip
	// delegation to Hetzner BEFORE applying -> Cancel MUST abort without
	// deleting any Hetzner record!
	start2, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("START 2: %v", err)
	}
	if got := ms.applyChange(t, start2.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START 2: %v (%s)", got.GetState(), got.GetError())
	}
	cancel2, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	}))
	if err != nil {
		t.Fatalf("CANCEL 2: %v", err)
	}
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
		ParentTTL:   300,
	})
	ms.del.SetZoneTTL("example.com", 300)
	if err := ms.applyWithPasskey(t, cancel2.Msg.GetChange()); err == nil || !strings.Contains(err.Error(), "already delegates to Hetzner") {
		t.Fatalf("Cancel after mid-flight delegation flip = %v, want refusal naming Hetzner delegation", err)
	}
	_, _ = ms.person.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: cancel2.Msg.GetChange().GetId()}))
	if hzRecs := ms.hzARecords(domain); len(hzRecs) != 2 {
		t.Fatalf("aborted Cancel deleted Hetzner records: %+v", hzRecs)
	}
	// The rejected apply saw the destination between background polls. Even
	// without a Traffic path read, switching back must start a reverse wait.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 300,
	})
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	})); err == nil || !strings.Contains(err.Error(), "recently returned") {
		t.Fatalf("Cancel after a rollback between probes = %v, want reverse quiet wait", err)
	}

	// Connect a second Hetzner provider sharing Hetzner's fixed NS (different
	// stand-in zone ID), finish the move onto hetzner after quiet wait, then
	// attempt to move from hetzner to hetzner-2 -> refused with
	// dns_provider_move_unsupported + Dockwell-Move-Subreason=same_nameservers.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
		ParentTTL:   300,
	})
	ms.del.SetZoneTTL("example.com", 300)
	bothIPs := []string{"203.0.113.10", "198.51.100.20"}
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	}
	if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
		t.Fatalf("EvaluateMove: %v", err)
	}
	ms.advanceObserved(t, domain, 6*time.Minute)
	fin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		t.Fatalf("FINISH onto hetzner: %v", err)
	}
	if got := ms.applyChange(t, fin.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply FINISH onto hetzner: %v (%s)", got.GetState(), got.GetError())
	}

	ms.addHetznerAccount(t, "hz-second-token-0123456789abcdefghijkl", 1000, "other.example.org", "example.com")
	apply(t, ms.person, propose(t, ms.person, "Connect second Hetzner project", dnsEdit("hetzner-2", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: "hz-second-token-0123456789abcdefghijkl", EveryProject: true,
	})))
	_, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner-2",
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodeFailedPrecondition ||
		cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" ||
		cerr.Meta().Get("Dockwell-Move-Subreason") != "same_nameservers" ||
		cerr.Meta().Get("Dockwell-Fleet") != "true" {
		t.Fatalf("same-NS Hetzner-to-Hetzner move = %v, want dns_provider_move_unsupported same_nameservers", err)
	}
}

// A forced check that joins a move check already running takes its answer only
// if that check began at or after the force. A check reads the providers before
// public delegation, so one that read Cloudflare before its token was revoked
// can stamp its delegation after the force and pass for fresh (CI on round 11).
func TestForcedMoveCheckReadsAfterTheForce(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "forced-after.example.com", "forced-after"
	ms.establishMove(t, name, domain)
	ms.delegateToHetzner(domain)
	ms.observeMove(t, domain, "destination")

	// Catch a move check after it read Cloudflare's zones, at its DNSSEC read,
	// before it reads public delegation. A background check may already be past
	// that read, so ask until one is caught.
	entered, release := ms.cfHold.arm("/dnssec")
	var probes sync.WaitGroup
	t.Cleanup(probes.Wait)
	for caught, deadline := false, time.After(30*time.Second); !caught; {
		done := make(chan struct{})
		probes.Go(func() {
			defer close(done)
			_, _ = ms.f.server.publisher.EvaluateMove(context.WithoutCancel(t.Context()), domain)
		})
		select {
		case <-entered:
			caught = true
		case <-done:
		case <-deadline:
			close(release)
			t.Fatal("no move check read Cloudflare's DNSSEC")
		}
	}

	ms.cf.SetToken(dnsToken, nil)
	ms.advance(35 * time.Second)
	forced := make(chan *dockwellv1.TrafficDnsMove, 1)
	probes.Go(func() {
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
		if err != nil {
			t.Error(err)
		}
		forced <- tp.Msg.GetPath().GetDnsMove()
	})
	// The forced check can only join the held one, as it holds the domain's
	// flight. Let it reach the join before the held check goes on; one that
	// arrives later starts its own check, which reads after the force anyway.
	time.Sleep(200 * time.Millisecond)
	close(release)
	if mv := <-forced; !mv.GetFromUnreadable() {
		t.Fatalf("a forced check took a check begun before it: %+v", mv)
	}
}

// ADR 0138: When the old provider becomes unreadable after verification,
// TrafficPath surfaces fromUnreadable=true, normal Finish explains the fix,
// and Finish with release_without_delete (admin passkey) lets go of old
// receipts without calling the old provider and unblocks removing it.
func TestLiveFleetDnsMoveReleaseOldRecordsWhenSourceUnreadable(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "release.example.com"
	original := ms.cf.Put("example.com", cftest.Record{Name: domain, Type: "A", Content: "192.0.2.99", TTL: 300})
	ms.seedLiveFleetDomainOnCloudflare(t, "release", domain, &resourcev1.TakeOver{RecordId: original})

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
	})
	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("START: %v", err)
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START: %v (%s)", got.GetState(), got.GetError())
	}

	// Delegation moves and all 3 Hetzner NS verify.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
	})
	bothIPs := []string{"203.0.113.10", "198.51.100.20"}
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	}

	// Revoke Cloudflare's token and advance past the 30 s zone cache (D13) so
	// the old provider reads as unreadable. Because release_without_delete
	// deletes nothing at the old provider, CanFinish is immediately true once
	// verified without waiting out the 48 h quiet period (D1).
	ms.cf.SetToken(dnsToken, nil)
	ms.advance(35 * time.Second)

	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED || !mv.GetCanFinish() || !mv.GetFromUnreadable() {
		t.Fatalf("unreadable source move state = %+v, want VERIFIED canFinish=true fromUnreadable=true", mv)
	}

	// Normal Finish without release_without_delete fails (quiet period or unreadable source).
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	})); err == nil {
		t.Fatal("normal Finish with unreadable source unexpectedly succeeded")
	}

	// D17 mutation check: Finish with release_without_delete MUST still re-verify
	// at apply time! Plan while verified, regress oxygen.ns.hetzner.com before
	// apply -> Apply MUST refuse without releasing Cloudflare receipts!
	regressedRel, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain:               domain,
		Action:               dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		ReleaseWithoutDelete: true,
	}))
	if err != nil {
		t.Fatalf("plan regressed release: %v", err)
	}
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{"203.0.113.10"}})
	if err := ms.applyWithPasskey(t, regressedRel.Msg.GetChange()); err == nil || !strings.Contains(err.Error(), "oxygen.ns.hetzner.com") {
		t.Fatalf("regressed release Apply = %v, want refusal naming oxygen.ns.hetzner.com", err)
	}
	_, _ = ms.person.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: regressedRel.Msg.GetChange().GetId()}))
	// Restore oxygen.ns.hetzner.com, plan Finish with release_without_delete, and apply cleanly.
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	relResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain:               domain,
		Action:               dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		ReleaseWithoutDelete: true,
	}))
	if err != nil {
		t.Fatalf("Finish with release_without_delete: %v", err)
	}
	if !relResp.Msg.GetChange().GetPlan().GetHostAccess() {
		t.Fatal("release_without_delete plan must require admin passkey host access")
	}
	if got := ms.applyChange(t, relResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Finish with release_without_delete: %v (%s)", got.GetState(), got.GetError())
	}

	// Old Cloudflare records were NOT deleted (Cloudflare wasn't called),
	// Dockwell let go of their receipts, and removing the old Cloudflare
	// connection now succeeds!
	if cfRecs := ms.cf.Records("example.com"); len(cfRecs) != 2 {
		t.Fatalf("release_without_delete unexpectedly touched Cloudflare records: %+v", cfRecs)
	}
	rmCf := propose(t, ms.person, "Remove unreachable Cloudflare", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "dns.provider", Name: "cloudflare"}, Delete: true,
	})
	if got := ms.applyChange(t, rmCf); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("remove unreachable Cloudflare after release: %v (%s)", got.GetState(), got.GetError())
	}
	ms.assertCanEditReleasedRoute(t, "release", domain, "hetzner")
	ms.removeFleetRoute(t, "release")
	if len(ms.hzARecords(domain)) != 0 {
		t.Fatal("removing the domain left managed destination records")
	}
}

// D2, D8, D10: Cancel refuses to delete destination records whenever delegation
// is unavailable (no_reply, servfail, nxdomain, no_ns), mixed, pointing at a
// third host, or parent-vs-child mismatched. After delegation ever leaves the
// source, returning to the source requires the reverse quiet period before
// Cancel is allowed.
func TestLiveFleetDnsMoveCancelSafetyUnavailableMixedParentAndReturnQuiet(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "safe-cancel.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "safecancel", domain)

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
		ParentTTL:   120,
	})
	ms.del.SetZoneTTL("example.com", 60)

	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("START: %v", err)
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START: %v (%s)", got.GetState(), got.GetError())
	}

	refusedCases := []struct {
		name      string
		res       dnsproviders.DelegationResult
		wantCode  dockwellv1.DnsMoveDetailCode
		wantBlock dockwellv1.DnsMoveDetailCode
	}{
		{
			name:      "no_reply",
			res:       dnsproviders.DelegationResult{Zone: "example.com", State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNoReply},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY,
		},
		{
			name:      "servfail",
			res:       dnsproviders.DelegationResult{Zone: "example.com", State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonServFail},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL,
		},
		{
			name:      "nxdomain",
			res:       dnsproviders.DelegationResult{Zone: "example.com", State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNXDomain},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN,
		},
		{
			name:      "no_ns",
			res:       dnsproviders.DelegationResult{Zone: "example.com", State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNoNS},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS,
		},
		{
			name: "mixed_nameservers",
			res: dnsproviders.DelegationResult{
				Zone:              "example.com",
				State:             dnsproviders.DelegationAgreed,
				Nameservers:       []string{"ada.ns.cloudflare.com", "helium.ns.hetzner.de"},
				ParentState:       dnsproviders.DelegationAgreed,
				ParentNameservers: []string{"ada.ns.cloudflare.com", "helium.ns.hetzner.de"},
			},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED,
		},
		{
			name: "third_party_other",
			res: dnsproviders.DelegationResult{
				Zone:              "example.com",
				State:             dnsproviders.DelegationAgreed,
				Nameservers:       []string{"ns1.other-dns.net", "ns2.other-dns.net"},
				ParentState:       dnsproviders.DelegationAgreed,
				ParentNameservers: []string{"ns1.other-dns.net", "ns2.other-dns.net"},
			},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER,
		},
		{
			name: "delegation_returning",
			res: dnsproviders.DelegationResult{
				Zone:              "example.com",
				State:             dnsproviders.DelegationAgreed,
				Nameservers:       dnsproviders.HetznerDefaultNameservers,
				ParentState:       dnsproviders.DelegationAgreed,
				ParentNameservers: cftest.DefaultNameservers,
			},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING,
		},
		{
			name: "delegation_returning_with_split_caches",
			res: dnsproviders.DelegationResult{
				State:             dnsproviders.DelegationSplit,
				SeenNameservers:   []string{cftest.DefaultNameservers[0], dnsproviders.HetznerDefaultNameservers[0]},
				ParentState:       dnsproviders.DelegationAgreed,
				ParentNameservers: cftest.DefaultNameservers,
			},
			wantCode:  dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING,
			wantBlock: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING,
		},
	}

	for _, tc := range refusedCases {
		ms.del.SetDelegation("example.com", tc.res)
		ms.advance(15 * time.Second)
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
		if err != nil {
			t.Fatalf("%s GetTrafficPath: %v", tc.name, err)
		}
		mv := tp.Msg.GetPath().GetDnsMove()
		if mv.GetCanCancel() || mv.GetCanFinish() || mv.GetDetailCode() != tc.wantCode || mv.GetCancelBlockedCode() != tc.wantBlock {
			t.Fatalf("%s move view = canCancel:%v canFinish:%v detail:%v cancelBlocked:%v, want false/false/%v/%v",
				tc.name, mv.GetCanCancel(), mv.GetCanFinish(), mv.GetDetailCode(), mv.GetCancelBlockedCode(), tc.wantCode, tc.wantBlock)
		}
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
		})); err == nil {
			t.Fatalf("%s: Cancel unexpectedly succeeded!", tc.name)
		}
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		})); err == nil {
			t.Fatalf("%s: Finish unexpectedly succeeded!", tc.name)
		}
	}

	// Delegation returned cleanly to Cloudflare after having left it
	// (ever_delegated=true from mixed/mismatch above): Cancel must wait 2 minutes
	// (max(ParentTTL=120, ZoneTTL=60)) before deleting Hetzner records!
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
		ParentTTL:   120,
	})
	ms.advance(15 * time.Second)
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	mv := tp.Msg.GetPath().GetDnsMove()
	if mv.GetCanCancel() || mv.GetCancelBlockedCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT || mv.GetCancelReadyAt() == nil {
		t.Fatalf("after return to source: canCancel=%v blocked=%v readyAt=%v, want false CANCEL_QUIET_WAIT non-nil",
			mv.GetCanCancel(), mv.GetCancelBlockedCode(), mv.GetCancelReadyAt())
	}
	ms.advance(time.Minute)
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	})); err == nil || !strings.Contains(err.Error(), "recently returned") {
		t.Fatalf("Cancel inside reverse quiet wait = %v, want refusal", err)
	}

	// Past the reverse quiet wait -> Cancel succeeds and cleans up Hetzner!
	ms.advance(61 * time.Second)
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	if !tp.Msg.GetPath().GetDnsMove().GetCanCancel() {
		t.Fatalf("past reverse quiet wait: canCancel=false, want true (%+v)", tp.Msg.GetPath().GetDnsMove())
	}
	cancelResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	}))
	if err != nil {
		t.Fatalf("Cancel past reverse quiet wait: %v", err)
	}
	if got := ms.applyChange(t, cancelResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Cancel: %v (%s)", got.GetState(), got.GetError())
	}
	if hzRecs := ms.hzARecords(domain); len(hzRecs) != 0 {
		t.Fatalf("Hetzner records after Cancel = %+v, want 0", hzRecs)
	}
}

// D4: Move Start adopts matching destination records (for example from a zone
// import scan) with passkey consent, while non-matching
// records return structured dns_move_destination_conflict metadata that an
// admin can take over and replace with passkey consent.
func TestLiveFleetDnsMoveStartAdoptMatchingAndConflictTakeover(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "import.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "import", domain)

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
	})

	// Seed Hetzner with one matching imported A record (203.0.113.10) AND one
	// conflicting stale A record (198.51.100.99).
	ms.hz.AddRecord("example.com", "import", "A", "203.0.113.10", "", 300)
	ms.hz.AddRecord("example.com", "import", "A", "198.51.100.99", "old-host", 300)

	// Start without takes_over fails with structured dns_move_destination_conflict
	// listing ONLY the stale conflicting record (NOT the matching 203.0.113.10!).
	_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_destination_conflict" {
		t.Fatalf("Start with conflict = %v, want dns_move_destination_conflict", err)
	}
	var conflicts []struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	if jerr := json.Unmarshal([]byte(cerr.Meta().Get("Dockwell-Conflict-Records")), &conflicts); jerr != nil {
		t.Fatalf("unmarshal Dockwell-Conflict-Records: %v", jerr)
	}
	if len(conflicts) != 1 || conflicts[0].Content != "198.51.100.99" || conflicts[0].ID == "" {
		t.Fatalf("conflict records = %+v, want only 198.51.100.99", conflicts)
	}

	// Retry Start with takes_over for the stale record -> succeeds, adopts
	// 203.0.113.10 and replaces 198.51.100.99
	// with passkey consent!
	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain:      domain,
		Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
		DnsProvider: "hetzner",
		TakesOver:   []*resourcev1.TakeOver{{RecordId: conflicts[0].ID}},
	}))
	if err != nil {
		t.Fatalf("Start with takes_over: %v", err)
	}
	if !startResp.Msg.GetChange().GetPlan().GetHostAccess() {
		t.Fatal("replacing a conflicting record must require admin passkey host access")
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Start with take-on + takeover: %v (%s)", got.GetState(), got.GetError())
	}
	hzRecs := ms.hzARecords(domain)
	var ips []string
	for _, r := range hzRecs {
		ips = append(ips, r.Value)
	}
	slices.Sort(ips)
	if !slices.Equal(ips, []string{"198.51.100.20", "203.0.113.10"}) {
		t.Fatalf("Hetzner A records after Start = %v, want [198.51.100.20 203.0.113.10]", ips)
	}

	// Cancel lets go of the taken-on 203.0.113.10 record without deleting it
	// (leaving the pre-existing record untouched) while deleting 198.51.100.20!
	cancelResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	}))
	if err != nil {
		t.Fatalf("Cancel after take-on: %v", err)
	}
	if got := ms.applyChange(t, cancelResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Cancel after take-on: %v (%s)", got.GetState(), got.GetError())
	}
	remaining := ms.hzARecords(domain)
	if !slices.ContainsFunc(remaining, func(r hztest.Record) bool { return r.Value == "203.0.113.10" }) {
		t.Fatalf("Cancel deleted the pre-existing taken-on 203.0.113.10 record! remaining=%+v", remaining)
	}
	for _, rr := range ms.hz.RRSets("example.com") {
		if rr.Name == "import" && rr.Type == "A" && rr.TTL != 300 {
			t.Fatalf("Cancel left the imported RRSet at TTL %d, want its original 300", rr.TTL)
		}
	}
}

// D5: When the destination provider becomes unreadable before delegation moves,
// TrafficPath surfaces to_unreadable=true and can_cancel=true, normal Cancel
// explains the fix, and passkey-gated Cancel and release new records lets go of
// destination receipts without contacting Hetzner and unblocks removing Hetzner.
// Removing a domain whose provider is unreadable also succeeds via passkey release.
func TestLiveFleetDnsMoveUnreachableDestinationCancelReleaseAndDomainDelete(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "dead-dst.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "deaddst", domain)

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
	})
	ms.hz.AddRecord("example.com", "dead-dst", "A", "192.0.2.99", "previous", 300)
	request := &dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}
	_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(request))
	var conflict *connect.Error
	var records []struct{ ID string }
	if !errors.As(err, &conflict) || json.Unmarshal([]byte(conflict.Meta().Get("Dockwell-Conflict-Records")), &records) != nil || len(records) != 1 {
		t.Fatalf("expected one conflict before releasing the destination: %v", err)
	}
	request.TakesOver = []*resourcev1.TakeOver{{RecordId: records[0].ID}}
	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(request))
	if err != nil {
		t.Fatalf("START: %v", err)
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START: %v (%s)", got.GetState(), got.GetError())
	}

	// Revoke Hetzner's token while delegation is still on Cloudflare.
	ms.hz.RevokeToken(hetznerDNSToken)
	ms.advance(35 * time.Second)

	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	mv := tp.Msg.GetPath().GetDnsMove()
	if mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_PLANNED || !mv.GetToUnreadable() || !mv.GetCanCancel() || mv.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE {
		t.Fatalf("unreadable dest move state = %+v, want PLANNED toUnreadable=true canCancel=true DESTINATION_UNREADABLE", mv)
	}

	// Normal Cancel fails with a helpful fix mentioning release new records.
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	})); err == nil || !strings.Contains(err.Error(), "release new records") {
		t.Fatalf("normal Cancel with unreadable dest = %v, want fix mentioning release new records", err)
	}

	// Cancel with release_without_delete=true requires admin passkey and
	// releases Hetzner receipts cleanly without calling Hetzner!
	relCancel, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain:               domain,
		Action:               dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
		ReleaseWithoutDelete: true,
	}))
	if err != nil {
		t.Fatalf("Cancel with release_without_delete: %v", err)
	}
	if !relCancel.Msg.GetChange().GetPlan().GetHostAccess() {
		t.Fatal("Cancel and release new records must require admin passkey host access")
	}
	if got := relCancel.Msg.GetChange().GetSummary(); got != "Cancel moving dead-dst.example.com DNS to Hetzner and release new records" {
		t.Fatalf("Cancel release summary = %q", got)
	}
	if got := ms.applyChange(t, relCancel.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Cancel release: %v (%s)", got.GetState(), got.GetError())
	}

	// Removing the dead Hetzner connection now succeeds!
	rmHz := propose(t, ms.person, "Remove dead Hetzner", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "dns.provider", Name: "hetzner"}, Delete: true,
	})
	if got := ms.applyChange(t, rmHz); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("remove dead Hetzner after cancel-release: %v (%s)", got.GetState(), got.GetError())
	}

	ms.assertCanEditReleasedRoute(t, "deaddst", domain, "cloudflare")
	ms.removeFleetRoute(t, "deaddst")
	if len(ms.cf.Records("example.com")) != 0 {
		t.Fatal("removing the domain left managed source records")
	}
}

// D9, D15, D17 (mutation kills #1 & #3), D21: DNSSEC warning & TrafficPath gate,
// active-move connection guard with zero destination receipts, active cloud entry
// dns_provider_move_unsupported refusal, and proxied destination live API check.
func TestLiveFleetDnsMoveDNSSECCloudEntryZeroReceiptGuardAndProxiedCheck(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "guards.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "guards", domain)

	// 1. D17 mutation #3: active cloud entry refuses Start with
	// dns_provider_move_unsupported + Dockwell-Move-Subreason=cloud_entry.
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.PutCloudAsset(t.Context(), store.CloudAsset{
			ResourceID: "ent_1", ChangeID: "chg_1", Marker: "m1", Kind: string(cloud.EntryKind), Name: domain, State: "active",
		})
	}); err != nil {
		t.Fatal(err)
	}
	_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" || cerr.Meta().Get("Dockwell-Move-Subreason") != "cloud_entry" {
		t.Fatalf("Start with active cloud entry = %v, want dns_provider_move_unsupported cloud_entry", err)
	}
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.PutCloudAsset(t.Context(), store.CloudAsset{
			ResourceID: "ent_1", ChangeID: "chg_1", Marker: "m1", Kind: string(cloud.EntryKind), Name: domain, State: "retired",
		})
	}); err != nil {
		t.Fatal(err)
	}

	// 2. D17 mutation #1: active dns_provider_moves row blocks removing hetzner
	// EVEN WHEN hetzner has ZERO receipts in cloudflare_records!
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.PutDNSProviderMove(t.Context(), store.DNSProviderMove{
			Domain: domain, RouteID: "rte_active_guard", Phase: store.DNSMovePlanned,
			FromProvider: "cloudflare", ToProvider: "hetzner", StartedAt: ms.curTime(), UpdatedAt: ms.curTime(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Remove hetzner with zero receipts during active move",
		Edits:   []*dockwellv1.Edit{{Resource: &dockwellv1.ResourceRef{Kind: "dns.provider", Name: "hetzner"}, Delete: true}},
	})); err == nil || !strings.Contains(err.Error(), "active DNS provider move") {
		t.Fatalf("removing hetzner with zero receipts during active move = %v, want active-move refusal", err)
	}
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.DeleteDNSProviderMove(t.Context(), domain)
	}); err != nil {
		t.Fatal(err)
	}

	// 3. D9: DNSSEC active (DS present + Cloudflare DNSSEC active) emits
	// dns_move_dnssec warning on Start and sets dnssec_active=true in TrafficPath.
	ms.cf.SetDNSSEC("example.com", "active")
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
		DSPresent:   true,
		DSTTL:       360,
		ParentDSTTL: 360,
		ParentTTL:   300,
	})
	ms.del.SetZoneTTL("example.com", 300)
	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("START with DNSSEC: %v", err)
	}
	hasDNSSECNote := false
	for _, n := range startResp.Msg.GetChange().GetPlan().GetNotes() {
		if n.GetReason() == "dns_move_dnssec" {
			hasDNSSECNote = true
		}
	}
	if !hasDNSSECNote {
		t.Fatalf("expected dns_move_dnssec warning note on Start, got %+v", startResp.Msg.GetChange().GetPlan().GetNotes())
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START: %v (%s)", got.GetState(), got.GetError())
	}
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); !mv.GetDnssecActive() || mv.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE {
		t.Fatalf("DNSSEC TrafficPath = dnssecActive:%v detailCode:%v, want true DNSSEC_ACTIVE", mv.GetDnssecActive(), mv.GetDetailCode())
	}

	disable := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_DISABLE_DNSSEC,
	})
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, disable); err == nil {
		t.Fatal("turned off DNSSEC while a public DS record was present")
	}
	absent := dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 300,
	}
	ms.del.SetDelegation("example.com", absent)
	cleared := ms.observeMove(t, domain, "source")
	if cleared.DSClearedAt == nil {
		t.Fatal("DS clearance was not persisted")
	}
	until := cleared.DSClearedAt.Add(360 * time.Second)
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	mv := tp.Msg.GetPath().GetDnsMove()
	if mv.GetCanDisableDnssec() || mv.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT ||
		!mv.GetDnssecReadyAt().AsTime().Equal(until) {
		t.Fatalf("expected DNSSEC wait until %s, got %+v", until, mv)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, disable); err == nil || !strings.Contains(err.Error(), "cached DS records") {
		t.Fatalf("disable DNSSEC before deadline: %v", err)
	}
	waitOutDS := func() {
		t.Helper()
		for range 3 {
			ms.advance(119 * time.Second)
			ms.observeMove(t, domain, "source")
		}
	}
	waitOutDS()
	disablePlan, err := ms.dom.PlanDnsProviderMove(ms.admin, disable)
	if err != nil {
		t.Fatal(err)
	}
	dsAgain := absent
	dsAgain.DSPresent, dsAgain.DSTTL, dsAgain.ParentDSTTL = true, 360, 360
	ms.del.SetDelegation("example.com", dsAgain)
	if err := ms.applyWithPasskey(t, disablePlan.Msg.GetChange()); err == nil || !strings.Contains(err.Error(), "still visible") {
		t.Fatalf("applied DNSSEC change after DS reappeared: %v", err)
	}
	ms.del.SetDelegation("example.com", absent)
	ms.observeMove(t, domain, "source")
	waitOutDS()
	disablePlan, err = ms.dom.PlanDnsProviderMove(ms.admin, disable)
	if err != nil {
		t.Fatal(err)
	}
	if !disablePlan.Msg.GetChange().GetPlan().GetHostAccess() {
		t.Fatal("turning off DNSSEC must require a passkey")
	}
	if kinds := accessKinds(disablePlan.Msg.GetChange()); !slices.Equal(kinds, []dockwellv1.HostAccessKind{dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNSSEC_OFF}) {
		t.Fatalf("turning off DNSSEC should say so on the passkey: %v", kinds)
	}
	if got := ms.applyChange(t, disablePlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("turn off DNSSEC: %s", got.GetError())
	}

	// Finish moving to Hetzner, then start a proxied move back to Cloudflare.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 300, DSUnchecked: true,
	})
	ms.advance(11 * time.Second)
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if code := tp.Msg.GetPath().GetDnsMove().GetDetailCode(); code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED {
		t.Fatalf("with unknown parent DS, detail = %s, want DNSSEC_UNCHECKED", code)
	}
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
		DSPresent:   false,
		ParentTTL:   300,
	})
	bothIPs := []string{"203.0.113.10", "198.51.100.20"}
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	}
	ms.observeMove(t, domain, "destination")
	ms.advanceObserved(t, domain, 6*time.Minute)
	finHz, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		t.Fatalf("Finish to Hetzner: %v", err)
	}
	if got := ms.applyChange(t, finHz.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Finish to Hetzner: %v (%s)", got.GetState(), got.GetError())
	}

	// 4. D21: Move Hetzner -> Cloudflare (ROUTE_WAY_PROXY), switch delegation to
	// Cloudflare, then manually delete one origin A record in Cloudflare while
	// Cloudflare NS still answers with proxy edge IP -> EvaluateMove detects the
	// missing origin record via Cloudflare API and blocks Finish!
	signedHetzner := dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers,
		ParentTTL: 300, DSPresent: true, DSTTL: 86400, ParentDSTTL: 86400,
	}
	unsignedHetzner := signedHetzner
	unsignedHetzner.DSPresent, unsignedHetzner.DSTTL, unsignedHetzner.ParentDSTTL = false, 0, 0
	ms.del.SetDelegation("example.com", unsignedHetzner)

	startCf, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain:      domain,
		Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
		DnsProvider: "cloudflare",
		Way:         resourcev1.RouteWay_ROUTE_WAY_PROXY,
	}))
	if err != nil {
		t.Fatalf("Start proxied move to Cloudflare: %v", err)
	}
	if got := ms.applyChange(t, startCf.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Start proxied move: %v (%s)", got.GetState(), got.GetError())
	}
	ms.observeMove(t, domain, "source")
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil || len(tp.Msg.GetPath().GetDnsMove().GetExpectedNameservers()) == 0 {
		t.Fatalf("an unsigned zone at Hetzner should get nameserver instructions without waiting: %v, %v", tp, err)
	}
	ms.del.SetDelegation("example.com", signedHetzner)
	ms.observeMove(t, domain, "source")
	ms.del.SetDelegation("example.com", unsignedHetzner)
	ht := ms.observeMove(t, domain, "source")
	if ht.DSClearedAt == nil {
		t.Fatal("the DS absence at Hetzner was not recorded")
	}
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	hetznerMove := tp.Msg.GetPath().GetDnsMove()
	if hetznerMove.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT ||
		len(hetznerMove.GetExpectedNameservers()) != 0 ||
		!hetznerMove.GetDnssecReadyAt().AsTime().Equal(ht.DSClearedAt.Add(24*time.Hour)) {
		t.Fatalf("source at Hetzner should wait out DS caches before giving registrar nameservers: %+v", hetznerMove)
	}

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
		ParentTTL:   300,
	})
	for _, ns := range cftest.DefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{"192.0.2.1"}})
	}
	// Manually remove one origin A record at Cloudflare behind Dockwell's back!
	cfRecs := ms.cf.Records("example.com")
	if len(cfRecs) != 2 {
		t.Fatalf("expected 2 proxied Cloudflare records, got %+v", cfRecs)
	}
	ms.cf.Remove("example.com", cfRecs[0].ID)

	evaluated := ms.observeMove(t, domain, "destination")
	if evaluated.Phase != store.DNSMovePlanned || publish.DetailCodeFromString(evaluated.DetailCode) != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PROXIED_RECORD_MISSING {
		t.Fatalf("D21 proxied missing origin = phase:%s detailCode:%s, want planned PROXIED_RECORD_MISSING", evaluated.Phase, evaluated.DetailCode)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	})); err == nil || !strings.Contains(err.Error(), "missing proxied") {
		t.Fatalf("D21 Finish with missing proxied origin = %v, want refusal", err)
	}
}

type pausedDNSCreate struct {
	dnsproviders.RecordAPI
	started, finish chan struct{}
}

func (d pausedDNSCreate) CreateRecord(ctx context.Context, zone dnsproviders.Zone, record dnsproviders.Record) (dnsproviders.Record, error) {
	close(d.started)
	select {
	case <-d.finish:
		return d.RecordAPI.CreateRecord(ctx, zone, record)
	case <-ctx.Done():
		return dnsproviders.Record{}, ctx.Err()
	}
}

// Start the overlap inside the reviewed operation. Letting the keeper
// finish during passkey approval can legitimately change the reviewed plan.
type keeperOverlap struct {
	*publish.Publisher
	finishSoon func()
}

func (p keeperOverlap) Apply(ctx context.Context, changeID string, r revision.PublishRoute, step resource.ProviderStep) (string, error) {
	if step.Action == resource.ProviderReleaseDNS {
		p.finishSoon()
	}
	return p.Publisher.Apply(ctx, changeID, r, step)
}

func (p keeperOverlap) CheckDNSRemoval(ctx context.Context, tx *store.Tx, routeID string) error {
	err := p.Publisher.CheckDNSRemoval(ctx, tx, routeID)
	if errors.Is(err, store.ErrDNSLease) {
		p.finishSoon()
	}
	return err
}

// P6 and Q6: a keeper put-back that races a release or a domain removal brings
// back neither the receipt nor an untracked record.
func TestLiveFleetDnsMoveReleaseDoesNotResurrectAReceipt(t *testing.T) {
	for _, ending := range []string{"release", "domain removal"} {
		t.Run(ending, func(t *testing.T) {
			t.Parallel()
			const domain = "keeper-release.example.com"
			started, finish := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(finish) })
			defer resume()
			ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
				srv.changes.SetPublisher(keeperOverlap{srv.publisher, sync.OnceFunc(func() {
					time.AfterFunc(300*time.Millisecond, resume)
				})})
			})
			ms.hz.AddRecord("example.com", "keeper-release", "A", "198.51.100.20", "operator import", 300)
			ms.establishMove(t, "keeper-release", domain)
			var receipt store.CloudflareRecord
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				rows, err := tx.CloudflareRecordsAll(t.Context())
				for _, row := range rows {
					if row.Provider == "hetzner" && row.Name == domain && row.ServerID == ms.server {
						receipt = row
					}
				}
				return err
			}); err != nil || receipt.ID == "" {
				t.Fatalf("could not find a keeper receipt: %v, %v", receipt, err)
			}
			pub := ms.f.server.publisher
			ms.keepImportWithdrawn.Store(true)
			if err := pub.Withdraw(t.Context(), receipt.ID); err != nil {
				t.Fatal(err)
			}
			keeper := &publish.Publisher{DB: pub.DB, Providers: dnsproviders.New(pub.DB, ms.f.config.Secrets)}
			keeper.Providers.Hetzner = func(token string) dnsproviders.API {
				return pausedDNSCreate{RecordAPI: pub.Providers.Hetzner(token).(dnsproviders.RecordAPI), started: started, finish: finish}
			}
			putBack := make(chan error, 1)
			go func() { putBack <- keeper.PutBack(t.Context(), receipt.ID) }()
			select {
			case <-started:
			case err := <-putBack:
				t.Fatalf("put back did not reach the provider write: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("put back did not start")
			}
			// A keeper holding the set briefly must finish before the reviewed
			// change commits. The change should succeed on its first apply.
			if ending == "release" {
				plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
					Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
				}))
				if err != nil {
					t.Fatal(err)
				}
				if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatal(got.GetError())
				}
			} else {
				ms.removeFleetRoute(t, "keeper-release")
			}
			if err := <-putBack; err != nil {
				t.Fatal(err)
			}
			if live := slices.ContainsFunc(ms.hzARecords(domain), func(r hztest.Record) bool { return r.Value == ms.addrs[ms.server].String() }); live != (ending == "release") {
				t.Fatalf("unexpected live addresses after the %s: %+v", ending, ms.hzARecords(domain))
			}
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				rows, err := tx.CloudflareRecordsOf(t.Context(), receipt.RouteID)
				if len(rows) != 0 {
					t.Fatalf("keeper resurrected a receipt: %+v", rows)
				}
				manual, err2 := tx.ReleasedDNSRecordsOf(t.Context(), receipt.RouteID)
				if remembered := slices.ContainsFunc(manual, func(r store.ReleasedDNSRecord) bool {
					return r.Provider == "hetzner" && r.Address == ms.addrs[ms.server].String()
				}); remembered != (ending == "release") {
					t.Fatalf("unexpected released addresses after the %s: %+v", ending, manual)
				}
				if keepsImport := slices.ContainsFunc(manual, func(r store.ReleasedDNSRecord) bool { return r.Provider == "hetzner" && r.OriginalTTL == 300 }); keepsImport != (ending == "release") {
					t.Fatalf("released addresses after the %s: %+v", ending, manual)
				}
				if ending == "domain removal" && len(manual) != 0 {
					t.Fatalf("removing the domain kept its released addresses: %+v", manual)
				}
				return errors.Join(err, err2)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type gatedDelegation struct {
	inner   dnsproviders.DelegationReader
	holdTTL bool

	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (g *gatedDelegation) Delegation(ctx context.Context, zone string) (dnsproviders.DelegationResult, error) {
	return g.inner.Delegation(ctx, zone)
}

func (g *gatedDelegation) AuthoritativeLookup(ctx context.Context, ns, name, rrType string) (dnsproviders.AuthoritativeAnswer, error) {
	if !g.holdTTL {
		if err := g.pause(ctx); err != nil {
			return dnsproviders.AuthoritativeAnswer{}, err
		}
	}
	return g.inner.AuthoritativeLookup(ctx, ns, name, rrType)
}

func (g *gatedDelegation) pause(ctx context.Context) error {
	g.mu.Lock()
	pause := g.armed
	if pause {
		g.armed = false
	}
	entered, release := g.entered, g.release
	g.mu.Unlock()
	if pause {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (g *gatedDelegation) ZoneNSAndSOATTL(ctx context.Context, nameservers []string, zone string) (uint32, error) {
	if g.holdTTL {
		if err := g.pause(ctx); err != nil {
			return 0, err
		}
	}
	return g.inner.ZoneNSAndSOATTL(ctx, nameservers, zone)
}

func (g *gatedDelegation) ZoneDNSKEY(ctx context.Context, nameservers []string, zone string) (bool, error) {
	return g.inner.ZoneDNSKEY(ctx, nameservers, zone)
}

type moveWaitContext struct {
	context.Context
	onDone func()
}

func (c moveWaitContext) Done() <-chan struct{} {
	c.onDone()
	return c.Context.Done()
}

func TestLiveFleetDnsMoveEvaluateReadsAfterRequest(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	ms := newDNSMoveStandOn(t, store.SQLite, func(ms *dnsMoveStand, srv *Server) {
		srv.publisher.Delegation = &gatedDelegation{
			inner: ms.del, holdTTL: true, armed: true, entered: entered, release: release,
		}
	})
	const name, domain = "fresh-eval", "fresh-eval.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})
	start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}

	// Start wakes the watcher. Its TTL read follows its read of the old delegation.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("watcher did not reach the TTL gate")
	}
	ms.delegateToHetzner(domain)

	// Wait until EvaluateMove selects on the in-flight probe before releasing it.
	waiting := make(chan struct{})
	request := moveWaitContext{Context: ctx, onDone: sync.OnceFunc(func() { close(waiting) })}
	go func() {
		select {
		case <-waiting:
			unblock()
		case <-ctx.Done():
		}
	}()
	row, err := ms.f.server.publisher.EvaluateMove(request, domain)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil || row.Phase != store.DNSMoveVerified || row.DelegatedAt == nil {
		t.Fatalf("EvaluateMove after switching delegation = %+v, want verified with delegated_at", row)
	}
}

// D1 & D15: delegated_at persists across a temporary drop back to planned while
// delegation remains on the destination, resets if delegation regresses to the
// source, and an in-flight probe cannot overwrite a concurrent terminal finish.
func TestLiveFleetDnsMoveDelegatedAtPersistenceAndTerminalRace(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "persist-race.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "persistrace", domain)

	gated := &gatedDelegation{inner: ms.del}
	ms.useDelegation(gated)

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
		ParentTTL:   300,
	})
	ms.del.SetZoneTTL("example.com", 300)

	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("START: %v", err)
	}
	if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply START: %v (%s)", got.GetState(), got.GetError())
	}

	// Move delegation to Hetzner with full authoritative answers -> records delegated_at = T0.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
		ParentTTL:   300,
	})
	bothIPs := []string{"203.0.113.10", "198.51.100.20"}
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	}
	firstEval, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain)
	if err != nil {
		t.Fatalf("first EvaluateMove: %v", err)
	}
	if firstEval.Phase != store.DNSMoveVerified || firstEval.DelegatedAt == nil {
		t.Fatalf("first eval = phase:%s delegatedAt:%v, want verified + non-nil", firstEval.Phase, firstEval.DelegatedAt)
	}
	t0 := *firstEval.DelegatedAt

	// Temporary authoritative mismatch drops phase to delegated while delegation
	// stays on Hetzner -> delegated_at MUST remain T0 (not reset or cleared).
	ms.advance(60 * time.Second)
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{"203.0.113.10"}})
	droppedEval, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain)
	if err != nil {
		t.Fatalf("dropped EvaluateMove: %v", err)
	}
	if droppedEval.Phase != store.DNSMoveDelegated || droppedEval.DelegatedAt == nil || !droppedEval.DelegatedAt.Equal(t0) {
		t.Fatalf("D1 temporary drop: phase=%s delegatedAt=%v, want delegated with preserved T0=%v", droppedEval.Phase, droppedEval.DelegatedAt, t0)
	}

	// Genuine delegation regression back to Cloudflare clears delegated_at and
	// records ever_delegated + source_returned_at.
	ms.advance(60 * time.Second)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
		ParentTTL:   300,
	})
	regressedEval, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain)
	if err != nil {
		t.Fatalf("regressed EvaluateMove: %v", err)
	}
	if regressedEval.DelegatedAt != nil || !regressedEval.EverDelegated || regressedEval.SourceReturnedAt == nil {
		t.Fatalf("D1/D2 regression: delegatedAt=%v everDelegated=%v sourceReturnedAt=%v, want nil/true/non-nil",
			regressedEval.DelegatedAt, regressedEval.EverDelegated, regressedEval.SourceReturnedAt)
	}

	// Switching delegation back to Hetzner starts a fresh delegated_at clock.
	ms.advance(60 * time.Second)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
		ParentTTL:   300,
	})
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	secondEval, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain)
	if err != nil {
		t.Fatalf("second EvaluateMove: %v", err)
	}
	if secondEval.DelegatedAt == nil || !secondEval.DelegatedAt.After(t0) || secondEval.SourceReturnedAt != nil {
		t.Fatalf("D1 fresh delegated_at = %v (t0=%v) sourceReturnedAt=%v", secondEval.DelegatedAt, t0, secondEval.SourceReturnedAt)
	}

	// Advance past the 5 min quiet period, pause a background EvaluateMove
	// mid-flight, finish the move concurrently, then let the paused probe finish.
	ms.advanceObserved(t, domain, 6*time.Minute)
	gated.mu.Lock()
	gated.armed = true
	gated.entered = make(chan struct{})
	gated.release = make(chan struct{})
	gated.mu.Unlock()

	probeDone := make(chan error, 1)
	go func() {
		_, perr := ms.f.server.publisher.EvaluateMove(t.Context(), domain)
		probeDone <- perr
	}()

	// The bound only says how long a failure takes to show: a loaded machine can
	// take seconds to reach the gate.
	select {
	case <-gated.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("in-flight EvaluateMove did not hit authoritative gate")
	}

	finResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		close(gated.release)
		t.Fatalf("concurrent Finish plan: %v", err)
	}
	if got := ms.applyChange(t, finResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		close(gated.release)
		t.Fatalf("concurrent Finish apply: %v (%s)", got.GetState(), got.GetError())
	}

	// Now unblock the stale in-flight EvaluateMove and verify it NEVER revives
	// the finished move row back to an active phase!
	close(gated.release)
	if perr := <-probeDone; perr != nil {
		t.Fatalf("in-flight EvaluateMove returned error: %v", perr)
	}

	var stored store.DNSProviderMove
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		var err error
		stored, err = tx.DNSProviderMoveOf(t.Context(), domain)
		return err
	}); err != nil {
		t.Fatalf("read stored move: %v", err)
	}
	if stored.Phase != store.DNSMoveFinished {
		t.Fatalf("D15: stale in-flight EvaluateMove overwrote terminal phase to %q, want %q", stored.Phase, store.DNSMoveFinished)
	}
}

func (ms *dnsMoveStand) assertCanEditReleasedRoute(t *testing.T, name, domain, provider string) {
	t.Helper()
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8081, Fleet: &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: provider, Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: []string{ms.server, ms.second},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Change route after release", edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("edit after release: %s", got.GetError())
	}
}

func (ms *dnsMoveStand) removeFleetRoute(t *testing.T, name string) {
	t.Helper()
	edit := &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name}, Delete: true}
	if got := ms.applyChange(t, propose(t, ms.person, "Remove domain", edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("remove domain: %s", got.GetError())
	}
}

func TestLiveFleetDnsMoveCancelAfterObservationGap(t *testing.T) {
	for _, reason := range []string{"short unreadable", "short downtime", "unreadable", "downtime"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain = "gap.example.com"
			ms.seedLiveFleetDomainOnCloudflare(t, "gap", domain)
			source := dnsproviders.DelegationResult{
				State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 300,
			}
			ms.del.SetZoneTTL("example.com", 60)
			ms.del.SetDelegation("example.com", source)
			start := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
			})
			planned, err := ms.dom.PlanDnsProviderMove(ms.admin, start)
			if err != nil {
				t.Fatal(err)
			}
			if got := ms.applyChange(t, planned.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatal(got.GetError())
			}
			if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
				t.Fatal(err)
			}
			cancel := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL})
			earlyCancel, err := ms.dom.PlanDnsProviderMove(ms.admin, cancel)
			if err != nil {
				t.Fatalf("before the observation gap: %v", err)
			}
			switch reason {
			case "unreadable", "short unreadable":
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable})
				ms.advance(30 * time.Second)
				if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
					t.Fatal(err)
				}
				if reason == "unreadable" {
					ms.advance(3 * time.Minute)
					if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
						t.Fatal(err)
					}
				}
			case "downtime":
				ms.advance(6 * time.Hour)
			case "short downtime":
				ms.advance(5 * time.Second)
			}
			ms.del.SetDelegation("example.com", source)
			if strings.HasPrefix(reason, "short ") {
				if _, err := ms.dom.PlanDnsProviderMove(ms.admin, cancel); err != nil {
					t.Fatalf("Cancel after a short gap: %v", err)
				}
				return
			}
			if err := ms.applyWithPasskey(t, earlyCancel.Msg.GetChange()); err == nil || !strings.Contains(err.Error(), "cached delegations") {
				t.Fatalf("applying the pre-gap Cancel plan = %v, want a wait for cached delegations", err)
			}
			_, err = ms.dom.PlanDnsProviderMove(ms.admin, cancel)
			var refused *connect.Error
			if !errors.As(err, &refused) || refused.Meta().Get(authapi.ReasonKey) != "dns_move_refused" {
				t.Fatalf("Cancel after %s gap = %v, want structured refusal", reason, err)
			}
			var problem revision.DNSMoveProblem
			if err := json.Unmarshal([]byte(refused.Meta().Get("Dockwell-Dns-Move")), &problem); err != nil || problem.Code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT ||
				problem.ReadyAt == nil || !problem.ReadyAt.Equal(ms.curTime().Add(5*time.Minute)) {
				t.Fatalf("unexpected refusal details: %+v (%v)", problem, err)
			}
			if len(ms.hzARecords(domain)) != 2 {
				t.Fatal("Cancel removed records after an unobserved interval")
			}
		})
	}
}

func TestLiveFleetDnsMoveRetainsReviewedImport(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "retained.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "retained", domain)

	source := dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	}
	ms.del.SetDelegation("example.com", source)
	ms.del.SetZoneTTL("example.com", 60)
	ms.hz.AddRecord("example.com", "retained", "A", "203.0.113.10", "imported by operator", 3600)
	start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !start.Msg.GetChange().GetPlan().GetHostAccess() {
		t.Fatal("taking on only a matching import must require a passkey")
	}
	if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}

	checkReceipt := func(takenOn bool) {
		t.Helper()
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			rows, err := tx.CloudflareRecordsAll(t.Context())
			if err != nil {
				return err
			}
			i := slices.IndexFunc(rows, func(r store.CloudflareRecord) bool {
				return r.Provider == "hetzner" && r.Name == domain && r.Content == "203.0.113.10"
			})
			if i < 0 || (rows[i].TakenOnAt != nil) != takenOn || rows[i].TTL != publish.FleetTTL || (takenOn && rows[i].Comment != "imported by operator") || (!takenOn && (!strings.HasPrefix(rows[i].Comment, "dockwell ") || rows[i].MoveImportedAt == nil)) {
				t.Fatalf("import receipt (takenOn=%v): %+v", takenOn, rows)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkReceipt(true)

	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
	})
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{
			Authoritative: true, Addresses: []string{"203.0.113.10", "198.51.100.20"},
		})
	}
	ms.observeMove(t, domain, "destination")
	ms.advance(61 * time.Second)
	finish, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !finish.Msg.GetChange().GetPlan().GetHostAccess() {
		t.Fatal("retaining a taken-on import must be reviewed at Finish")
	}
	if got := ms.applyChange(t, finish.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}
	// The desired route commits before the store-only move bookkeeping runs.
	if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	checkReceipt(false)
	if err := ms.f.server.publisher.EntryDNSCheck(t.Context(), domain); err != nil {
		t.Fatalf("a reviewed import prevents a later cloud entry: %v", err)
	}
	ms.removeFleetRoute(t, "retained")
	if len(ms.hzARecords(domain)) != 0 {
		t.Fatal("removing the domain left a reviewed, managed record")
	}
}

func (ms *dnsMoveStand) establishMove(t *testing.T, name, domain string) {
	t.Helper()
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})
	start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}
	if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
}

func (ms *dnsMoveStand) delegateToHetzner(domain string) {
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
	})
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{
			Authoritative: true, Addresses: []string{"203.0.113.10", "198.51.100.20"},
		})
	}
}

func TestLiveFleetDnsMoveFinishAfterBlindStretch(t *testing.T) {
	for _, scenario := range []string{"first switch", "switch back and forth", "unreadable checks"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain = "blind.example.com"
			ms.establishMove(t, "blind", domain)
			if scenario == "switch back and forth" {
				ms.delegateToHetzner(domain)
				if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
					t.Fatal(err)
				}
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
					State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
				})
			}
			if scenario == "unreadable checks" {
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable})
				for range 6 {
					ms.advance(30 * time.Second)
					if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				ms.advance(6 * time.Hour)
			}
			ms.delegateToHetzner(domain)
			finish := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH})
			if _, err := ms.dom.PlanDnsProviderMove(ms.admin, finish); err == nil || !strings.Contains(err.Error(), "cached resolvers") {
				t.Fatalf("Finish after a blind stretch = %v, want a fresh quiet wait", err)
			}
			view, err := ms.f.server.publisher.MoveStatus(t.Context(), domain, true, true)
			if err != nil || view == nil || view.CanFinish || view.FinishReadyAt == nil || !view.FinishReadyAt.Equal(ms.curTime().Add(time.Minute)) {
				t.Fatalf("view after a blind stretch = %+v, %v", view, err)
			}
			ms.advance(61 * time.Second)
			if _, err := ms.dom.PlanDnsProviderMove(ms.admin, finish); err != nil {
				t.Fatalf("Finish after the renewed quiet wait: %v", err)
			}
		})
	}
}

type oneDelegationRead struct {
	dnsproviders.DelegationReader
	calls atomic.Int32
}

func (r *oneDelegationRead) Delegation(ctx context.Context, zone string) (dnsproviders.DelegationResult, error) {
	if r.calls.Add(1) > 1 {
		return dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable}, nil
	}
	return r.DelegationReader.Delegation(ctx, zone)
}

func TestLiveFleetDnsMoveFinishingRetriesSourceCleanup(t *testing.T) {
	for _, failDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete-failure-%t", failDelete), func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain = "retry.example.com"
			var deletes atomic.Int32
			ms.cf.TooMany = func(request string) bool {
				if !strings.HasPrefix(request, "DELETE ") || !strings.Contains(request, "/dns_records/") {
					return false
				}
				// No delegation read may occur after either delete begins.
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable})
				return deletes.Add(1) == 2 && failDelete
			}
			ms.establishMove(t, "retry", domain)
			ms.delegateToHetzner(domain)
			ms.observeMove(t, domain, "destination")
			ms.advance(61 * time.Second)
			finish := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH})
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, finish)
			if err != nil {
				t.Fatal(err)
			}
			reads := &oneDelegationRead{DelegationReader: ms.del}
			ms.useDelegation(reads)
			got := ms.applyChange(t, plan.Msg.GetChange())
			ms.useDelegation(ms.del)
			if count := reads.calls.Load(); count != 1 {
				t.Fatalf("Finish apply made %d delegation reads, want exactly its preflight", count)
			}
			if !failDelete {
				if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED || len(ms.cf.Records("example.com")) != 0 {
					t.Fatalf("Finish = %v (%s), records %+v", got.GetState(), got.GetError(), ms.cf.Records("example.com"))
				}
				return
			}
			if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED || len(ms.cf.Records("example.com")) != 1 {
				t.Fatalf("interrupted Finish = %v (%s), records %+v", got.GetState(), got.GetError(), ms.cf.Records("example.com"))
			}
			row, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain)
			if err != nil || row == nil || row.Phase != store.DNSMoveFinishing {
				t.Fatalf("after failed cleanup: %+v, %v", row, err)
			}
			if _, err := ms.dom.PlanDnsProviderMove(ms.admin, finish); err == nil {
				t.Fatal("retry passed without agreed destination delegation")
			}
			edit := &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "retry"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: domain, Service: "web", Port: 8081, Fleet: &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				}}},
				Servers: []string{ms.server, ms.second},
			}
			_, err = ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Change route before DNS cleanup", Edits: []*dockwellv1.Edit{edit},
			}))
			var refused *connect.Error
			if !errors.As(err, &refused) || refused.Meta().Get(authapi.ReasonKey) != "dns_move_refused" ||
				!strings.Contains(err.Error(), "choose Finish move") {
				t.Fatalf("route edit during cleanup = %v, want an actionable Finish refusal", err)
			}
			ms.delegateToHetzner(domain)
			plan, err = ms.dom.PlanDnsProviderMove(ms.admin, finish)
			if err != nil {
				t.Fatal(err)
			}
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("retry cleanup: %s", got.GetError())
			}
			if left := ms.cf.Records("example.com"); len(left) != 0 || deletes.Load() != 3 {
				t.Fatalf("retry should delete just the remaining record: %+v, %d deletes", left, deletes.Load())
			}
			ms.assertCanEditReleasedRoute(t, "retry", domain, "hetzner")
		})
	}
}

func TestFleetTakeoverRestoresAllReplacedRecords(t *testing.T) {
	for _, typ := range []string{"A", "CNAME"} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain = "restore.example.com"
			values := []string{"192.0.2.97", "192.0.2.98"}
			if typ == "CNAME" {
				values = []string{"legacy.example.net"}
			}
			var takesOver []*resourcev1.TakeOver
			for _, value := range values {
				id := ms.cf.Put("example.com", cftest.Record{Name: domain, Type: typ, Content: value, TTL: 300})
				takesOver = append(takesOver, &resourcev1.TakeOver{RecordId: id})
			}
			ms.seedLiveFleetDomainOnCloudflare(t, "restore", domain, takesOver...)
			ms.removeFleetRoute(t, "restore")
			var restored []string
			for _, record := range ms.cf.Records("example.com") {
				if record.Type == typ && record.Name == domain {
					restored = append(restored, record.Content)
				}
			}
			slices.Sort(restored)
			if !slices.Equal(restored, values) {
				t.Fatalf("restored %s values = %v, want %v", typ, restored, values)
			}
		})
	}
}

func TestTemporaryZoneReadDoesNotDetachFleetBackup(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "kept.example.com"
	var limit atomic.Bool
	ms.hz.TooMany = func(asked string) bool { return limit.Load() && asked == "GET /v1/zones" }
	ms.seedLiveFleetDomainOnCloudflare(t, "kept", domain)
	backup, err := json.Marshal(dnsproviders.Record{Name: domain, Type: "A", Content: "192.0.2.99", TTL: 300})
	if err != nil {
		t.Fatal(err)
	}
	var routeID string
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, "kept")
		if err != nil {
			return err
		}
		routeID = r.ID
		return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
			ID: "pending:kept", RouteID: r.ID, Provider: "hetzner", ProviderKind: "hetzner",
			ZoneID: "1000", Zone: "example.com", Name: domain, Type: store.CloudflarePendingType,
			Replaced: string(backup), State: "pending", CreatedAt: ms.curTime(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	limit.Store(true)
	removal := connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Remove domain",
		Edits:   []*dockwellv1.Edit{{Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "kept"}, Delete: true}},
	})
	if _, err := ms.person.ProposeChange(t.Context(), removal); err == nil || !strings.Contains(err.Error(), "check where to put back") {
		t.Fatalf("removal with a temporary zone error = %v", err)
	}
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(t.Context(), "pending:kept")
		if err == nil && row.RouteID != routeID {
			return errors.New("the backup was detached")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(ms.cf.Records("example.com")) != 2 {
		t.Fatal("the removal touched live records despite the temporary zone error")
	}
}

func TestLiveFleetDnsMoveRestoresEveryDestinationTakeover(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "restore-set.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "restore-set", domain)
	values := []string{"192.0.2.97", "192.0.2.98", "192.0.2.99"}
	for _, value := range values {
		ms.hz.AddRecord("example.com", "restore-set", "A", value, "before the move", 300)
	}
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})
	req := &dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}
	_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(req))
	var refusal *connect.Error
	if !errors.As(err, &refusal) {
		t.Fatalf("Start without takeover = %v", err)
	}
	var conflicts []struct{ ID string }
	if err := json.Unmarshal([]byte(refusal.Meta().Get("Dockwell-Conflict-Records")), &conflicts); err != nil || len(conflicts) != len(values) {
		t.Fatalf("Start conflicts %+v, %v", conflicts, err)
	}
	for _, conflict := range conflicts {
		req.TakesOver = append(req.TakesOver, &resourcev1.TakeOver{RecordId: conflict.ID})
	}
	plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}
	ms.delegateToHetzner(domain)
	ms.observeMove(t, domain, "destination")
	ms.advance(time.Minute)
	plan, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}
	ms.removeFleetRoute(t, "restore-set")
	var restored []string
	for _, record := range ms.hzARecords(domain) {
		if record.Comment == "before the move" {
			restored = append(restored, record.Value)
		}
	}
	slices.Sort(restored)
	if !slices.Equal(restored, values) {
		t.Fatalf("restored records = %v, want %v", restored, values)
	}
}

func TestLiveFleetDnsMoveCancellingRetriesDestinationCleanup(t *testing.T) {
	for _, failure := range []string{"first delete", "second delete", "TTL restore"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain = "cancel-retry.example.com"
			var armed atomic.Bool
			var deletes atomic.Int32
			ms.hz.TooMany = func(asked string) bool {
				if !armed.Load() {
					return false
				}
				if strings.HasSuffix(asked, "/actions/remove_records") {
					i := deletes.Add(1)
					return i == 1 && failure == "first delete" || i == 2 && failure == "second delete"
				}
				return failure == "TTL restore" && strings.HasSuffix(asked, "/actions/change_ttl")
			}
			if failure == "TTL restore" {
				ms.hz.AddRecord("example.com", "cancel-retry", "A", "203.0.113.10", "operator import", 3600)
			}
			ms.establishMove(t, "cancel-retry", domain)
			cancel := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
			})
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, cancel)
			if err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED {
				t.Fatalf("Cancel = %s (%s)", got.GetState(), got.GetError())
			}
			armed.Store(false)
			row := ms.observeMove(t, domain, "source")
			if row.Phase != store.DNSMoveCancelling {
				t.Fatalf("move phase = %s after failed Cancel", row.Phase)
			}
			tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
			if err != nil {
				t.Fatal(err)
			}
			mv := tp.Msg.GetPath().GetDnsMove()
			if mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_CANCELLING || !mv.GetCanCancel() || mv.GetCanFinish() {
				t.Fatalf("Traffic path after failed Cancel: %+v", mv)
			}
			edit := &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "cancel-retry"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: domain, Service: "web", Port: 8081, Fleet: &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				}}},
				Servers: []string{ms.server, ms.second},
			}
			if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Change route before Cancel completes", Edits: []*dockwellv1.Edit{edit},
			})); err == nil || !strings.Contains(err.Error(), "choose Cancel move") {
				t.Fatalf("route edit during Cancel cleanup: %v", err)
			}
			plan, err = ms.dom.PlanDnsProviderMove(ms.admin, cancel)
			if err != nil {
				t.Fatal(err)
			}
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("Cancel retry = %s (%s)", got.GetState(), got.GetError())
			}
			left := ms.hzARecords(domain)
			if failure == "TTL restore" {
				if len(left) != 1 || left[0].Value != "203.0.113.10" || left[0].Comment != "operator import" || !slices.ContainsFunc(ms.hz.RRSets("example.com"), func(rr hztest.RRSet) bool { return rr.Name == "cancel-retry" && rr.Type == "A" && rr.TTL == 3600 }) {
					t.Fatalf("Cancel retry did not restore the original import: %+v", left)
				}
			} else if len(left) != 0 {
				t.Fatalf("Cancel retry left destination records: %+v", left)
			}
			ms.assertCanEditReleasedRoute(t, "cancel-retry", domain, "cloudflare")
		})
	}
}

func TestLiveFleetDnsMoveCancelKeepsWithdrawnImport(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "withdrawn-import.example.com"
	ms.hz.AddRecord("example.com", "withdrawn-import", "A", "203.0.113.10", "operator import", 3600)
	ms.establishMove(t, "withdrawn-import", domain)
	var imported store.CloudflareRecord
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		for _, row := range rows {
			if row.Provider == "hetzner" && row.Name == domain && row.TakenOnAt != nil {
				imported = row
			}
		}
		return err
	}); err != nil || imported.ID == "" {
		t.Fatalf("could not find the import receipt: %+v, %v", imported, err)
	}
	// The server goes down, and the keeper itself reads it down and withdraws the
	// import, as it does in the product: after its looks in a row, with its
	// hold-down, so no look puts the import back before Cancel.
	ms.keepImportWithdrawn.Store(true)
	keeper := ms.f.server.fleetIngress.records
	withdrawn := func() bool {
		var row store.CloudflareRecord
		_ = ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			var err error
			row, err = tx.CloudflareRecordByID(t.Context(), imported.ID)
			return err
		})
		return row.State == store.CloudflareWithdrawn
	}
	for deadline := time.Now().Add(30 * time.Second); ; {
		if err := keeper.Look(t.Context()); err != nil {
			t.Fatal(err)
		}
		if healthy, known := keeper.Standing(ms.server, domain); known && !healthy && withdrawn() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the keeper never read the import's server down and withdrew it")
		}
	}
	cancel, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, cancel.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("Cancel = %s (%s)", got.GetState(), got.GetError())
	}
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		kept, err := tx.CloudflarePendingAll(t.Context())
		if err != nil {
			return err
		}
		if len(kept) != 1 || kept[0].RouteID != "" || kept[0].Provider != "hetzner" {
			t.Fatalf("kept import: %+v", kept)
		}
		var original dnsproviders.Record
		if err := json.Unmarshal([]byte(kept[0].Replaced), &original); err != nil {
			return err
		}
		if original.Name != domain || original.Content != "203.0.113.10" || original.Comment != "operator import" || original.TTL != 3600 {
			t.Fatalf("saved import: %+v", original)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type interruptMoveDelete struct {
	dnsproviders.RecordAPI
	started chan struct{}
	armed   *atomic.Bool
}

type failMoveResumePlan struct{ revision.Publisher }

func (p failMoveResumePlan) Plan(ctx context.Context, changeID string, routes []revision.PublishRoute, providers []revision.PublishProvider) (map[resource.Ref][]resource.Step, error) {
	if slices.ContainsFunc(routes, func(r revision.PublishRoute) bool { return r.ResumingDNSMove }) {
		return nil, errors.New("can't read the zone to put back the old record")
	}
	return p.Publisher.Plan(ctx, changeID, routes, providers)
}

func (d interruptMoveDelete) Delete(ctx context.Context, zone dnsproviders.Zone, id string) error {
	if d.armed.CompareAndSwap(true, false) {
		close(d.started)
		<-ctx.Done()
		return ctx.Err()
	}
	return d.RecordAPI.Delete(ctx, zone, id)
}

func TestLiveFleetDnsMoveResumesReviewedCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		action                 dockwellv1.DnsProviderMoveAction
		unreadable, failReplan bool
	}{
		{name: "Finish", action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH},
		{name: "Cancel", action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL},
		{name: "Finish with unreadable delegation", action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, unreadable: true},
		{name: "Finish with a provider planning error", action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, failReplan: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const domain = "resume-move.example.com"
			finish := tc.action == dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH
			started := make(chan struct{})
			var armed atomic.Bool
			ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
				withdraw := &srv.publisher.Providers.Hetzner
				if finish {
					withdraw = &srv.publisher.Providers.Cloudflare
				}
				original := *withdraw
				*withdraw = func(token string) dnsproviders.API {
					return interruptMoveDelete{RecordAPI: original(token).(dnsproviders.RecordAPI), started: started, armed: &armed}
				}
			})
			pub := ms.f.server.publisher
			ms.establishMove(t, "resume-move", domain)
			if finish {
				ms.delegateToHetzner(domain)
				ms.observeMove(t, domain, "destination")
				ms.advance(time.Minute)
			}
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: tc.action,
			}))
			if err != nil {
				t.Fatal(err)
			}
			id := plan.Msg.GetChange().GetId()
			armed.Store(true)
			if err := ms.applyWithPasskey(t, plan.Msg.GetChange()); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("the cleanup did not start")
			}
			stopped, cancel := context.WithCancel(t.Context())
			cancel()
			if err := ms.f.engine.Stop(stopped); err != nil {
				t.Fatal(err)
			}
			old, err := ms.f.engine.Change(t.Context(), id)
			if err != nil || old.State != store.ChangeApplying {
				t.Fatalf("interrupted cleanup: %s, %v", old.State, err)
			}
			if tc.unreadable {
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable})
			}
			next := revision.New(ms.f.store, ms.f.kinds, ms.f.agents, ms.f.keeper, slog.New(slog.DiscardHandler))
			next.SetPublisher(pub)
			if tc.failReplan {
				next.SetPublisher(failMoveResumePlan{Publisher: pub})
			}
			if err := next.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			next.Wait()
			resumed, err := next.Change(t.Context(), id)
			if tc.failReplan {
				if err != nil || resumed.State != store.ChangeFailed || !strings.Contains(resumed.Error, "can't read the zone") {
					t.Fatalf("provider setup failure during resume: %s (%s), %v", resumed.State, resumed.Error, err)
				}
				return
			}
			if tc.unreadable {
				if err != nil || resumed.State != store.ChangeFailed || len(ms.cf.Records("example.com")) != 2 {
					t.Fatalf("unreadable delegation on resume: %s (%s), %v", resumed.State, resumed.Error, err)
				}
				view, err := pub.MoveStatus(t.Context(), domain, false, false)
				if err != nil || view == nil || view.Move.Phase != store.DNSMoveFinishing || view.CanFinish ||
					view.DetailCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY {
					t.Fatalf("Traffic path after resume refused cleanup: %+v, %v", view, err)
				}
				return
			}
			if err != nil || resumed.State != store.ChangeApplied {
				t.Fatalf("resumed cleanup: %s (%s), %v", resumed.State, resumed.Error, err)
			}
			if finish && len(ms.cf.Records("example.com")) != 0 || !finish && len(ms.hzARecords(domain)) != 0 {
				t.Fatal("resumed cleanup left records at the provider being retired")
			}
		})
	}
}

func TestLiveFleetDnsMoveFinishesAfterOperatorEditsImport(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "edited-import.example.com"
	var refuseRetain atomic.Bool
	ms.hz.TooMany = func(asked string) bool {
		return refuseRetain.Load() && strings.HasSuffix(asked, "/actions/update_records")
	}
	ms.hz.AddRecord("example.com", "edited-import", "A", "203.0.113.10", "operator import", 3600)
	ms.establishMove(t, "edited-import", domain)
	ms.delegateToHetzner(domain)
	ms.observeMove(t, domain, "destination")
	ms.advance(time.Minute)

	req := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	})
	first, err := ms.dom.PlanDnsProviderMove(ms.admin, req)
	if err != nil {
		t.Fatal(err)
	}
	refuseRetain.Store(true)
	if got := ms.applyChange(t, first.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED {
		t.Fatalf("retain failure: %s (%s)", got.GetState(), got.GetError())
	}
	refuseRetain.Store(false)
	ms.hz.ReplaceRecordComment("example.com", "edited-import", "A", "203.0.113.10", "now managed by operator")
	retry, err := ms.dom.PlanDnsProviderMove(ms.admin, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, retry.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("Finish retry: %s (%s)", got.GetState(), got.GetError())
	}
	if !slices.ContainsFunc(ms.hzARecords(domain), func(r hztest.Record) bool {
		return r.Value == "203.0.113.10" && r.Comment == "now managed by operator"
	}) || len(ms.cf.Records("example.com")) != 0 {
		t.Fatal("Finish failed to preserve the edit or remove the source records")
	}
	if view, err := ms.f.server.publisher.MoveStatus(t.Context(), domain, false, false); view != nil || err != nil {
		t.Fatalf("move stayed active: %+v, %v", view, err)
	}
	ms.assertCanEditReleasedRoute(t, "edited-import", domain, "hetzner")
}

func TestLiveFleetDnsMoveReleaseKeepsCertificateAtDelegatedProvider(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, tc := range []struct {
			name                 string
			cloudflareAll, hzAll bool
		}{
			{"both every project", true, true},
			{"both name the project", false, false},
			{"only Cloudflare names the project", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ms := newDNSMoveStandOn(t, backend)
				apply(t, ms.person, propose(t, ms.person, "Set provider reach", ms.provider(func(p *resourcev1.DnsProvider) {
					if tc.cloudflareAll {
						p.EveryProject, p.Projects = true, nil
					}
				})))
				if !tc.hzAll {
					apply(t, ms.person, propose(t, ms.person, "Limit Hetzner DNS to the project", dnsEdit("hetzner", &resourcev1.DnsProvider{
						Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{ms.project},
					})))
				}
				const domain = "certificate-release.example.com"
				ms.establishMove(t, "certificate-release", domain)
				manager := certificates.Manager{DB: ms.f.store, Keeper: ms.f.config.Secrets}
				assertProvider := func(want string) {
					t.Helper()
					list, err := manager.List(t.Context())
					if err != nil || !slices.ContainsFunc(list, func(c certificates.Standing) bool {
						return c.Holder == certificate.FleetHolder(domain) && c.Provider == want && slices.Contains(c.Names, domain)
					}) {
						t.Fatalf("fleet certificate should use %s: %+v, %v", want, list, err)
					}
				}
				assertProvider("cloudflare")
				ms.delegateToHetzner(domain)
				planRelease := func() *dockwellv1.Change {
					t.Helper()
					plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
						Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
					}))
					if err != nil || releaseHasUnverifiedCertificate(plan.Msg.GetChange()) {
						t.Fatalf("review release at delegated provider: %v, %v", plan, err)
					}
					return plan.Msg.GetChange()
				}
				plan := planRelease()
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers})
				if err := ms.applyWithPasskey(t, plan); err == nil || !strings.Contains(err.Error(), "review a new release plan") {
					t.Fatalf("release used stale certificate delegation: %v", err)
				}
				ms.delegateToHetzner(domain)
				if result := ms.applyChange(t, planRelease()); result.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatalf("release: %s", result.GetError())
				}
				assertProvider("hetzner")
			})
		}
	})
}

func TestLiveFleetDnsMoveReleasesManagementDuringDelegationOutage(t *testing.T) {
	for _, phase := range []string{"active", store.DNSMoveFinishing, store.DNSMoveCancelling} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			const domain = "release-management.example.com"
			var refuse atomic.Bool
			var expiry atomic.Pointer[time.Time]
			ms := newDNSMoveStandOn(t, store.SQLite, func(ms *dnsMoveStand, srv *Server) {
				ms.hz.TooMany = func(asked string) bool {
					return refuse.Load() && strings.HasSuffix(asked, "/actions/remove_records")
				}
				readExpiry := srv.publisher.FleetCertificateExpiry
				srv.publisher.FleetCertificateExpiry = func(ctx context.Context, domain string) (time.Time, error) {
					if expires := expiry.Load(); expires != nil {
						return *expires, nil
					}
					if readExpiry == nil {
						return time.Time{}, nil
					}
					return readExpiry(ctx, domain)
				}
			})
			ms.cf.Limit(func(asked string) bool {
				return refuse.Load() && strings.HasPrefix(asked, "DELETE ") && strings.Contains(asked, "/dns_records/")
			})
			ms.establishMove(t, "release-management", domain)
			if phase != "active" {
				action := dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL
				if phase == store.DNSMoveFinishing {
					action = dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH
					ms.delegateToHetzner(domain)
					ms.observeMove(t, domain, "destination")
					ms.advance(time.Minute)
				}
				req := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: action})
				plan, err := ms.dom.PlanDnsProviderMove(ms.admin, req)
				if err != nil {
					t.Fatal(err)
				}
				refuse.Store(true)
				if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED {
					t.Fatalf("interrupted cleanup: %s (%s)", got.GetState(), got.GetError())
				}
				refuse.Store(false)
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable})
				row := ms.observeMove(t, domain, "unavailable")
				if row.Phase != phase {
					t.Fatalf("cleanup phase: %s, want %s", row.Phase, phase)
				}
				if _, err := ms.dom.PlanDnsProviderMove(ms.admin, req); err == nil || !strings.Contains(err.Error(), "Release DNS management") {
					t.Fatalf("cleanup refusal did not offer release: %v", err)
				}
			}

			var spec *resourcev1.Route
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				routeRow, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, "release-management")
				if err != nil {
					return err
				}
				routes, err := ms.f.server.publisher.Routes(t.Context(), tx)
				spec = routes[routeRow.ID]
				return err
			}); err != nil || spec == nil {
				t.Fatalf("read placement's route: %+v, %v", spec, err)
			}

			edit := &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "release-management"},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: spec}},
				Servers:  []string{ms.server},
			}
			if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Drop an ingress server", Edits: []*dockwellv1.Edit{edit},
			})); err != nil {
				t.Fatalf("placement edit during %s: %v", phase, err)
			}
			if _, err := ms.person.PlanRemoveServer(t.Context(), connect.NewRequest(&dockwellv1.PlanRemoveServerRequest{ServerId: ms.second})); err != nil {
				t.Fatalf("server removal during %s: %v", phase, err)
			}
			if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Remove fleet domain", Edits: []*dockwellv1.Edit{{Resource: edit.Resource, Delete: true}},
			})); err != nil {
				t.Fatalf("domain removal during %s: %v", phase, err)
			}

			ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable})
			cf, hz := ms.cf.Records("example.com"), ms.hzARecords(domain)
			expires := ms.curTime().Add(24 * time.Hour)
			expiry.Store(&expires)
			refuse.Store(true)
			rel := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
			})
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, rel)
			if err != nil || !plan.Msg.GetChange().GetPlan().GetHostAccess() {
				t.Fatalf("release plan must require review with passkey: %v, %v", plan, err)
			}
			if !releaseHasUnverifiedCertificate(plan.Msg.GetChange()) {
				t.Fatal("a release during a delegation outage must show the HTTPS risk")
			}
			if !slices.ContainsFunc(plan.Msg.GetChange().GetPlan().GetServers(), func(s *dockwellv1.ServerPlan) bool {
				return slices.ContainsFunc(s.GetSteps(), func(step *dockwellv1.PlanStep) bool {
					return step.GetProvider().GetCertificateUnverified() && step.GetProvider().GetTo() == expires.Format(time.RFC3339)
				})
			}) {
				t.Fatal("the release plan omitted the existing certificate's expiry")
			}
			// Q3: renewal stays where public DNS was last confirmed, and the plan
			// says when that was.
			wantProvider := "cloudflare"
			if phase == store.DNSMoveFinishing {
				wantProvider = "hetzner"
			}
			if step := releaseStep(plan.Msg.GetChange()); step.GetProvider() != wantProvider || step.GetDelegationConfirmedAt() == "" {
				t.Fatalf("an unverified release should renew where public DNS was last confirmed, %s: %+v", wantProvider, step)
			}
			// The passkey and the plan's HTTPS line are the consent, with no typed code.
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("release during DNS outage: %s (%s)", got.GetState(), got.GetError())
			}
			afterCF, afterHZ := ms.cf.Records("example.com"), ms.hzARecords(domain)
			if len(cf) != len(afterCF) || len(hz) != len(afterHZ) ||
				slices.ContainsFunc(cf, func(r cftest.Record) bool { return !slices.Contains(afterCF, r) }) ||
				slices.ContainsFunc(hz, func(r hztest.Record) bool { return !slices.Contains(afterHZ, r) }) {
				t.Fatalf("release changed live records: Cloudflare %v -> %v, Hetzner %v -> %v", cf, afterCF, hz, afterHZ)
			}
			view, err := ms.f.server.publisher.MoveStatus(t.Context(), domain, false, false)
			if view != nil || err != nil {
				t.Fatalf("released move still active: %+v, %v", view, err)
			}
			refuse.Store(false)
			removal, err := ms.person.PlanRemoveServer(t.Context(), connect.NewRequest(&dockwellv1.PlanRemoveServerRequest{ServerId: ms.second}))
			if err != nil {
				t.Fatal(err)
			}
			var stays []string
			for _, server := range removal.Msg.GetChange().GetPlan().GetServers() {
				for _, st := range server.GetSteps() {
					if ps := st.GetProvider(); ps.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_DNS_ADDRESS_STAYS && strings.Contains(ps.GetWas(), ms.addrs[ms.second].String()) {
						stays = append(stays, ps.GetProvider())
					}
				}
			}
			slices.Sort(stays)
			if !slices.Equal(stays, []string{"cloudflare", "hetzner"}) {
				t.Fatalf("server removal should list both provider addresses that stay: %v", stays)
			}
			ms.removeFleetRoute(t, "release-management")
		})
	}
}

func TestLiveFleetDnsMoveRestoresTakeoversAfterPartialCleanup(t *testing.T) {
	for _, scenario := range []string{"cancel delete", "cancel restore", "remove after partial restore", "finish delete"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain = "restore-retry.example.com"
			const name = "restore-retry"
			values := []string{"192.0.2.97", "192.0.2.98", "192.0.2.99"}
			finish := scenario == "finish delete"
			if finish {
				values = values[:2]
			}
			var count atomic.Int32
			var fail atomic.Bool
			ms.cf.TooMany = func(asked string) bool {
				return finish && fail.Load() && strings.HasPrefix(asked, "DELETE ") &&
					strings.Contains(asked, "/dns_records/") && count.Add(1) == 2
			}
			ms.hz.TooMany = func(asked string) bool {
				if !fail.Load() {
					return false
				}
				switch scenario {
				case "cancel delete":
					return strings.HasSuffix(asked, "/actions/remove_records") && count.Add(1) == 2
				case "cancel restore", "remove after partial restore":
					return strings.HasSuffix(asked, "/actions/add_records") && count.Add(1) == 2
				}
				return false
			}
			var takes []*resourcev1.TakeOver
			for _, value := range values {
				if finish {
					id := ms.cf.Put("example.com", cftest.Record{Name: domain, Type: "A", Content: value, TTL: 300, Comment: "operator"})
					takes = append(takes, &resourcev1.TakeOver{RecordId: id})
				} else {
					ms.hz.AddRecord("example.com", name, "A", value, "operator", 300)
				}
			}
			ms.seedLiveFleetDomainOnCloudflare(t, name, domain, takes...)
			ms.del.SetZoneTTL("example.com", 60)
			ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
				State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
			})
			start := &dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
			}
			if !finish {
				_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(start))
				var refusal *connect.Error
				if !errors.As(err, &refusal) {
					t.Fatalf("unreviewed takeover: %v", err)
				}
				var conflicts []struct{ ID string }
				if err := json.Unmarshal([]byte(refusal.Meta().Get("Dockwell-Conflict-Records")), &conflicts); err != nil || len(conflicts) != len(values) {
					t.Fatalf("destination conflicts: %+v, %v", conflicts, err)
				}
				for _, conflict := range conflicts {
					start.TakesOver = append(start.TakesOver, &resourcev1.TakeOver{RecordId: conflict.ID})
				}
			}
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(start))
			if err != nil {
				t.Fatal(err)
			}
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatal(got.GetError())
			}

			action := dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL
			if finish {
				action = dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH
				ms.delegateToHetzner(domain)
				ms.observeMove(t, domain, "destination")
				ms.advance(time.Minute)
			}
			req := connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: action})
			plan, err = ms.dom.PlanDnsProviderMove(ms.admin, req)
			if err != nil {
				t.Fatal(err)
			}
			fail.Store(true)
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED {
				t.Fatalf("cleanup did not stop: %s (%s), calls %d", got.GetState(), got.GetError(), count.Load())
			}
			fail.Store(false)
			if scenario == "remove after partial restore" {
				ms.removeFleetRoute(t, name)
			} else {
				plan, err = ms.dom.PlanDnsProviderMove(ms.admin, req)
				if err != nil {
					t.Fatal(err)
				}
				if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatalf("cleanup retry: %s", got.GetError())
				}
			}
			var restored []string
			if finish {
				for _, r := range ms.cf.Records("example.com") {
					if r.Comment == "operator" && r.TTL == 300 {
						restored = append(restored, r.Content)
					}
				}
			} else {
				for _, rr := range ms.hz.RRSets("example.com") {
					if rr.Name == name && rr.Type == "A" && rr.TTL == 300 {
						for _, r := range rr.Records {
							if r.Comment == "operator" {
								restored = append(restored, r.Value)
							}
						}
					}
				}
			}
			slices.Sort(restored)
			if !slices.Equal(restored, values) {
				t.Fatalf("restored with original TTL: %v, want %v", restored, values)
			}
		})
	}
}

// Q2: the DS cache wait is skipped only for a zone the source never signed. A
// DS removed just before Start is invisible to Dockwell, so a key still served
// at the source, reported signing or an unreadable DNSKEY keeps the 48 h wait.
func TestLiveFleetDnsMoveDSWaitFollowsSourceSigning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		signing string
		dnskey  dnsproviders.DNSKEYState
		want    dockwellv1.DnsMoveDetailCode
	}{
		{"unsigned zone", "", dnsproviders.DNSKEYAbsent, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED},
		{"DS removed just before Start with DNSKEY still served", "active", dnsproviders.DNSKEYPresent, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT},
		{"DNSKEY served with signing off at the API", "", dnsproviders.DNSKEYPresent, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT},
		{"unreadable DNSKEY", "", dnsproviders.DNSKEYUnknown, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain = "signing.example.com"
			if tc.signing != "" {
				ms.cf.SetDNSSEC("example.com", tc.signing)
			}
			ms.del.SetDNSKEY("example.com", tc.dnskey)
			ms.establishMove(t, "signing", domain)
			row := ms.observeMove(t, domain, "source")
			tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
			if err != nil {
				t.Fatal(err)
			}
			mv := tp.Msg.GetPath().GetDnsMove()
			if mv.GetDetailCode() != tc.want {
				t.Fatalf("detail = %s, want %s", mv.GetDetailCode(), tc.want)
			}
			if tc.want == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
				if len(mv.GetExpectedNameservers()) == 0 || row.DSNeedsWait {
					t.Fatalf("an unsigned zone should get nameservers at once: %+v", mv)
				}
				return
			}
			if len(mv.GetExpectedNameservers()) != 0 || row.DSClearedAt == nil ||
				!mv.GetDnssecReadyAt().AsTime().Equal(row.DSClearedAt.Add(48*time.Hour)) {
				t.Fatalf("a possibly signed zone must wait 48 h from the first DS absence: %+v, cleared %v", mv, row.DSClearedAt)
			}
			if tc.signing != "" {
				_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
					Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_DISABLE_DNSSEC,
				}))
				if err == nil || !strings.Contains(err.Error(), "cached DS records") {
					t.Fatalf("Turn off DNSSEC before the DS wait: %v", err)
				}
			}
			// Unsigned readings later don't take the wait back.
			ms.del.SetDNSKEY("example.com", dnsproviders.DNSKEYAbsent)
			if again := ms.observeMove(t, domain, "source"); !again.DSNeedsWait {
				t.Fatal("the DS wait was dropped once the keys disappeared")
			}
		})
	}
}

// fleetProof is the provider the certificate manager proves a fleet domain's
// certificate through now, or "" when it doesn't want one.
func (ms *dnsMoveStand) fleetProof(t *testing.T, domain string) (provider string, wanted bool) {
	t.Helper()
	manager := certificates.Manager{DB: ms.f.store, Keeper: ms.f.config.Secrets}
	list, err := manager.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i := range list {
		if list[i].Holder == certificate.FleetHolder(domain) {
			return list[i].Provider, true
		}
	}
	return "", false
}

// publishFleetRoute plans and applies a fleet route publishing through provider.
func (ms *dnsMoveStand) publishFleetRoute(t *testing.T, name, domain, provider string, port uint32) {
	t.Helper()
	ms.applyFleetRoute(t, ms.proposeFleetRoute(t, name, domain, provider, port), domain, provider)
}

// proposeFleetRoute plans publishing the fleet route name for domain through
// provider, from both servers.
func (ms *dnsMoveStand) proposeFleetRoute(t *testing.T, name, domain, provider string, port uint32) *dockwellv1.Change {
	t.Helper()
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: port, Fleet: &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: provider, Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: []string{ms.server, ms.second},
	}
	return propose(t, ms.person, "Publish "+domain+" through "+provider, edit)
}

func (ms *dnsMoveStand) applyFleetRoute(t *testing.T, ch *dockwellv1.Change, domain, provider string) {
	t.Helper()
	if got := ms.applyChange(t, ch); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish %s through %s: %s (%s)", domain, provider, got.GetState(), got.GetError())
	}
}

// Q1: while a fleet route serves HTTPS, its certificate stays wanted and has a
// provider that proves it, whoever owns the individual records, across every way
// DNS ownership changes and every provider scope.
func TestFleetCertificateStaysProvableAcrossOwnershipChanges(t *testing.T) {
	scopes := []struct {
		name                      string
		cloudflare, second, hzAll bool
	}{
		{"every project", true, true, true},
		{"named projects", false, false, false},
		{"mixed", false, true, true},
	}
	for _, scope := range scopes {
		setUp := func(t *testing.T) *dnsMoveStand {
			t.Helper()
			ms := newDNSMoveStand(t)
			apply(t, ms.person, propose(t, ms.person, "Set Cloudflare reach", ms.provider(func(p *resourcev1.DnsProvider) {
				if scope.cloudflare {
					p.EveryProject, p.Projects = true, nil
				}
			})))
			second := &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{ms.project}}
			if scope.second {
				second.EveryProject, second.Projects = true, nil
			}
			apply(t, ms.person, propose(t, ms.person, "Connect a second Cloudflare account", dnsEdit("cloudflare-2", second)))
			if !scope.hzAll {
				apply(t, ms.person, propose(t, ms.person, "Limit Hetzner DNS to the project", dnsEdit("hetzner", &resourcev1.DnsProvider{
					Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{ms.project},
				})))
			}
			return ms
		}
		assertProof := func(t *testing.T, ms *dnsMoveStand, domain, after, want string) {
			t.Helper()
			if got, wanted := ms.fleetProof(t, domain); !wanted || got != want {
				t.Fatalf("after %s the fleet certificate is wanted %v through %q, want %q", after, wanted, got, want)
			}
		}
		start := func(t *testing.T, ms *dnsMoveStand, domain string) {
			t.Helper()
			ms.del.SetZoneTTL("example.com", 60)
			ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
				State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
			})
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
			}))
			if err != nil {
				t.Fatal(err)
			}
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("Start: %s", got.GetError())
			}
			ms.observeMove(t, domain, "source")
		}
		act := func(t *testing.T, ms *dnsMoveStand, domain string, action dockwellv1.DnsProviderMoveAction) {
			t.Helper()
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: action}))
			if err != nil {
				t.Fatalf("%s: %v", action, err)
			}
			// What Finish deletes at the old provider is Dockwell's own, and its
			// passkey says so (R3).
			if kinds := accessKinds(plan.Msg.GetChange()); action == dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH &&
				!slices.Contains(kinds, dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_MOVE_DELETE) {
				t.Fatalf("Finish's deletes should ask for DNS_MOVE_DELETE: %v", kinds)
			}
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("%s: %s", action, got.GetError())
			}
		}

		t.Run(scope.name+"/connection change, Start, Cancel, Finish letting every import go, domain edit", func(t *testing.T) {
			t.Parallel()
			ms := setUp(t)
			const domain, name = "matrix-finish.example.com", "matrix-finish"
			ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
			assertProof(t, ms, domain, "publishing", "cloudflare")
			ms.publishFleetRoute(t, name, domain, "cloudflare-2", 8080)
			assertProof(t, ms, domain, "a connection change", "cloudflare-2")
			start(t, ms, domain)
			assertProof(t, ms, domain, "Start", "cloudflare-2")
			act(t, ms, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL)
			assertProof(t, ms, domain, "Cancel", "cloudflare-2")

			// The operator's imports at Hetzner are taken on, then edited, so
			// Finish lets every one of them go: Dockwell holds no record at
			// Hetzner after it.
			for _, addr := range []netip.Addr{ms.addrs[ms.server], ms.addrs[ms.second]} {
				ms.hz.AddRecord("example.com", name, "A", addr.String(), "operator import", 300)
			}
			start(t, ms, domain)
			assertProof(t, ms, domain, "Start with imports", "cloudflare-2")
			ms.delegateToHetzner(domain)
			ms.observeMove(t, domain, "destination")
			ms.advance(time.Minute)
			for _, addr := range []netip.Addr{ms.addrs[ms.server], ms.addrs[ms.second]} {
				ms.hz.ReplaceRecordComment("example.com", name, "A", addr.String(), "operator again")
			}
			act(t, ms, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH)
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				rows, err := tx.CloudflareRecordsAll(t.Context())
				if slices.ContainsFunc(rows, func(r store.CloudflareRecord) bool { return r.Name == domain }) {
					t.Fatalf("Finish should have let every record go: %+v", rows)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			assertProof(t, ms, domain, "Finish letting every import go", "hetzner")
			ms.publishFleetRoute(t, name, domain, "hetzner", 8081)
			assertProof(t, ms, domain, "a domain edit", "hetzner")
		})

		t.Run(scope.name+"/Release, re-publish, domain edit", func(t *testing.T) {
			t.Parallel()
			ms := setUp(t)
			const domain, name = "matrix-release.example.com", "matrix-release"
			ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
			start(t, ms, domain)
			ms.delegateToHetzner(domain)
			ms.observeMove(t, domain, "destination")
			act(t, ms, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE)
			assertProof(t, ms, domain, "Release", "hetzner")

			// Publishing through Hetzner again takes back what was released
			// there, by review, so Dockwell manages the records and proves the
			// certificate through them. Each record taken back asks for its own
			// passkey kind, naming Hetzner (N-d).
			republish := ms.proposeFleetRoute(t, name, domain, "hetzner", 8080)
			var takeBacks []*dockwellv1.HostAccess
			for _, s := range republish.GetPlan().GetServers() {
				for _, step := range s.GetSteps() {
					for _, a := range step.GetHostAccess() {
						if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_TAKE_BACK {
							takeBacks = append(takeBacks, a)
						}
					}
				}
			}
			if len(takeBacks) != 2 || slices.ContainsFunc(takeBacks, func(a *dockwellv1.HostAccess) bool {
				return a.GetAddress() != "hetzner" || a.GetType() != "hetzner" || a.GetPath() != domain
			}) {
				t.Fatalf("re-publishing should take back both records by DNS_TAKE_BACK at Hetzner: %v", takeBacks)
			}
			ms.applyFleetRoute(t, republish, domain, "hetzner")
			assertProof(t, ms, domain, "re-publishing", "hetzner")
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				rows, err := tx.CloudflareRecordsAll(t.Context())
				var managed int
				for _, r := range rows {
					if r.Name == domain && r.Provider == "hetzner" && r.State == store.CloudflarePublished && r.TakenOnAt == nil {
						managed++
					}
				}
				if managed != 2 {
					t.Fatalf("re-publishing took back %d Hetzner records, want 2: %+v", managed, rows)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			ms.publishFleetRoute(t, name, domain, "hetzner", 8081)
			assertProof(t, ms, domain, "a domain edit", "hetzner")

			// What the route handed to the operator at Cloudflare goes with it.
			var routeID string
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
				routeID = r.ID
				return err
			}); err != nil {
				t.Fatal(err)
			}
			ms.removeFleetRoute(t, name)
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				released, err := tx.ReleasedDNSRecordsOf(t.Context(), routeID)
				if len(released) != 0 {
					t.Fatalf("removing the domain kept its released addresses: %+v", released)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Q4: after a release, renewal follows public DNS to a provider the route may
// renew through, Traffic path says so, and a reviewed action moves the pin,
// which the connection-removal refusal names.
func TestReleasedRenewalFollowsDelegationAndMovesByReview(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "renew-through.example.com", "renew-through"
	ms.establishMove(t, name, domain)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable})
	ms.observeMove(t, domain, "unavailable")
	plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if step := releaseStep(plan.Msg.GetChange()); !step.GetCertificateUnverified() || step.GetProvider() != "cloudflare" {
		t.Fatalf("release during an outage before any switch should keep Cloudflare: %+v", step)
	}
	if kinds := accessKinds(plan.Msg.GetChange()); !slices.Equal(kinds, []dockwellv1.HostAccessKind{dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_HAND_OVER}) {
		t.Fatalf("the release's passkey should say it hands the records over: %v", kinds)
	}
	if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}
	if got, _ := ms.fleetProof(t, domain); got != "cloudflare" {
		t.Fatalf("released certificate renews through %q", got)
	}

	// The operator switches the nameservers to Hetzner afterwards.
	ms.delegateToHetzner(domain)
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	renewal := tp.Msg.GetPath().GetCertificateRenewal()
	if renewal.GetProvider() != "cloudflare" || renewal.GetDelegatedProvider() != "hetzner" || !renewal.GetChecked() || !renewal.GetFollows() {
		t.Fatalf("Traffic path renewal = %+v", renewal)
	}
	var routeID string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
		routeID = r.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := ms.f.server.publisher.FollowCertificateProof(t.Context(), routeID, ms.env, domain, "cloudflare"); got != "hetzner" {
		t.Fatalf("renewal didn't follow public DNS to Hetzner: %q", got)
	}

	// Removing the pinned connection names the action that frees it.
	_, err = ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Remove Cloudflare", Edits: []*dockwellv1.Edit{{Resource: &dockwellv1.ResourceRef{Kind: "dns.provider", Name: "cloudflare"}, Delete: true}},
	}))
	if err == nil || !strings.Contains(err.Error(), "Renew through") {
		t.Fatalf("connection removal refusal should name Renew through: %v", err)
	}

	move := func(provider string) (*connect.Response[dockwellv1.PlanDnsProviderMoveResponse], error) {
		return ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF, DnsProvider: provider,
		}))
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.viewer, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF, DnsProvider: "hetzner",
	})); err == nil {
		t.Fatal("a viewer moved certificate proof")
	}
	renew, err := move("hetzner")
	if err != nil {
		t.Fatal(err)
	}
	ch := renew.Msg.GetChange()
	if kinds := accessKinds(ch); !slices.Equal(kinds, []dockwellv1.HostAccessKind{dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CERTIFICATE_PROOF}) {
		t.Fatalf("Renew through's passkey should say which provider renews: %v", kinds)
	}
	if !ch.GetPlan().GetHostAccess() || !slices.ContainsFunc(ch.GetPlan().GetServers(), func(s *dockwellv1.ServerPlan) bool {
		return slices.ContainsFunc(s.GetSteps(), func(st *dockwellv1.PlanStep) bool {
			ps := st.GetProvider()
			return ps.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_MOVE_CERTIFICATE_PROOF && ps.GetWas() == "cloudflare" && ps.GetTo() == "hetzner"
		})
	}) {
		t.Fatalf("moving certificate proof must be a reviewed passkey step: %+v", ch.GetPlan())
	}
	if got := ms.applyChange(t, ch); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}
	if got, _ := ms.fleetProof(t, domain); got != "hetzner" {
		t.Fatalf("after Renew through, the certificate renews through %q", got)
	}
	// A provider public DNS doesn't point at can't be pinned, and the refusal says why.
	if _, err := move("cloudflare"); err == nil || !strings.Contains(err.Error(), "public DNS no longer points at cloudflare for "+domain) {
		t.Fatalf("pinned renewal to a provider public DNS doesn't point at: %v", err)
	}
}

// R1: an edit that stops a DNS connection serving a fleet route's project,
// released or publishing, is refused while it proves the route's certificate.
func TestNarrowingAConnectionKeepsFleetCertificatesProvable(t *testing.T) {
	t.Run("released", func(t *testing.T) {
		t.Parallel()
		ms := newDNSMoveStand(t)
		const domain = "narrow-released.example.com"
		ms.establishMove(t, "narrow-released", domain)
		ms.delegateToHetzner(domain)
		ms.observeMove(t, domain, "destination")
		plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatal(got.GetError())
		}
		_, err = ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Narrow Hetzner DNS", Edits: []*dockwellv1.Edit{dnsEdit("hetzner", &resourcev1.DnsProvider{
				Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{"prj_other"},
			})},
		}))
		if err == nil || !strings.Contains(err.Error(), "renews the fleet HTTPS certificate for "+domain) || !strings.Contains(err.Error(), "Renew through") {
			t.Fatalf("narrowing the pinned connection: %v", err)
		}
		if got, _ := ms.fleetProof(t, domain); got != "hetzner" {
			t.Fatalf("the certificate should still renew through Hetzner: %q", got)
		}
	})
	t.Run("publishing", func(t *testing.T) {
		t.Parallel()
		ms := newDNSMoveStand(t)
		const domain = "narrow-published.example.com"
		ms.seedLiveFleetDomainOnCloudflare(t, "narrow-published", domain)
		_, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Narrow Cloudflare", Edits: []*dockwellv1.Edit{ms.provider(func(p *resourcev1.DnsProvider) { p.Projects = []string{"prj_other"} })},
		}))
		if err == nil || !strings.Contains(err.Error(), "renews the fleet HTTPS certificate for "+domain) || strings.Contains(err.Error(), "Renew through") {
			t.Fatalf("narrowing the publishing connection: %v", err)
		}
		// Every project still proves a name Dockwell publishes there.
		apply(t, ms.person, propose(t, ms.person, "Use Cloudflare for every project", ms.provider(func(p *resourcev1.DnsProvider) {
			p.EveryProject, p.Projects = true, nil
		})))
		if got, _ := ms.fleetProof(t, domain); got != "cloudflare" {
			t.Fatalf("the certificate should still renew through Cloudflare: %q", got)
		}
	})
}

// R2: when public DNS points at a connected provider that doesn't serve the
// route's project, Traffic path says that, renewal doesn't follow it, and Renew
// through isn't offered for it.
func TestRenewalSaysWhenPublicDNSPointsOutsideTheProject(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "renew-outside.example.com", "renew-outside"
	ms.establishMove(t, name, domain)
	plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got.GetError())
	}
	// Hetzner proves nothing for the route, so it may stop serving its project.
	apply(t, ms.person, propose(t, ms.person, "Narrow Hetzner DNS", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{"prj_other"},
	})))
	ms.delegateToHetzner(domain)
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	renewal := tp.Msg.GetPath().GetCertificateRenewal()
	if renewal.GetProvider() != "cloudflare" || renewal.GetDelegatedProvider() != "hetzner" || !renewal.GetDelegatedOutside() ||
		renewal.GetFollows() || renewal.GetProviderUnproven() {
		t.Fatalf("Traffic path renewal = %+v", renewal)
	}
	var routeID string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
		routeID = r.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := ms.f.server.publisher.FollowCertificateProof(t.Context(), routeID, ms.env, domain, "cloudflare"); got != "" {
		t.Fatalf("renewal followed public DNS to a provider outside the project: %q", got)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF, DnsProvider: "hetzner",
	})); err == nil {
		t.Fatal("Renew through a provider outside the project was planned")
	}
}

// Q1 and P1: two connections to one zone share its nameservers, as every
// Hetzner connection does. Renewal follows public DNS to a connection it may
// renew through (the pin, one naming the project, one holding the released
// records) whatever else is connected, picks one when they hold one zone, and
// Traffic path reads healthy. When only connections outside the project match,
// or the matches hold different zones, Traffic path says so and renewal keeps
// the pin.
func TestRenewalFollowsTheConnectionServingTheProject(t *testing.T) {
	const otherAccount = "hetzner-token-b"
	for _, tc := range []struct {
		name string
		// pinHetzner releases after public DNS moved to Hetzner, so the pin is
		// Hetzner, and public DNS then points back at Cloudflare.
		pinHetzner bool
		setup      func(t *testing.T, ms *dnsMoveStand)
		// wantFollow is the connection renewal follows, empty to keep the pin.
		wantFollow    string
		wantDelegated string
		wantOutside   bool
		wantAmbiguous []string
		wantFollows   bool
	}{
		{
			name: "one in the project, one outside",
			setup: func(t *testing.T, ms *dnsMoveStand) {
				apply(t, ms.person, propose(t, ms.person, "Connect Hetzner DNS for another project", dnsEdit("hetzner-ops", &resourcev1.DnsProvider{
					Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, Projects: []string{"prj_other"},
				})))
			},
			wantFollow: "hetzner", wantDelegated: "hetzner", wantFollows: true,
		},
		{
			// Both hold the one zone, so either would prove the name, but neither
			// serves the project.
			name: "two outside on one zone",
			setup: func(t *testing.T, ms *dnsMoveStand) {
				apply(t, ms.person, propose(t, ms.person, "Connect Hetzner DNS for another project", dnsEdit("hetzner-ops", &resourcev1.DnsProvider{
					Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, Projects: []string{"prj_other"},
				})))
				apply(t, ms.person, propose(t, ms.person, "Narrow Hetzner DNS", dnsEdit("hetzner", &resourcev1.DnsProvider{
					Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{"prj_other"},
				})))
			},
			wantDelegated: "hetzner", wantOutside: true,
		},
		{
			// An every-project connection that holds nothing for the route is no
			// connection renewal may follow, so it doesn't make it ambiguous.
			name: "an every-project connection beside it",
			setup: func(t *testing.T, ms *dnsMoveStand) {
				apply(t, ms.person, propose(t, ms.person, "Connect Hetzner DNS for every project", dnsEdit("hetzner-all", &resourcev1.DnsProvider{
					Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, EveryProject: true,
				})))
			},
			wantFollow: "hetzner", wantDelegated: "hetzner", wantFollows: true,
		},
		{
			// Two tokens on one zone: the one holding the released records wins,
			// though another sorts first.
			name: "two Hetzner connections on one zone",
			setup: func(t *testing.T, ms *dnsMoveStand) {
				apply(t, ms.person, propose(t, ms.person, "Connect Hetzner DNS for the project", dnsEdit("backup-hetzner", &resourcev1.DnsProvider{
					Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, Projects: []string{ms.project},
				})))
			},
			wantFollow: "hetzner", wantDelegated: "hetzner", wantFollows: true,
		},
		{
			// Two Cloudflare tokens on one zone, with the pin at Hetzner: the one
			// holding the released records wins here too.
			name: "two Cloudflare connections on one zone", pinHetzner: true,
			setup: func(t *testing.T, ms *dnsMoveStand) {
				apply(t, ms.person, propose(t, ms.person, "Connect a second Cloudflare token", dnsEdit("backup-cloudflare", &resourcev1.DnsProvider{
					Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{ms.project},
				})))
			},
			wantFollow: "cloudflare", wantDelegated: "cloudflare", wantFollows: true,
		},
		{
			// Two accounts each hold their own example.com behind Hetzner's shared
			// nameservers: nothing tells which one public DNS serves.
			name: "two Hetzner accounts",
			setup: func(t *testing.T, ms *dnsMoveStand) {
				ms.addHetznerAccount(t, otherAccount, 5000, "example.com")
				apply(t, ms.person, propose(t, ms.person, "Connect another Hetzner account", dnsEdit("hetzner-b", &resourcev1.DnsProvider{
					Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: otherAccount, Projects: []string{ms.project},
				})))
			},
			wantAmbiguous: []string{"hetzner", "hetzner-b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain, name = "renew-two-hetzner.example.com", "renew-two-hetzner"
			ms.establishMove(t, name, domain)
			pinned := "cloudflare"
			if tc.pinHetzner {
				pinned = "hetzner"
				ms.delegateToHetzner(domain)
				ms.observeMove(t, domain, "destination")
			}
			plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
			}))
			if err != nil {
				t.Fatal(err)
			}
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatal(got.GetError())
			}
			if got, _ := ms.fleetProof(t, domain); got != pinned {
				t.Fatalf("the release pinned %q, want %q", got, pinned)
			}
			tc.setup(t, ms)
			if tc.pinHetzner {
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
					State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
				})
			} else {
				ms.delegateToHetzner(domain)
			}
			routeID := ms.routeID(t, name)
			if got, _ := ms.f.server.publisher.FollowCertificateProof(t.Context(), routeID, ms.env, domain, pinned); got != tc.wantFollow {
				t.Fatalf("renewal followed public DNS to %q, want %q", got, tc.wantFollow)
			}
			r := ms.renewal(t, domain)
			if !r.GetChecked() || r.GetDelegatedProvider() != tc.wantDelegated || r.GetDelegatedOutside() != tc.wantOutside ||
				r.GetDelegatedAmbiguous() != (tc.wantAmbiguous != nil) || !slices.Equal(r.GetMatchingProviders(), tc.wantAmbiguous) ||
				r.GetFollows() != tc.wantFollows || r.GetProviderUnproven() {
				t.Fatalf("Traffic path renewal = %+v", r)
			}
			if tc.wantAmbiguous == nil {
				return
			}
			// Each match is one renewal can go through by a review, and the pin
			// then wins among them.
			if r.GetDelegatedProviderKind() != "hetzner" {
				t.Fatalf("the matches' kind = %q", r.GetDelegatedProviderKind())
			}
			for _, match := range tc.wantAmbiguous {
				if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
					Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF, DnsProvider: match,
				})); err != nil {
					t.Fatalf("Renew through %s: %v", match, err)
				}
			}
			plan, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF, DnsProvider: "hetzner-b",
			}))
			if err != nil {
				t.Fatal(err)
			}
			if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatal(got.GetError())
			}
			if got, _ := ms.fleetProof(t, domain); got != "hetzner-b" {
				t.Fatalf("after Renew through, the certificate renews through %q", got)
			}
			if got, _ := ms.f.server.publisher.FollowCertificateProof(t.Context(), routeID, ms.env, domain, "hetzner-b"); got != "hetzner-b" {
				t.Fatalf("after Renew through, renewal follows %q", got)
			}
			if r := ms.renewal(t, domain); r.GetProvider() != "hetzner-b" || r.GetDelegatedProvider() != "hetzner-b" || !r.GetFollows() || r.GetDelegatedAmbiguous() {
				t.Fatalf("after Renew through, Traffic path renewal = %+v", r)
			}
		})
	}
}

// routeID is the ID of the route name in the stand's environment.
func (ms *dnsMoveStand) routeID(t *testing.T, name string) string {
	t.Helper()
	var id string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
		id = r.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// renewal is what Traffic path says of domain's certificate renewal, read
// fresh.
func (ms *dnsMoveStand) renewal(t *testing.T, domain string) *dockwellv1.TrafficCertificateRenewal {
	t.Helper()
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	return tp.Msg.GetPath().GetCertificateRenewal()
}

// receiptsAt are the route's records for domain at provider, any state, by
// address.
func (ms *dnsMoveStand) receiptsAt(t *testing.T, domain, provider string) []string {
	t.Helper()
	var out []string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		for i := range rows {
			if r := &rows[i]; r.Name == domain && r.Provider == provider && r.Type == "A" {
				out = append(out, r.Content)
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// Q2: each delete a move's passkey asks for says what undo does, and it does
// it: Finish can't be undone, undoing Cancel starts the move again, undoing a
// dropped server or a removal writes the records again.
func TestDNSMoveDeletesSayWhatUndoDoes(t *testing.T) {
	both := []string{"198.51.100.20", "203.0.113.10"}
	for _, tc := range []struct {
		name string
		kind dockwellv1.HostAccessKind
	}{
		{"Finish", dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_MOVE_DELETE},
		{"Cancel", dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_CANCEL_DELETE},
		{"server dropped", dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_DROP_DELETE},
		{"domain removed", dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_REMOVAL_DELETE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain, name = "undo-delete.example.com", "undo-delete"
			ms.establishMove(t, name, domain)
			var ch *dockwellv1.Change
			switch tc.name {
			case "Finish", "Cancel":
				action := dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL
				if tc.name == "Finish" {
					action = dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH
					ms.delegateToHetzner(domain)
					ms.observeMove(t, domain, "destination")
					ms.advance(time.Minute)
				}
				plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: action}))
				if err != nil {
					t.Fatal(err)
				}
				ch = plan.Msg.GetChange()
			case "server dropped":
				var spec *resourcev1.Route
				if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
					r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
					if err != nil {
						return err
					}
					routes, err := ms.f.server.publisher.Routes(t.Context(), tx)
					spec = routes[r.ID]
					return err
				}); err != nil {
					t.Fatal(err)
				}
				ch = propose(t, ms.person, "Drop a server", &dockwellv1.Edit{
					Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
					Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: spec}},
					Servers:  []string{ms.server},
				})
			case "domain removed":
				ch = propose(t, ms.person, "Remove the domain", &dockwellv1.Edit{
					Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name}, Delete: true,
				})
			}
			if kinds := accessKinds(ch); !slices.Contains(kinds, tc.kind) || slices.Contains(kinds, dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CLOUDFLARE_TAKEOVER) {
				t.Fatalf("the %s passkey asks for %v, want %s", tc.name, kinds, tc.kind)
			}
			done := ms.applyChange(t, ch)
			if done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("%s: %s (%s)", tc.name, done.GetState(), done.GetError())
			}
			undone, err := ms.person.UndoChange(t.Context(), connect.NewRequest(&dockwellv1.UndoChangeRequest{Id: done.GetId()}))
			if tc.name == "Finish" {
				// "Undo can't put it back, but another move can."
				if err == nil {
					t.Fatalf("undoing Finish was planned: %+v", undone.Msg.GetChange().GetSummary())
				}
				return
			}
			if err != nil {
				t.Fatalf("undo %s: %v", tc.name, err)
			}
			if back := ms.applyChange(t, undone.Msg.GetChange()); back.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("undo %s: %s (%s)", tc.name, back.GetState(), back.GetError())
			}
			switch tc.name {
			case "Cancel":
				// "Undo starts the move again and writes it back."
				if view, err := ms.f.server.publisher.MoveStatus(t.Context(), domain, false, false); err != nil || view == nil {
					t.Fatalf("undoing Cancel should start the move again: %+v, %v", view, err)
				}
				var live []string
				for _, r := range ms.hzARecords(domain) {
					live = append(live, r.Value)
				}
				slices.Sort(live)
				if got := ms.receiptsAt(t, domain, "hetzner"); !slices.Equal(got, both) || !slices.Equal(live, both) {
					t.Fatalf("undoing Cancel wrote %v at Hetzner (%v live), want %v", got, live, both)
				}
			case "server dropped", "domain removed":
				// "Adding the server back, or undo, writes it again." "Undo publishes the domain again."
				for _, provider := range []string{"cloudflare", "hetzner"} {
					if got := ms.receiptsAt(t, domain, provider); !slices.Equal(got, both) {
						t.Fatalf("undoing the %s left %v at %s, want %v", tc.name, got, provider, both)
					}
				}
			}
		})
	}
}

// N5: one change that moves a fleet route's publishing to a connection and
// also leaves that connection reaching the project only as every project's
// applies: the route's own plan holds the name with the records it reassigns.
func TestPublishingAndNarrowingInOneChange(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "one-change.example.com", "one-change"
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	apply(t, ms.person, propose(t, ms.person, "Connect a second Cloudflare account", dnsEdit("cloudflare-2", &resourcev1.DnsProvider{
		Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{ms.project},
	})))
	ms.publishFleetRoute(t, name, domain, "cloudflare-2", 8080)
	edits := []*dockwellv1.Edit{
		ms.provider(func(p *resourcev1.DnsProvider) { p.EveryProject, p.Projects = true, nil }),
		{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: domain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server, ms.second},
		},
	}
	res, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Publish and widen", Edits: edits}))
	if err != nil {
		t.Fatalf("one change that publishes and widens to every project was refused: %v", err)
	}
	if got := ms.applyChange(t, res.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply: %s (%s)", got.GetState(), got.GetError())
	}
	if got, wanted := ms.fleetProof(t, domain); !wanted || got != "cloudflare" {
		t.Fatalf("the fleet certificate should be proven through Cloudflare: %q, %v", got, wanted)
	}
}
