// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

// Cordoning and draining a server (ADR 0118). A cordon is a field of the server's
// host that only the control plane keeps, as its labels are (ADR 0091), so it's a
// revision with a plan and an undo, and takes no step on the server. A drain is a
// cordon and, in the same change, an edit of each service placed there whose
// replica the scheduler moves to another server: what's made there is up and
// healthy before what runs on the drained server goes, as any move between servers
// runs (ADR 0094). What keeps its data there, or can't go anywhere else, stays, and
// the plan says why.

const hostKind resource.Kind = "server.host"

// hostEdit is an edit of a server's host that cordons it or takes it back, from its
// latest revision, or nil when it's that way already.
func (e *Engine) hostEdit(ctx context.Context, tx *store.Tx, server string, cordon bool) (*Edit, error) {
	ref := resource.Ref{Kind: hostKind, Scope: server, Name: "host"}
	it, err := e.load(ctx, tx, ref)
	if err != nil {
		return nil, err
	}
	h, _ := it.current.(*resourcev1.ServerHost)
	if h == nil {
		if h, err = NewHost(ctx, tx, server); err != nil {
			return nil, err
		}
	} else {
		h = proto.CloneOf(h)
	}
	if h.GetCordoned() == cordon {
		return nil, nil
	}
	h.Cordoned = cordon
	return &Edit{Ref: ref, Spec: h, Base: it.base}, nil
}

// fleetServer is a server of the fleet by ID, or a refusal that says there's none.
func fleetServer(ctx context.Context, tx *store.Tx, id string) (store.Server, error) {
	s, err := tx.GetServer(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && s.RevokedAt != nil {
		return s, fault.New(ErrInvalid, "there's no server %s in the fleet. List them with ListServers", id)
	}
	return s, err
}

// Cordon plans cordoning servers, or with cordon false taking them back.
func (e *Engine) Cordon(ctx context.Context, servers []string, cordon bool, summary string, by By) (*Plan, error) {
	if len(servers) == 0 {
		return nil, fault.New(ErrInvalid, "name the servers, by ID")
	}
	var edits []Edit
	var cancelled []Note
	var names, already, returning []string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, id := range servers {
			s, err := fleetServer(ctx, tx, id)
			if err != nil {
				return err
			}
			ed, err := e.hostEdit(ctx, tx, id, cordon)
			if err != nil {
				return err
			}
			if ed == nil {
				already = append(already, s.Name)
				continue
			}
			names = append(names, s.Name)
			edits = append(edits, *ed)
			if !cordon {
				returning = append(returning, id)
			}
		}
		routes, err := e.cancelDepartures(ctx, tx, returning)
		if err != nil {
			return err
		}
		edits = append(edits, routes...)
		// A drain still waiting on a replacement there ends: the replacement
		// comes off again, through the guard, and its source stays (ADR 0147).
		cancels, cancelNotes, err := e.cancelReplacements(ctx, tx, returning)
		edits, cancelled = append(edits, cancels...), cancelNotes
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		state := "cordoned"
		if !cordon {
			state = "taking new replicas"
		}
		return nil, fault.New(ErrInvalid, "%s %s already, so there's nothing to change", human.List(already), isOrAre(len(already))+" "+state)
	}
	summary = strings.TrimSpace(summary)
	var notes []Note
	if cordon {
		summary = cmpOr(summary, "Cordon "+human.List(names))
		notes = append(notes, Note{Reason: "cordon", Names: names, Message: fmt.Sprintf("%s %s no new replica; what runs there stays", human.List(names), takesOrTake(len(names)))})
	} else {
		summary = cmpOr(summary, "Uncordon "+human.List(names))
		notes = append(notes, Note{Reason: "uncordon", Names: names, Message: human.List(names) + " may take replicas again; nothing moves back on its own"})
		notes = append(notes, cancelled...)
	}
	return e.propose(ctx, Proposal{Summary: summary, Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes}, "", false)
}

// cancelReplacements are the edits that end each drain of a returning server
// still waiting on a replacement: the replacement comes off, its source stays,
// and the change that commits them lets go of their tracking.
func (e *Engine) cancelReplacements(ctx context.Context, tx *store.Tx, returning []string) ([]Edit, []Note, error) {
	m, err := readReplacements(ctx, tx)
	if err != nil || len(m) == 0 {
		return nil, nil, err
	}
	fleet, err := e.fleetOf(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	off := map[string][]Replacement{}
	for _, r := range m {
		if r.Drain && !r.Hold && slices.Contains(returning, r.Source) {
			off[r.Service] = append(off[r.Service], r)
		}
	}
	var edits []Edit
	var notes []Note
	for _, id := range slices.Sorted(maps.Keys(off)) {
		it, err := e.lossService(ctx, tx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		servers := slices.Clone(it.placed)
		for _, r := range off[id] {
			if !slices.Contains(servers, r.Source) {
				continue
			}
			servers = slices.DeleteFunc(servers, func(s string) bool { return s == r.Target })
			source, target := serverNamesList(fleet, []string{r.Source}), serverNamesList(fleet, []string{r.Target})
			notes = append(notes, Note{
				Reason: "drain_cancelled", Ref: it.ref, Names: []string{it.ref.Name, source, target},
				Message: fmt.Sprintf("%s's replacement on %s comes off again, as %s keeps it", it.ref.Name, target, source),
			})
		}
		if len(servers) != len(it.placed) {
			edits = append(edits, Edit{Ref: it.ref, Spec: it.current, Base: it.base, Servers: servers})
		}
	}
	return edits, notes, nil
}

// A drained ingress on the mesh continues serving. Uncordoning it must
// cancel its automatic stop in the same change as the host edit.
func (e *Engine) cancelDepartures(ctx context.Context, tx *store.Tx, returning []string) ([]Edit, error) {
	var edits []Edit
	seen := map[string]bool{}
	for _, server := range returning {
		placed, err := tx.ListPlaced(ctx, server)
		if err != nil {
			return nil, err
		}
		for i := range placed {
			r := &placed[i]
			if r.Kind != string(routeKind) || seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			ref := resource.Ref{Kind: routeKind, Scope: r.Scope, Name: r.Name}
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return nil, err
			}
			rt, _ := it.current.(*resourcev1.Route)
			if !rt.GetFleet().GetOwnerDns() || len(rt.GetFleet().GetLeaving()) == 0 {
				continue
			}
			next := proto.CloneOf(rt)
			next.Fleet.Leaving = slices.DeleteFunc(next.Fleet.Leaving, func(l *resourcev1.RouteFleetLeaving) bool { return slices.Contains(returning, l.GetServerId()) })
			if len(next.Fleet.Leaving) != len(rt.Fleet.Leaving) {
				edits = append(edits, Edit{Ref: ref, Base: it.base, Servers: it.placed, Spec: next})
			}
		}
	}
	return edits, nil
}

// Drain plans draining servers: each cordoned, and each replica there moved.
func (e *Engine) Drain(ctx context.Context, servers []string, summary string, by By) (*Plan, error) {
	if len(servers) == 0 {
		return nil, fault.New(ErrInvalid, "name the servers to drain, by ID")
	}
	e.pmu.Lock()
	control := e.controlServer
	e.pmu.Unlock()
	var edits []Edit
	var notes []Note
	var names []string
	e.warmPlaced(ctx, servers)
	err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		for _, id := range servers {
			s, err := fleetServer(ctx, tx, id)
			if err != nil {
				return err
			}
			names = append(names, s.Name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	edits, notes, replaces, err := e.guardedDrainEdits(ctx, servers, false)
	if err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		return nil, fault.New(ErrInvalid, "%s %s cordoned already and %s nothing that can move, so there's nothing to drain", human.List(names), isOrAre(len(names)), runOrRuns(len(names)))
	}
	if slices.Contains(servers, control) {
		notes = append(notes, Note{Reason: "drain_control", Message: "The control plane stays on its server: a drain moves apps, not the panel"})
	}
	notes = append(notes, Note{Reason: "drain_cordoned", Names: names, Message: fmt.Sprintf("%s %s cordoned once drained. Uncordon takes it back", human.List(names), staysOrStay(len(names)))})
	summary = cmpOr(strings.TrimSpace(summary), "Drain "+human.List(names))
	return e.propose(ctx, Proposal{Summary: summary, Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes, Drains: slices.Clone(servers), Replaces: replaces}, "", false)
}

// guardedDrainEdits are drainEdits, read in a transaction of their own, and
// replacement first where the fleet guard would refuse to move a replica in one
// change, as nothing yet shows its new copy serving the fleet domains the old one
// serves: the change only adds each replacement beside its source, and the source
// comes off in a change of its own once the guard's evidence shows the
// replacement serving (ADR 0147). A drain the guard passes moves in one change,
// as it always has.
func (e *Engine) guardedDrainEdits(ctx context.Context, servers []string, reboot bool) ([]Edit, []Note, []Replacement, error) {
	var edits []Edit
	var notes []Note
	err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		edits, notes, _, err = e.drainEdits(ctx, tx, servers, reboot, false)
		return err
	})
	if err != nil {
		return nil, nil, nil, err
	}
	outage, err := e.wouldRefuse(ctx, edits)
	if err != nil || !outage.Refused() {
		return edits, notes, nil, err
	}
	var first []Edit
	var firstNotes []Note
	var replaces []Replacement
	if err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		first, firstNotes, replaces, err = e.drainEdits(ctx, tx, servers, reboot, true)
		return err
	}); err != nil {
		return nil, nil, nil, err
	}
	if len(replaces) == 0 {
		return edits, notes, nil, nil
	}
	if again, err := e.wouldRefuse(ctx, first); err != nil {
		return nil, nil, nil, err
	} else if again.Refused() {
		return edits, notes, nil, nil
	}
	return first, firstNotes, replaces, nil
}

// RebootDrainEdits are what a reboot or a Docker upgrade that drains first
// takes, as DrainEdits with reboot, but replacement first where the guard would
// refuse the moves in one change: then each replacement is added beside its
// source, which the change tracks, and its reboot or upgrade of a server waits
// until each source there has come off through the guard (ADR 0147). Put the
// replacements in the change's Proposal.
func (e *Engine) RebootDrainEdits(ctx context.Context, servers []string) ([]Edit, []Note, []Replacement, error) {
	return e.guardedDrainEdits(ctx, servers, true)
}

// DrainEdits are what draining servers takes: with cordon, a cordon of each, and an
// edit of each service placed on one that the scheduler moves off them all, to a
// server that may take it. What stays says why, in the notes. A reboot that drains
// first (reboot) takes them without the cordon, as its own edit of each host is the
// reboot, and moves only services the scheduler places: a pinned one would be
// pinned elsewhere for good by a reboot, so it stays, and says so (ADR 0118).
func (e *Engine) DrainEdits(ctx context.Context, tx *store.Tx, servers []string, reboot bool) ([]Edit, []Note, error) {
	edits, notes, _, err := e.drainEdits(ctx, tx, servers, reboot, false)
	return edits, notes, err
}

// drainEdits are DrainEdits, and with first, replacement first: each service it
// moves gets its replacements beside what it runs on the drained servers, which
// stays placed, and the replacements say what each source waits for (ADR 0147).
func (e *Engine) drainEdits(ctx context.Context, tx *store.Tx, servers []string, reboot, first bool) ([]Edit, []Note, []Replacement, error) {
	var replaces []Replacement
	var edits []Edit
	var notes []Note
	leaving := slices.Clone(servers)
	seen := map[resource.Ref]bool{}
	for _, id := range servers {
		if reboot {
			break
		}
		ed, err := e.hostEdit(ctx, tx, id, true)
		if err != nil {
			return nil, nil, nil, err
		}
		if ed != nil {
			edits = append(edits, *ed)
		}
	}
	fleet, err := e.fleetOf(ctx, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	var stays, stuck, pinned []string
	noPath, beside := false, false
	for _, id := range servers {
		placed, err := tx.ListPlaced(ctx, id)
		if err != nil {
			return nil, nil, nil, err
		}
		for i := range placed {
			r := &placed[i]
			if !reboot && e.ownerDNSIngress != nil && r.Kind == string(routeKind) {
				ref := resource.Ref{Kind: routeKind, Scope: r.Scope, Name: r.Name}
				if seen[ref] {
					continue
				}
				seen[ref] = true
				it, err := e.load(ctx, tx, ref)
				if err != nil {
					return nil, nil, nil, err
				}
				rt, _ := it.current.(*resourcev1.Route)
				if rt.GetFleet().GetOwnerDns() {
					next := proto.CloneOf(rt)
					on := slices.Clone(it.placed)
					for _, sid := range servers {
						if !slices.Contains(on, sid) {
							continue
						}
						name, ips, mesh := e.ownerDNSIngress(sid)
						if mesh {
							if !slices.ContainsFunc(next.Fleet.Leaving, func(l *resourcev1.RouteFleetLeaving) bool { return l.GetServerId() == sid }) {
								next.Fleet.Leaving = append(next.Fleet.Leaving, &resourcev1.RouteFleetLeaving{ServerId: sid, SinceUnix: e.now().Unix()})
							}
						} else {
							on = slices.DeleteFunc(on, func(v string) bool { return v == sid })
						}
						for _, ip := range ips {
							notes = append(notes, OwnerDeparture(ref, rt.GetDomain(), name, ip, mesh))
						}
					}
					if len(on) == 0 {
						return nil, nil, nil, fault.New(ErrInvalid, "keep one server serving %s before draining its last ingress", rt.GetDomain())
					}
					edits = append(edits, Edit{Ref: ref, Base: it.base, Servers: on, Spec: next})
				}
				continue
			}
			if r.Kind != string(serviceKind) {
				continue
			}
			ref := resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name}
			if seen[ref] {
				continue
			}
			seen[ref] = true
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return nil, nil, nil, err
			}
			svc, _ := it.current.(*resourcev1.Service)
			if svc == nil {
				continue
			}
			if why, _ := e.stateful(ctx, ref, svc, it.placed, false); why != "" {
				stays = append(stays, why)
				continue
			}
			if reboot && svc.GetPlacement() == nil {
				pinned = append(pinned, ref.Name)
				continue
			}
			it.spec = it.current
			result, err := e.placeAway(ctx, tx, it, leaving)
			if err != nil {
				var r *scheduler.Refusal
				if !errors.As(err, &r) {
					return nil, nil, nil, err
				}
				stuck = append(stuck, fmt.Sprintf("%s, as no other server may take it: %s", ref.Name, r.Message))
				noPath = noPath || r.NoPath
				beside = beside || r.Beside
				continue
			}
			if first && len(result.Add) > 0 {
				sources := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return !slices.Contains(leaving, s) })
				var targets []string
				for _, a := range result.Add {
					targets = append(targets, a.Server)
				}
				ed, reps := replacementEdit(&it, sources, targets, true)
				for i := range reps {
					reps[i].Hold = reboot
				}
				edits, replaces = append(edits, ed), append(replaces, reps...)
				for _, r := range reps {
					source, target := serverNamesList(fleet, []string{r.Source}), serverNamesList(fleet, []string{r.Target})
					message := fmt.Sprintf("%s's replica on %s stays until the new one on %s is shown serving its domains, then comes off in a change of its own", ref.Name, source, target)
					if reboot {
						message = fmt.Sprintf("%s's replica on %s stays until the new one on %s is shown serving its domains, then comes off in a change of its own, and %s restarts after", ref.Name, source, target, source)
					}
					notes = append(notes, Note{Reason: "drain_replacing", Ref: ref, Names: []string{ref.Name, source, target}, Message: message})
				}
				continue
			}
			edits = append(edits, Edit{Ref: ref, Spec: it.current, Base: it.base, Leaving: leaving})
		}
	}
	where := serverNamesList(fleet, servers)
	if len(stays) > 0 {
		notes = append(notes, Note{Reason: "drain_stays", Message: fmt.Sprintf("Stays on %s, as moving data is a plan of its own: %s", where, strings.Join(stays, "; "))})
	}
	if len(stuck) > 0 {
		reason := "drain_stuck"
		switch {
		case noPath:
			// Its fix is the private network's, not another server (ADR 0134).
			reason = "drain_no_path"
		case beside:
			// It stays beside a database only its own server reaches (ADR 0134).
			reason = "drain_beside"
		}
		notes = append(notes, Note{Reason: reason, Message: fmt.Sprintf("Left on %s: %s", where, strings.Join(stuck, "; "))})
	}
	if len(pinned) > 0 {
		msg := fmt.Sprintf("%s is pinned to %s, so it stays there and is down while that reboots. Give it a placement to have a reboot move it first", pinned[0], where)
		if len(pinned) > 1 {
			msg = fmt.Sprintf("%s are pinned to %s, so they stay there and are down while that reboots. Give them a placement to have a reboot move them first", human.List(pinned), where)
		}
		notes = append(notes, Note{Reason: "drain_pinned", Names: pinned, Message: msg})
	}
	return edits, notes, replaces, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func isOrAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

func takesOrTake(n int) string {
	if n == 1 {
		return "takes"
	}
	return "take"
}

func staysOrStay(n int) string {
	if n == 1 {
		return "stays"
	}
	return "stay"
}

func runOrRuns(n int) string {
	if n == 1 {
		return "runs"
	}
	return "run"
}

// ReplicaState is how a service's replica is on one server, as far as the gate
// that keeps one healthy needs to know.
type ReplicaState int

// How a replica is.
const (
	// ReplicaUnknown is a replica nobody can say of, as one whose agent is away.
	ReplicaUnknown ReplicaState = iota
	// ReplicaHealthy passes its check, or runs with none.
	ReplicaHealthy
	// ReplicaUnhealthy fails its check, or doesn't run.
	ReplicaUnhealthy
)

// ReplicaHealth says how a service is on a server, as its agent last said, and
// when the control plane heard that, on its own clock.
type ReplicaHealth func(ref resource.Ref, server string) (state ReplicaState, heard time.Time)

// SetReplicaHealth has the engine read how a service is on a server from fn, so a
// step never takes a service from a healthy replica to none (ADR 0118). Without it,
// nothing is held.
func (e *Engine) SetReplicaHealth(fn ReplicaHealth) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.replicaHealth = fn
}

// ReplicaDrain takes a service's replica on a server out of every ingress that
// sends to it, waits for what's on its way there to finish, and returns what puts
// it back (ADR 0120).
type ReplicaDrain func(ctx context.Context, ref resource.Ref, server string, rollback, preserve bool) (release func(stopped bool), err error)

// SetReplicaDrain has the engine drain a service's replica from every ingress before
// a step removes or replaces it. Without it, nothing is drained.
func (e *Engine) SetReplicaDrain(fn ReplicaDrain) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.replicaDrain = fn
}

// drainFor is what drains the replica a step stops, or nil for a step that stops
// none: one that deletes or replaces a service there. A rollback's is drained too,
// for less long (ADR 0120).
func (e *Engine) drainFor(it *item, step *resource.Step) ReplicaDrain {
	if it == nil || it.ref.Kind != serviceKind || step == nil {
		return nil
	}
	if step.Action != resource.ActionDelete && step.Action != resource.ActionReplace {
		return nil
	}
	e.pmu.Lock()
	defer e.pmu.Unlock()
	return e.replicaDrain
}

// DefaultGateWait is how long the gate waits for a replica that stays to be heard
// healthy since its step began, before it refuses: a little past one of an agent's
// reports, which come at least every 30 s, and at once on a change.
const DefaultGateWait = 35 * time.Second

// replicaRun is what the gate knows of a service from its change's run so far: when
// a step that builds or replaces it ended on each server (built), each of which
// passed its health check then, and the servers it's still to be deleted from
// (goesLater).
type replicaRun struct {
	built     map[string]time.Time
	goesLater []string
}

// lastHealthy refuses a step that takes a service down on server, by removing it
// there or stopping it first to replace it, when after it no replica of the
// service would be healthy (ADR 0118). A replica counts as healthy on its latest
// observation alone: healthy, or running with no check, heard since the step began,
// or for one this run built, since its build ended. Unknown never counts. The replica the step takes down counts the same
// way: one not healthy is nothing to protect, so the step goes; one nobody can say of
// yet, as after a reconnect or a restart of the control plane, is waited for, and
// protected if nobody can say by then. A replica the change deletes later doesn't
// stay, but one it replaces later serves until its own turn. Deleting the service
// isn't held, nor is a service on one server. It waits at most the gate's wait, and
// gives way to the engine stopping.
func (e *Engine) lastHealthy(ctx context.Context, it *item, server string, step *resource.Step, run replicaRun) error {
	if it == nil || it.ref.Kind != serviceKind || it.spec == nil {
		return nil
	}
	isDelete := step.Action == resource.ActionDelete
	down := isDelete || step.Action == resource.ActionReplace && step.Rollout != nil && !step.Rollout.Rolling
	if !down {
		return nil
	}
	var all []string
	for _, s := range append(slices.Clone(it.placed), it.servers...) {
		if !slices.Contains(all, s) && !slices.Contains(it.gone, s) {
			all = append(all, s)
		}
	}
	if len(all) < 2 {
		return nil
	}
	e.pmu.Lock()
	health, wait := e.replicaHealth, e.gateWait
	e.pmu.Unlock()
	if health == nil {
		return nil
	}
	if wait <= 0 {
		wait = DefaultGateWait
	}
	// What stays once the step is done: what the change keeps, and for a replace,
	// what it deletes later, which serves until then.
	var stay []string
	for _, s := range all {
		switch {
		case s == server:
		case slices.Contains(it.servers, s) && !slices.Contains(run.goesLater, s):
			stay = append(stay, s)
		case !isDelete && slices.Contains(run.goesLater, s):
			stay = append(stay, s)
		}
	}
	began := e.now()
	// A replica counts only on a healthy report, heard since the step began, or for
	// one this run built, since its build ended: nobody being able to say never
	// counts, as an agent that dropped right after the build reads (the re-check's
	// N15). A new container is a change its agent reports at once, so the wait for a
	// fresh replica on a connected agent is short.
	healthy := func(s string) bool {
		state, heard := health(it.ref, s)
		since := began
		if at, ok := run.built[s]; ok {
			since = at
		}
		return state == ReplicaHealthy && !heard.Before(since)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		target, heard := health(it.ref, server)
		if target == ReplicaUnhealthy && !heard.IsZero() {
			return nil // nothing healthy to protect here
		}
		for _, s := range stay {
			if healthy(s) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			if e.stoppedBy(ctx.Err()) {
				return ctx.Err()
			}
			if len(stay) == 0 {
				return fault.New(ErrUnavailable, "this takes down %s's last replica that may be healthy, and leaves none running, so nothing was stopped. Keep a replica it runs, or delete %s", it.ref.Name, it.ref.Name)
			}
			return fault.New(ErrUnavailable, "this takes down a replica of %s that may be healthy, and none of those it keeps was heard healthy, so nothing was stopped. Check them on the app's page, then apply again", it.ref.Name)
		case <-time.After(min(250*time.Millisecond, wait)):
		}
	}
}

// Gain is a server a change gives a service a new replica on, as it stood when the
// change was planned: whether it was cordoned then, and the selector the scheduler
// chose it by, if it did.
type Gain struct {
	Server   string
	Service  resource.Ref
	Cordoned bool   `json:",omitempty"`
	Selector string `json:",omitempty"`
}

// gainsOf are the servers the items give a service a new replica on.
func (e *Engine) gainsOf(ctx context.Context, items []item) ([]Gain, error) {
	var out []Gain
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var hosts map[string]*resourcev1.ServerHost
		for i := range items {
			it := &items[i]
			if it.ref.Kind != serviceKind || it.spec == nil || it.reverses {
				continue
			}
			for _, s := range it.servers {
				if slices.Contains(it.placed, s) {
					continue
				}
				if hosts == nil {
					var err error
					if hosts, err = e.hostsOf(ctx, tx); err != nil {
						return err
					}
				}
				g := Gain{Server: s, Service: it.ref, Cordoned: hosts[s].GetCordoned()}
				if it.scheduled != nil {
					g.Selector = it.spec.(*resourcev1.Service).GetPlacement().GetSelector()
				}
				out = append(out, g)
			}
		}
		return nil
	})
	return out, err
}

// stillTakes refuses, as change c commits, a new replica on a server that has been
// cordoned since c was planned, that another change applying drains, or that the
// selector it was chosen by no longer matches: nothing has run, and planning it
// again places it where it may go now (ADR 0118).
func (e *Engine) stillTakes(ctx context.Context, tx *store.Tx, c store.Change, plan *Plan) error {
	if plan == nil || len(plan.Gains) == 0 {
		return nil
	}
	hosts, err := e.hostsOf(ctx, tx)
	if err != nil {
		return err
	}
	draining := map[string]string{} // server → the change draining it
	ids, err := tx.ChangesIn(ctx, store.ChangeApplying)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if id == c.ID {
			continue
		}
		drains, err := e.drainsOfChange(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, s := range drains {
			draining[s] = id
		}
	}
	for _, g := range plan.Gains {
		name := g.Server
		if srv, err := tx.GetServer(ctx, g.Server); err == nil {
			name = srv.Name
		}
		h := hosts[g.Server]
		if id, ok := draining[g.Server]; ok {
			summary := ""
			if d, err := tx.GetChange(ctx, id); err == nil {
				summary = d.Summary
			}
			return fault.New(ErrStale, "%s is being drained by %s, %q, so %s can't get a new replica there, and nothing changed. Plan this again once that ends", name, id, summary, g.Service.Name)
		}
		if h.GetCordoned() && !g.Cordoned {
			return fault.New(ErrStale, "%s was cordoned after this was planned, so %s can't get a new replica there, and nothing changed. Plan it again to place it elsewhere", name, g.Service.Name)
		}
		if g.Selector != "" {
			sel, err := labels.ParseSelector(g.Selector)
			if err == nil && !sel.Matches(h.GetLabels()) {
				return fault.New(ErrStale, "%s is no longer in %s, so %s can't get a new replica there, and nothing changed. Plan it again to place it elsewhere", name, g.Selector, g.Service.Name)
			}
		}
	}
	return nil
}

// replicaStateNow is how a service is on a server as the hub last heard, or unknown
// without a hub.
func (e *Engine) replicaStateNow(ref resource.Ref, server string) ReplicaState {
	e.pmu.Lock()
	health := e.replicaHealth
	e.pmu.Unlock()
	if health == nil {
		return ReplicaUnknown
	}
	state, _ := health(ref, server)
	return state
}

// serversUnhealthyFirst is the order to take a plan's servers in: as planned, but
// among the servers where a service's replica stops first to be replaced, those
// whose replica isn't healthy first, then those nobody can say of, then the healthy
// ones. A server's steps move together, in their own order, so a replica never
// starts before what its own server needs first, as its network or a volume
// (ADR 0118, the re-check's N17). A change in waves keeps its order.
func serversUnhealthyFirst(servers []ServerPlan, reorder bool, state func(resource.Ref, string) ReplicaState) []int {
	order := make([]int, len(servers))
	for i := range order {
		order[i] = i
	}
	if !reorder {
		return order
	}
	rankOf := map[ReplicaState]int{ReplicaUnhealthy: 0, ReplicaUnknown: 1, ReplicaHealthy: 2}
	rank := map[int]int{}
	var slots []int
	for i := range servers {
		best := -1
		for j := range servers[i].Steps {
			st := &servers[i].Steps[j]
			if st.Ref.Kind != serviceKind || st.Action != resource.ActionReplace || st.Rollout == nil || st.Rollout.Rolling {
				continue
			}
			if r := rankOf[state(st.Ref, servers[i].Server)]; best < 0 || r < best {
				best = r
			}
		}
		if best >= 0 {
			rank[i] = best
			slots = append(slots, i)
		}
	}
	if len(slots) < 2 {
		return order
	}
	picked := slices.Clone(slots)
	slices.SortStableFunc(picked, func(a, b int) int { return rank[a] - rank[b] })
	for k, at := range slots {
		order[at] = picked[k]
	}
	return order
}

// drainedLeftovers are the servers change planned drained that it ran a replica of
// it's service on and hasn't taken it off yet, which its latest placement doesn't
// have: what a drain still owes those servers once they're back (the review's N8).
func drainedLeftovers(ctx context.Context, tx *store.Tx, planned *planRead, it item) ([]string, error) {
	if planned == nil || planned.plan == nil || len(planned.plan.Drains) == 0 || it.ref.Kind != serviceKind || it.id == "" || it.current == nil {
		return nil, nil
	}
	deps, err := tx.Deployments(ctx, it.id, 0)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range planned.plan.Drains {
		if slices.Contains(it.placed, s) || slices.Contains(out, s) {
			continue
		}
		if slices.ContainsFunc(deps, func(d store.Deployment) bool {
			return d.Server == s && (d.State == store.DeploymentLive || d.State == store.DeploymentPending)
		}) {
			out = append(out, s)
		}
	}
	return out, nil
}

// drainSaw are the services placed on drained servers, by ID, as a drain is planned.
func (e *Engine) drainSaw(ctx context.Context, drained []string) ([]string, error) {
	if len(drained) == 0 {
		return nil, nil
	}
	var out []string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, s := range drained {
			placed, err := tx.ListPlaced(ctx, s)
			if err != nil {
				return err
			}
			for i := range placed {
				if placed[i].Kind == string(serviceKind) && !slices.Contains(out, placed[i].ID) {
					out = append(out, placed[i].ID)
				}
			}
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

// drainSees refuses, as a drain commits, a service placed on a server it drains
// since it was planned: the drain doesn't move it, so it would stay on a cordoned
// server with nothing said (the review's N12).
func drainSees(ctx context.Context, tx *store.Tx, plan *Plan) error {
	if plan == nil || len(plan.Drains) == 0 {
		return nil
	}
	for _, s := range plan.Drains {
		placed, err := tx.ListPlaced(ctx, s)
		if err != nil {
			return err
		}
		for i := range placed {
			r := &placed[i]
			if r.Kind != string(serviceKind) || slices.Contains(plan.DrainSaw, r.ID) {
				continue
			}
			name := s
			if srv, err := tx.GetServer(ctx, s); err == nil {
				name = srv.Name
			}
			return fault.New(ErrStale, "%s was placed on %s after this drain was planned, so the drain would leave it there, and nothing changed. Plan the drain again", r.Name, name)
		}
	}
	return nil
}

// drainsOfChange are the servers change id drains, as its plan says, read once and
// kept, as a plan doesn't change once it's applying (the review's N14).
func (e *Engine) drainsOfChange(ctx context.Context, tx *store.Tx, id string) ([]string, error) {
	e.pmu.Lock()
	drains, ok := e.drainsRead[id]
	e.pmu.Unlock()
	if ok {
		return drains, nil
	}
	c, err := tx.GetChange(ctx, id)
	if err != nil {
		return nil, err
	}
	var p struct{ Drains []string }
	if len(c.Plan) > 0 {
		_ = json.Unmarshal(c.Plan, &p)
	}
	e.pmu.Lock()
	if e.drainsRead == nil || len(e.drainsRead) > 1000 {
		e.drainsRead = map[string][]string{}
	}
	e.drainsRead[id] = p.Drains
	e.pmu.Unlock()
	return p.Drains, nil
}

// deletesEverywhere has a deletion of a service reach every server it still has a
// live or pending deployment on, beyond the placement it's deleted from: a drain
// waiting on a server that's away left it running there, and the deletion takes it
// off once the server's back, as the drain would have (the re-check's N8).
func (e *Engine) deletesEverywhere(ctx context.Context, tx *store.Tx, it *item) error {
	if it.ref.Kind != serviceKind || it.id == "" {
		return nil
	}
	deps, err := tx.Deployments(ctx, it.id, 0)
	if err != nil {
		return err
	}
	for i := range deps {
		d := &deps[i]
		if d.State != store.DeploymentLive && d.State != store.DeploymentPending || slices.Contains(it.placed, d.Server) {
			continue
		}
		gone, err := serverGone(ctx, tx, d.Server)
		if err != nil {
			return err
		}
		if !gone {
			it.placed = append(it.placed, d.Server)
			it.deferred = append(it.deferred, d.Server)
		}
	}
	slices.Sort(it.placed)
	return nil
}

// SetOwnerDNSIngress supplies the current name, public addresses and mesh status for drain plans.
func (e *Engine) SetOwnerDNSIngress(fn func(string) (string, []string, bool)) { e.ownerDNSIngress = fn }

// OwnerDeparture describes what a domain loses when one ingress leaves.
func OwnerDeparture(ref resource.Ref, domain, name, ip string, mesh bool) Note {
	n := Note{Ref: ref, Names: []string{domain, name, ip}}
	if mesh {
		n.Reason = "owner_dns_leaving"
		n.Message = fmt.Sprintf("%s keeps serving %s until DNS stops pointing at it, then stops. Remove %s from %s's DNS.", name, domain, ip, domain)
	} else {
		n.Reason = "owner_dns_off_mesh"
		n.Message = fmt.Sprintf("%s isn't on the private network, so it stops serving %s as soon as it leaves. Visitors DNS sends to %s get no answer. Remove it from %s's DNS first.", name, domain, ip, domain)
	}
	return n
}
