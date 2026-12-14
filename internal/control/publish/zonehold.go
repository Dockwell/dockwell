// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"slices"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// ZoneRecordReader reads DNS record receipts for a single route from the store.
type ZoneRecordReader interface {
	CloudflareRecordsOf(ctx context.Context, routeID string) ([]store.CloudflareRecord, error)
}

// ZoneCandidateRoute is one route considered when checking whether switching a
// zone's nameservers would take another Dockwell domain offline (ADR 0138,
// section 8, part c; Z1, Y1).
type ZoneCandidateRoute struct {
	RouteID           string
	Domain            string
	Provider          string
	Way               resourcev1.RouteWay
	MoveProvider      string
	HasCloudEntry     bool
	CloudEntryCleanup bool
	Manual            bool
	ProjectID         string
}

// ZoneHoldQuery identifies the zone and source provider/zone ID being moved.
type ZoneHoldQuery struct {
	Zone             string
	FromProvider     string
	FromProviderKind string
	FromZoneID       string
	ToProvider       string
	FromZones        []string
	Excluded         map[string]bool
	AnchorRouteIDs   []string
	ProviderZones    map[string][]string
	ProviderKinds    map[string]string
}

// ZoneHoldResult classifies every other Dockwell route in the target zone.
type ZoneHoldResult struct {
	Unjoined          []ZoneCandidateRoute
	StandaloneMoves   []ZoneCandidateRoute
	BlockedTunnel     []ZoneCandidateRoute
	BlockedCloudEntry []ZoneCandidateRoute
	BlockedOtherConn  []ZoneCandidateRoute
	Manual            []ZoneCandidateRoute
	RecordsUnreadable bool
}

// HasBlocker reports whether any route blocks the move without being directly
// joinable (tunnel, cloud entry, or another connection to the same source zone).
func (r ZoneHoldResult) HasBlocker() bool {
	return len(r.BlockedTunnel) > 0 || len(r.BlockedCloudEntry) > 0 || len(r.BlockedOtherConn) > 0
}

// HasHold reports whether nameservers (or post-switch Finish) must be held.
func (r ZoneHoldResult) HasHold() bool {
	return len(r.Unjoined) > 0 || len(r.StandaloneMoves) > 0 || r.HasBlocker() || r.RecordsUnreadable
}

// SingleOtherConnection returns the connection name when every route in
// BlockedOtherConn publishes through the same connection, or empty otherwise.
func SingleOtherConnection(routes []ZoneCandidateRoute) string {
	conn := ""
	for i := range routes {
		p := routes[i].Provider
		if p == "" {
			continue
		}
		if conn == "" {
			conn = p
		} else if conn != p {
			return ""
		}
	}
	return conn
}

// LongestCoveringZone returns the longest zone name in zones covering domain.
func LongestCoveringZone(zones []string, domain string) string {
	best := ""
	for _, z := range zones {
		if dnsprovider.Covers(z, domain) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

// RouteInZone reports whether domain belongs to targetZone under fromZones.
func RouteInZone(fromZones []string, targetZone, domain string) bool {
	if len(fromZones) > 0 {
		return strings.EqualFold(LongestCoveringZone(fromZones, domain), targetZone)
	}
	return dnsprovider.Covers(targetZone, domain)
}

// IsDirectMoveWay reports whether w is a direct-record publishing way movable
// by DNS provider move (own HTTPS or Cloudflare proxy).
func IsDirectMoveWay(w resourcev1.RouteWay) bool {
	return w == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS || w == resourcev1.RouteWay_ROUTE_WAY_PROXY
}

// IsTunnelWay reports whether w publishes through a Cloudflare tunnel.
func IsTunnelWay(w resourcev1.RouteWay) bool {
	return w == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL || w == resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL
}

// MoveDelegationReachedDestination reports whether public DNS has begun sending
// any traffic for m to the destination provider: delegated, verified,
// split/propagating, or observed nameservers already include a destination
// nameserver (X3, X4).
func MoveDelegationReachedDestination(m store.DNSProviderMove) bool {
	if m.Phase == store.DNSMoveDelegated || m.Phase == store.DNSMoveVerified {
		return true
	}
	if m.DelegationState == delegationStateDestination ||
		m.DelegationState == delegationStateSplit ||
		m.WaitingOn == WaitingPropagation ||
		m.DetailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT.String() {
		return true
	}
	if len(m.ObservedNameservers) > 0 && len(m.ExpectedNameservers) > 0 {
		exp := make(map[string]bool, len(m.ExpectedNameservers))
		for _, ns := range m.ExpectedNameservers {
			if n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(ns), ".")); n != "" {
				exp[n] = true
			}
		}
		for _, ns := range m.ObservedNameservers {
			if exp[strings.ToLower(strings.TrimSuffix(strings.TrimSpace(ns), "."))] {
				return true
			}
		}
	}
	return false
}

// PostSwitchFixSentence words the actionable post-switch fix for whatever
// categories of held domains remain in hold (X5), never telling the operator
// to "add it to the move" for domains that cannot join (tunnels, cloud entries,
// other connections, standalone moves) or for a standalone move.
func PostSwitchFixSentence(hold ZoneHoldResult, zone, fromProvider, toLabel string, isBatch, plural bool) string {
	hasUnjoined := len(hold.Unjoined) > 0
	hasOtherConn := len(hold.BlockedOtherConn) > 0
	hasTunnel := len(hold.BlockedTunnel) > 0
	hasCloud := len(hold.BlockedCloudEntry) > 0
	hasStandalone := len(hold.StandaloneMoves) > 0
	buckets := 0
	for _, has := range []bool{hasUnjoined, hasOtherConn, hasTunnel, hasCloud, hasStandalone} {
		if has {
			buckets++
		}
	}
	pronoun, routesWord := "it", "its route"
	if plural {
		pronoun, routesWord = "them", "their routes"
	}
	if buckets > 1 {
		if isBatch && hasUnjoined {
			return "Add joinable domains to " + zone + "'s move on Domains, update any domain on a tunnel, cloud entry, other connection or separate move to publish through " + toLabel + ", or remove their routes."
		}
		return "Update each domain on the old provider to publish through " + toLabel + ", or remove their routes."
	}
	switch {
	case hasOtherConn:
		if isBatch && fromProvider != "" {
			return "Publish " + pronoun + " through " + toLabel + " (or through " + fromProvider + " to join the move), or remove " + routesWord + "."
		}
		return "Publish " + pronoun + " through " + toLabel + ", or remove " + routesWord + "."
	case hasTunnel:
		return "Move " + pronoun + " off the Cloudflare tunnel and publish " + pronoun + " through " + toLabel + ", or remove " + routesWord + "."
	case hasCloud:
		hasCleanup := slices.ContainsFunc(hold.BlockedCloudEntry, func(r ZoneCandidateRoute) bool { return r.CloudEntryCleanup })
		if hasCleanup {
			if plural {
				return "Review their Hetzner Cloud entry cleanups in Traffic path, then add them to the move or publish them through " + toLabel + ", or remove their routes."
			}
			return "Review its Hetzner Cloud entry cleanup in Traffic path, then add it to the move or publish it through " + toLabel + ", or remove its route."
		}
		if plural {
			return "Wait for their Hetzner Cloud entry changes to finish, then add them to the move or publish them through " + toLabel + ", or remove their routes."
		}
		return "Wait for its Hetzner Cloud entry change to finish, then add it to the move or publish it through " + toLabel + ", or remove its route."
	case hasStandalone:
		if plural {
			return "Finish or cancel their moves, or remove their routes."
		}
		return "Finish or cancel its move, or remove its route."
	case isBatch:
		return "Add " + pronoun + " to " + zone + "'s move on Domains, or remove " + routesWord + "."
	default:
		return "Publish " + pronoun + " through " + toLabel + " (or move the whole zone in Traffic path), or remove " + routesWord + "."
	}
}

// HoldReasonForOtherGap explains why nameservers are held instead of prompting
// "Copy nameservers" on an other-side gap alert (X1).
func HoldReasonForOtherGap(hold ZoneHoldResult, zone, fromProvider string, isBatch bool) string {
	switch {
	case hold.RecordsUnreadable && !hold.HasBlocker() && len(hold.Unjoined) == 0 && len(hold.StandaloneMoves) == 0:
		return "Nameservers are held because Dockwell couldn't read DNS receipts for every route in " + zone + ". Check the zone move before switching nameservers."
	case len(hold.BlockedOtherConn) > 0 && len(hold.BlockedTunnel) == 0 && len(hold.BlockedCloudEntry) == 0:
		first := hold.BlockedOtherConn[0]
		return "Nameservers are held because " + first.Domain + " publishes through " + first.Provider + ", another connection to " + zone + ". Publish it through " + fromProvider + " before switching nameservers."
	case len(hold.BlockedTunnel) > 0:
		return "Nameservers are held because another domain in " + zone + " uses a Cloudflare tunnel on the old provider. Move it off the tunnel before switching nameservers."
	case len(hold.BlockedCloudEntry) > 0:
		if slices.ContainsFunc(hold.BlockedCloudEntry, func(r ZoneCandidateRoute) bool { return r.CloudEntryCleanup }) {
			return "Nameservers are held because another domain in " + zone + " has a Hetzner Cloud entry that needs cleanup on the old provider. Review its removal in Traffic path before switching nameservers."
		}
		return "Nameservers are held because another domain in " + zone + " has a Hetzner Cloud entry change in progress on the old provider. Wait for the Hetzner Cloud entry change to finish before switching nameservers."
	case isBatch:
		return "Nameservers are held because other Dockwell domains in " + zone + " are still on the old provider. Add them to " + zone + "'s move on Domains before switching nameservers."
	default:
		return "Nameservers are held because other Dockwell domains share " + zone + " on the old provider. Move the whole zone in Traffic path before switching nameservers."
	}
}

// ClassifyZoneRoutes is the single shared zone-hold classifier used by Traffic
// path, Domains, stall/coverage alerts, standalone sibling holds, Start preview,
// Start/JOIN selection and Finish/Release checks (Z1, Y1, Y2, X1 to X8).
//
// In addition to routes on q.FromProvider, any route on a third connection
// whose DNS receipts sit in q.FromZoneID (another connection to the same live
// zone, e.g. per-project credentials on the same Cloudflare/Hetzner zone) is
// classified under BlockedOtherConn. When q.FromZoneID is empty or a candidate
// route on a matching provider kind has no receipts yet, it fails closed and
// holds. When a more specific child zone was added to a connection after a
// route was already published in zone, receipts are still inspected and matched
// by ZoneID (X6). When receipt storage cannot be read, RecordsUnreadable is set
// so callers fail closed and hold nameservers.
func ClassifyZoneRoutes(ctx context.Context, reader ZoneRecordReader, q ZoneHoldQuery, candidates []ZoneCandidateRoute) ZoneHoldResult {
	var res ZoneHoldResult
	zone := strings.ToLower(strings.TrimSpace(q.Zone))
	if zone == "" {
		return res
	}
	fromZoneID := strings.TrimSpace(q.FromZoneID)
	fromKind := strings.TrimSpace(q.FromProviderKind)
	if fromKind == "" && q.ProviderKinds != nil {
		fromKind = strings.TrimSpace(q.ProviderKinds[q.FromProvider])
	}

	resolvedAnchor := false
	resolveAnchorZoneID := func() {
		if resolvedAnchor || fromZoneID != "" || len(q.AnchorRouteIDs) == 0 {
			return
		}
		resolvedAnchor = true
		if reader == nil {
			res.RecordsUnreadable = true
			return
		}
		for _, rid := range q.AnchorRouteIDs {
			if rid == "" {
				continue
			}
			recs, err := reader.CloudflareRecordsOf(ctx, rid)
			if err != nil {
				res.RecordsUnreadable = true
				return
			}
			for i := range recs {
				if recs[i].Provider == q.FromProvider && recs[i].ZoneID != "" &&
					(recs[i].Zone == "" || strings.EqualFold(recs[i].Zone, zone)) {
					fromZoneID = recs[i].ZoneID
					if fromKind == "" {
						fromKind = recs[i].ProviderKind
					}
					return
				}
			}
		}
	}

	classifyFromProvider := func(r ZoneCandidateRoute) {
		switch {
		case IsTunnelWay(r.Way):
			res.BlockedTunnel = append(res.BlockedTunnel, r)
		case r.HasCloudEntry:
			res.BlockedCloudEntry = append(res.BlockedCloudEntry, r)
		case IsDirectMoveWay(r.Way):
			if r.MoveProvider != "" {
				res.StandaloneMoves = append(res.StandaloneMoves, r)
			} else {
				res.Unjoined = append(res.Unjoined, r)
			}
		}
	}

	receiptsInFromZone := func(recs []store.CloudflareRecord) bool {
		if fromZoneID == "" {
			return false
		}
		for j := range recs {
			rec := &recs[j]
			if rec.ZoneID == fromZoneID && (fromKind == "" || rec.ProviderKind == "" || rec.ProviderKind == fromKind) {
				return true
			}
		}
		return false
	}

	for i := range candidates {
		r := candidates[i]
		dom := strings.ToLower(strings.TrimSpace(r.Domain))
		if dom == "" || q.Excluded[dom] {
			continue
		}
		if !dnsprovider.Covers(zone, dom) {
			continue
		}
		inSourceZones := RouteInZone(q.FromZones, zone, dom)
		if r.Manual || r.Way == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED || r.Way == resourcev1.RouteWay_ROUTE_WAY_FRONT {
			if inSourceZones {
				res.Manual = append(res.Manual, r)
			}
			continue
		}
		if r.Provider == q.FromProvider {
			if inSourceZones {
				classifyFromProvider(r)
				continue
			}
			// X6: a more specific child zone was later added to from_provider,
			// so RouteInZone skipped dom, but its live receipts may still sit
			// in fromZoneID until it republishes. Check receipts without
			// failing closed on empty receipts.
			if reader == nil {
				res.RecordsUnreadable = true
				continue
			}
			resolveAnchorZoneID()
			recs, err := reader.CloudflareRecordsOf(ctx, r.RouteID)
			if err != nil {
				res.RecordsUnreadable = true
				continue
			}
			if receiptsInFromZone(recs) {
				classifyFromProvider(r)
			}
			continue
		}
		if q.ToProvider != "" && r.Provider == q.ToProvider {
			continue
		}
		if r.Provider == "" {
			continue
		}
		if fromKind != "" {
			if otherKind := strings.TrimSpace(q.ProviderKinds[r.Provider]); otherKind != "" && otherKind != fromKind {
				continue
			}
		}
		// Another connection: check whether its zone-name prefilter matches
		// zone. If not (X6: e.g. a child zone was added later), still inspect
		// receipts and hold on a zone-ID match without failing closed on empty
		// receipts.
		otherZoneMatch := true
		if pzones := q.ProviderZones[r.Provider]; len(pzones) > 0 && !strings.EqualFold(LongestCoveringZone(pzones, dom), zone) {
			otherZoneMatch = false
		}
		prefilterMatch := inSourceZones && otherZoneMatch
		if reader == nil {
			res.RecordsUnreadable = true
			continue
		}
		resolveAnchorZoneID()
		recs, err := reader.CloudflareRecordsOf(ctx, r.RouteID)
		if err != nil {
			res.RecordsUnreadable = true
			continue
		}
		if prefilterMatch && (fromZoneID == "" || len(recs) == 0) {
			// Fail closed when the source zone ID isn't known yet or the other
			// route hasn't written its receipts yet (Y1).
			res.BlockedOtherConn = append(res.BlockedOtherConn, r)
			continue
		}
		if receiptsInFromZone(recs) {
			res.BlockedOtherConn = append(res.BlockedOtherConn, r)
		}
	}
	byDomain := func(a, b ZoneCandidateRoute) int {
		return strings.Compare(a.Domain, b.Domain)
	}
	slices.SortFunc(res.Unjoined, byDomain)
	slices.SortFunc(res.StandaloneMoves, byDomain)
	slices.SortFunc(res.BlockedTunnel, byDomain)
	slices.SortFunc(res.BlockedCloudEntry, byDomain)
	slices.SortFunc(res.BlockedOtherConn, byDomain)
	slices.SortFunc(res.Manual, byDomain)
	return res
}
