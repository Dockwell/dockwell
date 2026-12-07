// SPDX-License-Identifier: AGPL-3.0-only

package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"google.golang.org/protobuf/proto"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/resource"
)

// UFWBackend reads the live ufw policy and switches the package's firewall.
type UFWBackend interface {
	Inspect(context.Context) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error)
	SetUFW(context.Context, *nftables.UFW, bool) error
}

// UFWPreview reports the outcome of checking the live firewall on this agent.
func (m *Manager) UFWPreview(ctx context.Context) *dockwellv1.UfwTakeover {
	if m.UFW == nil {
		return nil
	}
	if m.DeadMan == nil {
		return &dockwellv1.UfwTakeover{BlockedBy: "The server could not arm its independent firewall rollback."}
	}
	m.mu.Lock()
	ready, unusable := m.probed && m.unrestored == nil, m.unusable
	empty := m.confirmed.empty() && m.confirmed.SSH == nil
	waiting := m.waiting != nil
	m.mu.Unlock()
	if !ready {
		if unusable != nil {
			return &dockwellv1.UfwTakeover{BlockedBy: unusable.Error()}
		}
		return &dockwellv1.UfwTakeover{BlockedBy: "The agent's firewall is not ready."}
	}
	if !empty || waiting {
		return &dockwellv1.UfwTakeover{BlockedBy: "This server already has Dockwell firewall or SSH access settings."}
	}
	base, rules, err := m.UFW.Inspect(ctx)
	if err != nil {
		return &dockwellv1.UfwTakeover{BlockedBy: err.Error()}
	}
	return &dockwellv1.UfwTakeover{Evidence: base.Evidence, Rules: rules}
}

// checkUFW attaches the host-local policy when an access change first takes
// it over. The resource spec carries a fingerprint only.
func (m *Manager) checkUFW(ctx context.Context, old state, next *state, deploy resource.Deploy) error {
	was, target := old.Policy.GetUfwEvidence(), next.Policy.GetUfwEvidence()
	if target == was {
		return nil
	}
	if target == "" {
		if deploy.Undoes == "" {
			return errors.New("restore ufw by undoing the takeover in Activity")
		}
		next.UFW = nil
		return nil
	}
	if m.UFW == nil || m.DeadMan == nil || was != "" || !deploy.LastAccess || !m.confirmed.empty() ||
		m.confirmed.SSH != nil {
		return errors.New("ufw takeover needs its own change with the imported rules and policy")
	}
	base, rules, err := m.UFW.Inspect(ctx)
	if err != nil {
		return err
	}
	if target != base.Evidence {
		return errors.New("ufw changed since this plan was reviewed. Review the new rules")
	}
	if err := checkUFWRules(*next, rules); err != nil {
		return err
	}
	next.UFW = base
	return nil
}

func checkUFWRules(next state, rules []*dockwellv1.DockwellFirewallRule) error {
	if len(next.Rules) != len(rules) {
		return errors.New("the plan's rules differ from ufw's rules")
	}
	for _, rule := range rules {
		if !proto.Equal(rule.GetRule(), next.Rules[rule.GetName()]) {
			return fmt.Errorf("the plan's %s differs from the live ufw rule", rule.GetName())
		}
	}
	return nil
}

type ufwSwitch struct {
	Wait   string
	Policy *nftables.UFW
	Enable bool
}

func (m *Manager) ufwJournal() string { return filepath.Join(m.Dir, "ufw-switch.json") }

// switchUFWLocked runs at Keep, after the candidate table has been verified
// and the operator has checked reachability. An undo holds the replacement
// live until ufw is back. In both directions the dead man's table is the
// equivalent replacement throughout the switch.
func (m *Manager) switchUFWLocked(ctx context.Context, next confirmedState) error {
	was, target := m.confirmed.UFW, next.UFW
	if (was == nil) == (target == nil) {
		return nil
	}
	if m.UFW == nil {
		return errors.New("this agent cannot switch ufw")
	}
	ctx = context.WithoutCancel(ctx)
	change := ufwSwitch{Wait: next.wait, Policy: target, Enable: target == nil}
	if change.Enable {
		for _, name := range slices.Sorted(maps.Keys(next.Rules)) {
			if slices.Contains(was.Imported, name) {
				return fmt.Errorf("undo must remove the imported rule %s", name)
			}
			if isDeny(next.Rules[name]) {
				return fmt.Errorf("%s could start blocking forwarded traffic after undo. Remove that rule first", name)
			}
		}
		change.Policy = was
	} else {
		live, rules, err := m.UFW.Inspect(ctx)
		if err != nil {
			return err
		}
		if live.Evidence != target.Evidence {
			return errors.New("ufw changed while the takeover waited for Keep")
		}
		if err := checkUFWRules(next.state, rules); err != nil {
			return err
		}
	}
	if err := writeJSON(m.ufwJournal(), change); err != nil {
		return err
	}
	if !change.Enable {
		// The replacement must also hold if the agent or machine stops
		// after ufw writes ENABLED=no and before the revision is committed.
		script, err := next.table.Script()
		if err != nil {
			return err
		}
		if err := writeFile(filepath.Join(m.Dir, "confirmed.nft"), []byte(script)); err != nil {
			return err
		}
		if err := writeFile(m.deadManFile(), []byte(script)); err != nil {
			return err
		}
		dir, err := os.Open(m.Dir)
		if err != nil {
			return err
		}
		err = dir.Sync()
		_ = dir.Close()
		if err != nil {
			return err
		}
		if err := m.DeadMan.Arm(ctx, m.deadManFile(), m.timer()+deadManGrace); err != nil {
			return err
		}
		if _, err := m.Table.Load(ctx, next.table); err != nil {
			return err
		}
	}
	if err := m.UFW.SetUFW(ctx, change.Policy, change.Enable); err != nil {
		return err
	}
	if change.Enable {
		loaded, err := m.Table.Load(ctx, next.table)
		m.skipped(ctx, loaded)
		return err
	}
	return nil
}

func (m *Manager) removeUFWSwitch() error {
	if err := os.Remove(m.ufwJournal()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// recoverUFWLocked restores ownership before the ordinary rollback removes a
// replacement table. A previously committed switch can safely clear its log.
func (m *Manager) recoverUFWLocked(ctx context.Context) error {
	var change ufwSwitch
	if err := readJSON(m.ufwJournal(), &change, json.Unmarshal); err != nil {
		return err
	}
	if change.Wait == "" {
		return nil
	}
	if change.Wait == m.confirmed.wait {
		return m.removeUFWSwitch()
	}
	if m.UFW == nil || change.Policy == nil {
		return errors.New("ufw ownership recovery needs the original policy")
	}
	if change.Enable {
		// The failed operation was an undo. Restore the kept replacement
		// first, even when the agent restarted during the operation.
		if _, err := m.Table.Load(ctx, m.confirmed.table); err != nil {
			return err
		}
	}
	if err := m.UFW.SetUFW(ctx, change.Policy, !change.Enable); err != nil {
		return err
	}
	if !change.Enable {
		script := nftables.DeleteScript()
		if !m.confirmed.empty() {
			var err error
			script, err = m.confirmed.table.Script()
			if err != nil {
				return err
			}
		}
		if err := writeFile(filepath.Join(m.Dir, "confirmed.nft"), []byte(script)); err != nil {
			return err
		}
	}
	return m.removeUFWSwitch()
}
