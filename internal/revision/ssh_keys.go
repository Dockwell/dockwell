// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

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

func (e *Engine) saveSSHStep(ctx context.Context, c store.Change, i int, state StepState, message string, d *v1.SshKeyProgress, plan *v1.HostSshKeys) error {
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
		if state == StepDone {
			for action, k := range map[string]*v1.SshKey{"ssh.key_add": plan.Added, "ssh.key_remove": plan.Removed} {
				if k == nil {
					continue
				}
				if err := tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: e.now(), Actor: c.AppliedBy, Surface: c.AppliedVia, Action: action, Target: u.Step.Server, Subject: c.ID, Detail: plan.Account + " " + k.Fingerprint}); err != nil {
					return err
				}
			}
		}
		return writeProgress(ctx, tx, c.ID, p, e.now())
	})
	if err == nil {
		e.announce(c.ID, u)
	}
	return err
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
				if s.State.Final() {
					continue
				}
				q := requests[server]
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
						if err := e.saveSSHStep(ctx, c, i, state, "SSH key rotation stopped", nil, q.Reviewed); err != nil {
							return err
						}
						continue
					}
				}
				if s.State == StepQueued {
					if err := e.saveSSHStep(ctx, c, i, StepRunning, "Checking authorized_keys", nil, q.Reviewed); err != nil {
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
				d := res.GetProgress()
				state, message := StepDone, "SSH keys updated"
				switch {
				case err != nil:
					state, message = StepFailed, err.Error()
				case d.GetPhase() == "waiting":
					waiting = true
					if proto.Equal(s.SSHKeys, d) {
						continue
					}
					state, message = StepWaiting, "Sign in with the kept SSH key"
				case d.GetPhase() == "cancelled" && action != "stop":
					state, message = StepSkipped, "SSH key rotation skipped"
				case d.GetPhase() != "removed" && d.GetPhase() != "done":
					state, message = StepFailed, fmt.Sprintf("SSH key rotation %s. %s", d.GetPhase(), d.GetProblem())
				}
				if state == StepFailed {
					failed = true
				}
				if err := e.saveSSHStep(ctx, c, i, state, message, d, q.Reviewed); err != nil {
					return err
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
