// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/store"
)

// ufwOrder puts the ownership switch after the imported rules on takeover and
// before their removal on undo.
func ufwOrder(it *item) int {
	if it == nil || it.ref.Kind != firewall.PolicyKind {
		return 0
	}
	before, _ := it.current.(*resourcev1.FirewallPolicy)
	next, _ := it.spec.(*resourcev1.FirewallPolicy)
	switch {
	case before.GetUfwEvidence() == "" && next.GetUfwEvidence() != "":
		return 1
	case before.GetUfwEvidence() != "" && next.GetUfwEvidence() == "":
		return -1
	default:
		return 0
	}
}

// ufwRestoreTrafficNote compares the current rules left by Undo with the
// original takeover revision, which holds the rules ufw will restore.
func (e *Engine) ufwRestoreTrafficNote(ctx context.Context, ref resource.Ref, change string) (*Note, error) {
	var names []string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		revisions, err := tx.RevisionsOf(ctx, change)
		if err != nil {
			return err
		}
		var saved []*resourcev1.FirewallRule
		imported := map[string]bool{}
		for i := range revisions {
			rev := &revisions[i]
			if rev.Kind != string(firewall.Kind) || rev.Scope != ref.Scope || len(rev.Spec) == 0 {
				continue
			}
			spec, err := e.decode(ctx, tx, store.InRevision(rev.ID, rev.Kind, rev.Revision), rev.Spec)
			if err != nil {
				return err
			}
			saved = append(saved, spec.(*resourcev1.FirewallRule))
			imported[rev.Name] = true
		}
		rules, err := tx.ListResources(ctx, ref.Scope, string(firewall.Kind))
		if err != nil {
			return err
		}
		for _, rule := range rules {
			if imported[rule.Name] {
				continue
			}
			spec, err := e.decode(ctx, tx, store.InRevision(rule.ID, rule.Kind, rule.Revision), rule.Spec)
			if err != nil {
				return err
			}
			current := spec.(*resourcev1.FirewallRule)
			if current.GetAction() == resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW && !firewall.CoversAllow(saved, current) {
				names = append(names, rule.Name)
			}
		}
		return nil
	})
	if err != nil || len(names) == 0 {
		return nil, err
	}
	what, verb := "Rules", "allow"
	if len(names) == 1 {
		what, verb = "Rule", "allows"
	}
	return &Note{
		Reason: "ufw_restore_traffic", Ref: ref, Names: names, Named: true,
		Message: fmt.Sprintf("%s %s %s traffic that ufw will block after it is restored.", what, strings.Join(names, ", "), verb),
	}, nil
}

func reviewUFW(items []item, undo bool) ([]Note, error) {
	var notes []Note
	for i := range items {
		it := &items[i]
		order := ufwOrder(it)
		if order == 0 {
			continue
		}
		if order < 0 && !undo {
			return nil, fault.New(ErrInvalid, "restore ufw by undoing the takeover in Activity")
		}
		if order > 0 && it.current != nil {
			return nil, fault.New(ErrInvalid, "ufw takeover requires a server without an existing Dockwell firewall policy")
		}
		for j := range items {
			other := &items[j]
			if other == it {
				continue
			}
			if other.ref.Scope != it.ref.Scope || other.ref.Kind != firewall.Kind ||
				order > 0 && (other.current != nil || other.spec == nil) || order < 0 && other.spec != nil {
				return nil, fault.New(ErrInvalid, "plan the ufw switch with its imported rules alone")
			}
		}
		if order > 0 {
			notes = append(notes, Note{
				Reason: "ufw_takeover", Ref: it.ref, Named: true,
				Message: "Disable ufw after the replacement loads and you select Keep. Its rules stay on disk. Forwarding for Podman, LXD or libvirt installed later stays blocked",
			})
		} else {
			notes = append(notes, Note{
				Reason: "ufw_restore", Ref: it.ref, Named: true,
				Message: "Enable ufw before removing the rules the takeover added",
			})
		}
	}
	return notes, nil
}

func orderUFWSteps(steps []resource.Step, items []*item) {
	orders := map[resource.Ref]int{}
	for _, it := range items {
		if n := ufwOrder(it); n != 0 {
			orders[it.ref] = n
		}
	}
	if len(orders) != 0 {
		slices.SortStableFunc(steps, func(a, b resource.Step) int { return cmp.Compare(orders[a.Ref], orders[b.Ref]) })
	}
}
