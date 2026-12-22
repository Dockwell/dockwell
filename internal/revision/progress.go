// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"

	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/store"
)

// StepState is how a step of an applying change is going.
type StepState int

// Step states.
const (
	StepQueued  StepState = iota + 1 // waiting for the steps before it
	StepRunning                      // running now
	StepDone                         // done, and verified
	StepFailed                       // failed; the message says why
	StepSkipped                      // not run, because a step before it failed
	StepWaiting                      // waiting for its server to reconnect
)

var stepStateNames = [...]string{"", "queued", "running", "done", "failed", "skipped", "waiting"}

func (s StepState) String() string {
	if s > 0 && int(s) < len(stepStateNames) {
		return stepStateNames[s]
	}
	return fmt.Sprintf("state(%d)", int(s))
}

// Final reports a state a step doesn't leave in this run.
func (s StepState) Final() bool { return s == StepDone || s == StepFailed || s == StepSkipped }

// StepProgress is one step of an applying change and how it is going.
type StepProgress struct {
	SSHKeys             *dockwellv1.SshKeyProgress        `json:"ssh_keys,omitempty"`
	DockerUpgrade       *dockwellv1.DockerUpgradeProgress `json:"docker_upgrade,omitempty"`
	DockerImageReceipts []*dockwellv1.DockerImageReceipt  `json:"docker_image_receipts,omitempty"`
	DockerReceipts      []*dockwellv1.DockerReceipt       `json:"docker_receipts,omitempty"`
	Server              string                            `json:"server"`
	ResourceID          string                            `json:"resource_id"`
	// Provider tells a route's steps at Cloudflare apart from its own step on its
	// server, which has none (ADR 0104).
	Provider string          `json:"provider,omitempty"`
	Ref      resource.Ref    `json:"ref"`
	Action   resource.Action `json:"action"`
	State    StepState       `json:"state"`
	// Message says what is happening, for people, or why the step failed,
	// in plain words.
	Message string `json:"message,omitempty"`
	// Activity is what the step's driver last said it is doing, while it
	// runs.
	Activity string `json:"activity,omitempty"`
	// Phase is the phase of an update the step last reached while it runs, as
	// its driver said, and Done and Total how much of a pull is done, in bytes,
	// while that's pulling (ADR 0080).
	Phase resource.Phase `json:"phase,omitempty"`
	Done  int64          `json:"done_bytes,omitempty"`
	Total int64          `json:"total_bytes,omitempty"`
	// Detail is what a server said when the step failed, when Message puts
	// that in plain words.
	Detail string `json:"detail,omitempty"`
	// Reason says what a failure comes down to, when the driver knows.
	Reason         string `json:"reason,omitempty"`
	DNSMoveProblem string `json:"dns_move_problem,omitempty"`
	// Lost is true when the server went away during the step, so nothing can
	// say whether it ran until the server is back.
	Lost bool `json:"lost,omitempty"`
	// Confirm is what the step waits for, while a change to who reaches its
	// server waits for the person who applied it to confirm they still can.
	// It belongs to the run that waits, so it isn't stored: a control plane
	// that starts again can't confirm it, and the server's timer puts back its
	// firewall.
	Confirm *resource.AccessWait `json:"-"`
	// Note is what the step found that changed what it did, such as a pull that
	// found nothing newer.
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	// Wave is the wave its server is in, from 1, for a change that rolls out over
	// several servers; 0 otherwise (ADR 0094).
	Wave int `json:"wave,omitempty"`
	// Did is what the step did in the end, once it's done: Action says what was
	// planned, and a pull finds out as it goes. Nil until then, for a step that
	// failed, and for one a run that stopped partway had done already.
	Did *resource.Action `json:"did,omitempty"`
	// FirstStartRetries records bounded automatic retries after a container's
	// first start hit a transient startup failure (such as MongoDB exit 48).
	FirstStartRetries []resource.FirstStartRetry `json:"first_start_retries,omitempty"`

	slowLog *slowStepLog
}

// The live step and its in-memory snapshots share this state under pmu.
// It isn't part of the change's recorded progress.
type slowStepLog struct {
	timer  *time.Timer
	logged bool
}

// Progress is how each step of an applying change is going: the plan's
// steps, server by server, each in the order it runs there.
type Progress struct {
	AcceptedFleetOutage     bool                                `json:"accepted_fleet_outage,omitempty"`
	RemainingStepsSettled   bool                                `json:"remaining_steps_settled,omitempty"`
	RemainingStepsAppliedBy string                              `json:"remaining_steps_applied_by,omitempty"`
	FleetCacheCutover       bool                                `json:"fleet_cache_cutover,omitempty"`
	Steps                   []StepProgress                      `json:"steps"`
	FleetTransfers          map[string][]resource.BuildTransfer `json:"fleet_transfers,omitempty"`
}

func (p *Progress) clone() Progress {
	out := *p
	out.Steps = slices.Clone(p.Steps)
	for i := range out.Steps {
		if len(out.Steps[i].FirstStartRetries) > 0 {
			out.Steps[i].FirstStartRetries = slices.Clone(out.Steps[i].FirstStartRetries)
		}
	}
	if p.FleetTransfers != nil {
		out.FleetTransfers = make(map[string][]resource.BuildTransfer, len(p.FleetTransfers))
		for id, transfers := range p.FleetTransfers {
			out.FleetTransfers[id] = slices.Clone(transfers)
		}
	}
	return out
}

// index finds a resource's own step on a server, or -1.
func (p *Progress) index(server, resourceID string) int { return p.indexOf(server, resourceID, "") }

// indexOf finds a step by its server, resource, and, for a step at Cloudflare, its
// key; or -1.
func (p *Progress) indexOf(server, resourceID, provider string) int {
	return slices.IndexFunc(p.Steps, func(s StepProgress) bool {
		return s.Server == server && s.ResourceID == resourceID && s.Provider == provider
	})
}

// ended says the record has a resource's step on a server as having ended.
func (p *Progress) ended(server, resourceID string) bool {
	i := p.index(server, resourceID)
	return i >= 0 && p.Steps[i].State.Final()
}

func (p *Progress) stepSucceeded(server, resourceID string) bool {
	i := p.index(server, resourceID)
	return i >= 0 && p.Steps[i].State == StepDone
}

// Update is one event of a watched change: a step moved on, or the change
// did.
type Update struct {
	// Change is the change's ID.
	Change string
	// State is the change's state, when it moved on; empty for a step.
	State string
	// Progress is the change's progress when its state moved on, if it
	// runs here. Reading the change later may find it further on.
	Progress *Progress
	// Index is where Step is in the change's progress.
	Index int
	Step  *StepProgress
}

// watcherBuffer is how far a watcher may fall behind before it is
// dropped; it watches again and gets a fresh snapshot.
const watcherBuffer = 256

// Watch follows a change: it returns a channel of updates from now on,
// which closes when ctx is done, or when the watcher falls too far behind
// and should watch again. Read the change after calling Watch, and apply
// each update to it, so nothing is missed between the two.
func (e *Engine) Watch(ctx context.Context, changeID string) <-chan Update {
	ch := make(chan Update, watcherBuffer)
	dropped := make(chan struct{})
	e.pmu.Lock()
	if e.watchers[changeID] == nil {
		e.watchers[changeID] = map[chan Update]chan struct{}{}
	}
	e.watchers[changeID][ch] = dropped
	e.pmu.Unlock()
	go func() {
		// A watcher dropped for falling behind watches again with the same
		// ctx, so this ends then too, rather than waiting for ctx.
		select {
		case <-ctx.Done():
		case <-dropped:
			return
		}
		e.pmu.Lock()
		defer e.pmu.Unlock()
		e.dropWatcherLocked(changeID, ch)
	}()
	return ch
}

// everyChange is the key watchers of every change are filed under, which
// no change's ID can be.
const everyChange = "*"

// WatchAll follows every change, as Watch follows one: each update names
// its change. Read what it is about after calling WatchAll.
func (e *Engine) WatchAll(ctx context.Context) <-chan Update {
	return e.Watch(ctx, everyChange)
}

func (e *Engine) dropWatcherLocked(changeID string, ch chan Update) {
	ws := e.watchers[changeID]
	dropped, ok := ws[ch]
	if !ok {
		return
	}
	delete(ws, ch)
	close(ch)
	close(dropped)
	if len(ws) == 0 {
		delete(e.watchers, changeID)
	}
}

func (e *Engine) publishLocked(changeID string, u Update) {
	u.Change = changeID
	for _, key := range [...]string{changeID, everyChange} {
		for ch := range e.watchers[key] {
			select {
			case ch <- u:
			default:
				// Too far behind: drop it, and it watches again from a snapshot.
				e.dropWatcherLocked(key, ch)
			}
		}
	}
}

// published tells a change's watchers its state moved on.
func (e *Engine) published(changeID, state string) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	u := Update{State: state}
	if p, ok := e.live[changeID]; ok {
		c := p.clone()
		u.Progress = &c
	}
	e.publishLocked(changeID, u)
}

// track starts tracking the progress of a change that runs in this
// process, from its progress so far.
func (e *Engine) track(changeID string, p Progress) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.live[changeID] = &p
}

// own holds a change in this process, and reports false if it was held
// already.
func (e *Engine) own(changeID string) bool {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	if e.owned[changeID] {
		return false
	}
	e.owned[changeID] = true
	return true
}

// ownOrResumeLater is own for Resume: a change held already is running
// here, or being resumed, so Resume runs again once that change lets go,
// in case it ends waiting for a server that is back by then.
func (e *Engine) ownOrResumeLater(changeID string) bool {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	if e.owned[changeID] {
		e.waiters[changeID] = true
		return false
	}
	e.owned[changeID] = true
	return true
}

// claim claims the items' resources for a change held here, unless another
// change holds one. A rollback takes over the claims of the change it
// rolls back. With resumeLater, a refusal asks for Resume once the change
// holding the resource lets go.
func (e *Engine) claim(changeID, takesOver string, items []item, resumeLater bool) error {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	for i := range items {
		if other, ok := e.busy[items[i].id]; ok && other != changeID && other != takesOver {
			if resumeLater {
				e.waiters[other] = true
			}
			return busyChange(other, "another change is applying %s now, so this one can't start yet. Apply it again once that one ends (%s)", items[i].ref.Name, other)
		}
	}
	for i := range items {
		e.busy[items[i].id] = changeID
	}
	return nil
}

// holdServers notes the servers a change runs steps on, and refuses it while an
// install restarts Docker on one of them, or, for such an install, while another
// change runs steps on its server: Docker restarting under a deploy fails both
// (ADR 0064, Holds). Rollbacks and resumed changes keep their existing
// restart rules. Cleanup holds the server against every other change so
// its desired dependencies stay valid while the agent removes artifacts.
func (e *Engine) holdServers(changeID string, plan *Plan, rollback, resuming bool) error {
	servers := serversOf(plan)
	for i := range plan.FleetBuilds {
		b := &plan.FleetBuilds[i]
		if b.Server != "" && !slices.Contains(servers, b.Server) {
			servers = append(servers, b.Server)
		}
		for _, holder := range b.Holders {
			if !slices.Contains(servers, holder.Server) {
				servers = append(servers, holder.Server)
			}
		}
	}
	// Two changes on different servers can still share the same replica
	// set, database pair or ingress. Serialize their admission too.
	for _, rule := range plan.WaveConstraints {
		for _, peer := range rule.Servers {
			if !slices.Contains(servers, peer) {
				servers = append(servers, peer)
			}
		}
	}
	var docker, cleanup []string
	for i := range plan.Resources {
		if plan.Resources[i].DockerMaintenance != nil || plan.Resources[i].DockerUpgrade != nil {
			cleanup = append(cleanup, plan.Resources[i].Ref.Scope)
		}
		// A reboot takes down everything on its server, as Docker restarting does.
		// So does restarting Docker as a system service (ADR 0082).
		if in := plan.Resources[i].Install; in != nil && in.DockerRestarts || plan.Resources[i].Reboot != nil ||
			plan.Resources[i].Unit != nil && (plan.Resources[i].Unit.StopsDocker() || plan.Resources[i].Unit.ReplacesRules()) {
			docker = append(docker, plan.Resources[i].Ref.Scope)
		}
	}
	e.pmu.Lock()
	defer e.pmu.Unlock()
	if e.on == nil {
		e.on, e.dockerFor, e.cleanupFor = map[string][]string{}, map[string]string{}, map[string]string{}
	}
	name := func(server string) string {
		for _, s := range plan.Servers {
			if s.Server == server {
				return cmp.Or(s.Name, server)
			}
		}
		for i := range plan.FleetBuilds {
			b := &plan.FleetBuilds[i]
			if b.Server == server {
				return b.Name
			}
		}
		return server
	}
	for _, s := range servers {
		if other := e.cleanupFor[s]; other != "" && other != changeID {
			if resuming {
				e.waiters[other] = true
			}
			return busyChange(other, "Docker maintenance is applying on %s. Apply this change again once it ends", name(s))
		}
	}
	for _, s := range cleanup {
		for other, theirs := range e.on {
			if other != changeID && slices.Contains(theirs, s) {
				if resuming {
					e.waiters[other] = true
				}
				return busyChange(other, "%s is applying on %s. Apply Docker maintenance again once it ends", other, name(s))
			}
		}
	}
	// A versioned rollout may be resuming at a gate, before its first
	// disruptive step. Reacquire the same exclusion it had at admission.
	guard := !resuming || plan.WaveRules != 0
	if !rollback && guard {
		for _, s := range servers {
			if other, ok := e.dockerFor[s]; ok && other != changeID {
				if resuming {
					e.waiters[other] = true
				}
				return busyChange(other, "%s installs updates on %s now and restarts Docker there, so this change can't run there yet. Apply it again once that one ends", other, name(s))
			}
		}
		for _, s := range docker {
			for other, theirs := range e.on {
				if other != changeID && slices.Contains(theirs, s) {
					if resuming {
						e.waiters[other] = true
					}
					return busyChange(other, "%s is applying on %s now, and this install restarts Docker there, which would stop it. Apply it again once that one ends", other, name(s))
				}
			}
		}
	}
	e.on[changeID] = servers
	if guard {
		for _, s := range docker {
			e.dockerFor[s] = changeID
		}
	}
	for _, s := range cleanup {
		e.cleanupFor[s] = changeID
	}
	return nil
}

// letGo ends a change's hold here: it isn't owned any more, its progress
// isn't live, and its resources are free. If Resume skipped something
// because this change held it, Resume runs again now, in the background:
// what it waited for is free. Only the change Resume waited on wakes it,
// so a change that lets go having done nothing, such as one waiting for a
// server that is away, never wakes Resume for another.
func (e *Engine) letGo(ctx context.Context, changeID string) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	delete(e.owned, changeID)
	if p := e.live[changeID]; p != nil {
		for i := range p.Steps {
			if slow := p.Steps[i].slowLog; slow != nil && slow.timer != nil {
				slow.timer.Stop()
				slow.timer = nil
			}
		}
	}
	delete(e.live, changeID)
	delete(e.on, changeID)
	for s, c := range e.dockerFor {
		if c == changeID {
			delete(e.dockerFor, s)
		}
	}
	for server, change := range e.cleanupFor {
		if change == changeID {
			delete(e.cleanupFor, server)
		}
	}
	for id, c := range e.busy {
		if c == changeID {
			delete(e.busy, id)
		}
	}
	if !e.waiters[changeID] {
		return
	}
	delete(e.waiters, changeID)
	if e.waking {
		e.rerun = true
		return
	}
	if !e.enter() {
		return // stopping: the next start resumes
	}
	e.waking = true
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer e.exit()
		for {
			if err := e.resume(ctx); err != nil {
				e.logger.WarnContext(ctx, "can't finish a change left applying yet; Dockwell tries again when a server reconnects",
					slog.String("error", err.Error()))
			}
			e.pmu.Lock()
			again := e.rerun
			e.rerun, e.waking = false, again
			e.pmu.Unlock()
			if !again {
				return
			}
		}
	}()
}

// resumeAfter asks for Resume once a change held here lets go.
func (e *Engine) resumeAfter(changeID string) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.waiters[changeID] = true
}

// progress returns the live progress of a change running in this process,
// or nil.
func (e *Engine) progress(changeID string) *Progress {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	p, ok := e.live[changeID]
	if !ok {
		return nil
	}
	c := p.clone()
	return &c
}

// step moves one step on in a change's live progress. It returns the
// progress as it now stands, to record, and the update to tell the
// change's watchers with announce once it is on record; nil for both if
// the change or the step isn't tracked.
func (e *Engine) step(changeID string, i int, state StepState, message string) (*Progress, *Update) {
	e.pmu.Lock()
	var slow *StepProgress
	var elapsed time.Duration
	defer func() {
		e.pmu.Unlock()
		if slow != nil {
			e.logSlowApplyStep(changeID, i, *slow, elapsed)
		}
	}()
	p, ok := e.live[changeID]
	if !ok || i < 0 || i >= len(p.Steps) {
		return nil, nil
	}
	s := &p.Steps[i]
	now := e.now()
	if log := s.slowLog; log != nil && log.timer != nil {
		log.timer.Stop()
		log.timer = nil
		if elapsed = now.Sub(s.Started); !log.logged && elapsed >= slowApplyStep {
			log.logged = true
			before := *s
			slow = &before
		}
	}
	switch {
	case state == StepRunning:
		s.Started, s.Finished = now, time.Time{}
		if e.logger != nil {
			if s.slowLog == nil {
				s.slowLog = &slowStepLog{}
			}
			if !s.slowLog.logged {
				s.slowLog.timer = time.AfterFunc(slowApplyStep, func() { e.runningSlowApplyStep(changeID, i, now) })
			}
		}
	case state.Final():
		s.Finished = now
	}
	s.State, s.Message, s.Activity, s.Detail = state, message, "", ""
	s.Phase, s.Done, s.Total = resource.PhaseNone, 0, 0
	// What a step waited for is over once it runs again or ends.
	s.Confirm = nil
	step := *s
	c := p.clone()
	return &c, &Update{Index: i, Step: &step}
}

const slowApplyStep = 30 * time.Second

func (e *Engine) runningSlowApplyStep(changeID string, i int, started time.Time) {
	e.pmu.Lock()
	p := e.live[changeID]
	if p == nil || i >= len(p.Steps) {
		e.pmu.Unlock()
		return
	}
	s := &p.Steps[i]
	log := s.slowLog
	if log == nil || log.timer == nil || log.logged || s.Started != started {
		e.pmu.Unlock()
		return
	}
	log.logged, log.timer = true, nil
	step := *s
	e.pmu.Unlock()
	e.logSlowApplyStep(changeID, i, step, e.now().Sub(started))
}

func (e *Engine) logSlowApplyStep(changeID string, i int, s StepProgress, elapsed time.Duration) {
	e.logger.Info("an apply step is slow", "change", changeID, "step", i+1, "server", s.Server,
		"resource", s.Ref.String(), "action", s.Action.String(), "phase", dockwellv1.StepPhase(s.Phase).String(), "elapsed", elapsed.Round(time.Second))
}

// finished ends a step that ran, saying what it did in the end.
func (e *Engine) finished(changeID string, i int, said string, did resource.Action) (*Progress, *Update) {
	p, u := e.step(changeID, i, StepDone, said)
	if p == nil {
		return nil, nil
	}
	e.pmu.Lock()
	defer e.pmu.Unlock()
	if live, ok := e.live[changeID]; ok {
		live.Steps[i].Did = &did
	}
	p.Steps[i].Did, u.Step.Did = &did, &did
	return p, u
}

// failed is step for a step that failed, with what a person reads about it,
// what the server said, and what it comes down to.
func (e *Engine) failed(changeID string, i int, err error) (*Progress, *Update) {
	plain, detail := resource.Explain(err)
	reason, lost := resource.ReasonOf(err), errors.Is(err, resource.ErrLost)
	var problem string
	if refused, ok := errors.AsType[*DNSMoveRefusal](err); ok {
		if data, err := json.Marshal(refused.Problem); err == nil {
			problem, reason = string(data), ReasonDNSMoveRefused
		}
	}
	p, u := e.step(changeID, i, StepFailed, plain)
	if p == nil {
		return nil, nil
	}
	say := func(s *StepProgress) { s.Detail, s.Reason, s.Lost, s.DNSMoveProblem = detail, reason, lost, problem }
	e.pmu.Lock()
	defer e.pmu.Unlock()
	if live, ok := e.live[changeID]; ok && i < len(live.Steps) {
		say(&live.Steps[i])
	}
	say(&p.Steps[i])
	say(u.Step)
	return p, u
}

// progressed updates what a step that is running says, as its driver says
// how it is going, such as how much of an image it has pulled, and tells
// the change's watchers. It isn't recorded: the step's end is. A word that
// comes once the step is no longer running is dropped.
//
// A phase stays until the next one, as a step says more than its phases do, such
// as that it drains the old container once the new one is healthy: the phase it
// reached is still the last a person follows.
func (e *Engine) progressed(changeID string, i int, r resource.Activity) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	p, ok := e.live[changeID]
	if !ok || i < 0 || i >= len(p.Steps) || p.Steps[i].State != StepRunning {
		return
	}
	s := &p.Steps[i]
	s.Message, s.Activity = r.Message, r.Message
	if r.Phase != resource.PhaseNone {
		s.Phase = r.Phase
	}
	if r.Phase == resource.PhasePulling {
		s.Done, s.Total = r.Done, r.Total
	} else if r.Phase != resource.PhaseNone {
		s.Done, s.Total = 0, 0
	}
	step := p.Steps[i]
	e.publishLocked(changeID, Update{Index: i, Step: &step})
}

// awaits records what a running step waits for: its server's confirmation of a
// change to who reaches it, until a deadline.
func (e *Engine) awaits(changeID string, i int, w resource.AccessWait) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	p, ok := e.live[changeID]
	if !ok || i < 0 || i >= len(p.Steps) || p.Steps[i].State != StepRunning {
		return
	}
	p.Steps[i].Confirm = &w
	step := p.Steps[i]
	e.publishLocked(changeID, Update{Index: i, Step: &step})
}

// firstStartRetry records a bounded first-start recovery attempt on a running
// step so watchers see it immediately and reports whether it was newly added.
func (e *Engine) firstStartRetry(changeID string, index int, r resource.FirstStartRetry) bool {
	if r.Attempt <= 0 {
		return false
	}
	e.pmu.Lock()
	defer e.pmu.Unlock()
	p, ok := e.live[changeID]
	if !ok || index < 0 || index >= len(p.Steps) || p.Steps[index].State != StepRunning {
		return false
	}
	s := &p.Steps[index]
	if len(s.FirstStartRetries) >= container.MongoFirstStartRetries {
		return false
	}
	if slices.ContainsFunc(s.FirstStartRetries, func(existing resource.FirstStartRetry) bool {
		return existing.Attempt == r.Attempt
	}) {
		return false
	}
	saved := make([]resource.FirstStartRetry, len(s.FirstStartRetries)+1)
	copy(saved, s.FirstStartRetries)
	saved[len(s.FirstStartRetries)] = r
	s.FirstStartRetries = saved
	step := *s
	e.publishLocked(changeID, Update{Index: index, Step: &step})
	return true
}

// Awaiting is what a change waits for on a server, if it waits there for its
// confirmation now. Only a running step waits: step clears what one waited for
// as it moves on.
func (e *Engine) Awaiting(changeID, server string) *resource.AccessWait {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	p, ok := e.live[changeID]
	if !ok {
		return nil
	}
	for i := range p.Steps {
		if s := &p.Steps[i]; s.Confirm != nil && s.Server == server {
			w := *s.Confirm
			return &w
		}
	}
	return nil
}

// announce tells a change's watchers that a step moved on; nil tells them
// nothing.
func (e *Engine) announce(changeID string, u *Update) {
	if u == nil {
		return
	}
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.publishLocked(changeID, *u)
}

// newProgress lists a plan's steps, all queued.
func newProgress(plan *Plan, items []item) Progress {
	ids := map[resource.Ref]string{}
	for i := range items {
		ids[items[i].ref] = items[i].id
	}
	var p Progress
	for i := range plan.FleetBuilds {
		b := &plan.FleetBuilds[i]
		if len(b.Targets) == 0 {
			continue
		}
		if p.FleetTransfers == nil {
			p.FleetTransfers = make(map[string][]resource.BuildTransfer)
		}
		for _, target := range b.Targets {
			id := ids[b.Ref]
			p.FleetTransfers[id] = append(p.FleetTransfers[id], resource.BuildTransfer{Server: target.Server, Name: target.Name, State: "queued"})
		}
	}
	for i := range plan.Servers {
		sp := &plan.Servers[i]
		for j := range sp.Steps {
			st := &sp.Steps[j]
			p.Steps = append(p.Steps, StepProgress{
				Server: sp.Server, ResourceID: ids[st.Ref], Provider: st.Provider.Key(), Ref: st.Ref, Action: st.Action, State: StepQueued,
				Message: stepMessage(StepQueued, st, sp.Name), Wave: plan.Waves.waveOf(sp.Server),
			})
		}
	}
	return p
}

// resumed carries a change's recorded progress over to a fresh plan of
// what remains: each step still to do is queued again, a step that is no
// longer needed is done, and a step the first plan didn't have is added.
func resumed(before Progress, plan *Plan, items []item, now time.Time) Progress {
	p := before.clone()
	fresh := newProgress(plan, items)
	todo := map[int]bool{}
	for j := range fresh.Steps {
		st := &fresh.Steps[j]
		i := p.indexOf(st.Server, st.ResourceID, st.Provider)
		if i < 0 {
			p.Steps = append(p.Steps, *st)
			i = len(p.Steps) - 1
		} else {
			was := p.Steps[i]
			p.Steps[i] = *st
			if len(was.FirstStartRetries) > 0 {
				p.Steps[i].FirstStartRetries = slices.Clone(was.FirstStartRetries)
			}
			// A reboot's step waiting for its server keeps when it started and what it
			// says, so its time is the reboot's once the server is back. So does an
			// agent's upgrade.
			if was.State == StepWaiting && !was.Started.IsZero() && reboots(items, st.ResourceID) {
				p.Steps[i].State, p.Steps[i].Message, p.Steps[i].Started = was.State, was.Message, was.Started
			}
		}
		todo[i] = true
	}
	for i := range p.Steps {
		s := &p.Steps[i]
		if !todo[i] && !s.State.Final() {
			s.State, s.Message = StepDone, alreadyHasIt
			// It ended as the run that found it done began: a wave's end, which the
			// pause after it counts from, is its steps' (ADR 0094).
			if s.Finished.IsZero() {
				s.Finished = now
			}
			// An agent's upgrade is done once its agent runs the version asked.
			if j := slices.IndexFunc(items, func(it item) bool { return it.id == s.ResourceID && it.upgrade != nil }); j >= 0 {
				s.Message = fmt.Sprintf("The agent runs %s now", items[j].upgrade.Version)
			}
		}
	}
	return p
}

// reboots reports the item with this ID asks its server's host to reboot, or to
// upgrade its agent: a step that waits for the server to connect again.
func reboots(items []item, id string) bool {
	return slices.ContainsFunc(items, func(it item) bool { return it.id == id && it.waitsForServer() })
}

// alreadyHasIt ends a step that found the server as it was to leave it.
const alreadyHasIt = "The server already has it"

// neverBegan reports a step on a server that the record says no run started: it
// waited for its server, which is written down as it happens, and has no start. That's
// the only thing that can say so. A step's start stays in memory until something
// records the step, so one that reads as queued after a crash may have got anywhere,
// and nobody can say.
func (p Progress) neverBegan(server string, ref resource.Ref) bool {
	return slices.ContainsFunc(p.Steps, func(s StepProgress) bool {
		return s.Server == server && s.Ref == ref && s.State == StepWaiting && s.Started.IsZero()
	})
}

// verbs words each action for a step's messages: to do, doing, done.
var verbs = map[resource.Action][3]string{
	resource.ActionCreate:  {"create", "Creating", "Created"},
	resource.ActionUpdate:  {"update", "Updating", "Updated"},
	resource.ActionReplace: {"replace", "Replacing", "Replaced"},
	resource.ActionDelete:  {"delete", "Deleting", "Deleted"},
}

// message says what a step is doing, for people, such as "Replacing
// service web on hz-1".
func message(state StepState, action resource.Action, ref resource.Ref, server string) string {
	v, ok := verbs[action]
	if !ok {
		v = [3]string{"check", "Checking", "Checked"}
	}
	what := fmt.Sprintf("%s %s on %s", ref.Kind, ref.Name, server)
	switch state {
	case StepQueued:
		return "Waiting to " + v[0] + " " + what
	case StepRunning:
		return v[1] + " " + what
	case StepDone:
		return v[2] + " " + what
	case StepSkipped:
		return "Not run, because a step before it failed"
	case StepWaiting:
		return "Waiting for " + server + " to reconnect"
	case StepFailed:
		// A failed step's message is its error.
	}
	return ""
}

// networkMoveWords are a network move's step's words (#1060), or none for a state
// that has the usual ones.
func networkMoveWords(state StepState, move *dockwellv1.DockerNetworkMove, server string) string {
	what := "network " + move.GetName() + " on " + server
	verbs := [3]string{"Waiting to move", "Moving", "Moved"}
	tail := " out of the fleet range"
	if move.GetRemove() {
		verbs, tail = [3]string{"Waiting to remove", "Removing", "Removed"}, ""
	}
	switch state {
	case StepQueued:
		return verbs[0] + " " + what + tail
	case StepRunning:
		return verbs[1] + " " + what + tail
	case StepDone:
		return verbs[2] + " " + what + tail
	case StepFailed, StepSkipped, StepWaiting:
	}
	return ""
}

// stepMessage is message for a step, in its own words where it restarts a
// resource, rather than replacing it for a new spec.
func stepMessage(state StepState, st *resource.Step, server string) string {
	if st.Toolbox != nil {
		switch state {
		case StepQueued:
			return "Waiting to change host settings on " + server
		case StepRunning:
			return "Applying the host toolbox plan on " + server
		case StepDone:
			return "Applied the host toolbox plan on " + server
		case StepFailed, StepSkipped, StepWaiting:
		}
	}
	if image := st.DockerMaintenance.GetImageAction(); image != nil {
		verb := "Pull image"
		if image.GetTag() != nil {
			verb = "Set image tag"
		} else if image.GetBuild() != nil {
			verb = "Build image"
		}
		if state == StepQueued || state == StepRunning || state == StepDone {
			return fmt.Sprintf("%s on %s", verb, server)
		}
		return message(state, st.Action, st.Ref, server)
	}
	if move := st.DockerMaintenance.GetNetworkMove(); move != nil {
		if words := networkMoveWords(state, move, server); words != "" {
			return words
		}
		return message(state, st.Action, st.Ref, server)
	}
	if life := st.DockerMaintenance.GetLifecycle(); life != nil {
		switch state {
		case StepQueued, StepRunning, StepDone:
			return "Docker container actions on " + server
		case StepFailed, StepSkipped, StepWaiting:
			return message(state, st.Action, st.Ref, server)
		}
	}
	if st.DockerMaintenance.GetResumeCleanupToken() != "" {
		switch state {
		case StepQueued:
			return "Waiting to re-enable Docker cleanup on " + server
		case StepRunning:
			return "Re-enabling Docker cleanup on " + server
		case StepDone:
			return "Re-enabled Docker cleanup on " + server
		case StepFailed, StepSkipped, StepWaiting:
		}
	} else if st.DockerMaintenance != nil {
		switch state {
		case StepQueued:
			return "Waiting to clean up Docker on " + server
		case StepRunning:
			return "Cleaning up Docker on " + server
		case StepDone:
			return "Cleaned up Docker on " + server
		case StepFailed, StepSkipped, StepWaiting:
		}
	}
	if st.Provider != nil {
		return providerWords(state, st.Provider)
	}
	if st.Restore != nil {
		what := fmt.Sprintf("%s %s on %s", st.Ref.Kind, st.Ref.Name, server)
		switch state {
		case StepQueued:
			return "Waiting to restore " + what
		case StepRunning:
			return "Restoring " + what
		case StepDone:
			return "Restored " + what
		case StepFailed, StepSkipped, StepWaiting:
		}
	}
	if st.Reboot != nil {
		switch state {
		case StepQueued:
			return "Waiting to reboot " + server
		case StepRunning:
			return "Rebooting " + server
		case StepWaiting:
			return server + " is restarting; this passes once it's back"
		case StepDone:
			return server + " is back after its reboot"
		case StepFailed, StepSkipped:
		}
	}
	if st.SSHKeys != nil {
		return "Rotate SSH keys for " + st.SSHKeys.Account + " on " + server
	}
	if d := st.DockerUpgrade; d != nil {
		return "Upgrade Docker to " + d.To + " on " + server
	}
	if u := st.AgentUpgrade; u != nil {
		switch state {
		case StepQueued:
			return fmt.Sprintf("Waiting to upgrade the agent on %s to %s", server, u.To)
		case StepRunning:
			return fmt.Sprintf("Upgrading the agent on %s to %s", server, u.To)
		case StepWaiting:
			return fmt.Sprintf("The agent on %s is upgrading; this passes once it's back at %s", server, u.To)
		case StepDone:
			return fmt.Sprintf("The agent on %s runs %s now", server, u.To)
		case StepFailed, StepSkipped:
		}
	}
	if u := st.Unit; u != nil {
		if m := unitMessage(state, u, server); m != "" {
			return m
		}
	}
	if st.Restart != "" {
		what := fmt.Sprintf("%s %s on %s", st.Ref.Kind, st.Ref.Name, server)
		switch state {
		case StepQueued:
			return "Waiting to restart " + what
		case StepRunning:
			return "Restarting " + what
		case StepDone:
			return "Restarted " + what
		case StepFailed, StepSkipped, StepWaiting:
		}
	}
	return message(state, st.Action, st.Ref, server)
}

// unitWords are each action on a system service as a step under way, and done.
var unitWords = map[resource.UnitAction][2]string{
	resource.UnitStart:   {"Starting", "Started"},
	resource.UnitStop:    {"Stopping", "Stopped"},
	resource.UnitRestart: {"Restarting", "Restarted"},
	resource.UnitReload:  {"Reloading", "Reloaded"},
	resource.UnitEnable:  {"Enabling", "Enabled"},
	resource.UnitDisable: {"Disabling", "Disabled"},
	resource.UnitMask:    {"Masking", "Masked"},
	resource.UnitUnmask:  {"Unmasking", "Unmasked"},
}

// unitMessage is what a step that acts on a system service says (ADR 0082), or ""
// for a state it says nothing of its own in.
func unitMessage(state StepState, u *resource.Unit, server string) string {
	words, ok := unitWords[u.Action]
	if !ok {
		return ""
	}
	what := u.Name + " on " + server
	if u.Action == resource.UnitEnable || u.Action == resource.UnitDisable {
		what += " at boot"
	}
	switch state {
	case StepQueued:
		return "Waiting to " + strings.ToLower(u.Action.Verb()) + " " + what
	case StepRunning:
		return words[0] + " " + what
	case StepDone:
		return words[1] + " " + what
	case StepFailed, StepSkipped, StepWaiting:
	}
	return ""
}

// planDecoded hears of each plan DecodePlan reads, for the tests that hold
// applying a change to reading its plan as often whatever its size (#686).
var planDecoded atomic.Pointer[func(b []byte)]

// DecodePlan reads a plan as the store keeps it.
func DecodePlan(b []byte) (*Plan, error) {
	if heard := planDecoded.Load(); heard != nil {
		(*heard)(b)
	}
	var p Plan
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("can't read a stored plan: %w", err)
	}
	return &p, nil
}

// decodeProgress reads progress as the store keeps it; none is empty.
func decodeProgress(b []byte) (Progress, error) {
	var p Progress
	if len(b) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("can't read a change's stored progress: %w", err)
	}
	return p, nil
}

// Record is a change with its plan and progress, as the API shows it.
type Record struct {
	CIOrigin store.CIDeployOrigin
	CIStatus *store.CIStatusEntry
	store.Change
	// Plan is the plan in full. Changes leaves it out: a list has Brief.
	Plan *Plan
	// StaleMeshDraft asks the reader to replace a pre-measurement membership draft.
	StaleMeshDraft bool
	// Brief is what a list shows of the plan.
	Brief    Brief
	Progress Progress
	// MadeRevisions says it wrote a revision of anything.
	MadeRevisions bool
	// RolledBackBy is the rollback of this change, if it failed and one was
	// made; UndoneBy the applied change that undid it.
	RolledBackBy, UndoneBy string
	// Rollback says how that rollback is going, nil when there is none.
	Rollback *Rollback
}

// What a rollback's state can be: it runs on after the change it rolls back
// has failed, and only its own record can say how it went.
const (
	RollbackApplying = "applying" // its steps are running
	RollbackWaiting  = "waiting"  // a step waits for its server
	RollbackApplied  = "applied"  // every step ran, so what was there before is back
	RollbackFailed   = "failed"   // a step failed, so what was there before may not be back
)

// Rollback is how the rollback of a failed change is going, for whoever has
// to say what runs now.
type Rollback struct {
	// ID is the rollback's change.
	ID string
	// State is one of the Rollback states.
	State string
	// Steps counts its steps, without one that found the server had what it was
	// to put back. None means the servers still had what was there before, as
	// the failed change stopped before it changed them.
	Steps int
	// WaitingFor names the servers it waits for, in RollbackWaiting.
	WaitingFor []string
	// Restored names the resources its steps put back. What isn't here didn't
	// change, so it never stopped.
	Restored []string
	// Error says why it failed, in plain words, and Detail what the server
	// said, in RollbackFailed.
	Error, Detail string
}

// rollbackOf reads how a rollback is going from its record, and its live
// progress while it runs here.
func (e *Engine) rollbackOf(c *store.Change) (*Rollback, error) {
	var plan struct {
		Servers []struct {
			Server, Name, Unplanned string
			Steps                   []struct {
				Ref     resource.Ref
				Rollout *resource.RolloutPlan
			}
		}
	}
	if err := json.Unmarshal(c.Plan, &plan); err != nil {
		return nil, fmt.Errorf("can't read a stored plan: %w", err)
	}
	var progress Progress
	if p := e.progress(c.ID); p != nil {
		progress = *p
	} else {
		var err error
		if progress, err = decodeProgress(c.Progress); err != nil {
			return nil, err
		}
	}
	// The plan says what a step was to do, which it made before anyone could ask the
	// server, and only the step can say whether it had to.
	foundDone := func(server string, ref resource.Ref) bool {
		return slices.ContainsFunc(progress.Steps, func(s StepProgress) bool {
			return s.Server == server && s.Ref == ref && s.Did != nil && *s.Did == resource.ActionNone
		})
	}
	r := &Rollback{ID: c.ID, State: RollbackApplying}
	names := make(map[string]string, len(plan.Servers))
	for i := range plan.Servers {
		names[plan.Servers[i].Server] = plan.Servers[i].Name
		for _, step := range plan.Servers[i].Steps {
			if foundDone(plan.Servers[i].Server, step.Ref) {
				continue
			}
			r.Steps++
			// A rolling deploy that failed leaves what ran serving, and the step only takes
			// away what failed, so it has put nothing back.
			if step.Rollout.AlreadyRuns() {
				continue
			}
			if !slices.Contains(r.Restored, step.Ref.Name) {
				r.Restored = append(r.Restored, step.Ref.Name)
			}
		}
	}
	switch c.State {
	case store.ChangeApplied:
		r.State = RollbackApplied
	case store.ChangeFailed:
		r.State, r.Error = RollbackFailed, c.Error
		if i := slices.IndexFunc(progress.Steps, func(s StepProgress) bool { return s.State == StepFailed }); i >= 0 {
			r.Detail = progress.Steps[i].Detail
		}
	default:
		wait := func(name string) {
			r.State = RollbackWaiting
			if !slices.Contains(r.WaitingFor, name) {
				r.WaitingFor = append(r.WaitingFor, name)
			}
		}
		for i := range progress.Steps {
			if s := &progress.Steps[i]; s.State == StepWaiting {
				wait(names[s.Server])
			}
		}
		// A part its agent couldn't plan has no steps yet, and waits all the same.
		for i := range plan.Servers {
			if plan.Servers[i].Unplanned != "" {
				wait(plan.Servers[i].Name)
			}
		}
	}
	return r, nil
}

// Brief is a plan in brief: its fingerprint, its counts, whether it is
// destructive or gives host access, why Dockwell made it, if it did, and
// whether it is a restart.
type Brief struct {
	AcceptedDowntime []string // domain names only, without the rest of the topology
	SummaryMessage   *dockwellv1.ChangeSummary
	Fingerprint      string
	Counts           Counts
	Destructive      bool
	HostAccess       bool
	Intent           *Intent // what it is for, when the method that proposed it knows
	Because          string
	Restart          bool
	Restore          bool // it puts a volume back from a backup
	// Touched is what the plan changes, by reference, in its order: each
	// resource whose action isn't none. A list says a change by it, as the
	// audit log does, without reading the plan in full.
	Touched []resource.Ref
	// NoUndo is why it can't be undone, where it acts beside the servers, as on
	// GitHub (ADR 0098).
	NoUndo string
}

// Brief sums up the plan.
func (p *Plan) Brief() Brief {
	return Brief{
		AcceptedDowntime: acceptedDomains(p.WaveConstraints),
		SummaryMessage:   p.SummaryMessage, Fingerprint: p.Fingerprint, Counts: p.Counts(), Destructive: p.Destructive(), HostAccess: p.HostAccess(), Intent: p.Intent, Because: p.Because,
		Restart: slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.Restart }),
		Restore: slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.Restore != nil }),
		Touched: touchedRefs(p.Resources), NoUndo: firstNoUndo(p.Resources),
	}
}

// firstNoUndo is the first reason a plan's resources give that it can't be undone.
func firstNoUndo(rs []ResourcePlan) string {
	for i := range rs {
		if rs[i].NoUndo != "" {
			return rs[i].NoUndo
		}
	}
	return ""
}

// touchedRefs is the references of what a plan's resources change, leaving out
// those it leaves as they are.
func touchedRefs(rs []ResourcePlan) []resource.Ref {
	var out []resource.Ref
	for i := range rs {
		if rs[i].Action != resource.ActionNone {
			out = append(out, rs[i].Ref)
		}
	}
	return out
}

// FleetBrief reads of a stored plan what a list of fleet actions shows: its waves,
// its servers by name, and the host step each resource takes, without the steps,
// notes or fields a plan in full has, which opening the change reads (ADR 0130).
func FleetBrief(b []byte) (*Plan, error) {
	var stored struct {
		Fingerprint string
		Waves       *Waves
		Resources   []struct {
			ID            string
			Ref           resource.Ref
			Action        resource.Action
			Servers       []string
			Install       *resource.Install
			Reboot        *resource.Reboot
			SSHKeys       *dockwellv1.HostSshKeys
			DockerUpgrade *dockwellv1.HostDockerUpgrade
			AgentUpgrade  *resource.AgentUpgrade
			Unit          *resource.Unit
		}
		Servers []struct {
			Server, Name     string
			Offline, Removed bool
		}
	}
	if err := json.Unmarshal(b, &stored); err != nil {
		return nil, fmt.Errorf("can't read a stored plan: %w", err)
	}
	p := &Plan{Fingerprint: stored.Fingerprint, Waves: stored.Waves, Resources: make([]ResourcePlan, len(stored.Resources)), Servers: make([]ServerPlan, len(stored.Servers))}
	for i := range stored.Resources {
		r := &stored.Resources[i]
		p.Resources[i] = ResourcePlan{ID: r.ID, Ref: r.Ref, Action: r.Action, Servers: r.Servers, Install: r.Install, Reboot: r.Reboot, SSHKeys: r.SSHKeys, DockerUpgrade: r.DockerUpgrade, AgentUpgrade: r.AgentUpgrade, Unit: r.Unit}
	}
	for i, sv := range stored.Servers {
		p.Servers[i] = ServerPlan{Server: sv.Server, Name: sv.Name, Offline: sv.Offline, Removed: sv.Removed}
	}
	return p, nil
}

// brief reads a stored plan in brief, leaving out the rest: its field
// changes, which are most of it.
func brief(b []byte) (Brief, error) {
	var stored struct {
		Fingerprint     string
		WaveConstraints []*dockwellv1.WaveConstraint
		SummaryMessage  *dockwellv1.ChangeSummary
		Intent          *Intent
		Because         string
		Resources       []struct {
			Ref        resource.Ref
			Action     resource.Action
			HostAccess []resource.Access
			Restart    bool
			Restore    *resource.RestoreSource
			NoUndo     string
		}
		Servers []struct {
			Steps []struct {
				Destroys bool
				Warnings []resource.Warning
				Rollout  *resource.RolloutPlan
			}
		}
	}
	if err := json.Unmarshal(b, &stored); err != nil {
		return Brief{}, fmt.Errorf("can't read a stored plan: %w", err)
	}
	p := Plan{WaveConstraints: stored.WaveConstraints, Fingerprint: stored.Fingerprint, SummaryMessage: stored.SummaryMessage, Intent: stored.Intent, Because: stored.Because, Resources: make([]ResourcePlan, len(stored.Resources)), Servers: make([]ServerPlan, len(stored.Servers))}
	for i := range stored.Resources {
		p.Resources[i].Action, p.Resources[i].HostAccess, p.Resources[i].Restart = stored.Resources[i].Action, stored.Resources[i].HostAccess, stored.Resources[i].Restart
		p.Resources[i].Restore, p.Resources[i].Ref, p.Resources[i].NoUndo = stored.Resources[i].Restore, stored.Resources[i].Ref, stored.Resources[i].NoUndo
	}
	for i := range stored.Servers {
		for _, st := range stored.Servers[i].Steps {
			p.Servers[i].Steps = append(p.Servers[i].Steps, resource.Step{Decision: resource.Decision{Destroys: st.Destroys, Warnings: st.Warnings, Rollout: st.Rollout}})
		}
	}
	return p.Brief(), nil
}

// EndedAt is when a change that failed did, from its steps: the time it began
// applying is all the change itself keeps, which a long deploy takes well away from
// when it failed. The zero time for a change that hasn't failed, or a change whose
// steps don't say.
func (r *Record) EndedAt() time.Time {
	if r.State != store.ChangeFailed {
		return time.Time{}
	}
	var ended time.Time
	for i := range r.Progress.Steps {
		if f := r.Progress.Steps[i].Finished; f.After(ended) {
			ended = f
		}
	}
	return ended
}

// UndoDeadline is until when an applied change can be undone; zero for
// one that isn't applied.
func (r *Record) UndoDeadline() time.Time {
	// A change that made no revision, as a pull that found nothing newer, has
	// nothing to undo, and offering to would only be refused. A restore makes none
	// either, but what it replaced is there to put back.
	if r.State != store.ChangeApplied || r.AppliedAt.IsZero() || !r.MadeRevisions && !r.Brief.Restore && r.Fleet != store.FleetSSHKeys {
		return time.Time{}
	}
	// What it did beside the servers stays done, so it offers no undo (ADR 0098).
	if r.Brief.NoUndo != "" {
		return time.Time{}
	}
	return r.AppliedAt.Add(UndoWindow)
}

// Change reads a change with its plan in full, and its progress: live
// while it runs in this process, as recorded otherwise.
func (e *Engine) Change(ctx context.Context, changeID string) (*Record, error) {
	var r *Record
	err := e.db.View(ctx, func(tx *store.Tx) error {
		c, err := tx.GetChange(ctx, changeID)
		if err != nil {
			return err
		}
		r = &Record{Change: c}
		if r.Plan, err = DecodePlan(c.Plan); err != nil {
			return err
		}
		r.Brief = r.Plan.Brief()
		if r.StaleMeshDraft, err = e.staleMeshDraft(ctx, tx, c); err != nil {
			return err
		}
		return e.complete(ctx, tx, []*Record{r})
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, noSuchChange(changeID)
		}
		return nil, err
	}
	return r, nil
}

// Changes reads a page of changes, newest first, each with its plan in
// brief rather than in full.
func (e *Engine) Changes(ctx context.Context, page store.ChangePage, limit int) ([]*Record, error) {
	var out []*Record
	err := e.db.View(ctx, func(tx *store.Tx) error {
		cs, err := tx.ListChanges(ctx, page, limit)
		if err != nil {
			return err
		}
		out, err = e.Records(ctx, tx, cs)
		return err
	})
	return out, err
}

// Records completes changes read with tx, without their items, as Changes
// does: each with its plan in brief, its progress, and what rolled it back
// or undid it.
func (e *Engine) Records(ctx context.Context, tx *store.Tx, changes []store.Change) ([]*Record, error) {
	out := make([]*Record, len(changes))
	for i := range changes {
		r := &Record{Change: changes[i]}
		var err error
		if r.Brief, err = brief(changes[i].Plan); err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, e.complete(ctx, tx, out)
}

// complete reads each record's progress, and what rolled it back or undid
// it, with one query for them all.
func (e *Engine) complete(ctx context.Context, tx *store.Tx, records []*Record) error {
	ids := make([]string, len(records))
	byID := make(map[string]*Record, len(records))
	for i, r := range records {
		ids[i], byID[r.ID] = r.ID, r
		var err error
		if p := e.progress(r.ID); p != nil {
			r.Progress = *p
		} else if r.Progress, err = decodeProgress(r.Change.Progress); err != nil {
			return err
		}
	}
	origins, err := tx.CIDeployOrigins(ctx, ids)
	if err != nil {
		return err
	}
	for id := range origins {
		byID[id].CIOrigin = origins[id]
	}
	if len(origins) > 0 {
		ciIDs := make([]string, 0, len(origins))
		for id := range origins {
			ciIDs = append(ciIDs, id)
		}
		statuses, err := tx.CIStatusLatest(ctx, ciIDs)
		if err != nil {
			return err
		}
		for id := range statuses {
			s := statuses[id]
			byID[id].CIStatus = &s
		}
	}
	reverting, err := tx.Reverting(ctx, ids)
	if err != nil {
		return err
	}
	made, err := tx.ChangesWithRevisions(ctx, ids)
	if err != nil {
		return err
	}
	for id := range made {
		byID[id].MadeRevisions = true
	}
	for i := range reverting {
		rc := &reverting[i]
		r := byID[rc.Reverts]
		switch {
		case r == nil:
		case IsRollback(*rc):
			r.RolledBackBy = rc.ID
			if r.Rollback, err = e.rollbackOf(rc); err != nil {
				return err
			}
		case rc.State == store.ChangeApplied:
			r.UndoneBy = rc.ID
		}
	}
	return nil
}
