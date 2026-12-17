// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"net/netip"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	wire "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/store"
)

type sshKeyAgent interface {
	RotateSSHKeys(context.Context, resource.Ref, *wire.SshKeyRotation) (*wire.SshKeyResult, error)
}

// SSHKeyEdit keeps exact authorized_keys lines out of the public plan.
type SSHKeyEdit struct {
	Plan    *v1.HostSshKeys
	Sealed  []byte
	request *wire.SshKeyRotation
}

// HasSSHKeys identifies changes requiring a session and fingerprint-bound approval.
func (p *Plan) HasSSHKeys() bool {
	return p != nil && slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.SSHKeys != nil })
}

func sshKeysIn(p *planRead, ref resource.Ref) *SSHKeyEdit {
	if r := p.first(ref, func(r *ResourcePlan) bool { return r.SSHKeys != nil }); r != nil {
		return &SSHKeyEdit{Plan: r.SSHKeys, Sealed: r.SealedSSHKeys}
	}
	return nil
}

func (e *Engine) sshCall(ctx context.Context, server string, q *wire.SshKeyRotation) (*wire.SshKeyResult, error) {
	a, online := e.agents.Agent(server)
	if !online {
		return nil, resource.ErrNotConnected
	}
	d, ok := a.(sshKeyAgent)
	if !ok {
		return nil, errors.New("upgrade the agent before rotating SSH keys")
	}
	return d.RotateSSHKeys(ctx, resource.Ref{Kind: host.Kind, Scope: server, Name: host.Name}, q)
}

// PreviewSSHKeys asks only the named server to resolve its exact lines.
func (e *Engine) PreviewSSHKeys(ctx context.Context, server, name string, m *v1.PlanSshKeyRotationRequest) (Edit, error) {
	return e.previewSSH(ctx, server, name, &wire.SshKeyRotation{Request: m})
}

func (e *Engine) previewSSH(ctx context.Context, server, name string, q *wire.SshKeyRotation) (Edit, error) {
	result, err := e.sshCall(ctx, server, q)
	if err != nil {
		return Edit{}, err
	}
	ask := result.GetRotation()
	if ask.GetReviewed() == nil || ask.Reviewed.Account != q.Request.Account || ask.Reviewed.BeforeHash == "" || ask.Reviewed.Challenge == "" {
		return Edit{}, errors.New("the agent returned an incomplete SSH plan. Upgrade the agent")
	}
	ask.Reviewed.Host = name
	if u := ask.Reviewed; u.Removed != nil && !u.PasswordRoute {
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			data, err := tx.GetSetting(ctx, store.SettingPublicAddress(server))
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			var network v1.ServerNetwork
			if err := protojson.Unmarshal(data, &network); err != nil {
				return err
			}
			for _, ip := range []string{network.GetIpv4().GetAddress(), network.GetIpv6().GetAddress()} {
				if a, err := netip.ParseAddr(ip); err == nil && a.IsGlobalUnicast() {
					u.Address = a.Unmap().String()
					break
				}
			}
			return nil
		}); err != nil {
			return Edit{}, err
		}
		if addr, err := netip.ParseAddr(u.Address); err != nil || addr.Zone() != "" || addr.IsUnspecified() {
			return Edit{}, errors.New("no SSH address is available for this server. Set its public address or sign in over SSH and review again")
		}
	}
	return Edit{Ref: resource.Ref{Kind: host.Kind, Scope: server, Name: host.Name}, SSHKeys: &SSHKeyEdit{Plan: ask.Reviewed, request: ask}}, nil
}

func (e *Engine) sealSSHKeys(ctx context.Context, change, server string, k *SSHKeyEdit) (*SSHKeyEdit, error) {
	if e.sealer == nil || k.request == nil {
		return nil, errors.New("the install cannot seal SSH key lines. Check the install key")
	}
	q := proto.CloneOf(k.request)
	q.Change, q.Step = change, server
	raw, err := proto.Marshal(q)
	if err != nil {
		return nil, err
	}
	sealed := &SSHKeyEdit{Plan: k.Plan}
	err = e.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		sealed.Sealed, err = e.sealer.Seal(ctx, tx, store.InChange(server, "ssh.keys", change, 0), raw)
		return err
	})
	return sealed, err
}

func (e *Engine) openSSHKeys(ctx context.Context, change string, r *ResourcePlan) (*wire.SshKeyRotation, error) {
	q := new(wire.SshKeyRotation)
	if e.sealer == nil || len(r.SealedSSHKeys) == 0 {
		return nil, errors.New("the sealed SSH key record is missing")
	}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		raw, err := e.sealer.Open(ctx, tx, store.InChange(r.Ref.Scope, "ssh.keys", change, 0), r.SealedSSHKeys)
		if err != nil {
			return err
		}
		return proto.Unmarshal(raw, q)
	})
	if err != nil {
		return nil, err
	}
	if q.Change != change || q.Step != r.Ref.Scope || !proto.Equal(q.Reviewed, r.SSHKeys) {
		return nil, errors.New("the sealed SSH step does not match the reviewed plan")
	}
	return q, nil
}

func (e *Engine) undoSSHKeys(ctx context.Context, c store.Change, p *Plan, by By) (*Plan, error) {
	if !installAdmin(ctx) {
		return nil, ErrNeedsRole
	}
	steps, err := decodeProgress(c.Progress)
	if err != nil {
		return nil, err
	}
	rollout := &Rollout{Canary: true}
	var edits []Edit
	for i := range p.Resources {
		r := &p.Resources[i]
		j := slices.IndexFunc(steps.Steps, func(s StepProgress) bool { return s.Ref == r.Ref && s.State == StepDone })
		if j < 0 {
			continue
		}
		original, err := e.openSSHKeys(ctx, c.ID, r)
		if err != nil {
			return nil, err
		}
		u := r.SSHKeys
		m := &v1.PlanSshKeyRotationRequest{Account: u.Account}
		if u.Added != nil {
			m.Remove = u.Added.Fingerprint
		}
		ask := &wire.SshKeyRotation{Operation: "undo", Request: m, Add: original.Remove, Reviewed: &v1.HostSshKeys{BeforeHash: steps.Steps[j].SSHKeys.GetHash()}}
		ed, err := e.previewSSH(ctx, r.Ref.Scope, u.Host, ask)
		if err != nil {
			return nil, fault.New(ErrCantUndo, "%s: %v", u.Host, err)
		}
		rollout.Servers = append(rollout.Servers, r.Ref.Scope)
		edits = append(edits, ed)
	}
	return e.propose(ctx, Proposal{Summary: "Undo: " + c.Summary, SummaryMessage: wrappedSummary(changesummary.Undo, p), Actor: by.Actor, Via: by.Via, Edits: edits, Rollout: rollout}, c.ID, true)
}

func (e *Engine) saveSSHStep(ctx context.Context, c store.Change, i int, state StepState, message string, d *v1.SshKeyProgress, q *wire.SshKeyRotation) error {
	_, u := e.step(c.ID, i, state, message)
	if u == nil {
		return errors.New("missing SSH step progress")
	}
	e.pmu.Lock()
	e.live[c.ID].Steps[i].SSHKeys = d
	u.Step.SSHKeys = d
	e.pmu.Unlock()
	p := e.progress(c.ID)
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		plan := q.Reviewed
		if q.Operation == "retry" || q.Operation == "release" {
			phase := cmp.Or(d.GetRecoveryPhase(), d.GetPhase(), "unknown")
			if err := e.recordSSHEvent(ctx, tx, c, u.Step.Server, "ssh.key_manage", q.Operation+" "+phase); err != nil {
				return err
			}
		}
		keptPermanent := d.GetPhase() == "released" && d.RecoveryPhase == "permanent"
		if plan.Added != nil && (state == StepDone || keptPermanent) {
			if err := e.recordSSHEvent(ctx, tx, c, u.Step.Server, "ssh.key_add", plan.Account+" "+plan.Added.Fingerprint); err != nil {
				return err
			}
		}
		if plan.Removed != nil && state == StepDone {
			if err := e.recordSSHEvent(ctx, tx, c, u.Step.Server, "ssh.key_remove", plan.Account+" "+plan.Removed.Fingerprint); err != nil {
				return err
			}
		}
		return writeProgress(ctx, tx, c.ID, p, e.now())
	})
	if err == nil {
		e.announce(c.ID, u)
	}
	return err
}

func (e *Engine) recordSSHEvent(ctx context.Context, tx *store.RevisionTx, c store.Change, server, action, detail string) error {
	return tx.RecordEvent(ctx, store.Event{
		ID: id.New(id.Event), At: e.now(), Actor: c.AppliedBy, Surface: c.AppliedVia,
		Action: action, Target: server, Subject: c.ID, Detail: detail,
	})
}

func rotationControl(change, server string) string { return "ssh.rotation." + change + "." + server }

// ManageSSHKeys durably requests cancellation. Only the step runner dispatches
// writes, so cancellation cannot race a second writer past committed.
func (e *Engine) ManageSSHKeys(ctx context.Context, change, server, action string) error {
	return e.db.Update(ctx, func(tx *store.Tx) error {
		c, err := tx.GetChange(ctx, change)
		if err != nil {
			return err
		}
		if c.State != store.ChangeApplying || !readPlan(c).plan.HasSSHKeys() {
			return fault.New(ErrInvalid, "choose a running SSH key change")
		}
		switch action {
		case "stop":
			server = ""
		case "skip":
			p, err := decodeProgress(c.Progress)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(p.Steps, func(s StepProgress) bool { return s.Server == server && s.State == StepWaiting }) {
				return fault.New(ErrInvalid, "choose a server waiting for a login")
			}
		default:
			return fault.New(ErrInvalid, "choose skip or stop")
		}
		return tx.PutSetting(ctx, rotationControl(change, server), []byte(action))
	})
}

// RecoverSSHKeys asks the agent to reconcile the sealed step. A failed abort
// may have left no progress in control, so only the agent knows what it holds.
// Keep the original rollout failed: recovery never restarts later waves.
func (e *Engine) RecoverSSHKeys(ctx context.Context, change, server, action string, by By) error {
	if !installAdmin(ctx) {
		return ErrNeedsRole
	}
	if action != "retry" && action != "release" {
		return fault.New(ErrInvalid, "choose Retry or Release")
	}
	if !e.enter() {
		return ErrStopping
	}
	defer e.exit()
	if !e.own(change) {
		return ErrBusy
	}
	defer e.letGo(ctx, change)
	var c store.Change
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		c, err = tx.GetChange(ctx, change)
		return err
	}); err != nil {
		return err
	}
	plan, err := DecodePlan(c.Plan)
	if err != nil {
		return err
	}
	progress, err := decodeProgress(c.Progress)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(progress.Steps, func(s StepProgress) bool { return s.Server == server && s.Ref.Kind == host.Kind })
	j := slices.IndexFunc(plan.Resources, func(r ResourcePlan) bool { return r.Ref.Scope == server && r.SSHKeys != nil })
	if c.State != store.ChangeFailed || i < 0 || j < 0 {
		return fault.New(ErrInvalid, "choose a failed SSH key change on this server")
	}
	step := progress.Steps[i]
	q, err := e.openSSHKeys(ctx, change, &plan.Resources[j])
	if err != nil {
		return err
	}
	if step.State == StepDone && step.SSHKeys.GetPhase() == "removed" {
		// A lost acknowledgement must not write another audit event.
		q.Operation = "ack"
		_, err = e.sshCall(ctx, server, q)
		return err
	}
	if step.State != StepFailed {
		return fault.New(ErrInvalid, "choose a failed SSH key step")
	}
	q.Operation = action
	res, err := e.sshCall(ctx, server, q)
	d := res.GetProgress()
	if step.SSHKeys.GetPhase() == "released" && (err != nil || d.GetPhase() == "released") {
		// Replaying an already recorded release cannot add another key event.
		return err
	}
	// Record the decision and its effect atomically even if the caller left.
	ctx = context.WithoutCancel(ctx)
	c.AppliedBy, c.AppliedVia = by.Actor, by.Via
	e.track(change, progress)
	if err != nil || d.GetPhase() != "released" && d.GetPhase() != "removed" {
		message := sshFailure(d, err)
		if d == nil {
			d = step.SSHKeys
		}
		if saveErr := e.saveSSHStep(ctx, c, i, StepFailed, message, d, q); saveErr != nil {
			return saveErr
		}
		return fault.New(ErrInvalid, "%s", message)
	}
	if d.RecoveryPhase == "" {
		d.RecoveryPhase = step.SSHKeys.GetPhase()
	}
	if d.GetPhase() == "released" {
		message := "Reservation released. Dockwell kept the old key"
		if q.Reviewed.Added != nil {
			switch d.RecoveryPhase {
			case "permanent":
				message = "Reservation released. The new key is permanent and the old key remains"
			case "committed":
				message = "Reservation released. The old key remains and the new key keeps its original expiry"
			}
		}
		return e.saveSSHStep(ctx, c, i, StepFailed, message, d, q)
	}
	message := "SSH keys updated after retry"
	if action == "release" {
		message = "The old SSH key was already removed"
	}
	if err := e.saveSSHStep(ctx, c, i, StepDone, message, d, q); err != nil {
		return err
	}
	q.Operation = "ack"
	_, err = e.sshCall(ctx, server, q)
	return err
}

func sshFailure(d *v1.SshKeyProgress, err error) string {
	if d.GetProblem() != "" {
		return d.Problem
	}
	if errors.Is(err, resource.ErrNotConnected) || errors.Is(err, resource.ErrLost) {
		return "The server’s agent is not connected. Reconnect it and try again"
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		if plain, _ := resource.Explain(err); plain != "" {
			return plain
		}
	}
	switch d.GetPhase() {
	case "committed", "permanent":
		return "The final SSH check failed. The account is reserved. Check authorized_keys and login rules, then choose Retry or Release in the server’s SSH keys"
	case "expired":
		return "The login window closed. Dockwell kept the old key. Review the keys and plan again"
	case "failed":
		return "sshd did not accept the new key. Dockwell backed it out. Check the SSH listener and account login rules, then plan again"
	}
	return "Dockwell could not finish the SSH key change. Check the account’s login rules and authorized_keys before planning again"
}

func (e *Engine) sshDecision(ctx context.Context, change, server string) (string, error) {
	var action string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, key := range []string{"", server} {
			raw, err := tx.GetSetting(ctx, rotationControl(change, key))
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			action = string(raw)
			break
		}
		return nil
	})
	return action, err
}

func (e *Engine) runSSHKeys(ctx context.Context, c store.Change, p *Plan) error {
	life, cancel := e.calling(ctx)
	defer cancel()
	progress := func() *Progress { return e.progress(c.ID) }
	steps := progress().Steps
	waves := p.Waves
	if waves == nil {
		waves = &Waves{Order: [][]string{serversOf(p)}}
	}
	requests := map[string]*wire.SshKeyRotation{}
	failures := map[string]error{}
	for i := range p.Resources {
		r := &p.Resources[i]
		q, err := e.openSSHKeys(ctx, c.ID, r)
		if err != nil {
			return err
		}
		requests[r.Ref.Scope] = q
	}
	failed := slices.ContainsFunc(steps, func(s StepProgress) bool { return s.State == StepFailed })
	for n, wave := range waves.Order {
		if end := waves.endedBefore(n+1, progress()); !end.IsZero() && waves.Pause > 0 && !e.pauseUntil(life, end.Add(waves.Pause)) {
			return ErrInterrupted
		}
		for {
			waiting := false
			for _, server := range wave {
				i := slices.IndexFunc(steps, func(s StepProgress) bool { return s.Server == server })
				if i < 0 || requests[server] == nil {
					return errors.New("the SSH wave has no reviewed step")
				}
				s := progress().Steps[i]
				q := requests[server]
				if s.State.Final() {
					// Resume the gap between committing the audit and sending ack.
					if s.State == StepDone && s.SSHKeys.GetPhase() == "removed" && q.Operation != "ack" {
						if err := e.ackSSHRemoval(life, server, q); err != nil {
							return err
						}
					}
					continue
				}
				action, err := e.sshDecision(life, c.ID, server)
				if err != nil {
					return err
				}
				stop := action == "stop" || failed && !waves.KeepGoing
				if stop || action == "skip" {
					q.Operation = "cancel"
					if s.State == StepQueued {
						state := StepSkipped
						if action == "stop" && !failed {
							state = StepFailed
							failed = true
						}
						if err := e.saveSSHStep(ctx, c, i, state, "SSH key rotation stopped", nil, q); err != nil {
							return err
						}
						continue
					}
				}
				if s.State == StepQueued {
					if err := e.saveSSHStep(ctx, c, i, StepRunning, "Checking authorized_keys", nil, q); err != nil {
						return err
					}
				}
				res, err := e.sshCall(life, server, q)
				if e.isStopping() || life.Err() != nil {
					return ErrInterrupted
				}
				if errors.Is(err, resource.ErrNotConnected) || errors.Is(err, resource.ErrLost) {
					waiting = true
					continue
				}
				if err != nil && q.Operation != "abort" {
					// A final transport error can follow a write. Reconcile the
					// exact receipt before deciding whether this step failed.
					failures[server] = err
					q.Operation = "abort"
					res, err = e.sshCall(life, server, q)
					if e.isStopping() || life.Err() != nil {
						return ErrInterrupted
					}
					if errors.Is(err, resource.ErrNotConnected) || errors.Is(err, resource.ErrLost) {
						waiting = true
						continue
					}
				}
				d := res.GetProgress()
				state, message := StepDone, "SSH keys updated"
				switch {
				case err != nil:
					state, message = StepFailed, sshFailure(d, err)
				case d.GetPhase() == "waiting":
					waiting = true
					if proto.Equal(s.SSHKeys, d) {
						continue
					}
					state, message = StepWaiting, "Sign in with the kept SSH key"
				case d.GetPhase() == "cancelled" && q.Operation == "cancel" && action != "stop":
					state, message = StepSkipped, "SSH key rotation skipped"
				case d.GetPhase() != "removed" && d.GetPhase() != "done":
					state, message = StepFailed, sshFailure(d, failures[server])
					if action == "stop" && d.GetPhase() == "cancelled" && d.Problem == "" && failures[server] == nil {
						message = "SSH key rotation stopped. Review the keys to start a new change"
					}
				}
				if state == StepFailed {
					failed = true
				}
				if err := e.saveSSHStep(ctx, c, i, state, message, d, q); err != nil {
					return err
				}
				if state == StepDone && d.GetPhase() == "removed" {
					if err := e.ackSSHRemoval(life, server, q); err != nil {
						return err
					}
				}
			}
			if !waiting {
				break
			}
			if !e.pauseUntil(life, e.now().Add(2*time.Second)) {
				return ErrInterrupted
			}
		}
	}
	if failed {
		return e.failGoneOn(ctx, c, nil)
	}
	if err := e.finishWith(ctx, c, store.ChangeApplied, "", "change.applied", progress(), nil, nil); err != nil {
		return err
	}
	e.published(c.ID, store.ChangeApplied)
	return nil
}

// Only acknowledge after the step and its audit are durable. A lost reply
// can safely be retried without applying the step or recording it again.
func (e *Engine) ackSSHRemoval(ctx context.Context, server string, q *wire.SshKeyRotation) error {
	q.Operation = "ack"
	for {
		_, err := e.sshCall(ctx, server, q)
		if err == nil {
			return nil
		}
		if !errors.Is(err, resource.ErrNotConnected) && !errors.Is(err, resource.ErrLost) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if !e.pauseUntil(ctx, e.now().Add(2*time.Second)) {
			return ErrInterrupted
		}
	}
}
