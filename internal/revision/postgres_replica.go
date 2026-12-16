// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
)

// ManagePostgresReplicas configures the control-plane orchestration of operations
// that need both a primary and a standby agent.
func (e *Engine) ManagePostgresReplicas(run func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error), check func(context.Context, string, *spec.PostgresReplica) error) {
	e.postgresReplica, e.checkPostgresPromotion = run, check
}

// CacheReplicaACLWith reconciles cache standbys as part of a managed user step.
func (e *Engine) CacheReplicaACLWith(refresh func(context.Context, string, string) error) {
	e.cacheReplicaACL = refresh
}

// PostgresFenceWith gates deferred app restarts on the durable fence receipt.
func (e *Engine) PostgresFenceWith(ready func(context.Context, *spec.PostgresReplica) bool) {
	e.postgresFenceReady = ready
}

// PostgresSyncStallWith refuses apply-time database user, logical database, and
// password changes while synchronous failover writes on that PostgreSQL primary
// are waiting on an absent standby (ADR 0137 Slice 2, T4).
func (e *Engine) PostgresSyncStallWith(check func(context.Context, string, string) error) {
	e.checkPostgresSyncStall = check
}

func (e *Engine) preflightPostgresSyncStall(ctx context.Context, plan *Plan, items []item, rollback bool) error {
	if e.checkPostgresSyncStall == nil || rollback || plan.HasPostgresPromotion() {
		return nil
	}
	changedValues := make(map[resource.Ref]bool)
	for i := range items {
		if items[i].ref.Kind == variable.SecretKind || items[i].ref.Kind == variable.VariableKind {
			changedValues[items[i].ref] = true
		}
	}
	type targetKey struct {
		scope string
		name  string
	}
	seen := make(map[targetKey]string)
	add := func(scope, name, id string) {
		if scope == "" || name == "" {
			return
		}
		k := targetKey{scope: scope, name: name}
		if cur, ok := seen[k]; !ok || (cur == "" && id != "") {
			seen[k] = id
		}
	}
	for i := range items {
		it := &items[i]
		switch it.ref.Kind {
		case database.UserKind:
			if u, ok := it.spec.(*spec.DatabaseUser); ok && u.GetService() != "" {
				add(it.ref.Scope, u.GetService(), "")
			} else if u, ok := it.current.(*spec.DatabaseUser); ok && u.GetService() != "" {
				add(it.ref.Scope, u.GetService(), "")
			}
		case database.LogicalKind:
			if l, ok := it.spec.(*spec.LogicalDatabase); ok && l.GetService() != "" {
				add(it.ref.Scope, l.GetService(), "")
			} else if l, ok := it.current.(*spec.LogicalDatabase); ok && l.GetService() != "" {
				add(it.ref.Scope, l.GetService(), "")
			}
		case serviceKind:
			nextSvc, ok := it.spec.(*spec.Service)
			if !ok || nextSvc == nil {
				continue
			}
			curSvc, _ := it.current.(*spec.Service)
			if postgresServicePasswordChanged(it.ref.Scope, curSvc, nextSvc, changedValues) {
				add(it.ref.Scope, it.ref.Name, it.id)
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	targets := make([]targetKey, 0, len(seen))
	for k := range seen {
		targets = append(targets, k)
	}
	slices.SortFunc(targets, func(a, b targetKey) int {
		if c := cmp.Compare(a.scope, b.scope); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})
	_ = e.db.View(ctx, func(tx *store.Tx) error {
		for _, k := range targets {
			if seen[k] != "" {
				continue
			}
			if row, err := tx.GetResource(ctx, string(serviceKind), k.scope, k.name); err == nil && row.ID != "" {
				seen[k] = row.ID
			}
		}
		return nil
	})
	for _, k := range targets {
		if id := seen[k]; id != "" {
			if err := e.checkPostgresSyncStall(ctx, id, k.name); err != nil {
				return err
			}
		}
	}
	return nil
}

func postgresServicePasswordChanged(scope string, curSvc, nextSvc *spec.Service, changedValues map[resource.Ref]bool) bool {
	if curSvc == nil || nextSvc == nil {
		return false
	}
	for _, u := range binding.Uses(nextSvc) {
		if u.As == "POSTGRES_PASSWORD" || u.As == "POSTGRES_PASSWORD_FILE" || binding.IsFileUse(u.As) {
			if changedValues[resource.Ref{Kind: u.Kind, Scope: scope, Name: u.Name}] {
				return true
			}
		}
	}
	for _, key := range []string{"POSTGRES_PASSWORD", "POSTGRES_PASSWORD_FILE"} {
		if curSvc.GetSecrets()[key] != nextSvc.GetSecrets()[key] ||
			curSvc.GetVariables()[key] != nextSvc.GetVariables()[key] ||
			curSvc.GetRevisions()[key] != nextSvc.GetRevisions()[key] {
			return true
		}
	}
	return curSvc.GetApp().GetEnv()["POSTGRES_PASSWORD"] != nextSvc.GetApp().GetEnv()["POSTGRES_PASSWORD"]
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

const relayDrainStepMessage = "Applying received relay logs"

// WaitingForReplicaRelay reports a promotion paused between SQL drain attempts.
func (p Progress) WaitingForReplicaRelay() bool {
	return slices.ContainsFunc(p.Steps, func(step StepProgress) bool {
		return step.Ref.Kind == pgreplica.Kind && step.State == StepWaiting && step.Message == relayDrainStepMessage
	})
}

// RunningReplicaStep reports whether replica work is currently executing.
func (p Progress) RunningReplicaStep() bool {
	for i := range p.Steps {
		if p.Steps[i].Ref.Kind == pgreplica.Kind && p.Steps[i].State == StepRunning {
			return true
		}
	}
	return false
}

// ReplicaRelayFailure is the stable code of a failed SQL applier step.
func (p Progress) ReplicaRelayFailure() string {
	for i := range p.Steps {
		step := &p.Steps[i]
		if step.Ref.Kind == pgreplica.Kind && step.State == StepFailed {
			switch step.Reason {
			case resource.ReasonReplicaApplierFailed, resource.ReasonReplicaApplierStalled:
				return step.Reason
			}
		}
	}
	return ""
}

// Retry only the committed promotion that is waiting for its SQL applier.
func (e *Engine) retryReplicaDrain(ctx context.Context, changeID string) bool {
	var pending bool
	err := e.db.View(ctx, func(tx *store.Tx) error {
		change, err := tx.GetChange(ctx, changeID)
		if err != nil || change.State != store.ChangeApplying {
			return err
		}
		progress, err := decodeProgress(change.Progress)
		pending = progress.WaitingForReplicaRelay()
		return err
	})
	if err == nil && !pending || errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err == nil {
		err = e.resumeChanges(ctx, []string{changeID}, false)
	}
	if err != nil && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "could not retry replica promotion", "change", changeID, "error", err)
	}
	return true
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

func (e *Engine) previousSpec(ctx context.Context, tx *store.Tx, it *item, number int) error {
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
	return nextWait < wasWait || nextLag > wasLag || next.GetMaxLagBytes() > was.GetMaxLagBytes()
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
// installs updates on, or upgrades the agent of a server hosting an armed
// synchronous PostgreSQL standby, warning that primary writes wait until the
// standby is back (ADR 0137 Slice 2, S3, T5).
func (e *Engine) syncStandbyMaintenanceNotes(ctx context.Context, _ Proposal, items []item, notes []Note) ([]Note, error) {
	affected := make(map[string]bool)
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
		if it.reboot != "" || it.install != nil || it.upgrade != nil || it.dockerUpgrade != nil {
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
			if promotionCarriesAccount(next, it.ref, it.servers) {
				it.replicaRetired, it.replicaCarried = next.GetPrimaryServer(), true
			}
		}
	}
}

func promotionCarriesAccount(p *spec.PostgresReplica, ref resource.Ref, servers []string) bool {
	if (ref.Kind != database.UserKind && ref.Kind != database.LogicalKind) || !slices.Contains(servers, p.GetServer()) {
		return false
	}
	return slices.ContainsFunc(p.GetAccounts(), func(account *spec.PostgresReplicaAccount) bool {
		return account.GetName() == ref.Name &&
			(ref.Kind == database.UserKind && account.GetUser() != nil || ref.Kind == database.LogicalKind && account.GetDatabase() != nil)
	})
}
