// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"testing"

	wire "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

type keyAgent struct {
	resource.Agent
	t *testing.T
}

func (a keyAgent) RotateSSHKeys(_ context.Context, ref resource.Ref, q *wire.SshKeyRotation) (*wire.SshKeyResult, error) {
	const original = "command=\"preserve exactly\" ssh-ed25519 old comment\n"
	if q.Change != "" {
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
	for _, id := range ids {
		f[id].agent = keyAgent{f[id].agent, t}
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
}

type interruptedKeyAgent struct {
	keyAgent
	aborted, acknowledged bool
}

func (a *interruptedKeyAgent) RotateSSHKeys(ctx context.Context, ref resource.Ref, q *wire.SshKeyRotation) (*wire.SshKeyResult, error) {
	if q.Change == "" {
		return a.keyAgent.RotateSSHKeys(ctx, ref, q)
	}
	phase := "removed"
	switch q.Operation {
	case "abort":
		a.aborted = true
		phase = "permanent"
	case "retry":
	case "ack":
		a.acknowledged = true
	case "release":
		phase = "released"
	default:
		return nil, errors.New("raw internal failure")
	}
	return &wire.SshKeyResult{Progress: &v1.SshKeyProgress{Phase: phase, Hash: "after"}}, nil
}

func TestSSHKeyFailureAndRecoveryAudit(t *testing.T) {
	for _, action := range []string{"retry", "release"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			const server = "srv_A"
			e, f, db := setupFleet(t, store.SQLite, map[string]float64{server: .7})
			a := &interruptedKeyAgent{keyAgent: keyAgent{f[server].agent, t}}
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
			recoverStep := func() {
				t.Helper()
				if err := e.RecoverSSHKeys(ctx, p.Change, server, action, By{Actor: "usr_recovery", Via: "panel"}); err != nil {
					t.Fatal(err)
				}
			}
			recoverStep()
			if action == "retry" {
				if !a.acknowledged {
					t.Fatal("did not acknowledge removal")
				}
				recoverStep()
			}
			if err := db.View(ctx, func(tx *store.Tx) error {
				events, err := tx.ListEvents(ctx, 100)
				count := 0
				for _, event := range events {
					if event.Subject == p.Change && event.Action == "ssh.key_remove" {
						count++
						if event.Target != server || event.Detail != "deploy old" || event.Actor != "usr_recovery" {
							t.Fatalf("wrong recovery event: %+v", event)
						}
					}
				}
				if action == "retry" && count != 1 || action == "release" && count != 0 {
					t.Fatalf("%d removal events after %s", count, action)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
