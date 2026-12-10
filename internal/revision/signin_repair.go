// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// SignInRepairEvery lets a repair that had to wait for a change or a server try
// again. Reconnects trigger an immediate scan, with the same per-route limit.
const SignInRepairEvery = time.Minute

type signInRepairs struct {
	mu      sync.Mutex
	retryAt map[resource.Ref]time.Time
}

// RestoreRouteSignIns puts back exactly the sign-in policies a server lost.
// A missing policy is an explicit observation on a still-managed route. Other
// drift, including a missing route or different policy, needs a person's plan.
func (e *Engine) RestoreRouteSignIns(ctx context.Context, server string) error {
	agent, online := e.agents.Agent(server)
	if !online || e.isStopping() {
		return nil
	}
	if capable, ok := agent.(interface{ RestoresRouteSignIn() bool }); ok && !capable.RestoresRouteSignIn() {
		return nil
	}
	state, _ := e.signInRepairs.LoadOrStore(server, &signInRepairs{})
	repairs := state.(*signInRepairs)
	if !repairs.mu.TryLock() {
		return nil
	}
	defer repairs.mu.Unlock()
	now := e.now()
	maps.DeleteFunc(repairs.retryAt, func(_ resource.Ref, at time.Time) bool { return !now.Before(at) })
	var items []item
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListLive(ctx, server)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Kind != string(routeKind) {
				continue
			}
			ref := resource.Ref{Kind: routeKind, Scope: row.Scope, Name: row.Name}
			if now.Before(repairs.retryAt[ref]) {
				continue
			}
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return err
			}
			spec, _ := it.current.(*resourcev1.Route)
			if spec.GetAccess().GetSignIn() == nil {
				continue
			}
			it.spec, it.servers, it.signInRepairServer = spec, it.placed, server
			if it.encoded, err = resource.Encode(spec); err != nil {
				return err
			}
			items = append(items, it)
		}
		return nil
	}); err != nil || len(items) == 0 {
		return err
	}
	refs := make([]resource.Ref, len(items))
	for i := range items {
		refs[i] = items[i].ref
	}
	observed, err := agent.Observe(ctx, refs)
	if err != nil {
		return err
	}
	if len(observed) != len(items) {
		return errors.New("the agent returned an incomplete list of route observations")
	}
	var errs []error
	for i := range items {
		it := &items[i]
		have, _ := observed[i].(*resourcev1.Route)
		want, _ := it.spec.(*resourcev1.Route)
		if !ingress.MissingSignInPolicy(want, have) {
			continue
		}
		if repairs.retryAt == nil {
			repairs.retryAt = map[resource.Ref]time.Time{}
		}
		repairs.retryAt[it.ref] = e.now().Add(SignInRepairEvery)
		if err := e.restoreRouteSignIn(ctx, it); err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrStale) {
			errs = append(errs, fmt.Errorf("%s: %w", it.ref, err))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) restoreRouteSignIn(ctx context.Context, it *item) error {
	c := store.Change{
		ID: id.New(id.Change), Summary: "Restore sign-in for " + it.ref.Name + " after the agent restarted",
		Actor: SystemActor, State: store.ChangePlanned, CreatedAt: e.now(), ProposedVia: ViaAutomatic,
	}
	if !e.enter() {
		return stopping(c.ID)
	}
	defer e.exit()
	items := []item{*it}
	e.own(c.ID)
	if err := e.claim(c.ID, "", items, false); err != nil {
		e.letGo(ctx, c.ID)
		return err
	}
	r, err := e.commitOwned(ctx, c, nil, items, system, &newChangePlan{})
	if err != nil {
		e.letGo(ctx, c.ID)
		return err
	}
	return e.run(context.WithoutCancel(ctx), r)
}

// planSignInRepair plans one verifier write against the already applied
// revision. It keeps the route, its fleet placement and every proxy setting.
func (e *Engine) planSignInRepair(ctx context.Context, change string, it *item) (*Plan, error) {
	server := it.signInRepairServer
	if it.ref.Kind != routeKind || it.changes() || !slices.Contains(it.placed, server) || slices.Contains(it.gone, server) {
		return nil, errors.New("the applied route changed before its sign-in policy could be restored")
	}
	names, err := e.serverNames(ctx, []string{server})
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.Sum256(fmt.Appendf(nil, "restore sign-in %s|%s|%d|%x", server, it.id, it.base, e.digest(change, it)))
	planned := it.resourcePlan([]resource.Action{resource.ActionUpdate})
	planned.NoUndo = "Restoring sign-in uses the route's already-applied revision."
	return &Plan{
		Fingerprint: hex.EncodeToString(fingerprint[:]),
		Resources:   []ResourcePlan{planned},
		Servers: []ServerPlan{{Server: server, Name: names[server], Steps: []resource.Step{{
			Ref: it.ref,
			Decision: resource.Decision{Action: resource.ActionUpdate, Ingress: &resource.IngressEffect{
				Change: resource.IngressRestoresSignIn,
			}},
		}}}},
	}, nil
}

func signInRepairIn(p *planRead, ref resource.Ref) *ResourcePlan {
	return p.first(ref, func(r *ResourcePlan) bool { return r.SignInRepairServer != "" })
}
