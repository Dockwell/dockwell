// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetguard is the control plane's side of the fleet guard (ADR 0147):
// what a change would cost each fleet domain it touches, from what's shown to
// serve, what each ingress reaches, and what DNS holds, read live.
//
// It's conservative by construction. Whatever it can't show counts against the
// change: a family it can't show is gone stays protected, a server it can't show
// serves through what survives the change isn't proven, and a read that fails or
// is too old proves nothing.
package fleetguard

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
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
	// Hold takes the leases of A and AAAA at name in each scope, in order, and runs
	// fn with a fence that a commit's transaction calls: it fails once any lease is
	// no longer the holder's, and releases them as the transaction commits.
	Hold(ctx context.Context, name string, scopes []DNSScope, fn func(ctx context.Context, fence func(context.Context, *store.Tx) error) error) error
}

// Guard is a revision.FleetProver.
type Guard struct {
	DB      *store.DB
	Decoder fleetingress.Decoder
	// Records holds each server's evidence, and its addresses and entries.
	Records *fleetingress.Records
	// Status reads an ingress server's fleet status, no older than the bound.
	Status func(ctx context.Context, server string) (*agentv1.FleetStatusResult, time.Time, error)
	DNS    LiveDNS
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

func (g *Guard) name(id string) string {
	if g.Names != nil {
		if n := g.Names()[id]; n != "" {
			return n
		}
	}
	return id
}

// route is one route of a fleet domain, before and after the change.
type route struct {
	id, environment, name string
	before, after         *resourcev1.Route
	placed, servers       []string
}

// domain is a fleet domain the change touches.
type domain struct {
	name   string
	routes []*route
	// receipts are what Dockwell wrote for its routes.
	receipts []store.CloudflareRecord
	// replicas are each route's service's servers before and after, by route ID.
	replicasBefore, replicasAfter map[string][]string
}

// Outage is what the edits would cost each fleet domain they touch, read live
// under no lease, as planning asks.
func (g *Guard) Outage(ctx context.Context, edits []revision.FleetEdit) (*revision.FleetOutage, error) {
	domains, err := g.touched(ctx, edits)
	if err != nil || len(domains) == 0 {
		return nil, err
	}
	out := &revision.FleetOutage{}
	for _, d := range domains {
		scopes := g.scopes(ctx, d)
		live := map[DNSScope]liveRead{}
		for _, sc := range scopes.all {
			recs, err := g.DNS.Read(ctx, sc, d.name)
			live[sc] = liveRead{records: recs, err: err}
		}
		g.judge(ctx, d, scopes, live, out)
	}
	return out, nil
}

// Hold takes the leases of every record set the edits touch, reads each live,
// and runs commit with what the change would cost.
func (g *Guard) Hold(ctx context.Context, edits []revision.FleetEdit, commit func(ctx context.Context, outage *revision.FleetOutage, fence func(context.Context, *store.Tx) error) error) error {
	domains, err := g.touched(ctx, edits)
	if err != nil {
		return err
	}
	if len(domains) == 0 {
		return commit(ctx, nil, func(context.Context, *store.Tx) error { return nil })
	}
	slices.SortFunc(domains, func(a, b *domain) int { return strings.Compare(a.name, b.name) })
	outage := &revision.FleetOutage{}
	var fences []func(context.Context, *store.Tx) error
	var hold func(ctx context.Context, i int) error
	hold = func(ctx context.Context, i int) error {
		if i == len(domains) {
			return commit(ctx, outage, func(ctx context.Context, tx *store.Tx) error {
				for _, f := range fences {
					if err := f(ctx, tx); err != nil {
						return err
					}
				}
				return nil
			})
		}
		d := domains[i]
		scopes := g.scopes(ctx, d)
		read := func(ctx context.Context) {
			live := map[DNSScope]liveRead{}
			for _, sc := range scopes.all {
				recs, err := g.DNS.Read(ctx, sc, d.name)
				live[sc] = liveRead{records: recs, err: err}
			}
			g.judge(ctx, d, scopes, live, outage)
		}
		if len(scopes.all) == 0 {
			read(ctx)
			return hold(ctx, i+1)
		}
		return g.DNS.Hold(ctx, d.name, scopes.all, func(ctx context.Context, fence func(context.Context, *store.Tx) error) error {
			read(ctx)
			fences = append(fences, fence)
			return hold(ctx, i+1)
		})
	}
	return hold(ctx, 0)
}

// touched reads the fleet domains the edits touch: one whose serving set shrinks,
// through a route's servers or its service's, or whose publishing changes. Slice
// 1 guards domains whose records Dockwell keeps; records you keep, and records
// Dockwell doesn't keep, are slice 2's.
func (g *Guard) touched(ctx context.Context, edits []revision.FleetEdit) ([]*domain, error) {
	byRoute := map[string]*revision.FleetEdit{}
	type svcKey struct{ env, name string }
	bySvc := map[svcKey]*revision.FleetEdit{}
	for i := range edits {
		ed := &edits[i]
		switch ed.Ref.Kind {
		case "route":
			byRoute[ed.ID] = ed
		case "service":
			bySvc[svcKey{ed.Ref.Scope, ed.Ref.Name}] = ed
		}
	}
	all := map[string]*domain{}
	shrinks := map[string]bool{}
	err := g.DB.View(ctx, func(tx *store.Tx) error {
		stored, err := tx.ListKind(ctx, "route")
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		add := func(r *route) {
			name := strings.ToLower(routeDomainOf(r))
			if name == "" {
				return
			}
			d := all[name]
			if d == nil {
				d = &domain{name: name, replicasBefore: map[string][]string{}, replicasAfter: map[string][]string{}}
				all[name] = d
			}
			d.routes = append(d.routes, r)
		}
		for i := range stored {
			s := &stored[i]
			seen[s.ID] = true
			var before *resourcev1.Route
			var placed []string
			if s.Spec != nil {
				spec, err := g.Decoder.Decode(ctx, tx, store.InRevision(s.ID, s.Kind, s.Revision), s.Spec)
				if err != nil {
					return err
				}
				before, _ = spec.(*resourcev1.Route)
				if placed, err = tx.Placement(ctx, s.ID, s.Revision); err != nil {
					return err
				}
			}
			r := &route{id: s.ID, environment: s.Scope, name: s.Name, before: before, after: before, placed: placed, servers: placed}
			if ed, ok := byRoute[s.ID]; ok {
				r.after, _ = ed.After.(*resourcev1.Route)
				r.servers = ed.Servers
			}
			if r.before == nil && r.after == nil {
				continue
			}
			add(r)
		}
		for id, ed := range byRoute {
			if seen[id] {
				continue
			}
			after, _ := ed.After.(*resourcev1.Route)
			if after != nil {
				add(&route{id: id, environment: ed.Ref.Scope, name: ed.Ref.Name, after: after, servers: ed.Servers})
			}
		}
		for name, d := range all {
			fleet := false
			for _, r := range d.routes {
				fleet = fleet || r.before.GetFleet() != nil
			}
			if !fleet {
				delete(all, name)
				continue
			}
			for _, r := range d.routes {
				svc := cmp.Or(r.before.GetService(), r.after.GetService())
				var before []string
				if row, err := tx.GetResource(ctx, "service", r.environment, svc); err == nil && row.Spec != nil {
					if before, err = tx.Placement(ctx, row.ID, row.Revision); err != nil {
						return err
					}
				}
				after := before
				if ed, ok := bySvc[svcKey{r.environment, svc}]; ok {
					after = ed.Servers
					if ed.After == nil {
						after = nil
					}
				}
				d.replicasBefore[r.id], d.replicasAfter[r.id] = before, after
				if r.after.GetService() != r.before.GetService() && r.before != nil && r.after != nil {
					d.replicasAfter[r.id] = nil
					if row, err := tx.GetResource(ctx, "service", r.environment, r.after.GetService()); err == nil && row.Spec != nil {
						if d.replicasAfter[r.id], err = tx.Placement(ctx, row.ID, row.Revision); err != nil {
							return err
						}
					}
				}
				if shrinksRoute(r) || lost(before, d.replicasAfter[r.id]) {
					shrinks[name] = true
				}
				rows, err := tx.CloudflareRecordsOf(ctx, r.id)
				if err != nil {
					return err
				}
				for i := range rows {
					if row := &rows[i]; (row.Type == "A" || row.Type == "AAAA") && strings.EqualFold(row.Name, d.name) {
						d.receipts = append(d.receipts, *row)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []*domain
	for name, d := range all {
		if !shrinks[name] || ownerKept(d) {
			continue
		}
		// A change after which no route publishes the domain at all isn't a
		// departure: the domain stops being served, as its plan says.
		if !slices.ContainsFunc(d.routes, func(r *route) bool { return r.after != nil && strings.EqualFold(r.after.GetDomain(), d.name) }) {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func routeDomainOf(r *route) string {
	if r.before != nil {
		return r.before.GetDomain()
	}
	return r.after.GetDomain()
}

// ownerKept says the domain's records are the owner's, kept by hand or by you:
// slice 2 guards those.
func ownerKept(d *domain) bool {
	for _, r := range d.routes {
		rt := cmp.Or(r.after, r.before)
		if rt.GetFleet().GetOwnerDns() || rt.GetPublish().GetProvider() == "" {
			return true
		}
	}
	return false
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
	if !strings.EqualFold(r.before.GetDomain(), r.after.GetDomain()) || (r.before.GetFleet() == nil) != (r.after.GetFleet() == nil) {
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
// beside its source: it takes nothing away.
func onlyAdds(before, after *resourcev1.RoutePublish) bool {
	if before.GetProvider() != after.GetProvider() || before.GetWay() != after.GetWay() || before.GetTunnel() != after.GetTunnel() ||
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

// scopeSet is where a domain is published, now and after the change.
type scopeSet struct {
	all, after []DNSScope
	// failed are the providers whose scope couldn't be read, in words.
	failed []string
}

func (g *Guard) scopes(ctx context.Context, d *domain) scopeSet {
	var s scopeSet
	addTo := func(list *[]DNSScope, sc DNSScope) {
		if !slices.Contains(*list, sc) {
			*list = append(*list, sc)
		}
	}
	for i := range d.receipts {
		row := &d.receipts[i]
		if row.State == store.CloudflareGone {
			continue
		}
		sc := DNSScope{Provider: row.Provider, Kind: cmp.Or(row.ProviderKind, dnsprovider.Cloudflare), ZoneID: row.ZoneID, Display: dnsprovider.DisplayName(cmp.Or(row.ProviderKind, dnsprovider.Cloudflare))}
		addTo(&s.all, sc)
	}
	for _, r := range d.routes {
		if r.after == nil || !strings.EqualFold(r.after.GetDomain(), d.name) {
			continue
		}
		pub := r.after.GetPublish()
		for _, provider := range []string{pub.GetProvider(), pub.GetMove().GetProvider()} {
			if provider == "" {
				continue
			}
			sc, err := g.DNS.ScopeOf(ctx, provider, d.name)
			if err != nil {
				s.failed = append(s.failed, provider)
				continue
			}
			addTo(&s.all, sc)
			addTo(&s.after, sc)
		}
	}
	slices.SortFunc(s.all, func(a, b DNSScope) int { return strings.Compare(a.Kind+a.ZoneID, b.Kind+b.ZoneID) })
	return s
}

type liveRead struct {
	records []LiveRecord
	err     error
}

// judge works out what the change costs d, and adds it to out.
func (g *Guard) judge(ctx context.Context, d *domain, scopes scopeSet, live map[DNSScope]liveRead, out *revision.FleetOutage) {
	beforeSet, afterSet := servingSets(d)
	addresses := map[string][]netip.Addr{}
	if g.Records != nil && g.Records.Addresses != nil {
		addresses = g.Records.Addresses()
	}
	var entry4, entry6 bool
	if g.Records != nil && g.Records.External != nil {
		entry4, entry6, _ = g.Records.External(ctx, d.name)
	}
	paths := pathsOf(d)
	// The families it must protect, and those it protects only as it can't tell.
	protect := map[int]bool{}
	uncertain := map[int]string{}
	for i := range d.receipts {
		row := &d.receipts[i]
		f := familyOfType(row.Type)
		switch row.State {
		case store.CloudflarePublished:
			protect[f] = true
		case store.DNSWriting, store.DNSUnsure, store.CloudflareWithdrawing, store.CloudflareUnreadable, store.CloudflareChanged:
			protect[f] = true
			if uncertain[f] == "" {
				uncertain[f] = fmt.Sprintf("Dockwell can't tell whether %s's %s record for %s at %s is live", d.name, row.Type, g.name(row.ServerID), dnsprovider.DisplayName(row.ProviderKind))
			}
		}
	}
	for sc, r := range live {
		if r.err != nil {
			for _, f := range []int{4, 6} {
				protect[f] = true
				if uncertain[f] == "" {
					uncertain[f] = fmt.Sprintf("Dockwell can't read %s's records at %s", d.name, sc.Display)
				}
			}
			continue
		}
		for _, rec := range r.records {
			protect[familyOfType(rec.Type)] = true
		}
	}
	for _, p := range scopes.failed {
		for _, f := range []int{4, 6} {
			protect[f] = true
			if uncertain[f] == "" {
				uncertain[f] = fmt.Sprintf("Dockwell can't reach %s, which publishes %s", p, d.name)
			}
		}
	}
	if entry4 {
		protect[4] = true
	}
	if entry6 {
		protect[6] = true
	}
	for _, f := range []int{4, 6} {
		if !protect[f] {
			continue
		}
		entryOwns := f == 4 && entry4 || f == 6 && entry6
		var why []string
		proven := false
		for _, s := range afterSet {
			reason := g.provenServer(ctx, d, s, f, entryOwns, scopes, live, addresses, paths)
			if reason == "" {
				proven = true
				break
			}
			why = append(why, reason)
		}
		if proven {
			continue
		}
		gap := revision.FleetGap{Domain: d.name, Family: f}
		family := revision.FamilyName(f)
		switch {
		case len(afterSet) == 0:
			gap.Reason, gap.Message = "no_server", fmt.Sprintf("No server would be left serving %s.", d.name)
		case f == 6 && g.Records != nil && g.Records.IPv6Unchecked():
			gap.Reason, gap.Message = "ipv6_unchecked", fmt.Sprintf("Dockwell can't check IPv6 from the control server, so no server is shown to serve %s over IPv6.", d.name)
		default:
			gap.Reason = reasonOf(why[0])
			gap.Message = fmt.Sprintf("No other server is shown to serve %s over %s: %s.", d.name, family, strings.TrimPrefix(why[0], gap.Reason+":"))
		}
		if u := uncertain[f]; u != "" {
			gap.Reason = "uncertain"
			gap.Message = fmt.Sprintf("%s, and no other server is shown to serve it over %s.", u, family)
		}
		out.Gaps = append(out.Gaps, gap)
	}
	// Each leaving server's records, and how long caches may keep them.
	for _, s := range beforeSet {
		if slices.Contains(afterSet, s) {
			continue
		}
		for sc, r := range live {
			for _, rec := range r.records {
				row := receiptOf(d, sc, s, rec)
				if row == nil {
					continue
				}
				l := revision.FleetLeaving{Domain: d.name, Family: familyOfType(rec.Type), Server: s, ServerName: g.name(s), Address: rec.Content, TTL: rec.TTL, Proxied: rec.Proxied}
				if rec.Proxied {
					l.TTL = 0
				}
				out.Leaving = append(out.Leaving, l)
			}
		}
	}
}

// reasonOf is a reason's code, before its colon.
func reasonOf(why string) string {
	code, _, _ := strings.Cut(why, ":")
	return code
}

// provenServer says why s isn't shown to serve d over family f after the change,
// as "code:words", or "" where it is.
func (g *Guard) provenServer(ctx context.Context, d *domain, s string, f int, entryOwns bool, scopes scopeSet, live map[DNSScope]liveRead, addresses map[string][]netip.Addr, paths []string) string {
	name := g.name(s)
	family := fleetingress.IPv4
	if f == 6 {
		family = fleetingress.IPv6
	}
	var address netip.Addr
	for _, a := range addresses[s] {
		if a.Unmap().Is4() == (f == 4) {
			address = a.Unmap()
			break
		}
	}
	if !address.IsValid() {
		return fmt.Sprintf("no_address:%s has no %s address", name, revision.FamilyName(f))
	}
	if g.Records == nil {
		return fmt.Sprintf("not_shown:%s hasn't been looked at", name)
	}
	if _, ok := g.Records.Proven(s, d.name, family, address, paths); !ok {
		return fmt.Sprintf("not_shown:%s hasn't passed two looks over %s in the last %d s", name, revision.FamilyName(f), int(fleetingress.ProvenFor/time.Second))
	}
	if why := g.upstreams(ctx, d, s); why != "" {
		return why
	}
	if entryOwns {
		return ""
	}
	for _, sc := range scopes.after {
		r := live[sc]
		if r.err != nil {
			return fmt.Sprintf("record_not_live:Dockwell can't read %s's records at %s", d.name, sc.Display)
		}
		if !slices.ContainsFunc(r.records, func(rec LiveRecord) bool {
			row := receiptOf(d, sc, s, rec)
			return row != nil && row.State == store.CloudflarePublished
		}) {
			return fmt.Sprintf("record_not_live:%s's %s record isn't live at %s", name, recordType(f), sc.Display)
		}
	}
	return ""
}

// upstreams says why s has no verified upstream, after the change, for some route
// of d, as "no_upstream:words", or "" where it has one for each. An upstream is
// verified when s's own fleet status, read within ProvenFor, lists it healthy,
// not draining, and reachable, on a replica the change keeps.
func (g *Guard) upstreams(ctx context.Context, d *domain, s string) string {
	name := g.name(s)
	if g.Status == nil {
		return fmt.Sprintf("no_upstream:%s's fleet status can't be read", name)
	}
	status, at, err := g.Status(ctx, s)
	if err != nil || status == nil || g.now().Sub(at) > fleetingress.ProvenFor {
		return fmt.Sprintf("no_upstream:%s's fleet status can't be read now", name)
	}
	for _, r := range d.routes {
		if r.after == nil || !strings.EqualFold(r.after.GetDomain(), d.name) {
			continue
		}
		kept := func(server string) bool {
			return slices.Contains(d.replicasBefore[r.id], server) && slices.Contains(d.replicasAfter[r.id], server)
		}
		fleet := r.after.GetFleet() != nil
		ok := slices.ContainsFunc(status.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool {
			if u.GetEnvironment() != r.environment || u.GetName() != r.name || !u.GetHealthy() || u.GetDraining() {
				return false
			}
			at := cmp.Or(u.GetServerId(), s)
			if at != s && (!fleet || u.GetAddress() == "" && !u.GetFleetAddressReady()) {
				return false
			}
			return kept(at)
		})
		if !ok {
			return fmt.Sprintf("no_upstream:%s reaches no replica of %s that this change keeps", name, cmp.Or(r.after.GetService(), r.name))
		}
	}
	return ""
}

// servingSets are the servers on every route of d that publishes it, before and
// after the change.
func servingSets(d *domain) (before, after []string) {
	first := [2]bool{true, true}
	for _, r := range d.routes {
		if r.before != nil && strings.EqualFold(r.before.GetDomain(), d.name) {
			before = intersect(before, r.placed, &first[0])
		}
		if r.after != nil && strings.EqualFold(r.after.GetDomain(), d.name) {
			after = intersect(after, r.servers, &first[1])
		}
	}
	return before, after
}

func intersect(acc, with []string, first *bool) []string {
	if *first {
		*first = false
		out := slices.Clone(with)
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.DeleteFunc(acc, func(s string) bool { return !slices.Contains(with, s) })
}

// pathsOf are the paths of d's fleet routes as they are, as its looks GET them.
func pathsOf(d *domain) []string {
	var out []string
	for _, r := range d.routes {
		if r.before.GetFleet() != nil && strings.EqualFold(r.before.GetDomain(), d.name) && !slices.Contains(out, r.before.GetPath()) {
			out = append(out, r.before.GetPath())
		}
	}
	slices.Sort(out)
	return out
}

// receiptOf is s's receipt in sc that rec is, by its provider's identity: the
// provider's own ID where it keeps one, the value, the TTL, and Cloudflare's
// proxied flag. A receipt alone proves nothing: only one that matches a record
// read live counts.
func receiptOf(d *domain, sc DNSScope, s string, rec LiveRecord) *store.CloudflareRecord {
	for i := range d.receipts {
		row := &d.receipts[i]
		if row.ServerID != s || row.Type != rec.Type || row.ZoneID != sc.ZoneID || cmp.Or(row.ProviderKind, dnsprovider.Cloudflare) != sc.Kind {
			continue
		}
		if row.State != store.CloudflarePublished {
			continue
		}
		id := row.ID
		if dnsprovider.IsGuarded(sc.Kind) {
			id = row.ProviderRecordID
		}
		if id != rec.ID || row.TTL != rec.TTL || !sameAddress(row.Content, rec.Content) {
			continue
		}
		if sc.Kind == dnsprovider.Cloudflare && row.Proxied != rec.Proxied {
			continue
		}
		return row
	}
	return nil
}

func sameAddress(a, b string) bool {
	x, err1 := netip.ParseAddr(a)
	y, err2 := netip.ParseAddr(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return x.Unmap() == y.Unmap()
}

func familyOfType(t string) int {
	if t == "AAAA" {
		return 6
	}
	return 4
}

func recordType(f int) string {
	if f == 6 {
		return "AAAA"
	}
	return "A"
}
