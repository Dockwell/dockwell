// SPDX-License-Identifier: AGPL-3.0-only

package access

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
)

type ufwFixture struct {
	table   *table
	base    *nftables.UFW
	rule    *dockwellv1.DockwellFirewallRule
	changes []bool
	fail    bool
	bootErr error
	boot    bool
	restore func() error
}

func (u *ufwFixture) CheckUFWRestore(context.Context, *nftables.UFW, map[string]*resourcev1.FirewallRule) error {
	if u.restore != nil {
		return u.restore()
	}
	return nil
}

func (u *ufwFixture) Inspect(context.Context) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error) {
	return u.base, []*dockwellv1.DockwellFirewallRule{u.rule}, nil
}

func (u *ufwFixture) SetUFW(_ context.Context, _ *nftables.UFW, enable bool) error {
	if u.table.current().UFW == nil {
		return errors.New("ufw switched without the complete replacement")
	}
	if !enable && !u.boot {
		return errors.New("ufw switched without its boot fallback")
	}
	u.changes = append(u.changes, enable)
	if u.fail && !enable {
		return errors.New("injected failure after disabling ufw")
	}
	return nil
}

func (u *ufwFixture) SetUFWBoot(_ context.Context, dir string, enable bool) error {
	if enable {
		if u.bootErr != nil {
			return u.bootErr
		}
		got, err := os.ReadFile(filepath.Join(dir, "confirmed.nft"))
		if err != nil {
			return err
		}
		want, err := u.table.current().Script()
		if err != nil {
			return err
		}
		if string(got) != want {
			return errors.New("confirmed.nft does not contain the active ufw replacement")
		}
	}
	u.boot = enable
	return nil
}

func TestUFWWaitingRefusalIdentifiesTheChangeToReview(t *testing.T) {
	m := &Manager{UFW: &ufwFixture{}, probed: true, waiting: &pending{change: "chg_waiting"}}
	applied, preview := m.AppliedWithUFW(t.Context())
	if applied.Waiting != "chg_waiting" || preview.GetRefusalReason() != dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_WAITING {
		t.Fatalf("while an access change waits for Keep: change %q, preview %v", applied.Waiting, preview)
	}
	m.waiting = nil
	applied, preview = m.AppliedWithUFW(t.Context())
	if applied.Waiting != "" || preview.GetRefusalReason() == dockwellv1.UfwRefusalReason_UFW_REFUSAL_REASON_WAITING {
		t.Fatalf("after the access change ends: change %q, preview %v", applied.Waiting, preview)
	}
}

func awaitUFWKeep(t *testing.T, m *Manager, change string, result <-chan error) {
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

func TestUFWKeepAndUndoSwitchInSafeOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fail    bool
		bootErr error
	}{
		{name: "keep and undo"},
		{name: "roll back a failed switch", fail: true},
		{name: "keep ufw active when enabling the boot unit fails", bootErr: errors.New("systemd could not enable the unit")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tbl := &table{}
			ufw := &ufwFixture{
				table: tbl, base: &nftables.UFW{Evidence: "known", Files: "same", Imported: []string{"ufw-001"}},
				fail: tc.fail, bootErr: tc.bootErr,
				rule: &dockwellv1.DockwellFirewallRule{Name: "ufw-001", Rule: &resourcev1.FirewallRule{
					Port: 22, Protocol: resourcev1.Protocol_PROTOCOL_TCP, Action: resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW,
				}},
			}
			s := &sessions{}
			s.set(office)
			m := start(t, t.TempDir(), tbl, s, time.Minute, func(m *Manager) {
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
			go func() { result <- m.PutPolicy(ctx("takeover", "", true), policy) }()
			awaitUFWKeep(t, m, "takeover", result)
			if tbl.current().UFW == nil || len(ufw.changes) != 0 {
				t.Fatal("replacement was not staged independently before Keep")
			}
			verdict, why := m.ConfirmDetails(t.Context(), "takeover")
			if tc.bootErr != nil {
				if err := <-result; err == nil || verdict != resource.AccessRolledBack || !strings.Contains(why, tc.bootErr.Error()) {
					t.Fatalf("failed boot setup gave %v, %q, %v", verdict, why, err)
				}
				if slices.Contains(ufw.changes, false) || m.Applied().Live != nil || ufw.boot {
					t.Fatalf("failed boot setup switched ufw or left the candidate active: %v, %v", ufw.changes, m.Applied().Live)
				}
				return
			}
			if tc.fail {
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
			ref := resource.Ref{Kind: firewall.Kind, Name: ufw.rule.GetName()}
			narrow := &resourcev1.FirewallRule{Port: 22, Protocol: rule.GetProtocol(), Action: rule.GetAction(), Sources: []string{office}}
			for _, desired := range []*resourcev1.FirewallRule{nil, narrow} {
				if err := m.CheckRule(t.Context(), ref, rule, desired); err == nil || !strings.Contains(err.Error(), "narrow SSH access on port 22") {
					t.Fatalf("must preserve the existing SSH allow with a session open: %v", err)
				}
			}
			if err := m.DeletePolicy(ctx("undo", "takeover", false)); err != nil {
				t.Fatal(err)
			}
			go func() { result <- m.Delete(ctx("undo", "takeover", true), ufw.rule.GetName()) }()
			awaitUFWKeep(t, m, "undo", result)
			if tbl.current().UFW == nil || !slices.Equal(ufw.changes, []bool{false}) {
				t.Fatal("the undo removed the replacement before ufw returned")
			}
			verdict = m.Confirm(t.Context(), "undo")
			if err := <-result; err != nil || verdict != resource.AccessKept {
				t.Fatalf("undo gave %v, %v", verdict, err)
			}
			if !slices.Equal(ufw.changes, []bool{false, true}) || len(m.Applied().Rules) != 0 || tbl.rules() != "(no table)" || ufw.boot {
				t.Fatalf("undo did not restore ufw and remove its imported rules: %v", ufw.changes)
			}
		})
	}
}

func TestUFWUninstallRestoresBeforeRemovingItsFallback(t *testing.T) {
	dir := t.TempDir()
	tbl := &table{}
	base := &nftables.UFW{Evidence: "known", Files: "same"}
	replacement := nftables.Table{UFW: base}
	if _, err := tbl.Load(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	ufw := &ufwFixture{table: tbl, base: base, boot: true}
	m := &Manager{Dir: dir, Table: tbl, UFW: ufw}
	rules := map[string]*resourcev1.FirewallRule{}
	if err := m.saveConfirmed(confirmedState{state: state{UFW: base, Rules: rules}, table: replacement}); err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreUFWForUninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreUFWForUninstall(t.Context()); err != nil {
		t.Fatalf("uninstall retry: %v", err)
	}
	if !slices.Equal(ufw.changes, []bool{true}) || ufw.boot || tbl.current().UFW != nil {
		t.Fatalf("uninstall did not restore ufw or remove Dockwell's fallback: %v", ufw.changes)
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

func TestUFWRejectsEvidenceDriftAtApplyAndKeep(t *testing.T) {
	for _, when := range []string{"apply", "Keep"} {
		t.Run(when, func(t *testing.T) {
			tbl := &table{}
			allow := ufwTestAllow(22, "", "")
			backend := &ufwFixture{
				table: tbl, base: &nftables.UFW{Evidence: "reviewed"},
				rule: &dockwellv1.DockwellFirewallRule{Name: "ufw-001", Rule: allow},
			}
			m := start(t, t.TempDir(), tbl, &sessions{}, time.Minute, func(m *Manager) {
				m.UFW, m.DeadMan = backend, &notes{tbl: tbl}
			})
			policy := &resourcev1.FirewallPolicy{DenyEverythingElse: true, UfwEvidence: "reviewed"}
			if err := m.CheckPolicy(t.Context(), policy); err != nil {
				t.Fatalf("original evidence should plan: %v", err)
			}
			if err := m.Put(step("takeover", false), "ufw-001", allow); err != nil {
				t.Fatal(err)
			}
			if when == "apply" {
				backend.base = &nftables.UFW{Evidence: "changed"}
				// Use a cancelled wait so removing the apply check fails promptly.
				ctx, cancel := context.WithCancel(step("takeover", true))
				cancel()
				if err := m.PutPolicy(ctx, policy); err == nil || !strings.Contains(err.Error(), "changed since this plan was reviewed") {
					t.Fatalf("apply allowed stale evidence: %v", err)
				}
			} else {
				result := make(chan error, 1)
				go func() { result <- m.PutPolicy(step("takeover", true), policy) }()
				awaitUFWKeep(t, m, "takeover", result)
				backend.base = &nftables.UFW{Evidence: "changed"}
				verdict, message := m.ConfirmDetails(t.Context(), "takeover")
				if err := <-result; err == nil || verdict != resource.AccessRolledBack || !strings.Contains(message, "changed while") {
					t.Fatalf("Keep allowed stale evidence: %v, %q, %v", verdict, message, err)
				}
			}
			if len(backend.changes) != 0 || backend.boot {
				t.Fatal("ufw ownership changed after the evidence drifted")
			}
		})
	}
}

func ufwTestAllow(port uint32, source, destination string) *resourcev1.FirewallRule {
	rule := &resourcev1.FirewallRule{
		Port: port, Protocol: resourcev1.Protocol_PROTOCOL_TCP, Action: resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW,
		Destination: destination,
	}
	if source != "" {
		rule.Sources = []string{source}
	}
	return rule
}

func TestUFWEditsProtectEverySSHPortAndDestination(t *testing.T) {
	m := start(t, t.TempDir(), &table{}, &sessions{}, time.Minute)
	m.Pins = func(context.Context) (Pins, error) { return Pins{SSHPorts: []uint16{22, 2222}}, nil }
	m.confirmed.UFW = &nftables.UFW{Imported: []string{"ufw-001", "ufw-002"}}
	m.confirmed.Policy = &resourcev1.FirewallPolicy{UfwEvidence: "known"}
	m.confirmed.Rules["ufw-001"] = ufwTestAllow(22, "", "")
	original := ufwTestAllow(2222, "10.0.0.0/8", "192.0.2.0/24")
	m.confirmed.Rules["ufw-002"] = original
	ref := resource.Ref{Kind: firewall.Kind, Name: "ufw-002"}
	t.Run("second port", func(t *testing.T) {
		if err := m.CheckRule(t.Context(), ref, original, nil); err == nil || !strings.Contains(err.Error(), "port 2222") {
			t.Fatalf("deleting the second SSH port was allowed: %v", err)
		}
	})
	t.Run("destination", func(t *testing.T) {
		m.Pins = func(context.Context) (Pins, error) { return Pins{SSHPorts: []uint16{2222}}, nil }
		narrow := ufwTestAllow(2222, "10.0.0.0/8", "192.0.2.5/32")
		if err := m.CheckRule(t.Context(), ref, original, narrow); err == nil || !strings.Contains(err.Error(), "port 2222") {
			t.Fatalf("narrowing the SSH destination was allowed: %v", err)
		}
	})
}

func TestUFWEditsProtectControlPlanePorts(t *testing.T) {
	m := start(t, t.TempDir(), &table{}, &sessions{own: []uint16{443}}, time.Minute)
	m.Proxied = func() []uint16 { return []uint16{8443} }
	m.confirmed.UFW = &nftables.UFW{Imported: []string{"ufw-443", "ufw-8443"}}
	m.confirmed.Policy = &resourcev1.FirewallPolicy{UfwEvidence: "known"}
	for _, port := range []uint32{443, 8443} {
		name := fmt.Sprintf("ufw-%d", port)
		ref := resource.Ref{Kind: firewall.Kind, Name: name}
		allow := ufwTestAllow(port, "10.0.0.0/8", "")
		m.confirmed.Rules[name] = allow
		deny := &resourcev1.FirewallRule{Port: port, Protocol: resourcev1.Protocol_PROTOCOL_TCP, Action: resourcev1.FirewallAction_FIREWALL_ACTION_DENY}
		for _, desired := range []*resourcev1.FirewallRule{nil, deny, ufwTestAllow(port, office, "")} {
			if err := m.CheckRule(t.Context(), ref, allow, desired); err == nil ||
				!strings.Contains(err.Error(), strconv.FormatUint(uint64(port), 10)) || !strings.Contains(err.Error(), name) {
				t.Errorf("removed access to control-plane port %d: %v", port, err)
			}
		}
		laterName := fmt.Sprintf("later-%d", port)
		later := ufwTestAllow(port, "", "")
		m.confirmed.Rules[laterName] = later
		laterRef := resource.Ref{Kind: firewall.Kind, Name: laterName}
		for _, desired := range []*resourcev1.FirewallRule{nil, ufwTestAllow(port, office, "")} {
			if err := m.CheckRule(t.Context(), laterRef, later, desired); err != nil {
				t.Errorf("later rule on port %d should be editable while the imported rule stays: %v", port, err)
			}
		}
		newDeny := resource.Ref{Kind: firewall.Kind, Name: "new-deny"}
		if err := m.CheckRule(t.Context(), newDeny, nil, deny); err == nil || !strings.Contains(err.Error(), "new-deny would deny TCP port "+strconv.FormatUint(uint64(port), 10)) {
			t.Errorf("a new deny on control-plane port %d was allowed: %v", port, err)
		}
	}
}

func TestUFWRestoreRechecksSSHAtPlanKeepAndUninstall(t *testing.T) {
	for _, test := range []struct {
		name, peer, rule string
		port             uint16
	}{
		{"new peer", "203.0.113.7", "home", 22},
		{"moved sshd", "10.0.0.10", "new-ssh-port", 2222},
	} {
		t.Run(test.name, func(t *testing.T) {
			tbl := &table{}
			backend := &ufwFixture{table: tbl, base: &nftables.UFW{Evidence: "known", Imported: []string{"ufw-001"}}, boot: true}
			s := &sessions{}
			s.set("10.0.0.10/32")
			port := uint16(22)
			m := start(t, t.TempDir(), tbl, s, time.Minute, func(m *Manager) {
				m.UFW, m.DeadMan = backend, &notes{tbl: tbl}
			})
			m.Pins = func(ctx context.Context) (Pins, error) {
				pins, err := s.read(ctx)
				pins.SSHPorts = []uint16{port}
				return pins, err
			}
			imported := ufwTestAllow(22, "10.0.0.0/8", "")
			later := ufwTestAllow(uint32(test.port), test.peer+"/32", "")
			backend.restore = func() error {
				pins, _ := m.Pins(t.Context())
				for _, peer := range pins.SSHFrom {
					if pins.SSHPorts[0] != 22 || !ruleCovers(imported, peer.Addr()) {
						return fmt.Errorf("rule %s currently allows SSH from %s on port %d", test.rule, peer.Addr(), pins.SSHPorts[0])
					}
				}
				return nil
			}
			m.confirmed.UFW = backend.base
			m.confirmed.Policy = &resourcev1.FirewallPolicy{DenyEverythingElse: true, UfwEvidence: "known"}
			m.confirmed.table = nftables.Table{UFW: backend.base}
			m.confirmed.Rules["ufw-001"], m.confirmed.Rules[test.rule] = imported, later
			if err := m.saveConfirmed(m.confirmed); err != nil {
				t.Fatal(err)
			}
			if _, err := tbl.Load(t.Context(), m.confirmed.table); err != nil {
				t.Fatal(err)
			}
			if err := m.CheckPolicy(t.Context(), nil); err != nil {
				t.Fatalf("Undo should plan while the original route works: %v", err)
			}
			undo := func(last bool) context.Context {
				return resource.WithDeploy(t.Context(), resource.Deploy{Change: "undo", Undoes: "takeover", LastAccess: last})
			}
			if err := m.DeletePolicy(undo(false)); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { result <- m.Delete(undo(true), "ufw-001") }()
			awaitUFWKeep(t, m, "undo", result)
			// A client arrives or sshd moves after the plan passed.
			port = test.port
			s.set(netip.PrefixFrom(netip.MustParseAddr(test.peer), 32).String())
			verdict, message := m.ConfirmDetails(t.Context(), "undo")
			if err := <-result; err == nil || verdict != resource.AccessRolledBack ||
				!strings.Contains(message, test.peer) || !strings.Contains(message, test.rule) {
				t.Fatalf("Keep let Undo close SSH: %v, %q, %v", verdict, message, err)
			}
			if err := m.CheckPolicy(t.Context(), nil); err == nil || !strings.Contains(err.Error(), test.rule) {
				t.Fatalf("Undo planned after SSH stopped matching ufw: %v", err)
			}
			if err := m.RestoreUFWForUninstall(t.Context()); err == nil || !strings.Contains(err.Error(), test.rule) {
				t.Fatalf("uninstall let ufw close SSH: %v", err)
			}
			if len(backend.changes) != 0 || tbl.current().UFW == nil || !backend.boot {
				t.Fatal("a refused restoration removed the replacement")
			}
		})
	}
}

func TestFirewallPlanChecksUFWCutoverAsACompletePolicy(t *testing.T) {
	tbl := &table{}
	allow := ufwTestAllow(22, "198.51.100.0/24", "")
	evidence := strings.Repeat("a", 64)
	backend := &ufwFixture{
		table: tbl, base: &nftables.UFW{Evidence: evidence},
		rule: &dockwellv1.DockwellFirewallRule{Name: "ufw-001", Rule: allow},
	}
	m := start(t, t.TempDir(), tbl, &sessions{}, time.Minute, func(m *Manager) {
		m.UFW, m.DeadMan = backend, &notes{tbl: tbl}
	})
	agent := resource.Local{Drivers: resource.NewRegistry(&firewall.Driver{Backend: m}, &firewall.PolicyDriver{Backend: m})}
	steps, err := agent.Plan(m.Planning(t.Context()), []resource.Desired{
		{Ref: resource.Ref{Kind: firewall.Kind, Name: "ufw-001"}, Spec: allow},
		{
			Ref:  resource.Ref{Kind: firewall.PolicyKind, Name: firewall.PolicyName},
			Spec: &resourcev1.FirewallPolicy{DenyEverythingElse: true, UfwEvidence: evidence},
		},
	})
	if err != nil || len(steps) != 2 {
		t.Fatalf("the ufw policy and its scoped SSH allowance should plan together: %v, %v", steps, err)
	}
}
