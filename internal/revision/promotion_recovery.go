// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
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
	gone     map[resource.Ref][]string
	scope    string
}

// PlanPromotionRecovery reviews the remaining deployments of an already
// committed and confirmed promotion. It keeps the desired revisions and does
// not call the promotion operation again, even if confirmation arrived late.
// When no deployments remain, it settles the promotion and returns no plan.
func (e *Engine) PlanPromotionRecovery(ctx context.Context, databaseID, change string, proposal Proposal) (*Plan, error) {
	recovery := &promotionRecovery{Change: change, Database: databaseID}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		if recovery.Change == "" {
			state, err := tx.GetDatabaseFailoverState(ctx, databaseID)
			if errors.Is(err, store.ErrNotFound) {
				return fault.New(ErrStale, "There is no failed promotion to review. Open the database to see its current state")
			}
			if err != nil {
				return err
			}
			recovery.Change = state.LastChangeID
		}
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
			proposal.Edits = append(proposal.Edits, Edit{Ref: ref, Base: it.base, Spec: it.current, Run: ci.Run, recoverPromotion: true})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(proposal.Edits) == 0 {
		// All work was settled outside this change. Finish the promotion's
		// bookkeeping atomically, after rechecking that no steps remain.
		e.mu.Lock()
		defer e.mu.Unlock()
		return nil, e.db.Revise(ctx, func(tx *store.RevisionTx) error {
			return e.completePromotionRecovery(ctx, tx, recovery, "")
		})
	}
	proposal.promotionRecovery = recovery
	return e.propose(ctx, proposal, "", false)
}

func (e *Engine) promotionRecoverySource(ctx context.Context, tx *store.Tx, recovery *promotionRecovery) (promotionRecoverySource, error) {
	out := promotionRecoverySource{
		steps: make(map[resource.Ref]map[string]*resource.Step),
		gone:  make(map[resource.Ref][]string),
	}
	unavailable := fault.New(ErrStale, "This failover no longer has a confirmed promotion with steps to review. Open the database to see its current state")
	state, err := tx.GetDatabaseFailoverState(ctx, recovery.Database)
	if errors.Is(err, store.ErrNotFound) {
		return out, unavailable
	}
	if err != nil {
		return out, err
	}
	if state.LastOutcome != "promoted" || recovery.Change == "" || state.LastChangeID != recovery.Change {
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
	if promotionRecoverySettled(out.progress) {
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
		same, err := e.promotionRecoveryItemUnchanged(ctx, tx, &it, out.change, i)
		if err != nil {
			return out, err
		}
		if !same {
			return out, promotionRecoveryStale(it.ref)
		}
		out.primary, out.scope = p, ci.Scope
	}
	if out.primary == nil || databaseRef.Kind == "" {
		return out, unavailable
	}
	gone, err := serverGone(ctx, tx, out.primary.GetServer())
	if err != nil {
		return out, err
	}
	if gone {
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
			if err := e.checkRecoveryPrimary(ctx, tx, &db, out.change, i); err != nil {
				return out, err
			}
			break
		}
	}
	for _, server := range plan.Servers {
		gone, err := serverGone(ctx, tx, server.Server)
		if err != nil {
			return out, err
		}
		for i := range server.Steps {
			step := &server.Steps[i]
			if step.Ref.Kind == pgreplica.Kind {
				continue
			}
			rp := reviewed.first(step.Ref, nil)
			if rp == nil || out.progress.stepSucceeded(server.Server, rp.ID) {
				continue
			}
			if gone {
				out.gone[step.Ref] = append(out.gone[step.Ref], server.Server)
				continue
			}
			if out.steps[step.Ref] == nil {
				out.steps[step.Ref] = make(map[string]*resource.Step)
			}
			out.steps[step.Ref][server.Server] = step
		}
	}
	for i := range out.change.Items {
		ci := &out.change.Items[i]
		ref := resource.Ref{Kind: resource.Kind(ci.Kind), Scope: ci.Scope, Name: ci.Name}
		if len(out.steps[ref]) == 0 {
			continue
		}
		it, err := e.load(ctx, tx, ref)
		if err != nil {
			return out, err
		}
		same, err := e.promotionRecoveryItemUnchanged(ctx, tx, &it, out.change, i)
		if err != nil {
			return out, err
		}
		if same {
			continue
		}
		settled, err := newerPromotionDeploymentLive(ctx, tx, &it, ci)
		if err != nil {
			return out, err
		}
		if !settled {
			return out, promotionRecoveryStale(ref)
		}
		delete(out.steps, ref)
	}
	return out, nil
}

func promotionRecoveryStale(ref resource.Ref) error {
	return fault.New(ErrStale, "%s changed after the failover. Review its current deployment before retrying", ref.Name)
}

func (e *Engine) promotionRecoveryItemUnchanged(ctx context.Context, tx *store.Tx, it *item, change store.Change, index int) (bool, error) {
	ci := &change.Items[index]
	if ci.ResourceID != it.id || it.base == 0 || !slices.Equal(it.placed, ci.Servers) {
		return false, nil
	}
	if it.base == ci.BaseRevision+1 {
		recorded, err := tx.RevisionChange(ctx, it.id, it.base)
		return recorded == change.ID, err
	}
	if it.base != ci.BaseRevision {
		return false, nil
	}
	saved, err := e.open(ctx, tx, store.InChange(it.id, ci.Kind, change.ID, index), ci.Spec)
	if err != nil {
		return false, err
	}
	current, err := encodeOrNil(it.current)
	return bytes.Equal(current, saved), err
}

// A later revision can settle a step once its entire remaining placement is
// live. A new revision that is still deploying or failed cannot settle it.
func newerPromotionDeploymentLive(ctx context.Context, tx *store.Tx, it *item, ci *store.ChangeItem) (bool, error) {
	if it.id != ci.ResourceID || it.base <= ci.BaseRevision {
		return false, nil
	}
	deployments, err := tx.Deployments(ctx, it.id, it.base)
	if err != nil {
		return false, err
	}
	active := false
	for i := range deployments {
		deployment := &deployments[i]
		if slices.Contains(it.gone, deployment.Server) {
			continue
		}
		active = true
		if deployment.State != store.DeploymentLive {
			return false, nil
		}
	}
	if active || it.current != nil {
		return active, nil
	}
	// Deletion has no placement. Its own change must have applied.
	changeID, err := tx.RevisionChange(ctx, it.id, it.base)
	if err != nil {
		return false, err
	}
	change, err := tx.GetChange(ctx, changeID)
	return change.State == store.ChangeApplied, err
}

func (e *Engine) checkRecoveryPrimary(ctx context.Context, tx *store.Tx, it *item, change store.Change, index int) error {
	same, err := e.promotionRecoveryItemUnchanged(ctx, tx, it, change, index)
	if err != nil || same {
		return err
	}
	ci := &change.Items[index]
	live, err := newerPromotionDeploymentLive(ctx, tx, it, ci)
	if err != nil {
		return err
	}
	if live {
		encoded, err := e.open(ctx, tx, store.InChange(it.id, ci.Kind, change.ID, index), ci.Spec)
		if err != nil {
			return err
		}
		var original spec.Service
		if err := proto.Unmarshal(encoded, &original); err != nil {
			return err
		}
		current, _ := it.current.(*spec.Service)
		was, wasOK := database.FromSpec(&original)
		now, nowOK := database.FromSpec(current)
		if wasOK && nowOK && was.Volume == now.Volume && was.Engine.Kind == now.Engine.Kind &&
			original.GetApp().GetPostgresPrimaryAddress() == current.GetApp().GetPostgresPrimaryAddress() {
			return nil
		}
	}
	return promotionRecoveryStale(it.ref)
}

func (e *Engine) configurePromotionRecovery(ctx context.Context, tx *store.Tx, recovery *promotionRecovery, items []item) error {
	source, err := e.promotionRecoverySource(ctx, tx, recovery)
	if err != nil {
		return err
	}
	for i := range items {
		it := &items[i]
		steps := source.steps[it.ref]
		if it.changes() {
			return fault.New(ErrStale, "%s no longer matches the failover. Review its current deployment", it.ref.Name)
		}
		j := slices.IndexFunc(source.change.Items, func(ci store.ChangeItem) bool { return ci.ResourceID == it.id })
		if j < 0 {
			return fmt.Errorf("cannot find %s in the original failover", it.ref.Name)
		}
		same, err := e.promotionRecoveryItemUnchanged(ctx, tx, it, source.change, j)
		if err != nil {
			return err
		}
		if !same {
			return promotionRecoveryStale(it.ref)
		}
		for _, server := range source.gone[it.ref] {
			if !slices.Contains(it.gone, server) {
				it.gone = append(it.gone, server)
			}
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

// PromotionRemainingStepsApplied reports whether a follow-up or a newer
// deployment settled the failed change's deployments.
func PromotionRemainingStepsApplied(c store.Change) bool {
	p, err := decodeProgress(c.Progress)
	return err == nil && promotionRecoverySettled(p)
}

func promotionRecoverySettled(p Progress) bool {
	return p.RemainingStepsAppliedBy != "" || p.RemainingStepsSettled
}

func (e *Engine) completePromotionRecovery(ctx context.Context, tx *store.RevisionTx, recovery *promotionRecovery, change string) error {
	source, err := e.promotionRecoverySource(ctx, tx.Tx, recovery)
	if err != nil {
		return err
	}
	if change == "" && len(source.steps) != 0 {
		return fault.New(ErrStale, "Deployments still remain after failover. Review the remaining steps again")
	}
	if err := e.recordPromotionDeployments(ctx, tx, &source); err != nil {
		return err
	}
	source.progress.RemainingStepsAppliedBy = change
	source.progress.RemainingStepsSettled = change == ""
	return writeProgress(ctx, tx, source.change.ID, &source.progress, e.now())
}

func (e *Engine) recordPromotionDeployments(ctx context.Context, tx *store.RevisionTx, source *promotionRecoverySource) error {
	old, promoted := source.primary.GetPrimaryServer(), source.primary.GetServer()
	now := e.now()
	for i := range source.change.Items {
		ci := &source.change.Items[i]
		ref := resource.Ref{Kind: resource.Kind(ci.Kind), Scope: ci.Scope, Name: ci.Name}
		carried := ci.Scope == source.scope && promotionCarriesAccount(source.primary, ref, ci.Servers)
		retired := carried || ci.ResourceID == source.primary.GetDatabaseId() && source.primary.GetPrimaryAway()
		gone := source.gone[ref]
		if !retired && len(gone) == 0 {
			continue
		}
		it, err := e.load(ctx, tx.Tx, ref)
		if err != nil {
			return err
		}
		same, err := e.promotionRecoveryItemUnchanged(ctx, tx.Tx, &it, source.change, i)
		if err != nil {
			return err
		}
		// Mark only the carried revision that this promotion committed. A
		// subsequent account edit owns its own deployment and can run there.
		if carried && same {
			if err := tx.SetDeploymentState(ctx, store.Deployment{
				ResourceID: it.id, Server: promoted, Revision: it.base, State: store.DeploymentLive, UpdatedAt: now,
			}); err != nil {
				return err
			}
		}
		if retired {
			// The promoted revision belongs on the new primary. Only the
			// revisions from before promotion can still be live on the old one.
			if err := tx.Supersede(ctx, ci.ResourceID, old, ci.BaseRevision+1, now); err != nil {
				return err
			}
		}
		if same {
			for _, server := range gone {
				if err := recordGonePromotionDeployment(ctx, tx, &it, server, now); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Record a removed target as the original run would have, without contacting it.
func recordGonePromotionDeployment(ctx context.Context, tx *store.RevisionTx, it *item, server string, now time.Time) error {
	if !slices.Contains(it.placed, server) {
		return tx.Supersede(ctx, it.id, server, it.base+1, now)
	}
	return tx.SetDeploymentState(ctx, store.Deployment{
		ResourceID: it.id, Revision: it.base, Server: server, State: store.DeploymentFailed, UpdatedAt: now,
		Error: fmt.Sprintf("%s was removed from the fleet before %s reached it", server, it.ref.Name),
	})
}
