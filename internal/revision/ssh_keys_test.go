// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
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
	return &wire.SshKeyResult{Rotation: &wire.SshKeyRotation{Reviewed: &v1.HostSshKeys{Account: "deploy", Mode: "replace", BeforeHash: "before", Challenge: "challenge", Added: &v1.SshKey{Fingerprint: "new"}, Removed: &v1.SshKey{Fingerprint: "old"}}, Remove: [][]byte{[]byte(original)}}}, nil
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
