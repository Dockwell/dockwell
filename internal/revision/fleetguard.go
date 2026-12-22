// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// The fleet guard (ADR 0147). A change that would leave a fleet domain with no
// server shown to serve it, in an address family it must protect, is refused at
// plan and again at commit. The engine knows what a change does; the control
// plane, through a FleetProver, knows what's shown to serve, what DNS holds and
// which leases fence it. Whatever the prover can't show counts against the
// change, and accepting the stated outage is the only way through.

// FleetEdit is an edit of a change as the fleet guard reads it: a route's, a
// service's or a server host's spec and servers, before and after.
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
	// Uncertain says the family is protected only because Dockwell can't tell
	// what DNS holds, whatever the reason shown: a change that becomes
	// uncertain at commit has grown, though a gap was reviewed.
	Uncertain bool `json:",omitempty"`
	// Address is, for a gap of a leaving server's address DNS still sends
	// visitors to, that address: each is a gap of its own.
	Address string `json:",omitempty"`
	// Until is, for an address out of DNS that caches may still hold, when
	// they stop, in Unix milliseconds.
	Until int64 `json:",omitempty"`
}

// exposedBeyond says g, of a leaving server's address, exposes more than
// reviewed did: live in DNS is more than cached, and cached is more the longer
// caches may hold it.
func (g FleetGap) exposedBeyond(reviewed FleetGap) bool {
	rank := func(x FleetGap) int {
		switch x.Reason {
		case "dns_cached":
			return 1
		case "still_in_dns":
			return 2
		}
		return 0
	}
	if rank(g) != rank(reviewed) {
		return rank(g) > rank(reviewed)
	}
	return g.Until > reviewed.Until
}

// FleetLeaving is one record of a server a change takes off a fleet domain, and
// how long caches may still send visitors there once it comes out of DNS.
type FleetLeaving struct {
	Domain     string
	Family     int
	Server     string
	ServerName string `json:",omitempty"`
	Address    string
	// Scope is the provider and zone the record is at, as "kind/zone", so a
	// domain published at two providers has a record at each.
	Scope string `json:",omitempty"`
	// TTL is the record's, as read live at its provider, in seconds; 0 where
	// Proxied, as caches hold the provider's addresses, not the server's.
	TTL     int  `json:",omitempty"`
	Proxied bool `json:",omitempty"`
}

// window is how long caches may send visitors to the record once it's out.
func (l FleetLeaving) window() int {
	if l.Proxied {
		return 0
	}
	return l.TTL
}

// FleetRestart is a service a change moves: a copy comes off a server and one
// goes onto another, its count kept. It's a restart of that service, as a
// deploy of a single replica is, stated on the plan, not a departure (ADR
// 0147). Unavailable says no copy it keeps is shown serving meanwhile.
type FleetRestart struct {
	Domain      string
	Service     string
	Servers     []string
	Unavailable bool `json:",omitempty"`
}

// FleetOutage is what a change would cost fleet domains: each family left with
// no server shown to serve it, each leaving server's records, and each service
// it restarts by moving it.
type FleetOutage struct {
	EntryMoves []Note         `json:",omitempty"`
	Gaps       []FleetGap     `json:",omitempty"`
	Leaving    []FleetLeaving `json:",omitempty"`
	Restarts   []FleetRestart `json:",omitempty"`
	// Touched are the fleet domains the guard read for the change, whether or
	// not they lose anything.
	Touched []string `json:",omitempty"`
}

// Refused says the guard refuses the change unless its outage is accepted.
func (o *FleetOutage) Refused() bool { return o != nil && len(o.Gaps) > 0 }

// Empty says the change costs no fleet domain anything, nor restarts a service
// it serves.
func (o *FleetOutage) Empty() bool {
	return o == nil || len(o.Gaps) == 0 && len(o.Leaving) == 0 && len(o.Restarts) == 0 && len(o.EntryMoves) == 0
}

// GrewFrom says o exposes something reviewed doesn't, whatever gaps remain: a
// family more without a server shown to serve it, one now uncertain that wasn't,
// a leaving record more, or a longer cache window. Records compare as a multiset,
// so a domain at two providers has each of its records matched once.
func (o *FleetOutage) GrewFrom(reviewed *FleetOutage) bool {
	return o.grownGap(reviewed) != nil || o.grownLeaving(reviewed)
}

// grownGap is a gap o has that reviewed doesn't cover, or nil.
func (o *FleetOutage) grownGap(reviewed *FleetOutage) *FleetGap {
	if o == nil {
		return nil
	}
	var was []FleetGap
	if reviewed != nil {
		was = reviewed.Gaps
	}
	for i := range o.Gaps {
		g := &o.Gaps[i]
		if !slices.ContainsFunc(was, func(r FleetGap) bool {
			uncertain := func(x FleetGap) bool { return x.Uncertain || x.Reason == "uncertain" }
			return strings.EqualFold(r.Domain, g.Domain) && r.Family == g.Family && r.Address == g.Address && (!uncertain(*g) || uncertain(r)) &&
				(g.Address == "" || !g.exposedBeyond(r))
		}) {
			return g
		}
	}
	return nil
}

func (o *FleetOutage) grownLeaving(reviewed *FleetOutage) bool {
	if o == nil {
		return false
	}
	type key struct {
		domain, server, address, scope string
		family                         int
	}
	keyOf := func(l FleetLeaving) key {
		return key{strings.ToLower(l.Domain), l.Server, l.Address, l.Scope, l.Family}
	}
	was := map[key][]int{}
	if reviewed != nil {
		for _, l := range reviewed.Leaving {
			was[keyOf(l)] = append(was[keyOf(l)], l.window())
		}
	}
	now := map[key][]int{}
	for _, l := range o.Leaving {
		now[keyOf(l)] = append(now[keyOf(l)], l.window())
	}
	for k, windows := range now {
		prior := was[k]
		if len(windows) > len(prior) {
			return true
		}
		slices.Sort(windows)
		slices.Sort(prior)
		// The longest now against the longest reviewed, and so on down.
		for i := range windows {
			if windows[len(windows)-1-i] > prior[len(prior)-1-i] {
				return true
			}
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
	out := slices.Clone(o.EntryMoves)
	for _, g := range o.Gaps {
		names := []string{g.Domain, FamilyName(g.Family), g.Reason}
		if g.Address != "" {
			names = append(names, g.Address)
		}
		out = append(out, Note{Reason: "fleet_outage", Names: names, Message: g.Message})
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
				ttl = max(ttl, m.window())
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
	restarted := map[string]bool{}
	for _, r := range o.Restarts {
		if restarted[r.Service] {
			continue
		}
		restarted[r.Service] = true
		where := human.List(r.Servers)
		n := Note{Reason: "fleet_restart", Names: []string{r.Service, where}, Message: fmt.Sprintf("%s restarts on %s.", r.Service, where)}
		if r.Unavailable {
			n.Names = append(n.Names, "unavailable")
			n.Message += fmt.Sprintf(" %s is unavailable until it starts there.", r.Service)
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

// FleetProver is the control plane's side of the fleet guard. Planning and
// committing ask it the same question, of the same pure decision: only where
// the evidence comes from differs.
type FleetProver interface {
	// Outage reads what a change's edits would cost fleet domains, as planning
	// asks: it reads DNS live, under no lease.
	Outage(ctx context.Context, edits []FleetEdit) (*FleetOutage, error)
	// Hold takes the lease of every record set of every fleet domain the edits
	// touch, reads each live under it, and runs commit with judge. The commit's
	// transaction calls judge before it writes: it fails once any lease is no
	// longer the holder's, reads what the change touches again from that
	// transaction, and decides, as of then, what the change would cost.
	Hold(ctx context.Context, edits []FleetEdit, commit func(ctx context.Context, judge func(context.Context, *store.Tx) (*FleetOutage, error)) error) error
}

// SetFleetProver has the engine guard fleet domains with p (ADR 0147). Nil, as
// tests that serve no fleet domain leave it, guards nothing.
func (e *Engine) SetFleetProver(p FleetProver) { e.fleetProver = p }

// asksToRun says a workload's spec asks for it to run.
func asksToRun(m proto.Message) bool {
	switch resource.RunIntent(m) {
	case resourcev1.DesiredRunState_DESIRED_RUN_STATE_UNSPECIFIED, resourcev1.DesiredRunState_DESIRED_RUN_STATE_RUNNING:
		return true
	default:
		return false
	}
}

// fleetEdits are the edits of items the fleet guard reads: each route the change
// changes; each service it takes off a server, deletes, or stops or pauses where
// it ran; and each server host it cordons or labels anew. A service's edit that keeps every
// server it's on running, as a deploy, can't shrink what serves a domain.
func fleetEdits(items []item) []FleetEdit {
	var out []FleetEdit
	for i := range items {
		it := &items[i]
		if !it.changes() {
			continue
		}
		switch it.ref.Kind {
		case "fleet.entry":
			if s, ok := it.current.(*resourcev1.FleetEntry); !ok || s.GetProvider() != "digitalocean" || it.spec != nil {
				continue
			}
		case routeKind:
		case serviceKind:
			leaves := slices.ContainsFunc(it.placed, func(s string) bool { return !slices.Contains(it.servers, s) })
			stops := it.spec != nil && it.current != nil && asksToRun(it.current) && !asksToRun(it.spec)
			if it.spec != nil && !leaves && !stops {
				continue
			}
		case hostKind:
			// A cordon, or new labels, which decide whether a server may be a
			// Hetzner entry's target.
			before, _ := it.current.(*resourcev1.ServerHost)
			after, _ := it.spec.(*resourcev1.ServerHost)
			if (before.GetCordoned() || !after.GetCordoned()) && maps.Equal(before.GetLabels(), after.GetLabels()) {
				continue
			}
		default:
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
// set it reads held, and, in the commit's transaction, the change judged again
// as of then and compared with what was reviewed. An outage is let through only
// where the person accepted it and the whole exposure hasn't grown.
func (e *Engine) guardCommit(ctx context.Context, c store.Change, items []item, plan *Plan, reviewed *FleetOutage, by By, commit func(ctx context.Context, check func(context.Context, *store.Tx) error) error) error {
	if !e.guarded(plan.Removes) {
		return commit(ctx, func(context.Context, *store.Tx) error { return nil })
	}
	edits := fleetEdits(items)
	if len(edits) == 0 {
		return commit(ctx, func(context.Context, *store.Tx) error { return nil })
	}
	var refused, judged *FleetOutage
	err := e.fleetProver.Hold(ctx, edits, func(ctx context.Context, judge func(context.Context, *store.Tx) (*FleetOutage, error)) error {
		return commit(ctx, func(ctx context.Context, tx *store.Tx) error {
			outage, err := judge(ctx, tx)
			if err != nil {
				return err
			}
			judged, refused = outage, nil
			if err := e.fleetVerdict(c, outage, reviewed, by); err != nil {
				refused = outage
				return err
			}
			return nil
		})
	})
	// What a refusal or a commit records is written once the commit's own
	// transaction is over.
	kind, servers := refusalKind(plan), departing(items)
	if refused != nil {
		e.fleetRefused(ctx, c, refused, by, kind, servers)
	} else if err == nil {
		e.fleetPassed(ctx, judged, kind, servers)
	}
	return err
}

// fleetVerdict says whether a change may commit with outage, as reviewed was
// planned and by applies it. It's pure: the same at every try.
func (e *Engine) fleetVerdict(_ store.Change, outage, reviewed *FleetOutage, by By) error {
	accepted := by.AcceptsFleetOutage && reviewed.Refused()
	if outage.Refused() && !accepted {
		first := outage.Gaps[0]
		return fault.New(ErrFleetOutage, "%s, so nothing changed. Plan it again, or stop serving anyway", strings.TrimSuffix(first.Message, "."))
	}
	if g := outage.grownGap(reviewed); g != nil {
		return fault.New(ErrPlanChanged, "this now also leaves %s with no server shown to serve it over %s, so nothing changed. Plan it again", g.Domain, FamilyName(g.Family))
	}
	if outage.grownLeaving(reviewed) {
		return fault.New(ErrPlanChanged, "visitors may now be sent to a server this takes off a fleet domain for longer than its plan says, so nothing changed. Plan it again")
	}
	return nil
}

// ErrFleetOutage is a change the fleet guard refuses: it would leave a fleet
// domain with no server shown to serve it in a family (ADR 0147).
var ErrFleetOutage = fmt.Errorf("%w: it would leave a fleet domain without a server shown to serve it", ErrPlanChanged)

// FleetRefusal is a change the fleet guard has kept refusing, for
// CONDITION_FLEET_UNPROVEN and Traffic path: an automatic change it has refused
// for FleetRefusalAlertAfter, or a rollback that kept a domain's servers.
type FleetRefusal struct {
	Summary, Change, Domain string
	// Kind is what kind of change was refused: "loss" for lost-replica
	// recovery, "drain" for a drain's, "rollback" for a rollback that kept a
	// domain's servers, or "change". With the domain, the family and the servers
	// it takes off, it's who the refusal is: the summary is only its words.
	Kind    string `json:",omitempty"`
	Family  int
	Message string
	// Reason, Address and Until are the gap's own, for a surface with words of
	// its own, as a plan's: the reason code, the leaving server's address
	// DNS still sends visitors to, and when caches stop holding it, in Unix
	// milliseconds. A refusal stored before they were kept has none, and reads
	// back with Message alone.
	Reason      string `json:",omitempty"`
	Address     string `json:",omitempty"`
	Until       int64  `json:",omitempty"`
	Since, Last time.Time
	// Kept says a rollback left the domain's servers as the failed change had
	// them, ServerIDs among them, as taking them off would leave the domain with
	// no server shown to serve it. It holds at once, until a change for the
	// domain commits.
	Kept      bool     `json:",omitempty"`
	ServerIDs []string `json:",omitempty"`
	// Routes are the domain's routes, by ID, as it was refused: the domain it's
	// of, which a hostname made again by other routes isn't (ADR 0147).
	Routes []string `json:",omitempty"`
}

// FleetRefusalAlertAfter is how long an automatic change is refused before
// CONDITION_FLEET_UNPROVEN fires (ADR 0147).
const FleetRefusalAlertAfter = 30 * time.Minute

// fleetRefusalForget is how long a refusal waits to be tried again before it
// counts as no longer wanted.
const fleetRefusalForget = 15 * time.Minute

// fleetRefusalsMost bounds what's kept: refusals are few, and each is a domain's.
const fleetRefusalsMost = 256

// fleetRefusalsSetting keeps the refusals, so their clock survives a restart.
const fleetRefusalsSetting = "fleet.refusals"

type fleetRefusals struct{ mu sync.Mutex }

func refusalKey(kind, domain string, family int, servers []string) string {
	return fmt.Sprintf("%s\x00%s\x00%d\x00%s", kind, strings.ToLower(domain), family, strings.Join(sortedCopy(servers), ","))
}

// refusalKind is the kind of change plan is, as a refusal is known by.
func refusalKind(plan *Plan) string {
	switch {
	case plan == nil:
		return "change"
	case plan.LossMove != nil:
		return "loss"
	case len(plan.Drains) > 0:
		return "drain"
	}
	return "change"
}

func readRefusals(ctx context.Context, tx *store.Tx) (map[string]FleetRefusal, error) {
	out := map[string]FleetRefusal{}
	b, err := tx.GetSetting(ctx, fleetRefusalsSetting)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}

// changeRefusals reads the refusals, lets change edit them, and saves what's
// left: refusals no longer tried are let go, and at most fleetRefusalsMost stay.
func (e *Engine) changeRefusals(ctx context.Context, change func(map[string]FleetRefusal)) error {
	e.refusals.mu.Lock()
	defer e.refusals.mu.Unlock()
	now := e.now()
	return e.db.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		m, err := readRefusals(ctx, tx)
		if err != nil {
			return err
		}
		change(m)
		for k := range m {
			if r := m[k]; !r.Kept && now.Sub(r.Last) > fleetRefusalForget {
				delete(m, k)
			}
		}
		// A refusal of a domain no route answers for any more is of nothing.
		if len(m) > 0 {
			served, err := e.routeDomains(ctx, tx)
			if err != nil {
				return err
			}
			for k := range m {
				r := m[k]
				if len(r.Routes) == 0 {
					r.Routes = served[strings.ToLower(r.Domain)]
					m[k] = r
				}
				if !r.of(served) {
					delete(m, k)
				}
			}
		}
		if len(m) > fleetRefusalsMost {
			keys := slices.Collect(maps.Keys(m))
			slices.SortFunc(keys, func(a, b string) int { return m[b].Last.Compare(m[a].Last) })
			for _, k := range keys[fleetRefusalsMost:] {
				delete(m, k)
			}
		}
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if was, err := tx.GetSetting(ctx, fleetRefusalsSetting); err == nil && bytes.Equal(was, b) || errors.Is(err, store.ErrNotFound) && len(m) == 0 {
			return nil
		}
		return tx.PutSetting(ctx, fleetRefusalsSetting, b)
	})
}

// fleetRefused notes a refusal of a change Dockwell proposed on its own: of
// kind, taking servers off each domain it would leave unproven.
func (e *Engine) fleetRefused(ctx context.Context, c store.Change, outage *FleetOutage, by By, kind string, servers []string) {
	if cmpOr(by.Actor, c.Actor) != SystemActor || !outage.Refused() {
		return
	}
	now := e.now()
	err := e.changeRefusals(ctx, func(m map[string]FleetRefusal) {
		for _, g := range outage.Gaps {
			k := refusalKey(kind, g.Domain, g.Family, servers)
			r, ok := m[k]
			if !ok {
				r = FleetRefusal{Kind: kind, Domain: g.Domain, Family: g.Family, Since: now, ServerIDs: sortedCopy(servers)}
			}
			r.Summary, r.Change, r.Message, r.Last = c.Summary, c.ID, g.Message, now
			r.Reason, r.Address, r.Until = g.Reason, g.Address, g.Until
			m[k] = r
		}
	})
	if err != nil {
		e.logger.WarnContext(ctx, "can't record a refused automatic change", slog.String("change", c.ID), slog.String("error", err.Error()))
	}
}

// fleetPassed forgets, once a change of kind commits, taking servers off the
// domains it touched, the refusals it resolves: those of the same kind taking
// the same servers off one of those domains, and every kept rollback's of them.
// A refusal of another domain, or of another change, keeps its clock.
func (e *Engine) fleetPassed(ctx context.Context, outage *FleetOutage, kind string, servers []string) {
	servers = sortedCopy(servers)
	// Every commit purges the refusals of domains whose routes are gone, as
	// changeRefusals does, whatever it touched.
	err := e.changeRefusals(ctx, func(m map[string]FleetRefusal) {
		for k := range m {
			r := m[k]
			if outage == nil || !slices.ContainsFunc(outage.Touched, func(d string) bool { return strings.EqualFold(d, r.Domain) }) {
				continue
			}
			if r.Kept || r.Kind == kind && slices.Equal(r.ServerIDs, servers) {
				delete(m, k)
			}
		}
	})
	if err != nil {
		e.logger.WarnContext(ctx, "can't forget a fleet refusal", slog.String("error", err.Error()))
	}
}

// keptRefusals notes the domains a rollback left with their servers.
func (e *Engine) keptRefusals(ctx context.Context, failed store.Change, outage *FleetOutage, kept []Note) {
	if len(kept) == 0 || outage == nil {
		return
	}
	now := e.now()
	err := e.changeRefusals(ctx, func(m map[string]FleetRefusal) {
		for i := range kept {
			domain := ""
			if names := kept[i].Names; len(names) > 0 {
				domain = names[0]
			}
			for _, g := range outage.Gaps {
				if !strings.EqualFold(g.Domain, domain) {
					continue
				}
				m[refusalKey("rollback", g.Domain, g.Family, kept[i].ServerIDs)] = FleetRefusal{
					Summary: "Roll back " + failed.Summary, Kind: "rollback", Change: failed.ID, Domain: g.Domain, Family: g.Family, Message: g.Message,
					Reason: g.Reason, Address: g.Address, Until: g.Until, Since: now, Last: now, Kept: true, ServerIDs: sortedCopy(kept[i].ServerIDs),
				}
			}
		}
	})
	if err != nil {
		e.logger.WarnContext(ctx, "can't record a rollback that kept a fleet domain's servers", slog.String("change", failed.ID), slog.String("error", err.Error()))
	}
}

// servedRefusals are the refusals kept, but for those of a domain no route
// answers for any more, as after a restore that brought back older ones.
func (e *Engine) servedRefusals(ctx context.Context) (map[string]FleetRefusal, error) {
	var m map[string]FleetRefusal
	err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		if m, err = readRefusals(ctx, tx); err != nil || len(m) == 0 {
			return err
		}
		served, err := e.routeDomains(ctx, tx)
		for k := range m {
			if r := m[k]; len(r.Routes) > 0 && !r.of(served) || len(r.Routes) == 0 && len(served[strings.ToLower(r.Domain)]) == 0 {
				delete(m, k)
			}
		}
		return err
	})
	return m, err
}

// FleetRefusals are the refusals CONDITION_FLEET_UNPROVEN holds for: automatic
// changes refused for FleetRefusalAlertAfter or longer, and tried again since
// within fleetRefusalForget, and every rollback that kept a domain's servers.
func (e *Engine) FleetRefusals(ctx context.Context) ([]FleetRefusal, error) {
	now := e.now()
	m, err := e.servedRefusals(ctx)
	if err != nil {
		return nil, err
	}
	var out []FleetRefusal
	for k := range m {
		if r := m[k]; r.Kept || now.Sub(r.Last) <= fleetRefusalForget && now.Sub(r.Since) >= FleetRefusalAlertAfter {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b FleetRefusal) int { return strings.Compare(a.Domain+a.Summary, b.Domain+b.Summary) })
	return out, nil
}

// FleetRefusalOf is the latest refusal of a domain, held or not yet, for
// Traffic path: the refused change and its reason.
func (e *Engine) FleetRefusalOf(ctx context.Context, domain string) (FleetRefusal, bool, error) {
	now := e.now()
	m, err := e.servedRefusals(ctx)
	if err != nil {
		return FleetRefusal{}, false, err
	}
	var best FleetRefusal
	found := false
	for k := range m {
		r := m[k]
		if !strings.EqualFold(r.Domain, domain) || !r.Kept && now.Sub(r.Last) > fleetRefusalForget {
			continue
		}
		if !found || r.Kept && !best.Kept || r.Last.After(best.Last) && r.Kept == best.Kept {
			best, found = r, true
		}
	}
	return best, found, nil
}

// routeDomain is the domain a route edit is about, before or after.
func routeDomain(ed FleetEdit) string {
	if rt, ok := ed.After.(*resourcev1.Route); ok && rt.GetDomain() != "" {
		return rt.GetDomain()
	}
	rt, _ := ed.Before.(*resourcev1.Route)
	return rt.GetDomain()
}

// of says the refusal is still of a domain served: one of the routes it was
// refused for still answers for its hostname.
func (r FleetRefusal) of(served map[string][]string) bool {
	now := served[strings.ToLower(r.Domain)]
	return slices.ContainsFunc(r.Routes, func(id string) bool { return slices.Contains(now, id) })
}

// routeDomains are the routes that answer for each domain now, by ID, the
// domains lowercased.
func (e *Engine) routeDomains(ctx context.Context, tx *store.Tx) (map[string][]string, error) {
	rows, err := tx.ListKind(ctx, string(routeKind))
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for i := range rows {
		if rows[i].Spec == nil {
			continue
		}
		it, err := e.load(ctx, tx, resource.Ref{Kind: routeKind, Scope: rows[i].Scope, Name: rows[i].Name})
		if err != nil {
			return nil, err
		}
		if rt, ok := it.current.(*resourcev1.Route); ok && rt.GetDomain() != "" {
			d := strings.ToLower(rt.GetDomain())
			out[d] = append(out[d], rows[i].ID)
		}
	}
	return out, nil
}

// keepGapped leaves out of a rollback the route edits of domains it would leave
// with no server shown to serve them: those routes keep the servers the failed
// change left them, which serve, and the rest rolls back (ADR 0147). It says
// which, for the change's end; the caller records them, so the condition holds
// and Traffic path offers taking them off again.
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

// departing are the servers items take off a route or a service: what a
// refusal of them is about, with the domain and the kind of change.
func departing(items []item) []string {
	var out []string
	for i := range items {
		it := &items[i]
		for _, s := range it.placed {
			if !slices.Contains(it.servers, s) && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	slices.Sort(out)
	return out
}

// FleetRefuses asks the fleet guard about an automatic change before anything of
// it is saved (ADR 0147). Refused, it records the refusal alone, for Traffic path
// and CONDITION_FLEET_UNPROVEN, and says so; no plan is made, so a change that's
// tried again on every tick leaves no history. It never accepts an outage.
func (e *Engine) FleetRefuses(ctx context.Context, p Proposal) (bool, error) {
	if !e.guarded(p.Removes) {
		return false, nil
	}
	items, err := e.items(ctx, p.Edits, false)
	if err != nil {
		return false, err
	}
	outage, err := e.planFleetOutage(ctx, items, p.Removes)
	if err != nil || !outage.Refused() {
		return false, err
	}
	e.fleetRefused(ctx, store.Change{Summary: p.Summary, Actor: cmpOr(p.Actor, SystemActor)}, outage, By{Actor: cmpOr(p.Actor, SystemActor)}, "change", departing(items))
	return true, nil
}

// ApplyAutomatic records and commits an automatic change of routes in one
// transaction, as the private network's measured paths are (ADR 0147). The
// fleet guard judges it inside that transaction, so a change it refuses at
// commit leaves nothing but its refusal, as FleetRefuses does before: no
// change, planned or discarded, for a change tried again on every tick.
func (e *Engine) ApplyAutomatic(ctx context.Context, p Proposal) error {
	if len(p.Edits) == 0 || slices.ContainsFunc(p.Edits, func(ed Edit) bool { return ed.Ref.Kind != routeKind }) {
		return fault.New(ErrInvalid, "only route edits apply automatically in one step")
	}
	c := store.Change{
		ID: id.New(id.Change), Summary: p.Summary, Actor: SystemActor,
		State: store.ChangePlanned, CreatedAt: e.now(), ProposedVia: ViaAutomatic,
	}
	if !e.enter() {
		return stopping(c.ID)
	}
	defer e.exit()
	items, err := e.items(ctx, p.Edits, false)
	if err != nil {
		return err
	}
	e.own(c.ID)
	if err := e.claim(c.ID, "", items, false); err != nil {
		e.letGo(ctx, c.ID)
		return err
	}
	r, err := e.commitOwned(ctx, c, nil, items, By{Actor: SystemActor, Via: ViaAutomatic}, &newChangePlan{notes: p.Notes})
	if err != nil {
		e.letGo(ctx, c.ID)
		return err
	}
	return e.run(context.WithoutCancel(ctx), r)
}
