// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	networkkind "github.com/dockwell/dockwell/internal/resource/network"
)

const (
	allocationFile      = "network-allocations.json"
	defaultBridgePrefix = fleet.DefaultBridgePrefix
)

func (m *Manager) allocations() (map[string]string, error) {
	leases := map[string]string{}
	raw, err := m.readFile(allocationFile)
	if errors.Is(err, os.ErrNotExist) {
		return leases, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(raw, &leases)
	return leases, err
}

func allocationScope(name string) string {
	// Managed bridge names start with Docker's lowercase environment project.
	const scopeLen = len("env_") + 26
	name = strings.TrimPrefix(name, defaultBridgePrefix)
	if len(name) >= scopeLen && strings.HasPrefix(name, "env_") {
		return networkkind.EnvironmentOf(name[:scopeLen])
	}
	return ""
}

func advertisedAllocations(leases map[string]string) []*agentv1.MeshNetwork {
	out := make([]*agentv1.MeshNetwork, 0, len(leases))
	for _, name := range slices.Sorted(maps.Keys(leases)) {
		if scope := allocationScope(name); scope != "" {
			out = append(out, &agentv1.MeshNetwork{Scope: scope, Subnet: leases[name]})
		}
	}
	return out
}

func (m *Manager) writeAllocations(leases map[string]string) error {
	body, err := json.Marshal(leases)
	if err != nil {
		return err
	}
	return writeFile(m.file(allocationFile), body)
}

func (m *Manager) allocate(ctx context.Context, name string) (netip.Prefix, error) {
	block, err := netip.ParsePrefix(m.desired.GetContainerBlock())
	if err != nil {
		return netip.Prefix{}, err
	}
	leases, err := m.allocations()
	if err != nil {
		return netip.Prefix{}, err
	}
	if p, ok := fleet.NetworkPrefix(leases[name], block); ok {
		return p, nil
	}
	live, err := m.Docker.ListCleanupNetworks(ctx, 1200)
	if err != nil {
		return netip.Prefix{}, err
	}
	var occupied []netip.Prefix
	for i := range live {
		for _, entry := range live[i].IPAM.Config {
			if p, err := netip.ParsePrefix(entry.Subnet); err == nil && p.Overlaps(block) {
				occupied = append(occupied, p)
			}
		}
	}
	for _, addr := range leases {
		if p, err := netip.ParsePrefix(addr); err == nil && p.Overlaps(block) {
			occupied = append(occupied, p)
		}
	}
	for slot := range uint32((1 << (fleet.NetworkBits - fleet.BlockBits)) - 1) {
		p := fleet.Network(block, slot)
		if slices.ContainsFunc(occupied, p.Overlaps) {
			continue
		}
		leases[name] = p.String()
		return p, m.writeAllocations(leases)
	}
	return netip.Prefix{}, errors.New("this server's 63 mesh bridge subnets are in use or waiting for peer acknowledgement. Remove an unused environment or place the network on another server")
}

func (m *Manager) reclaim(ctx context.Context, desired *agentv1.MeshDesired) error {
	releases := desired.GetReleaseAllocations()
	if m.Docker == nil || len(releases) == 0 {
		return nil
	}
	leases, err := m.allocations()
	if err != nil {
		return err
	}
	before := len(leases)
	for name, subnet := range leases {
		scope := allocationScope(name)
		if scope == "" || !slices.ContainsFunc(releases, func(r *agentv1.MeshNetwork) bool {
			return r.GetScope() == scope && r.GetSubnet() == subnet
		}) {
			continue
		}
		held, err := m.Docker.NetworkNamed(ctx, name)
		switch {
		case docker.IsNotFound(err):
		case err != nil:
			return err
		case !strings.HasPrefix(name, defaultBridgePrefix) || len(held.Containers) > 0 || held.Labels[labelSubnet] != subnet ||
			networkkind.EnvironmentOf(held.Labels[labelScope]) != scope:
			continue
		default:
			if err := m.Docker.RemoveNetwork(ctx, held.ID); err != nil && !docker.IsNotFound(err) {
				if docker.IsInUse(err) {
					continue
				}
				return err
			}
		}
		delete(leases, name)
	}
	if len(leases) == before {
		return nil
	}
	return m.writeAllocations(leases)
}

// Changed wakes the stream worker when a managed bridge changes out of band
// from the mesh's schedule.
func (m *Manager) Changed() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changed == nil {
		m.changed = make(chan struct{}, 1)
	}
	return m.changed
}

func (m *Manager) signalChange() {
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// NetworkRemoved refreshes policy and wakes advertisement when a managed
// bridge was removed by a deployment.
func (m *Manager) NetworkRemoved(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.probed && !m.Fake {
		_ = m.refreshDNS(ctx)
	}
	if m.running && !m.Fake {
		_ = m.updateFirewall(ctx)
		m.signalChange()
	}
}
