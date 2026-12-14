// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

type zoneRoute struct {
	domain            string
	projectID         string
	br                boundRoute
	oneServer         bool
	cloudEntryBlocked publish.CloudEntryBlockReason
	manual            bool
}

func callerCanViewProject(ctx context.Context, projectID string) bool {
	c, ok := place.CallerFrom(ctx)
	if !ok {
		return true
	}
	return place.Holds(c.Grants, place.Place{Project: projectID}) != ""
}

func callerCanActOnProject(ctx context.Context, projectID string) bool {
	c, ok := place.CallerFrom(ctx)
	if !ok {
		return true
	}
	if store.RoleRank(place.Holds(c.Grants, place.Install)) >= store.RoleRank(store.RoleAdmin) {
		return true
	}
	return store.RoleRank(place.Holds(c.Grants, place.Place{Project: projectID})) >= store.RoleRank(store.RoleDeveloper)
}

func longestCoveringZone(zones []string, domain string) string {
	best := ""
	for _, z := range zones {
		if dnsprovider.Covers(z, domain) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

func (h *Handler) providerZones(ctx context.Context, provider string) []string {
	if h.DNS == nil || provider == "" {
		return nil
	}
	saved, err := h.DNS.Named(ctx, provider)
	if err != nil {
		return nil
	}
	return saved.Spec.GetZones()
}

func (h *Handler) allProviderZonesAndKinds(ctx context.Context) (map[string][]string, map[string]string) {
	zones := map[string][]string{}
	kinds := map[string]string{}
	if h.DNS == nil {
		return zones, kinds
	}
	all, err := h.DNS.All(ctx)
	if err != nil {
		return zones, kinds
	}
	for i := range all {
		zones[all[i].Name] = all[i].Spec.GetZones()
		kinds[all[i].Name] = all[i].Spec.GetProvider()
	}
	return zones, kinds
}

func zoneCandidatesOf(allRoutes []zoneRoute) []publish.ZoneCandidateRoute {
	out := make([]publish.ZoneCandidateRoute, 0, len(allRoutes))
	for i := range allRoutes {
		zr := allRoutes[i]
		p := zr.br.spec.GetPublish()
		out = append(out, publish.ZoneCandidateRoute{
			RouteID:           zr.br.res.ID,
			Domain:            zr.domain,
			Provider:          p.GetProvider(),
			Way:               p.GetWay(),
			MoveProvider:      p.GetMove().GetProvider(),
			HasCloudEntry:     zr.cloudEntryBlocked != publish.CloudEntryNotBlocked,
			CloudEntryCleanup: zr.cloudEntryBlocked == publish.CloudEntryNeedsCleanup,
			Manual:            zr.manual,
			ProjectID:         zr.projectID,
		})
	}
	return out
}

// classifyZoneHold delegates to the single shared publish.ClassifyZoneRoutes
// helper inside a read transaction, failing closed (RecordsUnreadable) when the
// store cannot be read (Z1, Y1).
func (h *Handler) classifyZoneHold(ctx context.Context, q publish.ZoneHoldQuery, allRoutes []zoneRoute) publish.ZoneHoldResult {
	if q.ProviderZones == nil || q.ProviderKinds == nil {
		pz, pk := h.allProviderZonesAndKinds(ctx)
		if q.ProviderZones == nil {
			q.ProviderZones = pz
		}
		if q.ProviderKinds == nil {
			q.ProviderKinds = pk
		}
	}
	if len(q.FromZones) == 0 && q.FromProvider != "" {
		q.FromZones = q.ProviderZones[q.FromProvider]
	}
	candidates := zoneCandidatesOf(allRoutes)
	if h.db == nil {
		return publish.ClassifyZoneRoutes(ctx, nil, q, candidates)
	}
	var res publish.ZoneHoldResult
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		res = publish.ClassifyZoneRoutes(ctx, tx, q, candidates)
		return nil
	}); err != nil {
		return publish.ZoneHoldResult{RecordsUnreadable: true}
	}
	return res
}

// classifyZoneCertHold delegates to the single shared publish.ClassifyZoneCertificates
// helper inside a read transaction, failing closed (Unreadable) when storage or
// a same-kind provider's zone ID cannot be read (ADR 0138, section 8, part d2).
func (h *Handler) classifyZoneCertHold(ctx context.Context, q publish.ZoneCertificateHoldQuery) publish.ZoneCertificateHoldResult {
	if q.ProviderZones == nil || q.ProviderKinds == nil {
		pz, pk := h.allProviderZonesAndKinds(ctx)
		if q.ProviderZones == nil {
			q.ProviderZones = pz
		}
		if q.ProviderKinds == nil {
			q.ProviderKinds = pk
		}
	}
	if len(q.FromZones) == 0 && q.FromProvider != "" {
		q.FromZones = q.ProviderZones[q.FromProvider]
	}
	if q.ZoneIDOf == nil && h.Cloudflare != nil {
		q.ZoneIDOf = h.Cloudflare.ZoneIDOf
	}
	if h.db == nil {
		return publish.ZoneCertificateHoldResult{Unreadable: true, UnreadableCertStore: true}
	}
	var certs []publish.ZoneCertificate
	var certsUnreadable bool
	var recUnreadable bool
	fromZoneID := strings.TrimSpace(q.FromZoneID)
	fromKind := strings.TrimSpace(q.FromProviderKind)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		certs, certsUnreadable = publish.LoadZoneCertificates(ctx, tx)
		if fromZoneID == "" {
			zid, rk, bad := publish.ResolveFromZoneID(ctx, tx, q.Zone, q.FromProvider, fromKind, q.AnchorRouteIDs)
			if bad {
				recUnreadable = true
			} else {
				if zid != "" {
					fromZoneID = zid
				}
				if rk != "" && fromKind == "" {
					fromKind = rk
				}
			}
		}
		return nil
	}); err != nil {
		return publish.ZoneCertificateHoldResult{Unreadable: true, UnreadableCertStore: true}
	}
	if fromZoneID != "" {
		q.FromZoneID = fromZoneID
	}
	if fromKind != "" {
		q.FromProviderKind = fromKind
	}
	// W5: run ClassifyZoneCertificates outside the DB read transaction so live
	// ZoneIDOf calls never hold a SQLite/Postgres read transaction open.
	res := publish.ClassifyZoneCertificates(ctx, nil, q, certs)
	if certsUnreadable {
		res.Unreadable = true
		res.UnreadableCertStore = true
	}
	if recUnreadable {
		res.Unreadable = true
	}
	return res
}

// visibleCertDomains returns whether the caller in ctx may see cert and the
// filtered list of domain patterns safe to disclose without leaking names from
// hidden projects (ADR 0138, section 8, part d2).
func visibleCertDomains(ctx context.Context, cert publish.ZoneCertificate, zone string, allRoutes []zoneRoute) (bool, []string) {
	if cert.Spec == nil {
		return false, nil
	}
	admin, mine := callerProjects(ctx)
	if admin || mine == nil {
		return true, slices.Clone(cert.Spec.GetDomains())
	}
	projects := cert.Spec.GetProjects()
	if len(projects) == 0 {
		return false, nil
	}
	visibleProjects := 0
	for _, p := range projects {
		if mine[p] {
			visibleProjects++
		}
	}
	if visibleProjects == 0 {
		return false, nil
	}
	if visibleProjects == len(projects) {
		return true, slices.Clone(cert.Spec.GetDomains())
	}
	z := strings.ToLower(strings.TrimSpace(zone))
	var filtered []string
	for _, n := range cert.Spec.GetDomains() {
		low := strings.ToLower(strings.TrimSpace(n))
		if low == z || low == "*."+z {
			filtered = append(filtered, n)
			continue
		}
		if slices.ContainsFunc(allRoutes, func(zr zoneRoute) bool {
			return mine[zr.projectID] && certificate.Covers(low, zr.domain)
		}) {
			filtered = append(filtered, n)
		}
	}
	if len(filtered) == 0 {
		return false, nil
	}
	return true, filtered
}

func certDisplayLabel(domains []string, fallbackName string) string {
	if len(domains) > 0 {
		return strings.Join(domains, ", ")
	}
	return fallbackName
}

// activeCloudEntryStates returns lowercase domains whose Hetzner Cloud entry
// is mid-transition (creating, switching, draining, cleanup, or pending
// removal) mapped to whether it is changing or needs cleanup (ADR 0138,
// section 8, part e). Stable ready entries are movable.
func activeCloudEntryStates(ctx context.Context, tx *store.Tx) map[string]publish.CloudEntryBlockReason {
	out, err := publish.BlockingCloudEntryStates(ctx, tx)
	if err != nil {
		return nil
	}
	return out
}

// collectZoneRoute records one decoded route into byDomain during an existing
// route scan (findDomain or ListTrafficPaths) without extra DB calls (Z11).
func collectZoneRoute(byDomain map[string]*zoneRoute, r store.Resource, rt *resourcev1.Route, projectID string, cloudEntryBlocked publish.CloudEntryBlockReason) {
	dom := strings.ToLower(strings.TrimSpace(rt.GetDomain()))
	if dom == "" {
		return
	}
	pub := rt.GetPublish()
	manual := pub == nil || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT
	cur := byDomain[dom]
	prefer := cur == nil ||
		(cur.manual && !manual) ||
		(!manual && cur.br.spec.GetFleet() == nil && rt.GetFleet() != nil)
	if !prefer {
		return
	}
	byDomain[dom] = &zoneRoute{
		domain:            dom,
		projectID:         projectID,
		br:                boundRoute{res: r, spec: rt},
		oneServer:         rt.GetFleet() == nil,
		cloudEntryBlocked: cloudEntryBlocked,
		manual:            manual,
	}
}

func sortZoneRoutes(byDomain map[string]*zoneRoute) []zoneRoute {
	out := make([]zoneRoute, 0, len(byDomain))
	for _, zr := range byDomain {
		out = append(out, *zr)
	}
	slices.SortFunc(out, func(a, b zoneRoute) int {
		return strings.Compare(a.domain, b.domain)
	})
	return out
}

// loadZoneRoutePlacements reads placements only for the specific routes being
// edited by planDNSMoveBatch (Z11).
func (h *Handler) loadZoneRoutePlacements(ctx context.Context, routes []zoneRoute) error {
	if len(routes) == 0 {
		return nil
	}
	return h.db.View(ctx, func(tx *store.Tx) error {
		for i := range routes {
			if len(routes[i].br.placed) > 0 {
				continue
			}
			placed, err := tx.Placement(ctx, routes[i].br.res.ID, routes[i].br.res.Revision)
			if err != nil {
				return err
			}
			routes[i].br.placed = placed
		}
		return nil
	})
}

func isDirectMoveWay(w resourcev1.RouteWay) bool {
	return w == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS || w == resourcev1.RouteWay_ROUTE_WAY_PROXY
}

func isTerminatingBatchPhase(phase string) bool {
	return phase == store.DNSMoveCancelling || phase == store.DNSMoveFinishing || phase == store.DNSMoveReleasing
}

func movePhaseWords(phase string) string {
	switch phase {
	case store.DNSMoveFinishing:
		return "is still finishing a previous DNS move"
	case store.DNSMoveCancelling:
		return "is still cancelling a previous DNS move"
	case store.DNSMoveReleasing:
		return "is still releasing DNS management"
	default:
		return "still has an active DNS move"
	}
}

func terminatingBatchWords(phase string) string {
	switch phase {
	case store.DNSMoveCancelling:
		return "cancelling"
	case store.DNSMoveFinishing:
		return "finishing"
	case store.DNSMoveReleasing:
		return "releasing DNS management"
	default:
		return "ending"
	}
}

// zoneBatchPreview computes GetTrafficPathResponse.zone_batch_preview before a
// move starts on domain (or when an active batch exists in its zone to join),
// reusing allRoutes collected in findDomain (Z11).
func (h *Handler) zoneBatchPreview(ctx context.Context, domain, selfProjectID string, pub *resourcev1.RoutePublish, entryZone string, allRoutes []zoneRoute) (*dockwellv1.DnsZoneBatchPreview, error) {
	if h.Cloudflare == nil || h.DNS == nil || pub == nil || pub.GetMove() != nil || !isDirectMoveWay(pub.GetWay()) {
		return nil, nil
	}
	fromProvider := pub.GetProvider()
	fromZones := h.providerZones(ctx, fromProvider)
	zone := strings.ToLower(strings.TrimSpace(cmp.Or(longestCoveringZone(fromZones, domain), entryZone)))
	if zone == "" {
		return nil, nil
	}
	activeBatch, err := h.Cloudflare.ActiveBatchForZone(ctx, fromProvider, zone)
	if err != nil {
		return nil, err
	}
	if activeBatch != nil {
		bv, err := h.Cloudflare.BatchViewByID(ctx, activeBatch.ID)
		if err != nil {
			return nil, err
		}
		if bv != nil {
			// Z8: never offer joining a batch that is already cancelling, finishing or releasing.
			if isTerminatingBatchPhase(bv.Phase) {
				return nil, nil
			}
			inBatch := map[string]bool{}
			memberRouteIDs := make([]string, 0, len(bv.Members))
			for i := range bv.Members {
				inBatch[bv.Members[i].Move.Domain] = true
				if bv.Members[i].Move.RouteID != "" {
					memberRouteIDs = append(memberRouteIDs, bv.Members[i].Move.RouteID)
				}
			}
			// X8: drive the active-batch join preview from the shared classifier.
			joinHold := h.classifyZoneHold(ctx, publish.ZoneHoldQuery{
				Zone:             bv.Batch.Zone,
				FromProvider:     bv.Batch.FromProvider,
				FromProviderKind: bv.Batch.FromProviderKind,
				FromZoneID:       bv.Batch.FromZoneID,
				ToProvider:       bv.Batch.ToProvider,
				FromZones:        h.providerZones(ctx, bv.Batch.FromProvider),
				Excluded:         inBatch,
				AnchorRouteIDs:   memberRouteIDs,
			}, allRoutes)
			var visible []string
			var hidden int32
			for i := range joinHold.Unjoined {
				zr := joinHold.Unjoined[i]
				if callerCanViewProject(ctx, zr.ProjectID) {
					visible = append(visible, zr.Domain)
				} else {
					hidden++
				}
			}
			if len(visible) == 0 && hidden == 0 {
				return nil, nil
			}
			return &dockwellv1.DnsZoneBatchPreview{
				Zone:                 zone,
				Domains:              visible,
				HiddenDomains:        hidden,
				CanAct:               callerCanActOnProject(ctx, selfProjectID),
				ActiveBatchId:        activeBatch.ID,
				ActiveToProvider:     activeBatch.ToProvider,
				ActiveToProviderKind: activeBatch.ToProviderKind,
			}, nil
		}
	}

	var selfRouteID string
	for i := range allRoutes {
		if allRoutes[i].domain == strings.ToLower(strings.TrimSpace(domain)) {
			selfRouteID = allRoutes[i].br.res.ID
			break
		}
	}
	hold := h.classifyZoneHold(ctx, publish.ZoneHoldQuery{
		Zone:           zone,
		FromProvider:   fromProvider,
		FromZones:      fromZones,
		AnchorRouteIDs: []string{selfRouteID},
	}, allRoutes)
	certHold := h.classifyZoneCertHold(ctx, publish.ZoneCertificateHoldQuery{
		Zone:           zone,
		FromProvider:   fromProvider,
		FromZones:      fromZones,
		AnchorRouteIDs: []string{selfRouteID},
	})
	var visible []string
	var hidden int32
	canAct := true
	total := 0
	for _, list := range [][]publish.ZoneCandidateRoute{hold.Unjoined, hold.StandaloneMoves, hold.BlockedTunnel, hold.BlockedCloudEntry} {
		for i := range list {
			zr := list[i]
			total++
			if !callerCanActOnProject(ctx, zr.ProjectID) {
				canAct = false
			}
			if callerCanViewProject(ctx, zr.ProjectID) {
				visible = append(visible, zr.Domain)
			} else {
				hidden++
			}
		}
	}
	var visibleOther []publish.ZoneCandidateRoute
	var otherDomains []string
	var hiddenOther int32
	for i := range hold.BlockedOtherConn {
		zr := hold.BlockedOtherConn[i]
		if callerCanViewProject(ctx, zr.ProjectID) {
			visibleOther = append(visibleOther, zr)
			otherDomains = append(otherDomains, zr.Domain)
		} else {
			hiddenOther++
		}
	}
	var visibleCerts []string
	var hiddenCerts int32
	for i := range certHold.Moving {
		if vis, doms := visibleCertDomains(ctx, certHold.Moving[i], zone, allRoutes); vis {
			visibleCerts = append(visibleCerts, certDisplayLabel(doms, certHold.Moving[i].Name))
		} else {
			hiddenCerts++
		}
	}
	var blockedMultiZone []string
	var hiddenBlockedMultiZone int32
	for i := range certHold.BlockedMultiZone {
		if vis, doms := visibleCertDomains(ctx, certHold.BlockedMultiZone[i], zone, allRoutes); vis {
			blockedMultiZone = append(blockedMultiZone, certDisplayLabel(doms, certHold.BlockedMultiZone[i].Name))
		} else {
			hiddenBlockedMultiZone++
		}
	}
	if (len(certHold.Moving) > 0 || len(certHold.BlockedMultiZone) > 0) && !callerIsInstallAdmin(ctx) {
		canAct = false
	}
	slices.Sort(visible)
	slices.Sort(otherDomains)
	slices.Sort(visibleCerts)
	slices.Sort(blockedMultiZone)
	if total < 2 && len(hold.BlockedOtherConn) == 0 && !hold.RecordsUnreadable && !certHold.HasHold() {
		return nil, nil
	}
	return &dockwellv1.DnsZoneBatchPreview{
		Zone:                                zone,
		Domains:                             visible,
		HiddenDomains:                       hidden,
		CanAct:                              canAct,
		BlockedOtherConnectionDomains:       otherDomains,
		HiddenBlockedOtherConnectionDomains: hiddenOther,
		BlockedOtherConnection:              publish.SingleOtherConnection(visibleOther),
		ZoneRecordsUnreadable:               hold.RecordsUnreadable || certHold.Unreadable,
		Certificates:                        visibleCerts,
		HiddenCertificates:                  hiddenCerts,
		BlockedMultiZoneCertificates:        blockedMultiZone,
		HiddenBlockedMultiZoneCertificates:  hiddenBlockedMultiZone,
	}, nil
}

// trafficMoveBatchProto converts publish.BatchView into its API proto, scoping
// member, unjoined, blocked and manual domain lists to projects the caller may
// view so no names leak across projects, and holding ExpectedNameservers while
// any unjoined, tunnel or cloud-entry route sits on from_provider in the zone
// (ADR 0138, section 8, part c; Z1, Z5, Z6).
func (h *Handler) trafficMoveBatchProto(ctx context.Context, bv *publish.BatchView, allRoutes []zoneRoute) *dockwellv1.TrafficDnsMoveBatch {
	if bv == nil {
		return nil
	}
	routeByDomain := make(map[string]zoneRoute, len(allRoutes))
	for i := range allRoutes {
		routeByDomain[allRoutes[i].domain] = allRoutes[i]
	}
	inBatch := make(map[string]bool, len(bv.Members))
	members := make([]*dockwellv1.TrafficDnsMoveBatchMember, 0, len(bv.Members))
	var hiddenMembers int32
	canAct := true
	for i := range bv.Members {
		mv := bv.Members[i]
		m := mv.Move
		inBatch[m.Domain] = true
		zr, hasRoute := routeByDomain[m.Domain]
		if hasRoute && !callerCanActOnProject(ctx, zr.projectID) {
			canAct = false
		} else if !hasRoute && !callerIsInstallAdmin(ctx) {
			canAct = false
		}
		visible := hasRoute && callerCanViewProject(ctx, zr.projectID)
		if !hasRoute {
			visible = callerIsInstallAdmin(ctx)
		}
		if !visible {
			hiddenMembers++
			continue
		}
		item := &dockwellv1.TrafficDnsMoveBatchMember{
			Domain:           m.Domain,
			Phase:            dnsMovePhaseProto(m.Phase),
			OneServer:        zr.oneServer,
			CanFinish:        mv.CanFinish,
			CanCancel:        mv.CanCancel,
			DetailCode:       mv.DetailCode,
			DetailNameserver: m.DetailNameserver,
			DetailRecordType: m.DetailRecordType,
			DetailAddress:    m.DetailAddress,
			HasGap:           len(m.Gaps) > 0,
			ProjectId:        zr.projectID,
		}
		if mv.FinishReadyAt != nil {
			item.FinishReadyAt = timestamppb.New(*mv.FinishReadyAt)
		}
		if mv.CancelReadyAt != nil {
			item.CancelReadyAt = timestamppb.New(*mv.CancelReadyAt)
		}
		members = append(members, item)
	}

	fromZones := h.providerZones(ctx, bv.Batch.FromProvider)
	zone := strings.ToLower(bv.Batch.Zone)
	memberRouteIDs := make([]string, 0, len(bv.Members))
	for i := range bv.Members {
		if bv.Members[i].Move.RouteID != "" {
			memberRouteIDs = append(memberRouteIDs, bv.Members[i].Move.RouteID)
		}
	}
	hold := h.classifyZoneHold(ctx, publish.ZoneHoldQuery{
		Zone:             zone,
		FromProvider:     bv.Batch.FromProvider,
		FromProviderKind: bv.Batch.FromProviderKind,
		FromZoneID:       bv.Batch.FromZoneID,
		ToProvider:       bv.Batch.ToProvider,
		FromZones:        fromZones,
		Excluded:         inBatch,
		AnchorRouteIDs:   memberRouteIDs,
	}, allRoutes)
	certHold := h.classifyZoneCertHold(ctx, publish.ZoneCertificateHoldQuery{
		Zone:             zone,
		FromProvider:     bv.Batch.FromProvider,
		FromProviderKind: bv.Batch.FromProviderKind,
		FromZoneID:       bv.Batch.FromZoneID,
		ToProvider:       bv.Batch.ToProvider,
		FromZones:        fromZones,
		AnchorRouteIDs:   memberRouteIDs,
	})
	if (len(certHold.Moving) > 0 || len(certHold.BlockedMultiZone) > 0) && !callerIsInstallAdmin(ctx) {
		canAct = false
	}
	batchCerts := make([]*dockwellv1.TrafficDnsMoveBatchCertificate, 0, len(certHold.Moving))
	var hiddenCerts int32
	for i := range certHold.Moving {
		cert := certHold.Moving[i]
		vis, doms := visibleCertDomains(ctx, cert, zone, allRoutes)
		if !vis {
			hiddenCerts++
			continue
		}
		item := &dockwellv1.TrafficDnsMoveBatchCertificate{
			Name:    cert.Name,
			Domains: doms,
		}
		if h.Cloudflare != nil {
			if mr, err := h.Cloudflare.BatchCertificateRenewal(ctx, bv, cert); err == nil && mr != nil {
				item.Renewal = &dockwellv1.TrafficDnsMoveRenewal{
					Provider:           mr.Provider,
					ProviderKind:       mr.ProviderKind,
					Reason:             mr.Reason,
					HandedOff:          mr.HandedOff,
					CertificateName:    cert.Name,
					CertificateDomains: doms,
				}
			}
		}
		batchCerts = append(batchCerts, item)
	}
	var blockedMultiZone []string
	var hiddenBlockedMultiZone int32
	for i := range certHold.BlockedMultiZone {
		if vis, doms := visibleCertDomains(ctx, certHold.BlockedMultiZone[i], zone, allRoutes); vis {
			blockedMultiZone = append(blockedMultiZone, certDisplayLabel(doms, certHold.BlockedMultiZone[i].Name))
		} else {
			hiddenBlockedMultiZone++
		}
	}
	slices.Sort(blockedMultiZone)

	var unjoined []string
	var hiddenUnjoined int32
	var joinableUnjoined int32
	for i := range hold.Unjoined {
		zr := hold.Unjoined[i]
		if callerCanActOnProject(ctx, zr.ProjectID) {
			joinableUnjoined++
		}
		if callerCanViewProject(ctx, zr.ProjectID) {
			unjoined = append(unjoined, zr.Domain)
		} else {
			hiddenUnjoined++
		}
	}
	var blocked []string
	var hiddenBlocked int32
	blockedByTunnel := len(hold.BlockedTunnel) > 0
	blockedByCloudEntry := len(hold.BlockedCloudEntry) > 0
	blockedByOtherConn := len(hold.BlockedOtherConn) > 0
	var visibleOtherConn []publish.ZoneCandidateRoute
	for _, list := range [][]publish.ZoneCandidateRoute{hold.BlockedTunnel, hold.BlockedCloudEntry, hold.BlockedOtherConn, hold.StandaloneMoves} {
		for i := range list {
			zr := list[i]
			if callerCanViewProject(ctx, zr.ProjectID) {
				blocked = append(blocked, zr.Domain)
			} else {
				hiddenBlocked++
			}
		}
	}
	for i := range hold.BlockedOtherConn {
		if callerCanViewProject(ctx, hold.BlockedOtherConn[i].ProjectID) {
			visibleOtherConn = append(visibleOtherConn, hold.BlockedOtherConn[i])
		}
	}
	var manualDomains []string
	var hiddenManual int32
	for i := range hold.Manual {
		zr := hold.Manual[i]
		if callerCanViewProject(ctx, zr.ProjectID) {
			manualDomains = append(manualDomains, zr.Domain)
		} else {
			hiddenManual++
		}
	}
	slices.Sort(unjoined)
	slices.Sort(blocked)
	slices.Sort(manualDomains)

	blockingDomain := bv.BlockingDomain
	detailNS, detailType, detailAddr := bv.DetailNameserver, bv.DetailRecordType, bv.DetailAddress
	if blockingDomain != "" {
		zr, ok := routeByDomain[blockingDomain]
		visible := (ok && callerCanViewProject(ctx, zr.projectID)) || (!ok && callerIsInstallAdmin(ctx))
		if !visible {
			blockingDomain, detailNS, detailType, detailAddr = "", "", "", ""
		}
	}

	canJoin := joinableUnjoined > 0 && !isTerminatingBatchPhase(bv.Phase)
	canFinish := bv.CanFinish
	expectedNS := slices.Clone(bv.ExpectedNameservers)
	detailCode := bv.DetailCode

	// Z1, Y1, Y2, X3, d2: hold registrar switch nameservers (and post-switch
	// Finish) while any unjoined, tunnel, cloud-entry or other-connection
	// Dockwell domain or multi-zone shared certificate sits in the source zone,
	// or when zone receipts or certificates cannot be read.
	hasUnjoined := len(unjoined)+int(hiddenUnjoined) > 0
	hasBlocked := len(blocked)+int(hiddenBlocked) > 0
	hasMultiZoneCert := len(certHold.BlockedMultiZone) > 0
	zoneUnreadable := hold.RecordsUnreadable || certHold.Unreadable
	anyPostSwitch := bv.Phase == store.DNSMoveVerified || bv.Phase == store.DNSMoveDelegated ||
		slices.ContainsFunc(bv.Members, func(mv *publish.MoveView) bool {
			return publish.MoveDelegationReachedDestination(mv.Move)
		})
	if hasUnjoined || hasBlocked || hasMultiZoneCert || zoneUnreadable {
		expectedNS = nil
		if !isTerminatingBatchPhase(bv.Phase) && anyPostSwitch {
			canFinish = false
			switch {
			case hasUnjoined || hasBlocked:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH
			case hasMultiZoneCert:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_MULTI_ZONE_CERT
			default:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_ZONE_RECORDS_UNREADABLE
			}
		} else if bv.Phase == store.DNSMoveDualPublished && (detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED || zoneUnreadable || hasMultiZoneCert) {
			switch {
			case zoneUnreadable:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_ZONE_RECORDS_UNREADABLE
			case blockedByTunnel:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_TUNNEL
			case blockedByCloudEntry:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_CLOUD_ENTRY
			case blockedByOtherConn:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_OTHER_CONNECTION
			case hasMultiZoneCert:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_MULTI_ZONE_CERT
			default:
				detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_DOMAINS
			}
		}
	}

	out := &dockwellv1.TrafficDnsMoveBatch{
		Id:                                 bv.Batch.ID,
		Zone:                               bv.Batch.Zone,
		FromProvider:                       bv.Batch.FromProvider,
		FromProviderKind:                   bv.Batch.FromProviderKind,
		ToProvider:                         bv.Batch.ToProvider,
		ToProviderKind:                     bv.Batch.ToProviderKind,
		Phase:                              dnsMovePhaseProto(bv.Phase),
		Members:                            members,
		HiddenMembers:                      hiddenMembers,
		CanFinish:                          canFinish,
		CanCancel:                          bv.CanCancel,
		CancelBlockedCode:                  bv.CancelBlockedCode,
		CanAct:                             canAct,
		UnjoinedDomains:                    unjoined,
		HiddenUnjoined:                     hiddenUnjoined,
		ExpectedNameservers:                expectedNS,
		FromUnreadable:                     bv.FromUnreadable,
		ToUnreadable:                       bv.ToUnreadable,
		DnssecActive:                       bv.DNSSECActive,
		CanDisableDnssec:                   bv.CanDisableDNSSEC,
		DetailCode:                         detailCode,
		BlockingDomain:                     blockingDomain,
		DetailNameserver:                   detailNS,
		DetailRecordType:                   detailType,
		DetailAddress:                      detailAddr,
		CanJoin:                            canJoin,
		JoinableUnjoined:                   joinableUnjoined,
		BlockedZoneDomains:                 blocked,
		HiddenBlockedZoneDomains:           hiddenBlocked,
		BlockedByTunnel:                    blockedByTunnel,
		BlockedByCloudEntry:                blockedByCloudEntry,
		BlockedByOtherConnection:           blockedByOtherConn,
		ZoneRecordsUnreadable:              zoneUnreadable,
		BlockedOtherConnection:             publish.SingleOtherConnection(visibleOtherConn),
		ManualZoneDomains:                  manualDomains,
		HiddenManualZoneDomains:            hiddenManual,
		Certificates:                       batchCerts,
		HiddenCertificates:                 hiddenCerts,
		BlockedMultiZoneCertificates:       blockedMultiZone,
		HiddenBlockedMultiZoneCertificates: hiddenBlockedMultiZone,
	}
	if bv.FinishReadyAt != nil {
		out.FinishReadyAt = timestamppb.New(*bv.FinishReadyAt)
	}
	if bv.CancelReadyAt != nil {
		out.CancelReadyAt = timestamppb.New(*bv.CancelReadyAt)
	}
	if bv.DNSSECReadyAt != nil {
		out.DnssecReadyAt = timestamppb.New(*bv.DNSSECReadyAt)
	}
	return out
}

// applyStandaloneZoneSiblingHold withholds Copy nameservers on a standalone
// single-domain move when other Dockwell domains in the same zone still sit in
// the source zone (on from_provider or another connection to the same zone ID),
// or when zone receipts cannot be read (Z5, Y1).
func (h *Handler) applyStandaloneZoneSiblingHold(ctx context.Context, path *dockwellv1.TrafficPath, mv *publish.MoveView, allRoutes []zoneRoute) {
	if path == nil || path.GetDnsMove() == nil || mv == nil || mv.Move.BatchID != "" {
		return
	}
	dom := strings.ToLower(strings.TrimSpace(path.GetDomain()))
	fromProvider := mv.Move.FromProvider
	fromZones := h.providerZones(ctx, fromProvider)
	zone := strings.ToLower(strings.TrimSpace(cmp.Or(mv.Move.FromZone, longestCoveringZone(fromZones, dom))))
	if zone == "" {
		return
	}
	selfProject := ""
	selfRouteID := mv.Move.RouteID
	for i := range allRoutes {
		if allRoutes[i].domain == dom {
			selfProject = allRoutes[i].projectID
			if selfRouteID == "" {
				selfRouteID = allRoutes[i].br.res.ID
			}
			break
		}
	}
	hold := h.classifyZoneHold(ctx, publish.ZoneHoldQuery{
		Zone:             zone,
		FromProvider:     fromProvider,
		FromProviderKind: mv.Move.FromProviderKind,
		FromZoneID:       mv.Move.FromZoneID,
		ToProvider:       mv.Move.ToProvider,
		FromZones:        fromZones,
		Excluded:         map[string]bool{dom: true},
		AnchorRouteIDs:   []string{selfRouteID},
	}, allRoutes)
	certHold := h.classifyZoneCertHold(ctx, publish.ZoneCertificateHoldQuery{
		Zone:             zone,
		FromProvider:     fromProvider,
		FromProviderKind: mv.Move.FromProviderKind,
		FromZoneID:       mv.Move.FromZoneID,
		ToProvider:       mv.Move.ToProvider,
		FromZones:        fromZones,
		AnchorRouteIDs:   []string{selfRouteID},
	})
	canStartBatch := callerCanActOnProject(ctx, selfProject) && !hold.HasBlocker() && !hold.RecordsUnreadable && !certHold.HasBlocker()
	if len(certHold.Moving) > 0 && !callerIsInstallAdmin(ctx) {
		canStartBatch = false
	}
	var siblings []string
	var hiddenSiblings int32
	for _, list := range [][]publish.ZoneCandidateRoute{hold.Unjoined, hold.StandaloneMoves, hold.BlockedTunnel, hold.BlockedCloudEntry, hold.BlockedOtherConn} {
		for i := range list {
			zr := list[i]
			if zr.MoveProvider != "" && zr.MoveProvider != mv.Move.ToProvider {
				canStartBatch = false
			}
			if !callerCanActOnProject(ctx, zr.ProjectID) {
				canStartBatch = false
			}
			if callerCanViewProject(ctx, zr.ProjectID) {
				siblings = append(siblings, zr.Domain)
			} else {
				hiddenSiblings++
			}
		}
	}
	var siblingCerts []string
	var hiddenSiblingCerts int32
	for _, list := range [][]publish.ZoneCertificate{certHold.Moving, certHold.BlockedMultiZone} {
		for i := range list {
			if vis, doms := visibleCertDomains(ctx, list[i], zone, allRoutes); vis {
				siblingCerts = append(siblingCerts, certDisplayLabel(doms, list[i].Name))
			} else {
				hiddenSiblingCerts++
			}
		}
	}
	slices.Sort(siblings)
	slices.Sort(siblingCerts)
	unreadable := hold.RecordsUnreadable || certHold.Unreadable
	if len(siblings)+int(hiddenSiblings) == 0 && len(siblingCerts)+int(hiddenSiblingCerts) == 0 && !unreadable {
		return
	}
	var visibleOther []publish.ZoneCandidateRoute
	for i := range hold.BlockedOtherConn {
		if callerCanViewProject(ctx, hold.BlockedOtherConn[i].ProjectID) {
			visibleOther = append(visibleOther, hold.BlockedOtherConn[i])
		}
	}
	blockedTunnel := len(hold.BlockedTunnel) > 0
	blockedCloud := len(hold.BlockedCloudEntry) > 0
	blockedOther := len(hold.BlockedOtherConn) > 0
	blockedMultiZone := len(certHold.BlockedMultiZone) > 0
	dm := path.DnsMove
	dm.ExpectedNameservers = nil
	dm.SiblingZoneDomains = siblings
	dm.HiddenSiblingZoneDomains = hiddenSiblings
	dm.CanStartZoneBatch = canStartBatch
	dm.SiblingBlockedByTunnel = blockedTunnel
	dm.SiblingBlockedByCloudEntry = blockedCloud
	dm.SiblingBlockedByOtherConnection = blockedOther
	dm.SiblingZoneRecordsUnreadable = unreadable
	dm.SiblingOtherConnection = publish.SingleOtherConnection(visibleOther)
	dm.SiblingCertificates = siblingCerts
	dm.HiddenSiblingCertificates = hiddenSiblingCerts
	dm.SiblingBlockedByMultiZoneCert = blockedMultiZone
	// X4, d2: once delegation has reached the destination on a standalone move,
	// hold Finish and surface the post-switch state just like a zone batch.
	postSwitch := publish.MoveDelegationReachedDestination(mv.Move)
	if !isTerminatingBatchPhase(mv.Move.Phase) && postSwitch {
		dm.CanFinish = false
		switch {
		case len(siblings)+int(hiddenSiblings) > 0:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH
		case blockedMultiZone:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_MULTI_ZONE_CERT
		case len(siblingCerts)+int(hiddenSiblingCerts) > 0:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_WILDCARD_REQUIRES_BATCH
		default:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_ZONE_RECORDS_UNREADABLE
		}
	} else if dm.Phase == dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DUAL_PUBLISHED && (dm.DetailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED || unreadable || len(siblingCerts)+int(hiddenSiblingCerts) > 0) {
		switch {
		case unreadable:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_ZONE_RECORDS_UNREADABLE
		case blockedTunnel:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_TUNNEL
		case blockedCloud:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_CLOUD_ENTRY
		case blockedOther:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_OTHER_CONNECTION
		case len(siblings)+int(hiddenSiblings) > 0:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_DOMAINS
		case blockedMultiZone:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_MULTI_ZONE_CERT
		default:
			dm.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_WILDCARD_REQUIRES_BATCH
		}
	}
}

func (h *Handler) checkBatchPermissions(ctx context.Context, zone string, members []zoneRoute, adminOnly bool, adminMsg string) error {
	if adminOnly && !callerIsInstallAdmin(ctx) {
		return connect.NewError(connect.CodePermissionDenied, errors.New(adminMsg))
	}
	for i := range members {
		if !callerCanActOnProject(ctx, members[i].projectID) {
			return connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("moving all domains in %s touches projects you don't have access to. Ask an install admin, or someone with access to every project in the zone", zone))
		}
	}
	return nil
}

func (h *Handler) resolveBatchForAction(ctx context.Context, domain, batchID string) (*publish.BatchView, error) {
	if batchID == "" {
		view, err := h.Cloudflare.MoveStatus(ctx, domain, false, false)
		if err != nil {
			return nil, err
		}
		if view != nil {
			batchID = view.Move.BatchID
		}
	}
	if batchID == "" {
		return nil, nil
	}
	return h.Cloudflare.BatchViewByID(ctx, batchID)
}

func routeRefOf(zr zoneRoute) resource.Ref {
	return resource.Ref{Kind: route.Kind, Scope: zr.br.res.Scope, Name: zr.br.res.Name}
}

// planDNSMoveBatch plans a zone-wide DNS provider move batch action in ONE
// reviewed revision with ONE passkey across every member route in the zone
// (ADR 0138, section 8, part c).
func (h *Handler) planDNSMoveBatch(
	ctx context.Context,
	m *dockwellv1.PlanDnsProviderMoveRequest,
	anchor *domainBinding,
	anchorRoute *boundRoute,
) (*connect.Response[dockwellv1.PlanDnsProviderMoveResponse], error) {
	anchorDomain := strings.ToLower(strings.TrimSpace(m.GetDomain()))
	summary := strings.TrimSpace(m.GetSummary())
	allRoutes := anchor.allRoutes
	routeByDomain := make(map[string]zoneRoute, len(allRoutes))
	for i := range allRoutes {
		routeByDomain[allRoutes[i].domain] = allRoutes[i]
	}

	takeOversByDomain := map[string][]*resourcev1.TakeOver{}
	for _, dt := range m.GetDomainTakesOver() {
		dom := strings.ToLower(strings.TrimSpace(dt.GetDomain()))
		if dom != "" {
			takeOversByDomain[dom] = dt.GetTakesOver()
		}
	}
	if len(takeOversByDomain) == 0 && len(m.GetTakesOver()) > 0 {
		takeOversByDomain[anchorDomain] = m.GetTakesOver()
	}

	var edits []*dockwellv1.Edit
	var notes []revision.Note

	switch m.GetAction() {
	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START:
		curPub := anchorRoute.spec.GetPublish()
		fromProvider := curPub.GetProvider()
		toProvider := strings.TrimSpace(m.GetDnsProvider())
		if toProvider == "" {
			return nil, authapi.Invalid(errors.New("pick the destination DNS provider to move to"))
		}
		if toProvider == fromProvider {
			return nil, authapi.Invalid(fmt.Errorf("%s is already published through %s. Pick a different DNS provider", anchorDomain, toProvider))
		}
		dstSaved, err := h.DNS.Named(ctx, toProvider)
		if err != nil {
			return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s isn't connected", toProvider))
		}
		fromZones := h.providerZones(ctx, fromProvider)
		zone := strings.ToLower(strings.TrimSpace(longestCoveringZone(fromZones, anchorDomain)))
		if zone == "" {
			zone = strings.ToLower(strings.TrimSpace(longestCoveringZone(dstSaved.Spec.GetZones(), anchorDomain)))
		}
		if zone == "" {
			return nil, authapi.Invalid(fmt.Errorf("%s is in none of %s's zones", anchorDomain, toProvider))
		}
		if existing, err := h.Cloudflare.ActiveBatchForZone(ctx, fromProvider, zone); err != nil {
			return nil, err
		} else if existing != nil {
			_, toLabel := h.moveProviderLabels(ctx, fromProvider, existing.ToProvider)
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s already has a zone move in progress to %s. Add domains to that move, or finish or cancel it first", zone, toLabel))
		}

		// Y1, X8, d2: classify every route and shared wildcard certificate in
		// the source zone through the shared classifiers.
		startHold := h.classifyZoneHold(ctx, publish.ZoneHoldQuery{
			Zone:           zone,
			FromProvider:   fromProvider,
			ToProvider:     toProvider,
			FromZones:      fromZones,
			AnchorRouteIDs: []string{anchorRoute.res.ID},
		}, allRoutes)
		startCertHold := h.classifyZoneCertHold(ctx, publish.ZoneCertificateHoldQuery{
			Zone:           zone,
			FromProvider:   fromProvider,
			ToProvider:     toProvider,
			FromZones:      fromZones,
			AnchorRouteIDs: []string{anchorRoute.res.ID},
		})
		if startHold.RecordsUnreadable || startCertHold.Unreadable {
			if !startHold.RecordsUnreadable && startCertHold.Unreadable {
				return nil, connect.NewError(connect.CodeUnavailable,
					errors.New(startCertHold.UnreadableMessage(zone, "starting the move", callerIsInstallAdmin(ctx))))
			}
			return nil, connect.NewError(connect.CodeUnavailable,
				fmt.Errorf("couldn't read DNS receipts for %s to verify the zone before starting the move. Check the control plane logs and try again", zone))
		}
		if len(startCertHold.BlockedMultiZone) > 0 {
			c := startCertHold.BlockedMultiZone[0]
			if vis, _ := visibleCertDomains(ctx, c, zone, allRoutes); vis {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("shared certificate %s covers names outside %s as well, so it can't move with %s alone. Split %s's names into their own certificate before moving %s", c.Name, zone, zone, zone, zone))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("a shared certificate in %s covers names outside %s as well, so it can't move with %s alone. Ask an install admin to split %s's names into their own certificate first", zone, zone, zone, zone))
		}
		if len(startHold.BlockedOtherConn) > 0 {
			zr := startHold.BlockedOtherConn[0]
			if callerCanViewProject(ctx, zr.ProjectID) {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("%s publishes through %s, another connection to %s, so switching %s's nameservers would take it offline. Publish %s through %s before moving the zone", zr.Domain, zr.Provider, zone, zone, zr.Domain, fromProvider))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("another domain in %s publishes through a different connection to the same zone, so switching %s's nameservers would take it offline. Ask an install admin to publish it through %s first", zone, zone, fromProvider))
		}
		if len(startHold.BlockedTunnel) > 0 {
			zr := startHold.BlockedTunnel[0]
			if callerCanViewProject(ctx, zr.ProjectID) {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("%s uses a Cloudflare tunnel in %s, so switching %s's nameservers would take it offline. Move %s off the tunnel before moving the zone", zr.Domain, zone, zone, zr.Domain))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("another domain in %s uses a Cloudflare tunnel, so switching %s's nameservers would take it offline. Ask an install admin to move it off the tunnel first", zone, zone))
		}
		if len(startHold.BlockedCloudEntry) > 0 {
			zr := startHold.BlockedCloudEntry[0]
			if zr.CloudEntryCleanup {
				if callerCanViewProject(ctx, zr.ProjectID) {
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("%s has a Hetzner Cloud entry that needs cleanup in %s, so it can't move with the zone yet. Review its removal in Traffic path before moving the zone", zr.Domain, zone))
				}
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("another domain in %s has a Hetzner Cloud entry that needs cleanup, so it can't move with the zone yet. Ask an install admin to review its removal first", zone))
			}
			if callerCanViewProject(ctx, zr.ProjectID) {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("%s has a Hetzner Cloud entry change in progress in %s, so it can't move with the zone yet. Wait for the Hetzner Cloud entry change to finish before moving the zone", zr.Domain, zone))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("another domain in %s has a Hetzner Cloud entry change in progress, so it can't move with the zone yet. Wait for the Hetzner Cloud entry change to finish first", zone))
		}
		var members []zoneRoute
		for i := range startHold.StandaloneMoves {
			cand := startHold.StandaloneMoves[i]
			if cand.MoveProvider != toProvider {
				if callerCanViewProject(ctx, cand.ProjectID) {
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("%s already has a DNS provider move in progress to %s. Finish or cancel that move before moving %s", cand.Domain, cand.MoveProvider, zone))
				}
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("another domain in %s already has a DNS provider move in progress to a different provider. Finish or cancel that move first", zone))
			}
			if zr, ok := routeByDomain[cand.Domain]; ok {
				members = append(members, zr)
			}
		}
		for i := range startHold.Unjoined {
			cand := startHold.Unjoined[i]
			// Check for pending cleanup (finishing/cancelling/releasing) on a prior move.
			if view, verr := h.Cloudflare.MoveStatus(ctx, cand.Domain, false, false); verr == nil && view != nil {
				if callerCanViewProject(ctx, cand.ProjectID) {
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("%s %s. Finish or cancel it before moving %s", cand.Domain, movePhaseWords(view.Move.Phase), zone))
				}
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("another domain in %s still has an unfinished DNS move. Finish or cancel it first", zone))
			}
			if zr, ok := routeByDomain[cand.Domain]; ok {
				members = append(members, zr)
			}
		}
		slices.SortFunc(members, func(a, b zoneRoute) int {
			return strings.Compare(a.domain, b.domain)
		})
		if len(members) == 0 {
			return nil, authapi.Invalid(fmt.Errorf("there are no managed domains in %s to move", zone))
		}
		if err := h.checkBatchPermissions(ctx, zone, members, len(startCertHold.Moving) > 0, fmt.Sprintf("moving %s includes a shared certificate, which only an install admin can move", zone)); err != nil {
			return nil, err
		}
		for i := range startCertHold.Moving {
			c := startCertHold.Moving[i]
			if out := certificate.Outside(c.Spec.GetDomains(), dstSaved.Spec.GetZones()); out != "" {
				return nil, authapi.Invalid(fmt.Errorf("shared certificate %s names %s, which is in none of %s's zones", c.Name, out, toProvider))
			}
		}
		for i := range members {
			zr := members[i]
			if !dnsprovider.Serves(dstSaved.Spec, zr.projectID) {
				return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s doesn't serve %s's project", toProvider, zr.domain))
			}
			if !slices.ContainsFunc(dstSaved.Spec.GetZones(), func(z string) bool { return dnsprovider.Covers(z, zr.domain) }) {
				return nil, authapi.Invalid(fmt.Errorf("%s is in none of %s's zones", zr.domain, toProvider))
			}
		}
		if err := h.loadZoneRoutePlacements(ctx, members); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("couldn't read route placements for this zone"))
		}

		reqWay := m.GetWay()
		if reqWay != resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED && !isDirectMoveWay(reqWay) {
			return nil, authapi.Invalid(errors.New("a DNS provider move publishes the destination with the server's own HTTPS or Cloudflare's proxy"))
		}
		batchID := id.New("dmb")
		fromLabel, toLabel := h.moveProviderLabels(ctx, fromProvider, toProvider)
		firstWay := resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
		for i := range members {
			zr := members[i]
			next := proto.CloneOf(zr.br.spec)
			if existingMove := next.Publish.GetMove(); existingMove != nil {
				// Adopt an already-running standalone move to the same destination.
				existingMove.BatchId = batchID
				if i == 0 {
					firstWay = existingMove.GetWay()
				}
			} else {
				toWay := reqWay
				if toWay == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
					toWay = resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
					if next.Publish.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY && dstSaved.Spec.GetProvider() == dnsprovider.Cloudflare {
						toWay = resourcev1.RouteWay_ROUTE_WAY_PROXY
					}
				}
				if i == 0 {
					firstWay = toWay
				}
				next.Publish.Move = &resourcev1.RouteDnsMove{
					Provider:  toProvider,
					Way:       toWay,
					TakesOver: takeOversByDomain[zr.domain],
					BatchId:   batchID,
				}
			}
			next.Publish.ReleasePrevious = false
			next.Publish.ReleaseMove = false
			edits = append(edits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: zr.br.res.Scope, Name: zr.br.res.Name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
				Servers:  zr.br.placed,
			})
		}
		// Z2: anchor one note per member route so changes.Narrow never leaks
		// another project's domain name to a single-project reader.
		startInfo, _ := h.Cloudflare.CheckMoveStart(ctx, anchor.projectID, anchorDomain, fromProvider, toProvider, firstWay)
		toZone := zone
		fromZone := zone
		dnssecActive := false
		if startInfo != nil {
			toZone = cmp.Or(startInfo.ToZone, zone)
			fromZone = cmp.Or(startInfo.FromZone, zone)
			dnssecActive = startInfo.DNSSECActive
		}
		for i := range members {
			zr := members[i]
			ref := routeRefOf(zr)
			notes = append(notes, revision.Note{
				Reason:  "dns_move_start",
				Ref:     ref,
				Names:   []string{zr.domain, fromLabel, toLabel, toZone},
				Message: fmt.Sprintf("Writes matching records for %s at %s while keeping %s live. Once destination records are live and DNSSEC checks pass, Traffic path will show %s's nameservers for %s to enter at your registrar", zr.domain, toLabel, fromLabel, toLabel, toZone),
			})
			if dnssecActive {
				notes = append(notes, revision.Note{
					Reason:  "dns_move_dnssec",
					Ref:     ref,
					Names:   []string{zr.domain, fromZone, fromLabel},
					Message: fmt.Sprintf("%s is signed with DNSSEC at %s. Remove the DS record at your registrar before turning off DNSSEC and changing nameservers", fromZone, fromLabel),
				})
			}
		}
		// d2: anchor shared certificate notes on each certificate's own
		// org-level ref so changes.Narrow strips them for non-admin readers.
		for i := range startCertHold.Moving {
			c := startCertHold.Moving[i]
			doms := strings.Join(c.Spec.GetDomains(), ", ")
			notes = append(notes, revision.Note{
				Reason:  "dns_move_wildcard_start",
				Ref:     resource.Ref{Kind: certificate.Kind, Scope: c.Scope, Name: c.Name},
				Names:   []string{c.Name, doms, fromLabel, toLabel, toZone},
				Message: fmt.Sprintf("Shared certificate %s (%s) moves with %s: renewals hand off to %s once public DNS agrees, and Finish switches the certificate to %s", c.Name, doms, toZone, toLabel, toLabel),
			})
		}
		if summary == "" {
			if len(members) == 1 {
				summary = fmt.Sprintf("Start moving %s (1 domain) DNS from %s to %s", zone, fromLabel, toLabel)
			} else {
				summary = fmt.Sprintf("Start moving %s (%d domains) DNS from %s to %s", zone, len(members), fromLabel, toLabel)
			}
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH:
		curPub := anchorRoute.spec.GetPublish()
		fromProvider := curPub.GetProvider()
		var bv *publish.BatchView
		var err error
		if m.GetBatchId() != "" {
			bv, err = h.Cloudflare.BatchViewByID(ctx, m.GetBatchId())
		} else {
			fromZones := h.providerZones(ctx, fromProvider)
			zone := strings.ToLower(strings.TrimSpace(longestCoveringZone(fromZones, anchorDomain)))
			if b, berr := h.Cloudflare.ActiveBatchForZone(ctx, fromProvider, zone); berr != nil {
				return nil, berr
			} else if b != nil {
				bv, err = h.Cloudflare.BatchViewByID(ctx, b.ID)
			}
		}
		if err != nil {
			return nil, err
		}
		if bv == nil {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: anchorDomain},
				Message: "there is no active zone move batch to join",
			})
		}
		// Z8: refuse joining a batch that is already cancelling, finishing or releasing.
		if isTerminatingBatchPhase(bv.Phase) {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s's zone move is already %s, so new domains can't join it", bv.Batch.Zone, terminatingBatchWords(bv.Phase)))
		}
		inBatch := map[string]bool{}
		memberRouteIDs := make([]string, 0, len(bv.Members))
		for i := range bv.Members {
			inBatch[bv.Members[i].Move.Domain] = true
			if bv.Members[i].Move.RouteID != "" {
				memberRouteIDs = append(memberRouteIDs, bv.Members[i].Move.RouteID)
			}
		}
		fromZones := h.providerZones(ctx, bv.Batch.FromProvider)
		dstSaved, err := h.DNS.Named(ctx, bv.Batch.ToProvider)
		if err != nil {
			return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s isn't connected", bv.Batch.ToProvider))
		}
		// Z6, X8: drive JOIN selection from the shared classifier's Unjoined set,
		// taking every unjoined domain the caller can act on.
		joinHold := h.classifyZoneHold(ctx, publish.ZoneHoldQuery{
			Zone:             bv.Batch.Zone,
			FromProvider:     bv.Batch.FromProvider,
			FromProviderKind: bv.Batch.FromProviderKind,
			FromZoneID:       bv.Batch.FromZoneID,
			ToProvider:       bv.Batch.ToProvider,
			FromZones:        fromZones,
			Excluded:         inBatch,
			AnchorRouteIDs:   memberRouteIDs,
		}, allRoutes)
		var joining []zoneRoute
		inaccessible := 0
		for i := range joinHold.Unjoined {
			cand := joinHold.Unjoined[i]
			if !callerCanActOnProject(ctx, cand.ProjectID) {
				inaccessible++
				continue
			}
			if zr, ok := routeByDomain[cand.Domain]; ok {
				joining = append(joining, zr)
			}
		}
		if len(joining) == 0 {
			if inaccessible > 0 {
				return nil, connect.NewError(connect.CodePermissionDenied,
					fmt.Errorf("the remaining domains in %s belong to projects you don't have access to. Ask an install admin, or someone with access to those projects, to add them", bv.Batch.Zone))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("every managed domain in %s is already part of this move", bv.Batch.Zone))
		}
		for i := range joining {
			zr := joining[i]
			if !dnsprovider.Serves(dstSaved.Spec, zr.projectID) {
				return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s doesn't serve %s's project", bv.Batch.ToProvider, zr.domain))
			}
		}
		if err := h.loadZoneRoutePlacements(ctx, joining); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("couldn't read route placements for this zone"))
		}
		fromLabel, toLabel := h.moveProviderLabels(ctx, bv.Batch.FromProvider, bv.Batch.ToProvider)
		reqWay := m.GetWay()
		for i := range joining {
			zr := joining[i]
			next := proto.CloneOf(zr.br.spec)
			toWay := reqWay
			if toWay == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
				toWay = resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
				if next.Publish.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY && dstSaved.Spec.GetProvider() == dnsprovider.Cloudflare {
					toWay = resourcev1.RouteWay_ROUTE_WAY_PROXY
				}
			}
			next.Publish.Move = &resourcev1.RouteDnsMove{
				Provider:  bv.Batch.ToProvider,
				Way:       toWay,
				TakesOver: takeOversByDomain[zr.domain],
				BatchId:   bv.Batch.ID,
			}
			next.Publish.ReleasePrevious = false
			next.Publish.ReleaseMove = false
			edits = append(edits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: zr.br.res.Scope, Name: zr.br.res.Name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
				Servers:  zr.br.placed,
			})
			// Z2: per-member note anchored on this member's route.
			notes = append(notes, revision.Note{
				Reason:  "dns_move_start",
				Ref:     routeRefOf(zr),
				Names:   []string{zr.domain, fromLabel, toLabel, bv.Batch.Zone},
				Message: fmt.Sprintf("Writes matching records for %s at %s while keeping %s live as part of %s's zone move", zr.domain, toLabel, fromLabel, bv.Batch.Zone),
			})
		}
		// Z2 & Z12: keep summary to zone + count so no cross-project domain names leak.
		if summary == "" {
			if len(joining) == 1 {
				summary = fmt.Sprintf("Add 1 domain to %s DNS move to %s", bv.Batch.Zone, toLabel)
			} else {
				summary = fmt.Sprintf("Add %d domains to %s DNS move to %s", len(joining), bv.Batch.Zone, toLabel)
			}
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH:
		bv, err := h.resolveBatchForAction(ctx, anchorDomain, m.GetBatchId())
		if err != nil {
			return nil, err
		}
		if bv == nil || len(bv.Members) == 0 {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: anchorDomain},
				Message: anchorDomain + " has no active zone move to finish",
			})
		}
		var members []zoneRoute
		memberRouteIDs := make([]string, 0, len(bv.Members))
		for i := range bv.Members {
			dom := bv.Members[i].Move.Domain
			if bv.Members[i].Move.RouteID != "" {
				memberRouteIDs = append(memberRouteIDs, bv.Members[i].Move.RouteID)
			}
			zr, ok := routeByDomain[dom]
			if !ok {
				continue
			}
			members = append(members, zr)
		}
		if len(members) == 0 {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: anchorDomain},
				Message: bv.Batch.Zone + " has no active routes left to finish",
			})
		}
		finishCertHold := h.classifyZoneCertHold(ctx, publish.ZoneCertificateHoldQuery{
			Zone:             bv.Batch.Zone,
			FromProvider:     bv.Batch.FromProvider,
			FromProviderKind: bv.Batch.FromProviderKind,
			FromZoneID:       bv.Batch.FromZoneID,
			ToProvider:       bv.Batch.ToProvider,
			FromZones:        h.providerZones(ctx, bv.Batch.FromProvider),
			AnchorRouteIDs:   memberRouteIDs,
		})
		if finishCertHold.Unreadable {
			return nil, connect.NewError(connect.CodeUnavailable,
				errors.New(finishCertHold.UnreadableMessage(bv.Batch.Zone, "finishing", callerIsInstallAdmin(ctx))))
		}
		if len(finishCertHold.BlockedMultiZone) > 0 {
			c := finishCertHold.BlockedMultiZone[0]
			if vis, _ := visibleCertDomains(ctx, c, bv.Batch.Zone, allRoutes); vis {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("shared certificate %s covers names outside %s as well, so it can't finish with %s alone. Split %s's names into their own certificate first", c.Name, bv.Batch.Zone, bv.Batch.Zone, bv.Batch.Zone))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("a shared certificate in %s covers names outside %s as well, so it can't finish with %s alone. Ask an install admin to split %s's names into their own certificate first", bv.Batch.Zone, bv.Batch.Zone, bv.Batch.Zone, bv.Batch.Zone))
		}
		adminMsg := "an install admin can finish a zone move without contacting the old DNS provider"
		if !m.GetReleaseWithoutDelete() && len(finishCertHold.Moving) > 0 {
			adminMsg = fmt.Sprintf("finishing %s updates a shared certificate, which only an install admin can do", bv.Batch.Zone)
		}
		if err := h.checkBatchPermissions(ctx, bv.Batch.Zone, members, m.GetReleaseWithoutDelete() || len(finishCertHold.Moving) > 0, adminMsg); err != nil {
			return nil, err
		}
		if err := h.loadZoneRoutePlacements(ctx, members); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("couldn't read route placements for this zone"))
		}
		fromLabel, toLabel := h.moveProviderLabels(ctx, bv.Batch.FromProvider, bv.Batch.ToProvider)
		for i := range members {
			zr := members[i]
			curPub := zr.br.spec.GetPublish()
			mv := curPub.GetMove()
			retrying := mv == nil
			toWay := curPub.GetWay()
			var takesOver []*resourcev1.TakeOver
			if mv != nil {
				toWay = mv.GetWay()
				takesOver = mv.GetTakesOver()
			} else {
				takesOver = curPub.GetTakesOver()
			}
			next := proto.CloneOf(zr.br.spec)
			next.Publish = &resourcev1.RoutePublish{
				Provider:        bv.Batch.ToProvider,
				Way:             toWay,
				TakesOver:       takesOver,
				ReleasePrevious: m.GetReleaseWithoutDelete(),
				FinishDnsMove:   retrying,
			}
			edits = append(edits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: zr.br.res.Scope, Name: zr.br.res.Name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
				Servers:  zr.br.placed,
			})
			ref := routeRefOf(zr)
			if m.GetReleaseWithoutDelete() {
				notes = append(notes, revision.Note{
					Reason:  "dns_move_finish_release",
					Ref:     ref,
					Names:   []string{zr.domain, fromLabel, toLabel},
					Message: fmt.Sprintf("Switches %s to %s and lets go of the old records at %s without contacting %s", zr.domain, toLabel, fromLabel, fromLabel),
				})
			} else {
				notes = append(notes, revision.Note{
					Reason:  "dns_move_finish",
					Ref:     ref,
					Names:   []string{zr.domain, fromLabel, toLabel},
					Message: fmt.Sprintf("Switches %s to %s and removes Dockwell's old records at %s", zr.domain, toLabel, fromLabel),
				})
			}
		}
		// d2: switch every moving shared wildcard certificate to to_provider in
		// the same Finish revision so from_provider has no lingering references.
		for i := range finishCertHold.Moving {
			c := finishCertHold.Moving[i]
			if c.Spec.GetDnsProvider() == bv.Batch.ToProvider {
				continue
			}
			nextCert := proto.CloneOf(c.Spec)
			nextCert.DnsProvider = bv.Batch.ToProvider
			edits = append(edits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Scope: c.Scope, Name: c.Name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: nextCert}},
			})
			doms := strings.Join(c.Spec.GetDomains(), ", ")
			certFromLabel, _ := h.moveProviderLabels(ctx, c.Spec.GetDnsProvider(), bv.Batch.ToProvider)
			notes = append(notes, revision.Note{
				Reason:  "dns_move_wildcard_finish",
				Ref:     resource.Ref{Kind: certificate.Kind, Scope: c.Scope, Name: c.Name},
				Names:   []string{c.Name, doms, certFromLabel, toLabel},
				Message: fmt.Sprintf("Switches shared certificate %s (%s) to renew through %s instead of %s", c.Name, doms, toLabel, certFromLabel),
			})
		}
		if summary == "" {
			if m.GetReleaseWithoutDelete() {
				if len(members) == 1 {
					summary = fmt.Sprintf("Finish moving %s (1 domain) DNS to %s and release old records", bv.Batch.Zone, toLabel)
				} else {
					summary = fmt.Sprintf("Finish moving %s (%d domains) DNS to %s and release old records", bv.Batch.Zone, len(members), toLabel)
				}
			} else {
				if len(members) == 1 {
					summary = fmt.Sprintf("Finish moving %s (1 domain) DNS to %s", bv.Batch.Zone, toLabel)
				} else {
					summary = fmt.Sprintf("Finish moving %s (%d domains) DNS to %s", bv.Batch.Zone, len(members), toLabel)
				}
			}
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL:
		bv, err := h.resolveBatchForAction(ctx, anchorDomain, m.GetBatchId())
		if err != nil {
			return nil, err
		}
		if bv == nil || len(bv.Members) == 0 {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: anchorDomain, Cancel: true},
				Message: anchorDomain + " has no active zone move to cancel",
			})
		}
		var members []zoneRoute
		memberRouteIDs := make([]string, 0, len(bv.Members))
		for i := range bv.Members {
			dom := bv.Members[i].Move.Domain
			if bv.Members[i].Move.RouteID != "" {
				memberRouteIDs = append(memberRouteIDs, bv.Members[i].Move.RouteID)
			}
			zr, ok := routeByDomain[dom]
			if !ok {
				continue
			}
			members = append(members, zr)
		}
		if len(members) == 0 {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: anchorDomain, Cancel: true},
				Message: bv.Batch.Zone + " has no active routes left to cancel",
			})
		}
		cancelCertHold := h.classifyZoneCertHold(ctx, publish.ZoneCertificateHoldQuery{
			Zone:             bv.Batch.Zone,
			FromProvider:     bv.Batch.FromProvider,
			FromProviderKind: bv.Batch.FromProviderKind,
			FromZoneID:       bv.Batch.FromZoneID,
			ToProvider:       bv.Batch.ToProvider,
			FromZones:        h.providerZones(ctx, bv.Batch.FromProvider),
			AnchorRouteIDs:   memberRouteIDs,
		})
		if !m.GetReleaseWithoutDelete() && cancelCertHold.Unreadable {
			return nil, connect.NewError(connect.CodeUnavailable,
				errors.New(cancelCertHold.UnreadableMessage(bv.Batch.Zone, "cancelling the move", callerIsInstallAdmin(ctx))))
		}
		cancelAdminMsg := "an install admin can cancel a zone move without contacting the destination DNS provider"
		if !m.GetReleaseWithoutDelete() && (len(cancelCertHold.Moving) > 0 || len(cancelCertHold.BlockedMultiZone) > 0) {
			cancelAdminMsg = fmt.Sprintf("cancelling %s's zone move affects a shared certificate, which only an install admin can do", bv.Batch.Zone)
		}
		if err := h.checkBatchPermissions(ctx, bv.Batch.Zone, members, m.GetReleaseWithoutDelete() || len(cancelCertHold.Moving) > 0 || len(cancelCertHold.BlockedMultiZone) > 0, cancelAdminMsg); err != nil {
			return nil, err
		}
		if err := h.loadZoneRoutePlacements(ctx, members); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("couldn't read route placements for this zone"))
		}
		fromLabel, toLabel := h.moveProviderLabels(ctx, bv.Batch.FromProvider, bv.Batch.ToProvider)
		for i := range members {
			zr := members[i]
			curPub := zr.br.spec.GetPublish()
			retrying := curPub.GetMove() == nil
			next := proto.CloneOf(zr.br.spec)
			next.Publish.CancelDnsMove = retrying
			next.Publish.Move = nil
			next.Publish.ReleasePrevious = false
			next.Publish.ReleaseMove = m.GetReleaseWithoutDelete()
			edits = append(edits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: zr.br.res.Scope, Name: zr.br.res.Name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
				Servers:  zr.br.placed,
			})
			ref := routeRefOf(zr)
			if m.GetReleaseWithoutDelete() {
				notes = append(notes, revision.Note{
					Reason:  "dns_move_cancel_release",
					Ref:     ref,
					Names:   []string{zr.domain, fromLabel, toLabel},
					Message: fmt.Sprintf("Keeps %s serving through %s and lets go of the new records at %s without contacting %s", zr.domain, fromLabel, toLabel, toLabel),
				})
			} else {
				notes = append(notes, revision.Note{
					Reason:  "dns_move_cancel",
					Ref:     ref,
					Names:   []string{zr.domain, fromLabel, toLabel},
					Message: fmt.Sprintf("Removes Dockwell's records for %s at %s and keeps %s serving", zr.domain, toLabel, fromLabel),
				})
			}
		}
		for i := range cancelCertHold.Moving {
			c := cancelCertHold.Moving[i]
			doms := strings.Join(c.Spec.GetDomains(), ", ")
			certFromLabel, _ := h.moveProviderLabels(ctx, c.Spec.GetDnsProvider(), bv.Batch.ToProvider)
			notes = append(notes, revision.Note{
				Reason:  "dns_move_wildcard_cancel",
				Ref:     resource.Ref{Kind: certificate.Kind, Scope: c.Scope, Name: c.Name},
				Names:   []string{c.Name, doms, certFromLabel},
				Message: fmt.Sprintf("Keeps shared certificate %s (%s) renewing through %s", c.Name, doms, certFromLabel),
			})
		}
		if summary == "" {
			if m.GetReleaseWithoutDelete() {
				if len(members) == 1 {
					summary = fmt.Sprintf("Cancel moving %s (1 domain) DNS to %s and release new records", bv.Batch.Zone, toLabel)
				} else {
					summary = fmt.Sprintf("Cancel moving %s (%d domains) DNS to %s and release new records", bv.Batch.Zone, len(members), toLabel)
				}
			} else {
				if len(members) == 1 {
					summary = fmt.Sprintf("Cancel moving %s (1 domain) DNS to %s", bv.Batch.Zone, toLabel)
				} else {
					summary = fmt.Sprintf("Cancel moving %s (%d domains) DNS to %s", bv.Batch.Zone, len(members), toLabel)
				}
			}
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_DISABLE_DNSSEC:
		if !callerIsInstallAdmin(ctx) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("an install admin can turn off DNSSEC for this zone"))
		}
		bv, err := h.resolveBatchForAction(ctx, anchorDomain, m.GetBatchId())
		if err != nil {
			return nil, err
		}
		if bv == nil || len(bv.Members) == 0 {
			return nil, authapi.Invalid(errors.New("this zone has no active DNS move"))
		}
		var target []zoneRoute
		for i := range bv.Members {
			if zr, ok := routeByDomain[bv.Members[i].Move.Domain]; ok && zr.br.spec.GetPublish().GetMove() != nil {
				target = []zoneRoute{zr}
				break
			}
		}
		if len(target) == 0 {
			return nil, authapi.Invalid(errors.New("this zone has no active DNS move"))
		}
		if err := h.loadZoneRoutePlacements(ctx, target); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("couldn't read route placements for this zone"))
		}
		next := proto.CloneOf(target[0].br.spec)
		next.Publish.DisableMoveDnssec = true
		edits = append(edits, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: target[0].br.res.Scope, Name: target[0].br.res.Name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
			Servers:  target[0].br.placed,
		})
		if summary == "" {
			summary = fmt.Sprintf("Turn off DNSSEC before moving %s DNS", bv.Batch.Zone)
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE:
		if !callerIsInstallAdmin(ctx) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("an install admin can release DNS management"))
		}
		bv, err := h.resolveBatchForAction(ctx, anchorDomain, m.GetBatchId())
		if err != nil {
			return nil, err
		}
		if bv == nil || len(bv.Members) == 0 {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: anchorDomain},
				Message: anchorDomain + " has no active zone move to release",
			})
		}
		var members []zoneRoute
		memberRouteIDs := make([]string, 0, len(bv.Members))
		for i := range bv.Members {
			if bv.Members[i].Move.RouteID != "" {
				memberRouteIDs = append(memberRouteIDs, bv.Members[i].Move.RouteID)
			}
			if zr, ok := routeByDomain[bv.Members[i].Move.Domain]; ok {
				members = append(members, zr)
			}
		}
		if err := h.loadZoneRoutePlacements(ctx, members); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("couldn't read route placements for this zone"))
		}
		releaseCertHold := h.classifyZoneCertHold(ctx, publish.ZoneCertificateHoldQuery{
			Zone:             bv.Batch.Zone,
			FromProvider:     bv.Batch.FromProvider,
			FromProviderKind: bv.Batch.FromProviderKind,
			FromZoneID:       bv.Batch.FromZoneID,
			ToProvider:       bv.Batch.ToProvider,
			FromZones:        h.providerZones(ctx, bv.Batch.FromProvider),
			AnchorRouteIDs:   memberRouteIDs,
		})
		memberMoves := make([]store.DNSProviderMove, 0, len(bv.Members))
		for i := range bv.Members {
			memberMoves = append(memberMoves, bv.Members[i].Move)
		}
		for i := range members {
			zr := members[i]
			curPub := zr.br.spec.GetPublish()
			next := proto.CloneOf(zr.br.spec)
			next.Publish = &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true}
			if next.GetTls() == "" && next.GetFleet() != nil {
				provider, zoneID, err := h.Cloudflare.ReleaseCertificateProvider(ctx, zr.projectID, zr.domain, curPub)
				if err != nil {
					return nil, h.Changes.Error(ctx, err)
				}
				next.Publish.CertificateDnsProvider, next.Publish.CertificateDnsZoneId = provider, zoneID
			}
			edits = append(edits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: zr.br.res.Scope, Name: zr.br.res.Name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
				Servers:  zr.br.placed,
			})
		}
		// W3: whole-zone Release only updates shared certificates when public
		// delegation has confirmed the destination (or Finish already started),
		// matching route pins and the apply-time X2 check.
		switchedToDest := publish.BatchDelegationConfirmedDestination(memberMoves) || bv.Phase == store.DNSMoveFinishing
		if switchedToDest && len(releaseCertHold.Moving) > 0 {
			_, toLabel := h.moveProviderLabels(ctx, bv.Batch.FromProvider, bv.Batch.ToProvider)
			for i := range releaseCertHold.Moving {
				c := releaseCertHold.Moving[i]
				if c.Spec.GetDnsProvider() == bv.Batch.ToProvider {
					continue
				}
				nextCert := proto.CloneOf(c.Spec)
				nextCert.DnsProvider = bv.Batch.ToProvider
				edits = append(edits, &dockwellv1.Edit{
					Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Scope: c.Scope, Name: c.Name},
					Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: nextCert}},
				})
				doms := strings.Join(c.Spec.GetDomains(), ", ")
				certFromLabel, _ := h.moveProviderLabels(ctx, c.Spec.GetDnsProvider(), bv.Batch.ToProvider)
				notes = append(notes, revision.Note{
					Reason:  "dns_move_wildcard_finish",
					Ref:     resource.Ref{Kind: certificate.Kind, Scope: c.Scope, Name: c.Name},
					Names:   []string{c.Name, doms, certFromLabel, toLabel},
					Message: fmt.Sprintf("Switches shared certificate %s (%s) to renew through %s instead of %s", c.Name, doms, toLabel, certFromLabel),
				})
			}
		}
		if summary == "" {
			if len(members) == 1 {
				summary = fmt.Sprintf("Release DNS management for %s (1 domain)", bv.Batch.Zone)
			} else {
				summary = fmt.Sprintf("Release DNS management for %s (%d domains)", bv.Batch.Zone, len(members))
			}
		}

	default:
		return nil, authapi.Invalid(errors.New("say whether to start, join, cancel, finish, disable DNSSEC or release the zone DNS move"))
	}

	c, err := h.Changes.Propose(ctx, summary, edits, nil, changes.Also{Notes: notes})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanDnsProviderMoveResponse{Change: c}), nil
}
