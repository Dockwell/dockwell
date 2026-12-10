// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/control/domains"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/control/provision"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	hetznerDNSToken = "hz-dns-token-s3cret-0123456789abcdefghij"
	hetznerROToken  = "hz-ro-token-s3cret-0123456789abcdefghijk"
)

type fakeCloudProvider struct {
	provision.Provider
	validToken string
}

func (f fakeCloudProvider) Check(_ context.Context) error { return nil }

// An admin connects Hetzner DNS with a standalone Read & Write token, sees a
// read-only token refused with its fix, and can also connect Hetzner DNS by
// reusing the connected Hetzner Cloud token (blocking Cloud disconnect while
// DNS depends on it).
func TestAnAdminConnectsHetznerDNSAndReusesCloudToken(t *testing.T) {
	t.Parallel()
	hz := hztest.New(hetznerDNSToken, "example.com", "example.org")
	hz.Tokens[hetznerROToken] = hztest.Token{Write: false}
	hzSrv := httptest.NewServer(hz)
	t.Cleanup(hzSrv.Close)

	f := startFreshFullConfig(t, store.SQLite, func(cfg *Config) {
		cfg.HetznerDNSAPI = func(token string) dnsproviders.API {
			return &dnsproviders.Hetzner{Token: token, Base: hzSrv.URL + "/v1", Client: hzSrv.Client(), PollInterval: time.Millisecond}
		}
		cfg.HetznerAPI = func(token string) provision.Provider {
			return fakeCloudProvider{validToken: token}
		}
	})
	b := signedIn(t, f)
	c := changeClient(b, b.origin)
	dc := dockwellv1connect.NewDomainServiceClient(b, b.origin, connect.WithProtoJSON())

	// Read-only Hetzner token is refused with a fix and CAPABILITY_DNS = LACKS.
	ro, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider: "hetzner", ApiToken: hetznerROToken, Zones: []string{"example.com"},
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider read-only: %v", err)
	}
	if ro.Msg.GetState() != dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_CANT_WRITE {
		t.Fatalf("read-only state = %v, want CANT_WRITE", ro.Msg.GetState())
	}
	if len(ro.Msg.GetZones()) != 1 || !strings.Contains(ro.Msg.GetZones()[0].GetDetail(), "Read & Write") {
		t.Fatalf("read-only zone detail = %+v", ro.Msg.GetZones())
	}
	hasLacksDNS := false
	for _, cap := range ro.Msg.GetCapabilities() {
		if cap.GetCapability() == dockwellv1.Capability_CAPABILITY_DNS &&
			cap.GetState() == dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS &&
			strings.Contains(cap.GetFixUrl(), "console.hetzner.cloud") {
			hasLacksDNS = true
		}
		if cap.GetCapability() == dockwellv1.Capability_CAPABILITY_TUNNELS ||
			cap.GetCapability() == dockwellv1.Capability_CAPABILITY_ZONE_SETTINGS {
			t.Fatalf("Hetzner reported Cloudflare-only capability: %+v", cap)
		}
	}
	if !hasLacksDNS {
		t.Fatalf("expected CAPABILITY_DNS LACKS with Hetzner Console fix URL, got %+v", ro.Msg.GetCapabilities())
	}

	// Connect Hetzner Cloud project first, then check & save Hetzner DNS reusing its token.
	applyReviewed := func(ch *dockwellv1.Change) {
		t.Helper()
		fp := ch.GetPlan().GetFingerprint()
		req := &dockwellv1.ApplyChangeRequest{
			Id: ch.GetId(), Fingerprint: fp,
			Proof: stepUpFor(t, b, dockwellv1.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE, ch.GetId()+":"+fp),
		}
		if _, err := c.ApplyChange(t.Context(), connect.NewRequest(req)); err != nil {
			t.Fatalf("ApplyChange %s: %v", ch.GetSummary(), err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			got, err := c.GetChange(t.Context(), connect.NewRequest(&dockwellv1.GetChangeRequest{Id: ch.GetId()}))
			if err != nil {
				t.Fatalf("GetChange %s: %v", ch.GetSummary(), err)
			}
			switch got.Msg.GetChange().GetState() {
			case dockwellv1.ChangeState_CHANGE_STATE_APPLIED:
				return
			case dockwellv1.ChangeState_CHANGE_STATE_APPLYING:
				if time.Now().After(deadline) {
					t.Fatalf("ApplyChange %s still applying", ch.GetSummary())
				}
				time.Sleep(10 * time.Millisecond)
			default:
				t.Fatalf("ApplyChange %s state = %v (%s)", ch.GetSummary(), got.Msg.GetChange().GetState(), got.Msg.GetChange().GetError())
			}
		}
	}
	cloudPlan, err := c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{ApiToken: hetznerDNSToken}))
	if err != nil {
		t.Fatalf("PlanHetznerProject connect: %v", err)
	}
	applyReviewed(cloudPlan.Msg.GetChange())

	// C11: Plan a read-only Hetzner Cloud token rotation BEFORE any linked DNS
	// provider exists. Planning succeeds now, but after Hetzner DNS links to the
	// Cloud project, applying this stale rotation plan MUST fail revalidation.
	staleRot, err := c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{ApiToken: hetznerROToken}))
	if err != nil {
		t.Fatalf("PlanHetznerProject before DNS link: %v", err)
	}

	reusedCheck, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider: "hetzner", UseCloudProject: true, Zones: []string{"example.com"},
	}))
	if err != nil || reusedCheck.Msg.GetState() != dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_WRITES {
		t.Fatalf("CheckDnsProvider(use_cloud_project) = %+v, %v", reusedCheck, err)
	}
	if left := hz.RRSets("example.com"); len(left) != 0 {
		t.Fatalf("probe left records behind: %+v", left)
	}

	planned := propose(t, c, "Use Hetzner DNS", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, UseCloudProject: true, EveryProject: true,
	}))
	done := apply(t, c, planned)
	for _, text := range []string{protojson.Format(planned), protojson.Format(done)} {
		if strings.Contains(text, hetznerDNSToken) {
			t.Errorf("change leaked Hetzner token: %s", text)
		}
	}

	// Applying the stale read-only rotation plan after linking Hetzner DNS must
	// fail commit revalidation and leave the writable Cloud token active (C11).
	staleCh := staleRot.Msg.GetChange()
	staleFP := staleCh.GetPlan().GetFingerprint()
	if _, err := c.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id: staleCh.GetId(), Fingerprint: staleFP,
		Proof: stepUpFor(t, b, dockwellv1.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE, staleCh.GetId()+":"+staleFP),
	})); err == nil {
		t.Fatalf("expected stale read-only Cloud rotation plan to be refused at apply after linking Hetzner DNS")
	}
	stillWrites, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Name: "hetzner", Zones: []string{"example.com"},
	}))
	if err != nil || stillWrites.Msg.GetState() != dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_WRITES {
		t.Fatalf("Hetzner DNS after refused stale rotation = %+v, %v; want WRITES", stillWrites, err)
	}

	// ListDnsProviders reports provider="hetzner" and use_cloud_project=true without leaking the token.
	list, err := dc.ListDnsProviders(t.Context(), connect.NewRequest(&dockwellv1.ListDnsProvidersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if ps := list.Msg.GetProviders(); len(ps) != 1 || ps[0].GetProvider() != "hetzner" || !ps[0].GetUseCloudProject() || !slices.Equal(ps[0].GetZones(), []string{"example.com"}) {
		t.Fatalf("ListDnsProviders = %+v", ps)
	}

	// Disconnecting Hetzner Cloud while Hetzner DNS uses its token is refused with a clear fix.
	_, err = c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{Disconnect: true}))
	if err == nil || !strings.Contains(err.Error(), "Hetzner DNS") {
		t.Fatalf("expected Hetzner Cloud disconnect to be refused while DNS uses its token, got %v", err)
	}

	// M3: Rotating Hetzner Cloud to a read-only token is refused before breaking
	// dependent Hetzner DNS zones that reuse the Cloud connection.
	_, err = c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{ApiToken: hetznerROToken}))
	if err == nil || !strings.Contains(err.Error(), "example.com") {
		t.Fatalf("expected Cloud rotation to read-only token to be refused for dependent DNS zones, got %v", err)
	}

	// M3: Turning off use_cloud_project with an empty standalone token is refused.
	_, err = c.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Turn off reuse without token",
		Edits: []*dockwellv1.Edit{dnsEdit("hetzner", &resourcev1.DnsProvider{
			Provider: "hetzner", Zones: []string{"example.com"}, UseCloudProject: false, EveryProject: true,
		})},
	}))
	if err == nil || !strings.Contains(err.Error(), "standalone API token") {
		t.Fatalf("expected turning off use_cloud_project with empty token to be refused, got %v", err)
	}

	// M6: Hetzner maintenance/quota 403 does NOT falsely report CAPABILITY_DNS = LACKS.
	hz.Maintenance = func(asked string) bool { return strings.Contains(asked, "add_records") }
	maint, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider: "hetzner", ApiToken: hetznerDNSToken, Zones: []string{"example.com"},
	}))
	hz.Maintenance = nil
	if err != nil {
		t.Fatalf("CheckDnsProvider during maintenance: %v", err)
	}
	for _, cap := range maint.Msg.GetCapabilities() {
		if cap.GetCapability() == dockwellv1.Capability_CAPABILITY_DNS && cap.GetState() == dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS {
			t.Fatalf("maintenance falsely marked CAPABILITY_DNS as LACKS: %+v", cap)
		}
	}

	// Switch Hetzner DNS to its own standalone token, then disconnecting Hetzner Cloud succeeds.
	apply(t, c, propose(t, c, "Give Hetzner DNS its own token", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, EveryProject: true,
	})))
	discPlan, err := c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{Disconnect: true}))
	if err != nil {
		t.Fatalf("PlanHetznerProject disconnect after switching DNS token: %v", err)
	}
	applyReviewed(discPlan.Msg.GetChange())

	// Saved Hetzner DNS provider still checks cleanly with its own token.
	after, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Name: "hetzner", Zones: []string{"example.com"},
	}))
	if err != nil || after.Msg.GetState() != dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_WRITES {
		t.Fatalf("saved Hetzner DNS check after Cloud disconnect = %+v, %v", after, err)
	}
}

// M2 + H5: PlanFleetDomain auto-selects a single eligible DNS provider on an
// unpublished route, refuses on a tie between two overlapping providers when
// dns_provider is omitted, and performs a deliberate provider cutover when an
// explicit dns_provider differs from an already-published route's publisher.
func TestPlanFleetDomainAutoPickTieAndProviderCutover(t *testing.T) {
	t.Parallel()
	hz := hztest.New(hetznerDNSToken, "example.com")
	hzSrv := httptest.NewServer(hz)
	t.Cleanup(hzSrv.Close)

	s := newPublishStandOn(t, store.SQLite)
	s.f.server.publisher.Providers.Hetzner = func(token string) dnsproviders.API {
		return &dnsproviders.Hetzner{Token: token, Base: hzSrv.URL + "/v1", Client: hzSrv.Client(), PollInterval: time.Millisecond}
	}
	ing := &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}
	s.f.addServerNamed(t, "hz-2", func() []resource.Type { return []resource.Type{&route.Driver{Ingress: ing}} }, nil)
	var second string
	deadline := time.Now().Add(10 * time.Second)
	for second == "" && time.Now().Before(deadline) {
		_ = s.f.store.View(t.Context(), func(tx *store.Tx) error {
			servers, err := tx.ListServers(t.Context())
			for _, srv := range servers {
				if srv.Name == "hz-2" {
					second = srv.ID
				}
			}
			return err
		})
	}
	if second == "" {
		t.Fatal("hz-2 never joined")
	}
	addresses := map[string]netip.Addr{s.server: netip.MustParseAddr("203.0.113.10"), second: netip.MustParseAddr("198.51.100.20")}
	pub := s.f.server.publisher
	read := pub.Server
	pub.Server = func(ctx context.Context, server string) (publish.Facts, error) {
		f, err := read(ctx, server)
		f.Public = []netip.Addr{addresses[server]}
		return f, err
	}
	ch := changes.New(s.f.engine, nil, s.f.store, nil)
	dom := domains.New(s.f.engine.Kinds(), s.f.store, nil, nil, nil)
	dom.DNS = s.f.server.publisher.Providers
	dom.Cloudflare = s.f.server.publisher
	dom.Changes = ch
	dom.Fleet = s.f.server.fleetIngress.view
	adminCtx := changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
		UserID: "usr_admin",
		Grants: []store.Grant{{ProjectID: store.Install, Role: store.RoleAdmin}},
	}))

	// Create an unpublished route for fleet.example.com.
	routeEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: "fleet"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: "fleet.example.com", Service: "web", Port: 8080,
		}}},
		Servers: []string{s.server},
	}
	apply(t, s.person, propose(t, s.person, "Add fleet.example.com", routeEdit))

	// M2 (single provider): Only Cloudflare is connected right now -> PlanFleetDomain
	// without dns_provider automatically picks Cloudflare (not manual DNS).
	autoPlan, err := dom.PlanFleetDomain(adminCtx, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{
		Domain: "fleet.example.com", Fleet: true,
	}))
	if err != nil {
		t.Fatalf("PlanFleetDomain single provider auto-pick: %v", err)
	}
	var autoStep *dockwellv1.ProviderStep
	for _, st := range providerSteps(autoPlan.Msg.GetChange()) {
		if st.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_CREATE_RECORD {
			autoStep = st
		}
	}
	if autoStep == nil || autoStep.GetProvider() != "cloudflare" || autoStep.GetProviderKind() != "cloudflare" {
		t.Fatalf("auto-pick PlanFleetDomain steps = %+v, want cloudflare create record", providerSteps(autoPlan.Msg.GetChange()))
	}
	_, _ = s.person.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: autoPlan.Msg.GetChange().GetId()}))

	// Connect Hetzner DNS for the same example.com zone -> now two providers tie!
	apply(t, s.person, propose(t, s.person, "Connect Hetzner DNS", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, EveryProject: true,
	})))

	// M2 (tie): PlanFleetDomain without dns_provider MUST refuse asking for a choice.
	_, err = dom.PlanFleetDomain(adminCtx, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{
		Domain: "fleet.example.com", Fleet: true,
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "dns_provider") {
		t.Fatalf("PlanFleetDomain on overlapping tie = %v, want InvalidArgument mentioning dns_provider", err)
	}

	// Publish the route on Cloudflare first so it is already managed by Cloudflare.
	pubEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: "fleet"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain:  "fleet.example.com",
			Service: "web",
			Port:    8080,
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: []string{s.server},
	}
	pubCh := propose(t, s.person, "Publish fleet.example.com on Cloudflare", pubEdit)
	w := watch(t, s.person, pubCh.GetId())
	if err := s.applyWithPasskey(t, pubCh); err != nil {
		t.Fatal(err)
	}
	if got := waitWatch(t, w).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply cloudflare route = %v (%s)", got.GetState(), got.GetError())
	}

	// H5 + C1: Now call PlanFleetDomain on the ALREADY-PUBLISHED route with dns_provider="hetzner".
	// It MUST cut over to Hetzner make-before-break: plan creating the Hetzner fleet record
	// while keeping the live Cloudflare record until Hetzner is confirmed live.
	hzCutover, err := dom.PlanFleetDomain(adminCtx, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{
		Domain: "fleet.example.com", Fleet: true, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("PlanFleetDomain cutover to hetzner: %v", err)
	}
	var createsHZ, deletesCF bool
	for _, st := range providerSteps(hzCutover.Msg.GetChange()) {
		if st.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_CREATE_RECORD && st.GetProvider() == "hetzner" && st.GetProviderKind() == "hetzner" {
			createsHZ = true
		}
		if st.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_DELETE_RECORD && st.GetProvider() == "cloudflare" {
			deletesCF = true
		}
	}
	if !createsHZ || deletesCF {
		t.Fatalf("PlanFleetDomain cutover steps = %+v, want create on hetzner and NO eager delete on cloudflare (C1 make-before-break)", providerSteps(hzCutover.Msg.GetChange()))
	}
	// Make-before-break: the live Cloudflare record remains published until the
	// fleet keeper publishes and confirms Hetzner live (exercised end-to-end in
	// internal/control/publish TestLiveFleetProviderCutoverIsMakeBeforeBreakWithResumableCleanupAndBackupRestore).
	if cfRecs := s.cf.Records("example.com"); len(cfRecs) == 0 {
		t.Fatalf("Cloudflare live record was eagerly deleted during make-before-break cutover!")
	}
}
