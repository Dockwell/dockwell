// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

// ManagePostgresReplicas configures the control-plane orchestration of operations
// that need both a primary and a standby agent.
func (e *Engine) ManagePostgresReplicas(run func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error), check func(context.Context, string, *spec.PostgresReplica) error) {
	e.postgresReplica, e.checkPostgresPromotion = run, check
}

// PostgresFenceWith gates deferred app restarts on the durable fence receipt.
func (e *Engine) PostgresFenceWith(ready func(context.Context, *spec.PostgresReplica) bool) {
	e.postgresFenceReady = ready
}

// Check again while the primary and standby resources are held, before the
// new revision records a demotion that cannot be reversed.
func (e *Engine) preflightPostgresPromotion(ctx context.Context, plan *Plan, items []item) error {
	if e.checkPostgresPromotion == nil || !plan.HasPostgresPromotion() {
		return nil
	}
	for i := range items {
		it := &items[i]
		if p, ok := it.spec.(*spec.PostgresReplica); ok && p.GetPromoted() {
			if err := e.checkPostgresPromotion(ctx, it.ref.Scope, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func replicaStep(it *item, server string) (resource.Step, bool) {
	was, _ := it.currentOn(server).(*spec.PostgresReplica)
	if remove := it.replicaRemoval(); remove != nil && server == remove.GetPrimaryServer() {
		was = remove
	}
	next, _ := it.desiredOn(server).(*spec.PostgresReplica)
	step := resource.Step{Ref: it.ref, Changes: resource.Diff(was, next)}
	switch {
	case it.unfinished[server] != nil:
		return *it.unfinished[server], true
	case was == nil && next != nil:
		step.Action = resource.ActionCreate
	case was != nil && next == nil:
		step.Action, step.Destroys = resource.ActionDelete, true
	case len(step.Changes) != 0:
		step.Action = resource.ActionUpdate
		step.Destroys = next.GetPromoted() && next.GetPrimaryAway()
	default:
		return resource.Step{}, false
	}
	return step, true
}

func (it item) replicaRemoval() *spec.PostgresReplica {
	was, ok := it.current.(*spec.PostgresReplica)
	if ok && it.spec == nil && !was.GetPromoted() {
		return was
	}
	return nil
}

func (e *Engine) previousReplica(ctx context.Context, tx *store.Tx, it *item, number int) error {
	if number == 0 {
		it.current = nil
		return nil
	}
	old, err := tx.GetRevision(ctx, it.id, number)
	if err != nil {
		return err
	}
	plain, err := e.open(ctx, tx, store.InRevision(it.id, string(it.ref.Kind), number), old.Spec)
	if err != nil {
		return err
	}
	it.current, err = e.kinds.Decode(it.ref.Kind, plain)
	return err
}

func (e *Engine) takeReplicaStep(ctx context.Context, it *item, server string) (string, error) {
	if e.postgresReplica == nil {
		return "", errors.New("this control plane cannot manage database replicas. Check the fleet mesh setup")
	}
	was, _ := it.currentOn(server).(*spec.PostgresReplica)
	if remove := it.replicaRemoval(); remove != nil && server == remove.GetPrimaryServer() {
		was = remove
	}
	next, _ := it.desiredOn(server).(*spec.PostgresReplica)
	return e.postgresReplica(ctx, it.ref.Scope, was, next)
}

// HasPostgresPromotion reports whether apply requires a fingerprint-bound passkey.
func (p *Plan) HasPostgresPromotion() bool {
	for i := range p.Resources {
		if p.Resources[i].PromotesPostgres {
			return true
		}
	}
	return false
}

// HasDatabaseFailoverArm reports whether apply arms automatic database failover
// or loosens its failover bounds, requiring a fingerprint-bound passkey (ADR 0137).
func (p *Plan) HasDatabaseFailoverArm() bool {
	for i := range p.Resources {
		if p.Resources[i].ArmsDatabaseFailover {
			return true
		}
	}
	return false
}

// HasLastCopyReplicaRemoval reports whether apply deletes the last reachable
// replica of a database whose primary server was removed, requiring a
// fingerprint-bound passkey (ADR 0137 E4).
func (p *Plan) HasLastCopyReplicaRemoval() bool {
	return slices.ContainsFunc(p.Notes, func(n Note) bool {
		return n.Reason == "database_replica_remove_last_copy"
	})
}

func armsDatabaseFailover(was, next *spec.DatabaseFailover) bool {
	if !next.GetEnabled() {
		return false
	}
	if !was.GetEnabled() {
		return true
	}
	wasWait := was.GetWaitSeconds()
	if wasWait == 0 {
		wasWait = 45
	}
	nextWait := next.GetWaitSeconds()
	if nextWait == 0 {
		nextWait = 45
	}
	wasLag := was.GetMaxLagSeconds()
	if wasLag == 0 {
		wasLag = 30
	}
	nextLag := next.GetMaxLagSeconds()
	if nextLag == 0 {
		nextLag = 30
	}
	wasSync := was.GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC
	nextSync := next.GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC
	if wasSync && !nextSync {
		// Switching from synchronous to asynchronous loosens durability and needs a passkey.
		return true
	}
	if !wasSync && nextSync {
		// Switching from asynchronous to synchronous tightens durability; ordinary plan unless wait is shortened.
		return nextWait < wasWait
	}
	if nextSync {
		// In synchronous mode the lag bound does not loosen durability; only shortening wait needs a passkey.
		return nextWait < wasWait
	}
	return nextWait < wasWait || nextLag > wasLag
}

// HasStalePostgresPromotion reports whether apply also needs typed confirmation.
func (p *Plan) HasStalePostgresPromotion() bool {
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.StalePostgresPromotion })
}

func promotionOrder(it *item, server string) int {
	if it == nil {
		return 2
	}
	if p, ok := it.desiredOn(server).(*spec.PostgresReplica); ok && p.GetPromoted() {
		return 0
	}
	return 1
}

func failedPromotion(plan *planRead, progress Progress) *StepProgress {
	for i := range progress.Steps {
		step := &progress.Steps[i]
		if step.Ref.Kind != pgreplica.Kind || step.State != StepFailed && step.State != StepSkipped {
			continue
		}
		if plan.first(step.Ref, func(r *ResourcePlan) bool { return r.PromotesPostgres }) != nil {
			return step
		}
	}
	return nil
}

// Only a successful promotion leaves the remaining work safe to run on resume.
func keepCompletedPromotion(it *item, before Progress, server string) {
	if p, ok := it.spec.(*spec.PostgresReplica); ok && p.GetPromoted() && before.stepSucceeded(server, it.id) {
		it.current = it.spec
	}
}

// Older removal plans may predate the explicit no-undo reason.
func restoresRemovedPostgresReplica(plan *planRead, edits []Edit) bool {
	for i := range edits {
		ed := &edits[i]
		p, ok := ed.Spec.(*spec.PostgresReplica)
		if ok && p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !p.GetPromoted() &&
			plan.first(ed.Ref, func(r *ResourcePlan) bool { return r.Action == resource.ActionDelete }) != nil {
			return true
		}
	}
	return false
}

// syncStandbyMaintenanceNotes adds a plan note whenever a plan reboots,
// installs updates on, upgrades the agent of, cordons, or drains a server
// hosting an armed synchronous PostgreSQL standby, warning that primary writes
// wait until the standby is back (ADR 0137 Slice 2, S3).
func (e *Engine) syncStandbyMaintenanceNotes(ctx context.Context, p Proposal, items []item, notes []Note) ([]Note, error) {
	affected := make(map[string]bool)
	for _, srv := range p.Drains {
		if srv != "" {
			affected[srv] = true
		}
	}
	removingOrDisabling := make(map[resource.Ref]bool)
	for i := range items {
		it := &items[i]
		if it.ref.Kind == pgreplica.Kind {
			if it.spec == nil {
				removingOrDisabling[it.ref] = true
			} else if nextRep, ok := it.spec.(*spec.PostgresReplica); ok && (!nextRep.GetAutomaticFailover() || !nextRep.GetSynchronous()) {
				removingOrDisabling[it.ref] = true
			}
			continue
		}
		if it.ref.Kind != host.Kind {
			continue
		}
		if it.reboot != "" || it.install != nil || it.upgrade != nil {
			affected[it.ref.Scope] = true
			continue
		}
		nextHost, _ := it.spec.(*spec.ServerHost)
		curHost, _ := it.current.(*spec.ServerHost)
		if nextHost != nil && nextHost.GetCordoned() && !curHost.GetCordoned() {
			affected[it.ref.Scope] = true
		}
	}
	if len(affected) == 0 {
		return notes, nil
	}

	type syncStandbyWarn struct {
		ref         resource.Ref
		service     string
		primaryID   string
		standbyID   string
		primaryName string
		standbyName string
	}
	var warns []syncStandbyWarn
	err := e.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil || len(rows) == 0 {
			return err
		}
		var names map[string]string
		for _, row := range rows {
			repRef := resource.Ref{Kind: pgreplica.Kind, Scope: row.Scope, Name: row.Name}
			if removingOrDisabling[repRef] {
				continue
			}
			plain, err := e.open(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err != nil {
				continue
			}
			dec, err := e.kinds.Decode(pgreplica.Kind, plain)
			if err != nil {
				continue
			}
			rep, ok := dec.(*spec.PostgresReplica)
			if !ok || rep.GetPromoted() || rep.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED ||
				!rep.GetAutomaticFailover() || !rep.GetSynchronous() || !affected[rep.GetServer()] {
				continue
			}
			svcRow, err := tx.GetResource(ctx, string(serviceKind), row.Scope, rep.GetService())
			if err != nil || len(svcRow.Spec) == 0 {
				continue
			}
			svcPlain, err := e.open(ctx, tx, store.InRevision(svcRow.ID, svcRow.Kind, svcRow.Revision), svcRow.Spec)
			if err != nil {
				continue
			}
			svcDec, err := e.kinds.Decode(serviceKind, svcPlain)
			if err != nil {
				continue
			}
			svc, ok := svcDec.(*spec.Service)
			if !ok || !svc.GetDatabaseFailover().GetEnabled() ||
				svc.GetDatabaseFailover().GetMode() != spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC {
				continue
			}
			if names == nil {
				names = map[string]string{}
				if srvs, serr := tx.ListServers(ctx); serr == nil {
					for j := range srvs {
						names[srvs[j].ID] = srvs[j].Name
					}
				}
			}
			warns = append(warns, syncStandbyWarn{
				ref:         resource.Ref{Kind: serviceKind, Scope: row.Scope, Name: rep.GetService()},
				service:     rep.GetService(),
				primaryID:   rep.GetPrimaryServer(),
				standbyID:   rep.GetServer(),
				primaryName: cmp.Or(names[rep.GetPrimaryServer()], rep.GetPrimaryServer()),
				standbyName: cmp.Or(names[rep.GetServer()], rep.GetServer()),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range warns {
		w := &warns[i]
		notes = append(notes, Note{
			Reason:  "database_failover_sync_standby_maintenance",
			Ref:     w.ref,
			Names:   []string{w.primaryName, w.standbyName, w.service},
			Message: fmt.Sprintf("Writes on %s wait until %s is back, because synchronous failover for %s is on.", w.primaryName, w.standbyName, w.service),
		})
	}
	return notes, nil
}

// An offline promotion leaves the old container in place for its reconnect
// fence. The old volume is never an item in the change.
func markReplicaRetired(items []item) {
	for i := range items {
		next, ok := items[i].spec.(*spec.PostgresReplica)
		if !ok || !next.GetPromoted() {
			continue
		}
		for j := range items {
			it := &items[j]
			if it.ref.Scope != items[i].ref.Scope {
				continue
			}
			if next.GetPrimaryAway() && it.ref.Kind == serviceKind {
				if it.id == next.GetDatabaseId() {
					it.replicaRetired = next.GetPrimaryServer()
				} else if slices.Contains(it.servers, next.GetPrimaryServer()) {
					it.replicaDeferred = next.GetPrimaryServer()
					it.replicaFence = next
				}
			}
			for _, account := range next.GetAccounts() {
				if it.ref.Name != account.GetName() || !slices.Contains(it.servers, next.GetServer()) {
					continue
				}
				if it.ref.Kind == "database.user" && account.GetUser() != nil || it.ref.Kind == "database.logical" && account.GetDatabase() != nil {
					it.replicaRetired, it.replicaCarried = next.GetPrimaryServer(), true
				}
			}
		}
	}
}
