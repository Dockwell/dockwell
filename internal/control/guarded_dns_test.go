// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/desectest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/dotest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/rfc2136test"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/store"
)

func TestGuardedFleetRefusesMovesAndRelease(t *testing.T) {
	ms := newDNSMoveStand(t)
	primary, err := rfc2136test.Start("127.0.0.1:0", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	const domain = "live.example.com"
	ms.seedLiveFleetDomainOnCloudflare(t, "live", domain)
	key := &resourcev1.DnsProviderRfc2136{KeyName: "dockwell", Server: primary.Addr, Secret: rfc2136test.Secret}
	connection := &resourcev1.DnsProvider{Provider: "rfc2136", EveryProject: true, Zones: []string{"example.com"}, Rfc2136: key}
	plan := propose(t, ms.person, "Connect RFC 2136", dnsEdit("primary", connection))
	if strings.Contains(plan.String(), rfc2136test.Secret) {
		t.Fatal("plan contains TSIG secret")
	}
	apply(t, ms.person, plan)
	listed, err := ms.dom.ListDnsProviders(ms.admin, connect.NewRequest(&dockwellv1.ListDnsProvidersRequest{}))
	if err != nil || strings.Contains(listed.Msg.String(), rfc2136test.Secret) {
		t.Fatal("failed to list providers without secrets", err)
	}
	const hz = "hz.example.com"
	ms.publishFleetRoute(t, "hz", hz, "hetzner", 8080)
	const guarded = "direct.example.com"
	ms.publishFleetRoute(t, "direct", guarded, "primary", 8080)
	refuse := func(request *dockwellv1.PlanDnsProviderMoveRequest, want string) {
		t.Helper()
		_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(request))
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "RFC 2136") {
			t.Fatalf("%s: %v", request, err)
		}
	}
	const start = dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START
	refuse(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: start, DnsProvider: "primary"}, "isn't supported")
	refuse(&dockwellv1.PlanDnsProviderMoveRequest{Domain: guarded, Action: start, DnsProvider: "hetzner"}, "isn't supported")
	refuse(&dockwellv1.PlanDnsProviderMoveRequest{Domain: guarded, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE}, "can't be handed over")
	for _, pair := range [][2]string{{domain, "primary"}, {hz, "primary"}, {guarded, "hetzner"}} {
		_, err := ms.dom.PlanFleetDomain(ms.admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{Domain: pair[0], Fleet: true, DnsProvider: pair[1]}))
		if err == nil || !strings.Contains(err.Error(), "isn't supported") || !strings.Contains(err.Error(), "RFC 2136") {
			t.Fatalf("direct switch %v: %v", pair, err)
		}
	}
	if err := ms.f.server.publisher.EntryDNSCheck(t.Context(), guarded); err == nil || !strings.Contains(err.Error(), "cloud entry") {
		t.Fatalf("cloud entry: %v", err)
	}
	const batchID = "batch_guarded"
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.PutDNSMoveBatch(t.Context(), store.DNSMoveBatch{ID: batchID, Zone: "example.com", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "primary", ToProviderKind: "rfc2136", Phase: store.DNSMoveBatchActive, StartedAt: ms.curTime(), UpdatedAt: ms.curTime()})
	}); err != nil {
		t.Fatal(err)
	}
	refuse(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, BatchId: batchID}, "isn't supported")
}

// TestRESTGuardedProvidersEndToEnd connects deSEC and DigitalOcean through a
// plan, publishes a fleet domain at deSEC with its 3600 s floor, says the floor
// and a spent budget on Traffic path, serves no token, and refuses moves,
// release and cloud entries in each provider's own words (ADR 0143).
func TestRESTGuardedProvidersEndToEnd(t *testing.T) {
	desec := desectest.New("desec-token", "example.com")
	desecSrv := httptest.NewServer(desec)
	t.Cleanup(desecSrv.Close)
	do := dotest.New("do-token", "example.net")
	doSrv := httptest.NewServer(do)
	t.Cleanup(doSrv.Close)
	ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
		srv.publisher.Providers.Endpoints = map[string]dnsproviders.Endpoint{
			"desec":        {Base: desecSrv.URL + "/api/v1", Client: desecSrv.Client()},
			"digitalocean": {Base: doSrv.URL + "/v2", Client: doSrv.Client()},
		}
	})
	for _, c := range []struct{ name, kind, token, zone string }{
		{"desec", "desec", "desec-token", "example.com"},
		{"ocean", "digitalocean", "do-token", "example.net"},
	} {
		plan := propose(t, ms.person, "Connect "+c.kind, dnsEdit(c.name, &resourcev1.DnsProvider{Provider: c.kind, EveryProject: true, Zones: []string{c.zone}, ApiToken: c.token}))
		if strings.Contains(plan.String(), c.token) {
			t.Fatalf("%s plan shows its token", c.kind)
		}
		apply(t, ms.person, plan)
	}
	listed, err := ms.dom.ListDnsProviders(ms.admin, connect.NewRequest(&dockwellv1.ListDnsProvidersRequest{}))
	if err != nil || strings.Contains(listed.Msg.String(), "desec-token") || strings.Contains(listed.Msg.String(), "do-token") {
		t.Fatal("providers listed with a token", err)
	}
	const domain = "fleet.example.com"
	ch := ms.proposeFleetRoute(t, "fleet", domain, "desec", 8080)
	if !strings.Contains(ch.String(), "deSEC keeps example.com's records for at least 3600 s, so a server that fails can stay in some visitors' DNS for up to an hour. Ask deSEC to lower the domain's minimum TTL.") {
		t.Fatalf("the plan doesn't say deSEC's TTL floor: %s", ch)
	}
	if !strings.Contains(ch.String(), "hasn't confirmed the token can update A records") {
		t.Fatalf("the plan doesn't note the unproven A write: %s", ch)
	}
	ms.applyFleetRoute(t, ch, domain, "desec")
	// The plan holds each server's record at deSEC's floor until the keeper
	// sees the server serve.
	var rows []store.CloudflareRecord
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error { var e error; rows, e = tx.CloudflareRecordsAll(t.Context()); return e }); err != nil {
		t.Fatal(err)
	}
	held := 0
	for _, r := range rows {
		if r.ProviderKind == "desec" && r.Name == domain {
			held++
			if r.TTL != 3600 {
				t.Fatalf("deSEC's floor wasn't kept: %+v", r)
			}
		}
	}
	if held == 0 {
		t.Fatal("no receipts at deSEC")
	}
	path := func() *dockwellv1.TrafficEntry {
		t.Helper()
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		return tp.Msg.GetPath().GetEntry()
	}
	if e := path(); e.GetTtlFloor() != 3600 || e.GetProviderKind() != "desec" || e.GetBudgetUntil() != nil {
		t.Fatalf("entry: %v", e)
	}
	// Drift's share of the account's day spent: Traffic path says until when.
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.AddDNSQuota(t.Context(), time.Now(), store.QuotaLimit{Scope: "desec:account:unknown", Period: "day:drift", Span: 24 * time.Hour, Max: 800}, 800)
	}); err != nil {
		t.Fatal(err)
	}
	if e := path(); e.GetBudgetUntil() == nil || !e.GetBudgetUntil().AsTime().After(time.Now().Add(20*time.Hour)) {
		t.Fatalf("spent budget: %v", e.GetBudgetUntil())
	}
	refuse := func(request *dockwellv1.PlanDnsProviderMoveRequest, want, words string) {
		t.Helper()
		_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(request))
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), words) {
			t.Fatalf("%s: %v", request, err)
		}
	}
	const start = dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START
	refuse(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: start, DnsProvider: "hetzner"}, "isn't supported", "deSEC")
	refuse(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE}, "can't be handed over", "deSEC")
	_, err = ms.dom.PlanFleetDomain(ms.admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{Domain: domain, Fleet: true, DnsProvider: "hetzner"}))
	if err == nil || !strings.Contains(err.Error(), "isn't supported") || !strings.Contains(err.Error(), "deSEC") {
		t.Fatalf("direct switch: %v", err)
	}
	if err := ms.f.server.publisher.EntryDNSCheck(t.Context(), domain); err == nil || !strings.Contains(err.Error(), "deSEC can't hold a cloud entry") {
		t.Fatalf("cloud entry: %v", err)
	}
	const hz = "hz.example.com"
	ms.publishFleetRoute(t, "hz", hz, "hetzner", 8080)
	refuse(&dockwellv1.PlanDnsProviderMoveRequest{Domain: hz, Action: start, DnsProvider: "ocean"}, "isn't supported", "DigitalOcean")
}

// TestReviewWithdrawal (H3): the keeper names its share before the zone is
// discovered, so a withdrawal goes through on the keeper's reserve while the
// general share is spent, even when the zone list isn't cached.
func TestReviewWithdrawal(t *testing.T) {
	ctx := t.Context()
	desec := desectest.New("test-withdraw", "example.com")
	srv := httptest.NewServer(desec)
	t.Cleanup(srv.Close)
	ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, s *Server) {
		s.publisher.Providers.Endpoints = map[string]dnsproviders.Endpoint{"desec": {Base: srv.URL + "/api/v1", Client: srv.Client()}}
	})
	plan := propose(t, ms.person, "Connect deSEC", dnsEdit("desec", &resourcev1.DnsProvider{Provider: "desec", EveryProject: true, Zones: []string{"example.com"}, ApiToken: "test-withdraw"}))
	apply(t, ms.person, plan)
	row := store.CloudflareRecord{Provider: "desec", ProviderKind: "desec", Zone: "example.com", ZoneID: "example.com", Name: "fleet.example.com", Type: "A", Content: "192.0.2.11", TTL: 3600, RouteID: "rte", Fleet: true, ServerID: "srv", CreatedAt: time.Now(), State: store.CloudflarePublished}
	row.ID = dnsproviders.Receipt(row).Key()
	desec.Put("example.com", "fleet", "A", 3600, row.Content, "192.0.2.12")
	if err := ms.f.store.Update(ctx, func(tx *store.Tx) error {
		if err := tx.PutCloudflareRecord(ctx, row); err != nil {
			return err
		}
		return tx.AddDNSQuota(ctx, time.Now(), store.QuotaLimit{Scope: "desec:account:unknown", Period: "day:other", Span: 24 * time.Hour}, 500)
	}); err != nil {
		t.Fatal(err)
	}
	// Another address for the same API, as after a restart: the zone list
	// isn't cached, so the withdrawal discovers the zone first.
	cold := httptest.NewServer(desec)
	t.Cleanup(cold.Close)
	ms.f.server.publisher.Providers.Endpoints["desec"] = dnsproviders.Endpoint{Base: cold.URL + "/api/v1", Client: cold.Client()}
	if err := ms.f.server.publisher.GuardedBatch(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Withdraw, KeepOne: true}}); err != nil {
		t.Fatalf("the keeper's reserve was untouched, yet the withdrawal failed: %v", err)
	}
	if set, _ := desec.Get("example.com", "fleet", "A"); slices.Contains(set.Records, row.Content) {
		t.Fatalf("still published: %v", set.Records)
	}
}
