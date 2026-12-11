// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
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
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
)

type dnsMoveStand struct {
	*publishStand
	second string
	hz     *hztest.API
	hzSrv  *httptest.Server
	del    *dnsproviders.FakeDelegationReader
	dom    *domains.Handler
	admin  context.Context
	addrs  map[string]netip.Addr
}

func newDNSMoveStand(t *testing.T) *dnsMoveStand {
	t.Helper()
	hz := hztest.New(hetznerDNSToken, "example.com")
	hzSrv := httptest.NewServer(hz)
	t.Cleanup(hzSrv.Close)

	s := newPublishStandOn(t, store.SQLite)
	del := dnsproviders.NewFakeDelegationReader()
	pub := s.f.server.publisher
	pub.Delegation = del
	pub.Providers.Hetzner = func(token string) dnsproviders.API {
		return &dnsproviders.Hetzner{Token: token, Base: hzSrv.URL + "/v1", Client: hzSrv.Client(), PollInterval: time.Millisecond}
	}

	ing := &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}
	s.f.addServerNamed(t, "move-2", func() []resource.Type { return []resource.Type{&route.Driver{Ingress: ing}} }, nil)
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

	addrs := map[string]netip.Addr{
		s.server: netip.MustParseAddr("203.0.113.10"),
		second:   netip.MustParseAddr("198.51.100.20"),
	}
	readServer := pub.Server
	pub.Server = func(ctx context.Context, server string) (publish.Facts, error) {
		f, err := readServer(ctx, server)
		f.Public = []netip.Addr{addrs[server]}
		return f, err
	}
	// Simulate healthy Caddy ingress on our fake servers without dialing public IPs.
	s.f.server.fleetIngress.records.Healthy = func(context.Context, string, string, []string, fleetingress.Family) (bool, bool) {
		return true, true
	}

	// Make fleet servers report their public addresses in TrafficPath too.
	for srvID, ip := range addrs {
		if _, err := s.f.config.Fleet.SetPublicAddress(t.Context(), srvID, ip.String(), false, fleet.Setting{}); err != nil {
			t.Fatal(err)
		}
	}

	ch := changes.New(s.f.engine, nil, s.f.store, nil)
	dom := domains.New(s.f.engine.Kinds(), s.f.store, nil, s.f.config.Fleet, nil)
	dom.DNS = pub.Providers
	dom.Cloudflare = pub
	dom.Changes = ch
	dom.Fleet = s.f.server.fleetIngress.view
	dom.Lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, nil }

	adminCtx := changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
		UserID: "usr_admin",
		Grants: []store.Grant{{ProjectID: store.Install, Role: store.RoleAdmin}},
	}))

	// Connect Hetzner DNS beside Cloudflare (already connected by newPublishStandOn).
	apply(t, s.person, propose(t, s.person, "Connect Hetzner DNS", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, EveryProject: true,
	})))

	return &dnsMoveStand{
		publishStand: s,
		second:       second,
		hz:           hz,
		hzSrv:        hzSrv,
		del:          del,
		dom:          dom,
		admin:        adminCtx,
		addrs:        addrs,
	}
}

func (ms *dnsMoveStand) applyChange(t *testing.T, ch *dockwellv1.Change) *dockwellv1.Change {
	t.Helper()
	w := watch(t, ms.person, ch.GetId())
	if err := ms.applyWithPasskey(t, ch); err != nil {
		t.Fatalf("applyWithPasskey %s: %v", ch.GetSummary(), err)
	}
	return waitWatch(t, w).last()
}

// Seed a live fleet domain on Cloudflare with live published records for both
// servers (simulating that fleet ingress has verified both servers).
func (ms *dnsMoveStand) seedLiveFleetDomainOnCloudflare(t *testing.T, name, domain string) {
	t.Helper()
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain:  domain,
			Service: "web",
			Port:    8080,
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: []string{ms.server, ms.second},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Serve "+domain+" from every server", edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply fleet route: %v (%s)", got.GetState(), got.GetError())
	}
	// Put back any held Cloudflare fleet receipt so both servers are live in Cloudflare.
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
	if recs := ms.cf.Records("example.com"); len(recs) < 2 {
		t.Fatalf("expected 2 live Cloudflare records for %s, got %+v", domain, recs)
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
	now := time.Now()
	ms.f.server.publisher.Now = func() time.Time { return now.Add(20 * time.Second) }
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
	ms := newDNSMoveStand(t)
	const domain = "live.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "live", domain)

	// Delegation currently points at Cloudflare.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: cftest.DefaultNameservers,
	})

	// Direct unstaged overwrite on a fleet route stays refused with dns_provider_move_unsupported.
	_, err := ms.dom.PlanFleetDomain(ms.admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{
		Domain: domain, Fleet: true, DnsProvider: "hetzner",
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodeFailedPrecondition || cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" {
		t.Fatalf("direct fleet overwrite = %v, want dns_provider_move_unsupported", err)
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

	// TrafficPath shows DUAL_PUBLISHED and separates current (Cloudflare) and new (Hetzner) rows.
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

	// Delegation split -> both Cancel and Finish are refused, delegationSplit=true.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone: "example.com", State: dnsproviders.DelegationSplit,
	})
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DUAL_PUBLISHED || !mv.GetDelegationSplit() || mv.GetCanCancel() || mv.GetCanFinish() {
		t.Fatalf("split move state = %+v", mv)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	})); err == nil {
		t.Fatal("Cancel unexpectedly succeeded while delegation was split")
	}

	// Delegation agrees on Hetzner, but only 2 of 3 Hetzner nameservers answer
	// with both server IPs -> DELEGATED (refuses BOTH Cancel and Finish!).
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		Zone:        "example.com",
		State:       dnsproviders.DelegationAgreed,
		Nameservers: dnsproviders.HetznerDefaultNameservers,
	})
	bothIPs := []string{"203.0.113.10", "198.51.100.20"}
	ms.del.SetAuthoritative("helium.ns.hetzner.de", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	ms.del.SetAuthoritative("hydrogen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{"203.0.113.10"}}) // missing second server

	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DELEGATED || mv.GetCanCancel() || mv.GetCanFinish() || !strings.Contains(mv.GetDetail(), "oxygen.ns.hetzner.com") {
		t.Fatalf("delegated move state = %+v, want DELEGATED naming oxygen.ns.hetzner.com", mv)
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

	// Third nameserver catches up -> VERIFIED!
	ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	tp, err = ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED || mv.GetCanCancel() || !mv.GetCanFinish() {
		t.Fatalf("verified move state = %+v, want VERIFIED canFinish=true canCancel=false", mv)
	}

	// Apply-time safety re-check: Plan Finish while VERIFIED, then regress
	// oxygen.ns.hetzner.com BEFORE applying -> ApplyChange MUST refuse without
	// deleting any Cloudflare record!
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
	})
	if err := ms.applyWithPasskey(t, cancel2.Msg.GetChange()); err == nil || !strings.Contains(err.Error(), "already delegates to Hetzner") {
		t.Fatalf("Cancel after mid-flight delegation flip = %v, want refusal naming Hetzner delegation", err)
	}
	_, _ = ms.person.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: cancel2.Msg.GetChange().GetId()}))
	if hzRecs := ms.hzARecords(domain); len(hzRecs) != 2 {
		t.Fatalf("aborted Cancel deleted Hetzner records: %+v", hzRecs)
	}

	// Connect a second Hetzner provider sharing Hetzner's fixed NS (different
	// stand-in zone ID), finish the move onto hetzner, then attempt to move
	// from hetzner to hetzner-2 -> refused with dns_provider_move_unsupported.
	bothIPs := []string{"203.0.113.10", "198.51.100.20"}
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: bothIPs})
	}
	fin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	}))
	if err != nil {
		t.Fatalf("FINISH onto hetzner: %v", err)
	}
	if got := ms.applyChange(t, fin.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply FINISH onto hetzner: %v (%s)", got.GetState(), got.GetError())
	}

	hz2 := hztest.New("hz-second-token-0123456789abcdefghijkl", "other.example.org", "example.com")
	hz2Srv := httptest.NewServer(hz2)
	t.Cleanup(hz2Srv.Close)
	baseHetzner := ms.f.server.publisher.Providers.Hetzner
	ms.f.server.publisher.Providers.Hetzner = func(token string) dnsproviders.API {
		if token == "hz-second-token-0123456789abcdefghijkl" {
			return &dnsproviders.Hetzner{Token: token, Base: hz2Srv.URL + "/v1", Client: hz2Srv.Client(), PollInterval: time.Millisecond}
		}
		return baseHetzner(token)
	}
	apply(t, ms.person, propose(t, ms.person, "Connect second Hetzner project", dnsEdit("hetzner-2", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: "hz-second-token-0123456789abcdefghijkl", EveryProject: true,
	})))
	_, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner-2",
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodeFailedPrecondition || cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" {
		t.Fatalf("same-NS Hetzner-to-Hetzner move = %v, want dns_provider_move_unsupported", err)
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
	ms.seedLiveFleetDomainOnCloudflare(t, "release", domain)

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

	// Revoke Cloudflare's token so the old provider is now unreadable!
	ms.cf.Tokens = map[string]cftest.Token{}

	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: true}))
	if err != nil {
		t.Fatal(err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED || !mv.GetCanFinish() || !mv.GetFromUnreadable() {
		t.Fatalf("unreadable source move state = %+v, want VERIFIED canFinish=true fromUnreadable=true", mv)
	}

	// Normal Finish without release_without_delete fails with a helpful fix.
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
	})); err == nil || !strings.Contains(err.Error(), "release old records") {
		t.Fatalf("normal Finish with unreadable source = %v, want fix mentioning release old records", err)
	}

	// Finish with release_without_delete requires admin passkey (AccessCloudflareTakeover)
	// and succeeds without calling Cloudflare!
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
}
