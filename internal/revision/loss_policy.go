// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetloss"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	lossPolicyKind   = fleetloss.Kind
	lossPolicyName   = fleetloss.Name
	defaultLossBound = 300
	minLossBound     = fleetloss.MinBound
)

const (
	lossDuringPartition = "While a lost server is cut off but still running, its copy can keep serving visitors who reach that server directly. It stops when the server reconnects."
	lossEligibility     = "Only automatically placed stateless services can move. Pinned services and services with data stay on their servers."
	lossGuard           = "Recovery waits for the control plane to reach the same bound. It also waits when more than half of the source pool is unreachable, since the control plane's network may be down."
)

func lossBound(seconds uint32) uint32 {
	if seconds == 0 {
		return defaultLossBound
	}
	return seconds
}

func (e *Engine) poolLossPolicy(ctx context.Context, tx *store.Tx) (item, *spec.FleetLossPolicy, error) {
	org, err := tx.Organization(ctx)
	if err != nil {
		return item{}, nil, err
	}
	ref := resource.Ref{Kind: lossPolicyKind, Scope: org.ID, Name: lossPolicyName}
	it, err := e.load(ctx, tx, ref)
	if err != nil {
		return item{}, nil, err
	}
	p, _ := it.current.(*spec.FleetLossPolicy)
	if p == nil {
		p = &spec.FleetLossPolicy{}
	}
	return it, p, nil
}

// PoolLossPolicy reads the policy attached to the named pool.
func (e *Engine) PoolLossPolicy(ctx context.Context, pool string) (bool, uint32, error) {
	var bound uint32
	err := e.db.View(ctx, func(tx *store.Tx) error {
		_, p, err := e.poolLossPolicy(ctx, tx)
		bound = p.GetPools()[pool]
		return err
	})
	return bound > 0, lossBound(bound), err
}

// PlanLossPolicy proposes a revision that sets or inherits an automatic recovery policy.
func (e *Engine) PlanLossPolicy(ctx context.Context, service, pool string, enabled *bool, seconds uint32, who By) (*Plan, error) {
	if !installAdmin(ctx) {
		return nil, fault.New(ErrNeedsRole, "only an install admin can change loss recovery policies")
	}
	bound := lossBound(seconds)
	if bound < minLossBound {
		return nil, fault.New(ErrInvalid, "allow at least 2 min before replacing replicas")
	}
	if (service == "") == (pool == "") || (pool != "" && enabled == nil) {
		return nil, fault.New(ErrInvalid, "choose one service or pool and whether to replace lost replicas")
	}
	var edit Edit
	name := pool
	err := e.db.View(ctx, func(tx *store.Tx) error {
		fleet, err := e.fleetOf(ctx, tx)
		if err != nil {
			return err
		}
		if len(fleet) < 2 {
			return fault.New(ErrInvalid, "add another server before setting a fleet loss policy")
		}
		if pool != "" {
			if !slices.Contains(scheduler.Pools(fleet), pool) {
				return fault.New(ErrInvalid, "choose an existing pool")
			}
			it, current, err := e.poolLossPolicy(ctx, tx)
			if err != nil {
				return err
			}
			p := proto.CloneOf(current)
			if *enabled {
				if p.Pools == nil {
					p.Pools = map[string]uint32{}
				}
				p.Pools[pool] = bound
			} else {
				delete(p.Pools, pool)
			}
			edit = Edit{Ref: it.ref, Spec: p, Base: it.base}
			return nil
		}
		it, err := e.lossService(ctx, tx, service)
		if err != nil {
			return err
		}
		s, _ := it.current.(*spec.Service)
		if s.GetPlacement() == nil {
			return fault.New(ErrInvalid, "choose a service whose placement is automatic")
		}
		name = it.ref.Name
		next := proto.CloneOf(s)
		next.Placement.RescheduleOnLoss, next.Placement.LossBoundSeconds = enabled, 0
		if enabled != nil && *enabled {
			next.Placement.LossBoundSeconds = bound
		}
		edit = Edit{Ref: it.ref, Spec: next, Servers: it.placed, Base: it.base, SetsPlacement: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if service != "" && enabled != nil && *enabled {
		s, _ := edit.Spec.(*spec.Service)
		if why := e.Stateful(ctx, edit.Ref, s, edit.Servers); why != "" {
			return nil, Stays(why)
		}
	}
	words := "Use the pool's policy for " + name
	if enabled != nil && *enabled {
		words = fmt.Sprintf("Replace lost replicas for %s after %s", name, human.Duration(time.Duration(bound)*time.Second))
	} else if enabled != nil {
		words = "Keep replicas where they are for " + name
	}
	return e.Propose(ctx, Proposal{
		Actor: who.Actor, Via: who.Via, Summary: words, Edits: []Edit{edit},
		IfNothing: fault.New(ErrInvalid, "this loss policy is already set"),
	})
}

// reviewLossPolicies keeps the policy constraints and disclosure on generic
// changes as well as plans made through the scheduling endpoint.
func reviewLossPolicies(items []item) ([]Note, error) {
	changed := false
	for i := range items {
		it := &items[i]
		if it.ref.Kind == lossPolicyKind {
			changed = true
		}
		if !lossPolicyChanged(it.current, it.spec) {
			continue
		}
		changed = true
		svc, _ := it.spec.(*spec.Service)
		p := svc.GetPlacement()
		if p.GetRescheduleOnLoss() && lossBound(p.GetLossBoundSeconds()) < minLossBound {
			return nil, fault.New(ErrInvalid, "allow at least 2 min before replacing replicas")
		}
	}
	if !changed {
		return nil, nil
	}
	return []Note{
		{Reason: "loss_partition", Message: lossDuringPartition},
		{Reason: "loss_eligibility", Message: lossEligibility},
		{Reason: "loss_guard", Message: lossGuard},
	}, nil
}

func (e *Engine) lossService(ctx context.Context, tx *store.Tx, id string) (item, error) {
	r, err := tx.GetResourceByID(ctx, id)
	if err != nil {
		return item{}, err
	}
	if r.Kind != string(serviceKind) {
		return item{}, fault.New(ErrInvalid, "choose a service that Dockwell manages")
	}
	return e.load(ctx, tx, resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name})
}

// PlanRebalance compares current placement with a new scheduler choice and
// proposes one replacement. Subsequent plans repeat the calculation.
func (e *Engine) PlanRebalance(ctx context.Context, service, server string, who By) (*Plan, error) {
	if !installAdmin(ctx) {
		return nil, fault.New(ErrNeedsRole, "only an install admin can rebalance replicas")
	}
	if service == "" && server == "" {
		return nil, fault.New(ErrInvalid, "choose a service or a returning server to rebalance")
	}
	selected, note, err := e.rebalance(ctx, service, server)
	if err != nil {
		return nil, err
	}
	if selected.Spec == nil {
		return nil, fault.New(ErrInvalid, "no stateless replica would move to a preferred server now. Check the placement and available capacity")
	}
	return e.Propose(ctx, Proposal{
		Actor: who.Actor, Via: who.Via, Summary: "Rebalance " + selected.Ref.Name, Edits: []Edit{selected}, Notes: []Note{note},
		IfNothing: fault.New(ErrInvalid, "the service already matches the scheduler's placement"),
	})
}

// PreviewRebalance reports source and destination names without recording a change.
func (e *Engine) PreviewRebalance(ctx context.Context, service, server string) ([]string, error) {
	_, note, err := e.rebalance(ctx, service, server)
	return note.Names, err
}

func (e *Engine) rebalance(ctx context.Context, service, server string) (Edit, Note, error) {
	var selected Edit
	var note Note
	var rows []store.Resource
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		fleet, err := tx.ListServers(ctx)
		if err != nil || len(fleet) < 2 {
			return err
		}
		if service != "" {
			r, err := tx.GetResourceByID(ctx, service)
			rows = []store.Resource{r}
			return err
		}
		if !e.liveNow()[server].Connected {
			return nil
		}
		rows, err = tx.ListKind(ctx, string(serviceKind))
		return err
	}); err != nil {
		return Edit{}, Note{}, err
	}
	for i := range rows {
		if service != "" && rows[i].ID != service {
			continue
		}
		var it item
		err := e.db.View(ctx, func(tx *store.Tx) error {
			var err error
			it, err = e.lossService(ctx, tx, rows[i].ID)
			return err
		})
		if err != nil {
			return Edit{}, Note{}, err
		}
		s, _ := it.current.(*spec.Service)
		if s.GetPlacement() == nil || e.Stateful(ctx, it.ref, s, it.placed) != "" {
			continue
		}
		err = e.db.View(ctx, func(tx *store.Tx) error {
			ask, fleet, err := e.askFor(ctx, tx, it, nil)
			if err != nil {
				return err
			}
			if len(ask.Current) != ask.Replicas {
				return nil
			}
			for i := range fleet {
				f := &fleet[i]
				if slices.Contains(ask.Current, f.ID) {
					if !f.Connected {
						return nil
					}
					f.Services = max(0, f.Services-1)
				}
			}
			actual := slices.Clone(ask.Current)
			ask.Current = nil
			preferred, err := scheduler.Place(ask, fleet)
			var refusal *scheduler.Refusal
			if errors.As(err, &refusal) {
				return nil // The fleet can't hold a fresh placement for this service.
			}
			if err != nil {
				return err
			}
			missing := slices.DeleteFunc(slices.Clone(preferred.Add), func(c scheduler.Choice) bool {
				return slices.Contains(actual, c.Server) || server != "" && server != c.Server
			})
			if len(missing) == 0 {
				return nil
			}
			for _, old := range actual {
				if slices.Contains(preferred.Servers(), old) {
					continue
				}
				it.spec = it.current
				chosen, err := e.placeAway(ctx, tx, it, []string{old})
				if err != nil || len(chosen.Add) != 1 || !slices.ContainsFunc(missing, func(c scheduler.Choice) bool {
					return c.Server == chosen.Add[0].Server
				}) {
					continue
				}
				selected = Edit{Ref: it.ref, Spec: it.current, Base: it.base, Leaving: []string{old}}
				source := serverNamesList(fleet, []string{old})
				note = Note{
					Reason: "loss_rebalance", Ref: it.ref, Names: []string{source, chosen.Add[0].Name},
					Message: fmt.Sprintf("Start and check one replica on %s before removing the copy on %s", chosen.Add[0].Name, source),
				}
				break
			}
			return nil
		})
		if err != nil {
			return Edit{}, Note{}, err
		}
		if selected.Spec != nil {
			break
		}
	}
	return selected, note, nil
}

func policyForLoss(p *spec.Placement, pool string, pools map[string]uint32) uint32 {
	if p == nil {
		return 0
	}
	if p.RescheduleOnLoss != nil {
		if p.GetRescheduleOnLoss() {
			return lossBound(p.GetLossBoundSeconds())
		}
		return 0
	}
	return pools[strings.TrimSpace(pool)]
}

func lossPolicyChanged(before, after proto.Message) bool {
	a, _ := before.(*spec.Service)
	b, _ := after.(*spec.Service)
	if b == nil || b.GetPlacement() == nil {
		return false
	}
	x, y := a.GetPlacement(), b.GetPlacement()
	var was *bool
	if x != nil {
		was = x.RescheduleOnLoss
	}
	return (was == nil) != (y.RescheduleOnLoss == nil) ||
		x.GetRescheduleOnLoss() != y.GetRescheduleOnLoss() || x.GetLossBoundSeconds() != y.GetLossBoundSeconds()
}
