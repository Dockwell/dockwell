// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
)

// Status gives the target's current state. Open is read live from its namespace.
type Status struct {
	Target        Target
	Stamped       bool
	Problem       string
	Open          int
	PeerAddresses []string
}

// Kernel reconciles fleet addresses and fences. Only the kernel and Caddy
// serve visitors after setup. Dir holds the instance ownership checkpoint.
type Kernel struct {
	Client *docker.Client
	Tools  *hosttool.Runner
	Dir    string

	ready        sync.Once
	support      bool
	mu           sync.Mutex
	loaded       bool
	owned        bool
	stamps       map[string]Stamp
	issues       map[string]string
	fence        string
	ranges       map[netip.Prefix]bool
	rangeProblem string
}

// Reserved reports whether this server successfully reserved the range before
// offering a local address to the proxy.
func (k *Kernel) Reserved(addr netip.Addr) bool {
	if k == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.ranges[netip.PrefixFrom(addr, 26).Masked()]
}

// Supported checks whether this host can manage a fleet endpoint.
func (k *Kernel) Supported() bool {
	if k == nil {
		return false
	}
	k.ready.Do(func() {
		if k.Tools == nil || Probe() != nil {
			return
		}
		// Validate the real hooks and set type with the agent's service privileges.
		// The check transaction leaves the host's ruleset unchanged.
		result, err := k.Tools.Run(context.Background(), nftables.Tool, 5*time.Second, []byte(fenceRules("dockwell_fleet_probe", nil)), "--check", "-f", "-")
		k.support = err == nil && result.Code == 0
	})
	return k.support
}

func (k *Kernel) checkpoint() string {
	return filepath.Join(k.Dir, "fleet-stamps.json")
}

// Sync restores targets from desired state and withdraws ones no route needs.
func (k *Kernel) Sync(ctx context.Context, targets []Target) error {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(targets) == 0 && !k.loaded {
		if _, err := os.Stat(k.checkpoint()); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if !k.Supported() {
		return errors.New("this server cannot configure fleet replica addresses. Check its network namespace and route privileges")
	}
	if !k.loaded {
		raw, err := os.ReadFile(k.checkpoint())
		if err == nil {
			if err := json.Unmarshal(raw, &k.stamps); err != nil {
				return err
			}
			k.owned = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		k.loaded = true
	}
	// Record ownership even when the service has no running namespace yet. After
	// a restart, an empty desired set can still withdraw the range and rules.
	if len(targets) > 0 && !k.owned {
		if err := k.save(true); err != nil {
			return err
		}
	}
	if err := k.installFence(ctx, targets); err != nil {
		return err
	}
	if err := k.installRangeRoutes(ctx, targets); err != nil {
		k.rangeProblem = err.Error()
		return err
	}
	k.rangeProblem = ""
	changed := false
	for addr, stamp := range k.stamps {
		if !slices.ContainsFunc(targets, func(t Target) bool { return t.Address == addr && len(t.Ports) > 0 }) {
			if err := Remove(ctx, k.Client, addr, stamp); err != nil {
				return err
			}
			delete(k.stamps, addr)
			changed = true
		}
	}
	k.issues = nil
	for _, t := range targets {
		if len(t.Ports) == 0 {
			continue // This host is eligible for placement and reserves the range.
		}
		stamp, err := Install(ctx, k.Client, t, k.stamps[t.Address])
		if err != nil {
			if k.issues == nil {
				k.issues = make(map[string]string)
			}
			k.issues[t.Address] = err.Error()
			old := k.stamps[t.Address]
			if old.Container != "" {
				c, inspectErr := k.Client.InspectContainer(ctx, old.Container)
				if docker.IsNotFound(inspectErr) || inspectErr == nil && !c.State.Running {
					if err := Remove(ctx, k.Client, t.Address, old); err != nil {
						return err
					}
					delete(k.stamps, t.Address)
					changed = true
				}
			}
			continue
		}
		if k.stamps == nil {
			k.stamps = make(map[string]Stamp)
		}
		changed = changed || k.stamps[t.Address] != stamp
		k.stamps[t.Address] = stamp
	}
	if changed || len(targets) == 0 {
		return k.save(len(targets) > 0)
	}
	return nil
}

func (k *Kernel) save(active bool) error {
	if !active {
		k.stamps = nil
		if err := os.Remove(k.checkpoint()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		k.owned = false
		return nil
	}
	raw, err := json.Marshal(k.stamps)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(k.Dir, ".fleet-stamps-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), k.checkpoint()); err != nil {
		return err
	}
	dir, err := os.Open(k.Dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return err
	}
	k.owned = true
	return nil
}

func (k *Kernel) installRangeRoutes(ctx context.Context, targets []Target) error {
	k.ranges = nil
	ranges := map[string]*netlink.Route{}
	reserved := map[netip.Prefix]bool{}
	for _, target := range targets {
		a, err := netip.ParseAddr(target.Address)
		if err != nil || !a.Is4() {
			return errors.New("the fleet address is invalid")
		}
		block := netip.PrefixFrom(a, 26).Masked()
		reserved[block] = true
		cidr := block.String()
		_, prefix, err := net.ParseCIDR(cidr)
		if err != nil {
			return err
		}
		ranges[cidr] = &netlink.Route{Dst: prefix, Type: unix.RTN_UNREACHABLE, Protocol: routeProtocol}
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Protocol: routeProtocol}, netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		return err
	}
	for i := range routes {
		r := &routes[i]
		if r.Type != unix.RTN_UNREACHABLE || r.Dst == nil {
			continue
		}
		name := r.Dst.String()
		if ranges[name] != nil {
			delete(ranges, name)
		} else if err := ignoreGone(netlink.RouteDel(r)); err != nil {
			return err
		}
	}
	if len(ranges) > 0 {
		live, err := k.Client.ListCleanupNetworks(ctx, 1200)
		if err != nil {
			return err
		}
		for i := range live {
			for _, entry := range live[i].IPAM.Config {
				ip, err := netip.ParsePrefix(entry.Subnet)
				if err != nil {
					continue
				}
				for cidr := range ranges {
					if netip.MustParsePrefix(cidr).Overlaps(ip) {
						return fmt.Errorf("the Docker network %s already uses the fleet address range. Free the range before moving traffic to fleet addresses", live[i].Name)
					}
				}
			}
		}
	}
	for _, r := range ranges {
		if err := netlink.RouteReplace(r); err != nil {
			return err
		}
	}
	if len(reserved) > 0 {
		k.ranges = reserved
	}
	return nil
}

func (k *Kernel) installFence(ctx context.Context, targets []Target) error {
	const table = "inet dockwell_fleet"
	var elements []string
	for _, t := range targets {
		if !t.Draining {
			continue
		}
		a, err := netip.ParseAddr(t.Address)
		if err != nil || !a.Is4() || !a.IsPrivate() {
			return errors.New("the drain has no private IPv4 address")
		}
		for _, p := range t.Ports {
			if p == 0 || p > 65535 {
				return errors.New("the drain has no valid application port")
			}
			elements = append(elements, fmt.Sprintf("%s . %d", a, p))
		}
	}
	after := fmt.Sprintf("table %s {}\ndelete table %s\n", table, table)
	if len(targets) > 0 {
		after += fenceRules("dockwell_fleet", elements)
	}
	if after == k.fence {
		return nil
	}
	result, err := k.Tools.Run(ctx, nftables.Tool, 10*time.Second, []byte(after), "-f", "-")
	if err != nil || result.Code != 0 {
		return fmt.Errorf("the kernel did not install the fleet drain fence: %w. Check nftables", errors.Join(err, errors.New(result.Errs)))
	}
	k.fence = after
	return nil
}

func fenceRules(table string, elements []string) string {
	var script strings.Builder
	fmt.Fprintf(&script, "table inet %s {\n", table)
	script.WriteString("set draining { type ipv4_addr . inet_service;\n")
	if len(elements) > 0 {
		fmt.Fprintf(&script, "elements = { %s }\n", strings.Join(elements, ", "))
	}
	script.WriteString("}\n")
	for _, hook := range []string{"forward", "output"} {
		fmt.Fprintf(&script, "chain %s { type filter hook %s priority filter - 1; policy accept;\n", hook, hook)
		script.WriteString("ct state new ip daddr . tcp dport @draining reject with tcp reset\n}\n")
	}
	script.WriteString("}\n")
	return script.String()
}

// Status checks target connections afresh, including after a previous zero.
func (k *Kernel) Status(ctx context.Context, targets []Target) ([]Status, error) {
	if k == nil || len(targets) == 0 {
		return nil, nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []Status
	for _, target := range targets {
		stamp, stamped := k.stamps[target.Address]
		problem := cmp.Or(k.rangeProblem, k.issues[target.Address])
		status := Status{Target: target, Stamped: stamped && problem == "", Problem: problem}
		if target.Draining {
			open, err := openConnections(ctx, k.Client, target, stamp)
			if err != nil {
				return nil, err
			}
			status.Open, status.PeerAddresses = open.count, open.peers
		}
		out = append(out, status)
	}
	return out, nil
}
