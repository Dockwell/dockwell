// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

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

	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/mesh"
)

func prefixStrings(ranges map[netip.Prefix]bool) []string {
	var out []string
	for p := range ranges {
		out = append(out, p.String())
	}
	slices.Sort(out)
	return out
}

func (k *Kernel) cgroups(ctx context.Context) ([]string, error) {
	var paths []string
	body, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		if group, ok := strings.CutPrefix(line, "0::"); ok {
			paths = append(paths, group)
		}
	}
	if k.ProxyGroup != nil {
		proxy, err := k.ProxyGroup(ctx)
		if err != nil {
			return nil, err
		}
		paths = append(paths, proxy)
	}
	root := "/sys/fs/cgroup"
	base := root
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); errors.Is(err, os.ErrNotExist) {
		base = filepath.Join(root, "unified")
	}
	var groups []string
	for _, group := range paths {
		path := strings.Trim(group, "/")
		if path == "" || strings.Contains("/"+path+"/", "/../") || strings.ContainsAny(path, "\\\"\n") {
			continue
		}
		if _, err := os.Stat(filepath.Join(base, path)); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		rel := strings.TrimPrefix(filepath.Join(base, path), root+"/")
		groups = append(groups, fmt.Sprintf("socket cgroupv2 level %d %s", strings.Count(path, "/")+1, strconv.Quote(rel)))
	}
	slices.Sort(groups)
	return slices.Compact(groups), nil
}

func (k *Kernel) renderRoutingAndLegacy(base string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSuffix(base, "}\n"))
	if len(k.markRanges) > 0 {
		mark := uint32(nftables.FleetRouteMark)
		ranges := "{ " + strings.Join(k.markRanges, ", ") + " }"
		fmt.Fprintln(&b, "chain fleet_in { type filter hook prerouting priority mangle; policy accept;")
		fmt.Fprintf(&b, "ip daddr %s meta mark set meta mark & %#x\n", ranges, ^mark)
		fmt.Fprintf(&b, "iifname %q ip daddr %s meta mark set meta mark | %#x\n}\n", mesh.Interface, ranges, mark)
		fmt.Fprintln(&b, "chain fleet_out { type route hook output priority mangle; policy accept;")
		fmt.Fprintf(&b, "ip daddr %s meta mark set meta mark & %#x\n", ranges, ^mark)
		for _, group := range k.localGroups {
			fmt.Fprintf(&b, "ip daddr %s %s meta mark set meta mark | %#x\n", ranges, group, mark)
		}
		fmt.Fprintln(&b, "}")
		if len(k.blocked) > 0 {
			conflicts := "{ " + strings.Join(k.blocked, ", ") + " }"
			for _, hook := range []string{"output", "forward", "input"} {
				fmt.Fprintf(&b, "chain blocked_%s { type filter hook %s priority filter - 2; policy accept;\nmeta mark & %#x == %#x ip daddr %s meta l4proto tcp reject with tcp reset\n}\n", hook, hook, mark, mark, conflicts)
			}
		}
	}
	var legacy []string
	for _, list := range k.legacy {
		legacy = append(legacy, list...)
	}
	if len(legacy) > 0 {
		slices.Sort(legacy)
		fmt.Fprintf(&b, "set legacy_draining { type ifname . ipv4_addr . inet_service; elements = { %s }; }\n", strings.Join(slices.Compact(legacy), ", "))
		for _, hook := range []string{"output", "forward"} {
			fmt.Fprintf(&b, "chain legacy_%s { type filter hook %s priority filter - 1; policy accept;\nct state new meta oifname . ip daddr . tcp dport @legacy_draining reject with tcp reset\n}\n", hook, hook)
		}
	}
	b.WriteString("}\n")
	return b.String()
}

func (k *Kernel) legacyFences(ctx context.Context, targets []Target) (map[string][]string, error) {
	out := make(map[string][]string)
	for _, target := range targets {
		if !target.Draining {
			continue
		}
		list, err := legacyFenceElements(ctx, k.Client, target, k.stamps[target.Address])
		if err != nil {
			return nil, err
		}
		out[target.Address] = list
	}
	return out, nil
}

func legacyFenceElements(ctx context.Context, client *docker.Client, t Target, stamp Stamp) ([]string, error) {
	if stamp.Container == "" {
		return nil, nil
	}
	c, err := liveStampedContainer(ctx, client, stamp.Container)
	if err != nil || c == nil {
		return nil, err
	}
	if c.NetworkSettings.Networks == nil {
		return nil, errors.New("the Docker engine returned no endpoint inventory for a running replica")
	}
	ns, err := namespace(ctx, client, c)
	if err != nil {
		return nil, err
	}
	defer ns.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(ns.Fd()), &st); err != nil {
		return nil, err
	}
	if st.Dev != stamp.Device || st.Ino != stamp.Namespace {
		return nil, errNamespaceChanged
	}
	var out []string
	for _, endpoint := range c.NetworkSettings.Networks {
		if endpoint == nil || len(endpoint.NetworkID) < 12 {
			return nil, errors.New("the Docker engine returned an incomplete replica endpoint")
		}
		if endpoint.IPAddress == "" {
			continue
		}
		a, err := netip.ParseAddr(endpoint.IPAddress)
		if err != nil || !a.Is4() {
			return nil, errors.New("the Docker engine returned an incomplete replica endpoint")
		}
		n, err := client.InspectNetwork(ctx, endpoint.NetworkID)
		if err != nil {
			return nil, err
		}
		if n.Driver != "bridge" {
			return nil, fmt.Errorf("replica network %s has no supported drain fence. Move traffic to a Docker bridge before retrying", n.Name)
		}
		bridge := n.Options["com.docker.network.bridge.name"]
		if bridge == "" {
			bridge = "br-" + endpoint.NetworkID[:12]
		}
		for _, port := range t.Ports {
			out = append(out, fmt.Sprintf("%q . %s . %d", bridge, a, port))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
