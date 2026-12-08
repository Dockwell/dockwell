// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"

	"github.com/vishvananda/netlink"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// FleetAdmissions returns the incoming paths from the verified mesh policy.
func (m *Manager) FleetAdmissions(ctx context.Context) ([]*agentv1.MeshIngress, error) {
	if m == nil {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.desired != nil {
		return incomingFleetPaths(m.desired, m.lastLocal), nil
	}
	desired, err := m.savedMeshPolicy()
	if err != nil || desired == nil {
		return nil, err
	}
	local, err := m.localNetworks(ctx)
	if err != nil {
		return nil, err
	}
	return incomingFleetPaths(desired, local), nil
}

func incomingFleetPaths(desired *agentv1.MeshDesired, local []network) []*agentv1.MeshIngress {
	var out []*agentv1.MeshIngress
	for _, p := range ingressPaths(desired, local).in {
		if !p.direct {
			out = append(out, &agentv1.MeshIngress{From: p.from.String(), To: p.to.String(), Port: uint32(p.port)})
		}
	}
	return out
}

func (m *Manager) savedMeshPolicy() (*agentv1.MeshDesired, error) {
	raw, err := m.readFile("desired.pb")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	desired := &agentv1.MeshDesired{}
	if err := proto.Unmarshal(raw, desired); err != nil {
		return nil, err
	}
	return desired, nil
}

// WithdrawFleetIngress removes fleet admissions from the saved and live mesh
// policy while keeping ordinary private-network forwarding and DNS.
func (m *Manager) WithdrawFleetIngress(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	desired, err := m.savedMeshPolicy()
	if err != nil || desired == nil {
		return err
	}
	live, linkErr := netlink.LinkByName(fleet.Interface)
	var gone netlink.LinkNotFoundError
	if !m.Fake && linkErr != nil && !errors.As(linkErr, &gone) {
		return linkErr
	}
	if !m.Fake && live != nil {
		local, err := m.localNetworks(ctx)
		if err != nil {
			return err
		}
		desired.Ingress = nil
		sockets := m.ingressSockets(ctx)
		sockets.noFleet = true
		if err := m.loadFirewall(ctx, desired, firewallWith(desired, local, true, sockets, m.activeBuildPaths(), m.portRulesFor(desired, local)), m.dnsRules, sockets); err != nil {
			return err
		}
	}
	desired.Ingress = nil
	body, err := proto.Marshal(desired)
	if err != nil {
		return err
	}
	if err := writeFile(m.file("desired.pb"), body); err != nil {
		return err
	}
	m.desired = desired
	if !m.Fake {
		if _, err := netlink.ConntrackDeleteFilters(netlink.ConntrackTable, netlink.FAMILY_V4, fleetConntrack{policy: desired}); err != nil {
			return fmt.Errorf("could not remove fleet connection admissions: %w", err)
		}
	}
	return nil
}

type fleetConntrack struct{ policy *agentv1.MeshDesired }

func (f fleetConntrack) MatchConntrackFlow(flow *netlink.ConntrackFlow) bool {
	if flow.Forward.Protocol != 6 || flow.Mark&(nftables.FleetConnProxy|nftables.FleetConnReplica) == 0 {
		return false
	}
	src, _ := netip.AddrFromSlice(flow.Forward.SrcIP)
	dst, _ := netip.AddrFromSlice(flow.Forward.DstIP)
	own, _ := netip.ParsePrefix(f.policy.GetAddress())
	local, _ := netip.ParsePrefix(f.policy.GetContainerBlock())
	for _, peer := range f.policy.GetPeers() {
		address, _ := netip.ParsePrefix(peer.GetAddress())
		block, _ := netip.ParsePrefix(peer.GetContainerBlock())
		if flow.Mark&nftables.FleetConnProxy != 0 && src.Unmap() == own.Addr() && block.Contains(dst.Unmap()) ||
			flow.Mark&nftables.FleetConnReplica != 0 && src.Unmap() == address.Addr() && local.Contains(dst.Unmap()) {
			return true
		}
	}
	return false
}
