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
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

type zoneRoute struct {
	domain    string
	projectID string
	envID     string
	protected bool
	br        boundRoute
	oneServer bool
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
		z = strings.ToLower(strings.TrimSpace(z))
		if z == "" || !dnsprovider.Covers(z, domain) {
			continue
		}
		if len(z) > len(best) {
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

// allPublishedRoutes loads the publishing route of every domain across all
// projects so zone-batch membership checks never miss a domain in another
// project (ADR 0138, section 8, part c). Callers must filter output by
// callerCanViewProject before disclosing domain names.
func (h *Handler) allPublishedRoutes(ctx context.Context) ([]zoneRoute, error) {
	var out []zoneRoute
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		type envMeta struct {
			projectID string
			protected bool
		}
		envs := map[string]envMeta{}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				envs[e.ID] = envMeta{projectID: p.ID, protected: e.Protected}
			}
		}
		stored, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		byDomain := map[string]*zoneRoute{}
		for i := range stored {
			r := stored[i]
			if r.Spec == nil {
				continue
			}
			plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			spec, err := h.kinds.Decode(route.Kind, plain)
			if err != nil {
				return err
			}
			rt := spec.(*resourcev1.Route)
			if rt.GetPublish() == nil {
				continue
			}
			dom := strings.ToLower(strings.TrimSpace(rt.GetDomain()))
			if dom == "" {
				continue
			}
			em := envs[r.Scope]
			cur := byDomain[dom]
			// Prefer the fleet publishing route if somehow multiple routes carry Publish.
			if cur == nil || (rt.GetFleet() != nil && cur.br.spec.GetFleet() == nil) {
				placed, err := tx.Placement(ctx, r.ID, r.Revision)
				if err != nil {
					return err
				}
				byDomain[dom] = &zoneRoute{
					domain:    dom,
					projectID: em.projectID,
					envID:     r.Scope,
					protected: em.protected,
					br:        boundRoute{res: r, spec: rt, placed: placed},
					oneServer: rt.GetFleet() == nil,
				}
			}
		}
		out = make([]zoneRoute, 0, len(byDomain))
		for _, zr := range byDomain {
			out = append(out, *zr)
		}
		slices.SortFunc(out, func(a, b zoneRoute) int {
			return strings.Compare(a.domain, b.domain)
		})
		return nil
	})
	return out, err
}

func isDirectMoveWay(w resourcev1.RouteWay) bool {
	return w == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS || w == resourcev1.RouteWay_ROUTE_WAY_PROXY
}

func isTunnelWay(w resourcev1.RouteWay) bool {
	return w == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL || w == resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL
}

func routeInZone(fromZones []string, targetZone, domain string) bool {
	if len(fromZones) > 0 {
		return longestCoveringZone(fromZones, domain) == targetZone
	}
	return dnsprovider.Covers(targetZone, domain)
}

// zoneBatchPreview computes GetTrafficPathResponse.zone_batch_preview before a
// move starts on domain (or when an active batch exists in its zone to join).
func (h *Handler) zoneBatchPreview(ctx context.Context, domain string, pub *resourcev1.RoutePublish, entryZone string) (*dockwellv1.DnsZoneBatchPreview, error) {
	if h.Cloudflare == nil || h.DNS == nil || pub == nil || pub.GetMove() != nil || !isDirectMoveWay(pub.GetWay()) {
		return nil, nil
	}
	fromProvider := pub.GetProvider()
	fromZones := h.providerZones(ctx, fromProvider)
	zone := strings.ToLower(strings.TrimSpace(cmp.Or(longestCoveringZone(fromZones, domain), entryZone)))
	if zone == "" {
		return nil, nil
	}
	allRoutes, err := h.allPublishedRoutes(ctx)
	if err != nil {
		return nil, err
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
			inBatch := map[string]bool{}
			canAct := true
			routeByDomain := map[string]zoneRoute{}
			for i := range allRoutes {
				routeByDomain[allRoutes[i].domain] = allRoutes[i]
			}
			for i := range bv.Members {
				dom := bv.Members[i].Move.Move.Domain
				inBatch[dom] = true
				if zr, ok := routeByDomain[dom]; ok && !callerCanActOnProject(ctx, zr.projectID) {
					canAct = false
				}
			}
			var visible []string
			var hidden int32
			for i := range allRoutes {
				zr := allRoutes[i]
				p := zr.br.spec.GetPublish()
				if p.GetProvider() != fromProvider || p.GetMove() != nil || !isDirectMoveWay(p.GetWay()) || inBatch[zr.domain] {
					continue
				}
				if !routeInZone(fromZones, zone, zr.domain) {
					continue
				}
				if !callerCanActOnProject(ctx, zr.projectID) {
					canAct = false
				}
				if callerCanViewProject(ctx, zr.projectID) {
					visible = append(visible, zr.domain)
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
				CanAct:               canAct,
				ActiveBatchId:        activeBatch.ID,
				ActiveToProvider:     activeBatch.ToProvider,
				ActiveToProviderKind: activeBatch.ToProviderKind,
			}, nil
		}
	}

	var visible []string
	var hidden int32
	canAct := true
	total := 0
	for i := range allRoutes {
		zr := allRoutes[i]
		p := zr.br.spec.GetPublish()
		if p.GetProvider() != fromProvider || !isDirectMoveWay(p.GetWay()) {
			continue
		}
		if !routeInZone(fromZones, zone, zr.domain) {
			continue
		}
		total++
		if !callerCanActOnProject(ctx, zr.projectID) {
			canAct = false
		}
		if callerCanViewProject(ctx, zr.projectID) {
			visible = append(visible, zr.domain)
		} else {
			hidden++
		}
	}
	if total < 2 {
		return nil, nil
	}
	return &dockwellv1.DnsZoneBatchPreview{
		Zone:          zone,
		Domains:       visible,
		HiddenDomains: hidden,
		CanAct:        canAct,
	}, nil
}

// trafficMoveBatchProto converts publish.BatchView into its API proto, scoping
// member and unjoined domain lists to projects the caller may view so no names
// leak across projects (ADR 0138, section 8, part c).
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
		mv := bv.Members[i].Move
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
	var unjoined []string
	var hiddenUnjoined int32
	if zone != "" {
		for i := range allRoutes {
			zr := allRoutes[i]
			if inBatch[zr.domain] {
				continue
			}
			p := zr.br.spec.GetPublish()
			if p.GetProvider() != bv.Batch.FromProvider || p.GetMove() != nil || !isDirectMoveWay(p.GetWay()) {
				continue
			}
			if !routeInZone(fromZones, zone, zr.domain) {
				continue
			}
			if callerCanViewProject(ctx, zr.projectID) {
				unjoined = append(unjoined, zr.domain)
			} else {
				hiddenUnjoined++
			}
		}
	}

	blockingDomain := bv.BlockingDomain
	detailNS, detailType, detailAddr := bv.DetailNameserver, bv.DetailRecordType, bv.DetailAddress
	if blockingDomain != "" {
		zr, ok := routeByDomain[blockingDomain]
		visible := (ok && callerCanViewProject(ctx, zr.projectID)) || (!ok && callerIsInstallAdmin(ctx))
		if !visible {
			blockingDomain, detailNS, detailType, detailAddr = "", "", "", ""
		}
	}

	out := &dockwellv1.TrafficDnsMoveBatch{
		Id:                  bv.Batch.ID,
		Zone:                bv.Batch.Zone,
		FromProvider:        bv.Batch.FromProvider,
		FromProviderKind:    bv.Batch.FromProviderKind,
		ToProvider:          bv.Batch.ToProvider,
		ToProviderKind:      bv.Batch.ToProviderKind,
		Phase:               dnsMovePhaseProto(bv.Phase),
		Members:             members,
		HiddenMembers:       hiddenMembers,
		CanFinish:           bv.CanFinish,
		CanCancel:           bv.CanCancel,
		CancelBlockedCode:   bv.CancelBlockedCode,
		CanAct:              canAct,
		UnjoinedDomains:     unjoined,
		HiddenUnjoined:      hiddenUnjoined,
		ExpectedNameservers: slices.Clone(bv.ExpectedNameservers),
		FromUnreadable:      bv.FromUnreadable,
		ToUnreadable:        bv.ToUnreadable,
		DnssecActive:        bv.DNSSECActive,
		CanDisableDnssec:    bv.CanDisableDNSSEC,
		DetailCode:          bv.DetailCode,
		BlockingDomain:      blockingDomain,
		DetailNameserver:    detailNS,
		DetailRecordType:    detailType,
		DetailAddress:       detailAddr,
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

func memberDomainList(members []zoneRoute) string {
	names := make([]string, len(members))
	for i := range members {
		names[i] = members[i].domain
	}
	return strings.Join(names, ", ")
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
	allRoutes, err := h.allPublishedRoutes(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("couldn't read routes for this zone"))
	}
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

		// Inspect every route in from_zone on from_provider across all projects.
		var members []zoneRoute
		for i := range allRoutes {
			zr := allRoutes[i]
			p := zr.br.spec.GetPublish()
			if p.GetProvider() != fromProvider {
				continue
			}
			if !routeInZone(fromZones, zone, zr.domain) {
				continue
			}
			if isTunnelWay(p.GetWay()) {
				if callerCanViewProject(ctx, zr.projectID) {
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("%s uses a Cloudflare tunnel in %s, so switching %s's nameservers would take it offline. Move %s off the tunnel before moving the zone", zr.domain, zone, zone, zr.domain))
				}
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("another domain in %s uses a Cloudflare tunnel, so switching %s's nameservers would take it offline. Ask an install admin to move it off the tunnel first", zone, zone))
			}
			if !isDirectMoveWay(p.GetWay()) {
				continue
			}
			if mv := p.GetMove(); mv != nil {
				if mv.GetProvider() != toProvider {
					if callerCanViewProject(ctx, zr.projectID) {
						return nil, connect.NewError(connect.CodeFailedPrecondition,
							fmt.Errorf("%s already has a DNS provider move in progress to %s. Finish or cancel that move before moving %s", zr.domain, mv.GetProvider(), zone))
					}
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("another domain in %s already has a DNS provider move in progress to a different provider. Finish or cancel that move first", zone))
				}
			} else {
				// Check for pending cleanup (finishing/cancelling/releasing) on a prior move.
				if view, verr := h.Cloudflare.MoveStatus(ctx, zr.domain, false, false); verr == nil && view != nil {
					if callerCanViewProject(ctx, zr.projectID) {
						return nil, connect.NewError(connect.CodeFailedPrecondition,
							fmt.Errorf("%s still has an active DNS move (%s). Finish or cancel it before moving %s", zr.domain, view.Move.Phase, zone))
					}
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("another domain in %s still has an unfinished DNS move. Finish or cancel it first", zone))
				}
			}
			members = append(members, zr)
		}
		if len(members) == 0 {
			return nil, authapi.Invalid(fmt.Errorf("there are no managed domains in %s to move", zone))
		}
		if err := h.checkBatchPermissions(ctx, zone, members, false, ""); err != nil {
			return nil, err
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
		anchorRef := resource.Ref{Kind: route.Kind, Scope: anchorRoute.res.Scope, Name: anchorRoute.res.Name}
		domainList := memberDomainList(members)
		if info, err := h.Cloudflare.CheckMoveStart(ctx, anchor.projectID, anchorDomain, fromProvider, toProvider, firstWay); err == nil && info != nil {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_start",
				Ref:     anchorRef,
				Names:   []string{domainList, fromLabel, toLabel, info.ToZone},
				Message: fmt.Sprintf("Writes matching records for %s at %s while keeping %s live. Once destination records are live and DNSSEC checks pass, Traffic path will show %s's nameservers for %s to enter at your registrar", domainList, toLabel, fromLabel, toLabel, info.ToZone),
			})
			if info.DNSSECActive {
				notes = append(notes, revision.Note{
					Reason:  "dns_move_dnssec",
					Ref:     anchorRef,
					Names:   []string{domainList, info.FromZone, fromLabel},
					Message: fmt.Sprintf("%s is signed with DNSSEC at %s. Remove the DS record at your registrar before turning off DNSSEC and changing nameservers", info.FromZone, fromLabel),
				})
			}
		}
		if summary == "" {
			summary = fmt.Sprintf("Start moving %s (%d domains) DNS from %s to %s", zone, len(members), fromLabel, toLabel)
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH:
		curPub := anchorRoute.spec.GetPublish()
		fromProvider := curPub.GetProvider()
		var bv *publish.BatchView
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
		inBatch := map[string]bool{}
		var existingMembers []zoneRoute
		for i := range bv.Members {
			dom := bv.Members[i].Move.Move.Domain
			inBatch[dom] = true
			if zr, ok := routeByDomain[dom]; ok {
				existingMembers = append(existingMembers, zr)
			}
		}
		fromZones := h.providerZones(ctx, bv.Batch.FromProvider)
		dstSaved, err := h.DNS.Named(ctx, bv.Batch.ToProvider)
		if err != nil {
			return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s isn't connected", bv.Batch.ToProvider))
		}
		var joining []zoneRoute
		for i := range allRoutes {
			zr := allRoutes[i]
			if inBatch[zr.domain] {
				continue
			}
			p := zr.br.spec.GetPublish()
			if p.GetProvider() != bv.Batch.FromProvider || p.GetMove() != nil || !isDirectMoveWay(p.GetWay()) {
				continue
			}
			if !routeInZone(fromZones, bv.Batch.Zone, zr.domain) {
				continue
			}
			joining = append(joining, zr)
		}
		if len(joining) == 0 {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("every managed domain in %s is already part of this move", bv.Batch.Zone))
		}
		if err := h.checkBatchPermissions(ctx, bv.Batch.Zone, slices.Concat(existingMembers, joining), false, ""); err != nil {
			return nil, err
		}
		for i := range joining {
			zr := joining[i]
			if !dnsprovider.Serves(dstSaved.Spec, zr.projectID) {
				return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s doesn't serve %s's project", bv.Batch.ToProvider, zr.domain))
			}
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
		}
		domainList := memberDomainList(joining)
		anchorRef := resource.Ref{Kind: route.Kind, Scope: joining[0].br.res.Scope, Name: joining[0].br.res.Name}
		notes = append(notes, revision.Note{
			Reason:  "dns_move_start",
			Ref:     anchorRef,
			Names:   []string{domainList, fromLabel, toLabel, bv.Batch.Zone},
			Message: fmt.Sprintf("Writes matching records for %s at %s while keeping %s live as part of %s's zone move", domainList, toLabel, fromLabel, bv.Batch.Zone),
		})
		if summary == "" {
			summary = fmt.Sprintf("Add %s to %s DNS move to %s", domainList, bv.Batch.Zone, toLabel)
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
		for i := range bv.Members {
			dom := bv.Members[i].Move.Move.Domain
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
		if err := h.checkBatchPermissions(ctx, bv.Batch.Zone, members, m.GetReleaseWithoutDelete(), "an install admin can finish a zone move without contacting the old DNS provider"); err != nil {
			return nil, err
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
		}
		domainList := memberDomainList(members)
		anchorRef := resource.Ref{Kind: route.Kind, Scope: members[0].br.res.Scope, Name: members[0].br.res.Name}
		if m.GetReleaseWithoutDelete() {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_finish_release",
				Ref:     anchorRef,
				Names:   []string{domainList, fromLabel, toLabel},
				Message: fmt.Sprintf("Switches %s to %s and lets go of the old records at %s without contacting %s", domainList, toLabel, fromLabel, fromLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Finish moving %s (%d domains) DNS to %s and release old records", bv.Batch.Zone, len(members), toLabel)
			}
		} else {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_finish",
				Ref:     anchorRef,
				Names:   []string{domainList, fromLabel, toLabel},
				Message: fmt.Sprintf("Switches %s to %s and removes Dockwell's old records at %s", domainList, toLabel, fromLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Finish moving %s (%d domains) DNS to %s", bv.Batch.Zone, len(members), toLabel)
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
		for i := range bv.Members {
			dom := bv.Members[i].Move.Move.Domain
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
		if err := h.checkBatchPermissions(ctx, bv.Batch.Zone, members, m.GetReleaseWithoutDelete(), "an install admin can cancel a zone move without contacting the destination DNS provider"); err != nil {
			return nil, err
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
		}
		domainList := memberDomainList(members)
		anchorRef := resource.Ref{Kind: route.Kind, Scope: members[0].br.res.Scope, Name: members[0].br.res.Name}
		if m.GetReleaseWithoutDelete() {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_cancel_release",
				Ref:     anchorRef,
				Names:   []string{domainList, fromLabel, toLabel},
				Message: fmt.Sprintf("Keeps %s serving through %s and lets go of the new records at %s without contacting %s", domainList, fromLabel, toLabel, toLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Cancel moving %s (%d domains) DNS to %s and release new records", bv.Batch.Zone, len(members), toLabel)
			}
		} else {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_cancel",
				Ref:     anchorRef,
				Names:   []string{domainList, fromLabel, toLabel},
				Message: fmt.Sprintf("Removes Dockwell's records for %s at %s and keeps %s serving", domainList, toLabel, fromLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Cancel moving %s (%d domains) DNS to %s", bv.Batch.Zone, len(members), toLabel)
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
		var target *zoneRoute
		for i := range bv.Members {
			if zr, ok := routeByDomain[bv.Members[i].Move.Move.Domain]; ok && zr.br.spec.GetPublish().GetMove() != nil {
				target = &zr
				break
			}
		}
		if target == nil {
			return nil, authapi.Invalid(errors.New("this zone has no active DNS move"))
		}
		next := proto.CloneOf(target.br.spec)
		next.Publish.DisableMoveDnssec = true
		edits = append(edits, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: target.br.res.Scope, Name: target.br.res.Name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
			Servers:  target.br.placed,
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
		for i := range bv.Members {
			dom := bv.Members[i].Move.Move.Domain
			zr, ok := routeByDomain[dom]
			if !ok {
				continue
			}
			curPub := zr.br.spec.GetPublish()
			next := proto.CloneOf(zr.br.spec)
			next.Publish = &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true}
			if next.GetTls() == "" && next.GetFleet() != nil {
				provider, zoneID, err := h.Cloudflare.ReleaseCertificateProvider(ctx, zr.projectID, dom, curPub)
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
		if summary == "" {
			summary = fmt.Sprintf("Release DNS management for %s (%d domains)", bv.Batch.Zone, len(edits))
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
