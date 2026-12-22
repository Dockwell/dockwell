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
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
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

// key is the scope's identity, which a lease and a read are of: the
// connection, its provider and the zone.
func (s DNSScope) key() string { return s.Provider + "\x00" + s.Kind + "\x00" + s.ZoneID }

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

// Entry is a domain's cloud entry (ADR 0125 and 0148), as the guard reads it: the
// families it owns, the servers eligible to be its targets now, and the pool
// they're drawn from, which a server's labels after a change must still name.
// Known is false where the entry's targets can't be read.
type Entry struct {
	IPv4, IPv6                 bool
	Eligible                   []string
	Pool                       string
	Known                      bool
	Provider, Location, Holder string
	Free                       []string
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
	// Entry reads a domain's cloud entry; nil, or ok false, where it has none.
	Entry func(ctx context.Context, domain string) (e Entry, ok bool, err error)
	// Names are each server's name, by ID.
	Names func() map[string]string
	Now   func() time.Time
	// Owner reads afresh the public DNS of a domain whose records its owner
	// keeps (fleetingress.OwnerDNS.Guard). Nil reads none, so nothing shows a
	// server in such a domain's DNS.
	Owner func(ctx context.Context, domain string) (fleetingress.GuardReading, error)
	// Peers look over IPv6 from another server of the fleet, where the control
	// server can't reach IPv6. Nil asks none.
	Peers PeerLooks
	// ReadFor bounds reading public DNS and asking other servers to look, which
	// a commit does while it holds DNS leases; zero is readFor.
	ReadFor time.Duration
}

// readFor is how long a check of a change waits for public DNS and other
// servers' looks: well inside a DNS lease's 45 s, which leaves 35 s to its
// holder, so the commit has its time.
const readFor = 15 * time.Second

func (g *Guard) readFor() time.Duration {
	if g.ReadFor > 0 {
		return g.ReadFor
	}
	return readFor
}

// errReadLate is a reading of public DNS that didn't come back in time.
var errReadLate = errors.New("it didn't answer in time")

// errSuperseded is a reading another took the place of while a change was
// checked.
var errSuperseded = errors.New("it was read again while this was checked")

// PeerLooks are the fleet's agents, as the guard asks one to look at another
// server over IPv6 (ADR 0147, slice 2).
type PeerLooks interface {
	// LooksFleet says server is connected and its agent looks when asked.
	LooksFleet(server string) bool
	// Look has looker's agent look at domain at address, at each of paths, and
	// says whether it was served there.
	Look(ctx context.Context, looker, domain string, address netip.Addr, paths []string) (bool, error)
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
	scopes := map[string]scopeSet{}
	for _, d := range snap.domains {
		scopes[d.name] = g.scopesOf(ctx, d)
	}
	ev := g.gather(ctx, snap, scopes)
	g.observe(&ev)
	return decide(snap, ev, g.now(), g.names()), nil
}

// Hold takes the leases of every record set the edits touch, reads each live,
// and runs commit with the judge its transaction calls. The judge always reads
// what the change touches again, from that transaction, even where nothing was
// touched before: a domain it touches now that wasn't held, or one held at
// another scope, is stale, and nothing changes.
func (g *Guard) Hold(ctx context.Context, edits []revision.FleetEdit, commit func(ctx context.Context, judge func(context.Context, *store.Tx) (*revision.FleetOutage, error)) error) error {
	var snap snapshot
	if err := g.DB.View(ctx, func(tx *store.Tx) (err error) {
		snap, err = g.snapshot(ctx, tx, edits)
		return err
	}); err != nil {
		return err
	}
	// Every scope a domain is read at is held: its receipts' and those it's
	// published at after the change.
	held := map[string]scopeSet{}
	publishers := map[string][]string{}
	for _, d := range snap.domains {
		held[d.name] = g.scopesOf(ctx, d)
		publishers[d.name] = d.publishers
	}
	names := snap.names()
	var fences []func(context.Context, *store.Tx) error
	var hold func(ctx context.Context, i int) error
	hold = func(ctx context.Context, i int) error {
		if i < len(names) {
			if len(held[names[i]].read) == 0 {
				return hold(ctx, i+1)
			}
			return g.DNS.Hold(ctx, names[i], held[names[i]].read, func(ctx context.Context, fence func(context.Context, *store.Tx) error) error {
				fences = append(fences, fence)
				return hold(ctx, i+1)
			})
		}
		// Under every lease: where each domain is published is found again, and
		// must be where it was held; then DNS and the ingresses are read.
		for _, d := range snap.domains {
			if again := g.scopesOf(ctx, d); !again.same(held[d.name]) {
				return stale(d.name)
			}
		}
		ev := g.gather(ctx, snap, held)
		return commit(ctx, func(ctx context.Context, tx *store.Tx) (*revision.FleetOutage, error) {
			for _, f := range fences {
				if err := f(ctx, tx); err != nil {
					return nil, err
				}
			}
			// What the change touches, read again in its own transaction: the same
			// domains, each read where it was held.
			again, err := g.snapshot(ctx, tx, edits)
			if err != nil {
				return nil, err
			}
			if !slices.Equal(again.names(), names) {
				changed := slices.DeleteFunc(again.names(), func(n string) bool { return slices.Contains(names, n) })
				if len(changed) == 0 {
					changed = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(again.names(), n) })
				}
				return nil, stale(changed[0])
			}
			for _, d := range again.domains {
				want := held[d.name]
				if !slices.Equal(d.publishers, publishers[d.name]) || slices.ContainsFunc(g.receiptScopes(d), func(sc DNSScope) bool {
					return !slices.ContainsFunc(want.read, func(h DNSScope) bool { return h.key() == sc.key() })
				}) {
					return nil, stale(d.name)
				}
			}
			if len(again.domains) == 0 {
				return nil, nil
			}
			now := ev
			// A domain's public DNS read again since this change's reading, by
			// anyone, has superseded it: it proves nothing (ADR 0147).
			if len(ev.owner) > 0 {
				now.owner = maps.Clone(ev.owner)
				for name, r := range now.owner {
					stored, err := tx.OwnerDNS(ctx, name)
					if err != nil {
						return nil, err
					}
					if r.err == nil && stored.Checked != r.reading.Checked {
						now.owner[name] = ownerRead{err: errSuperseded}
					}
				}
			}
			g.observe(&now)
			return decide(again, now, g.now(), g.names()), nil
		})
	}
	return hold(ctx, 0)
}

func stale(domain string) error {
	return fault.New(revision.ErrStale, "%s's DNS changed while this change was checked, so nothing changed. Apply it again", domain)
}

// scopeSet is where a domain's records are read: at each receipt's scope, and
// at the scope each publisher puts it at after the change, as found; failed are
// the publishers whose scope couldn't be found.
type scopeSet struct {
	read, after []DNSScope
	failed      []string
}

// same says two reads of where a domain is published agree, scope by scope.
func (s scopeSet) same(o scopeSet) bool {
	keys := func(in []DNSScope) []string {
		out := make([]string, 0, len(in))
		for _, sc := range in {
			out = append(out, sc.key())
		}
		return out
	}
	return slices.Equal(keys(s.read), keys(o.read)) && slices.Equal(keys(s.after), keys(o.after)) && slices.Equal(s.failed, o.failed)
}

// scopesOf finds where d is published now and after the change.
func (g *Guard) scopesOf(ctx context.Context, d *domain) scopeSet {
	var out scopeSet
	add := func(in []DNSScope, sc DNSScope) []DNSScope {
		if slices.ContainsFunc(in, func(h DNSScope) bool { return h.key() == sc.key() }) {
			return in
		}
		return append(in, sc)
	}
	for _, sc := range g.receiptScopes(d) {
		out.read = add(out.read, sc)
	}
	for _, provider := range d.publishers {
		sc, err := g.DNS.ScopeOf(ctx, provider, d.name)
		if err != nil {
			out.failed = append(out.failed, provider)
			continue
		}
		out.read, out.after = add(out.read, sc), add(out.after, sc)
	}
	byKey := func(a, b DNSScope) int { return strings.Compare(a.key(), b.key()) }
	slices.SortFunc(out.read, byKey)
	slices.SortFunc(out.after, byKey)
	slices.Sort(out.failed)
	return out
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
	// Other servers' looks over IPv6 are evidence of this check alone, taken
	// for it, and matched by exact key as the record keeper's own are.
	ev.looks = append(ev.looks, ev.peerLooks...)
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

// gather reads the evidence the decision needs at the scopes found for each
// domain, but for what the record keeper holds in memory, which observe reads as
// the decision is made.
func (g *Guard) gather(ctx context.Context, snap snapshot, scopes map[string]scopeSet) evidence {
	ev := evidence{
		domains:  map[string]domainEvidence{},
		statuses: map[string]statusRead{},
		live:     map[scopeKey]liveRead{},
	}
	servers := map[string]bool{}
	for _, d := range snap.domains {
		set := scopes[d.name]
		de := domainEvidence{after: map[scopeKey]bool{}, failed: slices.Clone(set.failed)}
		for _, sc := range set.read {
			k := scopeKeyOf(d.name, sc)
			de.scopes = append(de.scopes, k)
			if _, ok := ev.live[k]; ok {
				continue
			}
			recs, err := g.DNS.Read(ctx, sc, d.name)
			ev.live[k] = liveRead{records: recs, err: err, display: sc.Display}
		}
		for _, sc := range set.after {
			de.after[scopeKeyOf(d.name, sc)] = true
		}
		if g.Entry != nil {
			de.entryAt = g.now()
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
	g.readSlow(ctx, snap, servers, &ev)
	return ev
}

// readSlow reads, side by side and under one deadline, what takes as long as
// others answer: the public DNS of each domain whose records its owner keeps,
// other servers' looks over IPv6, and each surviving server's fleet status. A
// commit does this while it holds DNS leases, so the deadline leaves it its
// time inside them, and nothing waits past it: what isn't in by then proves
// nothing, and says it didn't answer in time.
func (g *Guard) readSlow(ctx context.Context, snap snapshot, servers map[string]bool, ev *evidence) {
	slow, cancel := context.WithTimeout(ctx, g.readFor())
	defer cancel()
	var mu sync.Mutex
	owner := map[string]ownerRead{}
	statuses := map[string]statusRead{}
	var looked map[[2]string]bool
	var proofs []fleetingress.LookProof
	lookedDone := false
	var wg sync.WaitGroup
	for _, d := range snap.domains {
		if d.records != recordsOwner {
			continue
		}
		if g.Owner == nil {
			owner[d.name] = ownerRead{err: errors.New("nothing reads DNS")}
			continue
		}
		wg.Go(func() {
			got, err := g.Owner(slow, d.name)
			if slow.Err() != nil {
				err = errReadLate
			}
			mu.Lock()
			defer mu.Unlock()
			owner[d.name] = ownerRead{reading: got.Stored, authoritative: got.Authoritative, err: err}
		})
	}
	for s := range servers {
		if g.Status == nil {
			statuses[s] = statusRead{err: errors.New("no fleet status")}
			continue
		}
		wg.Go(func() {
			res, at, err := g.Status(slow, s)
			if slow.Err() != nil {
				err = errReadLate
			}
			mu.Lock()
			defer mu.Unlock()
			statuses[s] = statusRead{result: res, at: at, err: err}
		})
	}
	wg.Go(func() {
		l, p := g.lookOver6(slow, snap)
		mu.Lock()
		defer mu.Unlock()
		looked, proofs, lookedDone = l, p, true
	})
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-slow.Done():
	}
	mu.Lock()
	defer mu.Unlock()
	ev.owner = maps.Clone(owner)
	for _, d := range snap.domains {
		if _, ok := ev.owner[d.name]; !ok && d.records == recordsOwner {
			ev.owner[d.name] = ownerRead{err: errReadLate}
		}
	}
	for s := range servers {
		r, ok := statuses[s]
		if !ok {
			r = statusRead{err: errReadLate}
		}
		ev.statuses[s] = r
	}
	if lookedDone {
		ev.lookedOver6, ev.peerLooks = looked, slices.Clone(proofs)
	}
}

// snapshot reads, in tx, the fleet domains the edits touch and what they hold:
// their routes before and after, the receipts of what Dockwell wrote for them,
// the writes it began and hasn't settled, and each route's service's servers
// before and after. A domain is touched when its serving set shrinks, through a
// route's servers or spec, its service's placement or run intent, or a cordon
// of a server its entry sends to; or when where or how it's published changes.
// It guards every domain a fleet route serves before the change, whoever keeps
// its records: Dockwell, the change that releases them included, the owner, or
// someone by hand.
func (g *Guard) snapshot(ctx context.Context, tx *store.Tx, edits []revision.FleetEdit) (snapshot, error) {
	byRoute := map[string]*revision.FleetEdit{}
	type svcKey struct{ env, name string }
	bySvc := map[svcKey]*revision.FleetEdit{}
	removingEntry := map[string]bool{}
	cordoned := map[string]bool{}
	hosts := map[string]map[string]string{}
	for i := range edits {
		ed := &edits[i]
		switch ed.Ref.Kind {
		case "fleet.entry":
			removingEntry[strings.ToLower(ed.Ref.Name)] = ed.After == nil
		case "route":
			byRoute[ed.ID] = ed
		case "service":
			bySvc[svcKey{ed.Ref.Scope, ed.Ref.Name}] = ed
		case "server.host":
			before, _ := ed.Before.(*resourcev1.ServerHost)
			after, _ := ed.After.(*resourcev1.ServerHost)
			if after.GetCordoned() && !before.GetCordoned() {
				cordoned[ed.Ref.Scope] = true
			}
			hosts[ed.Ref.Scope] = after.GetLabels()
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
			d = &domain{name: name, replicasBefore: map[string][]string{}, replicasAfter: map[string][]string{}, cordoned: cordoned, hosts: hosts}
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
		if d.records = d.recordsBy(); d.records == recordsNone {
			continue
		}
		d.removeEntry = removingEntry[d.name]
		shrinks, byHost := d.removeEntry, false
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
			} else if slices.ContainsFunc(r.placed, func(s string) bool { _, edited := hosts[s]; return edited }) {
				byHost = true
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
		if !shrinks && !byHost {
			continue
		}
		d.byHost = !shrinks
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
	// Anything about how it serves, its port, service and paths among it, is
	// what an ingress's status was of: a route that serves differently after the
	// change is proven again.
	if !proto.Equal(serves(r.before), serves(r.after)) {
		return true
	}
	before, after := r.before.GetPublish(), r.after.GetPublish()
	if proto.Equal(before, after) {
		return false
	}
	return !onlyAdds(before, after)
}

// onlyAdds says a publishing change keeps where and how the domain is published,
// and only adds a destination, as a move's Start does, publishing there beside
// its source, which keeps serving: it takes nothing away. It's by construction:
// with the move put back as it was, the rest must be exactly as before.
func onlyAdds(before, after *resourcev1.RoutePublish) bool {
	if before.GetProvider() == "" || after == nil || before.GetMove() != nil && !proto.Equal(before.GetMove(), after.GetMove()) {
		return false
	}
	rest := proto.CloneOf(after)
	rest.Move = proto.CloneOf(before.GetMove())
	return proto.Equal(rest, before)
}

// lost says some server of before isn't in after.
func lost(before, after []string) bool {
	return slices.ContainsFunc(before, func(s string) bool { return !slices.Contains(after, s) })
}

// lookOver6 has another server of the fleet look at each server that serves a
// domain after the change over IPv6, where the control server can't reach IPv6
// (ADR 0147, slice 2): twice in a row, as the record keeper's own looks prove.
// It asks only now, while the guard checks a change, never in steady state, and
// what they find is evidence of this check alone, each look of one address at
// the paths the domain answers at after the change, to be matched by exact key.
// Who looks is a server leaving the domain first, then any other with a global
// IPv6 address whose agent looks; a server without IPv6, or an agent that
// doesn't look, is never asked. It says which servers, by domain, were looked
// at, and the evidence of each that two looks in a row found served.
func (g *Guard) lookOver6(ctx context.Context, snap snapshot) (map[[2]string]bool, []fleetingress.LookProof) {
	if g.Peers == nil || g.Records == nil || g.Records.Addresses == nil || !g.Records.IPv6Unchecked() {
		return nil, nil
	}
	addresses := g.Records.Addresses()
	global6 := func(s string) bool {
		a := addressOf(evidence{addresses: addresses}, s, 6)
		return a.IsValid() && a.IsGlobalUnicast() && !a.IsPrivate()
	}
	var others []string
	for s := range addresses {
		others = append(others, s)
	}
	slices.Sort(others)
	type ask struct {
		domain, server string
		address        netip.Addr
		paths, lookers []string
	}
	var asks []ask
	for _, d := range snap.domains {
		before, after := d.serving(false), d.serving(true)
		paths := lookKeyOf(d, "", 6, netip.Addr{}).paths
		for _, s := range after {
			address := addressOf(evidence{addresses: addresses}, s, 6)
			if !address.IsValid() {
				continue
			}
			var lookers []string
			for _, l := range slices.Concat(slices.DeleteFunc(slices.Clone(before), func(x string) bool { return slices.Contains(after, x) }), others) {
				if l != s && !slices.Contains(lookers, l) && global6(l) && g.Peers.LooksFleet(l) {
					lookers = append(lookers, l)
				}
			}
			asks = append(asks, ask{domain: d.name, server: s, address: address, paths: paths, lookers: lookers})
		}
	}
	var mu sync.Mutex
	looked := map[[2]string]bool{}
	var proofs []fleetingress.LookProof
	var wg sync.WaitGroup
	for _, a := range asks {
		wg.Go(func() {
			for _, l := range a.lookers {
				var at []time.Time
				serving, err := g.Peers.Look(ctx, l, a.domain, a.address, a.paths)
				if err != nil {
					continue
				}
				if serving {
					at = append(at, g.now())
					if serving, err = g.Peers.Look(ctx, l, a.domain, a.address, a.paths); err == nil && serving {
						at = append(at, g.now())
					}
				}
				mu.Lock()
				looked[[2]string{a.domain, a.server}] = true
				if len(at) == 2 {
					proofs = append(proofs, fleetingress.LookProof{Server: a.server, Domain: a.domain, Family: fleetingress.IPv6, Address: a.address, Paths: slices.Clone(a.paths), At: at})
				}
				mu.Unlock()
				return
			}
		})
	}
	wg.Wait()
	return looked, proofs
}
