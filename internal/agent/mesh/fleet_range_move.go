// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// A bridge this server's private network leased before its fleet range was
// reserved can hold that range, the last /26 of the server's block, which stops
// every fleet address on the server (ADR 0129). A reviewed plan moves it out
// (#1060): its containers come off it, it's made again with the same name, labels
// and options on a free subnet, and they go back on with the names they answer to.
// They keep running, and their resolvers are the pool's, not the bridge's
// (fleet.DNSAddress), so they keep resolving. An environment's own bridge that
// nothing uses goes instead, and DefaultBridge makes it again when an app needs it.

// movedNetwork is what a move reads of its network before it changes anything.
type movedNetwork struct {
	network *docker.Network
	scope   string
	// endpoints are what each reviewed container answers to on the network, by its
	// full ID, and names its names, for words.
	endpoints map[string]docker.EndpointSettings
	names     map[string]string
}

// CheckFleetRangeMove reads the network a reviewed move names, as a plan does,
// and changes nothing: it refuses one that isn't as reviewed any more, or that
// can't move.
func (m *Manager) CheckFleetRangeMove(ctx context.Context, move *dockwellv1.DockerNetworkMove) error {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	_, err := m.readMove(ctx, move)
	return err
}

// MoveOutOfFleetRange carries out a reviewed move, and gives the subnet the
// network moved to, or none for one that went. Where a step fails, what it did is
// put back: the containers go back on the network as it was.
func (m *Manager) MoveOutOfFleetRange(ctx context.Context, move *dockwellv1.DockerNetworkMove) (netip.Prefix, error) {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	read, err := m.readMove(ctx, move)
	if err != nil {
		return netip.Prefix{}, err
	}
	n := read.network
	if move.GetRemove() {
		if err := m.Docker.RemoveNetwork(ctx, n.ID); err != nil && !docker.IsNotFound(err) {
			return netip.Prefix{}, fmt.Errorf("docker couldn't remove network %s: %w. Review the move again", n.Name, err)
		}
		m.mu.Lock()
		err := m.setLease(n.Name, "")
		m.mu.Unlock()
		return netip.Prefix{}, errors.Join(err, m.refreshBridges(ctx, nil))
	}
	m.mu.Lock()
	old, next, err := m.moveLease(ctx, n.Name)
	m.mu.Unlock()
	if err != nil {
		return netip.Prefix{}, err
	}
	undoLease := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.setLease(n.Name, old)
	}
	ids := slices.Sorted(maps.Keys(read.endpoints))
	// reconnect puts each container back on network id, as it was there.
	reconnect := func(id string, which []string) error {
		var errs []error
		for _, ctr := range which {
			if err := m.Docker.ConnectEndpoint(ctx, id, ctr, read.endpoints[ctr]); err != nil {
				errs = append(errs, fmt.Errorf("docker couldn't put %s back on network %s: %w", read.names[ctr], n.Name, err))
			}
		}
		return errors.Join(errs...)
	}
	for i, ctr := range ids {
		if err := m.Docker.DisconnectNetwork(ctx, n.ID, ctr); err != nil && !docker.IsNotFound(err) {
			err = fmt.Errorf("docker couldn't take %s off network %s: %w", read.names[ctr], n.Name, err)
			return netip.Prefix{}, errors.Join(err, reconnect(n.ID, ids[:i]), undoLease())
		}
	}
	if err := m.Docker.RemoveNetwork(ctx, n.ID); err != nil {
		err = fmt.Errorf("docker couldn't remove network %s to move it: %w", n.Name, err)
		return netip.Prefix{}, errors.Join(err, reconnect(n.ID, ids), undoLease())
	}
	req := m.movedRequest(n, read.scope, next)
	created, err := m.Docker.CreateNetwork(ctx, req)
	if err != nil {
		// Made again where it was, so what was on it goes back as it was.
		err = fmt.Errorf("docker couldn't make network %s on %s: %w", n.Name, next, err)
		back := m.movedRequest(n, read.scope, netip.MustParsePrefix(move.GetSubnet()))
		again, againErr := m.Docker.CreateNetwork(ctx, back)
		if againErr != nil {
			againErr = fmt.Errorf("docker couldn't make it again on %s either, so its containers are off it: %w", move.GetSubnet(), againErr)
			return netip.Prefix{}, errors.Join(err, againErr, undoLease())
		}
		err = errors.Join(err, reconnect(again, ids), undoLease())
		return netip.Prefix{}, errors.Join(err, m.refreshBridges(ctx, back))
	}
	// The firewall, routes and DNS take the new subnet before what's on it comes back.
	policyErr := m.refreshBridges(ctx, req)
	return next, errors.Join(reconnect(created, ids), policyErr)
}

// refreshBridges has the firewall, routes and DNS take in what a move did to a
// bridge: made, which req says, or gone or put back.
func (m *Manager) refreshBridges(ctx context.Context, req *docker.NetworkCreate) error {
	if m.bridgesChanged != nil {
		return m.bridgesChanged(ctx, req)
	}
	var err error
	if req != nil {
		err = m.NetworkCreated(ctx, req)
	}
	m.NetworkRemoved(ctx)
	return err
}

// readMove reads the network a reviewed move names and what's on it, and checks
// both are as reviewed: the private network's lease in this server's fleet range,
// with the same containers on it, none of them with a fixed address there.
func (m *Manager) readMove(ctx context.Context, move *dockwellv1.DockerNetworkMove) (movedNetwork, error) {
	if m.Docker == nil {
		return movedNetwork{}, errors.New("docker isn't available on this server, so no network can move. Start Docker and review the move again")
	}
	m.mu.Lock()
	running := m.running && !m.Fake
	block, _ := netip.ParsePrefix(m.desired.GetContainerBlock())
	var held []string
	for address, r := range m.endpoints {
		if time.Now().Before(r.until) {
			held = append(held, address)
		}
	}
	m.mu.Unlock()
	if !running || !block.IsValid() {
		return movedNetwork{}, errors.New("this server isn't on the private network, so its bridges hold no fleet range. Review the conflict again")
	}
	n, err := m.Docker.InspectNetwork(ctx, move.GetEngineId())
	switch {
	case docker.IsNotFound(err):
		return movedNetwork{}, fmt.Errorf("network %s is gone, so there's nothing to move. Review the conflict again", move.GetName())
	case err != nil:
		return movedNetwork{}, fmt.Errorf("docker couldn't read network %s: %w", move.GetName(), err)
	}
	subnet, err := netip.ParsePrefix(move.GetSubnet())
	scope := n.Labels[labelScope]
	if err != nil || n.ID != move.GetEngineId() || n.Name != move.GetName() || n.Driver != "bridge" || scope == "" ||
		subnet != fleet.FleetRange(block) || n.Labels[labelSubnet] != subnet.String() ||
		len(n.IPAM.Config) != 1 || n.IPAM.Config[0].Subnet != subnet.String() {
		return movedNetwork{}, fmt.Errorf("network %s no longer holds this server's fleet range as the private network's bridge. Review the conflict again", move.GetName())
	}
	reviewed := make(map[string]string, len(move.GetContainers()))
	for _, c := range move.GetContainers() {
		reviewed[c.GetContainerId()] = c.GetName()
	}
	// The Engine lists running containers on a network; a stopped one keeps it in
	// its settings, and wouldn't start once the network it names is gone.
	on := maps.Clone(n.Containers)
	listed, err := m.Docker.ListContainers(ctx, nil)
	if err != nil {
		return movedNetwork{}, fmt.Errorf("docker couldn't list the containers on network %s: %w", n.Name, err)
	}
	for i := range listed {
		// As the network's detail counts them, which is what the plan reviewed.
		ep := listed[i].NetworkSettings.Networks[n.Name]
		if ep == nil {
			ep = listed[i].NetworkSettings.Networks[n.ID]
		}
		if ep != nil && (ep.NetworkID == n.ID || ep.NetworkID == "") {
			if on == nil {
				on = map[string]docker.NetworkEndpoint{}
			}
			on[listed[i].ID] = docker.NetworkEndpoint{}
		}
	}
	if len(reviewed) != len(on) || slices.ContainsFunc(slices.Collect(maps.Keys(on)), func(id string) bool {
		_, ok := reviewed[id]
		return !ok
	}) {
		return movedNetwork{}, fmt.Errorf("what's on network %s changed since the plan was made. Review the move again", n.Name)
	}
	if move.GetRemove() && (len(reviewed) > 0 || !strings.HasPrefix(n.Name, defaultBridgePrefix)) {
		return movedNetwork{}, fmt.Errorf("network %s is in use or is an app's own, so it moves rather than goes. Review the move again", n.Name)
	}
	if slices.ContainsFunc(held, func(address string) bool {
		a, err := netip.ParseAddr(address)
		return err == nil && subnet.Contains(a)
	}) {
		return movedNetwork{}, fmt.Errorf("a service move holds an address on network %s, so it can't move yet. Review the move again once that move ends", n.Name)
	}
	out := movedNetwork{network: n, scope: scope, endpoints: map[string]docker.EndpointSettings{}, names: reviewed}
	for id, name := range reviewed {
		c, err := m.Docker.InspectContainer(ctx, id)
		if err != nil {
			return movedNetwork{}, fmt.Errorf("docker couldn't read container %s: %w. Review the move again", name, err)
		}
		ep := c.NetworkEndpoint(n.Name, n.ID)
		if ep == nil {
			return movedNetwork{}, fmt.Errorf("what's on network %s changed since the plan was made. Review the move again", n.Name)
		}
		if ep.IPAMConfig != nil && ep.IPAMConfig.IPv4Address != "" {
			return movedNetwork{}, fmt.Errorf("%s keeps a fixed address on network %s, so the network can't move without it. Move that service to another server first", name, n.Name)
		}
		out.endpoints[id] = docker.EndpointSettings{Aliases: ownAliases(c, ep)}
	}
	return out, nil
}

// ownAliases are the names a container answers to on a network that were given
// it: Docker adds its name and, before 25, its short ID, which it adds again.
func ownAliases(c *docker.Container, ep *docker.EndpointSettings) []string {
	var out []string
	for _, a := range ep.Aliases {
		if c.Name != "/"+a && c.Name != a && (len(c.ID) < 12 || a != c.ID[:12]) && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// movedRequest is n as it's made again on subnet: its name, labels and options,
// with the private network's lease and bridge options for subnet.
func (m *Manager) movedRequest(n *docker.Network, scope string, subnet netip.Prefix) *docker.NetworkCreate {
	req := &docker.NetworkCreate{Name: n.Name, Driver: "bridge", Internal: n.Internal, Labels: maps.Clone(n.Labels), Options: maps.Clone(n.Options)}
	if n.EnableIPv6 {
		ipv6 := true
		req.EnableIPv6 = &ipv6
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaseRequest(req, scope, subnet)
	return req
}

// moveLease gives name a lease outside the fleet range in place of the one it
// has, and the one it had. Under mu.
func (m *Manager) moveLease(ctx context.Context, name string) (string, netip.Prefix, error) {
	leases, err := m.allocations()
	if err != nil {
		return "", netip.Prefix{}, err
	}
	old := leases[name]
	if err := m.setLease(name, ""); err != nil {
		return "", netip.Prefix{}, err
	}
	// allocate never gives the last /26, the fleet range's, so the next is outside it.
	next, err := m.allocate(ctx, name)
	if err != nil {
		return "", netip.Prefix{}, errors.Join(err, m.setLease(name, old))
	}
	return old, next, nil
}

// setLease records name's lease as subnet, or none for "". Under mu.
func (m *Manager) setLease(name, subnet string) error {
	leases, err := m.allocations()
	if err != nil {
		return err
	}
	if subnet == "" {
		delete(leases, name)
	} else {
		leases[name] = subnet
	}
	return m.writeAllocations(leases)
}
