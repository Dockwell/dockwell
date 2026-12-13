// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// publishOnOne publishes domain from the stand's first server alone, through
// Cloudflare, the way way says.
func (ms *dnsMoveStand) publishOnOne(t *testing.T, name, domain string, way resourcev1.RouteWay) {
	t.Helper()
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8080,
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: way},
		}}},
		Servers: []string{ms.server},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Publish "+domain, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish %s: %s (%s)", domain, got.GetState(), got.GetError())
	}
}

// moveAction plans a move action for domain and applies it with a passkey.
func (ms *dnsMoveStand) moveAction(t *testing.T, domain string, action dockwellv1.DnsProviderMoveAction, provider string) *dockwellv1.Change {
	t.Helper()
	plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: action, DnsProvider: provider}))
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	got := ms.applyChange(t, plan.Msg.GetChange())
	if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("%s: %s (%s)", action, got.GetState(), got.GetError())
	}
	return got
}

// ADR 0138, section 8, part b: a domain served from one server moves between
// DNS providers through the same phases as a fleet domain, from Cloudflare's
// DNS-only records or its proxy, to Hetzner's DNS-only records, and Traffic
// path shows it.
func TestASingleServerDomainMovesItsDNSProvider(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, way := range []resourcev1.RouteWay{resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, resourcev1.RouteWay_ROUTE_WAY_PROXY} {
			t.Run(way.String(), func(t *testing.T) {
				t.Parallel()
				ms := newDNSMoveStandOn(t, backend)
				const domain, name = "one-server.example.com", "one-server"
				first := ms.addrs[ms.server].String()
				ms.publishOnOne(t, name, domain, way)
				if recs := ms.cf.Records("example.com"); !slices.ContainsFunc(recs, func(r cftest.Record) bool {
					return r.Name == domain && r.Content == first && r.Proxied == (way == resourcev1.RouteWay_ROUTE_WAY_PROXY)
				}) {
					t.Fatalf("Cloudflare doesn't hold %s: %+v", domain, recs)
				}
				ms.answersAt(cftest.DefaultNameservers, domain, first)
				ms.del.SetZoneTTL("example.com", 60)
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
					State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
				})

				ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
				row := ms.evaluate(t, domain)
				if row.Phase != store.DNSMoveDualPublished || row.ToProvider != "hetzner" {
					t.Fatalf("after Start = %+v", row)
				}
				if got := ms.hzARecords(domain); len(got) != 1 || got[0].Value != first {
					t.Fatalf("Hetzner holds %+v, want the one server's address", got)
				}
				tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
				if err != nil {
					t.Fatalf("Traffic path of a single-server domain: %v", err)
				}
				if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DUAL_PUBLISHED ||
					len(mv.GetExpectedNameservers()) == 0 || !mv.GetCanCancel() {
					t.Fatalf("Traffic path's move = %+v", mv)
				}

				// The registrar switches, Hetzner answers, and the quiet period passes.
				ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
					State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
				})
				ms.answersAt(dnsproviders.HetznerDefaultNameservers, domain, first)
				if row = ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
					t.Fatalf("after the switch = %+v", row)
				}
				ms.probedThrough(t, domain, 2*time.Minute)
				ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, "")
				if recs := ms.cf.Records("example.com"); slices.ContainsFunc(recs, func(r cftest.Record) bool { return r.Name == domain }) {
					t.Fatalf("Cloudflare still holds %s after Finish: %+v", domain, recs)
				}
				if got := ms.hzARecords(domain); len(got) != 1 || got[0].Value != first {
					t.Fatalf("after Finish, Hetzner holds %+v", got)
				}
				if row = ms.moveRow(t, domain); row.Phase != store.DNSMoveFinished {
					t.Fatalf("after Finish = %+v", row)
				}
			})
		}
	})
}
