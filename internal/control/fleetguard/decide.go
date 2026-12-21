// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// The decision (ADR 0147). Everything here is pure: what a change would cost
// each fleet domain it touches is a function of the store's snapshot, the
// evidence and the time, and nothing else. Each requirement is an exact key;
// whatever doesn't match one is unknown, and unknown refuses.

// snapshot is what the store says of the fleet domains a change touches.
type snapshot struct{ domains []*domain }

// domain is one fleet domain a change touches.
type domain struct {
	name   string
	routes []*route
	// receipts are what Dockwell wrote for its routes; intents the writes of them
	// it began and hasn't settled.
	receipts []store.CloudflareRecord
	intents  int
	// replicasBefore and replicasAfter are each route's service's servers, by
	// route ID; after is nil where the service stops.
	replicasBefore, replicasAfter map[string][]string
	// publishers are the connections it's published through after the change.
	publishers []string
	// cordoned are the servers the change cordons, and byCordon says a cordon is
	// all that touches the domain: it shrinks only what an entry sends to.
	cordoned map[string]bool
	byCordon bool
}

// route is one route of a fleet domain, before and after the change.
type route struct {
	id, environment, name string
	before, after         *resourcev1.Route
	placed, servers       []string
}

// publishes says the route answers for name after the change.
func (r *route) publishes(name string) bool {
	return r.after != nil && strings.EqualFold(r.after.GetDomain(), name)
}

// keptByDockwell says Dockwell keeps the domain's records before the change: a
// fleet route publishes it through a provider, and none of it is the owner's.
func (d *domain) keptByDockwell() bool {
	fleet := false
	for _, r := range d.routes {
		if r.before == nil {
			continue
		}
		if r.before.GetFleet().GetOwnerDns() || r.before.GetPublish().GetProvider() == "" {
			return false
		}
		fleet = fleet || r.before.GetFleet() != nil
	}
	return fleet
}

// released says no route publishes the domain through a provider after the
// change: Dockwell would keep none of its records.
func (d *domain) released() bool {
	return len(d.publishers) == 0
}

// serving are the servers on every route that answers for the domain, before
// the change or, with after, after it.
func (d *domain) serving(after bool) []string {
	var out []string
	first := true
	for _, r := range d.routes {
		spec, servers := r.before, r.placed
		if after {
			spec, servers = r.after, r.servers
		}
		if spec == nil || !strings.EqualFold(spec.GetDomain(), d.name) {
			continue
		}
		if first {
			out, first = slices.Clone(servers), false
			continue
		}
		out = slices.DeleteFunc(out, func(s string) bool { return !slices.Contains(servers, s) })
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// paths are the paths of the routes that answer for the domain after the change:
// what a surviving server's looks must have gone to.
func (d *domain) paths() []string {
	var out []string
	for _, r := range d.routes {
		if r.publishes(d.name) && !slices.Contains(out, r.after.GetPath()) {
			out = append(out, r.after.GetPath())
		}
	}
	slices.Sort(out)
	return out
}

// evidence is what the guard read: looks, ingresses' statuses, DNS, addresses
// and entries, each keyed exactly.
type evidence struct {
	looks     []fleetingress.LookProof
	statuses  map[string]statusRead
	addresses map[string][]netip.Addr
	live      map[zoneKey]liveRead
	domains   map[string]domainEvidence
	noIPv6    bool
}

type domainEvidence struct {
	// zones are every zone the domain's records are read at; after those it's
	// published at after the change; failed the providers whose zone couldn't be
	// found.
	zones    []zoneKey
	after    map[zoneKey]bool
	failed   []string
	entry    Entry
	hasEntry bool
}

type statusRead struct {
	result *agentv1.FleetStatusResult
	at     time.Time
	err    error
}

type liveRead struct {
	records []LiveRecord
	err     error
	display string
}

// decide is what the change would cost each domain in snap, as ev shows it at
// now.
func decide(snap snapshot, ev evidence, now time.Time, names map[string]string) *revision.FleetOutage {
	out := &revision.FleetOutage{}
	name := func(id string) string { return cmp.Or(names[id], id) }
	for _, d := range snap.domains {
		out.Touched = append(out.Touched, d.name)
		decideDomain(d, ev, ev.domains[d.name], now, name, out)
	}
	return out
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

func decideDomain(d *domain, ev evidence, de domainEvidence, now time.Time, name func(string) string, out *revision.FleetOutage) {
	if d.byCordon && !de.hasEntry {
		return
	}
	before, after := d.serving(false), d.serving(true)
	// The families it must protect, and why, where only uncertainty protects one.
	protect := map[int]bool{}
	uncertain := map[int]string{}
	unsure := func(f int, why string) {
		protect[f] = true
		if uncertain[f] == "" {
			uncertain[f] = why
		}
	}
	for i := range d.receipts {
		row := &d.receipts[i]
		f := familyOfType(row.Type)
		switch row.State {
		case store.CloudflarePublished:
			protect[f] = true
		case store.DNSWriting, store.DNSUnsure, store.CloudflareWithdrawing, store.CloudflareUnreadable, store.CloudflareChanged:
			unsure(f, fmt.Sprintf("Dockwell can't tell whether %s's %s record for %s at %s is live", d.name, row.Type, name(row.ServerID), dnsprovider.DisplayName(cmp.Or(row.ProviderKind, dnsprovider.Cloudflare))))
		}
	}
	if d.intents > 0 {
		for _, f := range []int{4, 6} {
			unsure(f, fmt.Sprintf("A write of %s's records hasn't been answered yet", d.name))
		}
	}
	for _, z := range de.zones {
		r := ev.live[z]
		if r.err != nil {
			for _, f := range []int{4, 6} {
				unsure(f, fmt.Sprintf("Dockwell can't read %s's records at %s", d.name, r.display))
			}
			continue
		}
		for _, rec := range r.records {
			protect[familyOfType(rec.Type)] = true
		}
	}
	for _, p := range de.failed {
		for _, f := range []int{4, 6} {
			unsure(f, fmt.Sprintf("Dockwell can't reach %s, which publishes %s", p, d.name))
		}
	}
	if de.hasEntry {
		protect[4] = protect[4] || de.entry.IPv4
		protect[6] = protect[6] || de.entry.IPv6
	}
	for _, f := range []int{4, 6} {
		if !protect[f] {
			continue
		}
		family := revision.FamilyName(f)
		gap := revision.FleetGap{Domain: d.name, Family: f}
		entryOwns := de.hasEntry && (f == 4 && de.entry.IPv4 || f == 6 && de.entry.IPv6)
		candidates := after
		if entryOwns {
			candidates = slices.DeleteFunc(slices.Clone(after), func(s string) bool {
				return !de.entry.Known || !slices.Contains(de.entry.Eligible, s) || d.cordoned[s]
			})
		}
		var why []string
		proven := false
		switch {
		case d.released():
			why = []string{"released:Dockwell won't keep " + d.name + "'s records after this, so it can't show a server serves it"}
		case len(candidates) == 0 && entryOwns:
			why = []string{"no_target:no server left eligible for its Hetzner entry is shown to serve it"}
		case len(candidates) == 0:
			why = []string{"no_server:no server would be left serving it"}
		default:
			for _, s := range candidates {
				reason := proveServer(d, s, f, entryOwns, ev, de, now, name)
				if reason == "" {
					proven = true
					break
				}
				why = append(why, reason)
			}
		}
		if proven {
			continue
		}
		code, words, _ := strings.Cut(why[0], ":")
		gap.Reason = code
		switch code {
		case "released", "no_server", "no_target":
			gap.Message = fmt.Sprintf("No server is shown to serve %s over %s: %s.", d.name, family, words)
		case "ipv6_unchecked":
			gap.Message = fmt.Sprintf("Dockwell can't check IPv6 from the control server, so no server is shown to serve %s over IPv6.", d.name)
		default:
			gap.Message = fmt.Sprintf("No other server is shown to serve %s over %s: %s.", d.name, family, words)
		}
		if u := uncertain[f]; u != "" && code != "released" {
			gap.Reason = "uncertain"
			gap.Message = fmt.Sprintf("%s, and no other server is shown to serve it over %s.", u, family)
		}
		out.Gaps = append(out.Gaps, gap)
	}
	// Each leaving server's records, as each provider holds them now.
	for _, s := range before {
		if slices.Contains(after, s) {
			continue
		}
		for _, z := range de.zones {
			for _, rec := range ev.live[z].records {
				if row := exactReceipt(d, z, s, rec); row != nil {
					l := revision.FleetLeaving{Domain: d.name, Family: familyOfType(rec.Type), Server: s, ServerName: name(s), Address: rec.Content, Scope: z.String(), TTL: rec.TTL, Proxied: rec.Proxied}
					if rec.Proxied {
						l.TTL = 0
					}
					out.Leaving = append(out.Leaving, l)
				}
			}
		}
	}
}

// proveServer says why s isn't shown to serve d over family f after the change,
// as "code:words", or "" where every key it must hold matches exactly.
func proveServer(d *domain, s string, f int, entryOwns bool, ev evidence, de domainEvidence, now time.Time, name func(string) string) string {
	server := name(s)
	family := revision.FamilyName(f)
	// Its address of the family, as it is now: what its looks, and its record,
	// must both be of.
	var address netip.Addr
	for _, a := range ev.addresses[s] {
		if a = a.Unmap(); a.Is4() == (f == 4) {
			address = a
			break
		}
	}
	if !address.IsValid() {
		return fmt.Sprintf("no_address:%s has no %s address", server, family)
	}
	if f == 6 && ev.noIPv6 {
		return fmt.Sprintf("ipv6_unchecked:%s's IPv6 isn't looked at", server)
	}
	// Two looks in a row, of this address over this family, at every path the
	// domain answers at after the change, both within ProvenFor of now.
	paths := d.paths()
	if !slices.ContainsFunc(ev.looks, func(p fleetingress.LookProof) bool {
		return p.Server == s && strings.EqualFold(p.Domain, d.name) && int(p.Family) == f && p.Address == address && len(p.At) >= 2 &&
			fresh(p.At[0], now) && fresh(p.At[len(p.At)-1], now) &&
			!slices.ContainsFunc(paths, func(path string) bool { return !slices.Contains(p.Paths, path) })
	}) {
		return fmt.Sprintf("not_shown:%s hasn't passed two looks over %s at %s, at each of its paths, in the last %d s", server, family, address, int(fleetingress.ProvenFor/time.Second))
	}
	if why := upstreams(d, s, ev, now, server); why != "" {
		return why
	}
	if entryOwns {
		return ""
	}
	if len(de.failed) > 0 {
		return fmt.Sprintf("record_unreadable:Dockwell can't reach %s, which publishes %s", de.failed[0], d.name)
	}
	if d.intents > 0 {
		return fmt.Sprintf("record_unresolved:a write of %s's records hasn't been answered yet, so what DNS holds can't be told", d.name)
	}
	for _, z := range de.zones {
		if !de.after[z] {
			continue
		}
		r := ev.live[z]
		if r.err != nil {
			return fmt.Sprintf("record_unreadable:Dockwell can't read %s's records at %s", d.name, r.display)
		}
		if !slices.ContainsFunc(r.records, func(rec LiveRecord) bool {
			row := exactReceipt(d, z, s, rec)
			return row != nil && rec.Type == recordType(f) && sameAddress(rec.Content, address.String()) && keeps(d, row)
		}) {
			return fmt.Sprintf("record_not_live:%s's %s record of %s isn't live at %s as Dockwell wrote it, or this change replaces it", server, recordType(f), address, r.display)
		}
	}
	return ""
}

// fresh says a look or a read at at is within ProvenFor of now, and not after it.
func fresh(at, now time.Time) bool {
	return !at.After(now) && now.Sub(at) <= fleetingress.ProvenFor
}

// upstreams says why s has no verified upstream, after the change, for some
// route that answers for d, as "no_upstream:words", or "" where it has one for
// each. An upstream is verified when s's own fleet status, read within
// ProvenFor, lists it for the route, healthy, ready at its fleet address and not
// draining, on a replica the change keeps: s's own, or, for a fleet route,
// another server's by an open path. The route must keep its service, as the
// status is of the one it has now.
func upstreams(d *domain, s string, ev evidence, now time.Time, server string) string {
	st, ok := ev.statuses[s]
	if !ok || st.err != nil || st.result == nil || !fresh(st.at, now) {
		return fmt.Sprintf("no_upstream:%s's fleet status can't be read now", server)
	}
	for _, r := range d.routes {
		if !r.publishes(d.name) {
			continue
		}
		service := r.after.GetService()
		if r.before == nil || r.before.GetService() != service {
			return fmt.Sprintf("no_upstream:%s's route %s sends to another service after this, which no status shows", server, r.name)
		}
		fleet := r.after.GetFleet() != nil
		kept := func(at string) bool {
			return slices.Contains(d.replicasBefore[r.id], at) && slices.Contains(d.replicasAfter[r.id], at)
		}
		if !slices.ContainsFunc(st.result.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool {
			if u.GetEnvironment() != r.environment || u.GetName() != r.name || !u.GetHealthy() || !u.GetFleetAddressReady() || u.GetDraining() {
				return false
			}
			at := cmp.Or(u.GetServerId(), s)
			if at != s && (!fleet || u.GetAddress() == "" && u.GetFleetAddress() == "") {
				return false
			}
			return kept(at)
		}) {
			return fmt.Sprintf("no_upstream:%s reaches no ready replica of %s that this change keeps", server, cmp.Or(service, r.name))
		}
	}
	return ""
}

// exactReceipt is s's published receipt in zone z that rec is, by its
// provider's identity: the provider's own ID where it keeps one, the value, the
// TTL, and Cloudflare's proxied flag. A receipt alone proves nothing: only one
// that matches a record read live counts.
func exactReceipt(d *domain, z zoneKey, s string, rec LiveRecord) *store.CloudflareRecord {
	for i := range d.receipts {
		row := &d.receipts[i]
		kind := cmp.Or(row.ProviderKind, dnsprovider.Cloudflare)
		if row.ServerID != s || row.State != store.CloudflarePublished || row.Type != rec.Type || row.ZoneID != z.zoneID || kind != z.kind {
			continue
		}
		id := row.ID
		if dnsprovider.IsGuarded(kind) {
			id = row.ProviderRecordID
		}
		if id != rec.ID || row.TTL != rec.TTL || !sameAddress(row.Content, rec.Content) {
			continue
		}
		if kind == dnsprovider.Cloudflare && row.Proxied != rec.Proxied {
			continue
		}
		return row
	}
	return nil
}

// keeps says the change keeps the record row is: its route answers for the
// domain after it, published the same way, so the publisher neither deletes nor
// replaces it.
func keeps(d *domain, row *store.CloudflareRecord) bool {
	return slices.ContainsFunc(d.routes, func(r *route) bool {
		return r.id == row.RouteID && r.before != nil && r.publishes(d.name) &&
			r.before.GetPublish().GetWay() == r.after.GetPublish().GetWay() &&
			r.before.GetFleet() != nil && r.after.GetFleet() != nil
	})
}

func sameAddress(a, b string) bool {
	x, err1 := netip.ParseAddr(a)
	y, err2 := netip.ParseAddr(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return x.Unmap() == y.Unmap()
}
