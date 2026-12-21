// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// Replacement first (ADR 0147). Where the fleet guard refuses to move a replica
// in one change, because nothing yet shows its new copy serves the fleet domains
// the old one is part of, the move runs in two: a change that only adds the
// replacement beside the source, which shrinks nothing, and, once the guard's own
// evidence shows the replacement serving, a change that takes the source off.
// Lost-replica recovery and a drain share both steps: replacementEdit builds the
// first, the change that places it tracks it in its own transaction, and
// takeOffReplaced proposes the second only once the guard would let it through,
// so a refusal leaves no change behind to pile up.

// Replacement is a replica added beside its source, for a change that takes the
// source off once it's shown serving.
type Replacement struct {
	// Service is the service's ID, Ref its reference.
	Service string
	Ref     resource.Ref
	// Source is the server the replica comes off, Target the one its
	// replacement runs on.
	Source, Target string
	// Change is the change that placed the replacement.
	Change string `json:",omitempty"`
	// Drain says a drain placed it, not lost-replica recovery; Hold that the
	// drain is a reboot's or a Docker upgrade's, whose change waits for the
	// source to come off before its server restarts, and which cordons nothing.
	Drain bool `json:",omitempty"`
	Hold  bool `json:",omitempty"`
}

func (r Replacement) key() string { return r.Service + "/" + r.Source }

// replacementsSetting keeps the replacements in flight, a few at most.
const replacementsSetting = "fleet.replacements"

func readReplacements(ctx context.Context, tx *store.Tx) (map[string]Replacement, error) {
	out := map[string]Replacement{}
	b, err := tx.GetSetting(ctx, replacementsSetting)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}

func writeReplacements(ctx context.Context, tx *store.Tx, m map[string]Replacement) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, replacementsSetting, b)
}

// replacementOf is the replacement tracked for service's replica on source.
func replacementOf(ctx context.Context, tx *store.Tx, service, source string) (Replacement, bool) {
	m, err := readReplacements(ctx, tx)
	if err != nil {
		return Replacement{}, false
	}
	r, ok := m[Replacement{Service: service, Source: source}.key()]
	return r, ok
}

// replacementEdit is the first step: it's edit of it that runs a replica on
// each of targets beside what's placed now, sources among it, and the
// replacements it makes, one per source, each paired with a target in order.
func replacementEdit(it *item, sources, targets []string, drain bool) (Edit, []Replacement) {
	servers := slices.Clone(it.placed)
	for _, t := range targets {
		if !slices.Contains(servers, t) {
			servers = append(servers, t)
		}
	}
	slices.Sort(servers)
	var out []Replacement
	for i, s := range sources {
		if i < len(targets) {
			out = append(out, Replacement{Service: it.id, Ref: it.ref, Source: s, Target: targets[i], Drain: drain})
		}
	}
	return Edit{Ref: it.ref, Spec: it.current, Base: it.base, Servers: servers}, out
}

// commitReplacements keeps, in the transaction of change c, what its items leave
// in flight: the replacements its plan places are tracked, and those its items
// settle let go, as the source comes off, the service or a replica's server goes,
// or the replacement does. removed is a server the change takes out of the
// fleet, if any.
func commitReplacements(ctx context.Context, tx *store.Tx, c store.Change, placing []Replacement, items []item, removed string) error {
	m, err := readReplacements(ctx, tx)
	if err != nil {
		return err
	}
	before := len(m)
	for i := range items {
		it := &items[i]
		if it.ref.Kind != serviceKind || it.id == "" {
			continue
		}
		for k, r := range m {
			if r.Service == it.id && (it.spec == nil || !slices.Contains(it.servers, r.Source) || !slices.Contains(it.servers, r.Target)) {
				delete(m, k)
			}
		}
	}
	if removed != "" {
		for k, r := range m {
			if r.Source == removed || r.Target == removed {
				delete(m, k)
			}
		}
	}
	for _, r := range placing {
		r.Change = c.ID
		m[r.key()] = r
	}
	if len(m) == before && len(placing) == 0 {
		return nil
	}
	return writeReplacements(ctx, tx, m)
}

// reconcileReplacements lets go of what the store no longer has in flight, as
// after a restore: a replacement whose service is gone, whose source or target
// isn't placed, or whose server isn't in the fleet; and a drain's whose source
// isn't cordoned any more. It returns what's left.
func (e *Engine) reconcileReplacements(ctx context.Context) (map[string]Replacement, error) {
	var out map[string]Replacement
	err := e.db.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		m, err := readReplacements(ctx, tx)
		if err != nil || len(m) == 0 {
			out = m
			return err
		}
		before := len(m)
		hosts, err := e.hostsOf(ctx, tx)
		if err != nil {
			return err
		}
		for k, r := range m {
			keep, err := replacementInFlight(ctx, tx, r, hosts[r.Source].GetCordoned())
			if err != nil {
				return err
			}
			if !keep {
				delete(m, k)
			}
		}
		out = m
		if len(m) == before {
			return nil
		}
		return writeReplacements(ctx, tx, m)
	})
	return out, err
}

func replacementInFlight(ctx context.Context, tx *store.Tx, r Replacement, cordoned bool) (bool, error) {
	res, err := tx.GetResourceByID(ctx, r.Service)
	if errors.Is(err, store.ErrNotFound) || err == nil && res.Spec == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	placed, err := tx.Placement(ctx, res.ID, res.Revision)
	if err != nil {
		return false, err
	}
	if !slices.Contains(placed, r.Source) || !slices.Contains(placed, r.Target) {
		return false, nil
	}
	for _, s := range []string{r.Source, r.Target} {
		srv, err := tx.GetServer(ctx, s)
		if errors.Is(err, store.ErrNotFound) || err == nil && srv.RevokedAt != nil {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return !r.Drain || r.Hold || cordoned, nil
}

// TrackedDrains are the drains still taking replicas off their servers, as each
// waits for a replacement to be shown serving: by server, the drain's change.
func TrackedDrains(ctx context.Context, tx *store.Tx) (map[string]string, error) {
	m, err := readReplacements(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range m {
		if r.Drain && r.Change != "" {
			out[r.Source] = r.Change
		}
	}
	return out, nil
}

// wouldRefuse is what the fleet guard says of edits now, without planning a
// change: what lets takeOffReplaced propose only what it would let through.
func (e *Engine) wouldRefuse(ctx context.Context, edits []Edit) (*FleetOutage, error) {
	if !e.guarded(nil) {
		return nil, nil
	}
	items, err := e.items(ctx, edits, false)
	if err != nil {
		return nil, err
	}
	return e.planFleetOutage(ctx, items, nil)
}

// takeOffReplaced is the second step, shared: p takes a replaced replica's
// source off. It's proposed and started only where the guard lets it through
// now; otherwise the refusal is noted, under its own identity (the kind of
// change, the domain, and the sources it takes off), and nothing is proposed, so
// retrying leaves nothing behind.
func (e *Engine) takeOffReplaced(ctx context.Context, p Proposal, kind string, sources []string) error {
	outage, err := e.wouldRefuse(ctx, p.Edits)
	if err != nil {
		return err
	}
	if outage.Refused() {
		e.fleetRefused(ctx, store.Change{Summary: p.Summary, Actor: SystemActor}, outage, system, kind, sources)
		return nil
	}
	plan, err := e.Propose(ctx, p)
	if err != nil {
		return err
	}
	if plan.FleetOutage.Refused() {
		// The guard's evidence changed in between: nothing is kept of it.
		_ = e.Discard(ctx, plan.Change, system)
		e.fleetRefused(ctx, store.Change{ID: plan.Change, Summary: p.Summary, Actor: SystemActor}, plan.FleetOutage, system, kind, sources)
		return nil
	}
	if err := e.Start(ctx, plan.Change, system); err != nil && !errors.Is(err, ErrPending) {
		_ = e.Discard(ctx, plan.Change, system)
		return err
	}
	return nil
}

// finishDrains takes each drained replica off its source once its replacement is
// shown serving, the drain's second step, and lets go of what's no longer in
// flight. Lost-replica recovery's own are taken off by its worker, which knows
// whether the source is still lost.
func (e *Engine) finishDrains(ctx context.Context) error {
	m, err := e.reconcileReplacements(ctx)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		r := m[k]
		if !r.Drain || ctx.Err() != nil {
			continue
		}
		var ed Edit
		var source, target string
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			it, err := e.lossService(ctx, tx, r.Service)
			if err != nil {
				return err
			}
			servers := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == r.Source })
			ed = Edit{Ref: it.ref, Spec: it.current, Base: it.base, Servers: servers}
			fleet, err := e.fleetOf(ctx, tx)
			if err != nil {
				return err
			}
			source, target = serverNamesList(fleet, []string{r.Source}), serverNamesList(fleet, []string{r.Target})
			return nil
		}); err != nil {
			return err
		}
		err := e.takeOffReplaced(ctx, Proposal{
			Summary: fmt.Sprintf("Finish draining %s: take %s off it", source, r.Ref.Name), Actor: system.Actor, Via: system.Via,
			Edits: []Edit{ed}, Drains: []string{r.Source}, Finishes: r.Change,
			Notes: []Note{{Reason: "drain_replaced", Ref: r.Ref, Names: []string{r.Ref.Name, source, target}, Message: fmt.Sprintf("%s's replica on %s comes off, as the one on %s is shown serving its domains", r.Ref.Name, source, target)}},
		}, "drain", []string{r.Source})
		if err != nil && ctx.Err() == nil {
			// Another change of the service won, or it moved since: tried again next time.
			e.logger.WarnContext(ctx, "can't finish draining a replica yet", slog.String("service", r.Ref.Name), slog.String("server", source), slog.String("error", err.Error()))
		}
	}
	return nil
}

// replacementsWait says what change waits for before any of its servers
// restarts, in words for its step, or "" where it waits for nothing. For each
// source it replaces: a replacement it placed that isn't yet shown serving; a
// replica still placed on the source, as a removal that failed and rolled back
// leaves it; or another change still taking a replica off it.
func (e *Engine) replacementsWait(ctx context.Context, change string, replaces []Replacement) (string, error) {
	var why string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, r := range replaces {
			if !r.Hold {
				continue
			}
			w, err := e.replacementWaitIn(ctx, tx, change, r.Source, replaces)
			if err != nil || w != "" {
				why = w
				return err
			}
		}
		return nil
	})
	return why, err
}

func (e *Engine) replacementWaitIn(ctx context.Context, tx *store.Tx, change, server string, replaces []Replacement) (string, error) {
	name := func(id string) string {
		if s, err := tx.GetServer(ctx, id); err == nil {
			return s.Name
		}
		return id
	}
	m, err := readReplacements(ctx, tx)
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		r := m[k]
		if r.Change != change || r.Source != server || !r.Hold {
			continue
		}
		return fmt.Sprintf("Waiting for %s to serve from %s", r.Ref.Name, name(r.Target)), nil
	}
	for _, r := range replaces {
		if r.Source != server || !r.Hold {
			continue
		}
		res, err := tx.GetResourceByID(ctx, r.Service)
		if errors.Is(err, store.ErrNotFound) || err == nil && res.Spec == nil {
			continue
		}
		if err != nil {
			return "", err
		}
		placed, err := tx.Placement(ctx, res.ID, res.Revision)
		if err != nil {
			return "", err
		}
		if slices.Contains(placed, server) {
			return fmt.Sprintf("Waiting for %s to come off %s", r.Ref.Name, name(server)), nil
		}
	}
	ids, err := tx.ChangesIn(ctx, store.ChangeApplying)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		if id == change {
			continue
		}
		drains, err := e.drainsOfChange(ctx, tx, id)
		if err != nil {
			return "", err
		}
		if slices.Contains(drains, server) {
			return fmt.Sprintf("Waiting for its replicas to come off %s", name(server)), nil
		}
	}
	return "", nil
}

// resumeGated resumes each change waiting before a server restarts whose
// sources have all come off: the reboot or upgrade goes on.
func (e *Engine) resumeGated(ctx context.Context) error {
	e.pmu.Lock()
	ids := slices.Collect(maps.Keys(e.gated))
	e.pmu.Unlock()
	slices.Sort(ids)
	var ready []string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, id := range ids {
			c, err := tx.GetChange(ctx, id)
			if errors.Is(err, store.ErrNotFound) || err == nil && c.State != store.ChangeApplying {
				e.ungate(id)
				continue
			}
			if err != nil {
				return err
			}
			p := readPlan(c)
			clear := true
			if p != nil && p.plan != nil {
				for _, r := range p.plan.Replaces {
					why, err := e.replacementWaitIn(ctx, tx, id, r.Source, p.plan.Replaces)
					if err != nil {
						return err
					}
					clear = clear && why == ""
				}
			}
			if clear {
				ready = append(ready, id)
			}
		}
		return nil
	})
	if err != nil || len(ready) == 0 {
		return err
	}
	// Each stays waiting until its run passes the wait: a resume that can't run
	// now, as one still running or a server away, is tried again next time.
	return e.resumeChanges(ctx, ready, false)
}

func (e *Engine) ungate(id string) {
	e.pmu.Lock()
	delete(e.gated, id)
	e.pmu.Unlock()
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
