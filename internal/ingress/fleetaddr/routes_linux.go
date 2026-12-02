// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func network(p netip.Prefix) *net.IPNet {
	return &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), 32)}
}

func rangeRoute(p netip.Prefix) *netlink.Route {
	return &netlink.Route{Dst: network(p), Table: routeTable, Type: unix.RTN_UNREACHABLE, Protocol: unix.RTPROT_STATIC}
}

func rangeRule(p netip.Prefix) *netlink.Rule {
	r := netlink.NewRule()
	r.Family, r.Priority, r.Table, r.Dst = unix.AF_INET, rulePriority, routeTable, network(p)
	r.Protocol, r.Type = unix.RTPROT_STATIC, unix.RTN_UNICAST
	return r
}

func listFleetRoutes() ([]netlink.Route, error) {
	return netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: routeTable}, netlink.RT_FILTER_TABLE)
}

func sameFleetRoute(a, b netlink.Route) bool {
	// On some kernels an unreachable route is reported with lo as its output
	// interface even though no output interface was requested.
	if a.Type == unix.RTN_UNREACHABLE && b.Type == unix.RTN_UNREACHABLE && a.LinkIndex != b.LinkIndex {
		if lo, err := netlink.LinkByName("lo"); err == nil && (a.LinkIndex == 0 || a.LinkIndex == lo.Attrs().Index) &&
			(b.LinkIndex == 0 || b.LinkIndex == lo.Attrs().Index) {
			a.LinkIndex, b.LinkIndex = 0, 0
		}
	}
	return a.Equal(b)
}

func addFleetRoute(want *netlink.Route) error {
	list, err := listFleetRoutes()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(list, func(r netlink.Route) bool { return sameFleetRoute(r, *want) }) {
		return nil
	}
	return netlink.RouteAdd(want)
}

func deleteFleetRoute(want *netlink.Route) error {
	list, err := listFleetRoutes()
	if err != nil {
		return err
	}
	for i := range list {
		if sameFleetRoute(list[i], *want) {
			return ignoreGone(netlink.RouteDel(&list[i]))
		}
	}
	return nil
}

func sameFleetRule(a, b netlink.Rule) bool {
	if a.Dst == nil || b.Dst == nil || a.Dst.String() != b.Dst.String() {
		return false
	}
	// RuleList in netlink v1.3.1 leaves Type unset.
	a.Dst, b.Dst, a.Type, b.Type = nil, nil, 0, 0
	return reflect.DeepEqual(a, b)
}

func (k *Kernel) ownsRoute(r netlink.Route) bool {
	for p := range k.allocated {
		if sameFleetRoute(r, *rangeRoute(p)) {
			return true
		}
	}
	if r.Dst != nil {
		if p, err := netip.ParsePrefix(r.Dst.String()); err == nil && p.Bits() == 32 {
			for _, stamp := range []Stamp{k.stamps[p.Addr().String()], k.pending[p.Addr().String()]} {
				if stamp.Bridge != 0 && sameFleetRoute(r, *endpointRoute(p.Addr(), stamp.Bridge)) {
					return true
				}
			}
		}
	}
	return false
}

func (k *Kernel) ownsRule(r netlink.Rule) bool {
	for p := range k.allocated {
		if sameFleetRule(r, *rangeRule(p)) {
			return true
		}
	}
	return false
}

func (k *Kernel) checkRangeConflicts(ctx context.Context, wanted map[netip.Prefix]bool) error {
	if len(wanted) == 0 {
		return nil
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return err
	}
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	conflict := func(p netip.Prefix, description string) error {
		return fmt.Errorf("fleet range %s conflicts with %s. Free the range before moving traffic to fleet addresses", p, description)
	}
	overlap := func(p netip.Prefix, dst *net.IPNet) bool {
		if dst == nil {
			return false
		}
		other, err := netip.ParsePrefix(dst.String())
		return err == nil && p.Overlaps(other)
	}
	for p := range wanted {
		for i := range routes {
			r := &routes[i]
			if r.Table == routeTable {
				if !k.ownsRoute(*r) {
					return conflict(p, fmt.Sprintf("an unowned route in table %d", routeTable))
				}
			} else if r.Dst != nil && r.Dst.String() != "0.0.0.0/0" && overlap(p, r.Dst) {
				return conflict(p, fmt.Sprintf("host route %s in table %d", r.Dst, r.Table))
			}
		}
		for i := range rules {
			r := &rules[i]
			// Tailscale's rules marked for its own outer packets cannot match
			// an unmarked application dial or a decapsulated fleet packet.
			if k.ownsRule(*r) || r.Mark != 0 && !r.Invert && (r.Mask == nil || r.Mark&*r.Mask != 0) {
				continue
			}
			if r.Table == routeTable || r.Priority == rulePriority ||
				r.Priority < rulePriority && (r.Dst != nil && (overlap(p, r.Dst) || r.Invert) || r.Goto >= 0 || r.Table == unix.RT_TABLE_UNSPEC && r.Priority != 0) {
				return conflict(p, r.String())
			}
			if r.Priority < rulePriority && r.SuppressPrefixlen < 0 && slices.ContainsFunc(routes, func(candidate netlink.Route) bool {
				return candidate.Table == r.Table && (candidate.Dst == nil || candidate.Dst.String() == "0.0.0.0/0") && candidate.Type != unix.RTN_THROW
			}) {
				return conflict(p, r.String()+" with an earlier default route")
			}
		}
	}
	live, err := k.Client.ListCleanupNetworks(ctx, 1200)
	if err != nil {
		return err
	}
	for i := range live {
		n := &live[i]
		for _, entry := range n.IPAM.Config {
			ip, err := netip.ParsePrefix(entry.Subnet)
			if err != nil {
				continue
			}
			for p := range wanted {
				if p.Overlaps(ip) {
					return conflict(p, "Docker network "+n.Name)
				}
			}
		}
	}
	return nil
}

func (k *Kernel) installRangeRoutes(ctx context.Context, targets []Target) error {
	k.ranges = nil
	wanted := make(map[netip.Prefix]bool)
	for _, target := range targets {
		a, err := netip.ParseAddr(target.Address)
		if err != nil || !a.Is4() || !a.IsPrivate() {
			return errors.New("the fleet address is invalid")
		}
		wanted[netip.PrefixFrom(a, 26).Masked()] = true
	}
	if err := k.checkRangeConflicts(ctx, wanted); err != nil {
		// Withdraw our policy rules so the administrator's route wins.
		return errors.Join(err, k.withdrawRangeRules())
	}
	for p := range k.allocated {
		if wanted[p] {
			continue
		}
		if err := deleteRangeRule(p); err != nil {
			return err
		}
		if err := deleteFleetRoute(rangeRoute(p)); err != nil {
			return err
		}
		delete(k.allocated, p)
		if err := k.save(true); err != nil {
			k.allocated[p] = true
			return err
		}
	}
	for p := range wanted {
		if !k.allocated[p] {
			k.allocated[p] = true
			if err := k.save(true); err != nil {
				delete(k.allocated, p)
				return err
			}
		}
		if err := addFleetRoute(rangeRoute(p)); err != nil {
			return err
		}
		rules, err := netlink.RuleList(netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		want := rangeRule(p)
		if !slices.ContainsFunc(rules, func(r netlink.Rule) bool { return sameFleetRule(r, *want) }) {
			if err := netlink.RuleAdd(want); err != nil {
				return err
			}
		}
	}
	k.ranges = wanted
	return nil
}

func (k *Kernel) withdrawRangeRules() error {
	var errs []error
	for p := range k.allocated {
		errs = append(errs, deleteRangeRule(p))
	}
	return errors.Join(errs...)
}

func deleteRangeRule(p netip.Prefix) error {
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	want := rangeRule(p)
	for i := range rules {
		if sameFleetRule(rules[i], *want) {
			if err := ignoreGone(netlink.RuleDel(&rules[i])); err != nil {
				return fmt.Errorf("could not remove fleet rule for %s: %w", p, err)
			}
		}
	}
	return nil
}
