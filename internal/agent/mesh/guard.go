// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"strings"

	"github.com/dockwell/dockwell/internal/agent/hosttool"

	fleet "github.com/dockwell/dockwell/internal/mesh"
)

type guardKind string

const (
	guardNone   guardKind = ""
	guardLegacy guardKind = "iptables-legacy"
	guardBPF    guardKind = "bpf-netfilter"
)

type guardError struct {
	reason string
	cause  error
}

func (e *guardError) Error() string { return e.reason + ": " + e.cause.Error() }
func (e *guardError) Unwrap() error { return e.cause }

func guardProblem(reason string, err error) error { return &guardError{reason, err} }

func guardReason(err error) string {
	if problem, ok := errors.AsType[*guardError](err); ok {
		return problem.reason
	}
	return err.Error()
}

const guardLegacyBusy = "the agent can't verify or install the legacy mesh guard, so this server stays out of the mesh. Check that iptables-legacy can use its IPv4 raw and mangle tables; the agent tries again on its own"

func chooseGuard(legacy func() (bool, error), bpf func() error) (guardKind, error) {
	available, err := legacy()
	if err != nil {
		return guardNone, err
	}
	if available {
		return guardLegacy, nil
	}
	if err := bpf(); err != nil {
		return guardNone, err
	}
	return guardBPF, nil
}

// legacyTableMissing says the host has no legacy tables to guard with: no
// iptables-legacy, a table the kernel doesn't have, or a kernel with no
// legacy x_tables at all, where iptables-legacy asks "iptables who? (do you
// need to insmod?)" (#978's re-check, N1). Each means try the BPF guard.
func legacyTableMissing(err error) bool {
	text := strings.ToLower(err.Error())
	return errors.Is(err, hosttool.ErrMissing) || strings.Contains(text, "table does not exist") ||
		strings.Contains(text, "do you need to insmod")
}

func (m *Manager) legacyGuardAvailable(ctx context.Context) (bool, error) {
	for _, table := range []string{"mangle", "raw"} {
		if err := m.checkChain(ctx, iptablesLegacy, table, "OUTPUT"); err != nil {
			if legacyTableMissing(err) {
				return false, nil
			}
			return false, guardProblem(guardLegacyBusy, err)
		}
	}
	return true, nil
}

func (m *Manager) checkGuard(ctx context.Context) (guardKind, error) {
	return chooseGuard(func() (bool, error) { return m.legacyGuardAvailable(ctx) }, m.probeGuardBPF)
}

func (m *Manager) installGuard(ctx context.Context) error {
	if m.guard == guardNone {
		kind, err := m.checkGuard(ctx)
		if err != nil {
			return err
		}
		m.guard = kind
	}
	if m.guard == guardLegacy {
		if err := m.installLegacyGuard(ctx); err != nil {
			// A busy xtables lock or an interrupted write must not change the
			// backend. The retry checks support again before any forwarding.
			m.guard = guardNone
			return guardProblem(guardLegacyBusy, err)
		}
		return removePinnedGuard()
	}
	if m.bpfGuard.present() == nil {
		return nil
	}
	guard, err := installBPFGuard()
	if err != nil {
		m.guard = guardNone
		return err
	}
	m.bpfGuard = guard
	return nil
}

func (m *Manager) installLegacyGuard(ctx context.Context) error {
	for _, rule := range m.guardRules() {
		if err := m.setRule(ctx, iptablesLegacy, rule, true); err != nil {
			return err
		}
	}
	if m.desired.GetTransit() != nil {
		// Install the owned guards before retiring an older agent's unlabelled rules.
		for _, rule := range interfaceGuardRules(fleet.TransitInterface) {
			if err := m.setRule(ctx, iptablesLegacy, rule, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) guardPresent(ctx context.Context) bool {
	if m.guard == guardBPF {
		if err := m.bpfGuard.present(); err != nil {
			if m.Log != nil {
				m.Log.WarnContext(ctx, "mesh guard needs repair", "error", err)
			}
			return false
		}
		return true
	}
	return m.legacyGuardPresent(ctx)
}

func (m *Manager) removeLegacyGuard(ctx context.Context, rules []iptablesRule) error {
	var err error
	for _, table := range []string{"mangle", "raw"} {
		if m.guard != guardLegacy {
			if tableErr := m.checkChain(ctx, iptablesLegacy, table, "OUTPUT"); tableErr != nil {
				if !legacyTableMissing(tableErr) {
					err = errors.Join(err, guardProblem(guardLegacyBusy, tableErr))
				}
				continue
			}
		}
		for _, rule := range rules {
			if rule.table == table {
				err = errors.Join(err, m.setRule(ctx, iptablesLegacy, rule, false))
			}
		}
	}
	return err
}

func (m *Manager) removeGuard(ctx context.Context) error {
	return errors.Join(m.removeLegacyGuard(ctx, meshGuardRules()), removePinnedGuard())
}

func removePinnedGuard() error {
	dir, dirErr := guardPinDir()
	if dirErr != nil {
		return dirErr
	}
	return removeBPFGuard(dir)
}
