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
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

// LossMove identifies the offline source whose removal is deferred until it joins.
type LossMove struct {
	Source, Target, ServiceID string
	SourceName, TargetName    string
	Service                   resource.Ref
	Bound                     uint32
	Since                     time.Time
	Detail                    string
}

func lossMoveIn(p *planRead) *LossMove {
	if p == nil || p.plan == nil {
		return nil
	}
	return p.plan.LossMove
}

// RunFleetLoss checks for eligible losses while the control plane serves.
func (e *Engine) RunFleetLoss(ctx context.Context) {
	started := e.now()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := e.checkFleetLoss(ctx, started); err != nil && ctx.Err() == nil {
				e.logger.WarnContext(ctx, "could not check fleet loss recovery", "error", err)
			}
		}
	}
}

type lossCandidate struct {
	move    LossMove
	edit    Edit
	blocked string
}

func lossAllowed(now, started time.Time, bound uint32, source string, fleet []scheduler.Server, live map[string]Live) bool {
	s, ok := live[source]
	grace := time.Duration(bound) * time.Second
	if !ok || s.Connected || s.LastSeen.IsZero() || now.Sub(started) < grace || now.Sub(s.LastSeen) < grace {
		return false
	}
	var pool string
	for i := range fleet {
		if fleet[i].ID == source {
			pool = fleet[i].Labels["pool"]
			break
		}
	}
	total, lost := 0, 0
	for i := range fleet {
		f := &fleet[i]
		if f.Labels["pool"] == pool {
			total++
			if !live[f.ID].Connected && !live[f.ID].Admitting {
				lost++
			}
		}
	}
	return total > 0 && lost*2 <= total
}

// lossLive distinguishes a returning agent from a server lost to the control
// plane. The scheduler still sees it as offline until admission completes.
func (e *Engine) lossLive() map[string]Live {
	live := maps.Clone(e.liveNow())
	for id, l := range live {
		if !l.Connected {
			_, online := e.agents.Agent(id)
			l.Admitting = online || e.isFleetJoining(id)
			live[id] = l
		}
	}
	return live
}

func (e *Engine) checkFleetLoss(ctx context.Context, started time.Time) error {
	now := e.now()
	live := e.lossLive()
	if len(live) < 2 || now.Sub(started) < minLossBound*time.Second {
		return e.resolveBlockedLossAlerts(ctx, live, nil)
	}
	var sources []string
	for server, l := range live {
		if !l.Connected && !l.LastSeen.IsZero() && now.Sub(l.LastSeen) >= minLossBound*time.Second {
			if _, online := e.agents.Agent(server); !online {
				sources = append(sources, server)
			}
		}
	}
	if len(sources) == 0 {
		return e.resolveBlockedLossAlerts(ctx, live, nil)
	}
	slices.Sort(sources)
	e.warmPlaced(ctx, sources)

	var candidates []lossCandidate
	err := e.db.View(ctx, func(tx *store.Tx) error {
		fleet, err := e.fleetOf(ctx, tx)
		if err != nil {
			return err
		}
		_, pools, err := e.poolLossPolicy(ctx, tx)
		if err != nil {
			return err
		}
		for _, server := range sources {
			pool := ""
			for i := range fleet {
				if fleet[i].ID == server {
					pool = fleet[i].Labels["pool"]
					break
				}
			}
			rows, err := tx.ListPlaced(ctx, server)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.Kind != string(serviceKind) {
					continue
				}
				it, err := e.lossService(ctx, tx, row.ID)
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				svc, _ := it.current.(*spec.Service)
				bound := policyForLoss(svc.GetPlacement(), pool, pools.GetPools())
				if !lossAllowed(now, started, bound, server, fleet, live) || !e.qualifiesForLoss(ctx, tx, it, svc, server, bound) {
					continue
				}
				m := LossMove{Source: server, ServiceID: it.id, Service: it.ref, Bound: bound, Since: live[server].LastSeen}
				it.spec = it.current
				result, err := e.placeAway(ctx, tx, it, []string{server})
				var why *scheduler.Refusal
				source := serverNamesList(fleet, []string{server})
				m.SourceName = source
				switch {
				case errors.As(err, &why):
					m.Detail = fmt.Sprintf("%s is unreachable. %s has one fewer available replica. Add capacity in its placement or reconnect %s. %s", source, it.ref.Name, source, why.Message)
					candidates = append(candidates, lossCandidate{move: m, blocked: why.Message})
				case err != nil:
					return err
				case len(result.Add) == 0 && len(result.Remove) == 1:
					// Its replacement runs already, beside it, as a refused recovery
					// added it first (ADR 0147): only the copy goes.
					m.Detail = fmt.Sprintf("%s was unreachable for at least %s. Its replica of %s comes off it, as a replacement runs elsewhere.",
						source, human.Duration(time.Duration(bound)*time.Second), it.ref.Name)
					candidates = append(candidates, lossCandidate{move: m, edit: Edit{Ref: it.ref, Spec: it.current, Base: it.base, Leaving: []string{server}}})
				case len(result.Add) == 1 && len(result.Remove) == 1:
					m.Target = result.Add[0].Server
					m.TargetName = result.Add[0].Name
					m.Detail = fmt.Sprintf("%s was unreachable for at least %s. %s moved from %s to %s. %s",
						source, human.Duration(time.Duration(bound)*time.Second), it.ref.Name, source, result.Add[0].Name, result.Add[0].Reason)
					candidates = append(candidates, lossCandidate{move: m, edit: Edit{Ref: it.ref, Spec: it.current, Base: it.base, Leaving: []string{server}}})
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := e.resolveBlockedLossAlerts(ctx, live, candidates); err != nil {
		return err
	}
	for i := range candidates {
		c := &candidates[i]
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.blocked != "" {
			if err := e.recordLossAlert(ctx, &c.move, "", false); err != nil {
				return err
			}
			continue
		}
		if _, online := e.agents.Agent(c.move.Source); online {
			continue
		}
		p, err := e.Propose(ctx, Proposal{
			Summary: "Replace lost replica of " + c.move.Service.Name, Actor: system.Actor, Via: system.Via,
			Edits: []Edit{c.edit}, Drains: []string{c.move.Source}, LossMove: &c.move,
			Notes: []Note{{Reason: "lost_replica", Ref: c.move.Service, Names: []string{c.move.SourceName, c.move.TargetName}, Message: c.move.Detail}},
		})
		if err != nil {
			continue
		} // an applying change or a more recent revision won
		if p.FleetOutage.Refused() {
			// The fleet guard refuses the move: the lost server's copy may be what a
			// fleet domain is still served through. Its additive half goes first, the
			// replacement beside the copy, which shrinks nothing; the copy goes in a
			// change of its own once the guard lets it (ADR 0147). A move with no
			// target only takes the copy off: its replacement runs already, so it
			// waits for the guard, and adds nothing again.
			_ = e.Discard(ctx, p.Change, system)
			e.NoteFleetRefusal(ctx, store.Change{ID: p.Change, Summary: p.Summary, Actor: SystemActor}, p.FleetOutage)
			if c.move.Target == "" {
				continue
			}
			if err := e.addReplacement(ctx, c); err != nil {
				e.logger.WarnContext(ctx, "can't add the replacement of a lost replica beside it", slog.String("service", c.move.Service.Name), slog.String("error", err.Error()))
			}
			continue
		}
		err = e.Start(ctx, p.Change, system)
		if err != nil && !errors.Is(err, ErrPending) {
			_ = e.Discard(ctx, p.Change, system)
		}
	}
	return nil
}

// addReplacement runs a lost replica's replacement beside it, on the server the
// scheduler chose, and leaves the lost server's copy placed: the half of a
// recovery that takes nothing away (ADR 0147). A recovery the scheduler then
// plans again finds the replacement there, and only takes the copy off.
func (e *Engine) addReplacement(ctx context.Context, c *lossCandidate) error {
	var servers []string
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		it, err := e.lossService(ctx, tx, c.move.ServiceID)
		if err != nil {
			return err
		}
		if slices.Contains(it.placed, c.move.Target) {
			return nil
		}
		servers = append(slices.Clone(it.placed), c.move.Target)
		slices.Sort(servers)
		return nil
	}); err != nil || servers == nil {
		return err
	}
	ed := c.edit
	ed.Leaving, ed.Servers = nil, servers
	p, err := e.Propose(ctx, Proposal{
		Summary: "Add a replica of " + c.move.Service.Name + " beside its lost one", Actor: system.Actor, Via: system.Via, Edits: []Edit{ed},
		Notes: []Note{{
			Reason: "lost_replica_kept", Ref: c.move.Service, Names: []string{c.move.SourceName, c.move.TargetName},
			Message: fmt.Sprintf("%s's replica of %s stays placed until %s is back or the new one on %s serves its domains.", c.move.SourceName, c.move.Service.Name, c.move.SourceName, c.move.TargetName),
		}},
	})
	if err != nil {
		return err
	}
	if p.FleetOutage.Refused() {
		_ = e.Discard(ctx, p.Change, system)
		return nil
	}
	if err := e.Start(ctx, p.Change, system); err != nil && !errors.Is(err, ErrPending) {
		_ = e.Discard(ctx, p.Change, system)
		return err
	}
	// What makes the extra replica a replacement, for the recovery that takes
	// the copy off: no more than this service's source and target.
	return e.db.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		return trackReplacement(ctx, tx, c.move.ServiceID, lossReplacement{Source: c.move.Source, Target: c.move.Target, Change: p.Change})
	})
}

// lossReplacement is a replacement a refused recovery added beside a lost copy
// (ADR 0147): the server the copy is on, and the one the replacement runs on.
type lossReplacement struct {
	Source, Target, Change string
}

// lossReplacementsSetting keeps the replacements by service, a few at most.
const lossReplacementsSetting = "fleet.loss_replacements"

func readReplacements(ctx context.Context, tx *store.Tx) (map[string]lossReplacement, error) {
	out := map[string]lossReplacement{}
	b, err := tx.GetSetting(ctx, lossReplacementsSetting)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}

func trackedReplacement(ctx context.Context, tx *store.Tx, service string) (lossReplacement, bool) {
	m, err := readReplacements(ctx, tx)
	if err != nil {
		return lossReplacement{}, false
	}
	r, ok := m[service]
	return r, ok
}

// trackReplacement records r for service, and lets go of those whose service
// is gone or back to what it asks for, so the setting stays small.
func trackReplacement(ctx context.Context, tx *store.Tx, service string, r lossReplacement) error {
	m, err := readReplacements(ctx, tx)
	if err != nil {
		return err
	}
	m[service] = r
	for id, was := range m {
		res, err := tx.GetResourceByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) || err == nil && res.Spec == nil {
			delete(m, id)
			continue
		}
		if err != nil {
			return err
		}
		placed, err := tx.Placement(ctx, res.ID, res.Revision)
		if err != nil {
			return err
		}
		if id != service && (!slices.Contains(placed, was.Source) || !slices.Contains(placed, was.Target)) {
			delete(m, id)
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, lossReplacementsSetting, b)
}

func validateLossPlacement(move *LossMove, items []item) error {
	if move == nil {
		return nil
	}
	for i := range items {
		it := &items[i]
		if it.ref == move.Service && !slices.Contains(it.servers, move.Source) && (move.Target == "" || slices.Contains(it.servers, move.Target)) {
			return nil
		}
	}
	return fault.New(ErrPlanChanged, "the scheduler chose a different destination. Check the fleet again")
}

func (e *Engine) checkLossCommit(ctx context.Context, tx *store.Tx, move *LossMove) error {
	if move == nil {
		return nil
	}
	e.lossAdmissionNeeded.Store(true)
	now := e.now()
	live := e.lossLive()
	joining := e.isFleetJoining(move.Source)
	_, online := e.agents.Agent(move.Source)
	fleet, err := e.fleetOf(ctx, tx)
	if err != nil {
		return err
	}
	if joining || online || !live[move.Source].LastSeen.Equal(move.Since) ||
		!lossAllowed(now, now.Add(-time.Duration(move.Bound)*time.Second), move.Bound, move.Source, fleet, live) {
		return fault.New(ErrPlanChanged, "the server or pool changed while reviewing loss recovery")
	}
	it, err := e.lossService(ctx, tx, move.ServiceID)
	if err != nil {
		return err
	}
	_, policy, err := e.poolLossPolicy(ctx, tx)
	if err != nil {
		return err
	}
	s, _ := it.current.(*spec.Service)
	for i := range fleet {
		if fleet[i].ID == move.Source && policyForLoss(s.GetPlacement(), fleet[i].Labels["pool"], policy.GetPools()) == move.Bound {
			return nil
		}
	}
	return fault.New(ErrPlanChanged, "the loss policy changed while reviewing recovery")
}

func (e *Engine) recordLossAlert(ctx context.Context, move *LossMove, change string, moved bool) error {
	return e.db.Update(ctx, func(tx *store.Tx) error {
		open, err := tx.OpenAlerts(ctx)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("%s/%s/%d", move.ServiceID, move.Source, move.Since.UnixMilli())
		title := "No server can replace a lost replica"
		kind := int32(spec.AlertRule_SEVERITY_CRITICAL)
		variant := "fleet_replacement_blocked"
		if moved {
			title = "Lost replica replaced"
			variant = "fleet_replica_replaced"
			kind = int32(spec.AlertRule_SEVERITY_WARNING)
		}
		for i := range open {
			a := &open[i]
			if a.RuleID != store.FleetLossAlertRule || a.Thing != key {
				continue
			}
			if !moved || a.Title == title {
				return nil
			}
			if err := tx.ResolveAlert(ctx, a.ID, e.now(), "replaced", false); err != nil {
				return err
			}
		}
		facts, err := json.Marshal(map[string]string{"variant": variant, "server": move.SourceName, "where": move.TargetName, "change": change})
		if err != nil {
			return err
		}
		a := store.Alert{
			ID: id.New(id.Alert), RuleID: store.FleetLossAlertRule, RuleName: "Fleet loss recovery", Thing: key,
			Condition: int32(spec.AlertRule_CONDITION_SERVER_UNREACHABLE), Severity: kind, ServerID: move.Source,
			SubjectID: move.ServiceID, SubjectName: move.Service.Name, Title: title, Detail: move.Detail, Path: "/apps/" + move.ServiceID, Facts: string(facts), OpenedAt: e.now(),
		}
		if err := tx.OpenAlert(ctx, a); err != nil {
			return err
		}
		if moved {
			return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: e.now(), Actor: SystemActor, Action: "fleet.replica_replaced", Subject: change, Detail: move.Detail, Surface: ViaAutomatic})
		}
		return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: e.now(), Actor: SystemActor, Action: "fleet.replacement_blocked", Subject: move.ServiceID, Detail: move.Detail, Surface: ViaAutomatic})
	})
}

func (e *Engine) qualifiesForLoss(ctx context.Context, tx *store.Tx, it item, svc *spec.Service, server string, bound uint32) bool {
	// One replica more than asked for counts only as the replacement a refused
	// recovery added beside the lost copy, tracked as such, which only takes the
	// copy off now (ADR 0147).
	want := int(svc.GetPlacement().GetReplicas())
	if bound < minLossBound || !slices.Contains(it.placed, server) {
		return false
	}
	if len(it.placed) == want+1 {
		r, ok := trackedReplacement(ctx, tx, it.id)
		if !ok || r.Source != server || !slices.Contains(it.placed, r.Target) {
			return false
		}
	} else if len(it.placed) != want {
		return false
	}
	intent := resource.RunIntent(svc)
	if intent != spec.DesiredRunState_DESIRED_RUN_STATE_UNSPECIFIED && intent != spec.DesiredRunState_DESIRED_RUN_STATE_RUNNING {
		return false
	}
	why, _ := e.stateful(ctx, it.ref, svc, it.placed, false)
	return why == ""
}

func (e *Engine) resolveBlockedLossAlerts(ctx context.Context, live map[string]Live, candidates []lossCandidate) error {
	var recovered []string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		open, err := tx.OpenAlerts(ctx)
		if err != nil {
			return err
		}
		blocked := slices.DeleteFunc(open, func(a store.Alert) bool {
			return a.RuleID != store.FleetLossAlertRule || a.Title != "No server can replace a lost replica"
		})
		if len(blocked) == 0 {
			return nil
		}
		fleet, err := e.fleetOf(ctx, tx)
		if err != nil {
			return err
		}
		_, pools, err := e.poolLossPolicy(ctx, tx)
		if err != nil {
			return err
		}
		for i := range blocked {
			a := &blocked[i]
			source := slices.IndexFunc(fleet, func(s scheduler.Server) bool { return s.ID == a.ServerID })
			if len(fleet) < 2 || source < 0 || live[a.ServerID].Connected || slices.ContainsFunc(candidates, func(c lossCandidate) bool {
				return c.move.Source == a.ServerID && c.move.ServiceID == a.SubjectID && c.blocked == ""
			}) {
				recovered = append(recovered, a.ID)
				continue
			}
			it, err := e.lossService(ctx, tx, a.SubjectID)
			if errors.Is(err, store.ErrNotFound) {
				recovered = append(recovered, a.ID)
				continue
			}
			if err != nil {
				return err
			}
			svc, _ := it.current.(*spec.Service)
			bound := policyForLoss(svc.GetPlacement(), fleet[source].Labels["pool"], pools.GetPools())
			if !e.qualifiesForLoss(ctx, tx, it, svc, a.ServerID, bound) {
				recovered = append(recovered, a.ID)
			}
		}
		return nil
	})
	if err != nil || len(recovered) == 0 {
		return err
	}
	return e.db.Update(ctx, func(tx *store.Tx) error {
		for _, id := range recovered {
			if err := tx.ResolveAlert(ctx, id, e.now(), "recovered", false); err != nil {
				return err
			}
		}
		return nil
	})
}

func (e *Engine) isFleetJoining(server string) bool {
	e.fleetJoiningMu.Lock()
	defer e.fleetJoiningMu.Unlock()
	return e.fleetJoining[server] > 0
}

// BeginFleetAdmission checks whether a stream needs stale cleanup. Until its
// release runs, the stream counts as returning for a loss commit's final check.
func (e *Engine) BeginFleetAdmission(ctx context.Context, server string) (bool, func(), error) {
	e.fleetJoiningMu.Lock()
	if e.fleetJoining == nil {
		e.fleetJoining = make(map[string]int)
	}
	e.fleetJoining[server]++
	e.fleetJoiningMu.Unlock()
	release := func() {
		e.fleetJoiningMu.Lock()
		defer e.fleetJoiningMu.Unlock()
		e.fleetJoining[server]--
		if e.fleetJoining[server] == 0 {
			delete(e.fleetJoining, server)
		}
	}
	var pending bool
	var err error
	if !e.lossAdmissionChecked.Load() || e.lossAdmissionNeeded.Load() {
		e.mu.Lock()
		var pendingByServer map[string][]string
		pendingByServer, err = e.readFleetAdmissions(ctx)
		if err == nil {
			e.lossAdmissionNeeded.Store(len(pendingByServer) != 0)
			e.lossAdmissionChecked.Store(true)
			pending = len(pendingByServer[server]) != 0
		}
		e.mu.Unlock()
	}
	if err != nil {
		release()
		return false, nil, err
	}
	return pending, release, nil
}

// PendingFleetAdmissions restores ingress holds before agents and keepers start.
func (e *Engine) PendingFleetAdmissions(ctx context.Context) (map[string]bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	pending, err := e.readFleetAdmissions(ctx)
	if err == nil {
		e.lossAdmissionNeeded.Store(len(pending) != 0)
		e.lossAdmissionChecked.Store(true)
	}
	sources := make(map[string]bool, len(pending))
	for server := range pending {
		sources[server] = true
	}
	return sources, err
}

func (e *Engine) readFleetAdmissions(ctx context.Context) (map[string][]string, error) {
	sources := make(map[string][]string)
	err := e.db.View(ctx, func(tx *store.Tx) error {
		ids, err := tx.ChangesIn(ctx, store.ChangeApplying)
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err := tx.GetChanges(ctx, ids)
		if err != nil {
			return err
		}
		for _, change := range ids {
			if m := lossMoveIn(readPlan(rows[change])); m != nil {
				sources[m.Source] = append(sources[m.Source], change)
			}
		}
		return nil
	})
	return sources, err
}

// AdmitFleetServer waits for the stale deletion to be recorded before the
// stream is published as connected. Its agent can already receive engine calls.
func (e *Engine) AdmitFleetServer(ctx context.Context, server string) error {
	pending, err := e.readFleetAdmissions(ctx)
	for delay := 2 * time.Second; err == nil && len(pending[server]) != 0; delay = min(2*delay, time.Minute) {
		if !e.enter() {
			return ErrInterrupted
		}
		resumeErr := e.resumeChanges(ctx, pending[server], false)
		e.exit()
		if resumeErr != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "can't remove stale fleet replicas yet", "server", server, "error", resumeErr)
		}
		pending, err = e.readFleetAdmissions(ctx)
		if err != nil || len(pending[server]) == 0 {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}
