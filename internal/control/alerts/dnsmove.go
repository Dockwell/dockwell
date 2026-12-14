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
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
)

// staleMoveCheck is how old a move's last check may be before its gaps say
// nothing: the watcher checks every 30 s, so ten minutes means it stopped.
const staleMoveCheck = 10 * time.Minute

type zoneHoldKind int

const (
	holdNone zoneHoldKind = iota
	holdUnjoined
	holdBlocked
)

type alertZoneRoute struct {
	domain        string
	provider      string
	way           resourcev1.RouteWay
	hasCloudEntry bool
}

type zoneHoldData struct {
	batchZones    map[string]string
	providerZones map[string][]string
	routes        []alertZoneRoute
}

func (s *signals) loadZoneHoldData(ctx context.Context, needBatches, needRoutes bool) zoneHoldData {
	out := zoneHoldData{
		batchZones:    map[string]string{},
		providerZones: map[string][]string{},
	}
	if s.e.DB == nil || (!needBatches && !needRoutes) {
		return out
	}
	_ = s.e.DB.View(ctx, func(tx *store.Tx) error {
		if needBatches {
			if batches, err := tx.DNSMoveBatchesActive(ctx); err == nil {
				for i := range batches {
					out.batchZones[batches[i].ID] = batches[i].Zone
				}
			}
		}
		if !needRoutes {
			return nil
		}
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
					out.providerZones[r.Name] = spec.GetZones()
				}
			}
		}
		cloudEntries := map[string]bool{}
		if entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind)); err == nil {
			for i := range entries {
				if entries[i].State != "retired" && entries[i].Name != "" {
					cloudEntries[strings.ToLower(strings.TrimSpace(entries[i].Name))] = true
				}
			}
		}
		if routes, err := tx.ListKind(ctx, string(route.Kind)); err == nil {
			for i := range routes {
				r := &routes[i]
				if len(r.Spec) == 0 {
					continue
				}
				plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					continue
				}
				spec := &resourcev1.Route{}
				if proto.Unmarshal(plain, spec) != nil {
					continue
				}
				dom := strings.ToLower(strings.TrimSpace(spec.GetDomain()))
				pub := spec.GetPublish()
				if dom == "" || pub == nil || pub.GetProvider() == "" {
					continue
				}
				way := pub.GetWay()
				if way == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED || way == resourcev1.RouteWay_ROUTE_WAY_FRONT {
					continue
				}
				out.routes = append(out.routes, alertZoneRoute{
					domain:        dom,
					provider:      pub.GetProvider(),
					way:           way,
					hasCloudEntry: cloudEntries[dom],
				})
			}
		}
		return nil
	})
	return out
}

func alertLongestZone(zones []string, domain string) string {
	best := ""
	for _, z := range zones {
		if dnsprovider.Covers(z, domain) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

func (d zoneHoldData) blockerFor(fromProvider, zone string, excluded map[string]bool) zoneHoldKind {
	zone = strings.ToLower(strings.TrimSpace(zone))
	if fromProvider == "" || zone == "" || len(d.routes) == 0 {
		return holdNone
	}
	zones := d.providerZones[fromProvider]
	hold := holdNone
	for i := range d.routes {
		r := d.routes[i]
		if excluded[r.domain] || r.provider != fromProvider {
			continue
		}
		if len(zones) > 0 {
			if !strings.EqualFold(alertLongestZone(zones, r.domain), zone) {
				continue
			}
		} else if !dnsprovider.Covers(zone, r.domain) {
			continue
		}
		if r.way == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL || r.way == resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL || r.hasCloudEntry {
			return holdBlocked
		}
		if r.way == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS || r.way == resourcev1.RouteWay_ROUTE_WAY_PROXY {
			hold = holdUnjoined
		}
	}
	return hold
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
		if m.WaitingOn == publish.WaitingNameservers {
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
	holdData := s.loadZoneHoldData(ctx, len(batchOrder) > 0, needRoutes)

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
		if m.WaitingOn == "" || m.WaitingSince == nil {
			continue
		}
		to := moveLabel(m.ToProviderKind, m.ToProvider, m.FromProviderKind)
		waitingOn := m.WaitingOn
		variant := "dns_move_" + waitingOn
		title, detail := stalledWords(m.Domain, to, waitingOn)
		// Z5: never prompt Copy nameservers for a standalone move when other
		// Dockwell domains in the same zone are still on from_provider.
		if waitingOn == publish.WaitingNameservers {
			zone := cmp.Or(m.FromZone, alertLongestZone(holdData.providerZones[m.FromProvider], m.Domain))
			if holdData.blockerFor(m.FromProvider, zone, map[string]bool{strings.ToLower(m.Domain): true}) != holdNone {
				waitingOn = publish.WaitingUnjoined
				variant = "dns_move_standalone_siblings"
				title = m.Domain + "'s move to " + to + " waits because other domains share its zone"
				detail = "Other Dockwell domains in the same zone are still on the old provider, so switching nameservers now would take them offline. Move the whole zone to " + to + " in Traffic path, or cancel the move."
			}
		}
		f := finding{
			thing: "dns-move-stalled:" + m.Domain + ":" + waitingOn, verdict: holds, since: publish.StallClock(*m),
			subjectID: m.Domain, subjectName: m.Domain, path: trafficPathOf(m.Domain),
			facts: Facts{Variant: variant, Where: to},
			title: title, detail: detail,
		}
		out = append(out, f)
	}
	for _, batchID := range batchOrder {
		if f, ok := s.batchStalledFinding(batchID, holdData.batchZones[batchID], byBatch[batchID], holdData); ok {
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
	if waitingOn == "" {
		if anyStale {
			return finding{thing: "dns-move-stalled:batch:" + batchID + ":", prefix: true, verdict: unknown}, true
		}
		return finding{}, false
	}

	anchor := members[0]
	zone := cmp.Or(batchZone, anchor.FromZone, anchor.ToZone, anchor.Domain)
	to := moveLabel(anchor.ToProviderKind, anchor.ToProvider, anchor.FromProviderKind)

	// Z1: if another Dockwell domain in the zone still sits on from_provider
	// (unjoined direct route, tunnel or cloud entry), hold the nameserver
	// switch prompt under WaitingUnjoined so the alert never tells anyone to
	// copy nameservers while switching would take that domain offline.
	zoneHold := holdNone
	if waitingOn == publish.WaitingNameservers {
		inBatch := make(map[string]bool, len(members))
		for i := range members {
			inBatch[strings.ToLower(members[i].Domain)] = true
		}
		zoneHold = holdData.blockerFor(anchor.FromProvider, zone, inBatch)
		if zoneHold != holdNone {
			waitingOn = publish.WaitingUnjoined
		}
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
	case waitingOn == publish.WaitingUnjoined && zoneHold == holdBlocked:
		f.facts = Facts{Variant: "dns_move_zone_blocked", Where: to}
		f.title = zone + "'s move to " + to + " is held by a domain in the zone that can't join"
		f.detail = "Another domain in " + zone + " uses a tunnel or cloud entry on the old provider, so switching nameservers now would take it offline. Move it off the tunnel or remove the cloud entry on Domains before switching nameservers."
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
				f.verdict, f.serverID = holds, g.ServerID
				f.facts = Facts{Variant: "dns_move_" + side + "_" + kind, Where: provider, Server: names[g.ServerID]}
				f.title, f.detail = gapWords(m.Domain, provider, g, names[g.ServerID])
				break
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
// fact, what it means, and the fix for that kind of failure (A9).
func gapWords(domain, provider string, g store.DNSMoveGap, server string) (title, detail string) {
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
		fix = "Copy nameservers in Traffic path and set them at the registrar."
	case g.Full && fix == "Visitors go to its other nameservers or wait until it answers again.":
		fix = "Visitors sent there get no answer until " + provider + " answers again, or the registrar points elsewhere."
	}
	detail = g.Nameserver + " " + what + " for " + domain + ", so visitors public DNS sends there may not reach it. " + fix
	return title, detail
}
