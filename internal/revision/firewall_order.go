// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"slices"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
)

// SetFirewallProxyPorts sets the control server's configured public TCP ports.
// Changes to this list take effect through a newly reviewed rule.
func (e *Engine) SetFirewallProxyPorts(public []uint16) {
	ports := make([]uint32, len(public))
	for i, port := range public {
		ports[i] = uint32(port)
	}
	slices.Sort(ports)
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.firewallProxyPorts = slices.Compact(ports)
}

// FirewallProxyPorts returns the control server ID and its configured public
// TCP ports that TCP or all-protocol address denies except.
func (e *Engine) FirewallProxyPorts() (string, []uint32) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	return e.controlServer, slices.Clone(e.firewallProxyPorts)
}

func (e *Engine) withFirewallProxyPorts(edits []Edit) []Edit {
	e.pmu.Lock()
	server, ports := e.controlServer, e.firewallProxyPorts
	e.pmu.Unlock()
	var out []Edit
	for i := range edits {
		edit := &edits[i]
		rule, ok := edit.Spec.(*resourcev1.FirewallRule)
		if !ok {
			continue
		}
		var excepted []uint32
		if edit.Ref.Scope == server && server != "" && firewall.CanExceptProxy(rule) {
			excepted = ports
		}
		if slices.Equal(rule.GetExceptedProxyPorts(), excepted) {
			continue
		}
		if out == nil {
			out = slices.Clone(edits)
		}
		next := proto.CloneOf(rule)
		next.ExceptedProxyPorts = slices.Clone(excepted)
		out[i].Spec = next
	}
	if out != nil {
		return out
	}
	return edits
}

func firewallStep(ref resource.Ref) bool {
	return ref.Kind == firewall.Kind || ref.Kind == firewall.PolicyKind
}

// firewallOrder starts with the normal apply order (writes, then deletes in
// reverse). When a plan would cut off access in that order, widenFirst tries
// moving edits that only widen access ahead of other edits.
func firewallOrder(items []*item, server string, widenFirst bool) map[resource.Ref]int {
	var writes, deletes []*item
	for _, it := range items {
		if !firewallStep(it.ref) {
			continue
		}
		if ufwOrder(it) != 0 {
			return nil // The ownership switch has its own order.
		}
		if it.desiredOn(server) == nil {
			deletes = append(deletes, it)
		} else {
			writes = append(writes, it)
		}
	}
	slices.Reverse(deletes)
	writes = append(writes, deletes...)
	if widenFirst {
		rank := func(it *item) int {
			if !writesExternalRule(it.ref) && firewallWidens(it, server) {
				return 0
			}
			return 1
		}
		slices.SortStableFunc(writes, func(a, b *item) int { return cmp.Compare(rank(a), rank(b)) })
	}
	positions := make(map[resource.Ref]int, len(writes))
	for i, it := range writes {
		positions[it.ref] = i + 1
	}
	return positions
}

// orderFirewall only moves firewall entries relative to each other.
func orderFirewall[T any](entries []T, order map[resource.Ref]int, refOf func(T) resource.Ref) {
	if len(order) < 2 {
		return
	}
	var firewallEntries []T
	for _, entry := range entries {
		if order[refOf(entry)] != 0 {
			firewallEntries = append(firewallEntries, entry)
		}
	}
	slices.SortStableFunc(firewallEntries, func(a, b T) int {
		return cmp.Compare(order[refOf(a)], order[refOf(b)])
	})
	for i, entry := range entries {
		if order[refOf(entry)] != 0 {
			entries[i] = firewallEntries[0]
			firewallEntries = firewallEntries[1:]
		}
	}
}

func firewallWidens(it *item, server string) bool {
	before, after := it.currentOn(server), it.desiredOn(server)
	if it.ref.Kind == firewall.PolicyKind {
		old, _ := before.(*resourcev1.FirewallPolicy)
		next, _ := after.(*resourcev1.FirewallPolicy)
		removed := old.GetDenyEverythingElse() && !next.GetDenyEverythingElse() ||
			old.GetGuardDockerPorts() && !next.GetGuardDockerPorts() ||
			old.GetGuardDockerUdp() && !next.GetGuardDockerUdp()
		added := next.GetDenyEverythingElse() && !old.GetDenyEverythingElse() ||
			next.GetGuardDockerPorts() && !old.GetGuardDockerPorts() ||
			next.GetGuardDockerUdp() && !old.GetGuardDockerUdp()
		return removed && !added
	}
	old, _ := before.(*resourcev1.FirewallRule)
	next, _ := after.(*resourcev1.FirewallRule)
	deny := resourcev1.FirewallAction_FIREWALL_ACTION_DENY
	if old.GetAction() == deny {
		// An address deny can except the control-plane proxy. Changing
		// it to one specific port could add a drop on that port.
		return next.GetAction() != deny || (old.GetPort() != 0 || next.GetPort() == 0) &&
			firewall.CoversMatch(old, next) && !firewall.CoversMatch(next, old)
	}
	return next != nil && next.GetAction() != deny &&
		(old == nil || firewall.CoversMatch(next, old) && !firewall.CoversMatch(old, next))
}
