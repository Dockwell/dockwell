// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strconv"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
)

func network(p netip.Prefix) *net.IPNet {
	return &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), 32)}
}

func rangeRoute(p netip.Prefix) *netlink.Route {
	return &netlink.Route{Dst: network(p), Table: routeTable, Type: unix.RTN_UNREACHABLE, Protocol: routeProtocol}
}

func rangeRule(p netip.Prefix, priority int) *netlink.Rule {
	r := netlink.NewRule()
	r.Family, r.Priority, r.Table, r.Dst = unix.AF_INET, priority, routeTable, network(p)
	mark := uint32(nftables.FleetRouteMark)
	r.Mark, r.Mask = mark, &mark
	r.Protocol, r.Type = routeProtocol, unix.RTN_UNICAST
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
	for p, priority := range k.priorities {
		if sameFleetRule(r, *rangeRule(p, priority)) {
			return true
		}
	}
	return false
}

type inventory struct {
	routes   []netlink.Route
	rules    []netlink.Rule
	networks []docker.Network
}

func (in inventory) hasRule(want *netlink.Rule) bool {
	return slices.ContainsFunc(in.rules, func(r netlink.Rule) bool { return sameFleetRule(r, *want) })
}

func readInventory(ctx context.Context, client *docker.Client) (inventory, error) {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return inventory{}, fmt.Errorf("could not read host routes: %w", err)
	}
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return inventory{}, fmt.Errorf("could not read host policy rules: %w", err)
	}
	networks, err := client.ListCleanupNetworks(ctx, 1200)
	if err != nil {
		return inventory{}, fmt.Errorf("could not read Docker IPAM: %w", err)
	}
	if networks == nil {
		return inventory{}, errors.New("the Docker engine returned no network inventory")
	}
	for i := range networks {
		n := &networks[i]
		if n.ID == "" || n.Driver == "" || n.Driver == "bridge" && len(n.IPAM.Config) == 0 {
			return inventory{}, fmt.Errorf("the Docker engine returned incomplete IPAM for network %s", n.Name)
		}
		for _, entry := range n.IPAM.Config {
			if _, err := netip.ParsePrefix(entry.Subnet); err != nil {
				return inventory{}, fmt.Errorf("the Docker engine returned incomplete IPAM for network %s: %w", n.Name, err)
			}
		}
	}
	return inventory{routes: routes, rules: rules, networks: networks}, nil
}

func targetRanges(targets []Target) (map[netip.Prefix]bool, error) {
	wanted := make(map[netip.Prefix]bool)
	for i := range targets {
		a, err := netip.ParseAddr(targets[i].Address)
		if err != nil || !a.Is4() || !a.IsPrivate() {
			return nil, errors.New("the fleet address is invalid")
		}
		wanted[netip.PrefixFrom(a, 26).Masked()] = true
	}
	return wanted, nil
}

func builtinRule(r *netlink.Rule) bool {
	expected := map[int]int{0: unix.RT_TABLE_LOCAL, 32766: unix.RT_TABLE_MAIN, 32767: unix.RT_TABLE_DEFAULT}
	table, found := expected[r.Priority]
	return found && r.Table == table && r.Dst == nil && r.Src == nil && r.Mark == 0 &&
		r.Mask == nil && !r.Invert && r.IifName == "" && r.OifName == "" && r.UIDRange == nil &&
		r.Goto < 0 && r.SuppressPrefixlen < 0 && r.SuppressIfgroup < 0 && r.IPProto == 0
}

const (
	hostRoute       = dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_ROUTE
	fleetTableRoute = dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_FLEET_TABLE_ROUTE
)

// tableNumber is a routing table's number as the API carries it.
func tableNumber(table int) uint32 { return uint32(min(max(table, 0), math.MaxInt32)) }

// routeConflict names a conflicting route by its destination and table.
func routeConflict(r *netlink.Route, kind dockwellv1.FleetRangeConflictKind) *dockwellv1.FleetRangeConflict {
	c := &dockwellv1.FleetRangeConflict{Kind: kind, Table: tableNumber(r.Table)}
	if r.Dst != nil {
		c.Name = r.Dst.String()
	}
	return c
}

// ruleConflict names a conflicting policy rule by its priority, as ip rule lists it.
func ruleConflict(r *netlink.Rule) *dockwellv1.FleetRangeConflict {
	return &dockwellv1.FleetRangeConflict{
		Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_RULE,
		Name: strconv.Itoa(r.Priority), Table: tableNumber(r.Table),
	}
}

func (k *Kernel) checkRangeConflicts(in inventory, want netip.Prefix) error {
	overlap := func(dst *net.IPNet) bool {
		if dst == nil {
			return false
		}
		other, err := netip.ParsePrefix(dst.String())
		return err == nil && want.Overlaps(other)
	}
	for i := range in.routes {
		r := &in.routes[i]
		if r.Table == routeTable {
			if !k.ownsRoute(*r) {
				return describeConflict(want, fmt.Sprintf("an unowned route in table %d", routeTable), routeConflict(r, fleetTableRoute))
			}
		} else if r.Dst != nil && r.Dst.String() != "0.0.0.0/0" && overlap(r.Dst) {
			return describeConflict(want, fmt.Sprintf("host route %s in table %d", r.Dst, r.Table), routeConflict(r, hostRoute))
		}
	}
	for i := range in.rules {
		r := &in.rules[i]
		if k.ownsRule(*r) || builtinRule(r) {
			continue
		}
		if r.Table == routeTable {
			return describeConflict(want, r.String(), ruleConflict(r))
		}
		if r.Dst != nil && (overlap(r.Dst) || r.Invert) {
			return describeConflict(want, r.String(), ruleConflict(r))
		}
		// Tailscale's bypass rules only see outer packets with its own mark.
		if r.Dst != nil || r.Mark == 0x80000 && r.Mask != nil && *r.Mask == 0xff0000 && !r.Invert {
			continue
		}
		if r.Goto >= 0 || r.Table == unix.RT_TABLE_UNSPEC ||
			r.SuppressPrefixlen < 0 && slices.ContainsFunc(in.routes, func(candidate netlink.Route) bool {
				return candidate.Table == r.Table && (candidate.Dst == nil || candidate.Dst.String() == "0.0.0.0/0") && candidate.Type != unix.RTN_THROW
			}) {
			return describeConflict(want, r.String(), ruleConflict(r))
		}
	}
	for i := range in.networks {
		n := &in.networks[i]
		for _, entry := range n.IPAM.Config {
			if want.Overlaps(netip.MustParsePrefix(entry.Subnet)) {
				return describeConflict(want, "Docker network "+n.Name, &dockwellv1.FleetRangeConflict{
					Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_DOCKER_NETWORK, Name: n.Name, NetworkId: n.ID,
					Leased: leasedBridge(n, entry.Subnet),
				})
			}
		}
	}
	return nil
}

// Leave room for the built-in main lookup and choose after inspecting the
// administrator's priorities. Fleet lookups match only marked fleet traffic.
func availablePriority(rules []netlink.Rule, used map[netip.Prefix]int) (int, error) {
	for priority := 32765; priority > 0; priority-- {
		if slices.ContainsFunc(rules, func(r netlink.Rule) bool { return r.Priority == priority }) {
			continue
		}
		available := true
		for _, p := range used {
			available = available && p != priority
		}
		if available {
			return priority, nil
		}
	}
	return 0, errors.New("no policy-rule priority is available for the fleet route. Free an IPv4 priority before the main table")
}

func (k *Kernel) installRangeRoutes(in inventory, wanted map[netip.Prefix]bool) error {
	for p := range k.allocated {
		if wanted[p] {
			continue
		}
		if err := k.deleteRangeRule(p); err != nil {
			return err
		}
		if err := deleteFleetRoute(rangeRoute(p)); err != nil {
			return err
		}
		priority := k.priorities[p]
		delete(k.allocated, p)
		delete(k.priorities, p)
		if err := k.save(true); err != nil {
			k.allocated[p], k.priorities[p] = true, priority
			return err
		}
	}
	for p := range wanted {
		if k.priorities[p] == 0 {
			priority, err := availablePriority(in.rules, k.priorities)
			if err != nil {
				return err
			}
			k.allocated[p], k.priorities[p] = true, priority
			if err := k.save(true); err != nil {
				delete(k.allocated, p)
				delete(k.priorities, p)
				return err
			}
		}
		if err := addFleetRoute(rangeRoute(p)); err != nil {
			return err
		}
		want := rangeRule(p, k.priorities[p])
		if !in.hasRule(want) {
			if err := netlink.RuleAdd(want); err != nil {
				return err
			}
		}
	}
	k.ranges = wanted
	return nil
}

func (k *Kernel) deleteRangeRule(p netip.Prefix) error {
	if k.priorities[p] == 0 {
		return nil
	}
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	want := rangeRule(p, k.priorities[p])
	for i := range rules {
		if sameFleetRule(rules[i], *want) {
			// Supply the action as well. RuleList does not retain it.
			return ignoreGone(netlink.RuleDel(want))
		}
	}
	return nil
}
