// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

// Replacement first, by reconciliation (ADR 0147). Nothing records a move in
// flight. Each tick of the lost-replica worker reads, from the store as it is
// now, which servers are leaving (draining, or lost past a service's bound), how
// many copies each service is asked for, and where its copies are, and takes
// one step towards that: it adds replacements where too few copies are on
// servers that stay, takes a leaving copy off once enough do, and takes a
// surplus copy off where a server that was leaving stays after all. Each step is
// proposed only where the fleet guard would let it through, so a refused one
// leaves nothing behind, and the next tick decides again from what is there.
// Repeated drains, overlapping recovery, a lost server's return, a failed
// removal, an undo and a scale all converge from wherever placement is.

// replicaState is what the reconciler reads of one service, all of it current.
type replicaState struct {
	// placed are the servers its copies are on.
	placed []string
	// leaving are the servers its copies are leaving: draining, or lost.
	leaving map[string]bool
	// desired is how many copies the person asked for.
	desired int
	// pinned are the servers of the person's own latest placement: a surplus
	// copy comes off a server not among them first.
	pinned []string
	// eligible are the servers the scheduler would put a replacement on, best
	// first.
	eligible []string
}

// copyStep is one step towards what a service is asked for: copies to add,
// or one to take off, and whether that one is surplus rather than leaving.
type copyStep struct {
	add     []string
	remove  string
	surplus bool
}

func (s copyStep) none() bool { return len(s.add) == 0 && s.remove == "" }

// nextCopyStep is the reconciler's rule, pure: with copies on leaving
// servers and fewer than desired elsewhere, add replacements on eligible
// servers; with enough elsewhere, take a leaving copy off; with no leaving copy
// and more than desired, take a surplus copy off, not one the person pinned.
func nextCopyStep(s replicaState) copyStep {
	var keep, leave []string
	for _, p := range s.placed {
		if s.leaving[p] {
			leave = append(leave, p)
		} else {
			keep = append(keep, p)
		}
	}
	if len(leave) > 0 {
		if len(keep) < s.desired {
			var add []string
			for _, c := range s.eligible {
				if len(keep)+len(add) >= s.desired {
					break
				}
				if !slices.Contains(s.placed, c) && !s.leaving[c] && !slices.Contains(add, c) {
					add = append(add, c)
				}
			}
			return copyStep{add: add}
		}
		return copyStep{remove: leave[0]}
	}
	if len(keep) > s.desired && s.desired > 0 {
		for i := len(keep) - 1; i >= 0; i-- {
			if !slices.Contains(s.pinned, keep[i]) {
				return copyStep{remove: keep[i], surplus: true}
			}
		}
	}
	return copyStep{}
}

// automatic says a change was Dockwell's own move of copies, not the person's
// ask: a drain's, a reboot's or an upgrade's moves, a recovery, the reconciler's,
// or a rollback of one.
func automatic(c store.Change) bool {
	if IsRollback(c) {
		return true
	}
	p := readPlan(c)
	return p != nil && p.plan != nil && (len(p.plan.Drains) > 0 || p.plan.LossMove != nil || p.plan.Reconciles)
}

// desiredOf is how many copies the person asked for of it, and the servers of
// their own latest placement of it: a scheduled service's replica count, or for
// one pinned to servers, how many it was pinned to, by the latest revision a
// person made, not a drain, a recovery or the reconciler.
func (e *Engine) desiredOf(ctx context.Context, tx *store.Tx, it item, svc *resourcev1.Service) (int, []string, error) {
	pinned := slices.Clone(it.placed)
	row, err := tx.GetResource(ctx, string(serviceKind), it.ref.Scope, it.ref.Name)
	if err != nil {
		return 0, nil, err
	}
	for n := row.Revision; n >= 1; n-- {
		rev, err := tx.GetRevision(ctx, row.ID, n)
		if err != nil {
			return 0, nil, err
		}
		c, err := tx.GetChange(ctx, rev.ChangeID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return 0, nil, err
		}
		if err == nil && automatic(c) {
			continue
		}
		if pinned, err = tx.Placement(ctx, row.ID, n); err != nil {
			return 0, nil, err
		}
		break
	}
	if p := svc.GetPlacement(); p != nil && p.GetReplicas() > 0 {
		return int(p.GetReplicas()), pinned, nil
	}
	return len(pinned), pinned, nil
}

// drainState is why a server is draining: a person's drain, which cordons it,
// or a reboot's or an upgrade's that applies now, which moves only what the
// scheduler places.
type drainState struct {
	change  string
	restart bool
}

// drainingServers are the servers draining now, derived from the store: one
// cordoned by a drain, as the change that set its cordon says, and one a
// reboot or an upgrade that applies drains first.
func (e *Engine) drainingServers(ctx context.Context, tx *store.Tx) (map[string]drainState, error) {
	return drainingIn(ctx, tx)
}

func drainingIn(ctx context.Context, tx *store.Tx) (map[string]drainState, error) {
	out := map[string]drainState{}
	hosts, err := tx.ListKind(ctx, string(hostKind))
	if err != nil {
		return nil, err
	}
	for i := range hosts {
		r := &hosts[i]
		h := &resourcev1.ServerHost{}
		if r.Spec == nil || proto.Unmarshal(r.Spec, h) != nil || !h.GetCordoned() {
			continue
		}
		change, err := cordonedBy(ctx, tx, r)
		if err != nil {
			return nil, err
		}
		if change == "" {
			continue
		}
		c, err := tx.GetChange(ctx, change)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if p := readPlan(c); p != nil && p.plan != nil && slices.Contains(p.plan.Drains, r.Scope) {
			out[r.Scope] = drainState{change: change}
		}
	}
	ids, err := tx.ChangesIn(ctx, store.ChangeApplying)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		c, err := tx.GetChange(ctx, id)
		if err != nil {
			return nil, err
		}
		p := readPlan(c)
		if p == nil || p.plan == nil || len(p.plan.Drains) == 0 {
			continue
		}
		restarts := p.plan.disruptiveServers()
		for _, s := range p.plan.Drains {
			if _, ok := out[s]; !ok && slices.Contains(restarts, s) {
				out[s] = drainState{change: id, restart: true}
			}
		}
	}
	return out, nil
}

// cordonedBy is the change that cordoned host, as its revisions say: the first
// of the latest run of cordoned ones.
func cordonedBy(ctx context.Context, tx *store.Tx, host *store.Resource) (string, error) {
	change := ""
	for n := host.Revision; n >= 1; n-- {
		rev, err := tx.GetRevision(ctx, host.ID, n)
		if err != nil {
			return "", err
		}
		if !cordonedIn(rev.Spec) {
			break
		}
		change = rev.ChangeID
	}
	return change, nil
}

// cordonedIn says a host's stored spec cordons it.
func cordonedIn(spec []byte) bool {
	h := &resourcev1.ServerHost{}
	return spec != nil && proto.Unmarshal(spec, h) == nil && h.GetCordoned()
}

// DrainingServers are the servers draining now, by server, the change that
// drains each: a reboot's or an upgrade's while it applies, and a person's
// drain's while the server still holds a copy the reconciler will move off it
// (ADR 0118, ADR 0147). What stays for its data doesn't keep it draining.
func (e *Engine) DrainingServers(ctx context.Context, tx *store.Tx) (map[string]string, error) {
	states, err := drainingIn(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(states))
	for s, d := range states {
		moving := d.restart
		if !moving {
			placed, err := tx.ListPlaced(ctx, s)
			if err != nil {
				return nil, err
			}
			for i := range placed {
				if placed[i].Kind != string(serviceKind) {
					continue
				}
				it, err := e.lossService(ctx, tx, placed[i].ID)
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if svc, _ := it.current.(*resourcev1.Service); svc != nil {
					if why, _ := e.stateful(ctx, it.ref, svc, it.placed, false); why == "" {
						moving = true
						break
					}
				}
			}
		}
		if moving {
			out[s] = d.change
		}
	}
	return out, nil
}

// lostCopy is a service's copy on a lost server that recovery may move, with
// the move that says why.
type lostCopy struct {
	move LossMove
	// edit moves it in one change, where the scheduler chose one target.
	edit Edit
}

// reconcileStep is a step the reconciler takes for one service, read in a
// transaction and taken outside it.
type reconcileStep struct {
	it   item
	step copyStep
	// lost is the leaving copy's loss, where the copy is on a lost server.
	lost *lostCopy
	// drain is why its leaving copy's server drains, where it does.
	drain drainState
	names map[string]string
}

// reconcile takes one step for each service towards what it's asked for, from
// the store as it is now (ADR 0147). lost are the copies on lost servers that
// recovery may move, by service ID and server.
func (e *Engine) reconcile(ctx context.Context, lost map[string]map[string]*lostCopy) error {
	var steps []reconcileStep
	err := e.db.View(ctx, func(tx *store.Tx) error {
		draining, err := e.drainingServers(ctx, tx)
		if err != nil {
			return err
		}
		fleet, err := e.fleetOf(ctx, tx)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for i := range fleet {
			names[fleet[i].ID] = fleet[i].Name
		}
		ids, err := e.reconcileCandidates(ctx, tx, draining, lost)
		if err != nil {
			return err
		}
		for _, id := range ids {
			it, err := e.lossService(ctx, tx, id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			svc, _ := it.current.(*resourcev1.Service)
			if svc == nil || len(it.placed) == 0 {
				continue
			}
			if why, _ := e.stateful(ctx, it.ref, svc, it.placed, false); why != "" {
				continue
			}
			s := replicaState{placed: slices.Clone(it.placed), leaving: map[string]bool{}}
			var leavingList []string
			for _, p := range it.placed {
				d, drains := draining[p]
				// A reboot's or an upgrade's drain moves only what the scheduler
				// places: a pinned copy stays, as its plan said (ADR 0118).
				if drains && (!d.restart || svc.GetPlacement() != nil) || lost[id][p] != nil {
					s.leaving[p] = true
					leavingList = append(leavingList, p)
				}
			}
			if s.desired, s.pinned, err = e.desiredOf(ctx, tx, it, svc); err != nil {
				return err
			}
			if len(leavingList) > 0 {
				scheduled := it
				scheduled.spec = it.current
				result, err := e.placeAway(ctx, tx, scheduled, leavingList)
				var refusal *scheduler.Refusal
				if err != nil && !errors.As(err, &refusal) {
					return err
				}
				for _, a := range result.Add {
					s.eligible = append(s.eligible, a.Server)
				}
			}
			step := nextCopyStep(s)
			if step.none() {
				continue
			}
			rs := reconcileStep{it: it, step: step, names: names}
			leaving := step.remove
			if leaving == "" && len(leavingList) > 0 {
				leaving = leavingList[0]
			}
			rs.lost, rs.drain = lost[id][leaving], draining[leaving]
			steps = append(steps, rs)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := range steps {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := e.takeStep(ctx, &steps[i]); err != nil && ctx.Err() == nil {
			// Another change of the service won, or it moved since: the next
			// tick decides again from what is there.
			e.logger.WarnContext(ctx, "can't move a replica towards what its service asks for yet", slog.String("service", steps[i].it.ref.Name), slog.String("error", err.Error()))
		}
	}
	return nil
}

// reconcileCandidates are the services the reconciler reads: those with a copy
// on a draining or lost server, and those whose latest placement Dockwell made
// itself, which may leave a surplus copy.
func (e *Engine) reconcileCandidates(ctx context.Context, tx *store.Tx, draining map[string]drainState, lost map[string]map[string]*lostCopy) ([]string, error) {
	ids := map[string]bool{}
	for id := range lost {
		ids[id] = true
	}
	for server := range draining {
		placed, err := tx.ListPlaced(ctx, server)
		if err != nil {
			return nil, err
		}
		for i := range placed {
			if placed[i].Kind == string(serviceKind) {
				ids[placed[i].ID] = true
			}
		}
	}
	rows, err := tx.ListKind(ctx, string(serviceKind))
	if err != nil {
		return nil, err
	}
	auto := map[string]bool{}
	for i := range rows {
		r := &rows[i]
		if r.Spec == nil || ids[r.ID] || r.ChangeID == "" {
			continue
		}
		was, seen := auto[r.ChangeID]
		if !seen {
			c, err := tx.GetChange(ctx, r.ChangeID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			was = err == nil && automatic(c)
			auto[r.ChangeID] = was
		}
		if was {
			ids[r.ID] = true
		}
	}
	return slices.Sorted(maps.Keys(ids)), nil
}

// takeStep proposes one service's step, where the guard would let it through.
func (e *Engine) takeStep(ctx context.Context, rs *reconcileStep) error {
	it, step := rs.it, rs.step
	name := func(id string) string { return cmpOr(rs.names[id], id) }
	switch {
	case len(step.add) > 0:
		// A lost copy moves in one change where the guard lets it, as recovery
		// always has; otherwise, and for a drain, replacements go first.
		if l := rs.lost; l != nil && l.move.Target != "" {
			p := Proposal{
				Summary: "Replace lost replica of " + it.ref.Name, Actor: system.Actor, Via: system.Via,
				Edits: []Edit{l.edit}, Drains: []string{l.move.Source}, LossMove: &l.move, Reconciles: true,
				Notes: []Note{{Reason: "lost_replica", Ref: it.ref, Names: []string{l.move.SourceName, l.move.TargetName}, Message: l.move.Detail}},
			}
			if outage, err := e.wouldRefuse(ctx, p.Edits); err == nil && !outage.Refused() {
				return e.proposeGuarded(ctx, p, "loss", []string{l.move.Source})
			}
		}
		servers := append(slices.Clone(it.placed), step.add...)
		slices.Sort(servers)
		summary := "Add a replica of " + it.ref.Name + " beside its lost one"
		if rs.lost == nil {
			summary = "Add a replica of " + it.ref.Name + " to drain " + name(rs.drain.leavingServer(it.placed))
		}
		var targets []string
		for _, s := range step.add {
			targets = append(targets, name(s))
		}
		return e.proposeGuarded(ctx, Proposal{
			Summary: summary, Actor: system.Actor, Via: system.Via, Reconciles: true,
			Edits: []Edit{{Ref: it.ref, Spec: it.current, Base: it.base, Servers: servers}},
			Notes: []Note{{
				Reason: "replacement_first", Ref: it.ref, Names: append([]string{it.ref.Name}, targets...),
				Message: fmt.Sprintf("%s starts on %s first; its leaving replica comes off once that one is shown serving its domains", it.ref.Name, human.List(targets)),
			}},
		}, "change", nil)
	case step.surplus:
		servers := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == step.remove })
		return e.proposeGuarded(ctx, Proposal{
			Summary: "Take the extra replica of " + it.ref.Name + " off " + name(step.remove), Actor: system.Actor, Via: system.Via, Reconciles: true,
			Edits: []Edit{{Ref: it.ref, Spec: it.current, Base: it.base, Servers: servers}},
			Notes: []Note{{
				Reason: "replica_surplus", Ref: it.ref, Names: []string{it.ref.Name, name(step.remove)},
				Message: fmt.Sprintf("%s runs on more servers than it asks for, so its replica on %s comes off", it.ref.Name, name(step.remove)),
			}},
		}, "surplus", []string{step.remove})
	case rs.lost != nil:
		m := rs.lost.move
		m.Target, m.TargetName = "", ""
		servers := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == step.remove })
		return e.proposeGuarded(ctx, Proposal{
			Summary: "Replace lost replica of " + it.ref.Name, Actor: system.Actor, Via: system.Via, Reconciles: true,
			Edits: []Edit{{Ref: it.ref, Spec: it.current, Base: it.base, Servers: servers}}, Drains: []string{step.remove}, LossMove: &m,
			Notes: []Note{{Reason: "lost_replica", Ref: it.ref, Names: []string{m.SourceName}, Message: m.Detail}},
		}, "loss", []string{step.remove})
	default:
		servers := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == step.remove })
		source := name(step.remove)
		return e.proposeGuarded(ctx, Proposal{
			Summary: fmt.Sprintf("Finish draining %s: take %s off it", source, it.ref.Name), Actor: system.Actor, Via: system.Via, Reconciles: true,
			Edits: []Edit{{Ref: it.ref, Spec: it.current, Base: it.base, Servers: servers}}, Drains: []string{step.remove},
			Notes: []Note{{
				Reason: "drain_replaced", Ref: it.ref, Names: []string{it.ref.Name, source, human.List(namesOf(rs.names, servers))},
				Message: fmt.Sprintf("%s's replica on %s comes off, as enough others are shown serving its domains", it.ref.Name, source),
			}},
		}, "drain", []string{step.remove})
	}
}

// leavingServer is the server of placed that drains, for a step's words.
func (d drainState) leavingServer(placed []string) string {
	if len(placed) > 0 {
		return placed[0]
	}
	return ""
}

// wouldRefuse is what the fleet guard says of edits now, without planning a
// change: what lets the reconciler propose only what it would let through.
func (e *Engine) wouldRefuse(ctx context.Context, edits []Edit) (*FleetOutage, error) {
	if !e.guarded(nil) {
		return nil, nil
	}
	items, err := e.items(ctx, edits, false)
	if err != nil {
		return nil, err
	}
	return e.planFleetOutage(ctx, items, nil, nil)
}

// proposeGuarded proposes and starts p only where the guard lets it through
// now; otherwise the refusal is noted, under its own identity (the kind of
// change, the domain, and the servers it takes off), and nothing is proposed,
// so retrying leaves nothing behind.
func (e *Engine) proposeGuarded(ctx context.Context, p Proposal, kind string, servers []string) error {
	outage, err := e.wouldRefuse(ctx, p.Edits)
	if err != nil {
		return err
	}
	if outage.Refused() {
		e.fleetRefused(ctx, store.Change{Summary: p.Summary, Actor: SystemActor}, outage, system, kind, servers)
		return nil
	}
	plan, err := e.Propose(ctx, p)
	if err != nil {
		return err
	}
	if plan.FleetOutage.Refused() {
		// The guard's evidence changed in between: nothing is kept of it.
		_ = e.Discard(ctx, plan.Change, system)
		e.fleetRefused(ctx, store.Change{ID: plan.Change, Summary: p.Summary, Actor: SystemActor}, plan.FleetOutage, system, kind, servers)
		return nil
	}
	if err := e.Start(ctx, plan.Change, system); err != nil && !errors.Is(err, ErrPending) {
		_ = e.Discard(ctx, plan.Change, system)
		return err
	}
	return nil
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

// holdsServingCopies is why server can't restart yet for p, as a gate's note,
// or nil: a service a fleet route sends to still has a copy there that p
// doesn't keep through the restart, as the plan the person reviewed said (ADR
// 0147). It's read from placement now, at every dispatch: the copy comes off
// through the reconciler, and the step goes on once it has.
func (e *Engine) holdsServingCopies(ctx context.Context, p *Plan, server string) (*v1.PlanNote, error) {
	if !p.stopsCopies(server) {
		return nil, nil
	}
	var why *v1.PlanNote
	err := e.db.View(ctx, func(tx *store.Tx) error {
		placed, err := tx.ListPlaced(ctx, server)
		if err != nil {
			return err
		}
		name := server
		if s, err := tx.GetServer(ctx, server); err == nil {
			name = s.Name
		}
		for i := range placed {
			r := &placed[i]
			ref := resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name}
			if r.Kind != string(serviceKind) || slices.Contains(p.Stays, ref) {
				continue
			}
			served, err := e.fleetServed(ctx, tx, ref)
			if err != nil {
				return err
			}
			if served {
				why = dockerNote(servingCopyReason, "Waiting for %s to come off %s, once another server is shown serving it", r.Name, name)
				why.Resource = &v1.ResourceRef{Kind: string(serviceKind), Scope: r.Scope, Name: r.Name}
				return nil
			}
		}
		return nil
	})
	return why, err
}

// fleetServed says a fleet route sends to the service.
func (e *Engine) fleetServed(ctx context.Context, tx *store.Tx, ref resource.Ref) (bool, error) {
	routes, err := e.routesTo(ctx, tx, item{ref: ref})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(routes, func(r item) bool {
		rt, _ := r.current.(*resourcev1.Route)
		return rt.GetFleet() != nil
	}), nil
}

// stopsCopies says p stops what runs on server as it restarts it: a reboot,
// an upgrade of Docker that doesn't keep containers running, or a restart of
// Docker.
func (p *Plan) stopsCopies(server string) bool {
	for i := range p.Resources {
		r := &p.Resources[i]
		if r.Ref.Scope != server {
			continue
		}
		if r.Reboot != nil || r.DockerUpgrade != nil && !r.DockerUpgrade.GetTransaction().GetKeepsRunning() ||
			r.Unit.StopsDocker() || r.Install != nil && r.Install.DockerRestarts && !r.Install.KeepsRunning {
			return true
		}
	}
	return false
}

// staysOn are the services that stay on the servers items restart, through the
// restart: each placed there that the change neither moves nor replaces. A
// fleet-served one of them is what the person reviews the outage of.
func (e *Engine) staysOn(ctx context.Context, plan *Plan, items []item) ([]resource.Ref, error) {
	var out []resource.Ref
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, server := range plan.disruptiveServers() {
			if !plan.stopsCopies(server) {
				continue
			}
			placed, err := tx.ListPlaced(ctx, server)
			if err != nil {
				return err
			}
			for i := range placed {
				r := &placed[i]
				if r.Kind != string(serviceKind) {
					continue
				}
				ref := resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name}
				j := slices.IndexFunc(items, func(it item) bool { return it.ref == ref })
				if j >= 0 && (!slices.Contains(items[j].servers, server) || len(items[j].servers) > len(items[j].placed)) {
					continue
				}
				if !slices.Contains(out, ref) {
					out = append(out, ref)
				}
			}
		}
		return nil
	})
	return out, err
}

// restartEdits are what a restart costs fleet domains, for the guard: each
// service that stays on a restarting server is off it while it restarts.
func (e *Engine) restartEdits(ctx context.Context, plan *Plan) ([]FleetEdit, error) {
	if plan == nil || len(plan.Stays) == 0 {
		return nil, nil
	}
	var out []FleetEdit
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, ref := range plan.Stays {
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return err
			}
			if it.current == nil {
				continue
			}
			servers := slices.DeleteFunc(slices.Clone(it.placed), plan.stopsCopies)
			if len(servers) == len(it.placed) {
				continue
			}
			out = append(out, FleetEdit{Ref: ref, ID: it.id, Before: it.current, After: it.current, Placed: slices.Clone(it.placed), Servers: servers})
		}
		return nil
	})
	return out, err
}

// resumeServing goes on with each change whose restart waits for a serving
// copy to come off, once none is left: as the person's Check again would.
func (e *Engine) resumeServing(ctx context.Context) error {
	type waiting struct{ change, server string }
	var ready []waiting
	err := e.db.View(ctx, func(tx *store.Tx) error {
		ids, err := tx.ChangesIn(ctx, store.ChangeApplying)
		if err != nil {
			return err
		}
		for _, id := range ids {
			c, err := tx.GetChange(ctx, id)
			if err != nil {
				return err
			}
			progress, err := decodeProgress(c.Progress)
			if err != nil {
				continue
			}
			for i := range progress.Steps {
				if s := &progress.Steps[i]; s.State == StepWaiting && s.DockerUpgrade.GetPhase() == "gate" && s.DockerUpgrade.GetGate().GetReason() == servingCopyReason {
					ready = append(ready, waiting{id, s.Server})
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, w := range ready {
		p, err := e.planOf(ctx, w.change)
		if err != nil {
			return err
		}
		why, err := e.holdsServingCopies(ctx, p, w.server)
		if err != nil || why != nil {
			continue
		}
		if err := e.ManageDockerUpgrade(ctx, w.change, w.server, "check"); err != nil && !errors.Is(err, ErrBusy) {
			e.logger.WarnContext(ctx, "can't go on with a restart whose serving copies came off", slog.String("change", w.change), slog.String("error", err.Error()))
		}
	}
	return nil
}

// planOf is a change's plan, as stored.
func (e *Engine) planOf(ctx context.Context, id string) (*Plan, error) {
	var c store.Change
	if err := e.db.View(ctx, func(tx *store.Tx) (err error) { c, err = tx.GetChange(ctx, id); return err }); err != nil {
		return nil, err
	}
	return DecodePlan(c.Plan)
}

// servingCopyReason is the gate a restart waits at while a serving copy is on
// its server.
const servingCopyReason = "fleet_serving_copy"
