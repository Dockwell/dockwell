// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetguard is the control plane's side of the fleet guard (ADR 0147):
// what a change would cost each fleet domain it touches, from what's shown to
// serve, what each ingress reaches, and what DNS holds, read live.
//
// It's conservative by construction, and in two halves. Gathering reads: the
// store's snapshot of what the change touches, and the evidence, each piece of
// it keyed exactly (a look of one server's one address over one family at the
// route paths it went to, an ingress's status as it read, a provider's records
// at one zone). Deciding is one pure function of the two and the time, decide,
// which matches each key a surviving server must hold exactly; whatever is
// missing, unreadable, unresolved or out of date is unknown, and unknown
// refuses. Planning and committing run the same decision; committing reads the
// snapshot again from its own transaction, under the leases, and judges the
// time as of then.
package fleetguard

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// DNSScope is one provider and zone that publishes a domain.
type DNSScope struct {
	// Provider is the connection's name, Kind its provider, such as "cloudflare".
	Provider, Kind, ZoneID string
	// Display is the provider's name as the product says it.
	Display string
}

// zone is where a record is, whichever connection reads it: two connections to
// one zone at one provider read the same records.
func (s DNSScope) zone() zoneKey { return zoneKey{s.Kind, s.ZoneID} }

type zoneKey struct{ kind, zoneID string }

func (z zoneKey) String() string { return z.kind + "/" + z.zoneID }

// LiveRecord is an A or AAAA record as its provider holds it now. ID is the
// provider's own ID for it, where the provider has one.
type LiveRecord struct {
	ID, Type, Content string
	TTL               int
	Proxied           bool
}

// LiveDNS reads, and fences, a domain's records at its providers.
type LiveDNS interface {
	// ScopeOf is the provider and zone that provider publishes name at.
	ScopeOf(ctx context.Context, provider, name string) (DNSScope, error)
	// Read reads every A and AAAA record at name in scope, live.
	Read(ctx context.Context, scope DNSScope, name string) ([]LiveRecord, error)
	// Hold takes the leases of A and AAAA at name in each scope, each lease once,
	// in order, and runs fn with a fence that a commit's transaction calls: it
	// fails once any lease is no longer the holder's, and releases them as the
	// transaction commits.
	Hold(ctx context.Context, name string, scopes []DNSScope, fn func(ctx context.Context, fence func(context.Context, *store.Tx) error) error) error
}

// Entry is a domain's Hetzner Cloud entry (ADR 0125), as the guard reads it: the
// families it owns, and the servers eligible to be its targets now. Known is
// false where the entry's targets can't be read.
type Entry struct {
	IPv4, IPv6 bool
	Eligible   []string
	Known      bool
}

// Guard is a revision.FleetProver.
type Guard struct {
	DB      *store.DB
	Decoder fleetingress.Decoder
	// Records holds each server's looks, and its addresses.
	Records *fleetingress.Records
	// Status reads an ingress server's fleet status, and when it read.
	Status func(ctx context.Context, server string) (*agentv1.FleetStatusResult, time.Time, error)
	DNS    LiveDNS
	// Entry reads a domain's Hetzner entry; nil, or ok false, where it has none.
	Entry func(ctx context.Context, domain string) (e Entry, ok bool, err error)
	// Names are each server's name, by ID.
	Names func() map[string]string
	Now   func() time.Time
}

var _ revision.FleetProver = (*Guard)(nil)

func (g *Guard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *Guard) names() map[string]string {
	if g.Names != nil {
		return g.Names()
	}
	return nil
}

// Outage is what the edits would cost each fleet domain they touch, read live
// under no lease, as planning asks.
func (g *Guard) Outage(ctx context.Context, edits []revision.FleetEdit) (*revision.FleetOutage, error) {
	var snap snapshot
	err := g.DB.View(ctx, func(tx *store.Tx) (err error) {
		snap, err = g.snapshot(ctx, tx, edits)
		return err
	})
	if err != nil || len(snap.domains) == 0 {
		return nil, err
	}
	ev := g.gather(ctx, snap)
	g.observe(&ev)
	return decide(snap, ev, g.now(), g.names()), nil
}

// Hold takes the leases of every record set the edits touch, reads each live,
// and runs commit with the judge its transaction calls.
func (g *Guard) Hold(ctx context.Context, edits []revision.FleetEdit, commit func(ctx context.Context, judge func(context.Context, *store.Tx) (*revision.FleetOutage, error)) error) error {
	var snap snapshot
	if err := g.DB.View(ctx, func(tx *store.Tx) (err error) {
		snap, err = g.snapshot(ctx, tx, edits)
		return err
	}); err != nil {
		return err
	}
	if len(snap.domains) == 0 {
		return commit(ctx, func(context.Context, *store.Tx) (*revision.FleetOutage, error) { return nil, nil })
	}
	// Every scope a domain is read at is held: its receipts' and those it's
	// published at after the change.
	held := map[string][]DNSScope{}
	for _, d := range snap.domains {
		held[d.name] = g.leaseScopes(ctx, d)
	}
	names := make([]string, 0, len(snap.domains))
	for _, d := range snap.domains {
		names = append(names, d.name)
	}
	slices.Sort(names)
	var fences []func(context.Context, *store.Tx) error
	var hold func(ctx context.Context, i int) error
	hold = func(ctx context.Context, i int) error {
		if i < len(names) {
			if len(held[names[i]]) == 0 {
				return hold(ctx, i+1)
			}
			return g.DNS.Hold(ctx, names[i], held[names[i]], func(ctx context.Context, fence func(context.Context, *store.Tx) error) error {
				fences = append(fences, fence)
				return hold(ctx, i+1)
			})
		}
		// Under every lease: DNS and the ingresses read now.
		ev := g.gather(ctx, snap)
		return commit(ctx, func(ctx context.Context, tx *store.Tx) (*revision.FleetOutage, error) {
			for _, f := range fences {
				if err := f(ctx, tx); err != nil {
					return nil, err
				}
			}
			// What the change touches, read again in its own transaction.
			again, err := g.snapshot(ctx, tx, edits)
			if err != nil {
				return nil, err
			}
			for _, d := range again.domains {
				want, ok := held[d.name]
				if !ok || slices.ContainsFunc(g.receiptScopes(d), func(sc DNSScope) bool {
					return !slices.ContainsFunc(want, func(h DNSScope) bool { return h.zone() == sc.zone() })
				}) {
					return nil, fault.New(revision.ErrStale, "%s's DNS changed while this change was checked, so nothing changed. Apply it again", d.name)
				}
			}
			now := ev
			g.observe(&now)
			return decide(again, now, g.now(), g.names()), nil
		})
	}
	return hold(ctx, 0)
}

// observe takes what the record keeper holds now: each server's looks, and its
// addresses. It's in memory, so it's read last, as the decision is made.
func (g *Guard) observe(ev *evidence) {
	ev.looks = nil
	if g.Records == nil {
		return
	}
	for name := range ev.domains {
		ev.looks = append(ev.looks, g.Records.Proofs(name)...)
	}
	if g.Records.Addresses != nil {
		ev.addresses = g.Records.Addresses()
	}
	ev.noIPv6 = g.Records.IPv6Unchecked()
}

// receiptScopes are where Dockwell wrote d's records.
func (g *Guard) receiptScopes(d *domain) []DNSScope {
	var out []DNSScope
	for i := range d.receipts {
		row := &d.receipts[i]
		if row.State == store.CloudflareGone {
			continue
		}
		kind := cmp.Or(row.ProviderKind, dnsprovider.Cloudflare)
		sc := DNSScope{Provider: row.Provider, Kind: kind, ZoneID: row.ZoneID, Display: dnsprovider.DisplayName(kind)}
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out
}

// leaseScopes are every connection and zone d is written at, now or after the
// change, so the writers of each are fenced.
func (g *Guard) leaseScopes(ctx context.Context, d *domain) []DNSScope {
	out := g.receiptScopes(d)
	for _, provider := range d.publishers {
		if sc, err := g.DNS.ScopeOf(ctx, provider, d.name); err == nil && !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out
}

// gather reads the evidence the decision needs, but for what the record keeper
// holds in memory, which observe reads as the decision is made.
func (g *Guard) gather(ctx context.Context, snap snapshot) evidence {
	ev := evidence{
		domains:  map[string]domainEvidence{},
		statuses: map[string]statusRead{},
		live:     map[zoneKey]liveRead{},
	}
	servers := map[string]bool{}
	for _, d := range snap.domains {
		de := domainEvidence{after: map[zoneKey]bool{}}
		read := map[zoneKey]DNSScope{}
		for _, sc := range g.receiptScopes(d) {
			if _, ok := read[sc.zone()]; !ok {
				read[sc.zone()] = sc
			}
		}
		for _, provider := range d.publishers {
			sc, err := g.DNS.ScopeOf(ctx, provider, d.name)
			if err != nil {
				de.failed = append(de.failed, provider)
				continue
			}
			de.after[sc.zone()] = true
			read[sc.zone()] = sc
		}
		for z, sc := range read {
			de.zones = append(de.zones, z)
			if _, ok := ev.live[z]; ok {
				continue
			}
			recs, err := g.DNS.Read(ctx, sc, d.name)
			ev.live[z] = liveRead{records: recs, err: err, display: sc.Display}
		}
		slices.SortFunc(de.zones, func(a, b zoneKey) int { return strings.Compare(a.String(), b.String()) })
		if g.Entry != nil {
			e, ok, err := g.Entry(ctx, d.name)
			switch {
			case err != nil:
				de.entry, de.hasEntry = Entry{IPv4: true, IPv6: true}, true
			case ok:
				de.entry, de.hasEntry = e, true
			}
		}
		ev.domains[d.name] = de
		for _, s := range d.serving(true) {
			servers[s] = true
		}
	}
	for s := range servers {
		if g.Status == nil {
			ev.statuses[s] = statusRead{err: errors.New("no fleet status")}
			continue
		}
		res, at, err := g.Status(ctx, s)
		ev.statuses[s] = statusRead{result: res, at: at, err: err}
	}
	return ev
}

// snapshot reads, in tx, the fleet domains the edits touch and what they hold:
// their routes before and after, the receipts of what Dockwell wrote for them,
// the writes it began and hasn't settled, and each route's service's servers
// before and after. A domain is touched when its serving set shrinks, through a
// route's servers or spec, its service's placement or run intent, or a cordon
// of a server its entry sends to; or when where or how it's published changes.
// Slice 1 guards a domain whose records Dockwell keeps before the change, the
// change that releases them included.
func (g *Guard) snapshot(ctx context.Context, tx *store.Tx, edits []revision.FleetEdit) (snapshot, error) {
	byRoute := map[string]*revision.FleetEdit{}
	type svcKey struct{ env, name string }
	bySvc := map[svcKey]*revision.FleetEdit{}
	cordoned := map[string]bool{}
	for i := range edits {
		ed := &edits[i]
		switch ed.Ref.Kind {
		case "route":
			byRoute[ed.ID] = ed
		case "service":
			bySvc[svcKey{ed.Ref.Scope, ed.Ref.Name}] = ed
		case "server.host":
			cordoned[ed.Ref.Scope] = true
		}
	}
	all := map[string]*domain{}
	add := func(r *route) {
		name := strings.ToLower(cmp.Or(r.before.GetDomain(), r.after.GetDomain()))
		if name == "" {
			return
		}
		d := all[name]
		if d == nil {
			d = &domain{name: name, replicasBefore: map[string][]string{}, replicasAfter: map[string][]string{}, cordoned: cordoned}
			all[name] = d
		}
		d.routes = append(d.routes, r)
	}
	stored, err := tx.ListKind(ctx, "route")
	if err != nil {
		return snapshot{}, err
	}
	seen := map[string]bool{}
	for i := range stored {
		s := &stored[i]
		seen[s.ID] = true
		var before *resourcev1.Route
		var placed []string
		if s.Spec != nil {
			spec, err := g.Decoder.Decode(ctx, tx, store.InRevision(s.ID, s.Kind, s.Revision), s.Spec)
			if err != nil {
				return snapshot{}, err
			}
			before, _ = spec.(*resourcev1.Route)
			if placed, err = tx.Placement(ctx, s.ID, s.Revision); err != nil {
				return snapshot{}, err
			}
		}
		r := &route{id: s.ID, environment: s.Scope, name: s.Name, before: before, after: before, placed: placed, servers: placed}
		if ed, ok := byRoute[s.ID]; ok {
			r.after, _ = ed.After.(*resourcev1.Route)
			r.servers = ed.Servers
		}
		if r.before != nil || r.after != nil {
			add(r)
		}
	}
	for id, ed := range byRoute {
		if after, _ := ed.After.(*resourcev1.Route); !seen[id] && after != nil {
			add(&route{id: id, environment: ed.Ref.Scope, name: ed.Ref.Name, after: after, servers: ed.Servers})
		}
	}
	var out snapshot
	for _, d := range all {
		if !d.keptByDockwell() {
			continue
		}
		shrinks, byCordon := false, false
		for _, r := range d.routes {
			svcBefore, svcAfter := r.before.GetService(), r.after.GetService()
			before, err := placementOf(ctx, tx, r.environment, cmp.Or(svcBefore, svcAfter))
			if err != nil {
				return snapshot{}, err
			}
			after := before
			if ed, ok := bySvc[svcKey{r.environment, cmp.Or(svcAfter, svcBefore)}]; ok {
				after = ed.Servers
				if ed.After == nil || !asksToRun(ed.After) {
					after = nil
				}
			}
			if svcAfter != "" && svcAfter != svcBefore && r.before != nil {
				if after, err = placementOf(ctx, tx, r.environment, svcAfter); err != nil {
					return snapshot{}, err
				}
			}
			d.replicasBefore[r.id], d.replicasAfter[r.id] = before, after
			if shrinksRoute(r) || lost(before, after) {
				shrinks = true
			} else if slices.ContainsFunc(r.placed, func(s string) bool { return cordoned[s] }) {
				byCordon = true
			}
			rows, err := tx.CloudflareRecordsOf(ctx, r.id)
			if err != nil {
				return snapshot{}, err
			}
			for i := range rows {
				if row := &rows[i]; (row.Type == "A" || row.Type == "AAAA") && strings.EqualFold(row.Name, d.name) {
					d.receipts = append(d.receipts, *row)
				}
			}
			n, err := tx.RouteDNSIntents(ctx, r.id)
			if err != nil {
				return snapshot{}, err
			}
			d.intents += n
		}
		if !shrinks && !byCordon {
			continue
		}
		d.byCordon = !shrinks
		// A change after which no route answers for the domain at all isn't a
		// departure: the domain stops being served, as its plan says.
		if !slices.ContainsFunc(d.routes, func(r *route) bool { return r.publishes(d.name) }) {
			continue
		}
		for _, r := range d.routes {
			if !r.publishes(d.name) {
				continue
			}
			pub := r.after.GetPublish()
			for _, p := range []string{pub.GetProvider(), pub.GetMove().GetProvider()} {
				if p != "" && !slices.Contains(d.publishers, p) {
					d.publishers = append(d.publishers, p)
				}
			}
		}
		out.domains = append(out.domains, d)
	}
	slices.SortFunc(out.domains, func(a, b *domain) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

// placementOf is where a service is placed now, or nowhere.
func placementOf(ctx context.Context, tx *store.Tx, environment, service string) ([]string, error) {
	if service == "" {
		return nil, nil
	}
	row, err := tx.GetResource(ctx, "service", environment, service)
	if errors.Is(err, store.ErrNotFound) || err == nil && row.Spec == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return tx.Placement(ctx, row.ID, row.Revision)
}

// asksToRun says a workload's spec asks for it to run.
func asksToRun(m proto.Message) bool {
	switch resource.RunIntent(m) {
	case resourcev1.DesiredRunState_DESIRED_RUN_STATE_UNSPECIFIED, resourcev1.DesiredRunState_DESIRED_RUN_STATE_RUNNING:
		return true
	default:
		return false
	}
}

// shrinksRoute says a route edit takes a server off it, or changes where or how
// its domain is published.
func shrinksRoute(r *route) bool {
	if r.after == nil || r.before == nil {
		return true
	}
	if lost(r.placed, r.servers) {
		return true
	}
	if !strings.EqualFold(r.before.GetDomain(), r.after.GetDomain()) || (r.before.GetFleet() == nil) != (r.after.GetFleet() == nil) ||
		r.before.GetService() != r.after.GetService() || r.before.GetPath() != r.after.GetPath() {
		return true
	}
	before, after := r.before.GetPublish(), r.after.GetPublish()
	if proto.Equal(before, after) {
		return false
	}
	return !onlyAdds(before, after)
}

// onlyAdds says a publishing change keeps where and how the domain is published,
// and only adds a provider, as a move's Start does, publishing at its destination
// beside its source, which keeps serving: it takes nothing away.
func onlyAdds(before, after *resourcev1.RoutePublish) bool {
	if before.GetProvider() == "" || before.GetProvider() != after.GetProvider() || before.GetWay() != after.GetWay() || before.GetTunnel() != after.GetTunnel() ||
		after.GetReleasePrevious() || after.GetReleaseMove() || after.GetFinishDnsMove() || after.GetCancelDnsMove() || after.GetReleaseDnsMove() ||
		len(after.GetTakesOver()) > 0 {
		return false
	}
	return before.GetMove() == nil || proto.Equal(before.GetMove(), after.GetMove())
}

// lost says some server of before isn't in after.
func lost(before, after []string) bool {
	return slices.ContainsFunc(before, func(s string) bool { return !slices.Contains(after, s) })
}
