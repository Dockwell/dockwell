// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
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

const cgroupRoot = "/sys/fs/cgroup"

func groupRoot() string {
	for _, base := range []string{cgroupRoot, filepath.Join(cgroupRoot, "unified")} {
		if _, err := os.Stat(filepath.Join(base, "cgroup.controllers")); err == nil {
			return base
		}
	}
	return ""
}

func groupMatch(base, group string) string {
	path := strings.Trim(group, "/")
	if base == "" || path == "" || strings.Contains("/"+path+"/", "/../") || strings.ContainsAny(path, "\\\"\n") {
		return ""
	}
	if _, err := os.Stat(filepath.Join(base, path)); err != nil {
		return ""
	}
	rel := strings.TrimPrefix(filepath.Join(base, path), cgroupRoot+"/")
	return fmt.Sprintf("socket cgroupv2 level %d %s", strings.Count(path, "/")+1, strconv.Quote(rel))
}

func agentGroup(base, body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		if group, ok := strings.CutPrefix(line, "0::"); ok {
			return groupMatch(base, group)
		}
	}
	return ""
}

func (k *Kernel) cgroups(ctx context.Context) ([]string, string, error) {
	body, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, "", err
	}
	base := groupRoot()
	var groups []string
	if own := agentGroup(base, string(body)); own != "" {
		groups = append(groups, own)
	}
	var proxy string
	if k.ProxyGroup != nil {
		group, err := k.ProxyGroup(ctx)
		if err != nil {
			return nil, "", err
		}
		proxy = groupMatch(base, group)
		if group != "" && proxy == "" {
			return nil, "", errors.New("could not verify Caddy's fleet socket cgroup")
		}
		if proxy != "" {
			groups = append(groups, proxy)
		}
	}
	return groups, proxy, nil
}

func (k *Kernel) renderRoutingAndLegacy(base string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSuffix(base, "}\n"))
	if len(k.markRanges) > 0 {
		mark := uint32(nftables.FleetRouteMark)
		ranges := "{ " + strings.Join(k.markRanges, ", ") + " }"
		fmt.Fprintln(&b, "chain fleet_in { type filter hook prerouting priority mangle; policy accept;")
		fmt.Fprintf(&b, "ip daddr %s meta mark set meta mark & %#x\n}\n", ranges, ^mark)
		fmt.Fprintln(&b, "chain fleet_out { type route hook output priority mangle; policy accept;")
		fmt.Fprintf(&b, "ip daddr %s meta mark set meta mark & %#x\n", ranges, ^mark)
		for _, addr := range slices.Sorted(maps.Keys(k.ports)) {
			a, err := netip.ParseAddr(addr)
			if err != nil || !a.Is4() {
				continue
			}
			for _, port := range k.ports[addr] {
				if port == 0 || port > 65535 {
					continue
				}
				for _, group := range k.localGroups {
					fmt.Fprintf(&b, "ip daddr %s tcp dport %d %s meta mark set meta mark | %#x\n", addr, port, group, mark)
				}
			}
		}
		fmt.Fprintln(&b, "}")
		if len(k.blocked) > 0 {
			conflicts := "{ " + strings.Join(k.blocked, ", ") + " }"
			for _, hook := range []string{"output", "forward", "input"} {
				fmt.Fprintf(&b, "chain blocked_%s { type filter hook %s priority filter - 2; policy accept;\nmeta mark & %#x == %#x ip daddr %s meta l4proto tcp reject with tcp reset\n}\n", hook, hook, mark, mark, conflicts)
			}
		}
	}
	var local, remote []string
	for _, list := range k.legacy {
		for _, entry := range list {
			tuple := fmt.Sprintf("%q . %s . %d", entry.Bridge, entry.Dial.Addr(), entry.Dial.Port())
			if entry.Peer.IsValid() {
				remote = append(remote, entry.Peer.String()+" . "+tuple)
			} else {
				local = append(local, tuple)
			}
		}
	}
	if len(local) > 0 && k.proxy != "" {
		slices.Sort(local)
		fmt.Fprintf(&b, "set legacy_local { type ifname . ipv4_addr . inet_service; elements = { %s }; }\n", strings.Join(slices.Compact(local), ", "))
		fmt.Fprintf(&b, "chain legacy_output { type filter hook output priority filter - 1; policy accept;\nct state new %s meta oifname . ip daddr . tcp dport @legacy_local reject with tcp reset\n}\n", k.proxy)
	}
	if len(remote) > 0 {
		slices.Sort(remote)
		fmt.Fprintf(&b, "set legacy_remote { type ipv4_addr . ifname . ipv4_addr . inet_service; elements = { %s }; }\n", strings.Join(slices.Compact(remote), ", "))
		fmt.Fprintf(&b, "chain legacy_forward { type filter hook forward priority filter - 1; policy accept;\nct state new iifname %q ip saddr . meta oifname . ip daddr . tcp dport @legacy_remote reject with tcp reset\n}\n", mesh.Interface)
	}
	b.WriteString("}\n")
	return b.String()
}

type legacyPath struct {
	Peer   netip.Addr
	Dial   netip.AddrPort
	Bridge string
}

func (k *Kernel) readAdmissions(ctx context.Context) ([]*agentv1.MeshIngress, error) {
	if k.MeshAdmissions == nil {
		return nil, nil
	}
	return k.MeshAdmissions(ctx)
}

func (k *Kernel) legacyFenceElements(ctx context.Context, t Target, stamp Stamp, incoming []*agentv1.MeshIngress) ([]legacyPath, error) {
	if stamp.Container == "" {
		return nil, nil
	}
	c, err := liveStampedContainer(ctx, k.Client, stamp.Container)
	if err != nil || c == nil {
		return nil, err
	}
	if c.NetworkSettings.Networks == nil {
		return nil, errors.New("the Docker engine returned no endpoint inventory for a running replica")
	}
	ns, err := namespace(ctx, k.Client, c)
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
	var out []legacyPath
	for name, endpoint := range c.NetworkSettings.Networks {
		if endpoint == nil || len(endpoint.NetworkID) < 12 {
			return nil, errors.New("the Docker engine returned an incomplete replica endpoint")
		}
		if endpoint.IPAddress == "" {
			continue
		}
		var paths []legacyPath
		a, err := netip.ParseAddr(endpoint.IPAddress)
		if err != nil || !a.Is4() {
			return nil, errors.New("the Docker engine returned an incomplete replica endpoint")
		}
		if name == docker.IngressNetwork {
			for _, port := range t.Ports {
				if port == 0 || port > 65535 {
					continue
				}
				dial := netip.AddrPortFrom(a, uint16(port))
				if slices.Contains(t.LocalLegacyDials, dial.String()) {
					paths = append(paths, legacyPath{Dial: dial})
				}
			}
		}
		for _, p := range incoming {
			peer, err := netip.ParseAddr(p.GetFrom())
			port := p.GetPort()
			if err == nil && peer.Is4() && p.GetTo() == a.String() && port > 0 && port <= 65535 && slices.Contains(t.Ports, port) {
				paths = append(paths, legacyPath{Peer: peer, Dial: netip.AddrPortFrom(a, uint16(port))})
			}
		}
		if len(paths) == 0 {
			continue
		}
		n, err := k.Client.InspectNetwork(ctx, endpoint.NetworkID)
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
		for _, path := range paths {
			path.Bridge = bridge
			out = append(out, path)
		}
	}
	slices.SortFunc(out, func(a, b legacyPath) int {
		if diff := a.Dial.Compare(b.Dial); diff != 0 {
			return diff
		}
		if diff := a.Peer.Compare(b.Peer); diff != 0 {
			return diff
		}
		return strings.Compare(a.Bridge, b.Bridge)
	})
	return slices.Compact(out), nil
}

type socketPair struct {
	local, peer netip.AddrPort
}

func tcpPair(socket *netlink.Socket) socketPair {
	local, _ := netip.AddrFromSlice(socket.ID.Source)
	peer, _ := netip.AddrFromSlice(socket.ID.Destination)
	return socketPair{local: netip.AddrPortFrom(local.Unmap(), socket.ID.SourcePort), peer: netip.AddrPortFrom(peer.Unmap(), socket.ID.DestinationPort)}
}

func (k *Kernel) rememberedLocalDials(t Target) []string {
	dials := slices.Clone(t.LocalLegacyDials)
	for _, p := range k.history[t.Address] {
		if !p.Peer.IsValid() && !slices.Contains(dials, p.Dial.String()) {
			dials = append(dials, p.Dial.String())
		}
	}
	return dials
}

func (k *Kernel) reconcileLegacy(ctx context.Context, targets []Target) (map[string][]legacyPath, error) {
	incoming, err := k.readAdmissions(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]legacyPath)
	for i := range targets {
		t := targets[i]
		if !t.Draining && len(t.LocalLegacyDials) == 0 && !slices.ContainsFunc(incoming, func(p *agentv1.MeshIngress) bool {
			return slices.Contains(t.Ports, p.GetPort())
		}) {
			continue
		}
		t.LocalLegacyDials = k.rememberedLocalDials(t)
		paths, err := k.legacyFenceElements(ctx, t, k.stamps[t.Address], incoming)
		if errors.Is(err, errNamespaceChanged) {
			continue // syncStamp will move the address to the new namespace
		}
		if err != nil {
			return nil, err
		}
		var added []legacyPath
		for _, path := range paths {
			if !slices.Contains(k.history[t.Address], path) {
				added = append(added, path)
			}
		}
		if len(added) > 0 {
			old := k.history[t.Address]
			k.history[t.Address] = slices.Concat(old, added)
			if err := k.save(true); err != nil {
				k.history[t.Address] = old
				return nil, err
			}
		}
		if t.Draining {
			out[t.Address] = paths
		}
	}
	return out, nil
}

func (k *Kernel) drainAliases(ctx context.Context, target Target, stamp Stamp) ([]legacyPath, error) {
	paths, err := k.readAdmissions(ctx)
	if err != nil {
		return nil, err
	}
	target.LocalLegacyDials = k.rememberedLocalDials(target)
	return k.legacyFenceElements(ctx, target, stamp, paths)
}

func (k *Kernel) legacySocketMatcher(ctx context.Context, target Target) (func(socketPair) bool, error) {
	paths := k.history[target.Address]
	var locals map[socketPair]bool
	if slices.ContainsFunc(paths, func(p legacyPath) bool { return !p.Peer.IsValid() }) {
		var err error
		dials := make(map[netip.AddrPort]bool)
		for _, p := range paths {
			if !p.Peer.IsValid() {
				dials[p.Dial] = true
			}
		}
		locals, err = k.proxySockets(ctx, dials)
		if err != nil {
			return nil, err
		}
	}
	return func(pair socketPair) bool {
		return slices.ContainsFunc(paths, func(p legacyPath) bool {
			return p.Dial == pair.local && (p.Peer == pair.peer.Addr() || !p.Peer.IsValid() && locals[pair])
		})
	}, nil
}
