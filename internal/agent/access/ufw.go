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
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
)

// UFWBackend reads the live ufw policy, switches the package's firewall, and
// installs or removes the replacement's boot loader.
type UFWBackend interface {
	Inspect(context.Context) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error)
	CheckUFWRestore(context.Context, *nftables.UFW, map[string]*resourcev1.FirewallRule) error
	SetUFW(context.Context, *nftables.UFW, bool) error
	SetUFWBoot(context.Context, string, bool) error
}

// UFWRefusal keeps the diagnostic for logs and plans separate from the fact
// that the panel needs to display.
type UFWRefusal struct {
	Reason dockwellv1.UfwRefusalReason
	Rule   uint32
	Err    error
}

func (e *UFWRefusal) Error() string { return e.Err.Error() }
func (e *UFWRefusal) Unwrap() error { return e.Err }

// AppliedWithUFW reads the managed firewall and the ufw takeover preview. A
// waiting refusal and the ID of the change to review come from the same read.
func (m *Manager) AppliedWithUFW(ctx context.Context) (Applied, *dockwellv1.UfwTakeover) {
	m.mu.Lock()
	applied := m.appliedLocked()
	ready := m.probed && m.unrestored == nil
	empty := m.confirmed.empty() && m.confirmed.SSH == nil
	m.mu.Unlock()
	if m.UFW == nil {
		return applied, nil
	}
	if !ready {
		return applied, &dockwellv1.UfwTakeover{RefusalReason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_UNAVAILABLE}
	}
	if applied.Waiting != "" {
		return applied, &dockwellv1.UfwTakeover{RefusalReason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_WAITING}
	}
	if m.DeadMan == nil {
		return applied, &dockwellv1.UfwTakeover{RefusalReason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_BOOT}
	}
	if !empty {
		return applied, &dockwellv1.UfwTakeover{RefusalReason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_EXISTING_SETTINGS}
	}
	m.ufwPreviewMu.Lock()
	defer m.ufwPreviewMu.Unlock()
	if m.ufwPreview != nil && m.clock().Before(m.ufwPreviewAt.Add(time.Minute)) {
		return applied, proto.CloneOf(m.ufwPreview)
	}
	m.ufwPreviewAt = m.clock()
	m.ufwPreview = m.inspectUFWPreview(ctx)
	return applied, proto.CloneOf(m.ufwPreview)
}

func (m *Manager) inspectUFWPreview(ctx context.Context) *dockwellv1.UfwTakeover {
	base, rules, err := m.UFW.Inspect(ctx)
	if err != nil {
		var refusal *UFWRefusal
		if errors.As(err, &refusal) {
			return &dockwellv1.UfwTakeover{RefusalReason: refusal.Reason, RuleNumber: refusal.Rule}
		}
		return &dockwellv1.UfwTakeover{RefusalReason: dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_POLICY}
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
	if !deploy.LastAccess {
		return errors.New("ufw takeover needs its own change with the imported rules and policy")
	}
	base, rules, err := m.readUFW(ctx, old, target)
	if err != nil {
		return err
	}
	if err := checkUFWRules(*next, rules); err != nil {
		return err
	}
	next.UFW = base
	return nil
}

func (m *Manager) readUFW(ctx context.Context, old state, target string) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error) {
	if m.UFW == nil || m.DeadMan == nil || old.Policy.GetUfwEvidence() != "" || !m.confirmed.empty() || m.confirmed.SSH != nil {
		return nil, nil, errors.New("ufw takeover needs its own change with the imported rules and policy")
	}
	base, rules, err := m.UFW.Inspect(ctx)
	if err == nil && target != base.Evidence {
		err = errors.New("ufw changed since this plan was reviewed. Review the new rules")
	}
	return base, rules, err
}

// The translated ufw chains have no independent access pins. Replacing an
// existing allow must keep its match on SSH and control-plane ports.
func (m *Manager) checkUFWAccess(next state, pins Pins) error {
	ssh := sshPortsOr22(pins.SSHPorts)
	control := slices.Clone(pins.Own)
	proxied := m.proxiedPorts()
	control = append(control, proxied...)
	if err := m.checkUFWAllows(next, ssh, "SSH"); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(next.Rules)) {
		rule := next.Rules[name]
		if !isDeny(rule) {
			continue
		}
		for _, port := range control {
			if matchesPort(rule, "tcp", port) && !slices.Contains(rule.GetExceptedProxyPorts(), uint32(port)) {
				return fmt.Errorf("%s would deny TCP port %d, which is used to reach the control plane. Leave that port out", name, port)
			}
		}
	}
	return m.checkUFWAllows(next, control, "control plane")
}

func (m *Manager) checkUFWAllows(next state, ports []uint16, use string) error {
	for _, port := range ports {
		for _, name := range m.confirmed.UFW.Imported {
			prior := m.confirmed.Rules[name]
			if prior == nil || isDeny(prior) || !matchesPort(prior, "tcp", port) {
				continue
			}
			kept := false
			for _, rule := range next.Rules {
				if !isDeny(rule) && matchesPort(rule, "tcp", port) &&
					firewall.CoversRule(rule, prior) {
					kept = true
					break
				}
			}
			if !kept {
				return fmt.Errorf("this would narrow %s access on port %d from imported ufw rule %s. Keep an allow rule that covers the same addresses", use, port, name)
			}
		}
	}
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
		if err := m.UFW.CheckUFWRestore(ctx, was, m.confirmed.Rules); err != nil {
			return err
		}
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
		if err := m.UFW.SetUFWBoot(ctx, m.Dir, true); err != nil {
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
		if next.empty() {
			return m.Table.Delete(ctx)
		}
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
		if change.Enable {
			if err := m.clearUFWBoot(ctx); err != nil {
				return err
			}
		}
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
		if err := m.clearUFWBoot(ctx); err != nil {
			return err
		}
	}
	return m.removeUFWSwitch()
}

func (m *Manager) clearUFWBoot(ctx context.Context) error {
	if m.UFW != nil {
		return m.UFW.SetUFWBoot(context.WithoutCancel(ctx), m.Dir, false)
	}
	return nil
}

// RestoreUFWForUninstall restores the original filter while the installed
// binary, its journal, and its boot fallback are still available.
func (m *Manager) RestoreUFWForUninstall(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var disk confirmedState
	if err := readJSON(filepath.Join(m.Dir, "confirmed.json"), &disk, decodeConfirmed); err != nil {
		return err
	}
	m.confirmed = disk
	var change ufwSwitch
	if err := readJSON(m.ufwJournal(), &change, json.Unmarshal); err != nil {
		return err
	}
	original := disk.UFW
	if original == nil {
		original = change.Policy
	}
	if original == nil {
		return m.clearUFWBoot(ctx)
	}
	if m.UFW == nil {
		return errors.New("the original ufw filter cannot be restored")
	}
	if err := m.UFW.CheckUFWRestore(ctx, original, disk.Rules); err != nil {
		return err
	}
	if err := m.UFW.SetUFW(ctx, original, true); err != nil {
		return fmt.Errorf("could not restore ufw before uninstalling: %w", err)
	}
	if err := m.Table.Delete(ctx); err != nil {
		return err
	}
	if err := m.clearUFWBoot(ctx); err != nil {
		return err
	}
	empty := confirmedState{state: state{Rules: map[string]*resourcev1.FirewallRule{}}}
	if err := m.saveConfirmed(empty); err != nil {
		return err
	}
	m.disarmDeadManLocked(ctx)
	return errors.Join(m.removeUFWSwitch(), m.removeWaiting())
}
