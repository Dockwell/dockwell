// SPDX-License-Identifier: AGPL-3.0-only

package access

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/resource"
)

type ufwFixture struct {
	table   *table
	base    *nftables.UFW
	rule    *dockwellv1.DockwellFirewallRule
	changes []bool
	fail    bool
}

func (u *ufwFixture) Inspect(context.Context) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error) {
	return u.base, []*dockwellv1.DockwellFirewallRule{u.rule}, nil
}

func (u *ufwFixture) SetUFW(_ context.Context, _ *nftables.UFW, enable bool) error {
	if u.table.current().UFW == nil {
		return errors.New("ufw switched without the complete replacement")
	}
	u.changes = append(u.changes, enable)
	if u.fail && !enable {
		return errors.New("injected failure after disabling ufw")
	}
	return nil
}

func TestUFWKeepAndUndoSwitchInSafeOrder(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "keep and undo"
		if fail {
			name = "roll back a failed switch"
		}
		t.Run(name, func(t *testing.T) {
			tbl := &table{}
			ufw := &ufwFixture{
				table: tbl, base: &nftables.UFW{Evidence: "known", Files: "same"}, fail: fail,
				rule: &dockwellv1.DockwellFirewallRule{Name: "ufw-001", Rule: &resourcev1.FirewallRule{
					Port: 22, Protocol: resourcev1.Protocol_PROTOCOL_TCP, Action: resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW,
				}},
			}
			m := start(t, t.TempDir(), tbl, &sessions{}, time.Minute, func(m *Manager) {
				m.UFW, m.DeadMan = ufw, &notes{tbl: tbl}
			})
			rule, policy := ufw.rule.GetRule(), &resourcev1.FirewallPolicy{DenyEverythingElse: true, UfwEvidence: "known"}
			ctx := func(change, undo string, last bool) context.Context {
				return resource.WithDeploy(t.Context(), resource.Deploy{Change: change, LastAccess: last, Undoes: undo})
			}
			if err := m.Put(ctx("takeover", "", false), ufw.rule.GetName(), rule); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			awaitKeep := func(change string) {
				t.Helper()
				deadline := time.After(time.Second)
				for {
					m.mu.Lock()
					ready := m.waiting != nil && m.waiting.change == change && m.waiting.announced
					m.mu.Unlock()
					if ready {
						return
					}
					select {
					case err := <-result:
						t.Fatalf("%s ended before Keep: %v", change, err)
					case <-deadline:
						t.Fatalf("%s did not reach Keep", change)
					case <-time.After(time.Millisecond):
					}
				}
			}
			go func() { result <- m.PutPolicy(ctx("takeover", "", true), policy) }()
			awaitKeep("takeover")
			if tbl.current().UFW == nil || len(ufw.changes) != 0 {
				t.Fatal("replacement was not staged independently before Keep")
			}
			verdict := m.Confirm(t.Context(), "takeover")
			if fail {
				if err := <-result; err == nil || verdict != resource.AccessRolledBack {
					t.Fatalf("failed cutover gave %v, %v", verdict, err)
				}
				if !slices.Equal(ufw.changes, []bool{false, true}) || m.Applied().Live != nil {
					t.Fatalf("ufw wasn't restored before cleanup: %v, %v", ufw.changes, m.Applied().Live)
				}
				return
			}
			if err := <-result; err != nil || verdict != resource.AccessKept {
				t.Fatalf("takeover gave %v, %v", verdict, err)
			}
			if err := m.DeletePolicy(ctx("undo", "takeover", false)); err != nil {
				t.Fatal(err)
			}
			go func() { result <- m.Delete(ctx("undo", "takeover", true), ufw.rule.GetName()) }()
			awaitKeep("undo")
			if tbl.current().UFW == nil || !slices.Equal(ufw.changes, []bool{false}) {
				t.Fatal("the undo removed the replacement before ufw returned")
			}
			verdict = m.Confirm(t.Context(), "undo")
			if err := <-result; err != nil || verdict != resource.AccessKept {
				t.Fatalf("undo gave %v, %v", verdict, err)
			}
			if !slices.Equal(ufw.changes, []bool{false, true}) || len(m.Applied().Rules) != 0 || tbl.current().UFW != nil {
				t.Fatalf("undo did not restore ufw and remove its imported rules: %v", ufw.changes)
			}
		})
	}
}

func TestUFWRestartRestoresTheOriginalFilterBeforeDeletingTheReplacement(t *testing.T) {
	dir := t.TempDir()
	tbl := &table{}
	base := &nftables.UFW{Evidence: "known", Files: "same"}
	if _, err := tbl.Load(t.Context(), nftables.Table{UFW: base}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(filepath.Join(dir, "ufw-switch.json"), ufwSwitch{Wait: "uncommitted", Policy: base}); err != nil {
		t.Fatal(err)
	}
	ufw := &ufwFixture{table: tbl, base: base}
	m := start(t, dir, tbl, &sessions{}, time.Minute, func(m *Manager) { m.UFW = ufw })
	if !slices.Equal(ufw.changes, []bool{true}) || m.Applied().Live != nil || tbl.current().UFW != nil {
		t.Fatalf("startup did not restore the original ufw policy: %v", ufw.changes)
	}
	if _, err := os.Stat(m.ufwJournal()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the completed switch journal still exists: %v", err)
	}
}
