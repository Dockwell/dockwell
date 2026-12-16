// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	wire "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

type keyAgent struct {
	resource.Agent
	t   *testing.T
	ack func(change, server string)
}

func (a keyAgent) RotateSSHKeys(_ context.Context, ref resource.Ref, q *wire.SshKeyRotation) (*wire.SshKeyResult, error) {
	const original = "command=\"preserve exactly\" ssh-ed25519 old comment\n"
	if q.Change != "" {
		if q.Operation == "ack" && a.ack != nil {
			a.ack(q.Change, ref.Scope)
		}
		if q.Step != ref.Scope {
			a.t.Error("wrong SSH step")
		}
		return &wire.SshKeyResult{Progress: &v1.SshKeyProgress{Phase: "removed", Hash: "after"}}, nil
	}
	if q.Operation == "undo" && (q.Reviewed.BeforeHash != "after" || !bytes.Equal(bytes.Join(q.Add, nil), []byte(original))) {
		a.t.Error("undo lost exact lines or hash")
	}
	return &wire.SshKeyResult{Rotation: &wire.SshKeyRotation{Reviewed: &v1.HostSshKeys{Account: "deploy", Mode: "replace", Address: "192.0.2.15", BeforeHash: "before", Challenge: "challenge", Added: &v1.SshKey{Fingerprint: "new"}, Removed: &v1.SshKey{Fingerprint: "old"}}, Remove: [][]byte{[]byte(original)}}}, nil
}

func TestSSHKeyHostChangeAndUndo(t *testing.T) {
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": .7, "srv_B": .8})
	ids := []string{"srv_A", "srv_B"}
	var edits []Edit
	acks := 0
	ack := func(change, server string) {
		acks++
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			events, err := tx.ListEvents(t.Context(), 100)
			for _, event := range events {
				if event.Subject == change && event.Target == server && event.Action == "ssh.key_remove" {
					return err
				}
			}
			return errors.New("acknowledged removal before recording it")
		}); err != nil {
			t.Error(err)
		}
	}
	for _, id := range ids {
		f[id].agent = keyAgent{f[id].agent, t, ack}
		ed, err := e.PreviewSSHKeys(t.Context(), id, "web", &v1.PlanSshKeyRotationRequest{Account: "deploy"})
		if err != nil {
			t.Fatal(err)
		}
		edits = append(edits, ed)
	}
	p, err := e.Propose(t.Context(), Proposal{Actor: "usr_test", Summary: "Replace a key", Rollout: &Rollout{Servers: ids, Canary: true}, Edits: edits})
	if err != nil {
		t.Fatal(err)
	}
	if !p.AsGoodAsRoot() || len(p.Waves.Order) != 2 || p.Revisions != 0 || bytes.Contains(stored(t, db, p.Change).Plan, []byte("preserve exactly")) {
		t.Fatalf("unsafe plan: %+v", p)
	}
	apply(t, e, p)
	undo, err := e.Undo(t.Context(), p.Change, By{Actor: "usr_test"})
	if err != nil {
		t.Fatal(err)
	}
	if undo.Change == p.Change || undo.Fingerprint == p.Fingerprint || !undo.HasSSHKeys() {
		t.Fatal("no new reviewed undo")
	}
	apply(t, e, undo)
	if acks != 2*len(ids) {
		t.Fatalf("expected an acknowledgement per removal, got %d", acks)
	}
}

type interruptedKeyAgent struct {
	keyAgent
	aborted, acknowledged bool
	phase                 string
	abortFails            bool
	recoveryErr           error
}

func (a *interruptedKeyAgent) RotateSSHKeys(ctx context.Context, ref resource.Ref, q *wire.SshKeyRotation) (*wire.SshKeyResult, error) {
	if q.Change == "" {
		return a.keyAgent.RotateSSHKeys(ctx, ref, q)
	}
	phase := "removed"
	switch q.Operation {
	case "abort":
		a.aborted = true
		if a.abortFails {
			return nil, errors.New("Cannot read SSH receipt")
		}
		phase = a.phase
	case "retry":
		if a.recoveryErr != nil {
			return nil, a.recoveryErr
		}
	case "ack":
		a.acknowledged = true
	case "release":
		if a.phase != "removed" {
			phase = "released"
		}
	default:
		if a.abortFails {
			return nil, context.DeadlineExceeded
		}
		return nil, resource.Plainly("Login rules changed", errors.New("raw internal failure"))
	}
	d := &v1.SshKeyProgress{Phase: phase, Hash: "after"}
	if q.Operation == "release" || q.Operation == "retry" {
		d.RecoveryPhase = a.phase
	}
	return &wire.SshKeyResult{Progress: d}, nil
}

func TestSSHKeyFailureAndRecoveryAudit(t *testing.T) {
	for _, tc := range []struct {
		action, phase, message string
		abortFails             bool
		recoveryErr            error
		adds, removes          int
	}{
		{"retry", "permanent", "updated after retry", false, nil, 1, 1},
		{"release", "permanent", "new key is permanent", false, nil, 1, 0},
		{"release", "committed", "original expiry", true, nil, 0, 0},
		{"retry", "committed", "updated after retry", true, nil, 1, 1},
		{"release", "removed", "already removed", true, nil, 1, 1},
		{"retry", "permanent", "not connected", false, resource.ErrNotConnected, 0, 0},
		{"retry", "committed", "The temporary key expired", false, errors.New("The temporary key expired"), 0, 0},
	} {
		t.Run(tc.action+"-"+tc.phase+"-"+tc.message, func(t *testing.T) {
			ctx := t.Context()
			const server = "srv_A"
			e, f, db := setupFleet(t, store.SQLite, map[string]float64{server: .7})
			a := &interruptedKeyAgent{keyAgent: keyAgent{f[server].agent, t, nil}, phase: tc.phase, abortFails: tc.abortFails, recoveryErr: tc.recoveryErr}
			f[server].agent = a
			if err := db.Update(ctx, func(tx *store.Tx) error {
				return tx.PutSetting(ctx, store.SettingPublicAddress(server), []byte(`{"ipv4":{"address":"203.0.113.7"}}`))
			}); err != nil {
				t.Fatal(err)
			}
			ed, err := e.PreviewSSHKeys(ctx, server, "web", &v1.PlanSshKeyRotationRequest{Account: "deploy"})
			if err != nil || ed.SSHKeys.Plan.Address != "203.0.113.7" || ed.SSHKeys.Plan.Host != "web" {
				t.Fatalf("proof destination: %v, %v", ed, err)
			}
			p, err := e.Propose(ctx, Proposal{Actor: "usr_test", Summary: "Replace", Edits: []Edit{ed}})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Apply(ctx, p.Change); err == nil || !a.aborted {
				t.Fatalf("did not tell agent about failure: %v", err)
			}
			failed := stored(t, db, p.Change)
			if failed.State != store.ChangeFailed || bytes.Contains(failed.Progress, []byte("raw internal")) {
				t.Fatalf("failed step: %s", failed.Progress)
			}
			initial := "Login rules changed"
			if tc.abortFails {
				initial = "Cannot read SSH receipt"
			}
			if !bytes.Contains(failed.Progress, []byte(initial)) {
				t.Fatalf("lost first diagnostic: %s", failed.Progress)
			}
			recoverStep := func() {
				t.Helper()
				err := e.RecoverSSHKeys(ctx, p.Change, server, tc.action, By{Actor: "usr_recovery", Via: "panel"})
				if tc.recoveryErr == nil && err != nil || tc.recoveryErr != nil && (err == nil || !strings.Contains(err.Error(), tc.message)) {
					t.Fatalf("recovery: %v", err)
				}
			}
			recoverStep()
			updated := stored(t, db, p.Change)
			if updated.State != store.ChangeFailed || !bytes.Contains(updated.Progress, []byte(tc.message)) {
				t.Fatalf("progress after decision: %s", updated.Progress)
			}
			if a.acknowledged != (tc.removes == 1) {
				t.Fatal("incorrect acknowledgement")
			}
			if tc.recoveryErr == nil {
				recoverStep() // replay a lost acknowledgement or Release response
			}
			if err := db.View(ctx, func(tx *store.Tx) error {
				events, err := tx.ListEvents(ctx, 100)
				counts := map[string]int{}
				details := map[string]string{"ssh.key_manage": tc.action + " " + tc.phase, "ssh.key_add": "deploy new", "ssh.key_remove": "deploy old"}
				for _, event := range events {
					if event.Subject != p.Change || details[event.Action] == "" {
						continue
					}
					counts[event.Action]++
					if event.Target != server || event.Detail != details[event.Action] || event.Actor != "usr_recovery" || event.Surface != "panel" {
						t.Fatalf("wrong recovery event: %+v", event)
					}
				}
				if counts["ssh.key_manage"] != 1 || counts["ssh.key_add"] != tc.adds || counts["ssh.key_remove"] != tc.removes {
					t.Fatalf("unexpected events: %v", counts)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSSHKeyFailurePreservesProblem(t *testing.T) {
	for _, phase := range []string{"failed", "cancelled", "expired", "committed", "permanent"} {
		const problem = "sshd rejected the new key on port 2222"
		if got := sshFailure(&v1.SshKeyProgress{Phase: phase, Problem: problem}, nil); got != problem {
			t.Errorf("%s: got %q", phase, got)
		}
	}
}
