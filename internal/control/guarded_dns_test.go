// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"strings"
	"testing"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/rfc2136test"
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
