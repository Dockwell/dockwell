// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// The decision (ADR 0147). Everything here is pure: what a change would cost
// each fleet domain it touches is a function of the store's snapshot, the
// evidence and the time, and nothing else.
//
// Every requirement is a key, and each kind of key is built by one function from
// the exact objects the change leaves serving, never from a list of fields picked
// by hand: lookKeyOf from the domain's routes after the change, upstreamKeyOf
// from a route as it serves after it, and recordKeysOf from where each route
// publishes the domain after it. A key holds only on an exact match in the
// evidence; whatever doesn't match one is unknown, and unknown refuses. So a
// field the after-state carries can't be missed by the proof: if it differs from
// what the evidence was of, nothing matches.

// snapshot is what the store says of the fleet domains a change touches.
type snapshot struct{ domains []*domain }

// names are the snapshot's domains, sorted.
func (s snapshot) names() []string {
	out := make([]string, 0, len(s.domains))
	for _, d := range s.domains {
		out = append(out, d.name)
	}
	slices.Sort(out)
	return out
}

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
	// cordoned are the servers the change cordons, and hosts the labels of each
	// server whose host it edits, as they are after it. byHost says those edits
	// are all that touch the domain: they shrink only what an entry sends to.
	cordoned    map[string]bool
	hosts       map[string]map[string]string
	byHost      bool
	removeEntry bool
	// records says who keeps its records, and so what shows a server in them.
	records recordsBy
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

// scopeKey is one place a domain's records are read and kept: its hostname, and
// the provider kind, the connection and the zone that hold it. Live reads are
// keyed by it, so two domains in one zone are each read for their own records,
// and a record proves only the scope it's at.
type scopeKey struct{ name, kind, provider, zoneID string }

func scopeKeyOf(name string, sc DNSScope) scopeKey {
	return scopeKey{strings.ToLower(name), sc.Kind, sc.Provider, sc.ZoneID}
}

// String is the scope as a leaving record names it: "kind/connection/zone".
func (k scopeKey) String() string { return k.kind + "/" + k.provider + "/" + k.zoneID }

// receiptScope is where a receipt's record is.
func receiptScope(row *store.CloudflareRecord) scopeKey {
	return scopeKey{strings.ToLower(row.Name), cmp.Or(row.ProviderKind, dnsprovider.Cloudflare), row.Provider, row.ZoneID}
}

// lookKey is the evidence a surviving server's looks must be: its address of
// the family now, over the family, at every path the domain answers at after the
// change.
type lookKey struct {
	server, domain string
	family         int
	address        netip.Addr
	paths          []string
}

func lookKeyOf(d *domain, s string, f int, address netip.Addr) lookKey {
	var paths []string
	for _, r := range d.routes {
		if r.publishes(d.name) && !slices.Contains(paths, r.after.GetPath()) {
			paths = append(paths, r.after.GetPath())
		}
	}
	slices.Sort(paths)
	return lookKey{server: s, domain: d.name, family: f, address: address, paths: paths}
}

// heldBy says p is the key's evidence: two looks in a row, both within
// ProvenFor of now.
func (k lookKey) heldBy(p fleetingress.LookProof, now time.Time) bool {
	return p.Server == k.server && strings.EqualFold(p.Domain, k.domain) && int(p.Family) == k.family && p.Address == k.address &&
		len(p.At) >= 2 && fresh(p.At[0], now) && fresh(p.At[len(p.At)-1], now) &&
		!slices.ContainsFunc(k.paths, func(path string) bool { return !slices.Contains(p.Paths, path) })
}

// upstreamKey is what an ingress must reach for one route after the change: the
// route by its environment and name; the whole of it as it serves then, which
// is everything but how it's published (the record keys hold that) and which
// owner-kept servers are leaving; its port, the dial target's; and the replicas
// the change keeps.
type upstreamKey struct {
	environment, name string
	serves            *resourcev1.Route
	port              uint32
	fleet             bool
	kept              []string
}

// serves is rt as an ingress serves it: all of it, but how it's published.
func serves(rt *resourcev1.Route) *resourcev1.Route {
	if rt == nil {
		return nil
	}
	out := proto.CloneOf(rt)
	out.Publish = nil
	if out.Fleet != nil {
		// Who's leaving, and who's awaited back, is bookkeeping of membership,
		// which the servers a route is on say: a change that only adds a server
		// back serves as it did.
		out.Fleet.Leaving = nil
		out.Fleet.Awaiting = nil
	}
	return out
}

func upstreamKeyOf(d *domain, r *route) upstreamKey {
	var kept []string
	for _, s := range d.replicasAfter[r.id] {
		if slices.Contains(d.replicasBefore[r.id], s) {
			kept = append(kept, s)
		}
	}
	return upstreamKey{environment: r.environment, name: r.name, serves: serves(r.after), port: r.after.GetPort(), fleet: r.after.GetFleet() != nil, kept: kept}
}

// heldBy says u, in the status of the ingress at, is the key's: the route's
// replica on a server the change keeps, healthy, ready at its fleet address and
// not draining, dialled at the route's port, and, on another server, only by a
// fleet route's open path.
func (k upstreamKey) heldBy(u *agentv1.FleetUpstreamStatus, at string) bool {
	if u.GetEnvironment() != k.environment || u.GetName() != k.name || !u.GetHealthy() || !u.GetFleetAddressReady() || u.GetDraining() {
		return false
	}
	on := cmp.Or(u.GetServerId(), at)
	if on != at && (!k.fleet || u.GetAddress() == "" && u.GetFleetAddress() == "") {
		return false
	}
	for _, dial := range []string{u.GetAddress(), u.GetFleetAddress()} {
		if dial != "" && k.port != 0 && portOf(dial) != k.port {
			return false
		}
	}
	return slices.Contains(k.kept, on)
}

// portOf is a dial target's port, or 0.
func portOf(dial string) uint32 {
	_, p, err := net.SplitHostPort(dial)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		return 0
	}
	return uint32(n)
}

// recordKey is a record a surviving server must hold after the change, at one
// scope its domain is published at then: the scope (hostname, provider kind,
// connection, zone), the family's type, the server's address now, and the routes
// that keep the record as it is.
type recordKey struct {
	at      scopeKey
	typ     string
	server  string
	address netip.Addr
	routes  []string
}

// recordKeysOf are the records s must hold for d over family f after the change,
// one at each scope it's published at then. A route keeps a record when it
// answers for the domain before and after, a fleet route both times, and is
// published exactly as it was, or with only a destination added, as a move's
// Start adds one: so the publisher neither deletes nor replaces it.
func recordKeysOf(d *domain, de domainEvidence, s string, f int, address netip.Addr) []recordKey {
	var routes []string
	for _, r := range d.routes {
		if r.before != nil && r.publishes(d.name) && r.before.GetFleet() != nil && r.after.GetFleet() != nil &&
			(proto.Equal(r.before.GetPublish(), r.after.GetPublish()) || onlyAdds(r.before.GetPublish(), r.after.GetPublish())) {
			routes = append(routes, r.id)
		}
	}
	var out []recordKey
	for _, k := range de.scopes {
		if de.after[k] {
			out = append(out, recordKey{at: k, typ: recordType(f), server: s, address: address, routes: routes})
		}
	}
	return out
}

// heldBy says rec, read live at the key's scope, is the key's record: one of
// the server's published receipts there, of the type and the address, written
// for a route that keeps it.
func (k recordKey) heldBy(d *domain, rec LiveRecord) bool {
	if rec.Type != k.typ || !sameAddress(rec.Content, k.address.String()) {
		return false
	}
	row := exactReceipt(d, k.at, k.server, rec)
	return row != nil && slices.Contains(k.routes, row.RouteID)
}

// evidence is what the guard read: looks, ingresses' statuses, DNS, addresses
// and entries, each keyed exactly.
type evidence struct {
	looks     []fleetingress.LookProof
	statuses  map[string]statusRead
	addresses map[string][]netip.Addr
	live      map[scopeKey]liveRead
	domains   map[string]domainEvidence
	noIPv6    bool
	// owner are the readings of each domain whose records its owner keeps, taken
	// afresh; lookedOver6 the servers, by domain, another server looked at over
	// IPv6 for it, where the control server can't (ADR 0147, slice 2).
	owner       map[string]ownerRead
	lookedOver6 map[[2]string]bool
	peerLooks   []fleetingress.LookProof
}

type domainEvidence struct {
	// scopes are every scope the domain's records are read at; after those it's
	// published at after the change; failed the providers whose zone couldn't be
	// found.
	scopes   []scopeKey
	after    map[scopeKey]bool
	failed   []string
	entry    Entry
	hasEntry bool
	entryAt  time.Time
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

// eligible says s may be a target of the domain's entry after the change: the
// entry lists it now, and the change neither cordons it nor takes it out of the
// entry's pool.
func (d *domain) eligible(e Entry, s string) bool {
	if !e.Known || !slices.Contains(e.Eligible, s) || d.cordoned[s] {
		return false
	}
	if e.Provider == "digitalocean" && (e.Location == "" || !slices.Contains(e.Free, s)) {
		return false
	}
	labels, edited := d.hosts[s]
	return !edited || labels["pool"] == e.Pool
}

func decideDomain(d *domain, ev evidence, de domainEvidence, now time.Time, name func(string) string, out *revision.FleetOutage) {
	if de.entry.Provider == "digitalocean" && !de.entryAt.IsZero() && !fresh(de.entryAt, now) {
		de.entry.Known = false
	}
	if d.byHost && !de.hasEntry {
		return
	}
	out.Restarts = append(out.Restarts, restarts(d, ev, now, name)...)
	if d.records == recordsOwner || d.records == recordsByHand {
		decideRead(d, ev, de, now, name, out)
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
	for _, k := range de.scopes {
		r := ev.live[k]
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
		entryOwns := !d.removeEntry && de.hasEntry && (f == 4 && de.entry.IPv4 || f == 6 && de.entry.IPv6)
		candidates := after
		if entryOwns {
			candidates = slices.DeleteFunc(slices.Clone(after), func(s string) bool { return !d.eligible(de.entry, s) })
			// A surviving holder with stale proof stays put. A different
			// target cannot prove traffic still going to that holder.
			if de.entry.Provider == "digitalocean" && de.entry.Holder != "" && slices.Contains(candidates, de.entry.Holder) {
				candidates = []string{de.entry.Holder}
			}
		}
		var why []string
		proven := false
		switch {
		case d.released():
			why = []string{"released:Dockwell won't keep " + d.name + "'s records after this, so it can't show a server serves it"}
		case entryOwns && de.entry.Provider == "digitalocean" && !de.entry.Known:
			why = []string{"entry_unknown:Dockwell can't tell which server holds " + d.name + "'s reserved IP at DigitalOcean, so it can't show this change leaves it a server"}
		case len(candidates) == 0 && entryOwns && de.entry.Provider == "digitalocean":
			why = []string{"entry_busy:No other server can take " + d.name + "'s reserved IP at DigitalOcean. Free a server in " + de.entry.Location + ", or stop serving anyway"}
			for _, s := range after {
				if slices.Contains(de.entry.Eligible, s) && !slices.Contains(de.entry.Free, s) {
					why = []string{fmt.Sprintf("entry_busy:No other server can take %s's reserved IP at DigitalOcean: %s already holds another address. Free %s, or stop serving anyway", d.name, name(s), name(s))}
					break
				}
			}
		case len(candidates) == 0 && entryOwns:
			why = []string{"no_target:no server left eligible for its Hetzner entry is shown to serve it"}
		case len(candidates) == 0:
			why = []string{"no_server:no server would be left serving it"}
		default:
			for _, s := range candidates {
				reason := proveServer(d, s, f, entryOwns, ev, de, now, name)
				if reason == "" {
					proven = true
					if entryOwns && de.entry.Provider == "digitalocean" && de.entry.Holder != "" && !slices.Contains(candidates, de.entry.Holder) {
						out.EntryMoves = append(out.EntryMoves, revision.Note{Reason: "reserved_ip_move", Names: []string{name(de.entry.Holder), name(s)}, Message: fmt.Sprintf("The reserved IP moves from %s to %s as this applies. IPv4 visitors may get no answer until DigitalOcean finishes the move.", name(de.entry.Holder), name(s))})
					}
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
		case "entry_unknown", "entry_busy":
			gap.Message = words + "."
		case "released", "no_server", "no_target":
			gap.Message = fmt.Sprintf("No server is shown to serve %s over %s: %s.", d.name, family, words)
		case "ipv6_unchecked":
			gap.Message = ipv6Unchecked(d.name)
		default:
			gap.Message = fmt.Sprintf("No other server is shown to serve %s over %s: %s.", d.name, family, words)
		}
		// Uncertain is the evidence's, whatever the words: a release or a
		// domain left with no server can be uncertain too.
		gap.Uncertain = uncertain[f] != ""
		if u := uncertain[f]; u != "" && code != "released" && code != "no_server" && code != "no_target" {
			gap.Reason = "uncertain"
			gap.Message = fmt.Sprintf("%s, and no other server is shown to serve it over %s.", u, family)
		}
		out.Gaps = append(out.Gaps, gap)
	}
	// Each leaving server's records, as each provider holds them now, with the
	// TTL they have there: a record is the same whatever its TTL, and a longer
	// one is a longer window.
	for _, s := range before {
		if slices.Contains(after, s) {
			continue
		}
		for _, k := range de.scopes {
			for _, rec := range ev.live[k].records {
				if row := exactReceipt(d, k, s, rec); row != nil {
					l := revision.FleetLeaving{Domain: d.name, Family: familyOfType(rec.Type), Server: s, ServerName: name(s), Address: rec.Content, Scope: k.String(), TTL: rec.TTL, Proxied: rec.Proxied}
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
	if f == 6 && ev.noIPv6 && !ev.lookedOver6[[2]string{d.name, s}] {
		return fmt.Sprintf("ipv6_unchecked:no server can look at %s's IPv6 from here", server)
	}
	look := lookKeyOf(d, s, f, address)
	if !slices.ContainsFunc(ev.looks, func(p fleetingress.LookProof) bool { return look.heldBy(p, now) }) {
		return fmt.Sprintf("not_shown:%s hasn't passed two looks over %s at %s, at each of its paths, in the last %d s", server, family, address, int(fleetingress.ProvenFor/time.Second))
	}
	if why := upstreams(d, s, ev, now, server); why != "" {
		return why
	}
	// What DNS holds must be known, whoever publishes the family: an entry's
	// address is a record at a provider too.
	if len(de.failed) > 0 {
		return fmt.Sprintf("record_unreadable:Dockwell can't reach %s, which publishes %s", de.failed[0], d.name)
	}
	if d.intents > 0 {
		return fmt.Sprintf("record_unresolved:a write of %s's records hasn't been answered yet, so what DNS holds can't be told", d.name)
	}
	for _, k := range de.scopes {
		if r := ev.live[k]; r.err != nil {
			return fmt.Sprintf("record_unreadable:Dockwell can't read %s's records at %s", d.name, r.display)
		}
	}
	if entryOwns {
		return ""
	}
	keys := recordKeysOf(d, de, s, f, address)
	for i := range keys {
		k := &keys[i]
		r := ev.live[k.at]
		if !slices.ContainsFunc(r.records, func(rec LiveRecord) bool { return k.heldBy(d, rec) }) {
			return fmt.Sprintf("record_not_live:%s's %s record of %s isn't live at %s as Dockwell wrote it, or this change replaces it", server, k.typ, address, r.display)
		}
	}
	return ""
}

// fresh says a look or a read at at is within ProvenFor of now, and not after it.
func fresh(at, now time.Time) bool {
	return !at.After(now) && now.Sub(at) <= fleetingress.ProvenFor
}

// upstreams says why s has no verified upstream, after the change, for some
// route that answers for d, as "no_upstream:words", or "" where its fleet
// status, read within ProvenFor, holds every route's upstream key. The status is
// of each route as it serves now, so it's evidence only of a route that serves
// the same after the change.
func upstreams(d *domain, s string, ev evidence, now time.Time, server string) string {
	st, ok := ev.statuses[s]
	if !ok || st.err != nil || st.result == nil || !fresh(st.at, now) {
		return fmt.Sprintf("no_upstream:%s's fleet status can't be read now", server)
	}
	for _, r := range d.routes {
		if !r.publishes(d.name) {
			continue
		}
		k := upstreamKeyOf(d, r)
		if r.before == nil || !proto.Equal(serves(r.before), k.serves) {
			return fmt.Sprintf("no_upstream:%s's route %s serves differently after this, which no status shows yet", server, r.name)
		}
		// A move restarts its service; it isn't a departure, so no kept copy is
		// asked for (ADR 0147).
		if d.moved(r) {
			continue
		}
		if !slices.ContainsFunc(st.result.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool { return k.heldBy(u, s) }) {
			return fmt.Sprintf("no_upstream:%s reaches no ready replica of %s that this change keeps", server, cmp.Or(r.after.GetService(), r.name))
		}
	}
	return ""
}

// moved says the change moves the route's service: in one change a copy comes
// off a server and one goes onto another, and its count of copies is kept. A
// move is a restart of that service, as a deploy of a single replica is, which
// the plan states; it's not a departure (ADR 0147).
func (d *domain) moved(r *route) bool {
	before, after := d.replicasBefore[r.id], d.replicasAfter[r.id]
	return r.before != nil && r.after != nil && r.before.GetService() == r.after.GetService() &&
		len(after) > 0 && len(after) == len(before) && lost(before, after)
}

// restarts are the services the change moves, for d, each with where it
// starts and whether no copy it keeps is shown serving meanwhile.
func restarts(d *domain, ev evidence, now time.Time, name func(string) string) []revision.FleetRestart {
	var out []revision.FleetRestart
	for _, r := range d.routes {
		if !r.publishes(d.name) || !d.moved(r) {
			continue
		}
		var where []string
		for _, s := range d.replicasAfter[r.id] {
			if !slices.Contains(d.replicasBefore[r.id], s) {
				where = append(where, name(s))
			}
		}
		out = append(out, revision.FleetRestart{Domain: d.name, Service: cmp.Or(r.after.GetService(), r.name), Servers: where, Unavailable: !keptServes(d, r, ev, now)})
	}
	return out
}

// keptServes says some server that serves d after the change reaches a copy of
// r's service the change keeps, ready, by its fresh status.
func keptServes(d *domain, r *route, ev evidence, now time.Time) bool {
	k := upstreamKeyOf(d, r)
	if len(k.kept) == 0 {
		return false
	}
	for _, s := range d.serving(true) {
		st, ok := ev.statuses[s]
		if !ok || st.err != nil || st.result == nil || !fresh(st.at, now) {
			continue
		}
		if slices.ContainsFunc(st.result.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool { return k.heldBy(u, s) }) {
			return true
		}
	}
	return false
}

// exactReceipt is s's published receipt at scope k that rec is, by its
// provider's identity: the provider's own ID where it keeps one, the hostname,
// the type, the value, and Cloudflare's proxied flag. The TTL isn't part of it:
// a record whose TTL changed is the same record. A receipt alone proves nothing:
// only one that matches a record read live counts.
func exactReceipt(d *domain, k scopeKey, s string, rec LiveRecord) *store.CloudflareRecord {
	for i := range d.receipts {
		row := &d.receipts[i]
		if row.ServerID != s || row.State != store.CloudflarePublished || row.Type != rec.Type || receiptScope(row) != k {
			continue
		}
		id := row.ID
		if dnsprovider.IsGuarded(k.kind) {
			id = row.ProviderRecordID
		}
		if id != rec.ID || !sameAddress(row.Content, rec.Content) {
			continue
		}
		if k.kind == dnsprovider.Cloudflare && row.Proxied != rec.Proxied {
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

// ipv6Unchecked is a gap's words where nothing can look over IPv6: not the
// control server, and no other server of the fleet.
func ipv6Unchecked(domain string) string {
	return fmt.Sprintf("Dockwell can't check IPv6 from the control server, and no other server could look, so no server is shown to serve %s over IPv6.", domain)
}

// recordsBy is who keeps a fleet domain's records.
type recordsBy int

const (
	// recordsNone is a domain no fleet route serves.
	recordsNone recordsBy = iota
	// recordsKept is a domain whose records Dockwell keeps at a provider.
	recordsKept
	// recordsOwner is one whose records its owner keeps, which Dockwell reads
	// from public DNS (ADR 0143).
	recordsOwner
	// recordsByHand is one whose records Dockwell doesn't read at all.
	recordsByHand
)

// recordsBy says who keeps the domain's records before the change: Dockwell,
// where a fleet route publishes it through a provider and none of it is the
// owner's; its owner, where a fleet route of it says so; or someone by hand,
// where a fleet route of it is published through nothing.
func (d *domain) recordsBy() recordsBy {
	if d.keptByDockwell() {
		return recordsKept
	}
	fleet, owner := false, false
	for _, r := range d.routes {
		if r.before == nil || r.before.GetFleet() == nil {
			continue
		}
		fleet = true
		owner = owner || r.before.GetFleet().GetOwnerDns()
	}
	switch {
	case !fleet:
		return recordsNone
	case owner:
		return recordsOwner
	}
	return recordsByHand
}

// ownerRead is a fresh reading of a domain's public DNS, as the stored readings
// hold it with this one among them, or why it couldn't be taken.
type ownerRead struct {
	reading store.OwnerDNS
	// authoritative are the addresses the zone's own nameservers answered in
	// this reading: only those show a server in DNS.
	authoritative map[string]bool
	err           error
}

// seenKey is what a reading must hold to show a surviving server in a domain's
// DNS, where its owner keeps the records: the server's address of the family
// now, at the domain's own name.
type seenKey struct {
	domain  string
	family  int
	address netip.Addr
}

func seenKeyOf(d *domain, f int, address netip.Addr) seenKey {
	return seenKey{domain: d.name, family: f, address: address}
}

// heldBy says r shows the key's address in DNS: r was conclusive, no older than
// OwnerSeenFor and not after now, with no blind or contradictory reading since,
// and the address, of the family, was in it. A reading that wasn't clear proves
// nothing, and nor does an address that wasn't in it, whenever it was seen
// before.
func (k seenKey) heldBy(r ownerRead, now time.Time) bool {
	d := r.reading
	if r.err != nil || d.Conclusive == 0 || d.Blind != 0 {
		return false
	}
	at := time.UnixMilli(d.Conclusive)
	if at.After(now) || now.Sub(at) > fleetingress.OwnerSeenFor {
		return false
	}
	for ip, a := range d.Addresses {
		if a.InReading && a.Family == k.family && sameAddress(ip, k.address.String()) && authoritative(r, k.address) {
			return true
		}
	}
	return false
}

// authoritative says the zone's own nameservers answered address in r: a public
// resolver's cached sighting never shows a server in DNS.
func authoritative(r ownerRead, address netip.Addr) bool {
	for ip, ok := range r.authoritative {
		if ok && sameAddress(ip, address.String()) {
			return true
		}
	}
	return false
}

// addressOf is s's address of family f now, as its looks and its place in DNS
// must both be of; invalid where it has none.
func addressOf(ev evidence, s string, f int) netip.Addr {
	for _, a := range ev.addresses[s] {
		if a = a.Unmap(); a.Is4() == (f == 4) {
			return a
		}
	}
	return netip.Addr{}
}

// decideRead is decideDomain for a domain whose records Dockwell doesn't keep
// (ADR 0147, slice 2).
//
// Where its owner keeps them, the families it must protect are those of the
// addresses in the last conclusive reading, or both, uncertain, where there's
// none or a blind stretch since: absence is only a clear reading without it. A
// surviving server is proven as for any domain, by its looks and a verified
// upstream, and by its address seen in a fresh, clear reading (seenKey).
//
// Where nobody Dockwell reads keeps them, every family a server on its routes
// has an address of is protected, as Dockwell can't tell, and none can be
// proven: such a change always needs its outage accepted.
func decideRead(d *domain, ev evidence, de domainEvidence, now time.Time, name func(string) string, out *revision.FleetOutage) {
	after := d.serving(true)
	protect := map[int]bool{}
	uncertain := map[int]string{}
	unsure := func(why string) {
		for _, f := range []int{4, 6} {
			protect[f] = true
			if uncertain[f] == "" {
				uncertain[f] = why
			}
		}
	}
	switch d.records {
	case recordsByHand:
		for _, r := range d.routes {
			for _, s := range slices.Concat(r.placed, r.servers) {
				for _, a := range ev.addresses[s] {
					if a.Unmap().Is4() {
						protect[4] = true
					} else {
						protect[6] = true
					}
				}
			}
		}
		// With no address to go by, nothing says which families DNS holds:
		// both are protected, so a guarded change always has its gap.
		if !protect[4] && !protect[6] {
			protect[4], protect[6] = true, true
		}
	default:
		r, ok := ev.owner[d.name]
		switch {
		case ok && errors.Is(r.err, errReadLate):
			unsure(fmt.Sprintf("Dockwell couldn't read %s's DNS in time", d.name))
		case ok && errors.Is(r.err, errSuperseded):
			unsure(d.name + "'s DNS was read again while this was checked")
		case !ok || r.err != nil:
			unsure(fmt.Sprintf("Dockwell can't read %s's DNS", d.name))
		case r.reading.Conclusive == 0 || r.reading.Blind != 0:
			unsure(fmt.Sprintf("Dockwell has no clear reading of %s's DNS", d.name))
		default:
			for _, a := range r.reading.Addresses {
				if a.InReading {
					protect[a.Family] = true
				}
			}
		}
	}
	for _, f := range []int{4, 6} {
		if !protect[f] {
			continue
		}
		family := revision.FamilyName(f)
		var why []string
		proven := false
		switch {
		case d.records == recordsByHand:
			why = []string{"by_hand:"}
		case len(after) == 0:
			why = []string{"no_server:no server would be left serving it"}
		default:
			for _, s := range after {
				reason := proveServer(d, s, f, false, ev, de, now, name)
				if address := addressOf(ev, s, f); reason == "" && !seenKeyOf(d, f, address).heldBy(ev.owner[d.name], now) {
					reason = fmt.Sprintf("not_seen:%s's address %s isn't in %s's DNS as Dockwell read it just now", name(s), address, d.name)
				}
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
		gap := revision.FleetGap{Domain: d.name, Family: f, Reason: code}
		switch code {
		case "by_hand":
			gap.Message = fmt.Sprintf("Dockwell doesn't read %s's DNS, so no server can be shown to serve it over %s.", d.name, family)
		case "no_server":
			gap.Message = fmt.Sprintf("No server is shown to serve %s over %s: %s.", d.name, family, words)
		case "ipv6_unchecked":
			gap.Message = ipv6Unchecked(d.name)
		default:
			gap.Message = fmt.Sprintf("No other server is shown to serve %s over %s: %s.", d.name, family, words)
		}
		gap.Uncertain = uncertain[f] != ""
		if u := uncertain[f]; u != "" && code != "no_server" {
			gap.Reason = "dns_unclear"
			gap.Message = fmt.Sprintf("%s, so no server is shown to serve it over %s.", u, family)
		}
		out.Gaps = append(out.Gaps, gap)
	}
	if d.records == recordsOwner {
		out.Gaps = append(out.Gaps, stillSent(d, ev, now, name)...)
	}
}

// stillSent are the gaps of each server a change takes off a domain whose
// records its owner keeps, while visitors may still be sent to it (ADR 0147):
// an address of its in DNS as last read, a resolver's cached sighting
// included, or one that left DNS less than its TTL ago, as caches may still
// hold it. The leaving flow waits for both; a change that doesn't, as an
// automatic stop whose address came back, or Stop serving now, has the outage
// to accept. Read again at commit, it can't pass on an older reading.
func stillSent(d *domain, ev evidence, now time.Time, name func(string) string) []revision.FleetGap {
	r, ok := ev.owner[d.name]
	if !ok || r.err != nil {
		return nil
	}
	after := d.serving(true)
	var out []revision.FleetGap
	for _, s := range d.serving(false) {
		if slices.Contains(after, s) {
			continue
		}
		mine := map[string]store.OwnerAddress{}
		for ip, a := range r.reading.Addresses {
			if a.ServerID == s || slices.ContainsFunc(ev.addresses[s], func(x netip.Addr) bool { return sameAddress(ip, x.String()) }) {
				mine[ip] = a
			}
		}
		ips := slices.Sorted(maps.Keys(mine))
		for _, ip := range ips {
			a := mine[ip]
			family := revision.FamilyName(a.Family)
			// The automatic stop's own rule: an address never seen counts for
			// nothing; one not out of DNS, as last read, is live; one out is
			// cached until its TTL runs out, or for 48 hours where none was seen.
			seen, gone, end := fleetingress.AddressEnd(a)
			gap := revision.FleetGap{Domain: d.name, Family: a.Family, Address: ip}
			switch {
			case !seen:
				continue
			case !gone || a.InReading:
				gap.Reason = "still_in_dns"
				gap.Message = fmt.Sprintf("DNS still sends visitors to %s over %s, so they get no answer there once %s stops serving %s. Remove it from %s's DNS.", ip, family, name(s), d.name, d.name)
			case now.Before(end):
				gap.Reason, gap.Until = "dns_cached", end.UnixMilli()
				gap.Message = fmt.Sprintf("%s left %s's DNS, and caches may still send visitors to %s there for up to %s more.", ip, d.name, name(s), human.Span(end.Sub(now)))
			default:
				continue
			}
			out = append(out, gap)
		}
	}
	return out
}
