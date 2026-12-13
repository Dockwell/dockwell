// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"slices"
	"strings"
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

				start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
					Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
				}))
				if err != nil {
					t.Fatal(err)
				}
				// Decision 1: leaving the proxy is its own review line and passkey.
				proxied := way == resourcev1.RouteWay_ROUTE_WAY_PROXY
				var unproxy []*dockwellv1.HostAccess
				for _, sp := range start.Msg.GetChange().GetPlan().GetServers() {
					for _, st := range sp.GetSteps() {
						for _, a := range st.GetHostAccess() {
							if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_UNPROXY {
								unproxy = append(unproxy, a)
							}
						}
					}
				}
				noted := slices.ContainsFunc(start.Msg.GetChange().GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool { return n.GetReason() == "dns_move_unproxy" })
				if proxied != noted || proxied != (len(unproxy) == 1) ||
					proxied && (unproxy[0].GetDetail() != "A "+first || unproxy[0].GetAddress() != "hetzner" || unproxy[0].GetType() != "hetzner") {
					t.Fatalf("leaving the proxy: note %v, passkeys %v", noted, unproxy)
				}
				if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
				}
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
				if way == resourcev1.RouteWay_ROUTE_WAY_PROXY {
					// A resolver may still hold the proxy's addresses for the
					// proxied record's TTL past the quiet period.
					_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
						Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
					}))
					if err == nil || !strings.Contains(err.Error(), "waiting until") {
						t.Fatalf("Finish within a proxied record's TTL of the quiet period: %v", err)
					}
					ms.probedThrough(t, domain, 5*time.Minute)
				}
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

// Part b: a single-server move cancels while delegation stays on the source,
// removing the destination's record alone; and removing the domain mid-move
// ends the move and takes its records off both providers.
func TestASingleServerMoveCancelsAndGoesWithTheDomain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		first := ms.addrs[ms.server].String()
		start := func(name, domain string) {
			t.Helper()
			ms.publishOnOne(t, name, domain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
			ms.answersAt(cftest.DefaultNameservers, domain, first)
			ms.del.SetZoneTTL("example.com", 60)
			ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
				State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
			})
			ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
			if row := ms.evaluate(t, domain); row.Phase != store.DNSMoveDualPublished {
				t.Fatalf("after Start = %+v", row)
			}
		}
		cfHolds := func(domain string) bool {
			return slices.ContainsFunc(ms.cf.Records("example.com"), func(r cftest.Record) bool { return r.Name == domain && r.Content == first })
		}

		const cancelled = "cancel-one.example.com"
		start("cancel-one", cancelled)
		ms.moveAction(t, cancelled, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, "")
		if got := ms.hzARecords(cancelled); len(got) != 0 || !cfHolds(cancelled) {
			t.Fatalf("after Cancel, Hetzner holds %+v and Cloudflare %v", got, cfHolds(cancelled))
		}
		if row := ms.moveRow(t, cancelled); row.Phase != store.DNSMoveCancelled {
			t.Fatalf("after Cancel = %+v", row)
		}

		const removed = "remove-one.example.com"
		start("remove-one", removed)
		gone := ms.applyChange(t, propose(t, ms.person, "Remove "+removed, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "remove-one"}, Delete: true,
		}))
		if gone.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("remove mid-move: %s (%s)", gone.GetState(), gone.GetError())
		}
		if got := ms.hzARecords(removed); len(got) != 0 || cfHolds(removed) {
			t.Fatalf("after removal, Hetzner holds %+v and Cloudflare %v", got, cfHolds(removed))
		}
		if row := ms.moveRow(t, removed); store.IsActiveDNSMovePhase(row.Phase) {
			t.Fatalf("the removed domain's move is still active: %+v", row)
		}
	})
}

// Part b: a proxied domain that serves plain HTTP isn't moved to DNS-only
// records, which would send visitors to its server without HTTPS; it may move
// to another Cloudflare connection's proxy.
func TestAPlainProxiedDomainKeepsHTTPSThroughAMove(t *testing.T) {
	ms := newDNSMoveStand(t)
	const domain, name = "plain-proxied.example.com", "plain-proxied"
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8080, Tls: "off",
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY},
		}}},
		Servers: []string{ms.server},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Publish "+domain, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish: %s (%s)", got.GetState(), got.GetError())
	}
	_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err == nil || !strings.Contains(err.Error(), "serves plain HTTP at its server") || !strings.Contains(err.Error(), "Turn on HTTPS for "+domain) {
		t.Fatalf("a plain proxied domain moving to DNS-only: %v", err)
	}
}

// Part b: Release DNS management lets a single-server domain's move go, its
// records left at both providers for the operator; one that proves its
// certificate by DNS keeps its provider, as nothing else would renew it.
func TestASingleServerMoveReleasesDNSManagement(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		first := ms.addrs[ms.server].String()
		const domain = "release-one.example.com"
		ms.publishOnOne(t, "release-one", domain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, domain, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		ms.evaluate(t, domain)
		ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE, "")
		if row := ms.moveRow(t, domain); store.IsActiveDNSMovePhase(row.Phase) {
			t.Fatalf("after Release DNS management the move is still active: %+v", row)
		}
		if got := ms.receiptsAt(t, domain, "cloudflare"); len(got) != 0 {
			t.Fatalf("Dockwell still manages %v at Cloudflare", got)
		}
		if !slices.ContainsFunc(ms.cf.Records("example.com"), func(r cftest.Record) bool { return r.Name == domain && r.Content == first }) ||
			len(ms.hzARecords(domain)) != 1 {
			t.Fatalf("the operator's records went: Cloudflare %+v, Hetzner %+v", ms.cf.Records("example.com"), ms.hzARecords(domain))
		}

		const proved = "proved-one.example.com"
		edit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "proved-one"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: proved, Service: "web", Port: 8080, Proof: route.ProofDNS,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+proved, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish %s: %s (%s)", proved, got.GetState(), got.GetError())
		}
		ms.answersAt(cftest.DefaultNameservers, proved, first)
		ms.moveAction(t, proved, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: proved, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
		}))
		if err == nil || !strings.Contains(err.Error(), "proves its certificate through its DNS provider") {
			t.Fatalf("releasing a domain that proves by DNS: %v", err)
		}
	})
}
