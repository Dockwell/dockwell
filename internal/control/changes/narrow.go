// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"errors"
	"slices"
	"strings"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// elsewhereWords is a change's summary for a reader who holds none of its edits.
const elsewhereWords = "A change in a project you can't see"

// Narrow keeps of a change what the caller in ctx holds, where it reaches a project
// they hold no role in through a link: what they hold in full, the rest as a count,
// by what it does, never its kinds, names, environments or servers; and for a reader
// who holds none of its edits, neither its summary nor who made it (ADR 0084,
// amending ADR 0049). An admin, the owner and Dockwell's own reading hold it all.
func Narrow(ctx context.Context, tx *store.Tx, c *dockwellv1.Change) error {
	caller, ok := place.CallerFrom(ctx)
	if !ok || store.RoleRank(place.Holds(caller.Grants, place.Install)) >= store.RoleRank(store.RoleAdmin) {
		return nil
	}
	if err := narrowKeys(ctx, tx, caller, c.GetPlan()); err != nil {
		return err
	}
	pl := place.NewPlacer(tx)
	items, err := pl.Items(ctx, c.GetId())
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	type ref struct{ kind, scope, name string }
	held := map[ref]bool{}
	hidden, anEdit := 0, false
	for i := range items {
		it := &items[i]
		if place.Holds(caller.Grants, it.Place) == "" {
			hidden++
			continue
		}
		held[ref{it.Kind, it.Scope, it.Name}] = true
		anEdit = anEdit || !it.Follows
	}
	sees := func(r *dockwellv1.ResourceRef) bool {
		return r == nil || held[ref{r.GetKind(), r.GetScope(), r.GetName()}]
	}
	// resourcepb.Ref always builds a non-nil ResourceRef even for an empty
	// resource.Ref{}, and server-scoped notes set Scope with an empty Kind.
	// Treat both as unanchored notes about the change itself (U1).
	unanchored := func(r *dockwellv1.ResourceRef) bool {
		return r == nil || r.GetKind() == ""
	}
	if hidden == 0 {
		// Even when the reader holds every edited item, a note anchored on an
		// unedited resource outside their reach (such as an organization-level
		// shared certificate on a zone-move Start or Cancel) must not leak
		// (ADR 0138, W1). Unanchored notes belong to the change itself and stay (U1).
		if plan := c.GetPlan(); plan != nil && len(plan.GetNotes()) > 0 {
			notes := plan.Notes[:0]
			for _, n := range plan.GetNotes() {
				r := n.GetResource()
				if unanchored(r) || sees(r) {
					notes = append(notes, n)
					continue
				}
				if p, serr := pl.Scope(ctx, r.GetScope()); serr == nil && place.Holds(caller.Grants, p) != "" {
					notes = append(notes, n)
				}
			}
			plan.Notes = notes
		}
		return nil
	}
	out := &dockwellv1.ChangeElsewhere{EditsElsewhere: !anEdit}
	if plan := c.GetPlan(); plan != nil {
		kept := plan.Resources[:0]
		counts := &dockwellv1.PlanSummary{}
		ids := map[string]bool{}
		for _, r := range plan.GetResources() {
			if !sees(r.GetResource()) {
				if r.GetAction() != dockwellv1.PlanAction_PLAN_ACTION_NONE {
					out.Items++
					if r.GetResource().GetKind() == "service" {
						out.Restarts++
					}
				}
				continue
			}
			kept = append(kept, r)
			ids[r.GetId()] = true
			switch r.GetAction() {
			case dockwellv1.PlanAction_PLAN_ACTION_CREATE:
				counts.Create++
			case dockwellv1.PlanAction_PLAN_ACTION_UPDATE:
				counts.Change++
			case dockwellv1.PlanAction_PLAN_ACTION_REPLACE:
				counts.Replace++
			case dockwellv1.PlanAction_PLAN_ACTION_DELETE:
				counts.Destroy++
			default:
			}
		}
		if len(plan.GetResources()) > 0 {
			plan.Resources, plan.Summary = kept, counts
		}
		servers := plan.Servers[:0]
		for _, sp := range plan.GetServers() {
			steps := sp.Steps[:0]
			for _, step := range sp.GetSteps() {
				if sees(step.GetResource()) {
					steps = append(steps, step)
				}
			}
			if sp.Steps = steps; len(steps) > 0 {
				servers = append(servers, sp)
			}
		}
		plan.Servers = servers
		notes := plan.Notes[:0]
		for _, n := range plan.GetNotes() {
			// A note about no one resource is the edits' author's, about them (U1).
			r := n.GetResource()
			if !unanchored(r) && sees(r) || unanchored(r) && anEdit {
				notes = append(notes, n)
			}
		}
		plan.Notes = notes
		if id := plan.GetIntent().GetResourceId(); id != "" && !ids[id] {
			plan.Intent = nil
			c.DeployOrigin = nil
			c.DeployStatus = nil
		}
		places, err := heldPlaces(ctx, tx, caller.Grants)
		if err != nil {
			return err
		}
		kept2 := plan.Places[:0]
		for _, p := range plan.GetPlaces() {
			if places[p.GetProject()] {
				kept2 = append(kept2, p)
			}
		}
		plan.Places = kept2
	}
	failedHidden, failedHere := false, false
	steps := c.Steps[:0]
	for _, s := range c.GetSteps() {
		failed := s.GetState() == dockwellv1.StepState_STEP_STATE_FAILED
		if !sees(s.GetResource()) {
			failedHidden = failedHidden || failed
			continue
		}
		failedHere = failedHere || failed
		steps = append(steps, s)
	}
	c.Steps = steps
	c.Confirmation = confirmationOf(c.Steps)
	switch {
	case failedHidden && failedHere:
		// What it says of the failure may be of what failed out of sight, whatever
		// failed here too: each step the reader holds says its own.
		c.Error = "It failed here, and on something in a project you can't see. Each step here that failed says why."
	case failedHidden:
		// What it says of the failure is of what failed, which the reader can't see.
		c.Error = "It failed on something in a project you can't see."
	}
	if !anEdit {
		if c.Plan != nil {
			c.Plan.WaveConstraints = nil
		}
		c.Summary, c.SummaryMessage, c.ProposedBy, c.AppliedBy, c.Because = elsewhereWords, nil, nil, nil, ""
		c.DeployOrigin, c.DeployStatus = nil, nil
		if c.RollbackStatus != nil {
			c.RollbackStatus.WaitingFor, c.RollbackStatus.Detail = nil, ""
		}
	}
	if out.Items == 0 {
		// A list's plan is in brief: what's hidden still counts.
		out.Items = int32(hidden)
	}
	c.Elsewhere = out
	return nil
}

// heldPlaces are the names of the projects grants hold a role in, as a plan names
// its places.
func heldPlaces(ctx context.Context, tx *store.Tx, grants []store.Grant) (map[string]bool, error) {
	tree, err := scope.Load(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{"": true}
	for _, p := range tree.Projects {
		if place.Holds(grants, place.Place{Project: p.ID}) != "" {
			out[p.Name] = true
		}
	}
	return out, nil
}

// narrowKeys keeps, of each certificate key a plan sends, the names of the domains
// the caller can read, and nothing of the rest, not even how many: a server's own
// certificate and a shared one can name another project's domains. A shared
// certificate itself is named to an install admin alone, as a trace names it (ADR
// 0144, ADR 0145). Its holder is a server's ID for a server's own certificate,
// fleet.<domain> for a fleet domain's, and the shared certificate otherwise.
func narrowKeys(ctx context.Context, tx *store.Tx, caller place.Caller, plan *dockwellv1.Plan) error {
	if plan == nil {
		return nil
	}
	reads := map[string]bool{}
	readable := func(domain string) (bool, error) {
		if ok, seen := reads[domain]; seen {
			return ok, nil
		}
		places, err := place.Domain(ctx, tx, domain)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
		ok := slices.ContainsFunc(places, func(p place.Place) bool { return place.Holds(caller.Grants, p) != "" })
		reads[domain] = ok
		return ok, nil
	}
	narrow := func(list []*dockwellv1.HostAccess) error {
		for _, a := range list {
			if a.GetKind() != dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CERTIFICATE_KEY {
				continue
			}
			if a.GetDetail() != "" {
				var kept []string
				for _, name := range strings.Split(a.GetDetail(), ", ") {
					ok, err := readable(name)
					if err != nil {
						return err
					}
					if ok {
						kept = append(kept, name)
					}
				}
				a.Detail = strings.Join(kept, ", ")
			}
			if holder := a.GetAddress(); holder != "" && !strings.HasPrefix(holder, "fleet.") && !strings.HasPrefix(holder, "srv_") {
				a.Address = ""
			}
		}
		return nil
	}
	for _, r := range plan.GetResources() {
		if err := narrow(r.GetHostAccess()); err != nil {
			return err
		}
	}
	for _, sp := range plan.GetServers() {
		for _, st := range sp.GetSteps() {
			if err := narrow(st.GetHostAccess()); err != nil {
				return err
			}
		}
	}
	return nil
}
