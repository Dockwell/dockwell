// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// The fleet guard (ADR 0147). A change that would leave a fleet domain with no
// server shown to serve it, in an address family it must protect, is refused at
// plan and again at commit. The engine knows what a change does; the control
// plane, through a FleetProver, knows what's shown to serve, what DNS holds and
// which leases fence it. Whatever the prover can't show counts against the
// change, and accepting the stated outage is the only way through.

// FleetEdit is an edit of a change as the fleet guard reads it: a route's or a
// service's spec and servers, before and after.
type FleetEdit struct {
	Ref             resource.Ref
	ID              string
	Before, After   proto.Message
	Placed, Servers []string
}

// FleetGap is a family of a fleet domain that a change would leave with no
// server shown to serve it, and why, in words.
type FleetGap struct {
	Domain string
	// Family is 4 or 6.
	Family int
	// Reason says why, for a surface with words of its own, such as
	// "ipv6_unchecked", "no_upstream" or "uncertain".
	Reason  string
	Message string
}

// FleetLeaving is one record of a server a change takes off a fleet domain, and
// how long caches may still send visitors there once it comes out of DNS.
type FleetLeaving struct {
	Domain     string
	Family     int
	Server     string
	ServerName string `json:",omitempty"`
	Address    string
	// TTL is the record's, as read live at its provider, in seconds; 0 where
	// Proxied, as caches hold the provider's addresses, not the server's.
	TTL     int  `json:",omitempty"`
	Proxied bool `json:",omitempty"`
}

// FleetOutage is what a change would cost fleet domains: each family left with
// no server shown to serve it, and each leaving server's records.
type FleetOutage struct {
	Gaps    []FleetGap     `json:",omitempty"`
	Leaving []FleetLeaving `json:",omitempty"`
}

// Refused says the guard refuses the change unless its outage is accepted.
func (o *FleetOutage) Refused() bool { return o != nil && len(o.Gaps) > 0 }

// Empty says the change costs no fleet domain anything.
func (o *FleetOutage) Empty() bool { return o == nil || len(o.Gaps) == 0 && len(o.Leaving) == 0 }

// GrewFrom says o holds something reviewed doesn't: a family more without a
// server shown to serve it, a leaving record more, or a longer cache window.
func (o *FleetOutage) GrewFrom(reviewed *FleetOutage) bool {
	if o == nil {
		return false
	}
	if reviewed == nil {
		reviewed = &FleetOutage{}
	}
	for _, g := range o.Gaps {
		if !slices.ContainsFunc(reviewed.Gaps, func(r FleetGap) bool { return strings.EqualFold(r.Domain, g.Domain) && r.Family == g.Family }) {
			return true
		}
	}
	for _, l := range o.Leaving {
		i := slices.IndexFunc(reviewed.Leaving, func(r FleetLeaving) bool {
			return strings.EqualFold(r.Domain, l.Domain) && r.Family == l.Family && r.Server == l.Server && r.Address == l.Address
		})
		if i < 0 || l.TTL > reviewed.Leaving[i].TTL || !l.Proxied && reviewed.Leaving[i].Proxied {
			return true
		}
	}
	return false
}

// FamilyName is "IPv4" or "IPv6".
func FamilyName(family int) string {
	if family == 6 {
		return "IPv6"
	}
	return "IPv4"
}

// notes are what a plan says of its outage: each gap, then when visitors stop
// being sent to each leaving server.
func (o *FleetOutage) notes() []Note {
	if o == nil {
		return nil
	}
	var out []Note
	for _, g := range o.Gaps {
		out = append(out, Note{Reason: "fleet_outage", Names: []string{g.Domain, FamilyName(g.Family), g.Reason}, Message: g.Message})
	}
	type key struct{ domain, server string }
	seen := map[key]bool{}
	for _, l := range o.Leaving {
		k := key{strings.ToLower(l.Domain), l.Server}
		if seen[k] {
			continue
		}
		seen[k] = true
		name := cmpOr(l.ServerName, l.Server)
		ttl := 0
		proxied := true
		for _, m := range o.Leaving {
			if strings.EqualFold(m.Domain, l.Domain) && m.Server == l.Server {
				ttl = max(ttl, m.TTL)
				proxied = proxied && m.Proxied
			}
		}
		n := Note{Reason: "fleet_cache_window", Names: []string{l.Domain, name}, ServerIDs: []string{l.Server}}
		if proxied {
			n.Message = fmt.Sprintf("%s stops serving %s as this applies. Cloudflare stops sending visitors to %s once its record comes out.", name, l.Domain, name)
		} else {
			n.Names = append(n.Names, strconv.Itoa(ttl))
			n.Message = fmt.Sprintf("%s stops serving %s as this applies. Visitors may still be sent to it until its record comes out, and for up to %s after as caches expire.", name, l.Domain, cacheWords(ttl))
		}
		out = append(out, n)
	}
	return out
}

// cacheWords says a TTL in seconds as a person reads it.
func cacheWords(ttl int) string {
	switch {
	case ttl <= 0:
		return "a moment"
	case ttl < 60:
		return fmt.Sprintf("%d seconds", ttl)
	case ttl == 60:
		return "1 minute"
	case ttl%3600 == 0 && ttl >= 3600:
		if ttl == 3600 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", ttl/3600)
	case ttl%60 == 0:
		return fmt.Sprintf("%d minutes", ttl/60)
	default:
		return fmt.Sprintf("%d minutes", (ttl+59)/60)
	}
}

// FleetProver is the control plane's side of the fleet guard.
type FleetProver interface {
	// Outage reads what a change's edits would cost fleet domains, as planning
	// asks: it reads DNS live, under no lease.
	Outage(ctx context.Context, edits []FleetEdit) (*FleetOutage, error)
	// Hold takes the lease of every record set of every fleet domain the edits
	// touch, reads each live under it, works out what the change would cost, and
	// runs commit with that and a fence. The commit's transaction calls the fence
	// before it writes, which fails once any lease is no longer the holder's.
	Hold(ctx context.Context, edits []FleetEdit, commit func(ctx context.Context, outage *FleetOutage, fence func(context.Context, *store.Tx) error) error) error
}

// SetFleetProver has the engine guard fleet domains with p (ADR 0147). Nil, as
// tests that serve no fleet domain leave it, guards nothing.
func (e *Engine) SetFleetProver(p FleetProver) { e.fleetProver = p }

// fleetEdits are the edits of items the fleet guard reads: each route the change
// changes, and each service it takes off a server or deletes. A service's edit that
// keeps every server it's on, as a deploy, can't shrink what serves a domain.
func fleetEdits(items []item) []FleetEdit {
	var out []FleetEdit
	for i := range items {
		it := &items[i]
		if (it.ref.Kind != routeKind && it.ref.Kind != serviceKind) || !it.changes() {
			continue
		}
		if it.ref.Kind == serviceKind && it.spec != nil && !slices.ContainsFunc(it.placed, func(s string) bool { return !slices.Contains(it.servers, s) }) {
			continue
		}
		out = append(out, FleetEdit{Ref: it.ref, ID: it.id, Before: it.current, After: it.spec, Placed: slices.Clone(it.placed), Servers: slices.Clone(it.servers)})
	}
	return out
}

// guarded says the fleet guard reads this change: a compromised server's
// removal is never refused (ADR 0090, ADR 0147).
func (e *Engine) guarded(removal *Removal) bool {
	return e.fleetProver != nil && (removal == nil || !removal.Compromised)
}

// planFleetOutage is what planning a change says of fleet domains.
func (e *Engine) planFleetOutage(ctx context.Context, items []item, removal *Removal) (*FleetOutage, error) {
	if !e.guarded(removal) {
		return nil, nil
	}
	edits := fleetEdits(items)
	if len(edits) == 0 {
		return nil, nil
	}
	outage, err := e.fleetProver.Outage(ctx, edits)
	if err != nil || outage.Empty() {
		return nil, err
	}
	return outage, nil
}

// fleetGate says the fleet guard has passed a transaction's writes. Only
// writeRevision writes a revision, and only with a gate (ADR 0147).
type fleetGate struct {
	tx *store.RevisionTx
	// checked says the guard read the change's items, so any of them may be
	// written; keeps, instead, that the writes keep every placement and route as
	// it is, which writeRevision checks itself.
	checked bool
	keeps   bool
}

// passed is the gate of a transaction whose writes the guard has read.
func passed(tx *store.RevisionTx) fleetGate { return fleetGate{tx: tx, checked: true} }

// keepsServing is the gate of a transaction whose writes change no route, and no
// service's placement: a pull's digest, an SSH port, a retired volume, the first
// start's settings.
func keepsServing(tx *store.RevisionTx) fleetGate { return fleetGate{tx: tx, keeps: true} }

// writeRevision records a revision, and places it on servers when place is set.
// It is the only caller of RevisionTx.AddRevision and RevisionTx.PlaceRevision,
// which a test checks, so nothing writes a route or a placement the fleet guard
// hasn't read.
func writeRevision(ctx context.Context, g fleetGate, r store.NewRevision, place bool, servers []string, at time.Time) (store.Revision, error) {
	tx := g.tx
	if tx == nil || !g.checked && !g.keeps {
		return store.Revision{}, fmt.Errorf("%s %s: a revision is written only once the fleet guard has read it (ADR 0147)", r.Kind, r.Name)
	}
	if g.keeps && !g.checked {
		switch resource.Kind(r.Kind) {
		case routeKind:
			return store.Revision{}, fmt.Errorf("%s %s: a route's revision is written only once the fleet guard has read it (ADR 0147)", r.Kind, r.Name)
		case serviceKind:
			if !place {
				return store.Revision{}, fmt.Errorf("%s %s: a service's revision keeps its placement (ADR 0147)", r.Kind, r.Name)
			}
			if r.Number > 1 {
				was, err := tx.Placement(ctx, r.ID, r.Number-1)
				if err != nil {
					return store.Revision{}, err
				}
				if !slices.Equal(sortedCopy(was), sortedCopy(servers)) {
					return store.Revision{}, fmt.Errorf("%s %s: a revision that moves a service is written only once the fleet guard has read it (ADR 0147)", r.Kind, r.Name)
				}
			}
		}
	}
	rev, err := tx.AddRevision(ctx, r)
	if err != nil || !place {
		return rev, err
	}
	return rev, tx.PlaceRevision(ctx, rev.ID, rev.Revision, servers, at)
}

func sortedCopy(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

// guardCommit runs commit under the fleet guard: with the leases of every record
// set it reads held, its fence checked in the commit's transaction, and the
// outage the change would cost compared with the one that was reviewed. An
// outage is let through only where the person accepted it and it hasn't grown.
func (e *Engine) guardCommit(ctx context.Context, c store.Change, items []item, plan *Plan, reviewed *FleetOutage, by By, commit func(ctx context.Context, check func(context.Context, *store.Tx) error) error) error {
	if !e.guarded(plan.Removes) {
		return commit(ctx, func(context.Context, *store.Tx) error { return nil })
	}
	edits := fleetEdits(items)
	if len(edits) == 0 {
		return commit(ctx, func(context.Context, *store.Tx) error { return nil })
	}
	return e.fleetProver.Hold(ctx, edits, func(ctx context.Context, outage *FleetOutage, fence func(context.Context, *store.Tx) error) error {
		if err := e.fleetVerdict(c, outage, reviewed, by); err != nil {
			return err
		}
		e.fleetPassed(c)
		return commit(ctx, fence)
	})
}

// fleetVerdict says whether a change may commit with outage, as reviewed was
// planned and by applies it.
func (e *Engine) fleetVerdict(c store.Change, outage, reviewed *FleetOutage, by By) error {
	if !outage.Refused() {
		return nil
	}
	first := outage.Gaps[0]
	if by.AcceptsFleetOutage && reviewed.Refused() {
		if !outage.GrewFrom(reviewed) {
			return nil
		}
		for _, g := range outage.Gaps {
			if !slices.ContainsFunc(reviewed.Gaps, func(r FleetGap) bool { return strings.EqualFold(r.Domain, g.Domain) && r.Family == g.Family }) {
				first = g
				break
			}
		}
		e.fleetRefused(c, outage, by)
		return fault.New(ErrPlanChanged, "this now also leaves %s with no server shown to serve it over %s, so nothing changed. Plan it again", first.Domain, FamilyName(first.Family))
	}
	e.fleetRefused(c, outage, by)
	return fault.New(ErrFleetOutage, "%s, so nothing changed. Plan it again, or stop serving anyway", strings.TrimSuffix(first.Message, "."))
}

// ErrFleetOutage is a change the fleet guard refuses: it would leave a fleet
// domain with no server shown to serve it in a family (ADR 0147).
var ErrFleetOutage = fmt.Errorf("%w: it would leave a fleet domain without a server shown to serve it", ErrPlanChanged)

// FleetRefusal is an automatic change the fleet guard has kept refusing, for an
// alert once it has for FleetRefusalAlertAfter.
type FleetRefusal struct {
	Summary, Change, Domain string
	Family                  int
	Message                 string
	Since, Last             time.Time
}

// FleetRefusalAlertAfter is how long an automatic change is refused before
// CONDITION_FLEET_UNPROVEN fires (ADR 0147).
const FleetRefusalAlertAfter = 30 * time.Minute

// fleetRefusalForget is how long a refusal waits to be tried again before it
// counts as no longer wanted.
const fleetRefusalForget = 15 * time.Minute

type fleetRefusals struct {
	mu   sync.Mutex
	byID map[string]*FleetRefusal
}

func refusalKey(summary, domain string, family int) string {
	return fmt.Sprintf("%s\x00%s\x00%d", summary, strings.ToLower(domain), family)
}

// fleetRefused notes a refusal of a change Dockwell proposed on its own.
func (e *Engine) fleetRefused(c store.Change, outage *FleetOutage, by By) {
	if cmpOr(by.Actor, c.Actor) != SystemActor {
		return
	}
	now := e.now()
	e.refusals.mu.Lock()
	defer e.refusals.mu.Unlock()
	if e.refusals.byID == nil {
		e.refusals.byID = map[string]*FleetRefusal{}
	}
	for _, g := range outage.Gaps {
		k := refusalKey(c.Summary, g.Domain, g.Family)
		r := e.refusals.byID[k]
		if r == nil {
			r = &FleetRefusal{Summary: c.Summary, Domain: g.Domain, Family: g.Family, Since: now}
			e.refusals.byID[k] = r
		}
		r.Change, r.Message, r.Last = c.ID, g.Message, now
	}
}

// fleetPassed forgets the refusals of an automatic change that now commits.
func (e *Engine) fleetPassed(c store.Change) {
	e.refusals.mu.Lock()
	defer e.refusals.mu.Unlock()
	for k, r := range e.refusals.byID {
		if r.Summary == c.Summary {
			delete(e.refusals.byID, k)
		}
	}
}

// NoteFleetRefusal notes that an automatic change was refused at plan, before
// it was ever applied, as lost-replica recovery's is.
func (e *Engine) NoteFleetRefusal(c store.Change, outage *FleetOutage) {
	e.fleetRefused(c, outage, system)
}

// FleetRefusals are the automatic changes the fleet guard has refused for
// FleetRefusalAlertAfter or longer, and tried again since within
// fleetRefusalForget, for CONDITION_FLEET_UNPROVEN.
func (e *Engine) FleetRefusals() []FleetRefusal {
	now := e.now()
	e.refusals.mu.Lock()
	defer e.refusals.mu.Unlock()
	var out []FleetRefusal
	for k, r := range e.refusals.byID {
		if now.Sub(r.Last) > fleetRefusalForget {
			delete(e.refusals.byID, k)
			continue
		}
		if now.Sub(r.Since) >= FleetRefusalAlertAfter {
			out = append(out, *r)
		}
	}
	slices.SortFunc(out, func(a, b FleetRefusal) int { return strings.Compare(a.Domain+a.Summary, b.Domain+b.Summary) })
	return out
}

// routeDomain is the domain a route edit is about, before or after.
func routeDomain(ed FleetEdit) string {
	if rt, ok := ed.After.(*resourcev1.Route); ok && rt.GetDomain() != "" {
		return rt.GetDomain()
	}
	rt, _ := ed.Before.(*resourcev1.Route)
	return rt.GetDomain()
}

// keepGapped leaves out of a rollback the route edits of domains it would leave
// with no server shown to serve them: those routes keep the servers the failed
// change left them, which serve, and the rest rolls back (ADR 0147). It says
// which, for the change's end.
func keepGapped(edits []Edit, items []item, outage *FleetOutage) ([]Edit, []Note) {
	if !outage.Refused() {
		return edits, nil
	}
	gapped := map[string]bool{}
	for _, g := range outage.Gaps {
		gapped[strings.ToLower(g.Domain)] = true
	}
	var notes []Note
	kept := slices.DeleteFunc(slices.Clone(edits), func(ed Edit) bool {
		if ed.Ref.Kind != routeKind {
			return false
		}
		i := slices.IndexFunc(items, func(it item) bool { return it.ref == ed.Ref })
		if i < 0 {
			return false
		}
		it := &items[i]
		domain := routeDomain(FleetEdit{Before: it.current, After: it.spec})
		if !gapped[strings.ToLower(domain)] {
			return false
		}
		added := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return slices.Contains(it.servers, s) })
		notes = append(notes, Note{
			Reason: "fleet_rollback_kept", Ref: it.ref, Names: append([]string{domain}, added...), ServerIDs: added,
			Message: domain + " keeps its servers as they are, as rolling it back would leave it with no server shown to serve it. Plan it again once another server serves it.",
		})
		return true
	})
	return kept, notes
}
