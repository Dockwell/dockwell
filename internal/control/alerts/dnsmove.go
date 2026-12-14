// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
)

// staleMoveCheck is how old a move's last check may be before its gaps say
// nothing: the watcher checks every 30 s, so ten minutes means it stopped.
const staleMoveCheck = 10 * time.Minute

type zoneHoldData struct {
	batches             map[string]store.DNSMoveBatch
	batchHolds          map[string]publish.ZoneHoldResult
	standaloneHolds     map[string]publish.ZoneHoldResult
	batchCertHolds      map[string]publish.ZoneCertificateHoldResult
	standaloneCertHolds map[string]publish.ZoneCertificateHoldResult
	recordsUnreadable   bool
	certsUnreadable     bool
}

func (d zoneHoldData) batchHoldFor(batchID string) publish.ZoneHoldResult {
	if h, ok := d.batchHolds[batchID]; ok {
		if d.recordsUnreadable {
			h.RecordsUnreadable = true
		}
		return h
	}
	return publish.ZoneHoldResult{RecordsUnreadable: d.recordsUnreadable}
}

func (d zoneHoldData) standaloneHoldFor(domain string) publish.ZoneHoldResult {
	dom := strings.ToLower(strings.TrimSpace(domain))
	if h, ok := d.standaloneHolds[dom]; ok {
		if d.recordsUnreadable {
			h.RecordsUnreadable = true
		}
		return h
	}
	return publish.ZoneHoldResult{RecordsUnreadable: d.recordsUnreadable}
}

func (d zoneHoldData) batchCertHoldFor(batchID string) publish.ZoneCertificateHoldResult {
	if h, ok := d.batchCertHolds[batchID]; ok {
		if d.recordsUnreadable {
			h.Unreadable = true
		}
		if d.certsUnreadable {
			h.Unreadable = true
			h.UnreadableCertStore = true
		}
		return h
	}
	return publish.ZoneCertificateHoldResult{Unreadable: d.recordsUnreadable || d.certsUnreadable, UnreadableCertStore: d.certsUnreadable}
}

func (d zoneHoldData) standaloneCertHoldFor(domain string) publish.ZoneCertificateHoldResult {
	dom := strings.ToLower(strings.TrimSpace(domain))
	if h, ok := d.standaloneCertHolds[dom]; ok {
		if d.recordsUnreadable {
			h.Unreadable = true
		}
		if d.certsUnreadable {
			h.Unreadable = true
			h.UnreadableCertStore = true
		}
		return h
	}
	return publish.ZoneCertificateHoldResult{Unreadable: d.recordsUnreadable || d.certsUnreadable, UnreadableCertStore: d.certsUnreadable}
}

func (s *signals) loadZoneHoldData(
	ctx context.Context,
	moves []store.DNSProviderMove,
	byBatch map[string][]store.DNSProviderMove,
	needRoutes bool,
) zoneHoldData {
	out := zoneHoldData{
		batches:             map[string]store.DNSMoveBatch{},
		batchHolds:          map[string]publish.ZoneHoldResult{},
		standaloneHolds:     map[string]publish.ZoneHoldResult{},
		batchCertHolds:      map[string]publish.ZoneCertificateHoldResult{},
		standaloneCertHolds: map[string]publish.ZoneCertificateHoldResult{},
	}
	needBatches := len(byBatch) > 0
	if s.e.DB == nil || (!needBatches && !needRoutes) {
		return out
	}
	type certQueryItem struct {
		query  publish.ZoneCertificateHoldQuery
		recBad bool
	}
	var zoneCerts []publish.ZoneCertificate
	var certsUnreadable bool
	batchCertQueries := map[string]*certQueryItem{}
	standaloneCertQueries := map[string]*certQueryItem{}
	if err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		if needBatches {
			batches, err := tx.DNSMoveBatchesActive(ctx)
			if err != nil {
				out.recordsUnreadable = true
			} else {
				for i := range batches {
					out.batches[batches[i].ID] = batches[i]
				}
			}
		}
		if !needRoutes {
			return nil
		}
		providerZones := map[string][]string{}
		providerKinds := map[string]string{}
		if providers, err := tx.ListKind(ctx, string(dnsprovider.Kind)); err == nil {
			for i := range providers {
				r := &providers[i]
				if len(r.Spec) == 0 {
					continue
				}
				plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					continue
				}
				spec := &resourcev1.DnsProvider{}
				if proto.Unmarshal(plain, spec) == nil {
					providerZones[r.Name] = spec.GetZones()
					providerKinds[r.Name] = spec.GetProvider()
				}
			}
		}
		cloudEntries, err := publish.BlockingCloudEntryStates(ctx, tx)
		if err != nil {
			out.recordsUnreadable = true
			cloudEntries = map[string]publish.CloudEntryBlockReason{}
		}
		routes, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		byDomain := map[string]publish.ZoneCandidateRoute{}
		for i := range routes {
			r := &routes[i]
			if len(r.Spec) == 0 {
				continue
			}
			plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				// X7b: fail closed if a route spec can't be opened or decoded.
				out.recordsUnreadable = true
				continue
			}
			spec := &resourcev1.Route{}
			if proto.Unmarshal(plain, spec) != nil {
				out.recordsUnreadable = true
				continue
			}
			dom := strings.ToLower(strings.TrimSpace(spec.GetDomain()))
			if dom == "" {
				continue
			}
			pub := spec.GetPublish()
			way := pub.GetWay()
			manual := pub == nil || way == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED || way == resourcev1.RouteWay_ROUTE_WAY_FRONT
			cur, has := byDomain[dom]
			if has && (!cur.Manual || manual) {
				continue
			}
			blockReason := cloudEntries[dom]
			byDomain[dom] = publish.ZoneCandidateRoute{
				RouteID:           r.ID,
				Domain:            dom,
				Provider:          pub.GetProvider(),
				Way:               way,
				MoveProvider:      pub.GetMove().GetProvider(),
				HasCloudEntry:     blockReason != publish.CloudEntryNotBlocked,
				CloudEntryCleanup: blockReason == publish.CloudEntryNeedsCleanup,
				Manual:            manual,
			}
		}
		candidates := make([]publish.ZoneCandidateRoute, 0, len(byDomain))
		for _, c := range byDomain {
			candidates = append(candidates, c)
		}
		slices.SortFunc(candidates, func(a, b publish.ZoneCandidateRoute) int {
			return strings.Compare(a.Domain, b.Domain)
		})
		zoneCerts, certsUnreadable = publish.LoadZoneCertificates(ctx, tx)
		if certsUnreadable {
			out.certsUnreadable = true
		}

		// Classify each active batch with the shared Y1/Z1 zone-hold classifier
		// and collect cert classification inputs so live ZoneIDOf lookups run
		// outside the read transaction (W5).
		for batchID, members := range byBatch {
			if len(members) == 0 {
				continue
			}
			anchor := members[0]
			batch := out.batches[batchID]
			zone := cmp.Or(batch.Zone, anchor.FromZone, anchor.ToZone, publish.LongestCoveringZone(providerZones[anchor.FromProvider], anchor.Domain))
			fromZoneID := batch.FromZoneID
			excluded := make(map[string]bool, len(members))
			anchorIDs := make([]string, 0, len(members))
			for i := range members {
				excluded[strings.ToLower(members[i].Domain)] = true
				if members[i].RouteID != "" {
					anchorIDs = append(anchorIDs, members[i].RouteID)
				}
				if fromZoneID == "" && members[i].FromZoneID != "" {
					fromZoneID = members[i].FromZoneID
				}
			}
			fromProv := cmp.Or(batch.FromProvider, anchor.FromProvider)
			fromKind := cmp.Or(batch.FromProviderKind, anchor.FromProviderKind)
			toProv := cmp.Or(batch.ToProvider, anchor.ToProvider)
			out.batchHolds[batchID] = publish.ClassifyZoneRoutes(ctx, tx, publish.ZoneHoldQuery{
				Zone:             zone,
				FromProvider:     fromProv,
				FromProviderKind: fromKind,
				FromZoneID:       fromZoneID,
				ToProvider:       toProv,
				FromZones:        providerZones[fromProv],
				Excluded:         excluded,
				AnchorRouteIDs:   anchorIDs,
				ProviderZones:    providerZones,
				ProviderKinds:    providerKinds,
			}, candidates)
			recBad := false
			if fromZoneID == "" {
				zid, rk, bad := publish.ResolveFromZoneID(ctx, tx, zone, fromProv, fromKind, anchorIDs)
				if bad {
					recBad = true
				} else {
					if zid != "" {
						fromZoneID = zid
					}
					if rk != "" && fromKind == "" {
						fromKind = rk
					}
				}
			}
			batchCertQueries[batchID] = &certQueryItem{
				query: publish.ZoneCertificateHoldQuery{
					Zone:             zone,
					FromProvider:     fromProv,
					FromProviderKind: fromKind,
					FromZoneID:       fromZoneID,
					ToProvider:       toProv,
					FromZones:        providerZones[fromProv],
					ProviderZones:    providerZones,
					ProviderKinds:    providerKinds,
					ZoneIDOf:         s.e.DNSZoneID,
				},
				recBad: recBad,
			}
		}

		// Classify every standalone move so pre-switch delegation/other-gap
		// waits and post-switch checks all share the same hold (Z5, Y1, X1, X4, d2).
		for i := range moves {
			m := &moves[i]
			if m.BatchID != "" {
				continue
			}
			dom := strings.ToLower(strings.TrimSpace(m.Domain))
			zone := cmp.Or(m.FromZone, publish.LongestCoveringZone(providerZones[m.FromProvider], dom))
			out.standaloneHolds[dom] = publish.ClassifyZoneRoutes(ctx, tx, publish.ZoneHoldQuery{
				Zone:             zone,
				FromProvider:     m.FromProvider,
				FromProviderKind: m.FromProviderKind,
				FromZoneID:       m.FromZoneID,
				ToProvider:       m.ToProvider,
				FromZones:        providerZones[m.FromProvider],
				Excluded:         map[string]bool{dom: true},
				AnchorRouteIDs:   []string{m.RouteID},
				ProviderZones:    providerZones,
				ProviderKinds:    providerKinds,
			}, candidates)
			fromZoneID := m.FromZoneID
			fromKind := m.FromProviderKind
			recBad := false
			if fromZoneID == "" {
				zid, rk, bad := publish.ResolveFromZoneID(ctx, tx, zone, m.FromProvider, fromKind, []string{m.RouteID})
				if bad {
					recBad = true
				} else {
					if zid != "" {
						fromZoneID = zid
					}
					if rk != "" && fromKind == "" {
						fromKind = rk
					}
				}
			}
			standaloneCertQueries[dom] = &certQueryItem{
				query: publish.ZoneCertificateHoldQuery{
					Zone:             zone,
					FromProvider:     m.FromProvider,
					FromProviderKind: fromKind,
					FromZoneID:       fromZoneID,
					ToProvider:       m.ToProvider,
					FromZones:        providerZones[m.FromProvider],
					ProviderZones:    providerZones,
					ProviderKinds:    providerKinds,
					ZoneIDOf:         s.e.DNSZoneID,
				},
				recBad: recBad,
			}
		}
		return nil
	}); err != nil {
		out.recordsUnreadable = true
	}
	for batchID, item := range batchCertQueries {
		res := publish.ClassifyZoneCertificates(ctx, nil, item.query, zoneCerts)
		if certsUnreadable {
			res.Unreadable = true
			res.UnreadableCertStore = true
		}
		if item.recBad {
			res.Unreadable = true
		}
		out.batchCertHolds[batchID] = res
	}
	for dom, item := range standaloneCertQueries {
		res := publish.ClassifyZoneCertificates(ctx, nil, item.query, zoneCerts)
		if certsUnreadable {
			res.Unreadable = true
			res.UnreadableCertStore = true
		}
		if item.recBad {
			res.Unreadable = true
		}
		out.standaloneCertHolds[dom] = res
	}
	return out
}

func firstHeldDomain(hold publish.ZoneHoldResult) (domain string, count int) {
	lists := [][]publish.ZoneCandidateRoute{
		hold.Unjoined,
		hold.StandaloneMoves,
		hold.BlockedTunnel,
		hold.BlockedCloudEntry,
		hold.BlockedOtherConn,
	}
	for _, list := range lists {
		count += len(list)
		if domain == "" && len(list) > 0 {
			domain = list[0].Domain
		}
	}
	return domain, count
}

// postSwitchAlertWords formats the post-switch stranded-domain alert title,
// detail and panel variant using the exact X5 per-bucket fix wording.
func postSwitchAlertWords(hold publish.ZoneHoldResult, zone, fromProvider, fromLabel, toLabel string, isBatch bool) (variant, server, title, detail string) {
	firstDomain, count := firstHeldDomain(hold)
	canJoinOnly := isBatch && len(hold.Unjoined) > 0 && !hold.HasBlocker() && len(hold.StandaloneMoves) == 0
	variant = "dns_move_blocked_after_switch"
	if canJoinOnly {
		variant = "dns_move_unjoined_after_switch"
	}
	fix := publish.PostSwitchFixSentence(hold, zone, fromProvider, toLabel, isBatch, count > 1)
	if count == 1 && firstDomain != "" {
		return variant, firstDomain,
			firstDomain + " is still on " + fromLabel + " after " + zone + " switched to " + toLabel,
			firstDomain + " doesn't resolve while it stays on " + fromLabel + ". " + fix
	}
	return variant, "",
		"Other domains in " + zone + " are still on " + fromLabel + " after " + zone + " switched to " + toLabel,
		"Other Dockwell domains in " + zone + " don't resolve while they stay on " + fromLabel + ". " + fix
}

// movesStalled is each active DNS provider move (or zone batch) that waits on a
// person or a failure: one thing per standalone domain (or one per zone batch,
// ADR 0138, section 8, part c) and what it waits on, so an alert ends as soon
// as the move goes on, and a new wait counts from its own start. A move whose
// last check is old says nothing either way, so an open alert stays as it is
// and one isn't opened on a wait the move may have left while the control plane
// was stopped (A6).
func (s *signals) movesStalled(ctx context.Context) ([]finding, error) {
	moves, err := s.activeMoves(ctx)
	if err != nil {
		return nil, err
	}
	if len(moves) == 0 {
		return nil, nil
	}
	byBatch := map[string][]store.DNSProviderMove{}
	var batchOrder []string
	needRoutes := false
	for i := range moves {
		m := &moves[i]
		if m.WaitingOn == publish.WaitingNameservers || m.WaitingOn == publish.WaitingDelegation ||
			m.WaitingOn == publish.WaitingPropagation || m.WaitingOn == publish.WaitingFinish ||
			publish.MoveDelegationReachedDestination(*m) {
			needRoutes = true
		}
		if m.BatchID != "" {
			if _, seen := byBatch[m.BatchID]; !seen {
				batchOrder = append(batchOrder, m.BatchID)
			}
			byBatch[m.BatchID] = append(byBatch[m.BatchID], *m)
		}
	}
	slices.Sort(batchOrder)
	holdData := s.loadZoneHoldData(ctx, moves, byBatch, needRoutes)

	var out []finding
	for i := range moves {
		m := &moves[i]
		if m.BatchID != "" {
			continue
		}
		if s.staleMove(m) {
			out = append(out, finding{thing: "dns-move-stalled:" + m.Domain + ":", prefix: true, verdict: unknown})
			continue
		}
		to := moveLabel(m.ToProviderKind, m.ToProvider, m.FromProviderKind)
		fromLabel := moveLabel(m.FromProviderKind, m.FromProvider, m.ToProviderKind)
		terminating := m.Phase == store.DNSMoveFinishing || m.Phase == store.DNSMoveCancelling || m.Phase == store.DNSMoveReleasing
		postSwitch := publish.MoveDelegationReachedDestination(*m)
		// X4, d2: once a standalone move's delegation reaches the destination and
		// another domain or shared wildcard certificate in the zone still sits on
		// the source zone, hold Finish and alert instead of saying ready to finish.
		if !terminating && (postSwitch || m.WaitingOn == publish.WaitingFinish) {
			hold := holdData.standaloneHoldFor(m.Domain)
			certHold := holdData.standaloneCertHoldFor(m.Domain)
			if hold.HasHold() || certHold.HasHold() {
				zone := cmp.Or(m.FromZone, m.ToZone, m.Domain)
				var since time.Time
				switch {
				case m.WaitingSince != nil:
					since = publish.StallClock(*m)
				case m.DelegatedAt != nil:
					since = *m.DelegatedAt
				case m.CheckedAt != nil:
					since = *m.CheckedAt
				default:
					since = s.now
				}
				f := finding{
					thing:       "dns-move-stalled:" + m.Domain + ":" + publish.WaitingUnjoinedAfterSwitch,
					verdict:     holds,
					since:       since,
					subjectID:   m.Domain,
					subjectName: m.Domain,
					path:        trafficPathOf(m.Domain),
				}
				_, leftCount := firstHeldDomain(hold)
				switch {
				case leftCount > 0:
					variant, srv, title, detail := postSwitchAlertWords(hold, zone, m.FromProvider, fromLabel, to, false)
					f.facts = Facts{Variant: variant, Where: to, Server: srv}
					f.title, f.detail = title, detail
				case len(certHold.BlockedMultiZone) > 0:
					f.facts = Facts{Variant: "dns_move_multi_zone_cert", Where: to}
					f.title = m.Domain + "'s move to " + to + " is held by a multi-zone shared certificate"
					f.detail = "A shared certificate in " + zone + " also covers names outside " + zone + ", so it can't move with " + zone + " alone. Have an install admin split " + zone + "'s names into their own certificate before finishing."
				case len(certHold.Moving) > 0:
					f.facts = Facts{Variant: "dns_move_wildcard_after_switch", Where: to}
					f.title = "A shared certificate in " + zone + " is still on " + fromLabel + " after " + zone + " switched to " + to
					f.detail = "A shared wildcard certificate in " + zone + " still renews through " + fromLabel + ". Move the whole zone to " + to + " in Traffic path, or have an install admin update the certificate before finishing."
				default:
					f.facts = Facts{Variant: "dns_move_zone_records_unreadable", Where: to}
					f.title = m.Domain + "'s move to " + to + " waits because zone records couldn't be read"
					if !hold.RecordsUnreadable && certHold.Unreadable {
						f.detail = certHold.UnreadableMessage(zone, "", true)
					} else {
						f.detail = "Dockwell couldn't read DNS receipts or shared certificates for " + zone + " to verify the zone before finishing. Check Traffic path."
					}
				}
				out = append(out, f)
				continue
			}
		}
		if m.WaitingOn == "" || m.WaitingSince == nil {
			continue
		}
		waitingOn := m.WaitingOn
		variant := "dns_move_" + waitingOn
		title, detail := stalledWords(m.Domain, to, waitingOn)
		var serverFact string
		// Z5, Y1, X1, d2: never prompt Copy nameservers for a standalone move on
		// nameservers or delegation waits when another Dockwell domain or shared
		// wildcard certificate in the zone still sits in the source zone, or zone
		// state cannot be read.
		if waitingOn == publish.WaitingNameservers || waitingOn == publish.WaitingDelegation {
			hold := holdData.standaloneHoldFor(m.Domain)
			certHold := holdData.standaloneCertHoldFor(m.Domain)
			if hold.HasHold() || certHold.HasHold() {
				zone := cmp.Or(m.FromZone, m.ToZone, m.Domain)
				waitingOn = publish.WaitingUnjoined
				switch {
				case hold.HasBlocker() || len(hold.Unjoined) > 0 || len(hold.StandaloneMoves) > 0:
					switch {
					case len(hold.BlockedOtherConn) > 0 && len(hold.BlockedTunnel) == 0 && len(hold.BlockedCloudEntry) == 0:
						first := hold.BlockedOtherConn[0]
						variant = "dns_move_zone_other_connection"
						serverFact = first.Domain
						title = m.Domain + "'s move to " + to + " is held by " + first.Domain + " on another connection"
						detail = first.Domain + " publishes through " + first.Provider + ", another connection to " + zone + ", so switching nameservers now would take it offline. Publish it through " + m.FromProvider + " before moving the zone."
					case hold.HasBlocker():
						variant = "dns_move_zone_blocked"
						title = m.Domain + "'s move to " + to + " is held by a domain in the zone that can't join"
						hasCleanup := slices.ContainsFunc(hold.BlockedCloudEntry, func(r publish.ZoneCandidateRoute) bool { return r.CloudEntryCleanup })
						switch {
						case len(hold.BlockedTunnel) == 0 && hasCleanup:
							detail = "Another domain in " + zone + " has a Hetzner Cloud entry that needs cleanup on the old provider, so switching nameservers now would take it offline. Review its removal in Traffic path before switching nameservers."
						case len(hold.BlockedTunnel) == 0 && len(hold.BlockedCloudEntry) > 0:
							detail = "Another domain in " + zone + " has a Hetzner Cloud entry change in progress on the old provider, so switching nameservers now would take it offline. Wait for the Hetzner Cloud entry change to finish before switching nameservers."
						case hasCleanup:
							detail = "Another domain in " + zone + " uses a tunnel or has a Hetzner Cloud entry that needs cleanup on the old provider, so switching nameservers now would take it offline. Move it off the tunnel or review the Hetzner Cloud entry removal in Traffic path before switching nameservers."
						default:
							detail = "Another domain in " + zone + " uses a tunnel or has a Hetzner Cloud entry change in progress on the old provider, so switching nameservers now would take it offline. Move it off the tunnel or wait for the Hetzner Cloud entry change to finish before switching nameservers."
						}
					default:
						variant = "dns_move_standalone_siblings"
						title = m.Domain + "'s move to " + to + " waits because other domains share its zone"
						detail = "Other Dockwell domains in the same zone are still on the old provider, so switching nameservers now would take them offline. Move the whole zone to " + to + " in Traffic path, or cancel the move."
					}
				case len(certHold.BlockedMultiZone) > 0:
					variant = "dns_move_multi_zone_cert"
					title = m.Domain + "'s move to " + to + " is held by a multi-zone shared certificate"
					detail = "A shared certificate in " + zone + " also covers names outside " + zone + ", so it can't move with " + zone + " alone. Have an install admin split " + zone + "'s names into their own certificate before switching nameservers."
				case len(certHold.Moving) > 0:
					variant = "dns_move_standalone_wildcard"
					title = m.Domain + "'s move to " + to + " waits because a shared wildcard certificate uses its zone"
					detail = "A shared wildcard certificate in " + zone + " is still on the old provider, so switching nameservers outside a zone move would break its renewals. Have an install admin move the whole zone to " + to + " in Traffic path, or cancel the move."
				default:
					variant = "dns_move_zone_records_unreadable"
					title = m.Domain + "'s move to " + to + " waits because zone records couldn't be read"
					if !hold.RecordsUnreadable && certHold.Unreadable {
						detail = certHold.UnreadableMessage(zone, "", true)
					} else {
						detail = "Dockwell couldn't read DNS receipts or shared certificates for " + zone + ", so nameservers are held. Check again in Traffic path."
					}
				}
			}
		}
		f := finding{
			thing: "dns-move-stalled:" + m.Domain + ":" + waitingOn, verdict: holds, since: publish.StallClock(*m),
			subjectID: m.Domain, subjectName: m.Domain, path: trafficPathOf(m.Domain),
			facts: Facts{Variant: variant, Where: to, Server: serverFact},
			title: title, detail: detail,
		}
		out = append(out, f)
	}
	for _, batchID := range batchOrder {
		if f, ok := s.batchStalledFinding(batchID, holdData.batches[batchID].Zone, byBatch[batchID], holdData); ok {
			out = append(out, f)
		}
	}
	return out, nil
}

// batchStalledFinding aggregates one stall alert per active zone batch (ADR 0138,
// section 8, part c). Cleanup and blocking waits use the earliest member clock;
// ready-to-switch (nameservers) and ready-to-finish (finish) fire only when
// every active member is ready, using the latest member clock. While any
// unjoined, tunnel or cloud-entry Dockwell domain remains in the zone on
// from_provider, the registrar-switch prompt is held under WaitingUnjoined (Z1).
func (s *signals) batchStalledFinding(batchID, batchZone string, members []store.DNSProviderMove, holdData zoneHoldData) (finding, bool) {
	if len(members) == 0 {
		return finding{}, false
	}
	allStale := true
	anyStale := false
	for i := range members {
		if s.staleMove(&members[i]) {
			anyStale = true
		} else {
			allStale = false
		}
	}
	if allStale {
		return finding{thing: "dns-move-stalled:batch:" + batchID + ":", prefix: true, verdict: unknown}, true
	}

	pickEarliest := func(waits ...string) (string, time.Time, string) {
		for _, w := range waits {
			var earliest time.Time
			var firstDomain string
			for i := range members {
				m := &members[i]
				if s.staleMove(m) || m.WaitingOn != w || m.WaitingSince == nil {
					continue
				}
				clk := publish.StallClock(*m)
				if earliest.IsZero() || clk.Before(earliest) {
					earliest = clk
					firstDomain = m.Domain
				}
			}
			if !earliest.IsZero() {
				return w, earliest, firstDomain
			}
		}
		return "", time.Time{}, ""
	}

	pickWhenAll := func(w string) (time.Time, bool) {
		if anyStale {
			return time.Time{}, false
		}
		var latest time.Time
		for i := range members {
			m := &members[i]
			if m.WaitingOn != w || m.WaitingSince == nil {
				return time.Time{}, false
			}
			clk := publish.StallClock(*m)
			if latest.IsZero() || clk.After(latest) {
				latest = clk
			}
		}
		return latest, !latest.IsZero()
	}

	waitingOn, since, blockingDomain := pickEarliest(
		publish.WaitingFinishCleanup,
		publish.WaitingCancelCleanup,
		publish.WaitingRelease,
		publish.WaitingDNSSEC,
		publish.WaitingDelegation,
		publish.WaitingCantRead,
		publish.WaitingPropagation,
		publish.WaitingReturn,
		publish.WaitingDestination,
		publish.WaitingServing,
	)
	if waitingOn == "" {
		if t, ok := pickWhenAll(publish.WaitingNameservers); ok {
			waitingOn, since = publish.WaitingNameservers, t
		} else if t, ok := pickWhenAll(publish.WaitingFinish); ok {
			waitingOn, since = publish.WaitingFinish, t
		}
	}
	anchor := members[0]
	zone := cmp.Or(batchZone, anchor.FromZone, anchor.ToZone, anchor.Domain)
	to := moveLabel(anchor.ToProviderKind, anchor.ToProvider, anchor.FromProviderKind)
	fromLabel := moveLabel(anchor.FromProviderKind, anchor.FromProvider, anchor.ToProviderKind)
	hold := holdData.batchHoldFor(batchID)
	certHold := holdData.batchCertHoldFor(batchID)

	anySwitched := false
	terminating := waitingOn == publish.WaitingFinishCleanup || waitingOn == publish.WaitingCancelCleanup || waitingOn == publish.WaitingRelease
	var switchedSince time.Time
	for i := range members {
		m := &members[i]
		if s.staleMove(m) {
			continue
		}
		if m.Phase == store.DNSMoveFinishing || m.Phase == store.DNSMoveCancelling || m.Phase == store.DNSMoveReleasing {
			terminating = true
		}
		if publish.MoveDelegationReachedDestination(*m) {
			anySwitched = true
			var t time.Time
			switch {
			case m.DelegatedAt != nil:
				t = *m.DelegatedAt
			case m.WaitingSince != nil:
				t = publish.StallClock(*m)
			case m.CheckedAt != nil:
				t = *m.CheckedAt
			default:
				t = s.now
			}
			if switchedSince.IsZero() || t.Before(switchedSince) {
				switchedSince = t
			}
		}
	}

	// Y2, X3, X5, d2: once delegation reaches the destination and another
	// Dockwell domain or a multi-zone shared certificate holds Finish, alert
	// instead of saying ready to finish or Copy nameservers.
	if !terminating && (anySwitched || waitingOn == publish.WaitingFinish) && (hold.HasHold() || certHold.HasBlocker()) {
		_, leftCount := firstHeldDomain(hold)
		if since.IsZero() {
			since = switchedSince
		}
		if since.IsZero() {
			since = s.now
		}
		waitingOn = publish.WaitingUnjoinedAfterSwitch
		f := finding{
			thing:       "dns-move-stalled:batch:" + batchID + ":" + waitingOn,
			verdict:     holds,
			since:       since,
			subjectID:   batchID,
			subjectName: zone,
			path:        batchPathOf(batchID),
		}
		switch {
		case leftCount > 0:
			variant, srv, title, detail := postSwitchAlertWords(hold, zone, anchor.FromProvider, fromLabel, to, true)
			f.facts = Facts{Variant: variant, Where: to, Server: srv}
			f.title, f.detail = title, detail
		case len(certHold.BlockedMultiZone) > 0:
			f.facts = Facts{Variant: "dns_move_multi_zone_cert", Where: to}
			f.title = zone + "'s move to " + to + " is held by a multi-zone shared certificate"
			f.detail = "A shared certificate in " + zone + " also covers names outside " + zone + ", so it can't move with " + zone + " alone. Have an install admin split " + zone + "'s names into their own certificate before finishing."
		default:
			f.facts = Facts{Variant: "dns_move_zone_records_unreadable", Where: to}
			f.title = zone + "'s move to " + to + " waits because zone records couldn't be read"
			if !hold.RecordsUnreadable && certHold.Unreadable {
				f.detail = certHold.UnreadableMessage(zone, "", true)
			} else {
				f.detail = "Dockwell couldn't read DNS receipts or shared certificates for " + zone + " to verify the zone before finishing. Check the zone move on Domains."
			}
		}
		return f, true
	}

	if waitingOn == "" {
		if anyStale {
			return finding{thing: "dns-move-stalled:batch:" + batchID + ":", prefix: true, verdict: unknown}, true
		}
		return finding{}, false
	}

	// Z1, Y1, X1, d2: if another Dockwell domain or a multi-zone shared
	// certificate holds the zone, or zone state cannot be read, hold any
	// pre-switch registrar-switch prompt under WaitingUnjoined.
	preSwitchHold := publish.ZoneHoldResult{}
	preSwitchCertHold := publish.ZoneCertificateHoldResult{}
	if (waitingOn == publish.WaitingNameservers || waitingOn == publish.WaitingDelegation) && (hold.HasHold() || certHold.HasBlocker()) {
		preSwitchHold = hold
		preSwitchCertHold = certHold
		waitingOn = publish.WaitingUnjoined
	}

	// Z10: link batch stall alerts to the zone's batch view on Domains (not a
	// member's Traffic path), and name the blocking domain for per-member waits.
	f := finding{
		thing:       "dns-move-stalled:batch:" + batchID + ":" + waitingOn,
		verdict:     holds,
		since:       since,
		subjectID:   batchID,
		subjectName: zone,
		path:        batchPathOf(batchID),
		facts:       Facts{Variant: "dns_move_" + waitingOn, Where: to},
	}
	switch {
	case waitingOn == publish.WaitingUnjoined && len(preSwitchCertHold.BlockedMultiZone) > 0 && !preSwitchHold.HasBlocker() && len(preSwitchHold.Unjoined) == 0 && len(preSwitchHold.StandaloneMoves) == 0:
		f.facts = Facts{Variant: "dns_move_multi_zone_cert", Where: to}
		f.title = zone + "'s move to " + to + " is held by a multi-zone shared certificate"
		f.detail = "A shared certificate in " + zone + " also covers names outside " + zone + ", so nameservers are held until an install admin splits " + zone + "'s names into their own certificate."
	case waitingOn == publish.WaitingUnjoined && (preSwitchHold.RecordsUnreadable || preSwitchCertHold.Unreadable) && !preSwitchHold.HasBlocker() && len(preSwitchHold.Unjoined) == 0 && len(preSwitchHold.StandaloneMoves) == 0:
		f.facts = Facts{Variant: "dns_move_zone_records_unreadable", Where: to}
		f.title = zone + "'s move to " + to + " waits because zone records couldn't be read"
		if !preSwitchHold.RecordsUnreadable && preSwitchCertHold.Unreadable {
			f.detail = preSwitchCertHold.UnreadableMessage(zone, "", true)
		} else {
			f.detail = "Dockwell couldn't read DNS receipts or shared certificates for " + zone + ", so nameservers are held until the zone can be checked."
		}
	case waitingOn == publish.WaitingUnjoined && len(preSwitchHold.BlockedOtherConn) > 0 && len(preSwitchHold.BlockedTunnel) == 0 && len(preSwitchHold.BlockedCloudEntry) == 0:
		first := preSwitchHold.BlockedOtherConn[0]
		f.facts = Facts{Variant: "dns_move_zone_other_connection", Where: to, Server: first.Domain}
		f.title = zone + "'s move to " + to + " is held by " + first.Domain + " on another connection"
		f.detail = first.Domain + " publishes through " + first.Provider + ", another connection to " + zone + ", so switching nameservers now would take it offline. Publish it through " + anchor.FromProvider + " to add it to the move."
	case waitingOn == publish.WaitingUnjoined && preSwitchHold.HasBlocker():
		f.facts = Facts{Variant: "dns_move_zone_blocked", Where: to}
		f.title = zone + "'s move to " + to + " is held by a domain in the zone that can't join"
		hasCleanup := slices.ContainsFunc(preSwitchHold.BlockedCloudEntry, func(r publish.ZoneCandidateRoute) bool { return r.CloudEntryCleanup })
		switch {
		case len(preSwitchHold.BlockedTunnel) == 0 && hasCleanup:
			f.detail = "Another domain in " + zone + " has a Hetzner Cloud entry that needs cleanup on the old provider, so switching nameservers now would take it offline. Review its removal in Traffic path before switching nameservers."
		case len(preSwitchHold.BlockedTunnel) == 0 && len(preSwitchHold.BlockedCloudEntry) > 0:
			f.detail = "Another domain in " + zone + " has a Hetzner Cloud entry change in progress on the old provider, so switching nameservers now would take it offline. Wait for the Hetzner Cloud entry change to finish before switching nameservers."
		case hasCleanup:
			f.detail = "Another domain in " + zone + " uses a tunnel or has a Hetzner Cloud entry that needs cleanup on the old provider, so switching nameservers now would take it offline. Move it off the tunnel or review the Hetzner Cloud entry removal in Traffic path before switching nameservers."
		default:
			f.detail = "Another domain in " + zone + " uses a tunnel or has a Hetzner Cloud entry change in progress on the old provider, so switching nameservers now would take it offline. Move it off the tunnel or wait for the Hetzner Cloud entry change to finish before switching nameservers."
		}
	case waitingOn == publish.WaitingUnjoined:
		f.facts = Facts{Variant: "dns_move_unjoined", Where: to}
		f.title = zone + "'s move to " + to + " waits for other domains in the zone to join"
		f.detail = "Other Dockwell domains in " + zone + " are still on the old provider, so switching nameservers now would take them offline. Add them to the zone move on Domains before switching nameservers."
	case waitingOn == publish.WaitingDestination && blockingDomain != "":
		f.facts = Facts{Variant: "dns_move_batch_destination", Where: to, Server: blockingDomain}
		f.title = to + " doesn't hold every record " + blockingDomain + " needs for " + zone + "'s move"
		f.detail = "The zone move goes on once " + to + " holds a live record for each serving server of " + blockingDomain + ". Open DNS connections if " + to + " can't be read, or cancel the zone move on Domains."
	case waitingOn == publish.WaitingServing && blockingDomain != "":
		f.facts = Facts{Variant: "dns_move_batch_serving", Where: to, Server: blockingDomain}
		f.title = blockingDomain + " has no serving server, so " + zone + "'s move to " + to + " waits"
		f.detail = "The move goes on once a healthy server serves " + blockingDomain + ", or cancel the zone move on Domains."
	default:
		f.title, f.detail = stalledWords(zone, to, waitingOn)
	}
	return f, true
}

// staleMove says no check has spoken for m lately: the watcher checks every
// 30 s, so a check older than staleMoveCheck is from before the watcher
// stopped, or before a stop of the control plane it hasn't caught up on yet.
func (s *signals) staleMove(m *store.DNSProviderMove) bool {
	return m.CheckedAt == nil || s.now.Sub(*m.CheckedAt) > staleMoveCheck
}

// movesUncovered is, for each active move and each side of it, whether a
// provider public DNS may send visitors to didn't answer for a serving server
// at the last check: full, where no nameserver of it answered, or in part
// (ADR 0138, section 8, A4).
func (s *signals) movesUncovered(ctx context.Context, full bool) ([]finding, error) {
	moves, err := s.activeMoves(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, srv := range s.fleet() {
		names[srv.GetId()] = srv.GetName()
	}
	kind := "partial"
	if full {
		kind = "gap"
	}
	byBatch := map[string][]store.DNSProviderMove{}
	var batchOrder []string
	needHold := false
	for i := range moves {
		m := &moves[i]
		if m.BatchID != "" {
			if _, seen := byBatch[m.BatchID]; !seen {
				batchOrder = append(batchOrder, m.BatchID)
			}
			byBatch[m.BatchID] = append(byBatch[m.BatchID], *m)
		}
		if full && publish.MoveDelegationReachedDestination(*m) {
			needHold = true
		}
		for _, g := range m.Gaps {
			if g.Side == store.DNSMoveOther && g.Full == full {
				needHold = true
			}
		}
	}
	var holdData zoneHoldData
	if needHold {
		slices.Sort(batchOrder)
		holdData = s.loadZoneHoldData(ctx, moves, byBatch, true)
	}

	var out []finding
	for i := range moves {
		m := &moves[i]
		stale := s.staleMove(m)
		for _, side := range []string{store.DNSMoveSource, store.DNSMoveDestination, store.DNSMoveOther} {
			f := finding{
				thing: "dns-move-" + kind + ":" + m.Domain + ":" + side, verdict: fine,
				subjectID: m.Domain, subjectName: m.Domain, path: trafficPathOf(m.Domain),
			}
			if stale {
				f.verdict = unknown
				out = append(out, f)
				continue
			}
			for _, g := range m.Gaps {
				if g.Side != side {
					continue
				}
				if g.Full != full {
					// N2: a full gap is worse than a partial one, so it reads
					// unknown for the partial rule instead of fine, keeping its
					// pending clock and any open warning when a provider
					// alternates between partial and full without starting one
					// on a steady full outage.
					if !full && g.Full {
						f.verdict = unknown
					}
					continue
				}
				provider := gapLabel(m, g)
				var otherHoldFix string
				// X1, d2: when the move's zone is held (by another domain or a shared
				// wildcard certificate), an other-side gap alert must never tell
				// channels to copy and set nameservers.
				if side == store.DNSMoveOther && needHold {
					var hold publish.ZoneHoldResult
					var certHold publish.ZoneCertificateHoldResult
					zone := cmp.Or(m.FromZone, m.ToZone, m.Domain)
					if m.BatchID != "" {
						hold = holdData.batchHoldFor(m.BatchID)
						certHold = holdData.batchCertHoldFor(m.BatchID)
						zone = cmp.Or(holdData.batches[m.BatchID].Zone, zone)
					} else {
						hold = holdData.standaloneHoldFor(m.Domain)
						certHold = holdData.standaloneCertHoldFor(m.Domain)
					}
					otherHoldFix = publish.HoldReasonForOtherGapWithCerts(hold, certHold, zone, m.FromProvider, m.BatchID != "")
				}
				f.verdict, f.serverID = holds, g.ServerID
				f.facts = Facts{Variant: "dns_move_" + side + "_" + kind, Where: provider, Server: names[g.ServerID]}
				f.title, f.detail = gapWords(m.Domain, provider, g, names[g.ServerID], otherHoldFix)
				break
			}
			out = append(out, f)
		}
	}
	if full && needHold {
		// Y2, X3, X5: once any member of a zone batch sees delegation reach the
		// destination (split propagation, mixed delegation, delegated or
		// verified), any unjoined or blocked domain left on the source zone is
		// offline now, so raise a critical coverage finding immediately.
		for _, batchID := range batchOrder {
			members := byBatch[batchID]
			if len(members) == 0 {
				continue
			}
			allStale := true
			anySwitched := false
			terminating := false
			for i := range members {
				m := &members[i]
				if !s.staleMove(m) {
					allStale = false
					if publish.MoveDelegationReachedDestination(*m) {
						anySwitched = true
					}
				}
				if m.Phase == store.DNSMoveFinishing || m.Phase == store.DNSMoveCancelling || m.Phase == store.DNSMoveReleasing {
					terminating = true
				}
			}
			if terminating || (!anySwitched && !allStale) {
				continue
			}
			anchor := members[0]
			zone := cmp.Or(holdData.batches[batchID].Zone, anchor.FromZone, anchor.ToZone, anchor.Domain)
			to := moveLabel(anchor.ToProviderKind, anchor.ToProvider, anchor.FromProviderKind)
			fromLabel := moveLabel(anchor.FromProviderKind, anchor.FromProvider, anchor.ToProviderKind)
			f := finding{
				thing:       "dns-move-gap:batch:" + batchID + ":unjoined",
				verdict:     fine,
				subjectID:   batchID,
				subjectName: zone,
				path:        batchPathOf(batchID),
			}
			if allStale {
				f.verdict = unknown
				out = append(out, f)
				continue
			}
			hold := holdData.batchHoldFor(batchID)
			_, leftCount := firstHeldDomain(hold)
			if leftCount > 0 {
				variant, srv, title, detail := postSwitchAlertWords(hold, zone, anchor.FromProvider, fromLabel, to, true)
				f.verdict = holds
				f.facts = Facts{Variant: variant, Where: to, Server: srv}
				f.title, f.detail = title, detail
			} else if hold.RecordsUnreadable {
				f.verdict = unknown
			}
			out = append(out, f)
		}

		// X4: apply the same post-switch coverage rule to standalone moves when
		// another domain in the zone still sits on the source zone.
		for i := range moves {
			m := &moves[i]
			if m.BatchID != "" {
				continue
			}
			terminating := m.Phase == store.DNSMoveFinishing || m.Phase == store.DNSMoveCancelling || m.Phase == store.DNSMoveReleasing
			stale := s.staleMove(m)
			if terminating || (!stale && !publish.MoveDelegationReachedDestination(*m)) {
				continue
			}
			zone := cmp.Or(m.FromZone, m.ToZone, m.Domain)
			to := moveLabel(m.ToProviderKind, m.ToProvider, m.FromProviderKind)
			fromLabel := moveLabel(m.FromProviderKind, m.FromProvider, m.ToProviderKind)
			f := finding{
				thing:       "dns-move-gap:" + m.Domain + ":unjoined",
				verdict:     fine,
				subjectID:   m.Domain,
				subjectName: m.Domain,
				path:        trafficPathOf(m.Domain),
			}
			if stale {
				f.verdict = unknown
				out = append(out, f)
				continue
			}
			hold := holdData.standaloneHoldFor(m.Domain)
			_, leftCount := firstHeldDomain(hold)
			if leftCount > 0 {
				variant, srv, title, detail := postSwitchAlertWords(hold, zone, m.FromProvider, fromLabel, to, false)
				f.verdict = holds
				f.facts = Facts{Variant: variant, Where: to, Server: srv}
				f.title, f.detail = title, detail
			} else if hold.RecordsUnreadable {
				f.verdict = unknown
			}
			out = append(out, f)
		}
	}
	return out, nil
}

// gapLabel names the provider of a gap's side as Traffic path does, or, for
// the nameservers the registrar names, says so.
func gapLabel(m *store.DNSProviderMove, g store.DNSMoveGap) string {
	switch g.Side {
	case store.DNSMoveSource:
		return moveLabel(m.FromProviderKind, g.Provider, m.ToProviderKind)
	case store.DNSMoveDestination:
		return moveLabel(m.ToProviderKind, g.Provider, m.FromProviderKind)
	default:
		return "the nameservers the registrar names"
	}
}

func (s *signals) activeMoves(ctx context.Context) ([]store.DNSProviderMove, error) {
	if s.e.DB == nil {
		return nil, nil
	}
	var moves []store.DNSProviderMove
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		moves, err = tx.DNSProviderMovesActive(ctx)
		return err
	})
	return moves, err
}

// trafficPathOf is where a domain's Traffic path opens, with its move's state
// and actions.
func trafficPathOf(domain string) string {
	return "/domains?traffic=" + url.QueryEscape(domain)
}

// batchPathOf is where a zone move batch opens on Domains, highlighting that
// batch rather than an individual member (Z10).
func batchPathOf(batchID string) string {
	return "/domains?batch=" + url.QueryEscape(batchID)
}

// moveLabel names a provider as Traffic path does: by its kind, with the
// connection's name when the move's other side is the same kind.
func moveLabel(kind, name, otherKind string) string {
	label := dnsprovider.DisplayName(kind)
	if label == "" {
		return name
	}
	if kind == otherKind && name != "" {
		return label + " (" + name + ")"
	}
	return label
}

// stalledWords is what a stalled move's alert says, in English for channels:
// the fact, what it means, and the button in Traffic path that acts (A9). The
// panel words it from the variant.
func stalledWords(domain, to, waitingOn string) (title, detail string) {
	switch waitingOn {
	case publish.WaitingNameservers:
		return domain + " waits for its nameservers to point at " + to,
			"Every record is ready at " + to + ", and the registrar still points at the old provider. Copy nameservers in Traffic path and set them at the registrar, or cancel the move."
	case publish.WaitingDNSSEC:
		return domain + " waits for DNSSEC to be turned off before it moves to " + to,
			"Switching nameservers while DNSSEC is on would make the domain fail. Turn off DNSSEC in Traffic path, or cancel the move."
	case publish.WaitingDelegation:
		return "Public DNS can't confirm " + domain + "'s nameservers for its move to " + to,
			"Public DNS mixes the providers, points at neither, or names no zone, so the move can't go on. Copy nameservers in Traffic path and set them at the registrar."
	case publish.WaitingCantRead:
		return "This server can't read public DNS for " + domain + "'s move to " + to,
			"Public DNS or DNSSEC couldn't be confirmed from this server, so the move waits. It goes on once this server can read public DNS again."
	case publish.WaitingPropagation:
		return "Public DNS still serves " + domain + "'s old nameservers for its move to " + to,
			"Resolvers kept the old delegation past its longest TTL, so some visitors still go to the provider they cached. The move goes on as they catch up."
	case publish.WaitingReturn:
		return "Public DNS still serves " + to + "'s nameservers as " + domain + " returns",
			"Resolvers kept " + to + "'s delegation past its longest TTL after the registrar switched back, so some visitors still go there. The move goes on as they catch up."
	case publish.WaitingDestination:
		return to + " doesn't hold every record " + domain + " needs to move",
			"The move goes on once " + to + " holds a live record for each serving server. Open DNS connections from Traffic path if " + to + " can't be read, or cancel the move."
	case publish.WaitingServing:
		return "No server serves " + domain + ", so its move to " + to + " waits",
			"The move goes on once a healthy server serves the domain, or cancel the move in Traffic path."
	case publish.WaitingFinish:
		return domain + " is ready to finish its move to " + to,
			"Visitors go to " + to + ", and old caches have expired. Finish move in Traffic path deletes the old provider's records."
	case publish.WaitingFinishCleanup:
		return domain + "'s move to " + to + " didn't finish cleaning up",
			"Records at the old provider are left. Finish move in Traffic path removes them."
	case publish.WaitingCancelCleanup:
		return domain + "'s cancelled move to " + to + " didn't finish cleaning up",
			"Records at " + to + " are left. Cancel move in Traffic path removes them."
	case publish.WaitingRelease:
		return "Releasing " + domain + "'s DNS management didn't finish",
			"Dockwell still holds its records at both providers, and route edits wait. Release DNS management in Traffic path completes it."
	default:
		return domain + "'s move to " + to + " waits", "Traffic path shows what it waits on."
	}
}

// gapWords is what a provider gap's alert says, in English for channels: the
// fact, what it means, and the fix for that kind of failure (A9, X1).
func gapWords(domain, provider string, g store.DNSMoveGap, server, otherHoldFix string) (title, detail string) {
	who := server
	if who == "" {
		who = g.Address
	}
	switch {
	case g.Side == store.DNSMoveOther:
		title = "Public DNS sends " + domain + "'s visitors to nameservers that don't answer for it"
	case g.Full:
		title = provider + " doesn't answer for " + domain
	case who != "":
		title = provider + " doesn't answer for " + domain + " on " + who
	default:
		title = "One of " + provider + "'s nameservers doesn't answer for " + domain
	}
	what, fix := "doesn't answer", "Visitors go to its other nameservers or wait until it answers again."
	switch publish.DetailCodeFromString(g.Code) {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_DNS_ERROR:
		what = "answers with an error"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NOT_AUTHORITATIVE:
		what = "doesn't answer authoritatively"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS:
		what, fix = "has no "+g.RecordType+" record", "Check the records at "+provider+"."
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS:
		what, fix = "lacks "+g.Address, "Check the records at "+provider+"."
	default:
	}
	switch {
	case g.Side == store.DNSMoveOther:
		if otherHoldFix != "" {
			fix = otherHoldFix
		} else {
			fix = "Copy nameservers in Traffic path and set them at the registrar."
		}
	case g.Full && fix == "Visitors go to its other nameservers or wait until it answers again.":
		fix = "Visitors sent there get no answer until " + provider + " answers again, or the registrar points elsewhere."
	}
	detail = g.Nameserver + " " + what + " for " + domain + ", so visitors public DNS sends there may not reach it. " + fix
	return title, detail
}
