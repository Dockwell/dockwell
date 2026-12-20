// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// reportCert records server's latest certificate state for domain on the stand's
// fake agent hub so C5 certificate readiness checks see realistic agent reports.
func (ms *dnsMoveStand) reportCert(server, domain string, state dockwellv1.CertificateState, custom bool) {
	ms.f.config.Agents.Report(server, []*dockwellv1.DomainStatus{{
		Domain:      domain,
		Certificate: &dockwellv1.Certificate{State: state, Custom: custom},
	}}, nil)
}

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
	if way == resourcev1.RouteWay_ROUTE_WAY_PROXY {
		ms.reportCert(ms.server, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED, false)
	}
}

// moveAction plans a move action for domain and applies it with a passkey.
func (ms *dnsMoveStand) moveAction(t *testing.T, domain string, action dockwellv1.DnsProviderMoveAction, provider string) {
	t.Helper()
	plan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{Domain: domain, Action: action, DnsProvider: provider}))
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	if got := ms.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("%s: %s (%s)", action, got.GetState(), got.GetError())
	}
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
	if err == nil || !strings.Contains(err.Error(), "serves plain HTTP at its server") || !strings.Contains(err.Error(), "Turn on HTTPS for "+domain) ||
		!strings.Contains(err.Error(), "another Cloudflare connection and keep the proxy") {
		t.Fatalf("a plain proxied domain moving to DNS-only: %v", err)
	}
}

func selfSignedCertPEM(t *testing.T, domain string) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

// B1 & B2: leaving Cloudflare's proxy is refused when no serving server has a
// public IPv4 address (IPv6-only origin), or when the domain uses a custom
// certificate browsers don't trust (until cleared to an automatic certificate).
func TestAProxiedMoveRefusesIPv6OnlyAndUntrustedCustomCert(t *testing.T) {
	t.Parallel()
	t.Run("ipv6_only_single_and_fleet", func(t *testing.T) {
		t.Parallel()
		ms := newDNSMoveStand(t)
		ms.setupMu.Lock()
		ms.addrs[ms.server] = netip.MustParseAddr("2001:db8::10")
		ms.addrs[ms.second] = netip.MustParseAddr("2001:db8::20")
		ms.setupMu.Unlock()

		const singleDomain = "v6-one.example.com"
		ms.publishOnOne(t, "v6-one", singleDomain, resourcev1.RouteWay_ROUTE_WAY_PROXY)
		_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: singleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if err == nil || !strings.Contains(err.Error(), "has no public IPv4 address at its server") ||
			!strings.Contains(err.Error(), "another Cloudflare connection and keep the proxy") {
			t.Fatalf("IPv6-only single-server unproxy = %v, want IPv4 refusal", err)
		}

		const fleetDomain = "v6-fleet.example.com"
		fleetEdit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "v6-fleet"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: fleetDomain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY},
			}}},
			Servers: []string{ms.server, ms.second},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+fleetDomain, fleetEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish fleet v6: %s (%s)", got.GetState(), got.GetError())
		}
		_, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if err == nil || !strings.Contains(err.Error(), "has no public IPv4 address on any serving server") {
			t.Fatalf("IPv6-only fleet unproxy = %v, want IPv4 refusal", err)
		}
	})

	t.Run("untrusted_custom_cert", func(t *testing.T) {
		t.Parallel()
		ms := newDNSMoveStand(t)
		const domain, name = "origin-ca.example.com", "origin-ca"
		certPEM, keyPEM := selfSignedCertPEM(t, domain)
		edit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain:     domain,
				Service:    "web",
				Port:       8080,
				CustomCert: &resourcev1.RouteCustomCert{CertPem: certPEM, KeyPem: keyPEM},
				Publish:    &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY},
			}}},
			Servers: []string{ms.server},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+domain, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish custom cert: %s (%s)", got.GetState(), got.GetError())
		}
		ms.reportCert(ms.server, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED, true)

		_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		var cerr *connect.Error
		if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_untrusted_cert" ||
			!strings.Contains(err.Error(), "isn't trusted by browsers") ||
			!strings.Contains(err.Error(), "Remove the custom certificate so Dockwell gets one") {
			t.Fatalf("Start with untrusted custom cert = %v, want dns_move_untrusted_cert refusal", err)
		}

		// Clearing the custom certificate as a reviewed step leaves Start
		// waiting until the server reports an issued automatic certificate (C5).
		cleared, err := ms.dom.SetCustomCertificate(ms.admin, connect.NewRequest(&dockwellv1.SetCustomCertificateRequest{
			Domain: domain, Clear: true,
		}))
		if err != nil {
			t.Fatalf("SetCustomCertificate(clear): %v", err)
		}
		if got := ms.applyChange(t, cleared.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply clear custom cert: %s (%s)", got.GetState(), got.GetError())
		}
		// Still reporting the old custom cert: Start waits.
		_, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_cert_not_ready" ||
			!strings.Contains(err.Error(), "isn't issued yet") {
			t.Fatalf("Start right after clear (custom still reported) = %v, want dns_move_cert_not_ready", err)
		}
		// Automatic certificate pending: Start still waits.
		ms.reportCert(ms.server, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_PENDING, false)
		_, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_cert_not_ready" ||
			cerr.Meta().Get("Dockwell-Cert-Failed") != "" {
			t.Fatalf("Start while automatic cert pending = %v, want dns_move_cert_not_ready (pending)", err)
		}
		// Automatic certificate failed: Start refuses with failed metadata.
		ms.reportCert(ms.server, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_FAILED, false)
		_, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_cert_not_ready" ||
			cerr.Meta().Get("Dockwell-Cert-Failed") != "true" ||
			!strings.Contains(err.Error(), "failed to issue") {
			t.Fatalf("Start while automatic cert failed = %v, want dns_move_cert_not_ready (failed)", err)
		}
		// Once the automatic certificate is issued, Start succeeds.
		ms.reportCert(ms.server, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED, false)
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatalf("Start after automatic cert issued: %v", err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply Start after clearing custom cert: %s (%s)", got.GetState(), got.GetError())
		}
	})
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
		if err == nil || !strings.Contains(err.Error(), "proves its certificate through its DNS provider") ||
			!strings.Contains(err.Error(), "or set its proof to HTTP first") {
			t.Fatalf("releasing a domain that proves by DNS: %v", err)
		}

		// B4: automatic proof that resolved to DNS (certificates.proofs) is
		// also refused on Release until set to HTTP (or finished/cancelled).
		const autoProved = "auto-dns.example.com"
		ms.publishOnOne(t, "auto-dns", autoProved, resourcev1.RouteWay_ROUTE_WAY_PROXY)
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return revision.KeepProofs(t.Context(), tx, map[string]string{ms.env + "/auto-dns": route.ProofDNS})
		}); err != nil {
			t.Fatal(err)
		}
		ms.answersAt(cftest.DefaultNameservers, autoProved, first)
		ms.moveAction(t, autoProved, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		_, err = ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: autoProved, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
		}))
		if err == nil || !strings.Contains(err.Error(), "proves its certificate through its DNS provider") ||
			!strings.Contains(err.Error(), "or set its proof to HTTP first") {
			t.Fatalf("releasing an auto-DNS-proven domain: %v", err)
		}

		// B11: re-publishing a released single-server domain takes back the
		// released record with a DNS_TAKE_BACK passkey and clears
		// dns_released_records.
		reconnect := propose(t, ms.person, "Reconnect "+domain, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "release-one"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: domain, Service: "web", Port: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		})
		hasTakeBack := false
		for _, sp := range reconnect.GetPlan().GetServers() {
			for _, st := range sp.GetSteps() {
				for _, a := range st.GetHostAccess() {
					if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_TAKE_BACK {
						hasTakeBack = true
					}
				}
			}
		}
		if !hasTakeBack {
			t.Fatalf("reconnecting released single-server domain lacked DNS_TAKE_BACK passkey: %+v", reconnect.GetPlan())
		}
		if got := ms.applyChange(t, reconnect); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply reconnect: %s (%s)", got.GetState(), got.GetError())
		}
		var releasedLeft []store.ReleasedDNSRecord
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, "release-one")
			if err != nil {
				return err
			}
			releasedLeft, err = tx.ReleasedDNSRecordsOf(t.Context(), r.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(releasedLeft, func(r store.ReleasedDNSRecord) bool { return r.Provider == "cloudflare" }) {
			t.Fatalf("cloudflare released record still tracked after take-back: %+v", releasedLeft)
		}

		// B11: moving a released single-server route to another server warns
		// that the departing server's released address may still be published.
		const depart = "depart-one.example.com"
		departEdit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "depart-one"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: depart, HostPort: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+depart, departEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish %s: %s (%s)", depart, got.GetState(), got.GetError())
		}
		ms.answersAt(cftest.DefaultNameservers, depart, first)
		ms.moveAction(t, depart, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		ms.evaluate(t, depart)
		ms.moveAction(t, depart, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE, "")
		moveServer := propose(t, ms.person, "Move "+depart+" to second server", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "depart-one"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: depart, HostPort: 8080,
				Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT},
			}}},
			Servers: []string{ms.second},
		})
		hasStayStep := false
		for _, sp := range moveServer.GetPlan().GetServers() {
			for _, st := range sp.GetSteps() {
				if st.GetProvider().GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_DNS_ADDRESS_STAYS {
					hasStayStep = true
				}
			}
		}
		if !hasStayStep {
			t.Fatalf("moving a released single-server route to another server lacked PROVIDER_ACTION_DNS_ADDRESS_STAYS: %+v", moveServer.GetPlan())
		}
	})
}

// B3: a single-server move adopts matching pre-existing records at the
// destination (for example after a zone import scan), returns structured
// dns_move_destination_conflict for stale records, lets go of imported records
// on Cancel, and retains them on Finish. Works for both OWN_HTTPS and PROXY.
func TestASingleServerMoveAdoptsMatchingAndReplacesConflicts(t *testing.T) {
	for _, way := range []resourcev1.RouteWay{resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, resourcev1.RouteWay_ROUTE_WAY_PROXY} {
		t.Run(way.String(), func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			const domain, name = "single-import.example.com", "single-import"
			first := ms.addrs[ms.server].String()
			ms.publishOnOne(t, name, domain, way)
			ms.answersAt(cftest.DefaultNameservers, domain, first)
			ms.del.SetZoneTTL("example.com", 60)
			ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
				State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
			})

			// Seed Hetzner with one matching imported A record (TTL 300) AND one stale A record.
			ms.hz.AddRecord("example.com", "single-import", "A", first, "", 300)
			ms.hz.AddRecord("example.com", "single-import", "A", "198.51.100.99", "old-host", 300)

			// Start without takes_over fails with structured dns_move_destination_conflict
			// listing ONLY the stale record (not the matching import).
			_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
			}))
			var cerr *connect.Error
			if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_destination_conflict" {
				t.Fatalf("Start with conflict = %v, want dns_move_destination_conflict", err)
			}
			var conflicts []struct {
				ID      string `json:"id"`
				Content string `json:"content"`
			}
			if jerr := json.Unmarshal([]byte(cerr.Meta().Get("Dockwell-Conflict-Records")), &conflicts); jerr != nil {
				t.Fatalf("unmarshal Dockwell-Conflict-Records: %v", jerr)
			}
			if len(conflicts) != 1 || conflicts[0].Content != "198.51.100.99" || conflicts[0].ID == "" {
				t.Fatalf("conflict records = %+v, want only 198.51.100.99", conflicts)
			}

			// Retry Start with takes_over for the stale record: adopts matching
			// import (keeping its 300 s TTL) and removes the stale conflict.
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
				t.Fatal("Start with take-on + takeover must ask admin passkey")
			}
			if way == resourcev1.RouteWay_ROUTE_WAY_PROXY {
				hasUnproxy := slices.ContainsFunc(startResp.Msg.GetChange().GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
					return n.GetReason() == "dns_move_unproxy"
				})
				if !hasUnproxy {
					t.Fatalf("PROXY Start with take-on lacked dns_move_unproxy note")
				}
			}
			if got := ms.applyChange(t, startResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("apply Start: %s (%s)", got.GetState(), got.GetError())
			}
			hzRecs := ms.hzARecords(domain)
			if len(hzRecs) != 1 || hzRecs[0].Value != first {
				t.Fatalf("Hetzner A records after Start = %+v, want [%s]", hzRecs, first)
			}

			// Cancel lets go of the imported record without deleting it and
			// keeps its original 300 s TTL intact.
			ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, "")
			hzAfterCancel := ms.hzARecords(domain)
			if len(hzAfterCancel) != 1 || hzAfterCancel[0].Value != first {
				t.Fatalf("Hetzner A records after Cancel = %+v, want [%s]", hzAfterCancel, first)
			}
			for _, rr := range ms.hz.RRSets("example.com") {
				if rr.Name == "single-import" && rr.Type == "A" && rr.TTL != 300 {
					t.Fatalf("Cancel left imported RRSet at TTL %d, want original 300", rr.TTL)
				}
			}

			// Start again with only the matching imported record, verify, and
			// Finish: the imported record is retained as managed.
			ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
			ms.evaluate(t, domain)
			ms.answersAt(dnsproviders.HetznerDefaultNameservers, domain, first)
			ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
				State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
			})
			ms.observeMove(t, domain, "destination")
			ms.probedThrough(t, domain, 7*time.Minute)
			ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, "")
			if got := ms.hzARecords(domain); len(got) != 1 || got[0].Value != first || got[0].Comment == "" {
				t.Fatalf("after Finish retaining single-server import, Hetzner holds %+v, want managed %s", got, first)
			}
		})
	}
}

// B5: cancelling a move whose destination is Cloudflare's proxy waits out the
// proxied record's 300 s TTL past CancelQuietSeconds once delegation ever
// reached Cloudflare.
func TestACancelFromProxiedDestinationWaitsOutProxiedTTL(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "cancel-proxied.example.com", "cancel-proxied"
	first := ms.addrs[ms.server].String()
	// Publish on Hetzner DNS-only first.
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8080,
			Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: []string{ms.server},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Publish "+domain, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish on hetzner: %s (%s)", got.GetState(), got.GetError())
	}
	ms.answersAt(dnsproviders.HetznerDefaultNameservers, domain, first)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
	})

	// Start moving to Cloudflare proxied.
	startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
		DnsProvider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY,
	}))
	if err != nil {
		t.Fatalf("Start to Cloudflare proxied: %v", err)
	}
	if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Start: %s (%s)", got.GetState(), got.GetError())
	}
	ms.evaluate(t, domain)

	// Delegation moves to Cloudflare, then switches back to Hetzner.
	ms.answersAt(cftest.DefaultNameservers, domain, first)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})
	ms.observeMove(t, domain, "destination")
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
	})
	ms.observeMove(t, domain, "source")

	// Past CancelQuietSeconds (60 s), still inside 60 s + 300 s proxied TTL: Cancel refused.
	ms.probedThrough(t, domain, 2*time.Minute)
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatalf("GetTrafficPath during proxied cancel wait: %v", err)
	}
	if mv := tp.Msg.GetPath().GetDnsMove(); mv.GetCanCancel() || mv.GetCancelBlockedCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT {
		t.Fatalf("during proxied cancel wait: canCancel=%v blocked=%v", mv.GetCanCancel(), mv.GetCancelBlockedCode())
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	})); err == nil || !strings.Contains(err.Error(), "until ") {
		t.Fatalf("Cancel within proxied TTL = %v, want quiet-wait refusal", err)
	}

	// Past 60 s + 300 s: Cancel succeeds and removes Cloudflare's proxied record.
	ms.probedThrough(t, domain, 5*time.Minute)
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, "")
	if recs := ms.cf.Records("example.com"); slices.ContainsFunc(recs, func(r cftest.Record) bool { return r.Name == domain }) {
		t.Fatalf("Cloudflare still holds %s after Cancel: %+v", domain, recs)
	}
}

// B6 & B7: an interrupted Release of a single-server domain (stored FRONT route
// with an active move row) still opens GetTrafficPath, appears in
// ListTrafficPaths with one_server=true, and retries Release through
// PlanDnsProviderMove.
func TestAnInterruptedSingleServerReleaseOpensTrafficPathAndRetries(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "stuck-release.example.com", "stuck-release"
	first := ms.addrs[ms.server].String()
	ms.publishOnOne(t, name, domain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.answersAt(cftest.DefaultNameservers, domain, first)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
	row := ms.evaluate(t, domain)

	// ListTrafficPaths includes a single-server domain with an active move (B7).
	listed, err := ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
	if err != nil {
		t.Fatalf("ListTrafficPaths during active single-server move: %v", err)
	}
	if !slices.ContainsFunc(listed.Msg.GetPaths(), func(p *dockwellv1.TrafficPath) bool {
		return p.GetDomain() == domain && p.GetOneServer() && p.GetDnsMove() != nil
	}) {
		t.Fatalf("ListTrafficPaths missing active single-server move %s: %+v", domain, listed.Msg.GetPaths())
	}

	// Simulate Release committing the route as FRONT before detaching receipts:
	// apply Release normally, then restore the move row to active phase so the
	// stored route is FRONT while the move row is still active (interrupted).
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE, "")
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		cur, err := tx.DNSProviderMoveOf(t.Context(), domain)
		if err != nil {
			return err
		}
		cur.Phase = store.DNSMoveDualPublished
		cur.EndChangeID = ""
		cur.StartChangeID = row.StartChangeID
		return tx.PutDNSProviderMove(t.Context(), cur)
	}); err != nil {
		t.Fatal(err)
	}

	// GetTrafficPath and ListTrafficPaths both accept the interrupted release.
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatalf("GetTrafficPath on interrupted single-server release: %v", err)
	}
	if !tp.Msg.GetPath().GetOneServer() || tp.Msg.GetPath().GetDnsMove().GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_RELEASING {
		t.Fatalf("GetTrafficPath interrupted release = oneServer:%v phase:%v", tp.Msg.GetPath().GetOneServer(), tp.Msg.GetPath().GetDnsMove().GetPhase())
	}
	listed, err = ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
	if err != nil {
		t.Fatalf("ListTrafficPaths on interrupted release: %v", err)
	}
	if !slices.ContainsFunc(listed.Msg.GetPaths(), func(p *dockwellv1.TrafficPath) bool {
		return p.GetDomain() == domain && p.GetOneServer() && p.GetDnsMove().GetPhase() == dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_RELEASING
	}) {
		t.Fatalf("ListTrafficPaths missing interrupted release %s", domain)
	}

	// Retrying Release through PlanDnsProviderMove completes it cleanly.
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE, "")
	if got := ms.moveRow(t, domain); store.IsActiveDNSMovePhase(got.Phase) {
		t.Fatalf("after retry Release, move is still active: %+v", got)
	}
}

// B8 & B9: dns_move_unproxy is emitted by revision for every entry point that
// plans DNS_UNPROXY (direct ProposeChange route edits and undo of Cancel), with
// accurate singular/plural exposure wording.
func TestUnproxyNoteAppearsOnDirectEditAndUndoOfCancel(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "direct-unproxy.example.com", "direct-unproxy"
	first := ms.addrs[ms.server].String()
	ms.publishOnOne(t, name, domain, resourcev1.RouteWay_ROUTE_WAY_PROXY)
	ms.answersAt(cftest.DefaultNameservers, domain, first)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})

	// 1. Direct ProposeChange setting publish.move (without PlanDnsProviderMove).
	direct := propose(t, ms.person, "Direct unproxy "+domain, &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8080,
			Publish: &resourcev1.RoutePublish{
				Provider: "cloudflare",
				Way:      resourcev1.RouteWay_ROUTE_WAY_PROXY,
				Move:     &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			},
		}}},
		Servers: []string{ms.server},
	})
	hasUnproxyNote := func(ch *dockwellv1.Change) bool {
		return slices.ContainsFunc(ch.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
			return n.GetReason() == "dns_move_unproxy" &&
				strings.Contains(n.GetMessage(), "leaves Cloudflare's proxy for DNS-only records at") &&
				strings.Contains(n.GetMessage(), "server's address")
		})
	}
	if !hasUnproxyNote(direct) {
		t.Fatalf("direct ProposeChange lacked dns_move_unproxy note: %+v", direct.GetPlan().GetNotes())
	}
	if got := ms.applyChange(t, direct); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply direct Start: %s (%s)", got.GetState(), got.GetError())
	}

	// 2. Cancel, then undo Cancel: undo plan must also carry dns_move_unproxy.
	cancelResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
	}))
	if err != nil {
		t.Fatalf("Plan Cancel: %v", err)
	}
	cancelChange := ms.applyChange(t, cancelResp.Msg.GetChange())
	if cancelChange.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Cancel: %s (%s)", cancelChange.GetState(), cancelChange.GetError())
	}
	undoResp, err := ms.dom.Changes.UndoChange(ms.admin, connect.NewRequest(&dockwellv1.UndoChangeRequest{
		Id: cancelChange.GetId(),
	}))
	if err != nil {
		t.Fatalf("UndoChange(Cancel): %v", err)
	}
	if !hasUnproxyNote(undoResp.Msg.GetChange()) {
		t.Fatalf("undo of Cancel lacked dns_move_unproxy note: %+v", undoResp.Msg.GetChange().GetPlan().GetNotes())
	}
}

// B10: changing a tunnel-published domain's provider directly refuses with
// subreason tunnel_way and tells the operator to publish through Cloudflare's
// proxy or the server's own HTTPS first instead of pointing at Traffic path.
func TestTunnelDirectProviderChangeRefusesWithoutTrafficPathPointer(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "tun-move.example.com", "tun-move"
	tunEdit := ms.published(name, domain)
	tunEdit.Servers = []string{ms.server}
	if got := ms.applyChange(t, propose(t, ms.person, "Publish via tunnel", tunEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish tunnel: %s (%s)", got.GetState(), got.GetError())
	}
	_, err := ms.dom.Changes.ProposeChange(ms.admin, connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Switch tunnel domain to Hetzner",
		Edits: []*dockwellv1.Edit{{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: domain, Service: "web", Port: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		}},
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) ||
		cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" ||
		cerr.Meta().Get("Dockwell-Move-Subreason") != "tunnel_way" ||
		!strings.Contains(err.Error(), "through a tunnel") ||
		!strings.Contains(err.Error(), "Publish it through Cloudflare's proxy or the server's own HTTPS first") {
		t.Fatalf("direct tunnel provider change = %v, want tunnel_way refusal", err)
	}
}

// C1: moving a single-server domain to another server while a DNS provider move
// is in progress replaces the record in place at both providers for both
// OWN_HTTPS and PROXY sources without hitting the fleet last-record guard.
func TestASingleServerDomainMovesServerMidMove(t *testing.T) {
	for _, way := range []resourcev1.RouteWay{resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, resourcev1.RouteWay_ROUTE_WAY_PROXY} {
		t.Run(way.String(), func(t *testing.T) {
			t.Parallel()
			ms := newDNSMoveStand(t)
			first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
			const domain, name = "midmove.example.com", "midmove"
			edit := &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: domain, HostPort: 8080,
					Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: way},
				}}},
				Servers: []string{ms.server},
			}
			if got := ms.applyChange(t, propose(t, ms.person, "Publish "+domain, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("publish: %s (%s)", got.GetState(), got.GetError())
			}
			if way == resourcev1.RouteWay_ROUTE_WAY_PROXY {
				ms.reportCert(ms.server, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED, false)
			}
			ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")

			// Swap the route from the first server to the second server while
			// keeping the move active. Both providers must replace in place.
			swap := &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: domain, HostPort: 8080,
					Publish: &resourcev1.RoutePublish{
						Provider: "cloudflare",
						Way:      way,
						Move:     &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
					},
				}}},
				Servers: []string{ms.second},
			}
			planResp, err := ms.dom.Changes.ProposeChange(ms.admin, connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Move " + domain + " to second server mid-move",
				Edits:   []*dockwellv1.Edit{swap},
			}))
			if err != nil {
				t.Fatalf("propose mid-move server swap (%s): %v", way, err)
			}
			plan := planResp.Msg.GetChange()
			var cfReplace, hzReplace, unproxyAccess bool
			for _, sp := range plan.GetPlan().GetServers() {
				for _, st := range sp.GetSteps() {
					ps := st.GetProvider()
					if ps.GetAction() == dockwellv1.ProviderAction_PROVIDER_ACTION_REPLACE_RECORD {
						if ps.GetProvider() == "cloudflare" {
							cfReplace = true
						}
						if ps.GetProvider() == "hetzner" {
							hzReplace = true
						}
					}
					for _, a := range st.GetHostAccess() {
						if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_UNPROXY {
							unproxyAccess = true
						}
					}
				}
			}
			if !cfReplace || !hzReplace {
				t.Fatalf("expected in-place replace at both Cloudflare (%v) and Hetzner (%v); servers=%+v", cfReplace, hzReplace, plan.GetPlan().GetServers())
			}
			if (way == resourcev1.RouteWay_ROUTE_WAY_PROXY) != unproxyAccess {
				t.Fatalf("unproxyAccess=%v for %s", unproxyAccess, way)
			}
			if got := ms.applyChange(t, plan); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("apply mid-move server swap: %s (%s)", got.GetState(), got.GetError())
			}
			cfRecs := ms.cf.Records("example.com")
			if !slices.ContainsFunc(cfRecs, func(r cftest.Record) bool { return r.Name == domain && r.Content == second }) ||
				slices.ContainsFunc(cfRecs, func(r cftest.Record) bool { return r.Name == domain && r.Content == first }) {
				t.Fatalf("Cloudflare records after swap = %+v, want only %s", cfRecs, second)
			}
			hzRecs := ms.hzARecords(domain)
			if len(hzRecs) != 1 || hzRecs[0].Value != second {
				t.Fatalf("Hetzner records after swap = %+v, want only %s", hzRecs, second)
			}
		})
	}
}

// C2: a pre-existing destination record carrying this route's own comment but
// no receipt (for example after Cancel and release new records) must still plan
// a step on Start so leaving Cloudflare's proxy keeps its passkey and review
// line. Cancel must give the imported record back to its owner.
func TestASingleServerStartWithCommentedRecordWithoutReceipt(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	first := ms.addrs[ms.server].String()
	const domain, name = "commented.example.com", "commented"
	ms.publishOnOne(t, name, domain, resourcev1.RouteWay_ROUTE_WAY_PROXY)
	ms.answersAt(cftest.DefaultNameservers, domain, first)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})

	var routeID string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		res, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
		routeID = res.ID
		return err
	}); err != nil {
		t.Fatalf("lookup route: %v", err)
	}
	ms.hz.AddRecord("example.com", "commented", "A", first, ms.f.server.publisher.Comment(routeID), 300)

	startResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	}))
	if err != nil {
		t.Fatalf("Start with commented record without receipt: %v", err)
	}
	ch := startResp.Msg.GetChange()
	var hzSteps int
	var hasUnproxyAccess bool
	for _, sp := range ch.GetPlan().GetServers() {
		for _, st := range sp.GetSteps() {
			if st.GetProvider().GetProvider() == "hetzner" {
				hzSteps++
			}
			for _, a := range st.GetHostAccess() {
				if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_UNPROXY {
					hasUnproxyAccess = true
				}
			}
		}
	}
	hasUnproxyNote := slices.ContainsFunc(ch.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
		return n.GetReason() == "dns_move_unproxy"
	})
	if hzSteps == 0 || !hasUnproxyAccess || !hasUnproxyNote || !ch.GetPlan().GetHostAccess() {
		t.Fatalf("Start plan missing step/passkey/note: hzSteps=%d unproxy=%v note=%v hostAccess=%v", hzSteps, hasUnproxyAccess, hasUnproxyNote, ch.GetPlan().GetHostAccess())
	}
	if got := ms.applyChange(t, ch); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply Start: %s (%s)", got.GetState(), got.GetError())
	}
	var hzReceipts int
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsOf(t.Context(), routeID)
		for _, w := range rows {
			if w.Provider == "hetzner" && w.TakenOnAt != nil {
				hzReceipts++
			}
		}
		return err
	}); err != nil {
		t.Fatalf("read receipts: %v", err)
	}
	if hzReceipts != 1 {
		t.Fatalf("Hetzner import receipts after Start = %d, want 1", hzReceipts)
	}
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, "")
	if recs := ms.hzARecords(domain); len(recs) != 1 || recs[0].Value != first || recs[0].Comment != ms.f.server.publisher.Comment(routeID) {
		t.Fatalf("Hetzner records after Cancel = %+v, want the original import", recs)
	}
}

// C6: a fleet move leaving Cloudflare's proxy cannot finish while its only IPv4
// server is down and withdrawn, even when an IPv6-only server stays healthy.
func TestAFleetMoveLeavingProxyCannotFinishWhileOnlyIPv4ServerIsDown(t *testing.T) {
	t.Parallel()
	var ipv4Down atomic.Bool
	ms := newDNSMoveStandOn(t, store.SQLite, func(ms *dnsMoveStand, srv *Server) {
		serving := srv.publisher.Serving
		srv.publisher.Serving = func(server, domain string, family int) (bool, bool) {
			if ipv4Down.Load() && server == ms.server {
				return false, true
			}
			if serving == nil {
				return false, false
			}
			return serving(server, domain, family)
		}
	})
	first := ms.addrs[ms.server].String()
	v6 := netip.MustParseAddr("2001:db8::20")
	ms.setupMu.Lock()
	ms.addrs[ms.second] = v6
	ms.setupMu.Unlock()
	if _, err := ms.f.config.Fleet.SetPublicAddress(t.Context(), ms.second, v6.String(), false, fleet.Setting{}); err != nil {
		t.Fatalf("SetPublicAddress(v6): %v", err)
	}
	const domain, name = "fleet-v4-down.example.com", "fleet-v4-down"
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: domain, Service: "web", Port: 8080,
			Fleet:   &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY},
		}}},
		Servers: []string{ms.server, ms.second},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Publish fleet "+domain, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish fleet: %s (%s)", got.GetState(), got.GetError())
	}
	var heldIDs []string
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		for _, w := range rows {
			if w.Name == domain && w.State == store.CloudflareWithdrawn {
				heldIDs = append(heldIDs, w.ID)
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
	ms.reportCert(ms.server, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED, false)
	ms.reportCert(ms.second, domain, dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED, false)
	ms.answersAt(cftest.DefaultNameservers, domain, first)
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")

	// Move delegation to Hetzner and pass the quiet wait + proxied TTL.
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
	})
	ms.answersAt(dnsproviders.HetznerDefaultNameservers, domain, first)
	for _, ns := range dnsproviders.HetznerDefaultNameservers {
		ms.del.SetAuthoritative(ns, domain, "AAAA", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{v6.String()}})
	}
	if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("after switch = %+v, want verified", row)
	}
	ms.probedThrough(t, domain, 7*time.Minute)

	// Mark the only IPv4 server unhealthy in fleet standing while the IPv6-only
	// server remains healthy. Even if the last-record guard kept the A record,
	// no serving server has live IPv4, so Finish must refuse with NO_LIVE_IPV4.
	ipv4Down.Store(true)

	// Finish and Finish-and-release must both refuse with NO_LIVE_IPV4.
	for _, release := range []bool{false, true} {
		_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ReleaseWithoutDelete: release,
		}))
		var cerr *connect.Error
		if !errors.As(err, &cerr) || !strings.Contains(err.Error(), "no serving server has a live public IPv4 record") {
			t.Fatalf("Finish(release=%v) while only IPv4 server down = %v, want NO_LIVE_IPV4 refusal", release, err)
		}
		var prob revision.DNSMoveProblem
		if raw := cerr.Meta().Get("Dockwell-Dns-Move"); json.Unmarshal([]byte(raw), &prob) != nil ||
			prob.Code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_LIVE_IPV4 {
			t.Fatalf("Finish(release=%v) problem = %q, want NO_LIVE_IPV4", release, raw)
		}
	}

	// Once the IPv4 server is serving again, Finish succeeds.
	ipv4Down.Store(false)
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, "")
}
