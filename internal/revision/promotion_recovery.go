// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

type promotionRecovery struct {
	Change   string
	Database string
}

func promotionRecoveryIn(p *planRead) *promotionRecovery {
	if p == nil || p.plan == nil {
		return nil
	}
	return p.plan.PromotionRecovery
}

func holdPromotionRecovery(p *planRead, held []item) []item {
	if recovery := promotionRecoveryIn(p); recovery != nil {
		return append(held, item{id: recovery.Database, ref: resource.Ref{Kind: serviceKind, Name: "the promoted database"}})
	}
	return held
}

type promotionRecoverySource struct {
	change   store.Change
	progress Progress
	primary  *spec.PostgresReplica
	steps    map[resource.Ref]map[string]*resource.Step
}

// PlanPromotionRecovery reviews the remaining deployments of an already
// committed and confirmed promotion. It keeps the desired revisions and does
// not call the promotion operation again, even if confirmation arrived late.
func (e *Engine) PlanPromotionRecovery(ctx context.Context, database, change string, proposal Proposal) (*Plan, error) {
	recovery := &promotionRecovery{Change: change, Database: database}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		source, err := e.promotionRecoverySource(ctx, tx, recovery)
		if err != nil {
			return err
		}
		for i := range source.change.Items {
			ci := &source.change.Items[i]
			ref := resource.Ref{Kind: resource.Kind(ci.Kind), Scope: ci.Scope, Name: ci.Name}
			if len(source.steps[ref]) == 0 {
				continue
			}
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return err
			}
			if err := e.checkPromotionRecoveryItem(ctx, tx, &it, source.change, i); err != nil {
				return err
			}
			proposal.Edits = append(proposal.Edits, Edit{Ref: ref, Base: it.base, Spec: it.current, Servers: it.placed, Run: ci.Run})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(proposal.Edits) == 0 {
		return nil, fault.New(ErrInvalid, "No deployment steps remain for this failover")
	}
	proposal.promotionRecovery = recovery
	return e.propose(ctx, proposal, "", false)
}

func (e *Engine) promotionRecoverySource(ctx context.Context, tx *store.Tx, recovery *promotionRecovery) (promotionRecoverySource, error) {
	out := promotionRecoverySource{steps: make(map[resource.Ref]map[string]*resource.Step)}
	unavailable := fault.New(ErrStale, "This failover no longer has a confirmed promotion with steps to review. Open the database to see its current state")
	state, err := tx.GetDatabaseFailoverState(ctx, recovery.Database)
	if errors.Is(err, store.ErrNotFound) {
		return out, unavailable
	}
	if err != nil {
		return out, err
	}
	if state.LastOutcome != "promoted" || state.LastChangeID != recovery.Change {
		return out, unavailable
	}
	out.change, err = tx.GetChange(ctx, recovery.Change)
	if err != nil {
		return out, err
	}
	if out.change.State != store.ChangeFailed {
		return out, unavailable
	}
	out.progress, err = decodeProgress(out.change.Progress)
	if err != nil {
		return out, err
	}
	if out.progress.RemainingStepsAppliedBy != "" {
		return out, unavailable
	}
	reviewed := readPlan(out.change)
	plan, err := reviewed.whole()
	if err != nil {
		return out, err
	}
	var databaseRef resource.Ref
	for i := range out.change.Items {
		ci := &out.change.Items[i]
		if ci.ResourceID == recovery.Database && ci.Kind == string(serviceKind) {
			databaseRef = resource.Ref{Kind: serviceKind, Scope: ci.Scope, Name: ci.Name}
		}
		if ci.Kind != string(pgreplica.Kind) {
			continue
		}
		ref := resource.Ref{Kind: pgreplica.Kind, Scope: ci.Scope, Name: ci.Name}
		if reviewed.first(ref, func(r *ResourcePlan) bool { return r.PromotesPostgres }) == nil {
			continue
		}
		it, err := e.load(ctx, tx, ref)
		if err != nil {
			return out, err
		}
		p, ok := it.current.(*spec.PostgresReplica)
		if !ok || !p.GetPromoted() || p.GetDatabaseId() != recovery.Database || p.GetServer() != state.LastToServer || p.GetPrimaryServer() != state.LastFromServer {
			continue
		}
		if err := e.checkPromotionRecoveryItem(ctx, tx, &it, out.change, i); err != nil {
			return out, err
		}
		out.primary = p
	}
	if out.primary == nil || databaseRef.Kind == "" {
		return out, unavailable
	}
	db, err := e.load(ctx, tx, databaseRef)
	if err != nil {
		return out, err
	}
	if db.id != recovery.Database || !slices.Equal(db.placed, []string{out.primary.GetServer()}) {
		return out, unavailable
	}
	for i := range out.change.Items {
		ci := &out.change.Items[i]
		if ci.ResourceID == recovery.Database {
			if err := e.checkPromotionRecoveryItem(ctx, tx, &db, out.change, i); err != nil {
				return out, err
			}
			break
		}
	}
	for _, server := range plan.Servers {
		for i := range server.Steps {
			step := &server.Steps[i]
			if step.Ref.Kind == pgreplica.Kind {
				continue
			}
			rp := reviewed.first(step.Ref, nil)
			if rp == nil || out.progress.stepSucceeded(server.Server, rp.ID) {
				continue
			}
			if out.steps[step.Ref] == nil {
				out.steps[step.Ref] = make(map[string]*resource.Step)
			}
			out.steps[step.Ref][server.Server] = step
		}
	}
	return out, nil
}

func (e *Engine) checkPromotionRecoveryItem(ctx context.Context, tx *store.Tx, it *item, change store.Change, index int) error {
	ci := change.Items[index]
	if ci.ResourceID == it.id && it.base != 0 && slices.Equal(it.placed, ci.Servers) {
		if it.base == ci.BaseRevision+1 {
			recorded, err := tx.RevisionChange(ctx, it.id, it.base)
			if err != nil {
				return err
			}
			if recorded == change.ID {
				return nil
			}
		}
		if it.base == ci.BaseRevision {
			saved, err := e.open(ctx, tx, store.InChange(it.id, ci.Kind, change.ID, index), ci.Spec)
			if err != nil {
				return err
			}
			current, err := encodeOrNil(it.current)
			if err != nil {
				return err
			}
			if bytes.Equal(current, saved) {
				return nil
			}
		}
	}
	return fault.New(ErrStale, "%s changed after the failover. Review its current deployment before retrying", it.ref.Name)
}

func (e *Engine) configurePromotionRecovery(ctx context.Context, tx *store.Tx, recovery *promotionRecovery, items []item) error {
	source, err := e.promotionRecoverySource(ctx, tx, recovery)
	if err != nil {
		return err
	}
	for i := range items {
		it := &items[i]
		steps := source.steps[it.ref]
		if len(steps) == 0 || it.changes() {
			return fault.New(ErrStale, "%s no longer matches the failover. Review its current deployment", it.ref.Name)
		}
		j := slices.IndexFunc(source.change.Items, func(ci store.ChangeItem) bool { return ci.ResourceID == it.id })
		if j < 0 {
			return fmt.Errorf("cannot find %s in the original failover", it.ref.Name)
		}
		if err := e.checkPromotionRecoveryItem(ctx, tx, it, source.change, j); err != nil {
			return err
		}
		it.recoveryTargets = make([]string, 0, len(steps))
		it.unfinished = make(map[string]*resource.Step, len(steps))
		for server, step := range steps {
			it.recoveryTargets = append(it.recoveryTargets, server)
			it.unfinished[server] = step
			if step.Action == resource.ActionCreate || step.Action == resource.ActionReplace {
				it.madeOn = append(it.madeOn, server)
			}
		}
		slices.Sort(it.recoveryTargets)
		if it.ref.Kind == serviceKind && source.primary.GetPrimaryAway() && slices.Contains(it.servers, source.primary.GetPrimaryServer()) {
			it.replicaDeferred, it.replicaFence = source.primary.GetPrimaryServer(), source.primary
		}
	}
	return nil
}

// PromotionRemainingStepsApplied reports whether a reviewed follow-up settled the failed change's deployments.
func PromotionRemainingStepsApplied(c store.Change) bool {
	p, err := decodeProgress(c.Progress)
	return err == nil && p.RemainingStepsAppliedBy != ""
}

func (e *Engine) completePromotionRecovery(ctx context.Context, tx *store.RevisionTx, recovery *promotionRecovery, change string) error {
	source, err := e.promotionRecoverySource(ctx, tx.Tx, recovery)
	if err != nil {
		return err
	}
	if source.primary.GetPrimaryAway() {
		for i := range source.change.Items {
			ci := &source.change.Items[i]
			if ci.ResourceID == recovery.Database {
				if err := tx.Supersede(ctx, recovery.Database, source.primary.GetPrimaryServer(), ci.BaseRevision+2, e.now()); err != nil {
					return err
				}
				break
			}
		}
	}
	source.progress.RemainingStepsAppliedBy = change
	return writeProgress(ctx, tx, source.change.ID, &source.progress, e.now())
}
