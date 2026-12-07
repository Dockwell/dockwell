// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"slices"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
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
				Reason: "ufw_takeover", Ref: it.ref,
				Message: "Disable ufw after the replacement loads and you select Keep. Its rules stay on disk. Forwarding for Podman, LXD or libvirt installed later stays blocked",
			})
		} else {
			notes = append(notes, Note{
				Reason: "ufw_restore", Ref: it.ref,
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
