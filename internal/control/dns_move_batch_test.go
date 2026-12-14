// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"encoding/json"
	"errors"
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
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func (ms *dnsMoveStand) batchRow(t *testing.T, id string) store.DNSMoveBatch {
	t.Helper()
	var row store.DNSMoveBatch
	err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		var err error
		row, err = tx.DNSMoveBatchOf(t.Context(), id)
		return err
	})
	if err != nil {
		t.Fatalf("read batch %s: %v", id, err)
	}
	return row
}

func (ms *dnsMoveStand) probedThroughAll(t *testing.T, d time.Duration, domains ...string) {
	t.Helper()
	ms.advance(d)
	at := ms.curTime()
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		for _, domain := range domains {
			row, err := tx.DNSProviderMoveOf(t.Context(), domain)
			if err != nil {
				return err
			}
			row.DelegationConfirmedAt, row.DelegationObservedAt, row.DSConfirmedAt, row.CheckedAt = &at, &at, &at, &at
			if err := tx.PutDNSProviderMove(t.Context(), row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func hostAccessKinds(c *dockwellv1.Change) []dockwellv1.HostAccessKind {
	var kinds []dockwellv1.HostAccessKind
	for _, sp := range c.GetPlan().GetServers() {
		for _, st := range sp.GetSteps() {
			for _, a := range st.GetHostAccess() {
				kinds = append(kinds, a.GetKind())
			}
		}
	}
	return kinds
}

// ADR 0138, section 8, part c: a fleet domain and a single-server proxied domain
// in one zone move together under one Start review and passkey, show one batch
// entry with copyable nameservers once every member is dual-published, hold
// Finish with a clear reason while one member cannot verify, refresh every
// member in parallel on one check, and Finish together under one review and
// passkey once every member verifies and clears its quiet period.
func TestZoneBatchMovesFleetAndSingleServerDomainsTogether(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const fleetDomain, singleDomain = "app.example.com", "api.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		// Publish fleet domain (OWN_HTTPS on 2 servers) and single-server proxied domain (PROXY on 1 server).
		ms.seedLiveFleetDomainOnCloudflare(t, "app", fleetDomain)
		ms.publishOnOne(t, "api", singleDomain, resourcev1.RouteWay_ROUTE_WAY_PROXY)

		ms.answersAt(cftest.DefaultNameservers, fleetDomain, first, second)
		ms.answersAt(cftest.DefaultNameservers, singleDomain, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Before Start, Traffic path previews both domains in example.com.
		pre, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: fleetDomain}))
		if err != nil {
			t.Fatal(err)
		}
		preview := pre.Msg.GetZoneBatchPreview()
		if preview == nil || preview.GetZone() != "example.com" || !preview.GetCanAct() ||
			!slices.Equal(preview.GetDomains(), []string{singleDomain, fleetDomain}) || preview.GetHiddenDomains() != 0 {
			t.Fatalf("pre-start zone batch preview = %+v", preview)
		}

		// Start the zone batch: one change, one review listing both routes, one unproxy passkey.
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain:      fleetDomain,
			Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
			ZoneBatch:   true,
		}))
		if err != nil {
			t.Fatalf("PlanDnsProviderMove START batch: %v", err)
		}
		startChange := start.Msg.GetChange()
		if len(startChange.GetPlan().GetResources()) != 2 {
			t.Fatalf("batch Start planned resource count = %d, want 2 (fleet + single-server)", len(startChange.GetPlan().GetResources()))
		}
		if kinds := hostAccessKinds(startChange); !slices.Contains(kinds, dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_UNPROXY) {
			t.Fatalf("batch Start passkey kinds = %v, want DNS_UNPROXY for proxied member", kinds)
		}
		if got := ms.applyChange(t, startChange); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply batch Start: %s (%s)", got.GetState(), got.GetError())
		}

		// Both domains share the same batch_id and reach DUAL_PUBLISHED.
		fleetRow := ms.evaluate(t, fleetDomain)
		singleRow := ms.evaluate(t, singleDomain)
		batchID := fleetRow.BatchID
		if batchID == "" || singleRow.BatchID != batchID {
			t.Fatalf("batch IDs mismatch: fleet=%q single=%q", fleetRow.BatchID, singleRow.BatchID)
		}
		if fleetRow.Phase != store.DNSMoveDualPublished || singleRow.Phase != store.DNSMoveDualPublished {
			t.Fatalf("phases after Start: fleet=%s single=%s", fleetRow.Phase, singleRow.Phase)
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchActive || b.Zone != "example.com" {
			t.Fatalf("batch row after Start = %+v", b)
		}

		// ListTrafficPaths returns one batch entry with both members and destination nameservers once.
		listed, err := ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Msg.GetMoveBatches()) != 1 {
			t.Fatalf("ListTrafficPaths move_batches = %d, want 1", len(listed.Msg.GetMoveBatches()))
		}
		batchProto := listed.Msg.GetMoveBatches()[0]
		if batchProto.GetId() != batchID || len(batchProto.GetMembers()) != 2 ||
			len(batchProto.GetExpectedNameservers()) == 0 || !batchProto.GetCanCancel() || batchProto.GetCanFinish() {
			t.Fatalf("batch proto after Start = %+v", batchProto)
		}
		memberByName := map[string]*dockwellv1.TrafficDnsMoveBatchMember{}
		for _, m := range batchProto.GetMembers() {
			memberByName[m.GetDomain()] = m
		}
		if memberByName[fleetDomain].GetOneServer() || !memberByName[singleDomain].GetOneServer() {
			t.Fatalf("one_server flags wrong: fleet=%v single=%v", memberByName[fleetDomain].GetOneServer(), memberByName[singleDomain].GetOneServer())
		}

		// Simulate a member still PLANNED: expected_nameservers must NOT be shown until every member is live.
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			r, err := tx.DNSProviderMoveOf(t.Context(), singleDomain)
			if err != nil {
				return err
			}
			r.Phase = store.DNSMovePlanned
			r.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_MISSING.String()
			return tx.PutDNSProviderMove(t.Context(), r)
		}); err != nil {
			t.Fatal(err)
		}
		tpPlanned, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: fleetDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if ns := tpPlanned.Msg.GetPath().GetDnsMove().GetBatch().GetExpectedNameservers(); len(ns) != 0 {
			t.Fatalf("expected_nameservers shown while %s is still PLANNED: %v", singleDomain, ns)
		}
		if ns := tpPlanned.Msg.GetPath().GetDnsMove().GetExpectedNameservers(); len(ns) != 0 {
			t.Fatalf("move expected_nameservers leaked while %s is still PLANNED: %v", singleDomain, ns)
		}
		// Re-evaluate singleDomain back to DUAL_PUBLISHED.
		ms.evaluate(t, singleDomain)

		// Registrar switches to Hetzner: fleet answers on every Hetzner NS, single-server misses one NS.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, fleetDomain, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers[:1], singleDomain, first)
		// Second Hetzner NS has no A record for singleDomain yet.
		ms.del.SetAuthoritative(dnsproviders.HetznerDefaultNameservers[1], singleDomain, "A", dnsproviders.AuthoritativeAnswer{
			Authoritative: true,
		})

		if r := ms.observeMove(t, fleetDomain, "destination"); r.Phase != store.DNSMoveVerified {
			t.Fatalf("fleet after switch = %+v, want verified", r)
		}
		if r := ms.observeMove(t, singleDomain, "destination"); r.Phase != store.DNSMoveDelegated {
			t.Fatalf("single with missing NS = %+v, want delegated", r)
		}

		// Batch Finish must be held and name the blocking member (all-or-nothing).
		tpBlocked, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: fleetDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if b := tpBlocked.Msg.GetPath().GetDnsMove().GetBatch(); b.GetCanFinish() || b.GetBlockingDomain() != singleDomain {
			t.Fatalf("batch while singleDomain unverified = %+v, want can_finish=false blocking=%s", b, singleDomain)
		}
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		})); err == nil || !strings.Contains(err.Error(), singleDomain) {
			t.Fatalf("batch Finish with unverified member = %v, want refusal naming %s", err, singleDomain)
		}
		// Single-domain Finish on the verified fleet member must also be refused by batch scope rules.
		ms.probedThrough(t, fleetDomain, 2*time.Minute)
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		})); err == nil || !strings.Contains(err.Error(), "zone move") {
			t.Fatalf("single-domain Finish on batch member = %v, want zone move refusal", err)
		}

		// Fix the second Hetzner NS for singleDomain; one admin force-check on fleetDomain refreshes BOTH members!
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, singleDomain, first)
		ms.advance(10 * time.Second)
		tpChecked, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{
			Domain: fleetDomain, CheckDnsMove: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if b := tpChecked.Msg.GetPath().GetDnsMove().GetBatch(); b.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED {
			t.Fatalf("after one Check again, batch phase = %s, want VERIFIED (batch=%+v)", b.GetPhase(), b)
		}

		// Fleet quiet period passed (2m), but proxied single-server still needs 300s (5m): Finish must wait.
		ms.probedThroughAll(t, 2*time.Minute, fleetDomain, singleDomain)
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		})); err == nil || !strings.Contains(err.Error(), "waiting until") {
			t.Fatalf("batch Finish during proxied member quiet period = %v, want waiting until", err)
		}

		// Advance past single-server proxied quiet wait -> Finish moves BOTH in one change & one passkey!
		ms.probedThroughAll(t, 5*time.Minute, fleetDomain, singleDomain)
		finish, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("PlanDnsProviderMove FINISH batch: %v", err)
		}
		finishChange := finish.Msg.GetChange()
		if len(finishChange.GetPlan().GetResources()) != 2 {
			t.Fatalf("batch Finish planned resource count = %d, want 2", len(finishChange.GetPlan().GetResources()))
		}
		if kinds := hostAccessKinds(finishChange); !slices.Contains(kinds, dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_MOVE_DELETE) {
			t.Fatalf("batch Finish passkey kinds = %v, want DNS_MOVE_DELETE", kinds)
		}
		if got := ms.applyChange(t, finishChange); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply batch Finish: %s (%s)", got.GetState(), got.GetError())
		}

		// Old Cloudflare records deleted for both; Hetzner keeps live records for both; batch marked finished.
		for _, dom := range []string{fleetDomain, singleDomain} {
			if slices.ContainsFunc(ms.cf.Records("example.com"), func(r cftest.Record) bool { return r.Name == dom }) {
				t.Fatalf("Cloudflare still holds %s after batch Finish", dom)
			}
			if got := ms.hzARecords(dom); len(got) == 0 {
				t.Fatalf("Hetzner lost %s after batch Finish", dom)
			}
			if r := ms.moveRow(t, dom); r.Phase != store.DNSMoveFinished {
				t.Fatalf("%s move row after Finish = %s, want finished", dom, r.Phase)
			}
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchFinished {
			t.Fatalf("batch phase after Finish = %s, want finished", b.Phase)
		}
		afterList, err := ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(afterList.Msg.GetMoveBatches()) != 0 {
			t.Fatalf("ListTrafficPaths still lists finished batch: %+v", afterList.Msg.GetMoveBatches())
		}
	})
}

// ADR 0138, section 8, part c: joining unjoined domains mid-batch, auto-joining
// single-domain Start to the same destination, deleting a member mid-batch, and
// cancelling the whole batch safely once delegation confirms the source and clears
// any cancel quiet period.
func TestZoneBatchCancelAndMidBatchJoinLeave(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDomain, apiDomain, blogDomain, docsDomain = "app.example.com", "api.example.com", "blog.example.com", "docs.example.com"
		first := ms.addrs[ms.server].String()
		second := ms.addrs[ms.second].String()

		ms.seedLiveFleetDomainOnCloudflare(t, "app", appDomain)
		ms.publishOnOne(t, "api", apiDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, appDomain, first, second)
		ms.answersAt(cftest.DefaultNameservers, apiDomain, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, appDomain).BatchID
		ms.evaluate(t, apiDomain)

		// Single-domain Cancel on a batch member must be refused.
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
		})); err == nil || !strings.Contains(err.Error(), "zone move") {
			t.Fatalf("single-domain Cancel on batch member = %v, want refusal", err)
		}

		// Publish blog.example.com after Start -> appears in unjoined_domains and zone_batch_preview.active_batch_id.
		ms.publishOnOne(t, "blog", blogDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, blogDomain, first)

		tpBlog, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: blogDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if p := tpBlog.Msg.GetZoneBatchPreview(); p == nil || p.GetActiveBatchId() != batchID || p.GetActiveToProvider() != "hetzner" {
			t.Fatalf("unjoined domain preview = %+v, want active_batch_id=%s", p, batchID)
		}
		tpApp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(tpApp.Msg.GetPath().GetDnsMove().GetBatch().GetUnjoinedDomains(), []string{blogDomain}) {
			t.Fatalf("unjoined_domains = %v, want [%s]", tpApp.Msg.GetPath().GetDnsMove().GetBatch().GetUnjoinedDomains(), blogDomain)
		}

		// JOIN_BATCH adds blog.example.com in one reviewed change.
		joinPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("JOIN_BATCH: %v", err)
		}
		if got := ms.applyChange(t, joinPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply JOIN_BATCH: %s (%s)", got.GetState(), got.GetError())
		}
		if r := ms.evaluate(t, blogDomain); r.BatchID != batchID || r.Phase != store.DNSMoveDualPublished {
			t.Fatalf("joined domain row = %+v", r)
		}

		// Single-domain START on docs.example.com to the same destination auto-joins the active batch.
		ms.publishOnOne(t, "docs", docsDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, docsDomain, first)
		autoJoin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: docsDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatalf("auto-join START: %v", err)
		}
		if got := ms.applyChange(t, autoJoin.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply auto-join START: %s (%s)", got.GetState(), got.GetError())
		}
		if r := ms.evaluate(t, docsDomain); r.BatchID != batchID {
			t.Fatalf("auto-joined domain batch_id = %q, want %q", r.BatchID, batchID)
		}

		// Deleting docs.example.com mid-batch removes its records and leaves the remaining 3 active.
		del := ms.applyChange(t, propose(t, ms.person, "Remove "+docsDomain, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "docs"}, Delete: true,
		}))
		if del.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("delete %s: %s (%s)", docsDomain, del.GetState(), del.GetError())
		}
		if r := ms.moveRow(t, docsDomain); store.IsActiveDNSMovePhase(r.Phase) {
			t.Fatalf("deleted member still active: %+v", r)
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchActive {
			t.Fatalf("batch terminated with 3 members left: %+v", b)
		}

		// Switch delegation to destination -> batch Cancel must be refused (D2).
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.observeMove(t, appDomain, "destination")
		ms.observeMove(t, apiDomain, "destination")
		ms.observeMove(t, blogDomain, "destination")
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, ZoneBatch: true, BatchId: batchID,
		})); err == nil {
			t.Fatal("batch Cancel succeeded while delegated to destination")
		}

		// Return delegation to source -> held by cancel quiet wait, then Cancel returns all 3 in one change & passkey.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.observeMove(t, appDomain, "source")
		ms.observeMove(t, apiDomain, "source")
		ms.observeMove(t, blogDomain, "source")
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, ZoneBatch: true, BatchId: batchID,
		})); err == nil {
			t.Fatal("batch Cancel succeeded before cancel quiet wait expired")
		}

		ms.probedThroughAll(t, 3*time.Minute, appDomain, apiDomain, blogDomain)
		cancelPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("PlanDnsProviderMove CANCEL batch: %v", err)
		}
		cancelChange := cancelPlan.Msg.GetChange()
		if len(cancelChange.GetPlan().GetResources()) != 3 {
			t.Fatalf("batch Cancel planned resource count = %d, want 3", len(cancelChange.GetPlan().GetResources()))
		}
		if kinds := hostAccessKinds(cancelChange); !slices.Contains(kinds, dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_CANCEL_DELETE) {
			t.Fatalf("batch Cancel passkey kinds = %v, want DNS_CANCEL_DELETE", kinds)
		}
		if got := ms.applyChange(t, cancelChange); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply batch Cancel: %s (%s)", got.GetState(), got.GetError())
		}
		for _, dom := range []string{appDomain, apiDomain, blogDomain} {
			if got := ms.hzARecords(dom); len(got) != 0 {
				t.Fatalf("Hetzner still holds %s after batch Cancel: %+v", dom, got)
			}
			if !slices.ContainsFunc(ms.cf.Records("example.com"), func(r cftest.Record) bool { return r.Name == dom }) {
				t.Fatalf("Cloudflare lost %s after batch Cancel", dom)
			}
			if r := ms.moveRow(t, dom); r.Phase != store.DNSMoveCancelled {
				t.Fatalf("%s move row after Cancel = %s, want cancelled", dom, r.Phase)
			}
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchCancelled {
			t.Fatalf("batch phase after Cancel = %s, want cancelled", b.Phase)
		}
	})
}

// ADR 0138, section 8, part c: starting a zone batch adopts a domain already
// moving alone to the same destination (preserving its progress), refuses when
// a tunnel domain shares the zone, and refuses when a domain is moving to a
// different destination.
func TestZoneBatchAdoptsStandaloneAndRefusesTunnelOrOtherDestination(t *testing.T) {
	ms := newDNSMoveStand(t)
	const soloDomain, peerDomain = "solo.example.com", "peer.example.com"
	first := ms.addrs[ms.server].String()
	ms.publishOnOne(t, "solo", soloDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.publishOnOne(t, "peer", peerDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.answersAt(cftest.DefaultNameservers, soloDomain, first)
	ms.answersAt(cftest.DefaultNameservers, peerDomain, first)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})

	// Connect a second Hetzner account so we can test conflicting destination refusal.
	ms.addHetznerAccount(t, "hz-other-token", 9000, "example.com")
	apply(t, ms.person, propose(t, ms.person, "Connect second Hetzner", dnsEdit("hetzner-2", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: "hz-other-token", EveryProject: true,
	})))

	// Start solo.example.com moving standalone to hetzner.
	ms.moveAction(t, soloDomain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
	soloBefore := ms.evaluate(t, soloDomain)
	if soloBefore.Phase != store.DNSMoveDualPublished || soloBefore.BatchID != "" {
		t.Fatalf("solo standalone move = %+v", soloBefore)
	}

	// Starting a zone batch to a DIFFERENT destination (hetzner-2) must refuse.
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: peerDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner-2", ZoneBatch: true,
	})); err == nil || !strings.Contains(err.Error(), soloDomain) {
		t.Fatalf("batch Start to different provider = %v, want refusal naming %s", err, soloDomain)
	}

	// Starting a zone batch to the SAME destination (hetzner) adopts solo.example.com cleanly!
	ms.advance(30 * time.Second)
	adoptPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: peerDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
	}))
	if err != nil {
		t.Fatalf("batch Start adopting standalone move: %v", err)
	}
	if got := ms.applyChange(t, adoptPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply adopt Start: %s (%s)", got.GetState(), got.GetError())
	}
	soloAfter := ms.evaluate(t, soloDomain)
	peerAfter := ms.evaluate(t, peerDomain)
	if soloAfter.BatchID == "" || peerAfter.BatchID != soloAfter.BatchID {
		t.Fatalf("adopted batch IDs: solo=%q peer=%q", soloAfter.BatchID, peerAfter.BatchID)
	}
	if !soloAfter.StartedAt.Equal(soloBefore.StartedAt) {
		t.Fatalf("adopting solo reset StartedAt: before=%v after=%v", soloBefore.StartedAt, soloAfter.StartedAt)
	}

	// Cancel that batch, add a tunnel domain in example.com, and confirm batch Start refuses tunnels.
	cancelPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: peerDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, ZoneBatch: true, BatchId: soloAfter.BatchID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, cancelPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("Cancel adopted batch: %s (%s)", got.GetState(), got.GetError())
	}
	tunnelEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "tun"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: "tun.example.com", Service: "web", Port: 8080, Tls: "off",
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, Tunnel: webOne},
		}}},
		Servers: []string{ms.server},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Publish tunnel domain", tunnelEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish tunnel: %s (%s)", got.GetState(), got.GetError())
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: peerDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
	})); err == nil || !strings.Contains(err.Error(), "tunnel") {
		t.Fatalf("batch Start with tunnel in zone = %v, want tunnel refusal", err)
	}
}

// ADR 0138, section 8, part c: a zone batch spanning several projects requires
// an install admin or a caller with access to every project in the batch, and
// never leaks domain names from projects the caller cannot view.
func TestZoneBatchPermissionsAndCrossProjectPrivacy(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDomain, shopDomain = "app.example.com", "shop.example.com"
		first := ms.addrs[ms.server].String()

		// Create a second project "shop" with its own environment, service, and route in example.com.
		apply(t, ms.person, propose(t, ms.person, "Create shop project",
			&dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "shop"},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
			},
		))
		var shopProjID string
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			list, err := tx.ListKind(t.Context(), "project")
			for _, p := range list {
				if p.Name == "shop" {
					shopProjID = p.ID
				}
			}
			return err
		}); err != nil || shopProjID == "" {
			t.Fatalf("find shop project: id=%q err=%v", shopProjID, err)
		}
		apply(t, ms.person, propose(t, ms.person, "Create shop env",
			&dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: "environment", Scope: shopProjID, Name: "prod"},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{}}},
			},
		))
		var shopEnvID string
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			list, err := tx.ListKind(t.Context(), "environment")
			for _, e := range list {
				if e.Scope == shopProjID && e.Name == "prod" {
					shopEnvID = e.ID
				}
			}
			return err
		}); err != nil || shopEnvID == "" {
			t.Fatalf("find shop env: id=%q err=%v", shopEnvID, err)
		}
		// Allow Cloudflare to serve every project so both projects can publish in example.com.
		applyConfirmed(t, ms.person, propose(t, ms.person, "Share Cloudflare across projects", dnsEdit("cloudflare", &resourcev1.DnsProvider{
			Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, EveryProject: true,
		})))
		apply(t, ms.person, propose(t, ms.person, "Deploy shop app",
			&dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Scope: shopEnvID, Name: "shop"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
					Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
				}}},
				Servers: []string{ms.server},
			},
		))
		ms.publishOnOne(t, "app", appDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		shopRoute := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: shopEnvID, Name: "shop"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: shopDomain, Service: "shop", Port: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+shopDomain, shopRoute)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish %s: %s (%s)", shopDomain, got.GetState(), got.GetError())
		}
		ms.answersAt(cftest.DefaultNameservers, appDomain, first)
		ms.answersAt(cftest.DefaultNameservers, shopDomain, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		devOnlyA := changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
			UserID: "usr_dev_a",
			Grants: []store.Grant{{ProjectID: ms.project, Role: store.RoleDeveloper}},
		}))
		devBoth := changes.AsDockwell(place.WithCaller(t.Context(), place.Caller{
			UserID: "usr_dev_both",
			Grants: []store.Grant{
				{ProjectID: ms.project, Role: store.RoleDeveloper},
				{ProjectID: shopProjID, Role: store.RoleDeveloper},
			},
		}))

		// Developer with access only to Project A sees hidden_domains=1 (no name leak) and can_act=false.
		preA, err := ms.dom.GetTrafficPath(devOnlyA, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if p := preA.Msg.GetZoneBatchPreview(); p == nil || !slices.Equal(p.GetDomains(), []string{appDomain}) || p.GetHiddenDomains() != 1 || p.GetCanAct() {
			t.Fatalf("Project-A-only preview = %+v, want [app.example.com] + hidden=1 + can_act=false", p)
		}
		if _, err := ms.dom.PlanDnsProviderMove(devOnlyA, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Project-A-only batch Start = %v, want PermissionDenied", err)
		}

		// Developer with access to BOTH projects sees both domains, can_act=true, and can Start!
		preBoth, err := ms.dom.GetTrafficPath(devBoth, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if p := preBoth.Msg.GetZoneBatchPreview(); p == nil || !slices.Equal(p.GetDomains(), []string{appDomain, shopDomain}) || p.GetHiddenDomains() != 0 || !p.GetCanAct() {
			t.Fatalf("Both-projects preview = %+v", p)
		}
		startBoth, err := ms.dom.PlanDnsProviderMove(devBoth, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("Both-projects batch Start: %v", err)
		}
		if got := ms.applyChange(t, startBoth.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply Both-projects Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, appDomain).BatchID
		ms.evaluate(t, shopDomain)

		// While shopDomain is blocking Finish (missing answer on Hetzner), Project-A-only developer
		// must NOT see shop.example.com in members or blocking_domain!
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first)
		ms.del.SetAuthoritative(dnsproviders.HetznerDefaultNameservers[0], shopDomain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true})
		ms.del.SetAuthoritative(dnsproviders.HetznerDefaultNameservers[1], shopDomain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true})
		ms.observeMove(t, appDomain, "destination")
		ms.observeMove(t, shopDomain, "destination")

		listA, err := ms.dom.ListTrafficPaths(devOnlyA, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(listA.Msg.GetMoveBatches()) != 1 {
			t.Fatalf("Project-A-only move_batches = %d, want 1", len(listA.Msg.GetMoveBatches()))
		}
		bA := listA.Msg.GetMoveBatches()[0]
		if len(bA.GetMembers()) != 1 || bA.GetMembers()[0].GetDomain() != appDomain || bA.GetHiddenMembers() != 1 ||
			bA.GetCanAct() || bA.GetBlockingDomain() != "" {
			t.Fatalf("Project-A-only batch leaked cross-project info: %+v", bA)
		}

		// Fix shopDomain, pass quiet period: Project-A-only developer still cannot Finish,
		// while Both-projects developer CAN Finish!
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, shopDomain, first)
		ms.observeMove(t, shopDomain, "destination")
		ms.probedThroughAll(t, 3*time.Minute, appDomain, shopDomain)

		if _, err := ms.dom.PlanDnsProviderMove(devOnlyA, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Project-A-only batch Finish = %v, want PermissionDenied", err)
		}
		// Admin-only release_without_delete is still denied to non-admin devBoth.
		if _, err := ms.dom.PlanDnsProviderMove(devBoth, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID, ReleaseWithoutDelete: true,
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("non-admin release_without_delete Finish = %v, want PermissionDenied", err)
		}
		finishBoth, err := ms.dom.PlanDnsProviderMove(devBoth, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("Both-projects batch Finish: %v", err)
		}
		if got := ms.applyChange(t, finishBoth.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply Both-projects Finish: %s (%s)", got.GetState(), got.GetError())
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchFinished {
			t.Fatalf("batch phase = %s, want finished", b.Phase)
		}
	})
}

// ADR 0138, section 8, part c: batch Start refuses hand-made conflicting records
// at the destination with structured domain metadata so an admin can pass
// domain_takes_over, and an admin can release DNS management for the whole batch.
func TestZoneBatchTakeOverAndRelease(t *testing.T) {
	ms := newDNSMoveStand(t)
	const aDomain, bDomain = "a.example.com", "b.example.com"
	first := ms.addrs[ms.server].String()
	ms.publishOnOne(t, "a", aDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.publishOnOne(t, "b", bDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.answersAt(cftest.DefaultNameservers, aDomain, first)
	ms.answersAt(cftest.DefaultNameservers, bDomain, first)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})

	// Seed a hand-made conflicting A record for b.example.com at Hetzner.
	ms.hz.AddRecord("example.com", "b", "A", "192.0.2.99", "", 60)

	// Start without domain_takes_over refuses with structured dns_move_destination_conflict naming b.example.com.
	_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: aDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_destination_conflict" || cerr.Meta().Get("Dockwell-Domain") != bDomain {
		t.Fatalf("batch Start with conflict = %v (meta=%v), want dns_move_destination_conflict for %s", err, cerr, bDomain)
	}
	var conflicts []struct {
		ID string `json:"id"`
	}
	if jerr := json.Unmarshal([]byte(cerr.Meta().Get("Dockwell-Conflict-Records")), &conflicts); jerr != nil || len(conflicts) != 1 {
		t.Fatalf("unmarshal Dockwell-Conflict-Records: %v (%q)", jerr, cerr.Meta().Get("Dockwell-Conflict-Records"))
	}

	// Retry with domain_takes_over for b.example.com -> succeeds in ONE review!
	startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain:      aDomain,
		Action:      dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
		DnsProvider: "hetzner",
		ZoneBatch:   true,
		DomainTakesOver: []*dockwellv1.DomainTakeOver{{
			Domain:    bDomain,
			TakesOver: []*resourcev1.TakeOver{{RecordId: conflicts[0].ID}},
		}},
	}))
	if err != nil {
		t.Fatalf("batch Start with domain_takes_over: %v", err)
	}
	if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply batch Start with takeover: %s (%s)", got.GetState(), got.GetError())
	}
	batchID := ms.evaluate(t, aDomain).BatchID
	ms.evaluate(t, bDomain)

	// Admin releases DNS management for the whole batch in one change.
	relPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: aDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE, ZoneBatch: true, BatchId: batchID,
	}))
	if err != nil {
		t.Fatalf("batch RELEASE: %v", err)
	}
	if got := ms.applyChange(t, relPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply batch RELEASE: %s (%s)", got.GetState(), got.GetError())
	}
	if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchReleased {
		t.Fatalf("batch phase after Release = %s, want released", b.Phase)
	}
}
