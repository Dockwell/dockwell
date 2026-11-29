// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// A build path pins both WireGuard addresses for the life of a publication or
// pull. Policy changes can withdraw the path but cannot move it to a new peer.
type buildPath struct {
	server        string
	local, remote netip.Addr
	pull          bool
}

// BuildAddresses returns the running WireGuard addresses for an approved peer.
func (m *Manager) BuildAddresses(server string) (local, peer netip.Addr, fake, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return local, peer, false, false
	}
	return m.buildAddresses(server)
}

func (m *Manager) buildAddresses(server string) (local, remote netip.Addr, fake, ok bool) {
	for _, p := range m.desired.GetPeers() {
		if p.GetServerId() != server {
			continue
		}
		if m.Fake {
			loopback := netip.AddrFrom4([4]byte{127, 0, 0, 1})
			return loopback, loopback, true, true
		}
		l, lerr := netip.ParsePrefix(m.desired.GetAddress())
		r, rerr := netip.ParsePrefix(p.GetAddress())
		if lerr == nil && rerr == nil && l.Bits() == 32 && r.Bits() == 32 &&
			l.Addr().Is4() && r.Addr().Is4() && l.Addr() != r.Addr() {
			return l.Addr(), r.Addr(), false, true
		}
	}
	return local, remote, false, false
}

// OpenBuildPaths installs the temporary firewall rules for a publication's
// ticketed peers or a pull from its builder. The returned function releases
// only this transfer's rules, using a fresh deadline even on cancellation.
func (m *Manager) OpenBuildPaths(ctx context.Context, servers []string, pull bool) (func() error, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return nil, errors.New("the private network is down")
	}
	paths := make([]buildPath, 0, len(servers))
	for _, server := range servers {
		local, remote, _, ok := m.buildAddresses(server)
		if !ok {
			return nil, errors.New("the transfer peer is missing from the private network policy")
		}
		paths = append(paths, buildPath{server: server, local: local, remote: remote, pull: pull})
	}
	if m.buildPaths == nil {
		m.buildPaths = make(map[buildPath]int)
	}
	for _, p := range paths {
		m.buildPaths[p]++
	}
	err := m.syncBuildFirewall(ctx)
	if loaded := m.loaded.Load(); err == nil && (loaded == nil || loaded.agent.match() == "" || !loaded.agent.current()) {
		err = errors.New("the firewall could not identify the agent's cgroup. Run the agent in a dedicated cgroup v2 service")
	}
	if err != nil {
		return nil, errors.Join(err, m.releaseBuildPaths(paths))
	}
	return sync.OnceValue(func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.releaseBuildPaths(paths)
	}), nil
}

func (m *Manager) releaseBuildPaths(paths []buildPath) error {
	for _, p := range paths {
		m.buildPaths[p]--
		if m.buildPaths[p] == 0 {
			delete(m.buildPaths, p)
		}
	}
	if !m.running {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return m.syncBuildFirewall(ctx)
}

func (m *Manager) syncBuildFirewall(ctx context.Context) error {
	err := m.applyFirewall(ctx, m.lastLocal, false, m.dnsRules)
	m.buildDirty = err != nil
	return err
}

func (m *Manager) activeBuildPaths() []buildPath {
	var paths []buildPath
	for p := range m.buildPaths {
		local, remote, _, ok := m.buildAddresses(p.server)
		if ok && local == p.local && remote == p.remote {
			paths = append(paths, p)
		}
	}
	slices.SortFunc(paths, func(a, b buildPath) int {
		if a.pull != b.pull {
			if a.pull {
				return 1
			}
			return -1
		}
		return a.remote.Compare(b.remote)
	})
	return paths
}

func writeBuildRules(b *strings.Builder, paths []buildPath, agent cgroupRef, iface string, output bool) {
	if len(paths) == 0 {
		return
	}
	who := agent.match()
	if who == "" {
		return
	}
	const accept = "meta mark set meta mark | %#x accept\n"
	for _, p := range paths {
		hook, from, to := "iifname", p.remote, p.local
		if output {
			hook, from, to = "oifname", p.local, p.remote
		}
		endpoints := fmt.Sprintf("%s %s ip saddr %s ip daddr %s", hook, iface, from, to)
		// Requests go out during a pull and come in during publication.
		if p.pull == output {
			request := fmt.Sprintf("%s tcp dport %d ct direction original", endpoints, fleet.BuildPort)
			// The initial SYN identifies the agent socket. The handshake ACK
			// can still see a request socket, so subsequent packets use conntrack.
			fmt.Fprintf(b, "%s ct state new tcp flags & (fin | syn | rst | ack) == syn %s "+accept, request, who, nftables.MeshIngressMark)
			fmt.Fprintf(b, "%s ct state established,related "+accept, request, nftables.MeshIngressMark)
		} else {
			fmt.Fprintf(b, "%s tcp sport %d ct state established ct direction reply "+accept, endpoints, fleet.BuildPort, nftables.MeshIngressMark)
		}
	}
}
