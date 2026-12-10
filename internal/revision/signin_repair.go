// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// SignInRepairEvery is the shortest interval between repair attempts.
const SignInRepairEvery = time.Minute

type signInRepairs struct {
	mu      sync.Mutex
	session time.Time
	scan    bool
	probe   signInRetry
	pending map[resource.Ref]signInRetry
}

type signInRetry struct {
	resource, change string
	revision         int
	delay            time.Duration
	at               time.Time
	accepted         bool
}

var errSignInRepairFinished = errors.New("the recorded sign-in repair already finished")

func (r *signInRetry) wait(now time.Time) {
	r.delay = min(time.Hour, max(SignInRepairEvery, 2*r.delay))
	r.at = now.Add(r.delay)
}

// RestoreRouteSignIns checks a new agent session for missing verifiers.
func (e *Engine) RestoreRouteSignIns(ctx context.Context, server string) error {
	return e.repairSignIns(ctx, server, true)
}

// RetryRouteSignIns retries outstanding work on a connected ingress.
func (e *Engine) RetryRouteSignIns(ctx context.Context, server string) error {
	return e.repairSignIns(ctx, server, false)
}

func (e *Engine) repairSignIns(ctx context.Context, server string, connected bool) error {
	agent, online := e.agents.Agent(server)
	if !online || e.isStopping() {
		return nil
	}
	if capable, ok := agent.(interface{ RestoresRouteSignIn() bool }); ok && !capable.RestoresRouteSignIn() {
		return nil
	}
	if ready, ok := agent.(interface{ Runs(resource.Kind) bool }); ok && !ready.Runs(routeKind) {
		return nil
	}
	state, exists := e.signInRepairs.Load(server)
	if !exists {
		if !connected {
			return nil
		}
		state, _ = e.signInRepairs.LoadOrStore(server, &signInRepairs{pending: make(map[resource.Ref]signInRetry)})
	}
	repairs := state.(*signInRepairs)
	if !repairs.mu.TryLock() {
		return nil // The next tick can see a stream that replaced this one.
	}
	defer repairs.mu.Unlock()
	// Other readiness changes can run the connect hook on the same stream.
	if stream, ok := agent.(interface{ Opened() time.Time }); ok {
		session := stream.Opened()
		if !session.Equal(repairs.session) {
			repairs.session, repairs.scan, repairs.probe = session, true, signInRetry{}
		}
	} else if connected {
		repairs.scan = true
	}
	now := e.now()
	if now.Before(repairs.probe.at) {
		return nil
	}
	if !repairs.scan {
		due := false
		for _, retry := range repairs.pending {
			due = due || !now.Before(retry.at)
		}
		if !due {
			return nil
		}
	}
	items, err := e.signInRepairItems(ctx, server, repairs, now)
	if err == nil && len(items) != 0 {
		names, nameErr := e.serverNames(ctx, []string{server})
		if nameErr == nil {
			err = e.repairMissingSignIns(ctx, agent, repairs, items, names[server])
		} else {
			err = nameErr
		}
	}
	if err != nil {
		repairs.probe.wait(now)
		return err
	}
	if repairs.scan && len(items) == 0 {
		clear(repairs.pending)
	}
	repairs.scan, repairs.probe = false, signInRetry{}
	return nil
}

// signInRepairItems reads all live routes for the connection scan, and only
// the individual candidates due for a retry thereafter.
func (e *Engine) signInRepairItems(ctx context.Context, server string, repairs *signInRepairs, now time.Time) ([]item, error) {
	var items []item
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var refs []resource.Ref
		if repairs.scan {
			rows, err := tx.ListLive(ctx, server)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.Kind == string(routeKind) {
					refs = append(refs, resource.Ref{Kind: routeKind, Scope: row.Scope, Name: row.Name})
				}
			}
		} else {
			for ref, retry := range repairs.pending {
				if !now.Before(retry.at) {
					refs = append(refs, ref)
				}
			}
		}
		for _, ref := range refs {
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return err
			}
			spec, _ := it.current.(*resourcev1.Route)
			if spec.GetAccess().GetSignIn() == nil || !slices.Contains(it.placed, server) || slices.Contains(it.gone, server) {
				delete(repairs.pending, ref)
				continue
			}
			if !repairs.scan {
				live, err := signInRepairLive(ctx, tx, &it, server)
				if err != nil {
					return err
				}
				if !live {
					delete(repairs.pending, ref)
					continue
				}
			}
			it.spec, it.servers, it.signInRepairServer = spec, it.placed, server
			if it.encoded, err = resource.Encode(spec); err != nil {
				return err
			}
			items = append(items, it)
		}
		return nil
	})
	return items, err
}

func signInRepairLive(ctx context.Context, tx *store.Tx, it *item, server string) (bool, error) {
	deployments, err := tx.Deployments(ctx, it.id, it.base)
	return slices.ContainsFunc(deployments, func(d store.Deployment) bool {
		return d.Server == server && d.State == store.DeploymentLive
	}), err
}

func (e *Engine) repairMissingSignIns(ctx context.Context, agent resource.Agent, repairs *signInRepairs, items []item, name string) error {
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
	if repairs.scan {
		// Placements no longer on this ingress have no reason to be retried.
		found := make(map[resource.Ref]bool, len(refs))
		for _, ref := range refs {
			found[ref] = true
		}
		for ref := range repairs.pending {
			if !found[ref] {
				delete(repairs.pending, ref)
			}
		}
	}
	for i := range items {
		it := &items[i]
		have, _ := observed[i].(*resourcev1.Route)
		want, _ := it.spec.(*resourcev1.Route)
		retry := repairs.pending[it.ref]
		if retry.resource != it.id || retry.revision != it.base {
			retry = signInRetry{resource: it.id, revision: it.base}
		}
		missing := ingress.MissingSignInPolicy(want, have)
		if !retry.accepted && !missing {
			delete(repairs.pending, it.ref)
			continue
		}
		if retry.change == "" {
			retry.change, err = e.restoreRouteSignIn(ctx, it, name)
			if err != nil && retry.delay == 0 && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrStale) && !errors.Is(err, ErrPending) {
				e.logger.WarnContext(ctx, "can't restore a route's sign-in policy", "route", it.ref.String(), "server", name, "error", err.Error())
			}
		} else {
			var accepted bool
			accepted, err = e.retryRouteSignIn(ctx, it, agent, retry.change, retry.accepted && !missing)
			retry.accepted = retry.accepted || accepted
			if errors.Is(err, errSignInRepairFinished) {
				retry.change, retry.delay, retry.accepted = "", 0, false
			}
		}
		if err == nil {
			delete(repairs.pending, it.ref)
			continue
		}
		retry.wait(e.now())
		repairs.pending[it.ref] = retry
	}
	return nil
}

func (e *Engine) restoreRouteSignIn(ctx context.Context, it *item, name string) (string, error) {
	c := store.Change{
		ID: id.New(id.Change), Summary: "Restore sign-in for " + it.ref.Name + " on " + name,
		Actor: SystemActor, State: store.ChangePlanned, CreatedAt: e.now(), ProposedVia: ViaAutomatic,
	}
	if !e.enter() {
		return "", stopping(c.ID)
	}
	defer e.exit()
	items := []item{*it}
	e.own(c.ID)
	if err := e.claim(c.ID, "", items, false); err != nil {
		e.letGo(ctx, c.ID)
		return "", err
	}
	r, err := e.commitOwned(ctx, c, nil, items, system, &newChangePlan{})
	if err != nil {
		e.letGo(ctx, c.ID)
		return "", err
	}
	return c.ID, e.run(context.WithoutCancel(ctx), r)
}

// retryRouteSignIn runs the already recorded verifier step. A failed retry
// leaves the first failure visible in Activity. A recovery completes that
// same change.
func (e *Engine) retryRouteSignIn(ctx context.Context, it *item, agent resource.Agent, change string, accepted bool) (bool, error) {
	if !e.enter() {
		return false, stopping(change)
	}
	defer e.exit()
	var c store.Change
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		c, err = tx.GetChange(ctx, change)
		return err
	}); err != nil {
		return false, err
	}
	switch c.State {
	case store.ChangeApplying:
		// The earlier call may have lost its connection. Let Resume settle it.
		if err := e.resumeChanges(ctx, []string{change}, false); err != nil {
			return false, err
		}
		return false, ErrPending
	case store.ChangeFailed:
	default:
		return false, errSignInRepairFinished
	}
	if !e.own(change) {
		return false, ErrBusy
	}
	defer e.letGo(ctx, change)
	items := []item{*it}
	if err := e.claim(change, "", items, false); err != nil {
		return false, err
	}
	if err := e.db.View(ctx, func(tx *store.Tx) error { return e.unmoved(ctx, tx, c, items) }); err != nil {
		return false, err
	}
	read := readPlan(c)
	repair := signInRepairIn(read, it.ref)
	if repair == nil || repair.ID != it.id || repair.Base != it.base || repair.SignInRepairServer != it.signInRepairServer {
		return false, ErrStale
	}
	plan := read.plan
	step := plan.step(it.signInRepairServer, it.ref)
	if step == nil || step.Ingress == nil || step.Ingress.Change != resource.IngressRestoresSignIn {
		return false, errors.New("the recorded sign-in repair has no verifier step")
	}
	if err := e.holdServers(change, plan, false, false); err != nil {
		return false, err
	}
	started := e.now()
	if !accepted {
		call, done := e.calling(ctx)
		defer done()
		call = resource.WithDeploy(call, resource.Deploy{Revision: it.rev, Change: c.ID})
		if err := e.applyStep(call, agent, it.signInRepairServer, *step, it.spec); err != nil {
			return false, err
		}
	}
	progress := newProgress(plan, items)
	p := &progress.Steps[0]
	p.State, p.Message, p.Started, p.Finished = StepDone, stepMessage(StepDone, step, plan.Servers[0].Name), started, e.now()
	if err := e.finishWith(context.WithoutCancel(ctx), c, store.ChangeApplied, "", "change.applied", &progress, nil, nil); err != nil {
		return true, err
	}
	e.track(c.ID, progress)
	e.published(c.ID, store.ChangeApplied)
	return true, nil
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
