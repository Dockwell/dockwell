// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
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
		batchHeld := tpApp.Msg.GetPath().GetDnsMove().GetBatch()
		if !slices.Equal(batchHeld.GetUnjoinedDomains(), []string{blogDomain}) {
			t.Fatalf("unjoined_domains = %v, want [%s]", batchHeld.GetUnjoinedDomains(), blogDomain)
		}
		// Z1 + Z6: unjoined domain must hold ExpectedNameservers on both batch and member path,
		// set BATCH_UNJOINED_DOMAINS, and report can_join=true with joinable_unjoined=1.
		if len(batchHeld.GetExpectedNameservers()) != 0 || len(tpApp.Msg.GetPath().GetDnsMove().GetExpectedNameservers()) != 0 {
			t.Fatalf("Z1: ExpectedNameservers leaked while %s is unjoined: batch=%v move=%v",
				blogDomain, batchHeld.GetExpectedNameservers(), tpApp.Msg.GetPath().GetDnsMove().GetExpectedNameservers())
		}
		if batchHeld.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_DOMAINS ||
			!batchHeld.GetCanJoin() || batchHeld.GetJoinableUnjoined() != 1 {
			t.Fatalf("Z1/Z6 batch state while %s unjoined = %+v", blogDomain, batchHeld)
		}

		// JOIN_BATCH adds blog.example.com in one reviewed change (Z2/Z12: zone + count only, no domain names).
		joinPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("JOIN_BATCH: %v", err)
		}
		if got := joinPlan.Msg.GetChange().GetSummary(); got != "Add 1 domain to example.com DNS move to Hetzner" {
			t.Fatalf("Z2/Z12 JOIN_BATCH summary = %q", got)
		}
		if got := ms.applyChange(t, joinPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply JOIN_BATCH: %s (%s)", got.GetState(), got.GetError())
		}
		if r := ms.evaluate(t, blogDomain); r.BatchID != batchID || r.Phase != store.DNSMoveDualPublished {
			t.Fatalf("joined domain row = %+v", r)
		}
		// Once blog.example.com joins and is dual_published, ExpectedNameservers returns.
		tpAfterJoin, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if len(tpAfterJoin.Msg.GetPath().GetDnsMove().GetBatch().GetExpectedNameservers()) == 0 ||
			len(tpAfterJoin.Msg.GetPath().GetDnsMove().GetExpectedNameservers()) == 0 {
			t.Fatalf("ExpectedNameservers did not return after %s joined: %+v", blogDomain, tpAfterJoin.Msg.GetPath().GetDnsMove().GetBatch())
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

		// Z2: narrowing the batch Start change for devOnlyA must NOT leak shop.example.com
		// in Summary, Plan.Notes or Edits!
		assertNoLeak := func(label string, ch *dockwellv1.Change, forbidden ...string) {
			t.Helper()
			narrowed := proto.CloneOf(ch)
			if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
				return changes.Narrow(devOnlyA, tx, narrowed)
			}); err != nil {
				t.Fatalf("Narrow %s: %v", label, err)
			}
			for _, bad := range forbidden {
				if strings.Contains(narrowed.GetSummary(), bad) {
					t.Fatalf("Z2 %s summary leaked %q: %q", label, bad, narrowed.GetSummary())
				}
				for _, n := range narrowed.GetPlan().GetNotes() {
					if strings.Contains(n.GetMessage(), bad) || slices.Contains(n.GetNames(), bad) {
						t.Fatalf("Z2 %s note leaked %q: %+v", label, bad, n)
					}
				}
				for _, r := range narrowed.GetPlan().GetResources() {
					if r.GetResource().GetScope() == shopEnvID {
						t.Fatalf("Z2 %s plan resource leaked project B (%q): %+v", label, bad, r)
					}
				}
			}
		}
		assertNoLeak("Start", startBoth.Msg.GetChange(), shopDomain)

		// Z2: single-domain Cancel by devOnlyA must NOT leak shop.example.com in error or problem metadata.
		_, cancelSingleErr := ms.dom.PlanDnsProviderMove(devOnlyA, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
		}))
		if cancelSingleErr == nil {
			t.Fatal("single-domain Cancel by devOnlyA succeeded")
		}
		if strings.Contains(cancelSingleErr.Error(), shopDomain) {
			t.Fatalf("Z2 single-domain Cancel error leaked %s: %v", shopDomain, cancelSingleErr)
		}
		var cerr *connect.Error
		if errors.As(cancelSingleErr, &cerr) && strings.Contains(cerr.Meta().Get("Dockwell-Dns-Move-Problem"), shopDomain) {
			t.Fatalf("Z2 single-domain Cancel problem header leaked %s: %q", shopDomain, cerr.Meta().Get("Dockwell-Dns-Move-Problem"))
		}

		// Z1 + Z6: publish one unjoined domain in Project A (blog-a) and one in Project B (blog-b).
		const blogADomain, blogBDomain = "blog-a.example.com", "blog-b.example.com"
		ms.publishOnOne(t, "blog-a", blogADomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		blogBRoute := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: shopEnvID, Name: "blog-b"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: blogBDomain, Service: "shop", Port: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+blogBDomain, blogBRoute)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish %s: %s (%s)", blogBDomain, got.GetState(), got.GetError())
		}
		ms.answersAt(cftest.DefaultNameservers, blogADomain, first)
		ms.answersAt(cftest.DefaultNameservers, blogBDomain, first)

		// devOnlyA sees blog-a joinable, blog-b hidden, and NO ExpectedNameservers.
		tpUnjA, err := ms.dom.GetTrafficPath(devOnlyA, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
		if err != nil {
			t.Fatal(err)
		}
		bUnjA := tpUnjA.Msg.GetPath().GetDnsMove().GetBatch()
		if len(bUnjA.GetExpectedNameservers()) != 0 || !slices.Equal(bUnjA.GetUnjoinedDomains(), []string{blogADomain}) ||
			bUnjA.GetHiddenUnjoined() != 1 || !bUnjA.GetCanJoin() || bUnjA.GetJoinableUnjoined() != 1 {
			t.Fatalf("Z1/Z6 devOnlyA batch with blog-a + hidden blog-b = %+v", bUnjA)
		}
		// Z6: devOnlyA's JOIN_BATCH joins only blog-a (their project) and leaves blog-b hidden.
		joinA, err := ms.dom.PlanDnsProviderMove(devOnlyA, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("Z6 devOnlyA partial JOIN_BATCH: %v", err)
		}
		if len(joinA.Msg.GetChange().GetPlan().GetResources()) != 1 ||
			joinA.Msg.GetChange().GetSummary() != "Add 1 domain to example.com DNS move to Hetzner" {
			t.Fatalf("Z2/Z6 devOnlyA JOIN change = %q (%d resources)", joinA.Msg.GetChange().GetSummary(), len(joinA.Msg.GetChange().GetPlan().GetResources()))
		}
		if got := ms.applyChange(t, joinA.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply devOnlyA JOIN: %s (%s)", got.GetState(), got.GetError())
		}
		ms.evaluate(t, blogADomain)

		// Now only blog-b (Project B) remains unjoined: devOnlyA sees ExpectedNameservers STILL held,
		// can_join=false, joinable_unjoined=0, and JOIN_BATCH returns PermissionDenied without naming blog-b.
		tpHiddenOnly, err := ms.dom.GetTrafficPath(devOnlyA, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
		if err != nil {
			t.Fatal(err)
		}
		bHiddenOnly := tpHiddenOnly.Msg.GetPath().GetDnsMove().GetBatch()
		if len(bHiddenOnly.GetExpectedNameservers()) != 0 || len(bHiddenOnly.GetUnjoinedDomains()) != 0 ||
			bHiddenOnly.GetHiddenUnjoined() != 1 || bHiddenOnly.GetCanJoin() || bHiddenOnly.GetJoinableUnjoined() != 0 {
			t.Fatalf("Z1/Z6 devOnlyA batch with only hidden unjoined = %+v", bHiddenOnly)
		}
		if _, err := ms.dom.PlanDnsProviderMove(devOnlyA, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID,
		})); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied || strings.Contains(err.Error(), blogBDomain) {
			t.Fatalf("Z1/Z2/Z6 devOnlyA JOIN with only hidden unjoined = %v, want PermissionDenied without leaking %s", err, blogBDomain)
		}

		// devBoth joins blog-b; Narrow hides blog-b from devOnlyA, and nameservers return once blog-b is dual_published.
		joinB, err := ms.dom.PlanDnsProviderMove(devBoth, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("devBoth JOIN blog-b: %v", err)
		}
		assertNoLeak("JoinB", joinB.Msg.GetChange(), shopDomain, blogBDomain)
		if got := ms.applyChange(t, joinB.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply devBoth JOIN blog-b: %s (%s)", got.GetState(), got.GetError())
		}
		ms.evaluate(t, blogBDomain)
		tpReady, err := ms.dom.GetTrafficPath(devOnlyA, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if len(tpReady.Msg.GetPath().GetDnsMove().GetBatch().GetExpectedNameservers()) == 0 {
			t.Fatalf("ExpectedNameservers stayed empty after all unjoined domains joined: %+v", tpReady.Msg.GetPath().GetDnsMove().GetBatch())
		}

		// While shopDomain is blocking Finish (missing answer on Hetzner), Project-A-only developer
		// must NOT see shop.example.com in members or blocking_domain!
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDomain, first)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, blogADomain, first)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, blogBDomain, first)
		ms.del.SetAuthoritative(dnsproviders.HetznerDefaultNameservers[0], shopDomain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true})
		ms.del.SetAuthoritative(dnsproviders.HetznerDefaultNameservers[1], shopDomain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true})
		ms.observeMove(t, appDomain, "destination")
		ms.observeMove(t, blogADomain, "destination")
		ms.observeMove(t, blogBDomain, "destination")
		ms.observeMove(t, shopDomain, "destination")

		listA, err := ms.dom.ListTrafficPaths(devOnlyA, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(listA.Msg.GetMoveBatches()) != 1 {
			t.Fatalf("Project-A-only move_batches = %d, want 1", len(listA.Msg.GetMoveBatches()))
		}
		bA := listA.Msg.GetMoveBatches()[0]
		if len(bA.GetMembers()) != 2 || bA.GetHiddenMembers() != 2 ||
			bA.GetCanAct() || bA.GetBlockingDomain() != "" {
			t.Fatalf("Project-A-only batch leaked cross-project info: %+v", bA)
		}

		// Fix shopDomain, pass quiet period: Project-A-only developer still cannot Finish
		// (and single-domain Finish refusal leaks neither shop.example.com nor blog-b.example.com),
		// while Both-projects developer CAN Finish!
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, shopDomain, first)
		ms.observeMove(t, shopDomain, "destination")
		ms.probedThroughAll(t, 3*time.Minute, appDomain, shopDomain, blogADomain, blogBDomain)

		_, finSingleErr := ms.dom.PlanDnsProviderMove(devOnlyA, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		}))
		if finSingleErr == nil || strings.Contains(finSingleErr.Error(), shopDomain) || strings.Contains(finSingleErr.Error(), blogBDomain) {
			t.Fatalf("Z2 single-domain Finish refusal leaked cross-project domain: %v", finSingleErr)
		}
		if errors.As(finSingleErr, &cerr) && (strings.Contains(cerr.Meta().Get("Dockwell-Dns-Move-Problem"), shopDomain) || strings.Contains(cerr.Meta().Get("Dockwell-Dns-Move-Problem"), blogBDomain)) {
			t.Fatalf("Z2 single-domain Finish problem header leaked cross-project domain: %q", cerr.Meta().Get("Dockwell-Dns-Move-Problem"))
		}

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
		assertNoLeak("Finish", finishBoth.Msg.GetChange(), shopDomain, blogBDomain)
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

// Z1 + Z5: a tunnel or active cloud-entry domain added after Start holds
// ExpectedNameservers on both the batch and member path until removed, while a
// manual-DNS domain does not block nameservers and is reported in manual_zone_domains.
func TestZoneBatchHoldsNameserversForTunnelCloudEntryAndListsManual(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const appDomain, apiDomain, manualDomain, tunDomain, lbDomain = "app.example.com", "api.example.com", "mail.example.com", "tun.example.com", "lb.example.com"
	first := ms.addrs[ms.server].String()

	ms.publishOnOne(t, "app", appDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.publishOnOne(t, "api", apiDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.answersAt(cftest.DefaultNameservers, appDomain, first)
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
	ms.evaluate(t, appDomain)
	ms.evaluate(t, apiDomain)

	// Z5: add a manual-DNS route (ROUTE_WAY_FRONT): nameservers stay offered, and manual_zone_domains lists it.
	manualEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "mail"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: manualDomain, Service: "web", Port: 8080,
			Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT},
		}}},
		Servers: []string{ms.server},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Add manual route", manualEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("add manual route: %s (%s)", got.GetState(), got.GetError())
	}
	tpManual, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
	if err != nil {
		t.Fatal(err)
	}
	if b := tpManual.Msg.GetPath().GetDnsMove().GetBatch(); len(b.GetExpectedNameservers()) == 0 || !slices.Equal(b.GetManualZoneDomains(), []string{manualDomain}) {
		t.Fatalf("Z5 batch with manual route = %+v, want nameservers + manual [%s]", b, manualDomain)
	}

	// Z1: add a tunnel route mid-batch -> ExpectedNameservers cleared on both batch and member path!
	tunnelEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "tun"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: tunDomain, Service: "web", Port: 8080, Tls: "off",
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, Tunnel: webOne},
		}}},
		Servers: []string{ms.server},
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Add tunnel route mid-batch", tunnelEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("add tunnel route: %s (%s)", got.GetState(), got.GetError())
	}
	tpTunnel, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
	if err != nil {
		t.Fatal(err)
	}
	bTun := tpTunnel.Msg.GetPath().GetDnsMove().GetBatch()
	if len(bTun.GetExpectedNameservers()) != 0 || len(tpTunnel.Msg.GetPath().GetDnsMove().GetExpectedNameservers()) != 0 ||
		!slices.Equal(bTun.GetBlockedZoneDomains(), []string{tunDomain}) || !bTun.GetBlockedByTunnel() ||
		bTun.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_TUNNEL {
		t.Fatalf("Z1 batch with mid-batch tunnel = %+v", bTun)
	}
	// Remove tunnel route -> nameservers return.
	if got := ms.applyChange(t, propose(t, ms.person, "Remove tunnel route", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "tun"}, Delete: true,
	})); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("remove tunnel route: %s (%s)", got.GetState(), got.GetError())
	}
	tpCleared, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
	if err != nil {
		t.Fatal(err)
	}
	if len(tpCleared.Msg.GetPath().GetDnsMove().GetBatch().GetExpectedNameservers()) == 0 {
		t.Fatalf("ExpectedNameservers did not return after tunnel removal")
	}

	// Z1 + ADR 0138 part (e): add a direct route backed by an in-transition Hetzner cloud entry -> ExpectedNameservers cleared!
	ms.publishOnOne(t, "lb", lbDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.PutCloudAsset(t.Context(), store.CloudAsset{
			ResourceID: "cld_entry_lb", ChangeID: start.Msg.GetChange().GetId(), Kind: string(cloud.EntryKind), Name: lbDomain, State: "switching",
		})
	}); err != nil {
		t.Fatal(err)
	}
	tpCloud, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDomain}))
	if err != nil {
		t.Fatal(err)
	}
	bCloud := tpCloud.Msg.GetPath().GetDnsMove().GetBatch()
	if len(bCloud.GetExpectedNameservers()) != 0 || len(tpCloud.Msg.GetPath().GetDnsMove().GetExpectedNameservers()) != 0 ||
		!slices.Equal(bCloud.GetBlockedZoneDomains(), []string{lbDomain}) || !bCloud.GetBlockedByCloudEntry() ||
		bCloud.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_CLOUD_ENTRY {
		t.Fatalf("Z1 batch with mid-batch cloud entry = %+v", bCloud)
	}
}

// Z4, Z5, Z7, Z8, Z12: standalone move with siblings holds ExpectedNameservers
// and offers Move zone; Undo of an adopted batch Start restores the standalone
// move and cancels the peer; partial silent detach is still refused; admin can
// release ONE stuck member inside a batch so the rest can Finish (with singular
// "(1 domain)" summary); JOIN and auto-join are refused during cancelling/finishing.
func TestZoneBatchSingleMemberReleaseUndoAdoptAndTerminatingJoinRefusal(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const soloDomain, peerDomain, lateDomain = "solo.example.com", "peer.example.com", "late.example.com"
	first := ms.addrs[ms.server].String()

	ms.publishOnOne(t, "solo", soloDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.publishOnOne(t, "peer", peerDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	ms.answersAt(cftest.DefaultNameservers, soloDomain, first)
	ms.answersAt(cftest.DefaultNameservers, peerDomain, first)
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})

	// Z5: start solo standalone while peer sits on Cloudflare -> ExpectedNameservers withheld, sibling listed.
	ms.moveAction(t, soloDomain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
	ms.evaluate(t, soloDomain)
	tpSolo, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: soloDomain}))
	if err != nil {
		t.Fatal(err)
	}
	dmSolo := tpSolo.Msg.GetPath().GetDnsMove()
	if len(dmSolo.GetExpectedNameservers()) != 0 || !slices.Equal(dmSolo.GetSiblingZoneDomains(), []string{peerDomain}) || !dmSolo.GetCanStartZoneBatch() {
		t.Fatalf("Z5 standalone move with sibling = %+v, want empty nameservers + sibling [%s] + can_start_zone_batch", dmSolo, peerDomain)
	}

	// Adopt solo into a zone batch alongside peer.
	adoptStart, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: soloDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
	}))
	if err != nil {
		t.Fatalf("adopt batch Start: %v", err)
	}
	if got := ms.applyChange(t, adoptStart.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply adopt Start: %s (%s)", got.GetState(), got.GetError())
	}
	batchID := ms.evaluate(t, soloDomain).BatchID
	ms.evaluate(t, peerDomain)
	if batchID == "" {
		t.Fatal("adopted solo has empty batch_id")
	}

	// Z7: partial silent detach of solo alone while peer stays active must still be refused.
	partialDetach := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "solo"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: soloDomain, Service: "web", Port: 8080,
			Publish: &resourcev1.RoutePublish{
				Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
				Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			},
		}}},
		Servers: []string{ms.server},
	}
	if _, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Detach solo alone", Edits: []*dockwellv1.Edit{partialDetach},
	})); err == nil {
		t.Fatal("Z7: silent partial detach of one member while sibling remains active should be refused")
	}

	// Z7: Undo of the adopted batch Start succeeds, cancels peer, restores solo to standalone, and cancels the batch.
	undoResp, err := ms.person.UndoChange(t.Context(), connect.NewRequest(&dockwellv1.UndoChangeRequest{
		Id: adoptStart.Msg.GetChange().GetId(),
	}))
	if err != nil {
		t.Fatalf("Z7 UndoChange on adopted batch Start: %v", err)
	}
	if got := ms.applyChange(t, undoResp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("Z7 apply Undo of adopted batch Start: %s (%s)", got.GetState(), got.GetError())
	}
	if r := ms.moveRow(t, soloDomain); r.BatchID != "" || !store.IsActiveDNSMovePhase(r.Phase) {
		t.Fatalf("Z7 solo after Undo = %+v, want active standalone (empty batch_id)", r)
	}
	if r := ms.moveRow(t, peerDomain); r.Phase != store.DNSMoveCancelled {
		t.Fatalf("Z7 peer after Undo = %+v, want cancelled", r)
	}
	if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchCancelled {
		t.Fatalf("Z7 batch after Undo = %+v, want cancelled", b)
	}

	// Z4: re-start batch adopting solo + peer; peer blocks Finish on Hetzner; admin releases ONLY peer
	// (single-domain RELEASE, no batch args), unblocking Finish for solo (1 domain)!
	reStart, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: soloDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
	}))
	if err != nil {
		t.Fatalf("re-start batch: %v", err)
	}
	if got := ms.applyChange(t, reStart.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("apply re-start: %s (%s)", got.GetState(), got.GetError())
	}
	batchID2 := ms.evaluate(t, soloDomain).BatchID
	ms.evaluate(t, peerDomain)

	// Z8: publish late.example.com, mark batch members cancelling (while batch row stays active),
	// and verify JOIN_BATCH, auto-join, and preview all reject joining a cancelling batch.
	ms.publishOnOne(t, "late", lateDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		for _, dom := range []string{soloDomain, peerDomain} {
			m, err := tx.DNSProviderMoveOf(t.Context(), dom)
			if err != nil {
				return err
			}
			m.Phase = store.DNSMoveCancelling
			if err := tx.PutDNSProviderMove(t.Context(), m); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: soloDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID2,
	})); err == nil || !strings.Contains(err.Error(), "cancelling") {
		t.Fatalf("Z8 JOIN_BATCH while cancelling = %v, want cancelling refusal", err)
	}
	if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: lateDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
	})); err == nil || !strings.Contains(err.Error(), "cancelling") {
		t.Fatalf("Z8 single-domain auto-join while cancelling = %v, want cancelling refusal", err)
	}
	tpLate, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: lateDomain}))
	if err != nil {
		t.Fatal(err)
	}
	if tpLate.Msg.GetZoneBatchPreview() != nil {
		t.Fatalf("Z8 unjoined preview offered while cancelling: %+v", tpLate.Msg.GetZoneBatchPreview())
	}

	// Restore active phases and remove late.example.com so Z4 Finish check runs cleanly.
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		for _, dom := range []string{soloDomain, peerDomain} {
			m, err := tx.DNSProviderMoveOf(t.Context(), dom)
			if err != nil {
				return err
			}
			m.Phase = store.DNSMoveDualPublished
			if err := tx.PutDNSProviderMove(t.Context(), m); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := ms.applyChange(t, propose(t, ms.person, "Remove late", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "late"}, Delete: true,
	})); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("remove late: %s (%s)", got.GetState(), got.GetError())
	}

	// Delegate to Hetzner: solo answers, peer does NOT answer -> batch Finish blocked by peer.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
	})
	ms.answersAt(dnsproviders.HetznerDefaultNameservers, soloDomain, first)
	ms.del.SetAuthoritative(dnsproviders.HetznerDefaultNameservers[0], peerDomain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true})
	ms.del.SetAuthoritative(dnsproviders.HetznerDefaultNameservers[1], peerDomain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true})
	ms.observeMove(t, soloDomain, "destination")
	ms.observeMove(t, peerDomain, "destination")
	ms.probedThroughAll(t, 3*time.Minute, soloDomain, peerDomain)

	// Z4: Admin releases ONLY peer.example.com (no zone_batch, no batch_id).
	relPeer, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: peerDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
	}))
	if err != nil {
		t.Fatalf("Z4 per-member Release of %s: %v", peerDomain, err)
	}
	if relPeer.Msg.GetChange().GetSummary() != "Release DNS management for "+peerDomain {
		t.Fatalf("Z4 per-member Release summary = %q", relPeer.Msg.GetChange().GetSummary())
	}
	if got := ms.applyChange(t, relPeer.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("Z4 apply per-member Release: %s (%s)", got.GetState(), got.GetError())
	}
	if r := ms.moveRow(t, peerDomain); store.IsActiveDNSMovePhase(r.Phase) {
		t.Fatalf("Z4 peer phase after Release = %s, want inactive (cancelled)", r.Phase)
	}
	if b := ms.batchRow(t, batchID2); b.Phase != store.DNSMoveBatchActive {
		t.Fatalf("Z4 batch terminated while solo still active: %+v", b)
	}

	// Now Finish on the batch succeeds for solo (and Z12 singular summary says "(1 domain)")!
	finSolo, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
		Domain: soloDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID2,
	}))
	if err != nil {
		t.Fatalf("Z4 batch Finish after releasing stuck member: %v", err)
	}
	if got := finSolo.Msg.GetChange().GetSummary(); got != "Finish moving example.com (1 domain) DNS to Hetzner" {
		t.Fatalf("Z12 singular Finish summary = %q", got)
	}
	if got := ms.applyChange(t, finSolo.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("Z4 apply batch Finish after member release: %s (%s)", got.GetState(), got.GetError())
	}
	if b := ms.batchRow(t, batchID2); b.Phase != store.DNSMoveBatchFinished {
		t.Fatalf("Z4 batch phase = %s, want finished", b.Phase)
	}
}

type nthMoveDelete struct {
	dnsproviders.RecordAPI
	skipFirst int32
	fail      bool
	seen      *atomic.Int32
	armed     *atomic.Bool
	started   chan struct{}
}

type interruptMoveCreate struct {
	dnsproviders.RecordAPI
	armed   *atomic.Bool
	started chan struct{}
}

func (u interruptMoveCreate) CreateRecord(ctx context.Context, zone dnsproviders.Zone, record dnsproviders.Record) (dnsproviders.Record, error) {
	if u.armed.CompareAndSwap(true, false) {
		close(u.started)
		<-ctx.Done()
		return dnsproviders.Record{}, ctx.Err()
	}
	return u.RecordAPI.CreateRecord(ctx, zone, record)
}

func (d nthMoveDelete) Delete(ctx context.Context, zone dnsproviders.Zone, id string) error {
	if d.armed.Load() {
		n := d.seen.Add(1)
		if n > d.skipFirst && d.armed.CompareAndSwap(true, false) {
			if d.fail {
				return errors.New("temporary provider delete timeout")
			}
			close(d.started)
			<-ctx.Done()
			return ctx.Err()
		}
	}
	return d.RecordAPI.Delete(ctx, zone, id)
}

// Z3 + Z9:
//  1. A two-member batch Finish (fleet + single-server) interrupted after the
//     first member's Cloudflare deletes succeed resumes cleanly on restart without
//     refusing "...isn't included".
//  2. A quick retry (<30 s, before the watcher runs) after one member's deletes
//     succeeded and the second failed also succeeds cleanly.
//  3. A failed replan during batch Finish resume marks the change failed cleanly.
//  4. A single-server Finish interrupted on delete resumes cleanly on restart.
//  5. A normal non-move single-server route edit resumes cleanly on restart
//     (confirming single-server resume behavior matches main).
func TestZoneBatchAndSingleServerResumeAfterRestartAndQuickRetry(t *testing.T) {
	t.Run("batch Finish resumes after first member deletes on restart (Z3)", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		var armed atomic.Bool
		var seen atomic.Int32
		ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
			orig := srv.publisher.Providers.Cloudflare
			srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
				return nthMoveDelete{
					RecordAPI: orig(token).(dnsproviders.RecordAPI),
					skipFirst: 2, // let fleet member's 2 A deletes succeed, interrupt on 3rd delete (single-server member)
					seen:      &seen,
					armed:     &armed,
					started:   started,
				}
			}
		})
		pub := ms.f.server.publisher
		const fleetDom, singleDom = "app.example.com", "api.example.com"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.seedLiveFleetDomainOnCloudflare(t, "app", fleetDom)
		ms.publishOnOne(t, "api", singleDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, fleetDom, first, second)
		ms.answersAt(cftest.DefaultNameservers, singleDom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, fleetDom).BatchID
		ms.evaluate(t, singleDom)

		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, fleetDom, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, singleDom, first)
		ms.observeMove(t, fleetDom, "destination")
		ms.observeMove(t, singleDom, "destination")
		ms.probedThroughAll(t, 3*time.Minute, fleetDom, singleDom)

		finPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		id := finPlan.Msg.GetChange().GetId()
		armed.Store(true)
		if err := ms.applyWithPasskey(t, finPlan.Msg.GetChange()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("third Cloudflare delete did not start")
		}
		stopped, cancel := context.WithCancel(t.Context())
		cancel()
		if err := ms.f.engine.Stop(stopped); err != nil {
			t.Fatal(err)
		}
		old, err := ms.f.engine.Change(t.Context(), id)
		if err != nil || old.State != store.ChangeApplying {
			t.Fatalf("interrupted batch Finish state = %s, %v", old.State, err)
		}
		if len(ms.cf.Records("example.com")) != 1 {
			t.Fatalf("expected 1 Cloudflare record left after first 2 deletes, got %+v", ms.cf.Records("example.com"))
		}

		next := revision.New(ms.f.store, ms.f.kinds, ms.f.agents, ms.f.keeper, slog.New(slog.DiscardHandler))
		next.SetPublisher(pub)
		if err := next.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		next.Wait()
		resumed, err := next.Change(t.Context(), id)
		if err != nil || resumed.State != store.ChangeApplied {
			t.Fatalf("Z3 resumed batch Finish = %s (%s), %v", resumed.State, resumed.Error, err)
		}
		if len(ms.cf.Records("example.com")) != 0 {
			t.Fatalf("Z3 resumed batch Finish left Cloudflare records: %+v", ms.cf.Records("example.com"))
		}
		for _, dom := range []string{fleetDom, singleDom} {
			if r := ms.moveRow(t, dom); r.Phase != store.DNSMoveFinished {
				t.Fatalf("Z3 %s phase after resumed Finish = %s, want finished", dom, r.Phase)
			}
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchFinished {
			t.Fatalf("Z3 batch phase after resumed Finish = %s, want finished", b.Phase)
		}
	})

	t.Run("batch Finish quick retry within 30s after partial delete failure (Z3)", func(t *testing.T) {
		t.Parallel()
		var armed atomic.Bool
		var seen atomic.Int32
		ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
			orig := srv.publisher.Providers.Cloudflare
			srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
				return nthMoveDelete{
					RecordAPI: orig(token).(dnsproviders.RecordAPI),
					skipFirst: 2,
					fail:      true,
					seen:      &seen,
					armed:     &armed,
				}
			}
		})
		const fleetDom, singleDom = "app.example.com", "api.example.com"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.seedLiveFleetDomainOnCloudflare(t, "app", fleetDom)
		ms.publishOnOne(t, "api", singleDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, fleetDom, first, second)
		ms.answersAt(cftest.DefaultNameservers, singleDom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, fleetDom).BatchID
		ms.evaluate(t, singleDom)

		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, fleetDom, first, second)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, singleDom, first)
		ms.observeMove(t, fleetDom, "destination")
		ms.observeMove(t, singleDom, "destination")
		ms.probedThroughAll(t, 3*time.Minute, fleetDom, singleDom)

		finPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		armed.Store(true)
		if got := ms.applyChange(t, finPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED {
			t.Fatalf("expected first Finish attempt to fail on 3rd delete, got %s", got.GetState())
		}
		if len(ms.cf.Records("example.com")) != 1 {
			t.Fatalf("expected 1 Cloudflare record left after partial failure, got %+v", ms.cf.Records("example.com"))
		}

		// Immediately retry within <30s (without running watcher): must NOT refuse with "...isn't included"!
		retryPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: fleetDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatalf("Z3 quick retry PlanDnsProviderMove FINISH failed: %v", err)
		}
		if got := ms.applyChange(t, retryPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Z3 quick retry apply FINISH: %s (%s)", got.GetState(), got.GetError())
		}
		if len(ms.cf.Records("example.com")) != 0 {
			t.Fatalf("Z3 quick retry left Cloudflare records: %+v", ms.cf.Records("example.com"))
		}
		for _, dom := range []string{fleetDom, singleDom} {
			if r := ms.moveRow(t, dom); r.Phase != store.DNSMoveFinished {
				t.Fatalf("Z3 %s phase after quick retry = %s, want finished", dom, r.Phase)
			}
		}
		if b := ms.batchRow(t, batchID); b.Phase != store.DNSMoveBatchFinished {
			t.Fatalf("Z3 batch phase after quick retry = %s, want finished", b.Phase)
		}
	})

	t.Run("batch Finish failed replan on restart marks change failed (Z3, Z9)", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		var armed atomic.Bool
		var seen atomic.Int32
		ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
			orig := srv.publisher.Providers.Cloudflare
			srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
				return nthMoveDelete{
					RecordAPI: orig(token).(dnsproviders.RecordAPI),
					skipFirst: 0,
					seen:      &seen,
					armed:     &armed,
					started:   started,
				}
			}
		})
		pub := ms.f.server.publisher
		const aDom, bDom = "a.example.com", "b.example.com"
		first := ms.addrs[ms.server].String()
		ms.publishOnOne(t, "a", aDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.publishOnOne(t, "b", bDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, aDom, first)
		ms.answersAt(cftest.DefaultNameservers, bDom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: aDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, aDom).BatchID
		ms.evaluate(t, bDom)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, aDom, first)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, bDom, first)
		ms.observeMove(t, aDom, "destination")
		ms.observeMove(t, bDom, "destination")
		ms.probedThroughAll(t, 3*time.Minute, aDom, bDom)

		finPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: aDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		id := finPlan.Msg.GetChange().GetId()
		armed.Store(true)
		if err := ms.applyWithPasskey(t, finPlan.Msg.GetChange()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("batch Finish delete did not start")
		}
		stopped, cancel := context.WithCancel(t.Context())
		cancel()
		if err := ms.f.engine.Stop(stopped); err != nil {
			t.Fatal(err)
		}
		next := revision.New(ms.f.store, ms.f.kinds, ms.f.agents, ms.f.keeper, slog.New(slog.DiscardHandler))
		next.SetPublisher(failMoveResumePlan{Publisher: pub})
		if err := next.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		next.Wait()
		resumed, err := next.Change(t.Context(), id)
		if err != nil || resumed.State != store.ChangeFailed || !strings.Contains(resumed.Error, "can't read the zone") {
			t.Fatalf("Z9 failed batch replan on resume = %s (%s), %v", resumed.State, resumed.Error, err)
		}
	})

	t.Run("single-server Finish resumes cleanly on restart (Z9)", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		var armed atomic.Bool
		var seen atomic.Int32
		ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
			orig := srv.publisher.Providers.Cloudflare
			srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
				return nthMoveDelete{
					RecordAPI: orig(token).(dnsproviders.RecordAPI),
					skipFirst: 0,
					seen:      &seen,
					armed:     &armed,
					started:   started,
				}
			}
		})
		pub := ms.f.server.publisher
		const dom = "single-resume.example.com"
		first := ms.addrs[ms.server].String()
		ms.publishOnOne(t, "single-resume", dom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, dom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.moveAction(t, dom, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		ms.evaluate(t, dom)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, dom, first)
		ms.observeMove(t, dom, "destination")
		ms.probedThrough(t, dom, 3*time.Minute)

		finPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: dom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		}))
		if err != nil {
			t.Fatal(err)
		}
		id := finPlan.Msg.GetChange().GetId()
		armed.Store(true)
		if err := ms.applyWithPasskey(t, finPlan.Msg.GetChange()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("single-server Finish delete did not start")
		}
		stopped, cancel := context.WithCancel(t.Context())
		cancel()
		if err := ms.f.engine.Stop(stopped); err != nil {
			t.Fatal(err)
		}
		next := revision.New(ms.f.store, ms.f.kinds, ms.f.agents, ms.f.keeper, slog.New(slog.DiscardHandler))
		next.SetPublisher(pub)
		if err := next.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		next.Wait()
		resumed, err := next.Change(t.Context(), id)
		if err != nil || resumed.State != store.ChangeApplied {
			t.Fatalf("Z9 single-server resumed Finish = %s (%s), %v", resumed.State, resumed.Error, err)
		}
		if len(ms.cf.Records("example.com")) != 0 {
			t.Fatalf("Z9 single-server resumed Finish left Cloudflare records: %+v", ms.cf.Records("example.com"))
		}
	})

	t.Run("non-move single-server route update resumes as on main (Z9)", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		var armed atomic.Bool
		ms := newDNSMoveStandOn(t, store.SQLite, func(_ *dnsMoveStand, srv *Server) {
			orig := srv.publisher.Providers.Cloudflare
			srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
				return interruptMoveCreate{
					RecordAPI: orig(token).(dnsproviders.RecordAPI),
					armed:     &armed,
					started:   started,
				}
			}
		})
		pub := ms.f.server.publisher
		const dom, renamed = "plain-single.example.com", "plain-single-v2.example.com"
		first := ms.addrs[ms.server].String()
		ms.publishOnOne(t, "plain-single", dom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)

		updChange := propose(t, ms.person, "Rename "+dom+" to "+renamed, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "plain-single"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: renamed, Service: "web", Port: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		})
		id := updChange.GetId()
		armed.Store(true)
		if _, err := ms.person.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: id})); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("single-server update did not start")
		}
		stopped, cancel := context.WithCancel(t.Context())
		cancel()
		if err := ms.f.engine.Stop(stopped); err != nil {
			t.Fatal(err)
		}
		next := revision.New(ms.f.store, ms.f.kinds, ms.f.agents, ms.f.keeper, slog.New(slog.DiscardHandler))
		next.SetPublisher(pub)
		if err := next.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		next.Wait()
		resumed, err := next.Change(t.Context(), id)
		if err != nil || resumed.State != store.ChangeApplied {
			t.Fatalf("Z9 non-move single-server route resume = %s (%s), %v", resumed.State, resumed.Error, err)
		}
		recs := ms.cf.Records("example.com")
		if !slices.ContainsFunc(recs, func(r cftest.Record) bool { return r.Name == renamed && r.Content == first }) {
			t.Fatalf("Z9 non-move single-server route resume Cloudflare records = %+v, want %s -> %s", recs, renamed, first)
		}
	})
}

// Y1: a domain published through a second DNS connection to the same Cloudflare
// zone ID (e.g. cloudflare-b on the same account/zone) must hold nameservers in
// Traffic path, Domains (ListTrafficPaths) and alerts, and be surfaced in Start
// preview and refused at Start.
func TestZoneBatchSecondConnectionToSameZoneHoldsNameservers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDom, apiDom, blogDom = "app.example.com", "api.example.com", "blog.example.com"
		first := ms.addrs[ms.server].String()

		ms.publishOnOne(t, "app", appDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.publishOnOne(t, "api", apiDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, appDom, first)
		ms.answersAt(cftest.DefaultNameservers, apiDom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Start zone batch for app + api from cloudflare to hetzner.
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, appDom).BatchID
		ms.evaluate(t, apiDom)

		// Connect a second Cloudflare connection (cloudflare-b) using the same token & zone.
		apply(t, ms.person, propose(t, ms.person, "Connect cloudflare-b", dnsEdit("cloudflare-b", &resourcev1.DnsProvider{
			Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{ms.project},
		})))

		// Publish blog.example.com through cloudflare-b so its A record sits in the same Cloudflare zone ID.
		blogEdit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "blog"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: blogDom, Service: "web", Port: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare-b", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+blogDom, blogEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish %s through cloudflare-b: %s (%s)", blogDom, got.GetState(), got.GetError())
		}

		// GetTrafficPath(app) must hold ExpectedNameservers on both the batch and the member move.
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDom}))
		if err != nil {
			t.Fatal(err)
		}
		mv := tp.Msg.GetPath().GetDnsMove()
		b := mv.GetBatch()
		if len(b.GetExpectedNameservers()) != 0 || len(mv.GetExpectedNameservers()) != 0 {
			t.Fatalf("Y1 GetTrafficPath offered nameservers despite cloudflare-b route: batch=%v member=%v", b.GetExpectedNameservers(), mv.GetExpectedNameservers())
		}
		if !b.GetBlockedByOtherConnection() || b.GetBlockedOtherConnection() != "cloudflare-b" ||
			!slices.Equal(b.GetBlockedZoneDomains(), []string{blogDom}) ||
			b.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_OTHER_CONNECTION {
			t.Fatalf("Y1 GetTrafficPath batch hold = blockedByOther=%v conn=%q domains=%v code=%v",
				b.GetBlockedByOtherConnection(), b.GetBlockedOtherConnection(), b.GetBlockedZoneDomains(), b.GetDetailCode())
		}

		// ListTrafficPaths must apply the exact same hold on MoveBatches and member paths.
		list, err := ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Msg.GetMoveBatches()) != 1 || len(list.Msg.GetMoveBatches()[0].GetExpectedNameservers()) != 0 ||
			!list.Msg.GetMoveBatches()[0].GetBlockedByOtherConnection() ||
			!slices.Equal(list.Msg.GetMoveBatches()[0].GetBlockedZoneDomains(), []string{blogDom}) {
			t.Fatalf("Y1 ListTrafficPaths MoveBatches = %+v", list.Msg.GetMoveBatches())
		}
		for _, p := range list.Msg.GetPaths() {
			if p.GetDomain() == appDom || p.GetDomain() == apiDom {
				if len(p.GetDnsMove().GetExpectedNameservers()) != 0 {
					t.Fatalf("Y1 ListTrafficPaths member %s offered nameservers: %v", p.GetDomain(), p.GetDnsMove().GetExpectedNameservers())
				}
			}
		}

		// Stall alerts must hold under dns_move_zone_other_connection and never prompt nameservers.
		ms.probedThroughAll(t, 25*time.Hour, appDom, apiDom)
		stalled := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED)
		if _, bad := stalled["dns-move-stalled:batch:"+batchID+":nameservers"]; bad {
			t.Fatalf("Y1 alert prompted nameservers despite cloudflare-b route: %+v", stalled)
		}
		al, ok := stalled["dns-move-stalled:batch:"+batchID+":unjoined"]
		if !ok || !strings.Contains(al.Detail, "cloudflare-b") || !strings.Contains(al.Detail, blogDom) {
			t.Fatalf("Y1 stall alert = %+v (all=%+v)", al, stalled)
		}

		// Cancel batch; now Start preview on appDom must surface blog.example.com and Start must refuse it.
		cancelPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, cancelPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Cancel: %s (%s)", got.GetState(), got.GetError())
		}
		pre, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDom}))
		if err != nil {
			t.Fatal(err)
		}
		pv := pre.Msg.GetZoneBatchPreview()
		if pv == nil || !slices.Equal(pv.GetBlockedOtherConnectionDomains(), []string{blogDom}) || pv.GetBlockedOtherConnection() != "cloudflare-b" {
			t.Fatalf("Y1 Start preview = %+v", pv)
		}
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		})); err == nil || !strings.Contains(err.Error(), "cloudflare-b") || !strings.Contains(err.Error(), blogDom) {
			t.Fatalf("Y1 Start with cloudflare-b route = %v, want refusal naming cloudflare-b and %s", err, blogDom)
		}
	})
}

// Y2: a domain added to the source provider between Copy nameservers and the
// registrar switch raises an immediate critical batch alert, hides Finish in
// Traffic path, refuses Finish until it joins or is removed, and succeeds once
// it joins and verifies.
func TestZoneBatchPostSwitchUnjoinedAlertsAndHoldsFinish(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDom, apiDom, lateDom = "app.example.com", "api.example.com", "late.example.com"
		first := ms.addrs[ms.server].String()

		ms.publishOnOne(t, "app", appDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.publishOnOne(t, "api", apiDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, appDom, first)
		ms.answersAt(cftest.DefaultNameservers, apiDom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, appDom).BatchID
		ms.evaluate(t, apiDom)

		// Operator copies nameservers; before they switch, late.example.com is published on Cloudflare.
		ms.publishOnOne(t, "late", lateDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, lateDom, first)

		// Operator switches delegation to Hetzner; app and api verify past quiet wait.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDom, first)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, apiDom, first)
		ms.observeMove(t, appDom, "destination")
		ms.observeMove(t, apiDom, "destination")
		ms.probedThroughAll(t, 3*time.Minute, appDom, apiDom)
		ms.evaluate(t, appDom)
		ms.evaluate(t, apiDom)

		// Traffic path shows BATCH_UNJOINED_AFTER_SWITCH, hides Finish, and offers JOIN.
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDom}))
		if err != nil {
			t.Fatal(err)
		}
		b := tp.Msg.GetPath().GetDnsMove().GetBatch()
		if b.GetCanFinish() || !b.GetCanJoin() ||
			!slices.Equal(b.GetUnjoinedDomains(), []string{lateDom}) ||
			b.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH {
			t.Fatalf("Y2 post-switch batch view = canFinish=%v canJoin=%v unjoined=%v code=%v",
				b.GetCanFinish(), b.GetCanJoin(), b.GetUnjoinedDomains(), b.GetDetailCode())
		}

		// Finish is refused with BATCH_UNJOINED_AFTER_SWITCH and batchId link (empty domain, Y3).
		_, finErr := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		var refused *connect.Error
		if !errors.As(finErr, &refused) || refused.Meta().Get(authapi.ReasonKey) != "dns_move_refused" {
			t.Fatalf("Y2 Finish with post-switch unjoined = %v, want structured refusal", finErr)
		}
		var problem revision.DNSMoveProblem
		if err := json.Unmarshal([]byte(refused.Meta().Get("Dockwell-Dns-Move")), &problem); err != nil ||
			problem.Code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH ||
			problem.BatchID != batchID || problem.Domain != "" {
			t.Fatalf("Y2/Y3 Finish refusal problem = %+v (%v)", problem, finErr)
		}

		// Critical coverage alert opens quickly (within minutes) and stall alert does NOT say ready to finish.
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		ms.probedThroughAll(t, 5*time.Minute, appDom, apiDom)
		cov := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		gapAl, ok := cov["dns-move-gap:batch:"+batchID+":unjoined"]
		if !ok || gapAl.SubjectID != batchID || !strings.Contains(gapAl.Title, lateDom) {
			t.Fatalf("Y2 coverage alert = %+v (all=%+v)", gapAl, cov)
		}
		ms.probedThroughAll(t, 25*time.Hour, appDom, apiDom)
		stalled := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED)
		if _, bad := stalled["dns-move-stalled:batch:"+batchID+":finish"]; bad {
			t.Fatalf("Y2 stall alert wrongly said ready to finish: %+v", stalled)
		}

		// Join late.example.com into the batch -> verify -> coverage alert resolves -> Finish succeeds.
		joinPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, joinPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("JOIN: %s (%s)", got.GetState(), got.GetError())
		}
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, lateDom, first)
		ms.observeMove(t, lateDom, "destination")
		ms.probedThroughAll(t, 3*time.Minute, appDom, apiDom, lateDom)
		ms.evaluate(t, lateDom)

		// Coverage rule resolves after 5m of fine (standard DNS_MOVE_COVERAGE duration).
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		ms.probedThroughAll(t, 5*time.Minute, appDom, apiDom, lateDom)
		covAfter := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		if _, still := covAfter["dns-move-gap:batch:"+batchID+":unjoined"]; still {
			t.Fatalf("Y2 coverage alert stayed open after JOIN: %+v", covAfter)
		}

		finPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, finPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Finish after JOIN: %s (%s)", got.GetState(), got.GetError())
		}
		if bRow := ms.batchRow(t, batchID); bRow.Phase != store.DNSMoveBatchFinished {
			t.Fatalf("batch phase after Finish = %s, want finished", bRow.Phase)
		}
	})
}

// Y3, Y4, Y6, Y7: completeness refusals carry BatchID with empty Domain and
// grammatical singular/plural verbs; a stale planned JOIN_BATCH is refused at
// apply time after the batch ends without reviving it; and multi-member batch
// Cancel reconciliation never calls p.Routes (full-install scan).
func TestZoneBatchCompletenessLinksGrammarApplyTimeJoinAndNoFullScanOnCommit(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const aDom, bDom, cDom, lateDom = "a.example.com", "b.example.com", "c.example.com", "late.example.com"
		first := ms.addrs[ms.server].String()

		ms.publishOnOne(t, "a", aDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.publishOnOne(t, "b", bDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.publishOnOne(t, "c", cDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, aDom, first)
		ms.answersAt(cftest.DefaultNameservers, bDom, first)
		ms.answersAt(cftest.DefaultNameservers, cDom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: aDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, aDom).BatchID
		ms.evaluate(t, bDom)
		ms.evaluate(t, cDom)

		// Y3 & Y7 (plural: 2 missing): single-domain Cancel must carry BatchID, empty Domain, and "2 other domains in the zone aren't included".
		_, pluralErr := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: aDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
		}))
		var refused *connect.Error
		if !errors.As(pluralErr, &refused) || !strings.Contains(pluralErr.Error(), "2 other domains in the zone aren't included") {
			t.Fatalf("Y7 plural completeness refusal = %v", pluralErr)
		}
		var prob revision.DNSMoveProblem
		if err := json.Unmarshal([]byte(refused.Meta().Get("Dockwell-Dns-Move")), &prob); err != nil ||
			prob.BatchID != batchID || prob.Domain != "" || prob.Zone != "example.com" {
			t.Fatalf("Y3 completeness problem = %+v (%v)", prob, err)
		}

		// Y7 (singular: 1 missing) & detach refusal ("1 other domain in the zone remains active"):
		// cancel a + b (leaving c missing) via ProposeChange directly, and detach a + b leaving c.
		clearMove := func(name, dom string) *dockwellv1.Edit {
			return &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: dom, Service: "web", Port: 8080,
					Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				}}},
				Servers: []string{ms.server},
			}
		}
		_, singErr := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Partial cancel", Edits: []*dockwellv1.Edit{clearMove("a", aDom), clearMove("b", bDom)},
		}))
		if singErr == nil || !strings.Contains(singErr.Error(), "1 other domain in the zone isn't included") {
			t.Fatalf("Y7 singular completeness refusal = %v", singErr)
		}
		detachEdit := func(name, dom string) *dockwellv1.Edit {
			return &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: dom, Service: "web", Port: 8080,
					Publish: &resourcev1.RoutePublish{
						Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
						Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
					},
				}}},
				Servers: []string{ms.server},
			}
		}
		_, detachErr := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Partial detach", Edits: []*dockwellv1.Edit{detachEdit("a", aDom), detachEdit("b", bDom)},
		}))
		if detachErr == nil || !strings.Contains(detachErr.Error(), "1 other domain in the zone remains active") {
			t.Fatalf("Y7 singular detach refusal = %v", detachErr)
		}

		// Y6: publish late.example.com and plan JOIN_BATCH while the batch is active.
		ms.publishOnOne(t, "late", lateDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		staleJoin, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: aDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}

		// Y4: wrap pub.Routes and cancel the whole 3-member batch; neither
		// checkBatchEndCompleteness nor Committed's reconciliation may call p.Routes.
		pub := ms.f.server.publisher
		var routeScans atomic.Int32
		origRoutes := pub.Routes
		pub.Routes = func(ctx context.Context, tx *store.Tx) (map[string]*resourcev1.Route, error) {
			routeScans.Add(1)
			return origRoutes(ctx, tx)
		}
		t.Cleanup(func() { pub.Routes = origRoutes })

		cancelPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: aDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, ZoneBatch: true, BatchId: batchID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, cancelPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("whole-batch Cancel: %s (%s)", got.GetState(), got.GetError())
		}
		if scans := routeScans.Load(); scans != 0 {
			t.Fatalf("Y4 batch Cancel ran %d full-install p.Routes scans, want 0 (must read members by RouteID only)", scans)
		}
		if bRow := ms.batchRow(t, batchID); bRow.Phase != store.DNSMoveBatchCancelled {
			t.Fatalf("batch phase after Cancel = %s, want cancelled", bRow.Phase)
		}

		// Y6: applying the stale planned JOIN_BATCH after the batch ended must fail at apply time and NOT revive the batch.
		pub.Routes = origRoutes
		if err := ms.applyWithPasskey(t, staleJoin.Msg.GetChange()); err == nil {
			t.Fatal("Y6 stale planned JOIN_BATCH succeeded after batch ended, want apply-time refusal")
		}
		if bRow := ms.batchRow(t, batchID); bRow.Phase != store.DNSMoveBatchCancelled {
			t.Fatalf("Y6 ended batch was revived to %s after stale JOIN_BATCH", bRow.Phase)
		}
	})
}

// X2, X3, X4, X5:
//   - X2: after delegation switches, a batch Release (or releasing the last
//     remaining active member via Traffic path) is refused with fact, consequence
//     and fix while another domain sits stranded on the old provider; releasing
//     one member while another stays active (Z4) still works.
//   - X3: during split delegation (before verified), Traffic path and critical
//     coverage alerts already mark the stranded domain down.
//   - X4: standalone moves get the same post-switch coverage alert, Traffic path
//     hold (CanFinish=false) and Finish refusal until the stranded sibling moves
//     or is removed.
//   - X5: when the stranded domain is on a second connection (cannot join), the
//     refusal fix says to publish through Hetzner instead of "Add it to the move".
func TestZoneBatchPostSwitchReleaseRefusedAndStandalonePostSwitchHold(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const appDom, apiDom, lateDom = "app.example.com", "api.example.com", "late.example.com"
		first := ms.addrs[ms.server].String()

		ms.publishOnOne(t, "app", appDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.publishOnOne(t, "api", apiDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, appDom, first)
		ms.answersAt(cftest.DefaultNameservers, apiDom, first)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start: %s (%s)", got.GetState(), got.GetError())
		}
		batchID := ms.evaluate(t, appDom).BatchID
		ms.evaluate(t, apiDom)

		// Publish late.example.com on cloudflare right before switching nameservers.
		ms.publishOnOne(t, "late", lateDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, lateDom, first)

		// X3: delegation is split (not yet agreed/verified) -> Traffic path and
		// critical coverage alert already surface late.example.com as post-switch down.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:       dnsproviders.DelegationSplit,
			Nameservers: append(slices.Clone(cftest.DefaultNameservers), dnsproviders.HetznerDefaultNameservers...),
			ParentTTL:   60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, appDom, first)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, apiDom, first)
		ms.observeMove(t, appDom, "split")
		ms.observeMove(t, apiDom, "split")

		tpSplit, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: appDom}))
		if err != nil {
			t.Fatal(err)
		}
		if b := tpSplit.Msg.GetPath().GetDnsMove().GetBatch(); b.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH || b.GetCanFinish() {
			t.Fatalf("X3 split delegation batch view = code=%v canFinish=%v, want BATCH_UNJOINED_AFTER_SWITCH and false", b.GetDetailCode(), b.GetCanFinish())
		}
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		ms.probedThroughAll(t, 5*time.Minute, appDom, apiDom)
		covSplit := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		if gapAl, ok := covSplit["dns-move-gap:batch:"+batchID+":unjoined"]; !ok || !strings.Contains(gapAl.Title, lateDom) {
			t.Fatalf("X3 split delegation coverage alert = %+v (all=%+v)", gapAl, covSplit)
		}

		// X2: batch Release after switch must be refused with fact, consequence and fix.
		_, relBatchErr := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE, ZoneBatch: true, BatchId: batchID,
		}))
		var refused *connect.Error
		if !errors.As(relBatchErr, &refused) || refused.Meta().Get(authapi.ReasonKey) != "dns_move_refused" ||
			!strings.Contains(relBatchErr.Error(), "can't release example.com's zone move") ||
			!strings.Contains(relBatchErr.Error(), "offline") {
			t.Fatalf("X2 batch Release refusal = %v, want structured refusal with consequence and fix", relBatchErr)
		}
		var prob revision.DNSMoveProblem
		if err := json.Unmarshal([]byte(refused.Meta().Get("Dockwell-Dns-Move")), &prob); err != nil ||
			prob.Code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH ||
			prob.BatchID != batchID || prob.Domain != "" {
			t.Fatalf("X2 batch Release refusal problem = %+v (%v)", prob, err)
		}

		// X2 + Z4: releasing ONE member while api stays active still works,
		// then releasing the LAST active member (api) is refused so the batch stays open.
		relApp, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: appDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
		}))
		if err != nil {
			t.Fatalf("Z4 per-member Release while api stays active: %v", err)
		}
		if got := ms.applyChange(t, relApp.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Z4 per-member Release apply: %s (%s)", got.GetState(), got.GetError())
		}
		if _, relLastErr := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: apiDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
		})); relLastErr == nil || !strings.Contains(relLastErr.Error(), "can't release example.com's zone move") {
			t.Fatalf("X2 releasing last active member should be refused: %v", relLastErr)
		}
		if bRow := ms.batchRow(t, batchID); bRow.Phase != store.DNSMoveBatchActive {
			t.Fatalf("X2 batch phase = %s, want active", bRow.Phase)
		}

		// Delete late, finish/clean up api, and verify X4 standalone post-switch rule on a fresh move.
		delRoute := func(name string) {
			t.Helper()
			if got := ms.applyChange(t, propose(t, ms.person, "Remove "+name, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
				Delete:   true,
			})); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("delete %s: %s (%s)", name, got.GetState(), got.GetError())
			}
		}
		delRoute("late")
		// Now releasing api (the last member) succeeds cleanly because no domain is stranded.
		relAPI, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: apiDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
		}))
		if err != nil {
			t.Fatalf("Release after removing stranded domain: %v", err)
		}
		if got := ms.applyChange(t, relAPI.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Release api: %s (%s)", got.GetState(), got.GetError())
		}
		delRoute("app")
		delRoute("api")

		// X4 + X5: standalone move on solo.example.com, with a sibling published
		// through cloudflare-b before the switch -> holds Finish, opens coverage
		// alert naming the sibling, and refusal fix says to publish through Hetzner (not "Add it to").
		const soloDom, otherConnDom = "solo.example.com", "stray.example.com"
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		ms.publishOnOne(t, "solo", soloDom, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)
		ms.answersAt(cftest.DefaultNameservers, soloDom, first)
		ms.moveAction(t, soloDom, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
		ms.evaluate(t, soloDom)

		// Connect cloudflare-b (same zone ID) and publish stray.example.com before switching delegation.
		apply(t, ms.person, propose(t, ms.person, "Connect cloudflare-b", dnsEdit("cloudflare-b", &resourcev1.DnsProvider{
			Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{ms.project},
		})))
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+otherConnDom, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: "stray"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: otherConnDom, Service: "web", Port: 8080,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare-b", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		})); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish %s: %s (%s)", otherConnDom, got.GetState(), got.GetError())
		}

		// Switch delegation to Hetzner and verify solo past quiet wait.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, soloDom, first)
		ms.observeMove(t, soloDom, "destination")
		ms.probedThrough(t, soloDom, 3*time.Minute)
		ms.evaluate(t, soloDom)

		// X4: Traffic path sets CanFinish=false and BATCH_UNJOINED_AFTER_SWITCH.
		tpSolo, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: soloDom}))
		if err != nil {
			t.Fatal(err)
		}
		if dm := tpSolo.Msg.GetPath().GetDnsMove(); dm.GetCanFinish() ||
			dm.GetDetailCode() != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH ||
			!slices.Equal(dm.GetSiblingZoneDomains(), []string{otherConnDom}) {
			t.Fatalf("X4 standalone post-switch view = canFinish=%v code=%v siblings=%v", dm.GetCanFinish(), dm.GetDetailCode(), dm.GetSiblingZoneDomains())
		}

		// X4: critical coverage alert opens for solo naming stray.example.com, with X5 fix.
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		ms.probedThrough(t, soloDom, 5*time.Minute)
		covSolo := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		soloAl, ok := covSolo["dns-move-gap:"+soloDom+":unjoined"]
		if !ok || !strings.Contains(soloAl.Title, otherConnDom) ||
			!strings.Contains(soloAl.Detail, "Publish it through Hetzner") ||
			strings.Contains(soloAl.Detail, "Add it to") {
			t.Fatalf("X4/X5 standalone coverage alert = %+v (all=%+v)", soloAl, covSolo)
		}

		// X4 + X5: standalone Finish is refused with BATCH_UNJOINED_AFTER_SWITCH and publish-through-Hetzner fix.
		_, soloFinErr := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: soloDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		}))
		if soloFinErr == nil || !strings.Contains(soloFinErr.Error(), "Publish it through Hetzner") || strings.Contains(soloFinErr.Error(), "Add it to") {
			t.Fatalf("X4/X5 standalone Finish refusal = %v", soloFinErr)
		}

		// Removing stray.example.com unblocks standalone Finish.
		delRoute("stray")
		finSolo, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: soloDom, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		}))
		if err != nil {
			t.Fatalf("standalone Finish after removing stray: %v", err)
		}
		if got := ms.applyChange(t, finSolo.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("standalone Finish apply: %s (%s)", got.GetState(), got.GetError())
		}
	})
}
