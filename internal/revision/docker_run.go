// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/store"
)

func engineHold(server string) string { return "docker.upgrade." + server }

// An admission check in the commit transaction covers builds and changes
// submitted after a restart, even when the original change has already failed.
func checkEngineHolds(ctx context.Context, tx *store.Tx, id string, p *Plan) error {
	servers := serversOf(p)
	for _, rule := range p.WaveConstraints {
		servers = append(servers, rule.Servers...)
	}
	for i := range p.FleetBuilds {
		b := &p.FleetBuilds[i]
		servers = append(servers, b.Server)
		for _, h := range b.Holders {
			servers = append(servers, h.Server)
		}
	}
	for _, s := range servers {
		other, err := tx.GetSetting(ctx, engineHold(s))
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if len(other) > 0 && string(other) != id {
			return busyChange(string(other), "Docker is held on %s. Check change %s before applying again", s, other)
		}
	}
	return nil
}

func (e *Engine) saveEngineStep(ctx context.Context, id string, i int, state StepState, message string, d *v1.DockerUpgradeProgress) error {
	_, u := e.step(id, i, state, message)
	if u == nil {
		return errors.New("the Docker step has no progress record")
	}
	e.pmu.Lock()
	e.live[id].Steps[i].DockerUpgrade = d
	u.Step.DockerUpgrade = d
	e.pmu.Unlock()
	p := e.progress(id)
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		key := engineHold(u.Step.Server)
		held, err := tx.GetSetting(ctx, key)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if d.Held {
			if len(held) > 0 && string(held) != id {
				return fault.New(ErrBusy, "Docker is already held by %s", held)
			}
			if err := tx.PutSetting(ctx, key, []byte(id)); err != nil {
				return err
			}
		} else if string(held) == id {
			if err := tx.DeleteSetting(ctx, key); err != nil {
				return err
			}
		}
		return writeProgress(ctx, tx, id, p, e.now())
	})
	if err == nil {
		e.announce(id, u)
	}
	return err
}

func (e *Engine) dockerDrain(ctx context.Context, rules []*v1.WaveConstraint, server string) (func(), error) {
	var releases []func(bool)
	release := func() {
		for _, f := range releases {
			f(false)
		}
	}
	for _, rule := range rules {
		if rule.Kind != "service" || len(rule.Servers) < 2 || !slices.Contains(rule.Servers, server) {
			continue
		}
		if e.replicaDrain == nil {
			release()
			return nil, fmt.Errorf("cannot verify the drain for %s. Check fleet ingress", rule.Name)
		}
		f, err := e.replicaDrain(ctx, resource.Ref{Kind: serviceKind, Scope: rule.Scope, Name: rule.Name}, server, false, true)
		if err != nil {
			release()
			return nil, fmt.Errorf("cannot drain %s: %w", rule.Name, err)
		}
		releases = append(releases, f)
	}
	return release, nil
}

type dockerRoute struct {
	server string
	rule   *v1.WaveConstraint
}

// Share a single time budget across the fleet. Unanswered probes become
// explicit exclusions in the snapshot, in the original order of the rules.
func (e *Engine) dockerRouteChecks(ctx context.Context, rules []*v1.WaveConstraint, servers []string) map[dockerRoute]bool {
	if e.dockerProbe == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ok := make(map[dockerRoute]bool)
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
probes:
	for _, r := range rules {
		if (r.Kind != "route" && r.Kind != "fleet") || r.Tunnel || r.HttpOnly {
			continue
		}
		for _, server := range r.Servers {
			if !slices.Contains(servers, server) {
				continue
			}
			select {
			case <-ctx.Done():
				break probes
			case slots <- struct{}{}:
			}
			wg.Go(func() {
				defer func() { <-slots }()
				if ctx.Err() == nil && e.dockerProbe(ctx, server, r.Name, []string{r.Path}) {
					mu.Lock()
					ok[dockerRoute{server, r}] = true
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	return ok
}

// Take this before draining. An already failing check cannot tell us whether
// the upgrade broke the app. Keep its exclusion visible on the plan and step.
func (e *Engine) dockerSnapshot(ctx context.Context, rules []*v1.WaveConstraint, server string, u *v1.HostDockerUpgrade, served map[dockerRoute]bool) *v1.DockerUpgradeProgress {
	d := &v1.DockerUpgradeProgress{}
	for _, c := range u.Containers {
		if !c.Managed || c.State != "running" || c.Environment == "" {
			continue
		}
		ref := resource.Ref{Kind: serviceKind, Scope: c.Environment, Name: c.Service}
		if e.dockerHealthy(ref, server, e.now().Add(-dockerFresh)) {
			d.Checks = append(d.Checks, &v1.WaveConstraint{Kind: "service", Scope: c.Environment, Name: c.Service})
		} else {
			d.SkippedChecks = append(d.SkippedChecks, dockerNote("docker_skip_app", "%s has no recent healthy report. Its health will not be checked after the upgrade", c.Service))
		}
	}
	for _, r := range rules {
		if !slices.Contains(r.Servers, server) {
			continue
		}
		switch r.Kind {
		case "service":
			if len(r.Servers) < 2 || u.Transaction.GetKeepsRunning() {
				continue
			}
			if e.dockerRestored != nil && e.dockerRestored(ctx, resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name}, server) {
				d.Checks = append(d.Checks, &v1.WaveConstraint{Kind: "upstream", Scope: r.Scope, Name: r.Name})
			} else {
				d.SkippedChecks = append(d.SkippedChecks, dockerNote("docker_skip_upstream", "%s is missing from an ingress. Its upstreams will not be checked after the upgrade", r.Name))
			}
		case "route", "fleet":
			switch {
			case r.Tunnel:
				d.SkippedChecks = append(d.SkippedChecks, dockerNote("docker_skip_tunnel", "%s has no direct HTTPS check. Tunnel-only routes are skipped", r.Name+r.Path))
			case r.HttpOnly:
				d.SkippedChecks = append(d.SkippedChecks, dockerNote("docker_skip_http", "%s uses HTTP. Routes without HTTPS aren't checked", r.Name+r.Path))
			case served[dockerRoute{server, r}]:
				d.Checks = append(d.Checks, r)
			default:
				d.SkippedChecks = append(d.SkippedChecks, dockerNote("docker_skip_route", "%s did not pass its HTTPS check. It will not be checked after the upgrade", r.Name+r.Path))
			}
		}
	}
	return d
}

func (e *Engine) dockerHealth(ctx context.Context, s *StepProgress, since time.Time, restored bool) error {
	var problems []string
	for _, r := range s.DockerUpgrade.GetChecks() {
		ref := resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name}
		switch r.Kind {
		case "service":
			if !e.dockerHealthy(ref, s.Server, since) {
				problems = append(problems, r.Name+" has no fresh healthy report. Check the service logs")
			}
		case "upstream":
			if restored && (e.dockerRestored == nil || !e.dockerRestored(ctx, ref, s.Server)) {
				problems = append(problems, r.Name+" is missing from an ingress. Check its upstreams")
			}
		case "route", "fleet":
			if restored && (e.dockerProbe == nil || !e.dockerProbe(ctx, s.Server, r.Name, []string{r.Path})) {
				problems = append(problems, fmt.Sprintf("%s%s failed its HTTPS serving check. Check the route and certificate", r.Name, r.Path))
			}
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, ". "))
	}
	return nil
}

func (e *Engine) engineReady(ctx context.Context, id, server string, resumeDrain func()) (*v1.DockerUpgradeProgress, error) {
	for {
		got, err := e.dockerCall(ctx, server, &agentv1.UpgradeDocker{Operation: "status", Change: id})
		if err == nil {
			d := got.GetProgress()
			if d == nil {
				return nil, errors.New("the agent sent no upgrade receipt. Check the server")
			}
			// A lost release reply must never take a serving replica out again.
			if resumeDrain != nil && (d.Active || d.Phase == "recovering" || d.Phase == "ready") {
				resumeDrain()
				resumeDrain = nil
			}
			if !d.Active && d.Phase != "recovering" {
				switch d.Phase {
				case "ready", "released":
					return d, nil
				default:
					return d, errors.New(d.Problem)
				}
			}
		} else if !errors.Is(err, resource.ErrNotConnected) && !errors.Is(err, resource.ErrLost) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (e *Engine) finishEngine(ctx context.Context, id string, s StepProgress, d *v1.DockerUpgradeProgress, release func()) (*v1.DockerUpgradeProgress, error) {
	if d.Phase == "released" {
		if d.Problem != "" {
			return d, errors.New(d.Problem)
		}
		return d, nil
	}
	d = proto.CloneOf(d)
	ready := time.Unix(d.EngineReady, 0)
	// Recovery and control plane downtime can consume the original window.
	// Keep the outer step deadline, but give fresh reports time to arrive.
	wait := max(time.Until(ready.Add(5*time.Minute)), 2*time.Minute)
	if e.dockerHealthWait > 0 {
		wait = e.dockerHealthWait
	}
	health, cancel := context.WithTimeout(ctx, wait)
	var err error
	defer cancel()
	restored := false
	for {
		err = e.dockerHealth(health, &s, ready, restored)
		if err == nil && !restored {
			if release != nil {
				release()
			}
			restored = true
			continue
		}
		if err == nil || health.Err() != nil {
			break
		}
		select {
		case <-health.Done():
		case <-time.After(time.Second):
		}
	}
	// App failures stop the rollout but a fixing deploy must still be able to
	// reach this server. Verify the engine with the step's own remaining time.
	if d.Problem != "" {
		err = errors.Join(errors.New(d.Problem), err)
	}
	ask := &agentv1.UpgradeDocker{Operation: "release", Change: id}
	if err != nil {
		d.Fatal = true
		ask.HealthProblem = err.Error()
	}
	if _, checkErr := e.dockerCall(ctx, s.Server, ask); checkErr != nil {
		d.Fatal = true
		return d, errors.Join(err, fmt.Errorf("the Docker final check failed: %w", checkErr))
	}
	d.Held = false
	d.Phase = "released"
	return d, err
}

func (e *Engine) waitForAvailability(ctx context.Context, id string, i int, err error) error {
	if e.isStopping() {
		return ErrInterrupted
	}
	d := &v1.DockerUpgradeProgress{Phase: "gate"}
	var reason *dockerGateError
	if errors.As(err, &reason) {
		d.Gate = reason.note
	}
	if saveErr := e.saveEngineStep(ctx, id, i, StepWaiting, err.Error(), d); saveErr != nil {
		return saveErr
	}
	return ErrPending
}

func drainPending(p *Progress) bool {
	return slices.ContainsFunc(p.Steps, func(s StepProgress) bool { return s.Ref.Kind != host.Kind && !s.State.Final() })
}

func (e *Engine) runDocker(ctx context.Context, c store.Change, p *Plan) error {
	life, cancel := e.calling(ctx)
	defer cancel()
	progress := func() *Progress { return e.progress(c.ID) }
	failed := func() bool {
		return slices.ContainsFunc(progress().Steps, func(s StepProgress) bool { return s.State == StepFailed })
	}
	stop := func() error {
		steps := progress().Steps
		for i := range steps {
			if !steps[i].State.Final() {
				e.step(c.ID, i, StepSkipped, "An earlier server failed, so Docker was not upgraded here")
			}
		}
		return e.failGoneOn(ctx, c, nil)
	}
	index := func(server string) int {
		return slices.IndexFunc(progress().Steps, func(s StepProgress) bool { return s.Server == server && s.Ref.Kind == host.Kind })
	}
	type result struct {
		index   int
		receipt *v1.DockerUpgradeProgress
		err     error
	}
	for number, wave := range p.Waves.Order {
		var running, queued []int
		for _, id := range wave {
			i := index(id)
			if i < 0 {
				return fault.New(ErrInvalid, "The Docker rollout has no step for %s", id)
			}
			s := progress().Steps[i]
			if !s.State.Final() {
				if s.Started.IsZero() {
					queued = append(queued, i)
				} else {
					running = append(running, i)
				}
			}
		}
		for _, todo := range [][]int{running, queued} {
			if len(todo) == 0 {
				continue
			}
			if len(running) == 0 && failed() {
				return stop()
			}
			if ended := p.Waves.endedBefore(number+1, progress()); !ended.IsZero() && p.Waves.Pause > 0 {
				if !e.pauseUntil(life, ended.Add(p.Waves.Pause)) {
					return ErrInterrupted
				}
			}
			// Verify the entire wave before any dispatch. Steps already dispatched
			// must collect their receipts even if the topology has since changed.

			for _, i := range todo {
				s := progress().Steps[i]
				if !s.Started.IsZero() {
					continue
				}
				if s.Server == e.ControlServer() && failed() {
					return stop()
				}
				if err := e.dockerGate(life, p, s.Server); err != nil {
					return e.waitForAvailability(ctx, c.ID, i, err)
				}
			}
			for len(todo) > 0 {
				batch := todo[:min(sideBySideCalls, len(todo))]
				todo = todo[len(batch):]
				results := make(chan result, len(batch))
				var pending, drainErr error
				var waitIndex int
				var stopDispatch atomic.Bool
				launched := 0
				for _, i := range batch {
					s := progress().Steps[i]
					u := p.step(s.Server, s.Ref).DockerUpgrade
					if s.Started.IsZero() {
						if err := e.dockerGate(life, p, s.Server); err != nil {
							pending, waitIndex = err, i
							break
						}
					}
					dispatch := s.Started.IsZero()
					var snapshot *v1.DockerUpgradeProgress
					if dispatch {
						served := e.dockerRouteChecks(life, p.WaveConstraints, []string{s.Server})
						snapshot = e.dockerSnapshot(life, p.WaveConstraints, s.Server, u, served)
						snapshot.Phase, snapshot.Active, snapshot.Held = "dispatch", true, true
					}
					var release func()
					if dispatch && !u.Transaction.KeepsRunning {
						// The fence reads placement as it is at dispatch: a copy the
						// reconciler took off since review isn't there to drain
						// (ADR 0147).
						rules, err := e.dockerTopology(life, p, false)
						if err != nil {
							drainErr, waitIndex = err, i
							break
						}
						f, err := e.dockerDrain(life, rules, s.Server)
						if err != nil {
							drainErr, waitIndex = err, i
							break
						}
						release = sync.OnceFunc(f)
						if err := e.dockerGate(life, p, s.Server); err != nil {
							release()
							pending, waitIndex = err, i
							break
						}
					}
					if e.isStopping() || (s.Started.IsZero() && stopDispatch.Load()) {
						if release != nil {
							release()
						}
						pending = ErrInterrupted
						break
					}

					if dispatch {
						if err := e.saveEngineStep(ctx, c.ID, i, StepRunning, "Installing Docker "+u.To, snapshot); err != nil {
							if release != nil {
								release()
							}
							pending, waitIndex = err, i
							break
						}
						s = progress().Steps[i]
					}
					launched++
					go func() {
						defer func() {
							if release != nil {
								release()
							}
						}()
						limit, done := context.WithTimeout(life, RebootLimit-e.now().Sub(s.Started))
						defer done()
						var receipt *v1.DockerUpgradeProgress
						var err, resumeDrainErr error
						var resumeDrain func()
						if !dispatch && !u.Transaction.KeepsRunning {
							resumeDrain = func() {
								// Collect the receipt even if the drain cannot be reestablished.
								f, drainErr := e.dockerDrain(limit, p.WaveConstraints, s.Server)
								if drainErr != nil {
									resumeDrainErr = drainErr
								} else {
									release = sync.OnceFunc(f)
								}
							}
						}
						if limit.Err() == nil {
							// A recorded dispatch is never repeated. The status path also
							// resolves a lost reply or a durable preflight refusal.
							if dispatch {
								_, err = e.dockerCall(limit, s.Server, &agentv1.UpgradeDocker{Operation: "start", Change: c.ID, Reviewed: u})
							}
							startErr := err
							receipt, err = e.engineReady(limit, c.ID, s.Server, resumeDrain)
							if err == nil {
								receipt, err = e.finishEngine(limit, c.ID, s, receipt, release)
							}
							if receipt == nil && startErr != nil {
								err = startErr
							}
						}
						if limit.Err() != nil {
							err = limit.Err()
						}
						if receipt == nil {
							receipt = &v1.DockerUpgradeProgress{Held: true, Active: true, Fatal: true, Phase: "unknown"}
						}
						receipt = proto.CloneOf(receipt)
						receipt.Checks = s.DockerUpgrade.GetChecks()
						receipt.SkippedChecks = s.DockerUpgrade.GetSkippedChecks()
						if resumeDrainErr != nil {
							receipt.Fatal = true
							err = errors.Join(err, resumeDrainErr)
						}
						if errors.Is(limit.Err(), context.DeadlineExceeded) {
							receipt.Fatal = true
							err = errors.New("upgrading Docker exceeded 15 minutes. Check the package transaction before releasing the hold")
						}
						if err != nil {
							stopDispatch.Store(true)
						}
						results <- result{i, receipt, err}
					}()
				}
				halt := false
				var saveErr error
				for range launched {
					r := <-results
					if e.isStopping() {
						continue
					}
					d := r.receipt
					state, message := StepDone, "Docker is healthy"
					if len(d.Notes) > 0 {
						message += ". " + strings.Join(d.Notes, ". ")
					}
					if r.err != nil {
						state, message = StepFailed, r.err.Error()
						d.Problem = message
						halt = true
					}
					saveErr = errors.Join(saveErr, e.saveEngineStep(ctx, c.ID, r.index, state, message, d))
				}
				if e.isStopping() {
					return ErrInterrupted
				}
				if saveErr != nil {
					return saveErr
				}
				if drainErr != nil {
					if err := e.saveEngineStep(ctx, c.ID, waitIndex, StepFailed, drainErr.Error(), &v1.DockerUpgradeProgress{Phase: "drain", Fatal: true, Problem: drainErr.Error()}); err != nil {
						return err
					}
					return stop()
				}
				if halt {
					return stop()
				}
				if pending != nil {
					return e.waitForAvailability(ctx, c.ID, waitIndex, pending)
				}
			}
			running = nil
		}
	}
	if failed() {
		return e.failGoneOn(ctx, c, nil)
	}
	if err := e.finishWith(ctx, c, store.ChangeApplied, "", "change.applied", progress(), nil, nil); err != nil {
		return err
	}
	e.published(c.ID, store.ChangeApplied)
	return nil
}

// ManageDockerUpgrade operates only on a recorded, already authorized change.
// Checking a gate never constructs a new plan or skips a prerequisite.
func (e *Engine) ManageDockerUpgrade(ctx context.Context, id, server, action string) error {
	if !e.enter() {
		return ErrStopping
	}
	if !e.own(id) {
		e.exit()
		return ErrBusy
	}
	async := false
	defer func() {
		if !async {
			e.letGo(ctx, id)
			e.exit()
		}
	}()
	var c store.Change
	if err := e.db.View(ctx, func(tx *store.Tx) error { var err error; c, err = tx.GetChange(ctx, id); return err }); err != nil {
		return err
	}
	p, err := DecodePlan(c.Plan)
	if err != nil {
		return err
	}
	if p.WaveRules == 0 {
		return fault.New(ErrInvalid, "This change has no availability check")
	}
	before, err := decodeProgress(c.Progress)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(before.Steps, func(s StepProgress) bool { return s.Server == server && s.Ref.Kind == host.Kind })
	if i < 0 {
		return fault.New(ErrInvalid, "This change has no step on that server")
	}
	s := before.Steps[i]
	e.track(id, before)
	if p.HasDockerUpgrade() && action == "release" && c.State == store.ChangeFailed && s.DockerUpgrade.GetHeld() {
		var u *v1.HostDockerUpgrade
		if s.DockerUpgrade.GetPhase() == "unknown" {
			_, err = e.dockerCall(ctx, server, &agentv1.UpgradeDocker{Operation: "seal", Change: id, Reviewed: p.step(server, s.Ref).DockerUpgrade})
		}
		if err == nil {
			u, err = e.dockerCall(ctx, server, &agentv1.UpgradeDocker{Operation: "verify", Change: id})
		}
		if err == nil {
			_, err = e.dockerCall(ctx, server, &agentv1.UpgradeDocker{Operation: "release", Change: id, Reviewed: u})
		}
		d := proto.CloneOf(s.DockerUpgrade)
		if err != nil {
			d.Problem = err.Error()
			return errors.Join(fault.New(ErrInvalid, "%s", err), e.saveEngineStep(ctx, id, i, StepFailed, err.Error(), d))
		}
		d.Held, d.Active, d.Phase = false, false, "released"
		return e.saveEngineStep(ctx, id, i, StepFailed, "Docker responded with the expected version, storage and container IDs. The hold was released", d)
	}
	if c.State != store.ChangeApplying || s.DockerUpgrade.GetPhase() != "gate" {
		return fault.New(ErrInvalid, "This step is not waiting for a check")
	}
	switch action {
	case "stop":
		const stopped = "Stopped at the availability check"
		for j := range before.Steps {
			step := &before.Steps[j]
			switch {
			case step.State.Final():
			case step.Started.IsZero():
				e.step(id, j, StepSkipped, stopped)
			default:
				e.step(id, j, StepFailed, "This step started before the change stopped. Check the server and plan again for any remaining work")
			}
		}
		// Stop is an intentional failure. Return errors recording it or
		// rolling it back, but not the stop itself.
		err := e.fail(context.WithoutCancel(ctx), c, s.Ref, errors.New("stopped at the availability check"), stopped)
		if failed, ok := err.(*FailedError); ok { //nolint:errorlint // A joined error also reports a failed database write.
			// A queued rollback can wait for a server independently of Stop.
			if errors.Is(failed.RollbackErr, ErrPending) {
				return nil
			}
			return failed.RollbackErr
		}
		return err
	case "check":
		if err := e.holdServers(id, p, false, true); err != nil {
			return err
		}
		if err := e.saveEngineStep(ctx, id, i, StepQueued, "Checking availability", &v1.DockerUpgradeProgress{Phase: "checking"}); err != nil {
			return err
		}
		if !p.HasDockerUpgrade() {
			// Resume through the normal host runner. It reconstructs the
			// approved items and observes any outstanding reboot receipts.
			e.resumeAfter(id)
			return nil
		}
		async = true
		go func() {
			defer e.exit()
			_ = e.run(context.WithoutCancel(ctx), &committed{c: c, plan: p, resumed: true})
		}()
		return nil
	default:
		return fault.New(ErrInvalid, "Choose check, stop or release")
	}
}
