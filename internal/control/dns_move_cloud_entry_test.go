// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/control/domains"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func (ms *dnsMoveStand) enableDualStack(t *testing.T) {
	t.Helper()
	pub := ms.f.server.publisher
	prevServer := pub.Server
	a1 := netip.MustParseAddr("2001:db8::10")
	a2 := netip.MustParseAddr("2001:db8::20")
	pub.Server = func(ctx context.Context, server string) (publish.Facts, error) {
		f, err := prevServer(ctx, server)
		if err != nil {
			return f, err
		}
		switch server {
		case ms.server:
			f.Public = append(f.Public, a1)
		case ms.second:
			f.Public = append(f.Public, a2)
		}
		return f, nil
	}
}

func (ms *dnsMoveStand) wireCloudTrafficEntry() {
	ms.dom.CloudTrafficEntry = func(ctx context.Context, domain string) (*dockwellv1.CloudTrafficEntry, error) {
		var out *dockwellv1.CloudTrafficEntry
		err := ms.f.store.View(ctx, func(tx *store.Tx) error {
			assets, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
			if err != nil {
				return err
			}
			for i := range assets {
				a := assets[i]
				if !strings.EqualFold(a.Name, domain) || a.State == "retired" {
					continue
				}
				if a.State == "creating" {
					out = &dockwellv1.CloudTrafficEntry{
						Provider: "hetzner", Name: a.Marker, Location: a.Location,
					}
					return nil
				}
				if a.State != "ready" && a.State != "switching" {
					out = &dockwellv1.CloudTrafficEntry{
						Provider: "hetzner", Name: a.Marker, Location: a.Location,
						RemovalPending: true, CleanupNeeded: a.State == "cleanup",
					}
					return nil
				}
				removalPending := false
				if a.ResourceID != "" {
					if row, rerr := tx.GetResourceByID(ctx, a.ResourceID); rerr == nil && len(row.Spec) == 0 {
						removalPending = true
					}
				}
				addrs := []string{}
				if a.IPv4 != "" {
					addrs = append(addrs, a.IPv4)
				}
				if a.IPv6 != "" {
					addrs = append(addrs, a.IPv6)
				}
				out = &dockwellv1.CloudTrafficEntry{
					Provider: "hetzner", Name: a.Marker, Location: a.Location, Pool: "web",
					FloatingIp: a.IPv6 == "", Addresses: addrs, RemovalPending: removalPending,
				}
				return nil
			}
			return nil
		})
		return out, err
	}
}

func (ms *dnsMoveStand) seedReadyCloudEntry(t *testing.T, asset store.CloudAsset, floating bool) {
	t.Helper()
	if asset.Kind == "" {
		asset.Kind = string(cloud.EntryKind)
	}
	if asset.State == "" {
		asset.State = "ready"
	}
	if asset.Location == "" {
		asset.Location = "fsn1"
	}
	if asset.ChangeID == "" {
		asset.ChangeID = "chg_entry_" + asset.Marker
	}
	if asset.ResourceID == "" {
		asset.ResourceID = "ent_" + asset.Marker
	}
	// Keep the record keeper out until the asset owns DNS and the direct
	// records are withdrawn, as during a production cutover.
	if err := ms.f.server.fleetIngress.records.ChangeDNS(func() error {
		if err := ms.f.server.publisher.EntryDNS(t.Context(), asset, true, func(string) bool { return true }); err != nil {
			return err
		}
		return ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudAsset(t.Context(), asset)
		})
	}); err != nil {
		t.Fatalf("seed ready entry %s: %v", asset.Name, err)
	}
	_ = floating
}

func (ms *dnsMoveStand) hzRecords(domain, rrType string) []hztest.Record {
	const zone = "example.com"
	rel := strings.TrimSuffix(strings.ToLower(domain), "."+zone)
	if strings.EqualFold(rel, zone) {
		rel = "@"
	}
	for _, rr := range ms.hz.RRSets(zone) {
		if strings.EqualFold(rr.Name, rel) && strings.EqualFold(rr.Type, rrType) {
			return rr.Records
		}
	}
	return nil
}

func (ms *dnsMoveStand) answersTypeAt(nameservers []string, domain, rrType string, addrs ...string) {
	for _, ns := range nameservers {
		ms.del.SetAuthoritative(ns, domain, rrType, dnsproviders.AuthoritativeAnswer{
			Authoritative: true,
			Addresses:     addrs,
		})
	}
}

// ADR 0138, section 8, part e: moving a fleet domain behind a ready Hetzner
// Load Balancer (IPv4 + IPv6) from Cloudflare to Hetzner DNS publishes live
// entry A and AAAA records and held direct-server fallback receipts at the
// destination, verifies both families authoritatively (catching a missing AAAA),
// refuses Cloudflare proxy destination and mid-move entry changes, cleans up
// source records on Finish, and lets a subsequent entry removal restore direct
// server DNS on the new provider.
func TestCloudEntryMoveLoadBalancerStartVerifyFinishAndFallback(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		ms.enableDualStack(t)
		ms.wireCloudTrafficEntry()

		const domain = "lb.example.com"
		const lbV4, lbV6 = "198.51.100.50", "2001:db8::50"
		ms.seedLiveFleetDomainOnCloudflare(t, "lb", domain)
		lb := store.CloudAsset{
			ResourceID: "ent_lb", Marker: "dw-lb-1", Name: domain,
			IPv4: lbV4, IPv6: lbV6, State: "ready",
		}
		ms.seedReadyCloudEntry(t, lb, false)

		ms.answersTypeAt(cftest.DefaultNameservers, domain, "A", lbV4)
		ms.answersTypeAt(cftest.DefaultNameservers, domain, "AAAA", lbV6)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Pre-start Traffic path shows the Hetzner LB, keeps the DNS provider, and
		// omits withdrawn direct fallback receipts from Step 1.
		prePath, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if prePath.Msg.GetPath().GetCloudEntry() == nil || prePath.Msg.GetPath().GetEntry().GetProvider() != "cloudflare" {
			t.Fatalf("pre-start TrafficPath = %+v", prePath.Msg.GetPath())
		}
		for _, rec := range prePath.Msg.GetPath().GetEntry().GetRecords() {
			if rec.GetWithdrawn() {
				t.Fatalf("withdrawn direct fallback record leaked into TrafficPath: %+v", rec)
			}
		}

		// Cloudflare proxy destination is refused for a cloud-entry domain.
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY,
		})); err == nil || !strings.Contains(err.Error(), "proxy") {
			t.Fatalf("Start with PROXY on cloud entry = %v, want proxy refusal", err)
		}

		// Start move from Cloudflare to Hetzner DNS.
		startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatalf("Start move on LB domain: %v", err)
		}
		if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start apply = %v (%s)", got.GetState(), got.GetError())
		}

		// Hetzner DNS holds ONLY the live entry A and AAAA with the fleet-entry comment,
		// NEVER the direct server IPs.
		hzA := ms.hzRecords(domain, "A")
		hzAAAA := ms.hzRecords(domain, "AAAA")
		if len(hzA) != 1 || hzA[0].Value != lbV4 || hzA[0].Comment != "dockwell fleet entry dw-lb-1" {
			t.Fatalf("Hetzner A records after Start = %+v, want [%s]", hzA, lbV4)
		}
		if len(hzAAAA) != 1 || hzAAAA[0].Value != lbV6 || hzAAAA[0].Comment != "dockwell fleet entry dw-lb-1" {
			t.Fatalf("Hetzner AAAA records after Start = %+v, want [%s]", hzAAAA, lbV6)
		}

		// Store holds destination withdrawn direct fallback receipts for both servers and families.
		var dstFallbackCount int
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			rows, err := tx.CloudflareRecordsAll(t.Context())
			for _, r := range rows {
				if r.Provider == "hetzner" && strings.EqualFold(r.Name, domain) && r.ServerID != "" && r.State == store.CloudflareWithdrawn {
					dstFallbackCount++
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if dstFallbackCount != 4 {
			t.Fatalf("destination withdrawn direct fallback receipts = %d, want 4 (2 servers x A+AAAA)", dstFallbackCount)
		}

		// Creating another entry while moving is refused.
		if err := ms.f.server.publisher.EntryDNSCheck(t.Context(), domain); err == nil || !strings.Contains(err.Error(), "DNS provider move in progress") {
			t.Fatalf("EntryDNSCheck during move = %v, want move refusal", err)
		}

		// Move reaches dual_published with copyable nameservers and both sides' LB records.
		row := ms.observeMove(t, domain, "source")
		if row.Phase != store.DNSMoveDualPublished {
			t.Fatalf("phase after Start = %q (code %s), want dual_published", row.Phase, row.DetailCode)
		}
		midPath, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if len(midPath.Msg.GetPath().GetDnsMove().GetExpectedNameservers()) == 0 {
			t.Fatalf("expected nameservers hidden during LB dual_published: %+v", midPath.Msg.GetPath().GetDnsMove())
		}
		for _, rec := range midPath.Msg.GetPath().GetDnsMove().GetDestinationEntry().GetRecords() {
			if rec.GetWithdrawn() {
				t.Fatalf("withdrawn fallback leaked into destinationEntry: %+v", rec)
			}
		}

		// Switch delegation to Hetzner with only A answering first: must stay delegated
		// because LB AAAA is missing, and record a destination gap.
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, domain, "A", lbV4)
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, domain, "AAAA")
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		row = ms.observeMove(t, domain, "destination")
		if row.Phase != store.DNSMoveDelegated || row.DetailCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS.String() || row.DetailAddress != lbV6 {
			t.Fatalf("missing LB AAAA eval = phase %q code %q addr %q, want delegated AUTH_MISSING_ADDRESS %s", row.Phase, row.DetailCode, row.DetailAddress, lbV6)
		}
		if !slices.ContainsFunc(row.Gaps, func(g store.DNSMoveGap) bool { return g.Side == store.DNSMoveDestination && g.RecordType == "AAAA" }) {
			t.Fatalf("expected destination AAAA gap, got %+v", row.Gaps)
		}

		// Now Hetzner answers with both LB A and LB AAAA -> verified.
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, domain, "AAAA", lbV6)
		row = ms.observeMove(t, domain, "destination")
		if row.Phase != store.DNSMoveVerified {
			t.Fatalf("phase once both LB families answer = %q (code %s), want verified", row.Phase, row.DetailCode)
		}

		// Advance past quiet period and Finish.
		ms.advanceObserved(t, domain, 2*time.Minute)
		finishPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		}))
		if err != nil {
			t.Fatalf("Plan Finish on LB domain: %v", err)
		}
		if got := ms.applyChange(t, finishPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Finish apply = %v (%s)", got.GetState(), got.GetError())
		}

		// Cloudflare is completely clean; Hetzner still serves LB A and AAAA.
		if recs := ms.cf.Records("example.com"); len(recs) != 0 {
			t.Fatalf("Cloudflare records left after Finish: %+v", recs)
		}
		if got := ms.hzRecords(domain, "A"); len(got) != 1 || got[0].Value != lbV4 {
			t.Fatalf("Hetzner A after Finish = %+v", got)
		}
		if got := ms.hzRecords(domain, "AAAA"); len(got) != 1 || got[0].Value != lbV6 {
			t.Fatalf("Hetzner AAAA after Finish = %+v", got)
		}

		// Ultimate check: removing the Hetzner entry after Finish restores direct
		// server A and AAAA records on Hetzner DNS and deletes the LB records there.
		if err := ms.f.server.publisher.EntryDNS(t.Context(), lb, false, func(string) bool { return true }); err != nil {
			t.Fatalf("EntryDNS disable on new provider after Finish: %v", err)
		}
		afterA := ms.hzRecords(domain, "A")
		afterAAAA := ms.hzRecords(domain, "AAAA")
		if len(afterA) != 2 || slices.ContainsFunc(afterA, func(r hztest.Record) bool { return r.Value == lbV4 }) {
			t.Fatalf("Hetzner A after entry removal = %+v, want 2 direct server IPv4s without LB", afterA)
		}
		if len(afterAAAA) != 2 || slices.ContainsFunc(afterAAAA, func(r hztest.Record) bool { return r.Value == lbV6 }) {
			t.Fatalf("Hetzner AAAA after entry removal = %+v, want 2 direct server IPv6s without LB", afterAAAA)
		}
	})
}

// ADR 0138, section 8, part e: moving a fleet domain behind a Hetzner Floating
// IPv4 keeps direct server AAAA records live beside the entry A record, takes
// on a matching imported entry A at destination (refusing stale server IPv4 as a
// conflict until consented), restores the imported TTL and replaced backup on
// Cancel, and stamps the fleet-entry comment onto the retained entry record on
// Finish.
func TestCloudEntryMoveFloatingIPv4AndDirectIPv6CancelAndTakeOn(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		ms.enableDualStack(t)
		ms.wireCloudTrafficEntry()

		const domain = "fip.example.com"
		const fipV4 = "198.51.100.51"
		srv1V4 := ms.addrs[ms.server].String()
		ms.seedLiveFleetDomainOnCloudflare(t, "fip", domain)
		fip := store.CloudAsset{
			ResourceID: "ent_fip", Marker: "dw-fip-1", Name: domain,
			IPv4: fipV4, IPv6: "", State: "ready",
		}
		ms.seedReadyCloudEntry(t, fip, true)

		// Verify Floating IP left direct AAAA records live on Cloudflare beside entry A.
		cfRecs := ms.cf.Records("example.com")
		var cfA, cfAAAA int
		for _, r := range cfRecs {
			if strings.EqualFold(r.Name, domain) {
				switch r.Type {
				case "A":
					cfA++
				case "AAAA":
					cfAAAA++
				}
			}
		}
		if cfA != 1 || cfAAAA != 2 {
			t.Fatalf("Cloudflare records for floating IP = %d A, %d AAAA, want 1 A + 2 direct AAAA", cfA, cfAAAA)
		}

		// Seed destination Hetzner DNS with:
		// 1. A matching pre-existing entry A record (TTL 300, hand-made/imported)
		// 2. A stale conflicting direct server IPv4 record (must NOT be taken on live!)
		ms.hz.AddRecord("example.com", "fip", "A", fipV4, "imported", 300)
		ms.hz.AddRecord("example.com", "fip", "A", srv1V4, "stale-direct", 300)

		ms.answersTypeAt(cftest.DefaultNameservers, domain, "A", fipV4)
		ms.answersTypeAt(cftest.DefaultNameservers, domain, "AAAA", "2001:db8::10", "2001:db8::20")
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Start without takeover consent must refuse with dns_move_destination_conflict
		// naming ONLY the stale server IPv4 (the matching fipV4 is taken on).
		_, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
		}))
		var cerr *connect.Error
		if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "dns_move_destination_conflict" {
			t.Fatalf("Start with stale server IPv4 at destination = %v, want dns_move_destination_conflict", err)
		}
		var conflicts []revision.MoveConflictRecord
		if uerr := json.Unmarshal([]byte(cerr.Meta().Get("Dockwell-Conflict-Records")), &conflicts); uerr != nil {
			t.Fatalf("unmarshal conflicts: %v", uerr)
		}
		if len(conflicts) != 1 || conflicts[0].Content != srv1V4 {
			t.Fatalf("conflicts = %+v, want only stale %s", conflicts, srv1V4)
		}

		// Retry Start consenting to remove the stale conflict.
		startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
			TakesOver:   []*resourcev1.TakeOver{{RecordId: conflicts[0].ID}},
		}))
		if err != nil {
			t.Fatalf("Start with conflict takeover: %v", err)
		}
		if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start apply = %v (%s)", got.GetState(), got.GetError())
		}

		// Hetzner now holds ONLY fipV4 (TTL lowered to 60) + both direct server AAAA records.
		if got := ms.hzRecords(domain, "A"); len(got) != 1 || got[0].Value != fipV4 {
			t.Fatalf("Hetzner A after Start = %+v, want only %s", got, fipV4)
		}
		if got := ms.hzRecords(domain, "AAAA"); len(got) != 2 {
			t.Fatalf("Hetzner AAAA after Start = %+v, want 2 direct IPv6s", got)
		}

		// Cancel while still on Cloudflare: imported fipV4 stays with TTL restored to 300,
		// replaced srv1V4 backup is restored, direct AAAA records are deleted, Cloudflare untouched.
		ms.observeMove(t, domain, "source")
		cancelPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
		}))
		if err != nil {
			t.Fatalf("Plan Cancel: %v", err)
		}
		if got := ms.applyChange(t, cancelPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Cancel apply = %v (%s)", got.GetState(), got.GetError())
		}
		if got := ms.hzRecords(domain, "AAAA"); len(got) != 0 {
			t.Fatalf("Hetzner AAAA after Cancel = %+v, want empty", got)
		}
		afterCancelA := ms.hzRecords(domain, "A")
		if len(afterCancelA) != 2 ||
			!slices.ContainsFunc(afterCancelA, func(r hztest.Record) bool { return r.Value == fipV4 && r.Comment == "imported" }) ||
			!slices.ContainsFunc(afterCancelA, func(r hztest.Record) bool { return r.Value == srv1V4 }) {
			t.Fatalf("Hetzner A after Cancel = %+v, want imported %s and restored %s", afterCancelA, fipV4, srv1V4)
		}
		for _, rr := range ms.hz.RRSets("example.com") {
			if rr.Name == "fip" && rr.Type == "A" && rr.TTL != 300 {
				t.Fatalf("Hetzner A TTL after Cancel = %d, want restored 300", rr.TTL)
			}
		}

		// Re-start taking over only the stale conflict again, switch delegation, verify both
		// entry A and direct AAAAs, then Finish: retained imported fipV4 must get the fleet-entry comment!
		start2, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
			TakesOver:   []*resourcev1.TakeOver{{RecordId: conflicts[0].ID}},
		}))
		if err != nil {
			t.Fatalf("Start2: %v", err)
		}
		if got := ms.applyChange(t, start2.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start2 apply = %v (%s)", got.GetState(), got.GetError())
		}
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, domain, "A", fipV4)
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, domain, "AAAA", "2001:db8::10", "2001:db8::20")
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		row := ms.observeMove(t, domain, "destination")
		if row.Phase != store.DNSMoveVerified {
			t.Fatalf("Floating IP verify phase = %q (%s), want verified", row.Phase, row.DetailCode)
		}
		ms.advanceObserved(t, domain, 2*time.Minute)
		finishPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		}))
		if err != nil {
			t.Fatalf("Finish2: %v", err)
		}
		if got := ms.applyChange(t, finishPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Finish2 apply = %v (%s)", got.GetState(), got.GetError())
		}
		finalA := ms.hzRecords(domain, "A")
		if len(finalA) != 1 || finalA[0].Value != fipV4 || finalA[0].Comment != "dockwell fleet entry dw-fip-1" {
			t.Fatalf("Hetzner A after Finish of imported entry = %+v, want fleet-entry comment", finalA)
		}
	})
}

// ADR 0138, section 8, part e: Release DNS management on a cloud-entry move
// leaves both providers' entry records with the operator, pins fleet DNS-01
// renewal, and lets EntryDNS(..., false) succeed afterward so the operator can
// remove the Hetzner entry and stop billing cleanly.
func TestCloudEntryMoveReleaseAndManualRemoval(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const domain = "rel-lb.example.com"
		const lbV4 = "198.51.100.52"
		ms.seedLiveFleetDomainOnCloudflare(t, "rel-lb", domain)
		lb := store.CloudAsset{
			ResourceID: "ent_rel_lb", Marker: "dw-rel-1", Name: domain,
			IPv4: lbV4, State: "ready",
		}
		ms.seedReadyCloudEntry(t, lb, false)

		ms.answersTypeAt(cftest.DefaultNameservers, domain, "A", lbV4)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start apply = %v (%s)", got.GetState(), got.GetError())
		}
		ms.observeMove(t, domain, "source")

		relPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE,
		}))
		if err != nil {
			t.Fatalf("Plan Release: %v", err)
		}
		rs := releaseStep(relPlan.Msg.GetChange())
		if rs == nil || !strings.Contains(rs.GetWas(), lbV4) {
			t.Fatalf("release step Was = %+v, want entry IP %s", rs, lbV4)
		}
		if got := ms.applyChange(t, relPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Release apply = %v (%s)", got.GetState(), got.GetError())
		}

		// Both providers still hold the live LB record; all Dockwell receipts are gone.
		if len(ms.cf.Records("example.com")) != 1 || len(ms.hzRecords(domain, "A")) != 1 {
			t.Fatalf("expected both providers to keep live LB record on Release: cf=%+v hz=%+v", ms.cf.Records("example.com"), ms.hzRecords(domain, "A"))
		}
		// Removing the Hetzner entry on the now-manual-DNS route succeeds without failing
		// on missing managed direct records.
		if err := ms.f.server.publisher.EntryDNS(t.Context(), lb, false, func(string) bool { return true }); err != nil {
			t.Fatalf("EntryDNS disable after Release DNS management = %v, want nil", err)
		}
		// Emergency fallback also succeeds cleanly.
		if _, err := ms.f.server.publisher.FallbackEntryDNS(t.Context(), lb, publish.EntryFallback{Exclude: ms.server, Emergency: true}, func(store.CloudflareRecord) bool { return false }); err != nil {
			t.Fatalf("FallbackEntryDNS emergency after Release = %v, want nil", err)
		}
	})
}

// ADR 0138, section 8, part e: server evacuation / emergency fallback while a
// cloud-entry DNS move is active restores direct records and deletes entry
// records on BOTH source and destination providers.
func TestCloudEntryMoveMidMoveFallbackAcrossBothProviders(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const domain = "fb-lb.example.com"
		const lbV4 = "198.51.100.53"
		secondV4 := ms.addrs[ms.second].String()
		ms.seedLiveFleetDomainOnCloudflare(t, "fb-lb", domain)
		lb := store.CloudAsset{
			ResourceID: "ent_fb_lb", Marker: "dw-fb-1", Name: domain,
			IPv4: lbV4, State: "ready",
		}
		ms.seedReadyCloudEntry(t, lb, false)

		ms.answersTypeAt(cftest.DefaultNameservers, domain, "A", lbV4)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start apply = %v (%s)", got.GetState(), got.GetError())
		}

		working, err := ms.f.server.publisher.FallbackEntryDNS(t.Context(), lb, publish.EntryFallback{Exclude: ms.server}, func(store.CloudflareRecord) bool { return true })
		if err != nil || !working {
			t.Fatalf("FallbackEntryDNS mid-move = (%v, %v), want (true, nil)", working, err)
		}

		// Both Cloudflare and Hetzner DNS now serve ONLY the remaining server's direct IPv4
		// with zero LB entry records left on either provider.
		cfRecs := ms.cf.Records("example.com")
		if len(cfRecs) != 1 || cfRecs[0].Content != secondV4 {
			t.Fatalf("Cloudflare after mid-move fallback = %+v, want only %s", cfRecs, secondV4)
		}
		hzRecs := ms.hzRecords(domain, "A")
		if len(hzRecs) != 1 || hzRecs[0].Value != secondV4 {
			t.Fatalf("Hetzner after mid-move fallback = %+v, want only %s", hzRecs, secondV4)
		}

		// E7: Once the entry retires and the leaving server drops off the route,
		// move evaluation verifies the remaining server's restored direct IPv4
		// on Hetzner and Finish completes cleanly onto Hetzner direct DNS.
		lb.State = "retired"
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudAsset(t.Context(), lb)
		}); err != nil {
			t.Fatal(err)
		}
		dropRes, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
			Summary: "Drop leaving server after fallback",
			Edits: []*dockwellv1.Edit{{
				Resource: &dockwellv1.ResourceRef{Kind: "route", Scope: ms.env, Name: "fb-lb"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
					Domain: domain, Service: "web", Port: 8080,
					Fleet: &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{
						Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
						Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
					},
				}}},
				Servers: []string{ms.second},
			}},
		}))
		if err != nil {
			t.Fatalf("propose drop leaving server after fallback: %v", err)
		}
		if got := ms.applyChange(t, dropRes.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply drop leaving server = %v (%s)", got.GetState(), got.GetError())
		}
		ms.answersTypeAt(hztest.DefaultNameservers, domain, "A", secondV4)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: hztest.DefaultNameservers, ParentTTL: 60,
		})
		ms.evaluate(t, domain)
		ms.advance(2 * time.Minute)
		ms.evaluate(t, domain)

		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if dm := tp.Msg.GetPath().GetDnsMove(); dm.GetPhase() != dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED || !dm.GetCanFinish() {
			t.Fatalf("move after mid-move fallback + entry retirement = phase=%v canFinish=%v detail=%v", dm.GetPhase(), dm.GetCanFinish(), dm.GetDetailCode())
		}
		finishPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
		}))
		if err != nil {
			t.Fatalf("Plan Finish after mid-move fallback: %v", err)
		}
		if got := ms.applyChange(t, finishPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Finish after mid-move fallback = %v (%s)", got.GetState(), got.GetError())
		}
		if len(ms.cf.Records("example.com")) != 0 {
			t.Fatalf("Cloudflare records left after Finish = %+v", ms.cf.Records("example.com"))
		}
		if hzAfter := ms.hzRecords(domain, "A"); len(hzAfter) != 1 || hzAfter[0].Value != secondV4 {
			t.Fatalf("Hetzner records after Finish = %+v, want [%s]", hzAfter, secondV4)
		}
	})
}

// ADR 0138, section 8, parts d1 + e: single-domain DNS-01 certificate renewal
// hands off cleanly to the destination provider during the quiet wait on a
// Hetzner Load Balancer domain where every direct server receipt is withdrawn.
func TestCloudEntryMoveDNS01RenewalHandoffDuringQuietWait(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms, ca := newMoveRenewalStand(t, backend)
		ms.enableDualStack(t)
		ms.wireCloudTrafficEntry()

		const domain = "cert-lb.example.com"
		const lbV4, lbV6 = "198.51.100.54", "2001:db8::54"

		ms.answersTypeAt(cftest.DefaultNameservers, domain, "A", lbV4)
		ms.answersTypeAt(cftest.DefaultNameservers, domain, "AAAA", lbV6)
		ms.del.SetZoneTTL("example.com", 3600)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 3600,
		})

		ms.seedLiveFleetDomainOnCloudflare(t, "cert-lb", domain)
		lb := store.CloudAsset{
			ResourceID: "ent_cert_lb", Marker: "dw-cert-1", Name: domain,
			IPv4: lbV4, IPv6: lbV6, State: "ready",
		}
		ms.seedReadyCloudEntry(t, lb, false)

		startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start apply = %v (%s)", got.GetState(), got.GetError())
		}

		// Switch delegation to Hetzner DNS (inside the 1 h quiet period, before Finish).
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, domain, "A", lbV4)
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, domain, "AAAA", lbV6)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 3600,
		})
		row := ms.observeMove(t, domain, "destination")
		if row.Phase != store.DNSMoveVerified {
			t.Fatalf("phase = %q (%s), want verified", row.Phase, row.DetailCode)
		}

		// Trigger DNS-01 certificate renewal during the quiet wait: must prove via Hetzner!
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatalf("certificates.Tick: %v", err)
		}
		ca.mu.Lock()
		verified := slices.Clone(ca.verifiedBy)
		ca.mu.Unlock()
		if !slices.Contains(verified, "hetzner") {
			t.Fatalf("ACME DNS-01 verifiedBy = %v, want hetzner handoff during quiet wait on LB domain", verified)
		}

		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		ren := tp.Msg.GetPath().GetDnsMove().GetCertificateRenewal()
		if ren == nil || ren.GetProvider() != "hetzner" || !ren.GetHandedOff() ||
			ren.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATED_TO_DESTINATION {
			t.Fatalf("TrafficPath certificateRenewal = %+v, want handed off to hetzner", ren)
		}
	})
}

// ADR 0138, section 8, parts c + e: a zone batch includes ready Hetzner Load
// Balancer and Floating IPv4 domains on Start and JOIN_BATCH while still
// refusing/holding when another domain has an in-transition Hetzner entry.
func TestZoneBatchIncludesReadyCloudEntryAndBlocksInTransitionEntry(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		ms.enableDualStack(t)
		ms.wireCloudTrafficEntry()

		const lbDomain = "lb.example.com"
		const webDomain = "web.example.com"
		const changingDomain = "changing.example.com"
		const lateFipDomain = "late-fip.example.com"
		const lbV4, lbV6 = "198.51.100.60", "2001:db8::60"
		const lateV4 = "198.51.100.61"
		srv1V4, srv2V4 := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()

		ms.seedLiveFleetDomainOnCloudflare(t, "lb", lbDomain)
		ms.seedReadyCloudEntry(t, store.CloudAsset{
			ResourceID: "ent_b_lb", Marker: "dw-b-lb", Name: lbDomain,
			IPv4: lbV4, IPv6: lbV6, State: "ready",
		}, false)
		ms.seedLiveFleetDomainOnCloudflare(t, "web", webDomain)
		ms.seedLiveFleetDomainOnCloudflare(t, "changing", changingDomain)
		// Mark changing.example.com as having an in-transition Hetzner entry (switching).
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudAsset(t.Context(), store.CloudAsset{
				ResourceID: "ent_changing", ChangeID: "chg_c", Marker: "dw-c",
				Kind: string(cloud.EntryKind), Name: changingDomain, IPv4: "198.51.100.62", State: "switching",
			})
		}); err != nil {
			t.Fatal(err)
		}

		ms.answersTypeAt(cftest.DefaultNameservers, lbDomain, "A", lbV4)
		ms.answersTypeAt(cftest.DefaultNameservers, lbDomain, "AAAA", lbV6)
		ms.answersTypeAt(cftest.DefaultNameservers, webDomain, "A", srv1V4, srv2V4)
		ms.answersTypeAt(cftest.DefaultNameservers, webDomain, "AAAA", "2001:db8::10", "2001:db8::20")
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})

		// Batch Start must refuse while changing.example.com is switching.
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: lbDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		})); err == nil || !strings.Contains(err.Error(), "Hetzner Cloud entry change in progress") {
			t.Fatalf("Batch Start with switching cloud entry = %v, want Hetzner Cloud entry change in progress refusal", err)
		}

		// E4: Batch Start with a cleanup-stuck cloud entry points to removal review, not "Wait".
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudAsset(t.Context(), store.CloudAsset{
				ResourceID: "ent_changing", ChangeID: "chg_c", Marker: "dw-c",
				Kind: string(cloud.EntryKind), Name: changingDomain, IPv4: "198.51.100.62", State: "cleanup",
			})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: lbDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		})); err == nil || !strings.Contains(err.Error(), "Review its removal in Traffic path") || strings.Contains(err.Error(), "Wait") {
			t.Fatalf("E4 Batch Start with cleanup cloud entry = %v, want Review its removal (no Wait)", err)
		}

		// Retire changing.example.com's entry and remove its route so the zone has lb + web.
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudAsset(t.Context(), store.CloudAsset{
				ResourceID: "ent_changing", ChangeID: "chg_c", Marker: "dw-c",
				Kind: string(cloud.EntryKind), Name: changingDomain, State: "retired",
			})
		}); err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Remove changing", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(resource.Kind("route")), Scope: ms.env, Name: "changing"},
			Delete:   true,
		})); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("remove changing: %v", got.GetError())
		}

		// Traffic path on the ready LB domain previews BOTH lb.example.com and web.example.com!
		pre, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: lbDomain}))
		if err != nil {
			t.Fatal(err)
		}
		if pv := pre.Msg.GetZoneBatchPreview(); pv == nil || !slices.Equal(pv.GetDomains(), []string{lbDomain, webDomain}) {
			t.Fatalf("zoneBatchPreview on ready LB domain = %+v, want [%s %s]", pv, lbDomain, webDomain)
		}

		// Start zone batch moving both lb.example.com and web.example.com in one change.
		startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: lbDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", ZoneBatch: true,
		}))
		if err != nil {
			t.Fatalf("Batch Start with ready LB: %v", err)
		}
		if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Batch Start apply = %v (%s)", got.GetState(), got.GetError())
		}
		ms.observeMove(t, lbDomain, "source")
		ms.observeMove(t, webDomain, "source")

		tp1, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: lbDomain}))
		if err != nil {
			t.Fatal(err)
		}
		batch := tp1.Msg.GetPath().GetDnsMove().GetBatch()
		if batch == nil || len(batch.GetMembers()) != 2 || len(batch.GetExpectedNameservers()) == 0 {
			t.Fatalf("batch after Start = %+v, want 2 members with nameservers", batch)
		}

		// Add a late-arriving ready Floating IPv4 domain in the same zone: batch holds
		// nameservers under unjoinedDomains (NOT blockedZoneDomains) and JOIN_BATCH adds it.
		ms.seedLiveFleetDomainOnCloudflare(t, "late-fip", lateFipDomain)
		ms.seedReadyCloudEntry(t, store.CloudAsset{
			ResourceID: "ent_late_fip", Marker: "dw-late-fip", Name: lateFipDomain,
			IPv4: lateV4, State: "ready",
		}, true)
		ms.answersTypeAt(cftest.DefaultNameservers, lateFipDomain, "A", lateV4)
		ms.answersTypeAt(cftest.DefaultNameservers, lateFipDomain, "AAAA", "2001:db8::10", "2001:db8::20")

		tpHold, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: lbDomain}))
		if err != nil {
			t.Fatal(err)
		}
		heldBatch := tpHold.Msg.GetPath().GetDnsMove().GetBatch()
		if !slices.Equal(heldBatch.GetUnjoinedDomains(), []string{lateFipDomain}) || len(heldBatch.GetBlockedZoneDomains()) != 0 || len(heldBatch.GetExpectedNameservers()) != 0 {
			t.Fatalf("batch with unjoined ready Floating IP = unjoined:%v blocked:%v ns:%v", heldBatch.GetUnjoinedDomains(), heldBatch.GetBlockedZoneDomains(), heldBatch.GetExpectedNameservers())
		}

		joinPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: lateFipDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH,
			ZoneBatch: true, BatchId: batch.GetId(),
		}))
		if err != nil {
			t.Fatalf("JOIN_BATCH for ready Floating IP: %v", err)
		}
		if got := ms.applyChange(t, joinPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("JOIN_BATCH apply = %v (%s)", got.GetState(), got.GetError())
		}

		// Switch delegation, answer authoritatively for all 3 domains, verify & Finish together.
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, lbDomain, "A", lbV4)
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, lbDomain, "AAAA", lbV6)
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, webDomain, "A", srv1V4, srv2V4)
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, webDomain, "AAAA", "2001:db8::10", "2001:db8::20")
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, lateFipDomain, "A", lateV4)
		ms.answersTypeAt(dnsproviders.HetznerDefaultNameservers, lateFipDomain, "AAAA", "2001:db8::10", "2001:db8::20")
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 60,
		})
		for _, dom := range []string{lbDomain, webDomain, lateFipDomain} {
			row := ms.observeMove(t, dom, "destination")
			if row.Phase != store.DNSMoveVerified {
				t.Fatalf("%s phase = %q (%s), want verified", dom, row.Phase, row.DetailCode)
			}
		}
		ms.probedThroughAll(t, 2*time.Minute, lbDomain, webDomain, lateFipDomain)

		finPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: lbDomain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH,
			ZoneBatch: true, BatchId: batch.GetId(),
		}))
		if err != nil {
			t.Fatalf("Batch Finish: %v", err)
		}
		if got := ms.applyChange(t, finPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Batch Finish apply = %v (%s)", got.GetState(), got.GetError())
		}
		if recs := ms.cf.Records("example.com"); len(recs) != 0 {
			t.Fatalf("Cloudflare records remaining after batch Finish: %+v", recs)
		}
		if got := ms.hzRecords(lbDomain, "A"); len(got) != 1 || got[0].Value != lbV4 {
			t.Fatalf("Hetzner lb A = %+v", got)
		}
		if got := ms.hzRecords(lateFipDomain, "A"); len(got) != 1 || got[0].Value != lateV4 {
			t.Fatalf("Hetzner late-fip A = %+v", got)
		}
		if got := ms.hzRecords(lateFipDomain, "AAAA"); len(got) != 2 {
			t.Fatalf("Hetzner late-fip AAAA = %+v", got)
		}
	})
}

// ADR 0138, section 8, part e: drift detection recognizes live Hetzner Cloud
// entry receipts on both Cloudflare and Hetzner DNS (never false-positive gone)
// and detects when an entry record is deleted externally.
func TestDriftRecognizesCloudEntryRecordsOnCloudflareAndHetzner(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "drift-lb.example.com"
	const lbV4 = "198.51.100.70"
	ms.seedLiveFleetDomainOnCloudflare(t, "drift-lb", domain)
	lb := store.CloudAsset{
		ResourceID: "ent_drift_lb", Marker: "dw-drift-1", Name: domain,
		IPv4: lbV4, State: "ready",
	}
	ms.seedReadyCloudEntry(t, lb, false)

	// Drift on Cloudflare must keep the entry receipt marked published (not gone).
	if err := ms.f.server.publisher.Drift(t.Context()); err != nil {
		t.Fatalf("Drift on Cloudflare: %v", err)
	}
	var entryRow store.CloudflareRecord
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		for _, r := range rows {
			if strings.EqualFold(r.Name, domain) && r.Fleet && r.ServerID == "" {
				entryRow = r
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if entryRow.ID == "" || entryRow.State != store.CloudflarePublished {
		t.Fatalf("entry receipt after Cloudflare drift = %+v, want published", entryRow)
	}

	// Delete the live entry record externally in Cloudflare -> drift marks it gone.
	ms.cf.Remove("example.com", entryRow.ID)
	if err := ms.f.server.publisher.Drift(t.Context()); err != nil {
		t.Fatalf("Drift after external delete: %v", err)
	}
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		var err error
		entryRow, err = tx.CloudflareRecordByID(t.Context(), entryRow.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if entryRow.State != store.CloudflareGone {
		t.Fatalf("entry receipt after external delete + drift = %q, want gone", entryRow.State)
	}
}

type noopCloudEntryProvider struct{}

func (noopCloudEntryProvider) PlanServerEntryRemoval(context.Context, string, bool) ([]revision.Edit, []revision.Note, error) {
	return nil, nil, nil
}

func (noopCloudEntryProvider) PlanCloud(context.Context, string, revision.CloudEdit) ([]resource.Step, error) {
	return nil, nil
}

func (noopCloudEntryProvider) ApplyCloud(context.Context, store.Change, revision.CloudEdit, resource.ProviderStep) error {
	return nil
}

func wireCloudEntryRecordKeeper(_ *dnsMoveStand, srv *Server) {
	srv.fleetIngress.records.External = func(ctx context.Context, domain string) (bool, bool, error) {
		return cloudOwnsDNS(ctx, srv.store, domain)
	}
}

// E1, E2, E4, E6:
//   - E1: Port-only route edits while an entry is switching, after its removal
//     revision has committed (cleared spec before DNS step), or during partial
//     fallback keep every entry-owned / restored direct record intact.
//   - E2: Changing a route's server placement on an entry domain (such as moving
//     to servers outside the entry's pool) is refused with fact, consequence, fix.
//   - E4: In-transition entries (creating, switching, cleanup) mark
//     PendingCloudEntry and omit ZoneBatchPreview on GetTrafficPath; cleanup
//     refuses Start with cloud_entry_cleanup pointing to removal review (not wait).
//   - E6: Moving a ready entry to ROUTE_WAY_PROXY refuses with structured
//     cloud_entry_proxy and a fix naming DNS-only records.
func TestCloudEntryRouteEditsKeepDNSDuringTransitionAndRefuseServerChanges(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend, wireCloudEntryRecordKeeper)
		ms.wireCloudTrafficEntry()
		ms.f.engine.SetCloudProvider(noopCloudEntryProvider{})

		const domain, peerDomain = "edit-lb.example.com", "peer-edit.example.com"
		const lbV4 = "198.51.100.60"
		ms.seedLiveFleetDomainOnCloudflare(t, "edit-lb", domain)
		ms.publishOnOne(t, "peer-edit", peerDomain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)

		var orgID string
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			org, oerr := tx.Organization(t.Context())
			if oerr != nil {
				return oerr
			}
			orgID = org.ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Create a real FleetEntry revision via internal/revision so we can later
		// commit its deletion revision cleanly (E1b).
		entryCreate, err := ms.f.engine.Propose(t.Context(), revision.Proposal{
			Summary: "Create fleet entry for test",
			Actor:   "person:admin",
			Edits: []revision.Edit{{
				Ref:        resource.Ref{Kind: cloud.EntryKind, Scope: orgID, Name: domain},
				MustCreate: true,
				Spec: &resourcev1.FleetEntry{
					Provider: "hetzner", Location: "fsn1", Pool: "web",
					LoadBalancerType: "lb11", ConnectionRevision: 1,
				},
			}},
		})
		if err != nil {
			t.Fatalf("propose entry create: %v", err)
		}
		if err := ms.f.engine.Apply(t.Context(), entryCreate.Change); err != nil {
			t.Fatalf("apply entry create: %v", err)
		}
		entryID := entryCreate.Resources[0].ID

		lb := store.CloudAsset{
			ResourceID: entryID, Marker: "dw-edit-1", Kind: string(cloud.EntryKind),
			Name: domain, IPv4: lbV4, Location: "fsn1", State: "ready",
		}
		ms.seedReadyCloudEntry(t, lb, false)

		proposePortEdit := func(port uint32, move *resourcev1.RouteDnsMove, servers []string) (*dockwellv1.Change, error) {
			pub := &resourcev1.RoutePublish{
				Provider: "cloudflare",
				Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
				Move:     move,
			}
			res, perr := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Edit edit-lb route",
				Edits: []*dockwellv1.Edit{{
					Resource: &dockwellv1.ResourceRef{Kind: "route", Scope: ms.env, Name: "edit-lb"},
					Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
						Domain: domain, Service: "web", Port: port,
						Fleet: &resourcev1.RouteFleet{}, Publish: pub,
					}}},
					Servers: servers,
				}},
			}))
			if perr != nil {
				return nil, perr
			}
			return res.Msg.GetChange(), nil
		}

		// E6: Moving a ready entry to ROUTE_WAY_PROXY returns structured
		// dns_provider_move_unsupported (cloud_entry_proxy) with fix.
		_, proxyErr := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_PROXY,
		}))
		var cerr *connect.Error
		if !errors.As(proxyErr, &cerr) ||
			cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" ||
			cerr.Meta().Get("Dockwell-Move-Subreason") != "cloud_entry_proxy" ||
			!strings.Contains(proxyErr.Error(), "DNS-only records") {
			t.Fatalf("E6 proxy move refusal = %v, want cloud_entry_proxy with DNS-only fix", proxyErr)
		}

		// E2: Moving the route to a different server set (outside the entry's
		// pool / dropping a pool server) is refused with fact, consequence, fix.
		if _, err := proposePortEdit(8080, nil, []string{ms.second}); err == nil ||
			!strings.Contains(err.Error(), "Hetzner Cloud entry") ||
			!strings.Contains(err.Error(), "pointing at servers that no longer serve") ||
			!strings.Contains(err.Error(), "Remove the Hetzner Cloud entry in Traffic path") {
			t.Fatalf("E2 server-set change on entry domain = %v, want fact+consequence+fix refusal", err)
		}

		// E1a: Port-only edit while entry is in State="switching" must keep the
		// live entry A record on Cloudflare and leave direct A receipts withdrawn.
		lb.State = "switching"
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudAsset(t.Context(), lb)
		}); err != nil {
			t.Fatal(err)
		}
		// E4: GetTrafficPath while switching marks PendingCloudEntry and omits ZoneBatchPreview.
		tpSwitch, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if tpSwitch.Msg.GetPath().GetPendingCloudEntry() == nil || tpSwitch.Msg.GetZoneBatchPreview() != nil {
			t.Fatalf("E4 switching TrafficPath: pending=%+v preview=%+v, want pending set and nil preview",
				tpSwitch.Msg.GetPath().GetPendingCloudEntry(), tpSwitch.Msg.GetZoneBatchPreview())
		}

		chg1, err := proposePortEdit(8081, nil, []string{ms.server, ms.second})
		if err != nil {
			t.Fatalf("E1a port-only edit during switching: %v", err)
		}
		if got := ms.applyChange(t, chg1); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("E1a apply = %v (%s)", got.GetState(), got.GetError())
		}
		cfRecs := ms.cf.Records("example.com")
		hasLiveLB := slices.ContainsFunc(cfRecs, func(r cftest.Record) bool {
			return strings.EqualFold(r.Name, domain) && r.Type == "A" && r.Content == lbV4
		})
		if !hasLiveLB {
			t.Fatalf("E1a switching port-only edit deleted entry A %s: cf=%+v", lbV4, cfRecs)
		}
		if ownsV4, _, err := cloudOwnsDNS(t.Context(), ms.f.store, domain); err != nil || !ownsV4 {
			t.Fatalf("E1a shared cloudOwnsDNS during switching = (%v, %v), want (true, nil)", ownsV4, err)
		}

		// E4: Entry in State="cleanup" refuses Start with cloud_entry_cleanup
		// pointing to removal review (never "Wait") and sets CleanupNeeded in TrafficPath.
		// Finish any keeper writes before simulating cleanup. The keeper may
		// restore direct records in cleanup, so return to ready under the same lock.
		if err := ms.f.server.fleetIngress.records.ChangeDNS(func() error {
			lb.State = "cleanup"
			if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
				return tx.PutCloudAsset(t.Context(), lb)
			}); err != nil {
				return err
			}
			_, cleanErr := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
				Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
				DnsProvider: "hetzner",
			}))
			var cerr *connect.Error
			if !errors.As(cleanErr, &cerr) ||
				cerr.Meta().Get(authapi.ReasonKey) != "dns_provider_move_unsupported" ||
				cerr.Meta().Get("Dockwell-Move-Subreason") != "cloud_entry_cleanup" ||
				!strings.Contains(cleanErr.Error(), "Review its removal") ||
				strings.Contains(cleanErr.Error(), "Wait") {
				t.Fatalf("E4 cleanup Start refusal = %v, want cloud_entry_cleanup with Review its removal (no Wait)", cleanErr)
			}
			tpClean, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
			if err != nil {
				return err
			}
			if !tpClean.Msg.GetPath().GetPendingCloudEntry().GetCleanupNeeded() || tpClean.Msg.GetZoneBatchPreview() != nil {
				t.Fatalf("E4 cleanup TrafficPath: pending=%+v preview=%+v", tpClean.Msg.GetPath().GetPendingCloudEntry(), tpClean.Msg.GetZoneBatchPreview())
			}
			lb.State = "ready"
			return ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
				return tx.PutCloudAsset(t.Context(), lb)
			})
		}); err != nil {
			t.Fatal(err)
		}

		// E1c: Partial fallback during an active DNS move (Cloudflare already
		// restored direct A while Hetzner still holds entry A, asset still ready):
		// neither a port-only edit nor Cancel may delete Cloudflare's restored
		// direct A or re-create the entry A on Cloudflare.
		ms.answersTypeAt(cftest.DefaultNameservers, domain, "A", lbV4)
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		startPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START,
			DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatalf("Start move before partial fallback: %v", err)
		}
		if got := ms.applyChange(t, startPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("Start move apply = %v (%s)", got.GetState(), got.GetError())
		}
		// Simulate partial fallback: Cloudflare fell back to direct A (entry
		// record and receipt deleted, direct server A published), while Hetzner
		// still holds the entry A.
		var cfEntryID string
		var cfDirect []store.CloudflareRecord
		if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			rows, rerr := tx.CloudflareRecordsAll(t.Context())
			for _, r := range rows {
				if !strings.EqualFold(r.Name, domain) || r.Provider != "cloudflare" || r.Type != "A" {
					continue
				}
				if r.Fleet && r.ServerID == "" {
					cfEntryID = r.ID
				} else {
					cfDirect = append(cfDirect, r)
				}
			}
			return rerr
		}); err != nil {
			t.Fatal(err)
		}
		if cfEntryID == "" || len(cfDirect) != 2 {
			t.Fatalf("E1c fallback setup: entry receipt %q, direct receipts %+v, want one entry and two direct receipts", cfEntryID, cfDirect)
		}
		ms.cf.Remove("example.com", cfEntryID)
		if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.DeleteCloudflareRecord(t.Context(), cfEntryID)
		}); err != nil {
			t.Fatal(err)
		}
		for _, d := range cfDirect {
			if err := ms.f.server.publisher.PutBack(t.Context(), d.ID); err != nil {
				t.Fatalf("PutBack restored direct %s: %v", d.ServerID, err)
			}
		}

		// Port-only edit during partial fallback keeps Cloudflare's restored direct A
		// AND Hetzner's entry A without recreating entry A on Cloudflare.
		activeMove := &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS}
		chg2, err := proposePortEdit(8082, activeMove, []string{ms.server, ms.second})
		if err != nil {
			t.Fatalf("E1c port-only edit during partial fallback: %v", err)
		}
		if got := ms.applyChange(t, chg2); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("E1c port-only apply = %v (%s)", got.GetState(), got.GetError())
		}
		cfAfterPartial := ms.cf.Records("example.com")
		var cfDirectLive int
		for _, r := range cfAfterPartial {
			if !strings.EqualFold(r.Name, domain) || r.Type != "A" {
				continue
			}
			if r.Content == lbV4 {
				t.Fatalf("E1c port-only edit re-created entry A on already-restored Cloudflare scope: %+v", cfAfterPartial)
			}
			cfDirectLive++
		}
		if cfDirectLive != 2 {
			t.Fatalf("E1c port-only edit dropped restored Cloudflare direct A records: got %d (%+v), want 2", cfDirectLive, cfAfterPartial)
		}
		if hzLive := ms.hzRecords(domain, "A"); len(hzLive) != 1 || hzLive[0].Value != lbV4 {
			t.Fatalf("E1c Hetzner entry A changed during port edit: %+v", hzLive)
		}

		// Cancel move during partial fallback keeps Cloudflare's 2 restored direct
		// A records untouched and deletes Hetzner's entry A.
		cancelPlan, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL,
		}))
		if err != nil {
			t.Fatalf("E1c Plan Cancel during partial fallback: %v", err)
		}
		if got := ms.applyChange(t, cancelPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("E1c Cancel apply = %v (%s)", got.GetState(), got.GetError())
		}
		if len(ms.hzRecords(domain, "A")) != 0 {
			t.Fatalf("E1c Hetzner still holds entry A after Cancel: %+v", ms.hzRecords(domain, "A"))
		}
		cfAfterCancel := ms.cf.Records("example.com")
		cfDirectLive = 0
		for _, r := range cfAfterCancel {
			if !strings.EqualFold(r.Name, domain) || r.Type != "A" {
				continue
			}
			if r.Content == lbV4 {
				t.Fatalf("E1c Cancel re-created entry A on already-restored Cloudflare scope: %+v", cfAfterCancel)
			}
			cfDirectLive++
		}
		if cfDirectLive != 2 {
			t.Fatalf("E1c Cancel dropped restored Cloudflare direct A records: got %d (%+v), want 2", cfDirectLive, cfAfterCancel)
		}

		// E1b: Re-enable entry on Cloudflare, then commit the FleetEntry removal
		// revision (clearing row.Spec) while asset is still ready (DNS step not
		// yet run): GetTrafficPath sets RemovalPending=true + omits preview, and
		// a port-only edit keeps the live entry A record on Cloudflare!
		if err := ms.f.server.publisher.EntryDNS(t.Context(), lb, true, func(string) bool { return true }); err != nil {
			t.Fatalf("re-enable EntryDNS: %v", err)
		}
		entryDelete, err := ms.f.engine.Propose(t.Context(), revision.Proposal{
			Summary: "Commit entry removal before DNS step",
			Actor:   "person:admin",
			Edits: []revision.Edit{{
				Ref: resource.Ref{Kind: cloud.EntryKind, Scope: orgID, Name: domain},
			}},
		})
		if err != nil {
			t.Fatalf("propose entry delete: %v", err)
		}
		if err := ms.f.engine.Apply(t.Context(), entryDelete.Change); err != nil {
			t.Fatalf("apply entry delete: %v", err)
		}
		tpRemoving, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if !tpRemoving.Msg.GetPath().GetPendingCloudEntry().GetRemovalPending() || tpRemoving.Msg.GetZoneBatchPreview() != nil {
			t.Fatalf("E4 committed-removal TrafficPath: pending=%+v preview=%+v",
				tpRemoving.Msg.GetPath().GetPendingCloudEntry(), tpRemoving.Msg.GetZoneBatchPreview())
		}
		chg3, err := proposePortEdit(8083, nil, []string{ms.server, ms.second})
		if err != nil {
			t.Fatalf("E1b port-only edit after committed removal: %v", err)
		}
		if got := ms.applyChange(t, chg3); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("E1b apply = %v (%s)", got.GetState(), got.GetError())
		}
		cfAfterCommitted := ms.cf.Records("example.com")
		if !slices.ContainsFunc(cfAfterCommitted, func(r cftest.Record) bool {
			return strings.EqualFold(r.Name, domain) && r.Type == "A" && r.Content == lbV4
		}) {
			t.Fatalf("E1b committed-removal port edit deleted entry A %s: cf=%+v", lbV4, cfAfterCommitted)
		}

		// V1: Server removal during a partial fallback on a ready Hetzner Cloud entry.
		t.Run("V1_partial_fallback_server_removal", func(t *testing.T) {
			ms2 := newDNSMoveStandOn(t, backend, wireCloudEntryRecordKeeper)
			ms2.wireCloudTrafficEntry()
			ms2.f.engine.SetCloudProvider(noopCloudEntryProvider{})
			const v1Domain = "v1-partial.example.com"
			const v1LB = "198.51.100.65"
			ms2.seedLiveFleetDomainOnCloudflare(t, "v1-partial", v1Domain)
			v1Asset := store.CloudAsset{
				ResourceID: "cld_v1_partial", Marker: "dw-v1-1", Kind: string(cloud.EntryKind),
				Name: v1Domain, IPv4: v1LB, Location: "fsn1", State: "ready",
			}
			ms2.seedReadyCloudEntry(t, v1Asset, false)

			// Locate the entry receipt and ms2.second's withdrawn direct A receipt.
			var entryRec store.CloudflareRecord
			var secondRec store.CloudflareRecord
			if err := ms2.f.store.View(t.Context(), func(tx *store.Tx) error {
				rows, rerr := tx.CloudflareRecordsAll(t.Context())
				for _, r := range rows {
					if !strings.EqualFold(r.Name, v1Domain) || r.Provider != "cloudflare" || r.Type != "A" {
						continue
					}
					if r.Fleet && r.ServerID == "" {
						entryRec = r
					} else if r.ServerID == ms2.second {
						secondRec = r
					}
				}
				return rerr
			}); err != nil {
				t.Fatal(err)
			}
			if entryRec.ID == "" || secondRec.ID == "" {
				t.Fatalf("missing receipts: entry=%+v second=%+v", entryRec, secondRec)
			}

			// PutBack runs on ms2.second's direct A (partial fallback while entry stays ready).
			if err := ms2.f.server.publisher.PutBack(t.Context(), secondRec.ID); err != nil {
				t.Fatalf("PutBack second server direct A: %v", err)
			}

			// Case A (last live record refusal): temporarily hide the entry A record
			// and receipt so Cloudflare has ONLY ms2.second's direct A (ms2.server's
			// direct A is still withdrawn). PlanRemoveServer(ms2.second) must refuse
			// because deleting ms2.second's A would leave Cloudflare with no A address.
			ms2.cf.Remove("example.com", entryRec.ID)
			if err := ms2.f.store.Update(t.Context(), func(tx *store.Tx) error {
				return tx.DeleteCloudflareRecord(t.Context(), entryRec.ID)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := ms2.person.PlanRemoveServer(t.Context(), connect.NewRequest(&dockwellv1.PlanRemoveServerRequest{
				ServerId: ms2.second,
			})); err == nil ||
				!strings.Contains(err.Error(), "points only at") ||
				!strings.Contains(err.Error(), "leave no A address") ||
				!strings.Contains(err.Error(), "Retry the Hetzner Cloud entry's fallback first") {
				t.Fatalf("V1 last-live-direct PlanRemoveServer = %v, want fact+consequence+fix refusal", err)
			}

			// Case B (reviewer's exact probe): restore the live entry A beside
			// ms2.second's published direct A. PlanRemoveServer(ms2.second) applies
			// and deletes ms2.second's live A at Cloudflare + receipt, leaving only
			// the entry A live.
			entryRec.ID = ms2.cf.Put("example.com", cftest.Record{
				Type: "A", Name: v1Domain, Content: v1LB, TTL: 60, Comment: entryRec.Comment,
			})
			if err := ms2.f.store.Update(t.Context(), func(tx *store.Tx) error {
				return tx.PutCloudflareRecord(t.Context(), entryRec)
			}); err != nil {
				t.Fatal(err)
			}
			rmPlan, err := ms2.person.PlanRemoveServer(t.Context(), connect.NewRequest(&dockwellv1.PlanRemoveServerRequest{
				ServerId: ms2.second,
			}))
			if err != nil {
				t.Fatalf("V1 PlanRemoveServer(second) during partial fallback: %v", err)
			}
			if got := ms2.applyChange(t, rmPlan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("V1 PlanRemoveServer apply = %v (%s)", got.GetState(), got.GetError())
			}
			for _, rec := range ms2.cf.Records("example.com") {
				if strings.EqualFold(rec.Name, v1Domain) && rec.Type == "A" && rec.Content == secondRec.Content {
					t.Fatalf("V1 removed server direct A %s stayed live at Cloudflare: %+v", secondRec.Content, ms2.cf.Records("example.com"))
				}
			}
			if !slices.ContainsFunc(ms2.cf.Records("example.com"), func(rec cftest.Record) bool {
				return strings.EqualFold(rec.Name, v1Domain) && rec.Type == "A" && rec.Content == v1LB
			}) {
				t.Fatalf("V1 entry A %s was lost during server removal: %+v", v1LB, ms2.cf.Records("example.com"))
			}
			if err := ms2.f.store.View(t.Context(), func(tx *store.Tx) error {
				rows, rerr := tx.CloudflareRecordsAll(t.Context())
				for _, r := range rows {
					if strings.EqualFold(r.Name, v1Domain) && r.ServerID == ms2.second {
						t.Fatalf("V1 removed server receipt stayed in store: %+v", r)
					}
				}
				return rerr
			}); err != nil {
				t.Fatal(err)
			}
		})

		// V5: Editing publish settings on a released (ROUTE_WAY_FRONT) route with a
		// Hetzner Cloud entry must refuse with "Remove the Hetzner Cloud entry first"
		// and NOT suggest "Move its DNS provider in Traffic path".
		t.Run("V5_released_route_refusal_no_impossible_move", func(t *testing.T) {
			ms3 := newDNSMoveStandOn(t, backend)
			ms3.wireCloudTrafficEntry()
			ms3.f.engine.SetCloudProvider(noopCloudEntryProvider{})
			const relDomain = "v5-released.example.com"
			// Create a released (ROUTE_WAY_FRONT) fleet route.
			res, err := ms3.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Seed released fleet route",
				Edits: []*dockwellv1.Edit{{
					Resource: &dockwellv1.ResourceRef{Kind: "route", Scope: ms3.env, Name: "v5-rel"},
					Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
						Domain: relDomain, Service: "web", Port: 8080,
						Fleet:   &resourcev1.RouteFleet{},
						Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT},
					}}},
					Servers: []string{ms3.server, ms3.second},
				}},
			}))
			if err != nil {
				t.Fatalf("seed released route: %v", err)
			}
			if got := ms3.applyChange(t, res.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
				t.Fatalf("apply released route = %v (%s)", got.GetState(), got.GetError())
			}
			if err := ms3.f.store.Update(t.Context(), func(tx *store.Tx) error {
				return tx.PutCloudAsset(t.Context(), store.CloudAsset{
					ResourceID: "cld_v5_rel", Marker: "dw-v5-1", Kind: string(cloud.EntryKind),
					Name: relDomain, IPv4: "198.51.100.66", Location: "fsn1", State: "ready",
				})
			}); err != nil {
				t.Fatal(err)
			}
			_, err = ms3.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
				Summary: "Reconnect released entry domain directly",
				Edits: []*dockwellv1.Edit{{
					Resource: &dockwellv1.ResourceRef{Kind: "route", Scope: ms3.env, Name: "v5-rel"},
					Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
						Domain: relDomain, Service: "web", Port: 8080,
						Fleet:   &resourcev1.RouteFleet{},
						Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
					}}},
					Servers: []string{ms3.server, ms3.second},
				}},
			}))
			if err == nil ||
				!strings.Contains(err.Error(), "Remove the Hetzner Cloud entry first") ||
				strings.Contains(err.Error(), "Move its DNS provider in Traffic path") {
				t.Fatalf("V5 released entry route publish edit = %v, want Remove-only refusal without impossible Move fix", err)
			}
		})

		// V4: Returning-servers job plans per domain through the real revision engine
		// and Publisher so a Hetzner Cloud entry domain's refusal does not block a
		// normal direct fleet domain from getting its returning server back.
		t.Run("V4_returning_servers_per_domain_with_cloud_entry", func(t *testing.T) {
			ms4 := newDNSMoveStandOn(t, backend)
			ms4.wireCloudTrafficEntry()
			ms4.f.engine.SetCloudProvider(noopCloudEntryProvider{})
			const entryDom, directDom = "a-entry-ret.example.com", "b-direct-ret.example.com"
			seedAwaiting := func(name, dom string) {
				t.Helper()
				plan, err := ms4.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
					Summary: "Seed awaiting route " + name,
					Edits: []*dockwellv1.Edit{{
						Resource: &dockwellv1.ResourceRef{Kind: "route", Scope: ms4.env, Name: name},
						Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
							Domain: dom, Service: "web", Port: 8080,
							Fleet:   &resourcev1.RouteFleet{Awaiting: []string{ms4.second}},
							Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
						}}},
						Servers: []string{ms4.server},
					}},
				}))
				if err != nil {
					t.Fatalf("propose %s: %v", name, err)
				}
				if got := ms4.applyChange(t, plan.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatalf("apply %s = %v (%s)", name, got.GetState(), got.GetError())
				}
			}
			seedAwaiting("entry-ret", entryDom)
			seedAwaiting("direct-ret", directDom)
			// Attach a ready Hetzner Cloud entry to entryDom so checkEntryRoute refuses server-set growth.
			if err := ms4.f.store.Update(t.Context(), func(tx *store.Tx) error {
				return tx.PutCloudAsset(t.Context(), store.CloudAsset{
					ResourceID: "cld_v4_entry", Marker: "dw-v4-1", Kind: string(cloud.EntryKind),
					Name: entryDom, IPv4: "198.51.100.67", Location: "fsn1", State: "ready",
				})
			}); err != nil {
				t.Fatal(err)
			}

			ret := &domains.Returns{
				DB:      ms4.f.store,
				Decoder: ms4.f.server.fleetIngress.records.Decoder,
				Engine:  ms4.f.server.changes,
				Ready:   func(id string) bool { return id == ms4.second },
				Mesh:    func() map[string]bool { return map[string]bool{ms4.server: true, ms4.second: true} },
				Logger:  slog.New(slog.DiscardHandler),
			}
			err := ret.Once(t.Context())
			if err == nil || !strings.Contains(err.Error(), entryDom) || !strings.Contains(err.Error(), "Hetzner Cloud entry") {
				t.Fatalf("V4 Returns.Once error = %v, want refusal naming %s and Hetzner Cloud entry", err, entryDom)
			}
			// Verify directDom got ms4.second back while entryDom stayed on ms4.server alone.
			checkRoute := func(name string) []string {
				t.Helper()
				var on []string
				if err := ms4.f.store.View(t.Context(), func(tx *store.Tx) error {
					row, rerr := tx.GetResource(t.Context(), "route", ms4.env, name)
					if rerr != nil {
						return rerr
					}
					on, rerr = tx.Placement(t.Context(), row.ID, row.Revision)
					return rerr
				}); err != nil {
					t.Fatal(err)
				}
				slices.Sort(on)
				return on
			}
			wantBoth := []string{ms4.server, ms4.second}
			slices.Sort(wantBoth)
			if got := checkRoute("direct-ret"); !slices.Equal(got, wantBoth) {
				t.Fatalf("V4 direct-ret servers = %v, want %v (returning server admitted despite entry domain refusal)", got, wantBoth)
			}
			if got := checkRoute("entry-ret"); !slices.Equal(got, []string{ms4.server}) {
				t.Fatalf("V4 entry-ret servers = %v, want [%s]", got, ms4.server)
			}
		})
	})
}

// E3: Single-server DNS receipts written before #1189 have ServerID == "" and
// Fleet == false; Traffic path must keep attributing them to their server by
// address rather than dropping ServerId/ServerName.
func TestLegacySingleServerTrafficPathAttribution(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain = "legacy-one.example.com"
	ms.publishOnOne(t, "legacy-one", domain, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS)

	// Clear ServerID on the single-server receipt to match records persisted before #1189.
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(t.Context())
		if err != nil {
			return err
		}
		for _, r := range rows {
			if strings.EqualFold(r.Name, domain) {
				r.ServerID = ""
				r.Fleet = false
				if err := tx.PutCloudflareRecord(t.Context(), r); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	recs := tp.Msg.GetPath().GetEntry().GetRecords()
	if len(recs) != 1 || recs[0].GetServerId() != ms.server || recs[0].GetServerName() == "" {
		t.Fatalf("E3 legacy single-server TrafficPath records = %+v, want ServerId=%s and non-empty ServerName", recs, ms.server)
	}
}
