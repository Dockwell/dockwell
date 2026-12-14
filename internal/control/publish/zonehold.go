// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"slices"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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
	RouteID       string
	Domain        string
	Provider      string
	Way           resourcev1.RouteWay
	MoveProvider  string
	HasCloudEntry bool
	Manual        bool
	ProjectID     string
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

// ClassifyZoneRoutes is the single shared zone-hold classifier used by Traffic
// path, Domains, stall/coverage alerts, standalone sibling holds, Start preview
// and Finish completeness (Z1, Y1, Y2).
//
// In addition to routes on q.FromProvider, any route on a third connection
// whose DNS receipts sit in q.FromZoneID (another connection to the same live
// zone, e.g. per-project credentials on the same Cloudflare/Hetzner zone) is
// classified under BlockedOtherConn. When q.FromZoneID is empty or a candidate
// route on a matching provider kind has no receipts yet, it fails closed and
// holds. When receipt storage cannot be read, RecordsUnreadable is set so
// callers fail closed and hold nameservers.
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

	for i := range candidates {
		r := candidates[i]
		dom := strings.ToLower(strings.TrimSpace(r.Domain))
		if dom == "" || q.Excluded[dom] {
			continue
		}
		if !RouteInZone(q.FromZones, zone, dom) {
			continue
		}
		if r.Manual || r.Way == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED || r.Way == resourcev1.RouteWay_ROUTE_WAY_FRONT {
			res.Manual = append(res.Manual, r)
			continue
		}
		if r.Provider == q.FromProvider {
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
			continue
		}
		if q.ToProvider != "" && r.Provider == q.ToProvider {
			continue
		}
		if r.Provider == "" {
			continue
		}
		// Another connection: check whether its covering zone matches zone and
		// whether its provider kind can share fromZoneID before reading receipts.
		if pzones := q.ProviderZones[r.Provider]; len(pzones) > 0 && !strings.EqualFold(LongestCoveringZone(pzones, dom), zone) {
			continue
		}
		if fromKind != "" {
			if otherKind := strings.TrimSpace(q.ProviderKinds[r.Provider]); otherKind != "" && otherKind != fromKind {
				continue
			}
		}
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
		if fromZoneID == "" || len(recs) == 0 {
			// Fail closed when the source zone ID isn't known yet or the other
			// route hasn't written its receipts yet (Y1).
			res.BlockedOtherConn = append(res.BlockedOtherConn, r)
			continue
		}
		matched := false
		for j := range recs {
			rec := &recs[j]
			if rec.ZoneID == fromZoneID && (fromKind == "" || rec.ProviderKind == "" || rec.ProviderKind == fromKind) {
				matched = true
				break
			}
		}
		if matched {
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
