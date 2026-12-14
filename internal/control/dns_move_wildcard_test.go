// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func (ms *dnsMoveStand) traffic(t *testing.T, domain string, check bool) *dockwellv1.TrafficPath {
	t.Helper()
	resp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{
		Domain: domain, CheckDnsMove: check,
	}))
	if err != nil {
		t.Fatalf("GetTrafficPath(%s, check=%v): %v", domain, check, err)
	}
	return resp.Msg.GetPath()
}

type zoneIDRemapAPI struct {
	dnsproviders.RecordAPI
	suffix string
}

func (a zoneIDRemapAPI) Zones(ctx context.Context) ([]dnsproviders.Zone, error) {
	zs, err := a.RecordAPI.Zones(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]dnsproviders.Zone, len(zs))
	for i, z := range zs {
		z.ID += a.suffix
		out[i] = z
	}
	return out, nil
}

func (ms *dnsMoveStand) certSpec(t *testing.T, name string) *resourcev1.DnsCertificate {
	t.Helper()
	var spec *resourcev1.DnsCertificate
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		stored, err := tx.ListKind(t.Context(), string(certificate.Kind))
		if err != nil {
			return err
		}
		for i := range stored {
			r := &stored[i]
			if r.Name != name || len(r.Spec) == 0 {
				continue
			}
			plain, err := tx.Open(t.Context(), store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			c := &resourcev1.DnsCertificate{}
			if err := proto.Unmarshal(plain, c); err != nil {
				return err
			}
			spec = c
			return nil
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return spec
}

func (ms *dnsMoveStand) addSharedCert(t *testing.T, name, provider string, domains, projects []string) {
	t.Helper()
	got := ms.applyChange(t, propose(t, ms.person, "Add shared certificate "+name, &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Name: name},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: &resourcev1.DnsCertificate{
			Domains: domains, DnsProvider: provider, Projects: projects,
		}}},
	}))
	if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("addSharedCert %s: %s (%s)", name, got.GetState(), got.GetError())
	}
}

// ADR 0138, section 8, part d2: a shared wildcard certificate moves with its
// zone batch. Mid-quiet-period renewal proves through the destination (using
// WaitAt against destination nameservers) once parent + public resolvers agree,
// stays held during unsettled delegation, hands back when delegation flips
// back to source, refuses provider edits or incomplete Finish changes, and
// switches DnsCertificate.dns_provider in the same Finish revision so the
// retiring provider can be removed cleanly.
func TestWildcardBatchRenewalHandoffFlipBackAndFinish(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		waiter := &recordingWaiter{}
		ms, ca := newMoveRenewalStand(t, backend, func(_ *dnsMoveStand, srv *Server) {
			srv.certificates.Propagation = waiter
		})
		const appDomain, apiDomain = "app.example.com", "api.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		ms.addSharedCert(t, "example-wild", "cloudflare", []string{"*.example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "app", appDomain)
		ms.seedLiveFleetDomainOnCloudflare(t, "api", apiDomain)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(cftest.DefaultNameservers, apiDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Initial wildcard issuance proves via Cloudflare.
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare"}) {
			t.Fatalf("initial wildcard provers = %v, want [cloudflare]", got)
		}

		// Start zone batch for example.com -> Hetzner.
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:      appDomain,
			Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
			ZoneBatch:   true,
		}))
		if err != nil {
			t.Fatalf("batch start: %v", err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply batch start: %s (%s)", got.GetState(), got.GetError())
		}
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, apiDomain, first, second)

		// Pre-switch: Traffic path and ListTrafficPaths batch card both show
		// *.example.com renewing through Cloudflare (ON_SOURCE).
		tpPre := ms.traffic(t, appDomain, true)
		batch := tpPre.GetDnsMove().GetBatch()
		if batch == nil || len(batch.GetCertificates()) != 1 || batch.GetCertificates()[0].GetName() != "example-wild" {
			t.Fatalf("pre-switch batch certificates = %+v", batch.GetCertificates())
		}
		if ren := batch.GetCertificates()[0].GetRenewal(); ren == nil || ren.GetProvider() != "cloudflare" || ren.GetHandedOff() ||
			ren.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE {
			t.Fatalf("pre-switch batch cert renewal = %+v, want cloudflare ON_SOURCE", ren)
		}
		if dmRen := tpPre.GetDnsMove().GetCertificateRenewal(); dmRen == nil || dmRen.GetCertificateName() != "example-wild" ||
			!slices.Equal(dmRen.GetCertificateDomains(), []string{"*.example.com"}) || dmRen.GetProvider() != "cloudflare" {
			t.Fatalf("pre-switch TrafficDnsMove.certificate_renewal = %+v", dmRen)
		}
		listedPre, err := ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(listedPre.Msg.GetMoveBatches()) != 1 || len(listedPre.Msg.GetMoveBatches()[0].GetCertificates()) != 1 {
			t.Fatalf("ListTrafficPaths move_batches certs = %+v", listedPre.Msg.GetMoveBatches())
		}

		// Split delegation holds wildcard renewal on Cloudflare (DELEGATION_UNSETTLED).
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationSplit, ParentState: dnsproviders.DelegationAgreed,
			ParentNameservers: dnsproviders.HetznerDefaultNameservers,
		})
		ms.advance(time.Minute)
		tpSplit := ms.traffic(t, appDomain, true)
		if ren := tpSplit.GetDnsMove().GetBatch().GetCertificates()[0].GetRenewal(); ren == nil || ren.GetProvider() != "cloudflare" || ren.GetHandedOff() ||
			ren.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED {
			t.Fatalf("split batch cert renewal = %+v, want cloudflare DELEGATION_UNSETTLED", ren)
		}

		// Delegation agrees on Hetzner (within quiet period: Finish not ready yet!).
		ms.del.SetZoneTTL("example.com", 48*3600)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 48 * 3600,
		})
		ms.advance(time.Minute)
		tpDest := ms.traffic(t, appDomain, true)
		if tpDest.GetDnsMove().GetBatch().GetCanFinish() {
			t.Fatal("batch should still be inside quiet period before wildcard renewal")
		}
		if ren := tpDest.GetDnsMove().GetBatch().GetCertificates()[0].GetRenewal(); ren == nil || ren.GetProvider() != "hetzner" || !ren.GetHandedOff() ||
			ren.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATED_TO_DESTINATION {
			t.Fatalf("delegated batch cert renewal = %+v, want hetzner DELEGATED_TO_DESTINATION", ren)
		}

		// Wildcard renewal due mid-quiet-period proves through Hetzner using WaitAt!
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), appDomain); err != nil || !ok {
			t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
			t.Fatalf("mid-quiet-period wildcard provers = %v, want [cloudflare hetzner]", got)
		}
		if _, calls := waiter.snapshot(); len(calls) == 0 || !dnsproviders.NameserversMatch(calls[len(calls)-1].ns, dnsproviders.HetznerDefaultNameservers) {
			t.Fatalf("expected WaitAt against Hetzner nameservers on handoff, got %v", calls)
		}
		if hzTXTCount(ms.hz) != 0 {
			t.Fatalf("leftover Hetzner TXT records = %d, want 0", hzTXTCount(ms.hz))
		}

		// Transient returning/unsettled delegation holds last confirmed side (Hetzner).
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers,
			ParentState: dnsproviders.DelegationAgreed, ParentNameservers: cftest.DefaultNameservers,
		})
		ms.advance(time.Minute)
		tpReturning := ms.traffic(t, appDomain, true)
		if ren := tpReturning.GetDnsMove().GetBatch().GetCertificates()[0].GetRenewal(); ren == nil || ren.GetProvider() != "hetzner" || !ren.GetHandedOff() ||
			ren.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED {
			t.Fatalf("returning batch cert renewal = %+v, want hetzner DELEGATION_UNSETTLED", ren)
		}

		// Delegation flips back to Cloudflare (parent + resolvers agree) -> hands back to Cloudflare!
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		tpBack := ms.traffic(t, appDomain, true)
		if ren := tpBack.GetDnsMove().GetBatch().GetCertificates()[0].GetRenewal(); ren == nil || ren.GetProvider() != "cloudflare" || ren.GetHandedOff() ||
			ren.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_RETURNED_TO_SOURCE {
			t.Fatalf("returned batch cert renewal = %+v, want cloudflare RETURNED_TO_SOURCE", ren)
		}
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), appDomain); err != nil || !ok {
			t.Fatalf("RenewDomainNow after flip-back = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner", "cloudflare"}) {
			t.Fatalf("flip-back wildcard provers = %v, want [cloudflare hetzner cloudflare]", got)
		}

		// Return delegation to Hetzner and advance past quiet period.
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)
		ms.probedThroughAll(t, 49*time.Hour, appDomain, apiDomain)
		tpReady := ms.traffic(t, appDomain, true)
		if !tpReady.GetDnsMove().GetBatch().GetCanFinish() {
			t.Fatalf("batch should be ready to finish, got %+v", tpReady.GetDnsMove().GetBatch())
		}

		// Guard 1: editing Hetzner to drop example.com while the batch carries
		// example-wild is refused by checkProviderCertificates.
		if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Drop example.com from hetzner",
			Edits: []*dockwellv1.Edit{{
				Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "hetzner"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
					Provider: dnsprovider.Hetzner, ApiToken: hetznerDNSToken, Zones: []string{"other.test"}, Projects: []string{ms.project},
				}}},
			}},
		})); err == nil {
			t.Fatal("dropping example.com from destination provider while batch is active should be refused")
		}

		// Guard 2: raw ProposeChange finishing routes WITHOUT updating example-wild is refused.
		var finishRouteEdits []*dockwellv1.Edit
		for _, pair := range [][2]string{{"app", appDomain}, {"api", apiDomain}} {
			finishRouteEdits = append(finishRouteEdits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: pair[0]},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: pair[1], Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				}}},
				Servers: []string{ms.server, ms.second},
			})
		}
		if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Finish routes without wildcard cert",
			Edits:   finishRouteEdits,
		})); err == nil || !strings.Contains(err.Error(), "shared") {
			t.Fatalf("raw finish omitting wildcard cert = %v, want shared certificate refusal", err)
		}

		// Batch Finish updates both routes AND example-wild.dns_provider in ONE reviewed revision!
		fin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:    appDomain,
			Action:    dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
			ZoneBatch: true,
			BatchId:   batch.GetId(),
		}))
		if err != nil {
			t.Fatalf("batch finish plan: %v", err)
		}
		if got := ms.applyChange(t, fin.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply batch finish: %s (%s)", got.GetState(), got.GetError())
		}
		if spec := ms.certSpec(t, "example-wild"); spec == nil || spec.GetDnsProvider() != "hetzner" {
			t.Fatalf("after Finish, example-wild = %+v, want dns_provider=hetzner", spec)
		}
		if b := ms.batchRow(t, batch.GetId()); b.Phase != store.DNSMoveBatchFinished {
			t.Fatalf("batch phase = %s, want finished", b.Phase)
		}

		// Retiring cloudflare connection can now be deleted cleanly (zero certificate references left).
		delCF := propose(t, ms.person, "Remove retired cloudflare", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "cloudflare"},
			Delete:   true,
		})
		if got := ms.applyChange(t, delCF); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("delete retired cloudflare: %s (%s)", got.GetState(), got.GetError())
		}
	})
}

// ADR 0138, section 8, part d2: cancelling a zone batch after a wildcard renewed
// through the destination restores source proving and leaves DnsCertificate on
// the source provider.
func TestWildcardBatchCancelRestoresSourceProving(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms, ca := newMoveRenewalStand(t, backend)
		const appDomain = "cancel-wild.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		ms.addSharedCert(t, "example-wild", "cloudflare", []string{"*.example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "cancel-wild", appDomain)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Start zone batch.
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:      appDomain,
			Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
			ZoneBatch:   true,
		}))
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.traffic(t, appDomain, true).GetDnsMove().GetBatch().GetId()

		// Switch delegation to Hetzner and renew wildcard through Hetzner.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), appDomain); err != nil || !ok {
			t.Fatalf("RenewDomainNow on hetzner = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
			t.Fatalf("provers before cancel = %v, want [cloudflare hetzner]", got)
		}

		// Flip delegation back to Cloudflare, clear cancel quiet period, and Cancel the batch.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)
		ms.probedThroughAll(t, 49*time.Hour, appDomain)
		if !ms.traffic(t, appDomain, true).GetDnsMove().GetBatch().GetCanCancel() {
			t.Fatal("batch should allow cancel after delegation returned and quiet period cleared")
		}
		cancelPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:    appDomain,
			Action:    dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
			ZoneBatch: true,
			BatchId:   batchID,
		}))
		if err != nil {
			t.Fatalf("batch cancel plan: %v", err)
		}
		if got := ms.applyChange(t, cancelPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply batch cancel: %s (%s)", got.GetState(), got.GetError())
		}
		if spec := ms.certSpec(t, "example-wild"); spec == nil || spec.GetDnsProvider() != "cloudflare" {
			t.Fatalf("after Cancel, example-wild = %+v, want dns_provider=cloudflare", spec)
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchCancelled {
			t.Fatalf("batch phase = %s, want cancelled", b.Phase)
		}

		// Next due renewal proves through Cloudflare again.
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), appDomain); err != nil || !ok {
			t.Fatalf("RenewDomainNow after cancel = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner", "cloudflare"}) {
			t.Fatalf("provers after cancel = %v, want [cloudflare hetzner cloudflare]", got)
		}
	})
}

// ADR 0138, section 8, part d2: a shared wildcard certificate on a zone without
// a batch previews a zone batch even for a single domain, holds nameservers and
// post-switch Finish on a standalone move in that zone, refuses standalone
// Finish at plan time, and adopts cleanly into a zone batch.
func TestWildcardStandaloneMoveHoldsSwitchAndConvertsToBatch(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms, ca := newMoveRenewalStand(t, backend)
		const domain = "solo.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		ms.addSharedCert(t, "solo-wild", "cloudflare", []string{"*.example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "solo", domain)
		ms.answersAt(cftest.DefaultNameservers, domain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, domain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Even with only 1 domain in example.com, pre-Start preview offers a zone batch.
		pre, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		preview := pre.Msg.GetZoneBatchPreview()
		if preview == nil || preview.GetZone() != "example.com" || !preview.GetCanAct() ||
			!slices.Equal(preview.GetCertificates(), []string{"*.example.com"}) {
			t.Fatalf("pre-start preview = %+v, want example.com with [*.example.com]", preview)
		}

		// Start a standalone move (no batch): pre-switch holds nameservers!
		ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		tpHold := ms.traffic(t, domain, true)
		dm := tpHold.GetDnsMove()
		if len(dm.GetExpectedNameservers()) != 0 {
			t.Fatalf("standalone move exposed nameservers %v, want held empty", dm.GetExpectedNameservers())
		}
		if dm.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_WILDCARD_REQUIRES_BATCH {
			t.Fatalf("standalone detail_code = %v, want BATCH_WILDCARD_REQUIRES_BATCH", dm.GetDetailCode())
		}
		if !slices.Equal(dm.GetSiblingCertificates(), []string{"*.example.com"}) || !dm.GetCanStartZoneBatch() {
			t.Fatalf("standalone hold fields = certs:%v canStart:%v", dm.GetSiblingCertificates(), dm.GetCanStartZoneBatch())
		}
		listedHold, err := ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range listedHold.Msg.GetPaths() {
			if p.GetDomain() == domain && len(p.GetDnsMove().GetExpectedNameservers()) != 0 {
				t.Fatalf("ListTrafficPaths exposed nameservers on held standalone move: %v", p.GetDnsMove().GetExpectedNameservers())
			}
		}

		// Even if delegation moves to Hetzner without a batch, standalone Finish is held & refused,
		// and wildcard renewal does NOT hand off without a batch.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, domain, true)
		ms.probedThroughAll(t, 49*time.Hour, domain)
		if ms.traffic(t, domain, true).GetDnsMove().GetCanFinish() {
			t.Fatal("standalone move with wildcard cert must keep can_finish=false after switch")
		}
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain,
			Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		})); err == nil {
			t.Fatal("standalone Finish while wildcard cert sits in zone must be refused")
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); len(got) != 0 {
			t.Fatalf("wildcard cert unexpectedly handed off without a batch: %v", got)
		}

		// Convert standalone move into a zone batch -> adopts it, wildcard now hands off and Finish succeeds!
		adopt, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:      domain,
			Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
			ZoneBatch:   true,
		}))
		if err != nil {
			t.Fatalf("adopt standalone into zone batch: %v", err)
		}
		if got := ms.applyChange(t, adopt.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply adopt: %s (%s)", got.GetState(), got.GetError())
		}
		// Advance past backoff from the earlier failed attempt without a batch and renew through Hetzner.
		ms.advance(10 * time.Minute)
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"hetzner"}) {
			t.Fatalf("after adopting into batch, wildcard provers = %v, want [hetzner]", got)
		}
		ms.probedThroughAll(t, 2*time.Minute, domain)
		batchID := ms.traffic(t, domain, true).GetDnsMove().GetBatch().GetId()
		fin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:    domain,
			Action:    dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
			ZoneBatch: true,
			BatchId:   batchID,
		}))
		if err != nil {
			t.Fatalf("finish adopted batch: %v", err)
		}
		if got := ms.applyChange(t, fin.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply finish: %s (%s)", got.GetState(), got.GetError())
		}
		if spec := ms.certSpec(t, "solo-wild"); spec == nil || spec.GetDnsProvider() != "hetzner" {
			t.Fatalf("after finish, solo-wild = %+v, want dns_provider=hetzner", spec)
		}
	})
}

// ADR 0138, section 8, part d2: wildcards belong to a zone batch by zone ID
// (so a second connection to the same Cloudflare zone ID moves with the batch
// while another account's zone ID is ignored), and multi-zone certificates
// block Start until split.
func TestWildcardZoneIDMatchingAndMultiZoneBlock(t *testing.T) {
	t.Parallel()
	const sameZoneToken = "cf-same-zone-token-0123456789abcdefghijkl"
	const otherAcctToken = "cf-other-acct-token-0123456789abcdefghij"

	otherCF := cftest.New(otherAcctToken, "example.com")
	otherCF.Nameservers = map[string][]string{"example.com": {"other1.ns.cloudflare.com", "other2.ns.cloudflare.com"}}
	otherCFSrv := httptest.NewServer(otherCF)
	t.Cleanup(otherCFSrv.Close)

	ms, ca := newMoveRenewalStand(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
		origCF := srv.publisher.Providers.Cloudflare
		srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
			if token == otherAcctToken {
				return zoneIDRemapAPI{
					RecordAPI: &dnsproviders.Cloudflare{Token: token, Base: otherCFSrv.URL, Client: otherCFSrv.Client()},
					suffix:    "-other-acct",
				}
			}
			return origCF(token)
		}
	})
	const domain = "app.example.com"
	first := ms.addrs[ms.server].String()
	second := ms.addrs[ms.second].String()

	// Connect a second Cloudflare connection ("cloudflare-b") sharing the SAME live
	// zone ID as "cloudflare" (same cftest server) and a third connection
	// ("cloudflare-other") with a DIFFERENT zone ID.
	ms.cf.SetToken(sameZoneToken, &cftest.Token{Reads: []string{"example.com"}, Writes: []string{"example.com"}})

	apply(t, ms.person, propose(t, ms.person, "Connect cloudflare-b (same zone ID)", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "cloudflare-b"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
			Provider: dnsprovider.Cloudflare, ApiToken: sameZoneToken,
			Zones: []string{"example.com"}, Projects: []string{ms.project},
		}}},
	}))
	apply(t, ms.person, propose(t, ms.person, "Connect cloudflare-other (different zone ID)", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "cloudflare-other"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
			Provider: dnsprovider.Cloudflare, ApiToken: otherAcctToken,
			Zones: []string{"example.com"}, Projects: []string{ms.project},
		}}},
	}))

	// Also add example.org to cloudflare so we can create a multi-zone cert.
	apply(t, ms.person, propose(t, ms.person, "Add example.org to cloudflare", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "cloudflare"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
			Provider: dnsprovider.Cloudflare, ApiToken: dnsToken,
			Zones: []string{"example.com", "example.org"}, Projects: []string{ms.project},
		}}},
	}))

	ms.seedLiveFleetDomainOnCloudflare(t, "app", domain)
	ms.answersAt(cftest.DefaultNameservers, domain, first, second)
	ms.answersAt(dnsproviders.HetznerDefaultNameservers, domain, first, second)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})

	// Multi-zone certificate on cloudflare blocks batch Start.
	ms.addSharedCert(t, "multi-wild", "cloudflare", []string{"*.example.com", "*.example.org"}, []string{ms.project})
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
	})); err == nil || !strings.Contains(err.Error(), "outside example.com") {
		t.Fatalf("multi-zone cert Start = %v, want refusal about names outside example.com", err)
	}
	// Remove multi-wild, add same-zone-ID cert on cloudflare-b and different-zone-ID cert on cloudflare-other.
	apply(t, ms.person, propose(t, ms.person, "Delete multi-wild", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Name: "multi-wild"},
		Delete:   true,
	}))
	ms.addSharedCert(t, "same-zone-wild", "cloudflare-b", []string{"*.example.com"}, []string{ms.project})
	ms.addSharedCert(t, "other-acct-wild", "cloudflare-other", []string{"*.example.com"}, []string{})

	start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
	}))
	if err != nil {
		t.Fatalf("batch start: %v", err)
	}
	if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply start: %s (%s)", got.GetState(), got.GetError())
	}

	tp := ms.traffic(t, domain, true)
	certs := tp.GetDnsMove().GetBatch().GetCertificates()
	if len(certs) != 1 || certs[0].GetName() != "same-zone-wild" || certs[0].GetRenewal().GetProvider() != "cloudflare-b" {
		t.Fatalf("batch certificates = %+v, want only same-zone-wild on cloudflare-b (not other-acct-wild)", certs)
	}

	// Switch delegation to Hetzner -> same-zone-wild hands off to Hetzner and Finish switches ONLY same-zone-wild.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
	})
	ms.advance(time.Minute)
	_ = ms.traffic(t, domain, true)
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"hetzner"}) {
		t.Fatalf("same-zone-ID wildcard provers = %v, want [hetzner]", got)
	}
	ms.probedThroughAll(t, 49*time.Hour, domain)
	batchID := ms.traffic(t, domain, true).GetDnsMove().GetBatch().GetId()
	fin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
	}))
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if got := ms.applyChange(t, fin.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply finish: %s (%s)", got.GetState(), got.GetError())
	}
	if spec := ms.certSpec(t, "same-zone-wild"); spec == nil || spec.GetDnsProvider() != "hetzner" {
		t.Fatalf("same-zone-wild after finish = %+v, want hetzner", spec)
	}
	if spec := ms.certSpec(t, "other-acct-wild"); spec == nil || spec.GetDnsProvider() != "cloudflare-other" {
		t.Fatalf("other-acct-wild after finish = %+v, want untouched cloudflare-other", spec)
	}
}

// ADR 0138, section 8, part d2: privacy for wildcard certificates covering
// domains in projects the caller cannot see. A project developer on prjA never
// sees certificate names, hidden SANs, hidden routes, or project IDs from prjB
// across preview, standalone holds, Traffic path, ListTrafficPaths, refusals,
// or Finish Change history (changes.Narrow).
func TestWildcardPrivacyForHiddenProjects(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const visibleDomain = "app.example.com"
		const hiddenDomain = "secret-b.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		// Create a second project (prjB) + environment hidden from Alice.
		var prjBID, envBID string
		apply(t, ms.person, propose(t, ms.person, "Create secret project", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "secret-proj"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{DisplayName: "Secret"}}},
		}))
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			list, err := tx.ListKind(t.Context(), "project")
			for _, r := range list {
				if r.Name == "secret-proj" {
					prjBID = r.ID
				}
			}
			return err
		}); err != nil || prjBID == "" {
			t.Fatalf("find secret-proj: id=%q err=%v", prjBID, err)
		}
		apply(t, ms.person, propose(t, ms.person, "Create secret env", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "environment", Scope: prjBID, Name: "prod"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{}}},
		}))
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			list, err := tx.ListKind(t.Context(), "environment")
			for _, r := range list {
				if r.Scope == prjBID && r.Name == "prod" {
					envBID = r.ID
				}
			}
			return err
		}); err != nil || envBID == "" {
			t.Fatalf("find secret env: id=%q err=%v", envBID, err)
		}
		// Let both providers serve prjB too.
		for _, p := range [][2]string{{"cloudflare", dnsToken}, {"hetzner", hetznerDNSToken}} {
			kind := dnsprovider.Cloudflare
			if p[0] == "hetzner" {
				kind = dnsprovider.Hetzner
			}
			apply(t, ms.person, propose(t, ms.person, "Serve secret project on "+p[0], &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: p[0]},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
					Provider: kind, ApiToken: p[1], Zones: []string{"example.com"}, Projects: []string{ms.project, prjBID},
				}}},
			}))
		}

		// Publish app.example.com in prjA (visible to Alice).
		ms.seedLiveFleetDomainOnCloudflare(t, "app", visibleDomain)
		ms.answersAt(cftest.DefaultNameservers, visibleDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, visibleDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Wildcard secret-wild serves ONLY prjB (hidden from Alice!).
		ms.addSharedCert(t, "secret-wild", "cloudflare", []string{"*.example.com"}, []string{prjBID})

		aliceCtx := changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
			UserID: "usr_alice",
			Grants: []store.Grant{{ProjectID: ms.project, Role: store.RoleDeveloper}},
		}))
		assertNoSecretLeak := func(label string, v any) {
			t.Helper()
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			s := string(raw)
			for _, secret := range []string{"secret-wild", hiddenDomain, prjBID, "secret-proj"} {
				if strings.Contains(s, secret) {
					t.Fatalf("%s leaked %q to prjA developer: %s", label, secret, s)
				}
			}
		}

		// 1. Pre-Start preview hides secret-wild completely (count only, can_act=false).
		pre, err := ms.dom.GetTrafficPath(aliceCtx, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: visibleDomain}))
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretLeak("pre-start preview", pre.Msg)
		pv := pre.Msg.GetZoneBatchPreview()
		if pv == nil || len(pv.GetCertificates()) != 0 || pv.GetHiddenCertificates() != 1 || pv.GetCanAct() {
			t.Fatalf("Alice pre-start preview = %+v, want hidden_certificates=1 can_act=false", pv)
		}
		if strings.Contains(strings.Join(pv.GetCertificates(), ","), "*.example.com") {
			t.Fatalf("Alice pre-start preview leaked wildcard pattern: %+v", pv)
		}

		// 2. Alice cannot Start a zone batch carrying a shared certificate.
		if _, err := ms.dom.PlanDnsProviderMove(aliceCtx, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: visibleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Alice batch Start = %v, want PermissionDenied", err)
		} else if strings.Contains(err.Error(), "secret-wild") || strings.Contains(err.Error(), prjBID) {
			t.Fatalf("Alice batch Start error leaked secret: %v", err)
		}

		// 3. Standalone move on app.example.com holds nameservers for Alice with hidden count only.
		ms.moveAction(t, visibleDomain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		_ = ms.traffic(t, visibleDomain, true)
		aliceSolo, err := ms.dom.GetTrafficPath(aliceCtx, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: visibleDomain}))
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretLeak("Alice standalone hold", aliceSolo.Msg)
		soloDM := aliceSolo.Msg.GetPath().GetDnsMove()
		if len(soloDM.GetExpectedNameservers()) != 0 || len(soloDM.GetSiblingCertificates()) != 0 ||
			soloDM.GetHiddenSiblingCertificates() != 1 || soloDM.GetCanStartZoneBatch() {
			t.Fatalf("Alice standalone hold = %+v", soloDM)
		}

		// 4. Add a second wildcard shared between prjA and prjB with a hidden SAN (secret-b.example.com).
		ms.addSharedCert(t, "shared-wild", "cloudflare", []string{"*.example.com", hiddenDomain}, []string{ms.project, prjBID})

		// Admin adopts standalone move into a zone batch.
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: visibleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("admin batch start: %v", err)
		}
		appliedStart := ms.applyChange(t, start.Msg.GetChange())
		if appliedStart.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start: %s (%s)", appliedStart.GetState(), appliedStart.GetError())
		}
		// W1: Start edits only app.example.com (in Alice's project, hidden==0),
		// yet carries org-level dns_move_wildcard_start notes naming secret-wild
		// and secret-b.example.com. Admin sees those notes; changes.Narrow for
		// Alice must strip them even when hidden==0!
		if !slices.ContainsFunc(appliedStart.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
			return n.GetReason() == "dns_move_wildcard_start"
		}) {
			t.Fatalf("admin Start plan missing dns_move_wildcard_start note: %+v", appliedStart.GetPlan().GetNotes())
		}
		narrowedStart := proto.CloneOf(appliedStart)
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			return changes.Narrow(aliceCtx, tx, narrowedStart)
		}); err != nil {
			t.Fatalf("changes.Narrow(Start): %v", err)
		}
		assertNoSecretLeak("Alice narrowed Start Change (W1)", narrowedStart)
		for _, n := range narrowedStart.GetPlan().GetNotes() {
			if strings.HasPrefix(n.GetReason(), "dns_move_wildcard_") {
				t.Fatalf("Alice narrowed Start Change retained wildcard note: %+v", n)
			}
		}

		// W1: Cancel also edits only app.example.com (hidden==0) and carries
		// org-level dns_move_wildcard_cancel notes; verify Narrow strips them too!
		batchID := ms.traffic(t, visibleDomain, true).GetDnsMove().GetBatch().GetId()
		cancelResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: visibleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
			ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("admin cancel: %v", err)
		}
		appliedCancel := ms.applyChange(t, cancelResp.Msg.GetChange())
		if appliedCancel.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply cancel: %s (%s)", appliedCancel.GetState(), appliedCancel.GetError())
		}
		if !slices.ContainsFunc(appliedCancel.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
			return n.GetReason() == "dns_move_wildcard_cancel"
		}) {
			t.Fatalf("admin Cancel plan missing dns_move_wildcard_cancel note: %+v", appliedCancel.GetPlan().GetNotes())
		}
		narrowedCancel := proto.CloneOf(appliedCancel)
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			return changes.Narrow(aliceCtx, tx, narrowedCancel)
		}); err != nil {
			t.Fatalf("changes.Narrow(Cancel): %v", err)
		}
		assertNoSecretLeak("Alice narrowed Cancel Change (W1)", narrowedCancel)
		for _, n := range narrowedCancel.GetPlan().GetNotes() {
			if strings.HasPrefix(n.GetReason(), "dns_move_wildcard_") {
				t.Fatalf("Alice narrowed Cancel Change retained wildcard note: %+v", n)
			}
		}

		// Restart batch for remaining checks (batch card, Finish, Finish Narrow).
		start2, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: visibleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("admin batch restart: %v", err)
		}
		if got := ms.applyChange(t, start2.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply restart: %s (%s)", got.GetState(), got.GetError())
		}
		batchID = ms.traffic(t, visibleDomain, true).GetDnsMove().GetBatch().GetId()

		// Alice sees shared-wild with ONLY *.example.com (secret-b.example.com filtered out!),
		// secret-wild counted ONLY under hidden_certificates=1, and can_act=false.
		aliceBatchTP, err := ms.dom.GetTrafficPath(aliceCtx, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: visibleDomain}))
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretLeak("Alice active batch TrafficPath", aliceBatchTP.Msg)
		ab := aliceBatchTP.Msg.GetPath().GetDnsMove().GetBatch()
		if ab == nil || ab.GetCanAct() || ab.GetHiddenCertificates() != 1 ||
			len(ab.GetCertificates()) != 1 || ab.GetCertificates()[0].GetName() != "shared-wild" ||
			!slices.Equal(ab.GetCertificates()[0].GetDomains(), []string{"*.example.com"}) {
			t.Fatalf("Alice batch = %+v", ab)
		}
		aliceList, err := ms.dom.ListTrafficPaths(aliceCtx, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretLeak("Alice ListTrafficPaths", aliceList.Msg)

		// Admin sees BOTH certificates and all SANs.
		adminBatch := ms.traffic(t, visibleDomain, false).GetDnsMove().GetBatch()
		if len(adminBatch.GetCertificates()) != 2 || adminBatch.GetHiddenCertificates() != 0 {
			t.Fatalf("admin batch certs = %+v (hidden=%d)", adminBatch.GetCertificates(), adminBatch.GetHiddenCertificates())
		}

		// Alice cannot Cancel or Finish the batch.
		if _, err := ms.dom.PlanDnsProviderMove(aliceCtx, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: visibleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
			ZoneBatch: true, BatchId: batchID,
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Alice batch Cancel = %v, want PermissionDenied", err)
		}

		// Switch delegation, clear quiet period, and Admin finishes batch.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, visibleDomain, true)
		ms.probedThroughAll(t, 49*time.Hour, visibleDomain)
		_ = ms.traffic(t, visibleDomain, true)

		if _, err := ms.dom.PlanDnsProviderMove(aliceCtx, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: visibleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
			ZoneBatch: true, BatchId: batchID,
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Alice batch Finish = %v, want PermissionDenied", err)
		}

		fin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: visibleDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
			ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("admin finish: %v", err)
		}
		appliedFin := ms.applyChange(t, fin.Msg.GetChange())
		if appliedFin.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply finish: %s (%s)", appliedFin.GetState(), appliedFin.GetError())
		}

		// Alice reads the Finish Change via changes.Narrow -> strips org-level
		// certificate edits and notes so secret-wild / secret-b.example.com never leak!
		_ = envBID
		narrowed := proto.CloneOf(appliedFin)
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			return changes.Narrow(aliceCtx, tx, narrowed)
		}); err != nil {
			t.Fatalf("changes.Narrow: %v", err)
		}
		assertNoSecretLeak("Alice narrowed Finish Change", narrowed)
	})
}

type oscillatingDelegationReader struct {
	dnsproviders.DelegationReader
	calls     atomic.Int32
	oscillate atomic.Bool
}

func (o *oscillatingDelegationReader) Delegation(ctx context.Context, zone string) (dnsproviders.DelegationResult, error) {
	n := o.calls.Add(1)
	if o.oscillate.Load() && strings.EqualFold(zone, "example.com") {
		if n%2 == 1 {
			return dnsproviders.DelegationResult{
				State:             dnsproviders.DelegationAgreed,
				Nameservers:       dnsproviders.HetznerDefaultNameservers,
				ParentState:       dnsproviders.DelegationAgreed,
				ParentNameservers: dnsproviders.HetznerDefaultNameservers,
				ParentTTL:         60,
			}, nil
		}
		return dnsproviders.DelegationResult{
			State:             dnsproviders.DelegationSplit,
			ParentState:       dnsproviders.DelegationAgreed,
			ParentNameservers: dnsproviders.HetznerDefaultNameservers,
		}, nil
	}
	return o.DelegationReader.Delegation(ctx, zone)
}

// W2: (a) a multi-SAN shared certificate (*.example.com + example.com) resolves
// its provider once per certificate per pass even if live delegation oscillates,
// never splitting providers mid-order; (b) if one SAN fails authorization during
// renewal of an already-issued shared certificate (such as a multi-zone cert
// whose switched zone fails at source), Manager.issue keeps serving the existing
// valid certificate instead of dropping *.example.com and reissuing without it.
func TestWildcardW2SingleProviderPerOrderAndNoWildcardDrop(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		var followSharedCalls atomic.Int32
		ms, ca := newMoveRenewalStand(t, backend, func(_ *dnsMoveStand, srv *Server) {
			origFollow := srv.certificates.FollowSharedProof
			srv.certificates.FollowSharedProof = func(ctx context.Context, certID, name, pinned string) (string, string) {
				followSharedCalls.Add(1)
				return origFollow(ctx, certID, name, pinned)
			}
		})
		osc := &oscillatingDelegationReader{DelegationReader: ms.del}
		ms.delegation.mu.Lock()
		ms.delegation.inner = osc
		ms.delegation.mu.Unlock()
		origVerify := ca.verifyTXT
		ca.verifyTXT = func(host, want string) (string, bool, string) {
			if strings.HasSuffix(host, "example.org") {
				if cfHasTXT(ms.cf, "example.org", host, want) {
					return "cloudflare", true, ""
				}
				return "", false, "TXT record not found at Cloudflare for example.org"
			}
			return origVerify(host, want)
		}
		const appDomain = "app.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		// Part (a): shared cert with BOTH *.example.com and example.com.
		ms.addSharedCert(t, "apex-and-wild", "cloudflare", []string{"*.example.com", "example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "app", appDomain)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Initial issuance covers both *.example.com and example.com via Cloudflare.
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "cloudflare"}) {
			t.Fatalf("initial provers = %v, want [cloudflare cloudflare]", got)
		}

		// Start zone batch -> Hetzner.
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("batch start: %v", err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start: %s (%s)", got.GetState(), got.GetError())
		}
		// Let the initial post-start check settle before oscillating delegation.
		_ = ms.traffic(t, appDomain, true)

		// Set ms.del to Hetzner for the fake CA while oscillating Delegation
		// between destination (odd) and split (even): because followDelegation
		// memoizes FollowSharedProof once per sharedCert, both *.example.com
		// and example.com get Hetzner together without splitting!
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		followSharedCalls.Store(0)
		osc.calls.Store(0)
		osc.oscillate.Store(true)
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), appDomain); err != nil || !ok {
			t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		osc.oscillate.Store(false)
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "cloudflare", "hetzner", "hetzner"}) {
			t.Fatalf("oscillating multi-SAN provers = %v, want [cloudflare cloudflare hetzner hetzner]", got)
		}
		if got := followSharedCalls.Load(); got != 1 {
			t.Fatalf("FollowSharedProof calls during single multi-SAN cert pass = %d, want 1", got)
		}

		// Restore source delegation so Cancel is allowed, then test Part (b):
		// multi-zone shared cert where *.example.com fails authorization after
		// registrar switch while *.example.org passes. Manager.issue must NOT
		// drop *.example.com and reissue without it!
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)
		ms.probedThroughAll(t, 49*time.Hour, appDomain)
		_ = ms.traffic(t, appDomain, true)
		cancelResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
			ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("batch cancel: %v", err)
		}
		if got := ms.applyChange(t, cancelResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply cancel: %s (%s)", got.GetState(), got.GetError())
		}
		apply(t, ms.person, propose(t, ms.person, "Add example.org to cloudflare", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "cloudflare"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
				Provider: dnsprovider.Cloudflare, ApiToken: dnsToken, Zones: []string{"example.com", "example.org"}, Projects: []string{ms.project},
			}}},
		}))
		// Update apex-and-wild into a multi-zone cert covering *.example.com + *.example.org.
		apply(t, ms.person, propose(t, ms.person, "Make multi-zone cert", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Name: "apex-and-wild"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: &resourcev1.DnsCertificate{
				Domains: []string{"*.example.com", "*.example.org"}, DnsProvider: "cloudflare", Projects: []string{ms.project},
			}}},
		}))
		ms.del.SetDelegation("example.org", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}

		type certHeldState struct {
			Gen      int      `json:"gen"`
			Names    []string `json:"names"`
			Dropped  []string `json:"dropped"`
			Failures int      `json:"failures"`
			Message  string   `json:"message"`
		}
		readHeld := func() certHeldState {
			t.Helper()
			var raw []byte
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				var err error
				raw, err = tx.GetSetting(t.Context(), "certificates.state")
				return err
			}); err != nil {
				t.Fatalf("read certificates.state: %v", err)
			}
			var all map[string]certHeldState
			if err := json.Unmarshal(raw, &all); err != nil {
				t.Fatalf("unmarshal certificates.state: %v", err)
			}
			for h, st := range all {
				if strings.HasPrefix(h, "crt_") {
					return st
				}
			}
			t.Fatalf("no crt_ holder in certificates.state: %+v", all)
			return certHeldState{}
		}

		before := readHeld()
		if !slices.Contains(before.Names, "*.example.com") || !slices.Contains(before.Names, "*.example.org") {
			t.Fatalf("before renewal held = %+v, want both *.example.com and *.example.org", before)
		}

		// Now switch example.com's public delegation to Hetzner (while example.org stays
		// on Cloudflare), so Cloudflare TXT for *.example.com fails validation while
		// *.example.org would pass.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), appDomain); err != nil || !ok {
			t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}

		after := readHeld()
		if after.Gen != before.Gen {
			t.Fatalf("shared cert was reissued on partial failure! before=%+v after=%+v", before, after)
		}
		if !slices.Contains(after.Names, "*.example.com") || len(after.Dropped) != 0 {
			t.Fatalf("shared cert dropped *.example.com: %+v", after)
		}
		if after.Failures == 0 || after.Message == "" {
			t.Fatalf("expected failure count & backoff message on partial failure, got %+v", after)
		}

		// U2: once the current shared certificate is expired (or within 72h of
		// expiry), Manager.issue allows dropping the failing name so the other
		// names reissue instead of staying stranded on an expired certificate,
		// and CONDITION_CERTIFICATE_FAILED opens an alert for the failing name.
		if err := ms.f.server.alerts.MakeDefaults(t.Context()); err != nil {
			t.Fatalf("MakeDefaults: %v", err)
		}
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			raw, err := tx.GetSetting(t.Context(), "certificates.state")
			if err != nil {
				return err
			}
			var all map[string]map[string]any
			if err := json.Unmarshal(raw, &all); err != nil {
				return err
			}
			for h, st := range all {
				if !strings.HasPrefix(h, "crt_") {
					continue
				}
				st["not_after"] = ms.curTime().Add(-1 * time.Hour)
				st["renew_at"] = ms.curTime().Add(-2 * time.Hour)
				delete(st, "next")
				delete(st, "failed_providers")
				delete(st, "recent_orders")
			}
			out, err := json.Marshal(all)
			if err != nil {
				return err
			}
			return tx.PutSetting(t.Context(), "certificates.state", out)
		}); err != nil {
			t.Fatalf("expire shared cert state: %v", err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		expiredAfter := readHeld()
		if expiredAfter.Gen != before.Gen+1 {
			t.Fatalf("expired shared cert was not reissued for remaining names: before=%+v after=%+v", before, expiredAfter)
		}
		if !slices.Equal(expiredAfter.Names, []string{"*.example.org"}) {
			t.Fatalf("expired shared cert reissued names = %v, want [*.example.org]", expiredAfter.Names)
		}
		if !slices.Equal(expiredAfter.Dropped, []string{"*.example.com"}) || !strings.HasPrefix(expiredAfter.Message, "Issued without *.example.com: ") {
			t.Fatalf("expired shared cert dropped/message = (%v, %q), want [*.example.com] and 'Issued without *.example.com: ...'", expiredAfter.Dropped, expiredAfter.Message)
		}

		// Default certificate-failed rule duration is 10m: seed pending then advance 11m.
		_ = ms.openAlerts(t, resourcev1.AlertRule_CONDITION_CERTIFICATE_FAILED)
		ms.advance(11 * time.Minute)
		failedAlerts := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_CERTIFICATE_FAILED)
		var droppedAlert *store.Alert
		for thing, a := range failedAlerts {
			if strings.HasPrefix(thing, "cert-dropped:") && a.SubjectName == "*.example.com" {
				al := a
				droppedAlert = &al
				break
			}
		}
		if droppedAlert == nil {
			t.Fatalf("expected CONDITION_CERTIFICATE_FAILED alert for dropped *.example.com, got %+v", failedAlerts)
		}
		if !strings.Contains(droppedAlert.Title, "*.example.com") || !strings.Contains(droppedAlert.Detail, "Issued without *.example.com") {
			t.Fatalf("unexpected dropped alert copy: title=%q detail=%q", droppedAlert.Title, droppedAlert.Detail)
		}

		// When *.example.com proves again and reissues, the alert resolves.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.advance(25 * time.Hour)
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		recovered := readHeld()
		if len(recovered.Dropped) != 0 || !slices.Contains(recovered.Names, "*.example.com") {
			t.Fatalf("recovered cert state = %+v, want *.example.com restored with empty Dropped", recovered)
		}
		if remaining := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_CERTIFICATE_FAILED); len(remaining) != 0 {
			t.Fatalf("dropped certificate alert did not resolve after full reissue: %+v", remaining)
		}
	})
}

// W3: whole-zone Release only updates shared certificates to to_provider once
// public delegation has confirmed the destination (ConfirmedState == destination).
// During split delegation (where MoveDelegationReachedDestination is true while
// ConfirmedState is still source), Release keeps shared certificates on source
// and passes the apply-time X2 check cleanly; after destination confirmation,
// Release switches them to destination and a raw Release omitting the edit is
// refused with the W6 wording.
func TestWildcardW3WholeZoneReleaseConfirmedDestinationOnly(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDomain = "app.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		ms.addSharedCert(t, "example-wild", "cloudflare", []string{"*.example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "app", appDomain)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("batch start: %v", err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.traffic(t, appDomain, true).GetDnsMove().GetBatch().GetId()

		// Move delegation into SPLIT while ConfirmedState stays "source".
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:             dnsproviders.DelegationSplit,
			ParentState:       dnsproviders.DelegationAgreed,
			ParentNameservers: dnsproviders.HetznerDefaultNameservers,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)

		// Whole-zone Release during split keeps example-wild on cloudflare and applies cleanly!
		relSplit, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
			ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("whole-zone release during split: %v", err)
		}
		if got := ms.applyChange(t, relSplit.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply release during split: %s (%s)", got.GetState(), got.GetError())
		}
		if got := ms.certSpec(t, "example-wild").GetDnsProvider(); got != "cloudflare" {
			t.Fatalf("example-wild provider after split release = %q, want cloudflare", got)
		}

		// Re-publish app.example.com on cloudflare and run a second batch where
		// delegation IS confirmed at Hetzner before Release.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		repub := propose(t, ms.person, "Republish app.example.com on cloudflare", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "app"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain:  appDomain,
				Service: "web",
				Port:    8080,
				Fleet:   &resourcev1.RouteFleet{},
				Publish: &resourcev1.RoutePublish{
					Provider: "cloudflare",
					Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
				},
			}}},
			Servers: []string{ms.server, ms.second},
		})
		if got := ms.applyChange(t, repub); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("republish: %s (%s)", got.GetState(), got.GetError())
		}
		start2, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("batch start 2: %v", err)
		}
		if got := ms.applyChange(t, start2.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start 2: %s (%s)", got.GetState(), got.GetError())
		}
		batchID2 := ms.traffic(t, appDomain, true).GetDnsMove().GetBatch().GetId()

		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)

		// Raw release omitting the certificate edit after confirmation is refused with W6 wording.
		if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Raw release without cert edit",
			Edits: []*dockwellv1.Edit{{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "app"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain:  appDomain,
					Service: "web",
					Port:    8080,
					Fleet:   &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true},
				}}},
				Servers: []string{ms.server, ms.second},
			}},
		})); err == nil || !strings.Contains(err.Error(), "Plan the release again") {
			t.Fatalf("raw post-confirmation release without cert edit = %v, want 'Plan the release again'", err)
		}

		// Planned whole-zone Release after confirmed destination switches example-wild to hetzner.
		relConfirmed, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
			ZoneBatch: true, BatchId: batchID2,
		}))
		if err != nil {
			t.Fatalf("whole-zone release after confirmation: %v", err)
		}
		if got := ms.applyChange(t, relConfirmed.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply release after confirmation: %s (%s)", got.GetState(), got.GetError())
		}
		if got := ms.certSpec(t, "example-wild").GetDnsProvider(); got != "hetzner" {
			t.Fatalf("example-wild provider after confirmed release = %q, want hetzner", got)
		}
	})
}

// W4: certificate-only changes run move checks via PlanWithCertificates. While
// an active zone batch runs, editing a moving certificate to become multi-zone,
// moving it off the zone, or switching its dns_provider before public DNS
// confirms the destination is refused; staying single-zone on source, deleting
// the certificate, or switching to to_provider once confirmed is allowed.
func TestWildcardW4CertificateOnlyEditsGuardedDuringActiveBatch(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDomain = "app.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		apply(t, ms.person, propose(t, ms.person, "Add example.org to cloudflare", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "cloudflare"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
				Provider: dnsprovider.Cloudflare, ApiToken: dnsToken, Zones: []string{"example.com", "example.org"}, Projects: []string{ms.project},
			}}},
		}))
		ms.addSharedCert(t, "example-wild", "cloudflare", []string{"*.example.com"}, []string{ms.project})
		ms.addSharedCert(t, "disposable-wild", "cloudflare", []string{"*.example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "app", appDomain)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("batch start: %v", err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start: %s (%s)", got.GetState(), got.GetError())
		}
		_ = ms.traffic(t, appDomain, true)

		proposeCert := func(summary, name string, spec *resourcev1.DnsCertificate) (*dockwellv1.Change, error) {
			ed := &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Name: name},
				Delete:   spec == nil,
			}
			if spec != nil {
				ed.Spec = &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: spec}}
			}
			res, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: summary,
				Edits:   []*dockwellv1.Edit{ed},
			}))
			if err != nil {
				return nil, err
			}
			return res.Msg.GetChange(), nil
		}

		// 1. Refuse adding *.example.org (multi-zone) to a moving certificate.
		if _, err := proposeCert("Make multi-zone", "example-wild", &resourcev1.DnsCertificate{
			Domains: []string{"*.example.com", "*.example.org"}, DnsProvider: "cloudflare", Projects: []string{ms.project},
		}); err == nil || !strings.Contains(err.Error(), "outside example.com") {
			t.Fatalf("cert-only multi-zone edit = %v, want refusal", err)
		}

		// 2. Refuse switching a moving certificate to hetzner before destination is confirmed.
		if _, err := proposeCert("Early switch to hetzner", "example-wild", &resourcev1.DnsCertificate{
			Domains: []string{"*.example.com"}, DnsProvider: "hetzner", Projects: []string{ms.project},
		}); err == nil || !strings.Contains(err.Error(), "before public DNS confirms") {
			t.Fatalf("cert-only early switch to hetzner = %v, want refusal", err)
		}

		// 3. Refuse moving a moving certificate completely off example.com.
		if _, err := proposeCert("Move off zone", "example-wild", &resourcev1.DnsCertificate{
			Domains: []string{"*.example.org"}, DnsProvider: "cloudflare", Projects: []string{ms.project},
		}); err == nil || !strings.Contains(err.Error(), "move off example.com") {
			t.Fatalf("cert-only move off zone = %v, want refusal", err)
		}

		// 4. Refuse creating a brand-new multi-zone cert covering example.com + example.org.
		if _, err := proposeCert("New multi-zone", "bad-multi", &resourcev1.DnsCertificate{
			Domains: []string{"*.example.com", "*.example.org"}, DnsProvider: "cloudflare", Projects: []string{ms.project},
		}); err == nil || !strings.Contains(err.Error(), "outside example.com") {
			t.Fatalf("new multi-zone cert during batch = %v, want refusal", err)
		}

		// 5. Allow single-zone edit staying on cloudflare (adding example.com apex).
		chKeep, err := proposeCert("Add apex", "example-wild", &resourcev1.DnsCertificate{
			Domains: []string{"*.example.com", "example.com"}, DnsProvider: "cloudflare", Projects: []string{ms.project},
		})
		if err != nil {
			t.Fatalf("single-zone cert edit refused: %v", err)
		}
		if got := ms.applyChange(t, chKeep); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply single-zone cert edit: %s (%s)", got.GetState(), got.GetError())
		}

		// 6. Allow deleting a moving certificate.
		chDel, err := proposeCert("Delete disposable cert", "disposable-wild", nil)
		if err != nil {
			t.Fatalf("delete moving cert refused: %v", err)
		}
		if got := ms.applyChange(t, chDel); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply delete moving cert: %s (%s)", got.GetState(), got.GetError())
		}

		// U4: add a second member route so we can test raw partial release and
		// raw member deletion paired with switching example-wild to hetzner
		// during split delegation (before destination confirmation). Both MUST
		// be refused.
		const apiDomain = "api.example.com"
		ms.seedLiveFleetDomainOnCloudflare(t, "api", apiDomain)
		ms.answersAt(cftest.DefaultNameservers, apiDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, apiDomain, first, second)
		batchID := ms.traffic(t, appDomain, true).GetDnsMove().GetBatch().GetId()
		joinResp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:    apiDomain,
			Action:    dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH,
			ZoneBatch: true,
			BatchId:   batchID,
		}))
		if err != nil {
			t.Fatalf("join api: %v", err)
		}
		if got := ms.applyChange(t, joinResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply join api: %s (%s)", got.GetState(), got.GetError())
		}
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:       dnsproviders.DelegationSplit,
			Nameservers: append(slices.Clone(cftest.DefaultNameservers[:1]), dnsproviders.HetznerDefaultNameservers[0]),
			ParentTTL:   60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)

		earlySwitchCertEdit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Name: "example-wild"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: &resourcev1.DnsCertificate{
				Domains: []string{"*.example.com", "example.com"}, DnsProvider: "hetzner", Projects: []string{ms.project},
			}}},
		}
		// U4a: raw change releasing one member route while switching moving cert to hetzner before confirmation.
		if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Partial release + early cert switch",
			Edits: []*dockwellv1.Edit{
				{
					Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "api"},
					Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
						Domain: apiDomain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
						Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true},
					}}},
					Servers: []string{ms.server, ms.second},
				},
				earlySwitchCertEdit,
			},
		})); err == nil || !strings.Contains(err.Error(), "before public DNS confirms") {
			t.Fatalf("U4 partial release + early cert switch = %v, want refusal before confirmation", err)
		}
		// U4b: raw change deleting one member route while switching moving cert to hetzner before confirmation.
		if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Delete member + early cert switch",
			Edits: []*dockwellv1.Edit{
				{
					Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "api"},
					Delete:   true,
				},
				earlySwitchCertEdit,
			},
		})); err == nil || !strings.Contains(err.Error(), "before public DNS confirms") {
			t.Fatalf("U4 member delete + early cert switch = %v, want refusal before confirmation", err)
		}

		// 7. Once public DNS confirms Hetzner, switching example-wild to hetzner is allowed.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.advance(time.Minute)
		_ = ms.traffic(t, appDomain, true)

		chSwitch, err := proposeCert("Switch to hetzner after confirmation", "example-wild", &resourcev1.DnsCertificate{
			Domains: []string{"*.example.com", "example.com"}, DnsProvider: "hetzner", Projects: []string{ms.project},
		})
		if err != nil {
			t.Fatalf("post-confirmation cert switch refused: %v", err)
		}
		if got := ms.applyChange(t, chSwitch); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply post-confirmation cert switch: %s (%s)", got.GetState(), got.GetError())
		}
	})
}

// W7: the install-admin requirement for starting or cancelling a zone move that
// carries a shared certificate is enforced in checkBatchScopeRules too (covering
// raw ProposeChange Start/Cancel and UndoChange of Start), while JOIN_BATCH of
// a developer's own late route onto an active batch remains allowed.
func TestWildcardW7AdminEnforcedOnRawStartCancelUndoWhileJoinAllowed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDomain, lateDomain = "app.example.com", "late.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		ms.addSharedCert(t, "example-wild", "cloudflare", []string{"*.example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "app", appDomain)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		aliceCtx := changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
			UserID: "usr_alice",
			Grants: []store.Grant{{ProjectID: ms.project, Role: store.RoleDeveloper}},
		}))

		// 1. Raw batch Start by Alice (who holds the ONLY route in example.com) is refused with PermissionDenied.
		if _, err := ms.dom.Changes.ProposeChange(aliceCtx, connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Raw batch start by developer",
			Edits: []*dockwellv1.Edit{{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "app"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain:  appDomain,
					Service: "web",
					Port:    8080,
					Fleet:   &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{
						Provider: "cloudflare",
						Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
						Move: &resourcev1.RouteDnsMove{
							Provider: "hetzner",
							Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
							BatchId:  "dmb_raw_start",
						},
					},
				}}},
				Servers: []string{ms.server, ms.second},
			}},
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Alice raw batch Start = %v, want PermissionDenied", err)
		}

		// 2. Admin starts the zone batch legitimately.
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("admin batch start: %v", err)
		}
		appliedStart := ms.applyChange(t, start.Msg.GetChange())
		if appliedStart.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start: %s (%s)", appliedStart.GetState(), appliedStart.GetError())
		}
		batchID := ms.traffic(t, appDomain, true).GetDnsMove().GetBatch().GetId()

		// 3. Alice cannot Undo Admin's Start change (even though she holds every edited route).
		if _, err := ms.dom.Changes.UndoChange(aliceCtx, connect.NewRequest(&dockwellv1.UndoChangeRequest{
			Id: appliedStart.GetId(),
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Alice UndoChange of Start = %v, want PermissionDenied", err)
		}

		// 4. Alice cannot raw-propose a batch Cancel either.
		if _, err := ms.dom.Changes.ProposeChange(aliceCtx, connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Raw cancel by developer",
			Edits: []*dockwellv1.Edit{{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "app"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain:  appDomain,
					Service: "web",
					Port:    8080,
					Fleet:   &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{
						Provider: "cloudflare",
						Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
					},
				}}},
				Servers: []string{ms.server, ms.second},
			}},
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Alice raw batch Cancel = %v, want PermissionDenied", err)
		}

		// 5. Alice CAN still JOIN_BATCH her own late route onto the active batch.
		ms.seedLiveFleetDomainOnCloudflare(t, "late", lateDomain)
		ms.answersAt(cftest.DefaultNameservers, lateDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, lateDomain, first, second)
		joinResp, err := ms.dom.PlanDnsProviderMove(aliceCtx, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:    lateDomain,
			Action:    dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH,
			ZoneBatch: true,
			BatchId:   batchID,
		}))
		if err != nil {
			t.Fatalf("Alice JOIN_BATCH refused: %v", err)
		}
		appliedJoin := ms.applyChange(t, joinResp.Msg.GetChange())
		if appliedJoin.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply Alice JOIN_BATCH: %s (%s)", appliedJoin.GetState(), appliedJoin.GetError())
		}

		// 6. U3: Alice's Undo of her own JOIN_BATCH on an active batch carrying
		// a shared certificate gets the batch-completeness refusal (not the
		// admin shared-certificate refusal) because app.example.com remains active.
		if _, err := ms.dom.Changes.UndoChange(aliceCtx, connect.NewRequest(&dockwellv1.UndoChangeRequest{
			Id: appliedJoin.GetId(),
		})); err == nil || !strings.Contains(err.Error(), "cancels together") || strings.Contains(err.Error(), "shared certificate") {
			t.Fatalf("Alice UndoChange of JOIN_BATCH = %v, want batch-completeness refusal without shared-certificate wording", err)
		}
	})
}

type failingZonesRecordAPI struct {
	dnsproviders.RecordAPI
	fail *atomic.Bool
}

func (a failingZonesRecordAPI) Zones(ctx context.Context) ([]dnsproviders.Zone, error) {
	if a.fail.Load() {
		return nil, errors.New("token revoked")
	}
	return a.RecordAPI.Zones(ctx)
}

// U3: when shared-certificate verification cannot read a second same-kind
// connection (cloudflare-b), Start and Cancel (both DomainService and raw
// ProposeChange) refuse with the specific "couldn't read" refusal (naming the
// connection for admins, hiding it for developers) rather than claiming the
// zone "includes a shared certificate" or "affects a shared certificate".
func TestWildcardU3UnreadableCertificateCheckRefusesWithCause(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		var failB atomic.Bool
		const deadTokenB = "cf-dead-b-token-0123456789abcdefghijkl"
		otherCF := cftest.New(deadTokenB, "example.com")
		otherCFSrv := httptest.NewServer(otherCF)
		t.Cleanup(otherCFSrv.Close)

		ms := newDNSMoveStandOn(t, backend, func(_ *dnsMoveStand, srv *Server) {
			origCF := srv.publisher.Providers.Cloudflare
			srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
				if token == deadTokenB {
					return failingZonesRecordAPI{
						RecordAPI: zoneIDRemapAPI{
							RecordAPI: &dnsproviders.Cloudflare{Token: token, Base: otherCFSrv.URL, Client: otherCFSrv.Client()},
							suffix:    "-other-acct",
						},
						fail: &failB,
					}
				}
				return origCF(token)
			}
		})
		const appDomain = "app.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		// Connect cloudflare-b (same Cloudflare kind, different account/zone ID)
		// and attach a shared cert to it while cloudflare-b still works;
		// example.com on cloudflare itself has NO shared certificate.
		apply(t, ms.person, propose(t, ms.person, "Connect cloudflare-b", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: "cloudflare-b"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: &resourcev1.DnsProvider{
				Provider: dnsprovider.Cloudflare, ApiToken: deadTokenB, Zones: []string{"example.com"}, Projects: []string{ms.project},
			}}},
		}))
		ms.addSharedCert(t, "other-conn-wild", "cloudflare-b", []string{"*.example.com"}, []string{ms.project})
		ms.seedLiveFleetDomainOnCloudflare(t, "app", appDomain)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first, second)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		aliceCtx := changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
			UserID: "usr_alice",
			Grants: []store.Grant{{ProjectID: ms.project, Role: store.RoleDeveloper}},
		}))

		// Break cloudflare-b's token so ClassifyZoneCertificates returns Unreadable.
		failB.Store(true)

		// 1. Start through DomainService: admin sees cloudflare-b + token fix; developer sees couldn't read (not "includes a shared certificate").
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		})); err == nil || !strings.Contains(err.Error(), "couldn't read") || !strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("admin DomainService Start with unreadable cloudflare-b = %v, want couldn't read naming cloudflare-b", err)
		}
		if _, err := ms.dom.PlanDnsProviderMove(aliceCtx, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		})); err == nil || !strings.Contains(err.Error(), "couldn't read") || strings.Contains(err.Error(), "includes a shared certificate") || strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("developer DomainService Start with unreadable cloudflare-b = %v, want non-admin couldn't read refusal", err)
		}

		// 2. Raw Start through ProposeChange: same distinction, never ErrNeedsRole/"includes a shared certificate".
		rawStartReq := connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Raw batch start",
			Edits: []*dockwellv1.Edit{{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "app"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: appDomain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{
						Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
						Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, BatchId: "dmb_u3_raw"},
					},
				}}},
				Servers: []string{ms.server, ms.second},
			}},
		})
		if _, err := ms.dom.Changes.ProposeChange(ms.admin, rawStartReq); err == nil || !strings.Contains(err.Error(), "couldn't read") || !strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("admin raw Start with unreadable cloudflare-b = %v, want couldn't read naming cloudflare-b", err)
		}
		if _, err := ms.dom.Changes.ProposeChange(aliceCtx, rawStartReq); err == nil || !strings.Contains(err.Error(), "couldn't read") || strings.Contains(err.Error(), "includes a shared certificate") || strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("developer raw Start with unreadable cloudflare-b = %v, want non-admin couldn't read refusal", err)
		}

		// 3. Recover cloudflare-b, start the batch cleanly as admin, then break cloudflare-b again to test Cancel.
		failB.Store(false)
		ms.advance(31 * time.Second)
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("admin batch start after recovery: %v", err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply start: %s (%s)", got.GetState(), got.GetError())
		}
		_ = ms.traffic(t, appDomain, true)

		failB.Store(true)
		ms.advance(31 * time.Second)

		// DomainService Cancel: admin gets cloudflare-b + fix; developer gets couldn't read (not "affects a shared certificate").
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
			ZoneBatch: true,
		})); err == nil || !strings.Contains(err.Error(), "couldn't read") || !strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("admin DomainService Cancel with unreadable cloudflare-b = %v, want couldn't read naming cloudflare-b", err)
		}
		if _, err := ms.dom.PlanDnsProviderMove(aliceCtx, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
			ZoneBatch: true,
		})); err == nil || !strings.Contains(err.Error(), "couldn't read") || strings.Contains(err.Error(), "affects a shared certificate") || strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("developer DomainService Cancel with unreadable cloudflare-b = %v, want non-admin couldn't read refusal", err)
		}

		// Raw Cancel through ProposeChange: same distinction.
		rawCancelReq := connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Raw batch cancel",
			Edits: []*dockwellv1.Edit{{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "app"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: appDomain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				}}},
				Servers: []string{ms.server, ms.second},
			}},
		})
		if _, err := ms.dom.Changes.ProposeChange(ms.admin, rawCancelReq); err == nil || !strings.Contains(err.Error(), "couldn't read") || !strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("admin raw Cancel with unreadable cloudflare-b = %v, want couldn't read naming cloudflare-b", err)
		}
		if _, err := ms.dom.Changes.ProposeChange(aliceCtx, rawCancelReq); err == nil || !strings.Contains(err.Error(), "couldn't read") || strings.Contains(err.Error(), "affects a shared certificate") || strings.Contains(err.Error(), "cloudflare-b") {
			t.Fatalf("developer raw Cancel with unreadable cloudflare-b = %v, want non-admin couldn't read refusal", err)
		}
	})
}
