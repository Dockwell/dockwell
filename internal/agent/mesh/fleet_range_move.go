// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
)

// A bridge this server's private network leased before its fleet range was
// reserved can hold that range, the last /26 of the server's block, which stops
// every fleet address on the server (ADR 0129). A reviewed plan moves it out
// (#1060). Docker can't change a network or rename one, so the move takes the
// containers off it, makes it again with the same name, labels and options on a
// free subnet, puts them back with what they had there, and restarts the running
// ones: each has a new address, and what reaches it has to look it up again.
// Their resolvers are the pool's, not the bridge's (fleet.DNSAddress).
//
// Every step is journaled before it's taken, and from the first container taken
// off, the move runs on its own bound, past its call. Whatever ends it early, a
// dropped stream, a Docker call that fails or the agent restarting, converge
// finishes it or puts it back from what it finds: the containers always end on a
// working bridge with what they had. Before anything comes off, a network made as
// the move makes it, under another name, proves Docker takes it.
//
// An environment's own bridge that nothing uses goes instead, and DefaultBridge
// makes it again when an app needs it.

const (
	moveJournalFile = "fleet-range-move.json"
	// moveRestart is how long a container has to stop as it restarts.
	moveRestart = 10 * time.Second
	// moveRetry is how often Maintain tries again to finish a journaled move.
	moveRetry = 30 * time.Second
)

// moveJournal is a move under way, as the agent finishes or undoes it.
type moveJournal struct {
	Name  string `json:"name"`
	OldID string `json:"old_id"`
	// OldLease is the lease the network had, which goes back with it.
	OldLease string `json:"old_lease,omitempty"`
	// Old is the network as it was, and New as it moves.
	Old        docker.NetworkCreate `json:"old"`
	New        docker.NetworkCreate `json:"new"`
	Containers []movedContainer     `json:"containers"`
}

// movedContainer is a container on the network as the move found it.
type movedContainer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Endpoint is what it had on the network, which it gets back.
	Endpoint docker.EndpointSettings `json:"endpoint"`
	// Running says it restarts once it's back, if it was taken Off.
	Running   bool `json:"running,omitempty"`
	Off       bool `json:"off,omitempty"`
	Restarted bool `json:"restarted,omitempty"`
}

// CheckFleetRangeMove reads the network a reviewed move names, as a plan does,
// and changes nothing: it refuses one that isn't as reviewed any more, or that
// can't move.
func (m *Manager) CheckFleetRangeMove(ctx context.Context, move *dockwellv1.DockerNetworkMove) error {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	if j, err := m.readJournal(); err != nil || j != nil {
		return errors.Join(err, m.unfinished(j))
	}
	_, err := m.readMove(ctx, move)
	return err
}

// unfinished says that an earlier move isn't finished yet, which Maintain does.
func (m *Manager) unfinished(j *moveJournal) error {
	if j == nil {
		return nil
	}
	return fmt.Errorf("an earlier move of network %s isn't finished, so another can't start. Dockwell finishes it within a minute; review the move again then", j.Name)
}

// MoveOutOfFleetRange carries out a reviewed move, and gives the subnet the
// network moved to, or none for one that went or was put back.
func (m *Manager) MoveOutOfFleetRange(ctx context.Context, move *dockwellv1.DockerNetworkMove) (netip.Prefix, error) {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	if j, err := m.readJournal(); err != nil || j != nil {
		return netip.Prefix{}, errors.Join(err, m.unfinished(j))
	}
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
	oldLease, next, err := m.moveLease(ctx, n.Name)
	m.mu.Unlock()
	if err != nil {
		return netip.Prefix{}, err
	}
	j := &moveJournal{Name: n.Name, OldID: n.ID, OldLease: oldLease, Old: *oldRequest(n), New: *m.movedRequest(n, read.scope, next)}
	for _, id := range slices.Sorted(maps.Keys(read.containers)) {
		j.Containers = append(j.Containers, read.containers[id])
	}
	undoLease := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.setLease(n.Name, oldLease)
	}
	if err := m.probeMove(ctx, j.New); err != nil {
		return netip.Prefix{}, errors.Join(fmt.Errorf("docker refuses network %s as it would move to %s, so nothing moved: %w", n.Name, next, err), undoLease())
	}
	if err := m.saveJournal(j); err != nil {
		return netip.Prefix{}, errors.Join(err, undoLease())
	}
	// From here the move finishes or goes back, whatever becomes of the call.
	finish, cancel := resource.Finishing(ctx, finishLimit(len(j.Containers)))
	defer cancel()
	stepErr := m.takeOff(finish, j)
	moved, err := m.converge(finish, j)
	if !moved {
		back := fmt.Errorf("network %s is back on %s with what was on it, so nothing moved. Review the move again", n.Name, move.GetSubnet())
		if err != nil {
			back = fmt.Errorf("network %s didn't move", n.Name)
		}
		return netip.Prefix{}, errors.Join(stepErr, err, back)
	}
	// Moved, and what's left, such as a container that didn't restart, says so.
	return next, err
}

// ResumeFleetRangeMove finishes a move the agent journaled and didn't see through,
// as after a restart, or puts it back, whichever what's there now allows.
func (m *Manager) ResumeFleetRangeMove(ctx context.Context) error {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	j, err := m.readJournal()
	if err != nil || j == nil {
		return err
	}
	finish, cancel := resource.Finishing(ctx, finishLimit(len(j.Containers)))
	defer cancel()
	_, err = m.converge(finish, j)
	return err
}

// finishLimit is how long a move of n containers has to finish past its call.
func finishLimit(n int) time.Duration {
	return 2*time.Minute + time.Duration(n)*(moveRestart+5*time.Second)
}

// takeOff takes each container off the old network, then removes it, noting each
// as it goes. It stops at the first that fails, for converge to put back.
func (m *Manager) takeOff(ctx context.Context, j *moveJournal) error {
	for i := range j.Containers {
		c := &j.Containers[i]
		c.Off = true
		if err := m.saveJournal(j); err != nil {
			return err
		}
		if err := m.Docker.DisconnectNetwork(ctx, j.OldID, c.ID); err != nil && !docker.IsNotFound(err) {
			return fmt.Errorf("docker couldn't take %s off network %s: %w", c.Name, j.Name, err)
		}
	}
	if err := m.Docker.RemoveNetwork(ctx, j.OldID); err != nil && !docker.IsNotFound(err) {
		return fmt.Errorf("docker couldn't remove network %s to move it: %w", j.Name, err)
	}
	return nil
}

// converge brings a journaled move to an end from what it finds: the new network
// made, the old one still there, or neither, as when the agent stopped between
// removing one and making the other. Every container goes back on whichever
// network there is, with what it had there, each that came off running restarts,
// and the lease follows the network. It reports whether the network moved. While
// a container can't go back, the journal stays, and Maintain tries again.
func (m *Manager) converge(ctx context.Context, j *moveJournal) (bool, error) {
	target, made, err := m.settledNetwork(ctx, j)
	if err != nil {
		return false, err
	}
	moved := target != j.OldID && made.IPAM != nil && made.IPAM.Config[0].Subnet == j.New.IPAM.Config[0].Subnet
	lease := j.OldLease
	if moved {
		lease = j.New.IPAM.Config[0].Subnet
	}
	m.mu.Lock()
	leaseErr := m.setLease(j.Name, lease)
	m.mu.Unlock()
	var policy *docker.NetworkCreate
	if target != j.OldID {
		policy = made
	}
	policyErr := m.refreshBridges(ctx, policy)
	var missing []error
	for i := range j.Containers {
		if err := m.putBack(ctx, target, j, &j.Containers[i]); err != nil {
			missing = append(missing, err)
		}
	}
	if len(missing) > 0 {
		return moved, errors.Join(append(missing, m.saveJournal(j),
			fmt.Errorf("dockwell tries again every %s until they're back. Check that Docker answers on this server", moveRetry))...)
	}
	var restarts []error
	for i := range j.Containers {
		c := &j.Containers[i]
		if !c.Off || !c.Running || c.Restarted {
			continue
		}
		if err := m.Docker.RestartContainer(ctx, c.ID, moveRestart); err != nil && !docker.IsNotFound(err) {
			restarts = append(restarts, fmt.Errorf("docker couldn't restart %s on network %s: %w. Restart it to have what reaches it find it again", c.Name, j.Name, err))
		}
		c.Restarted = true
		if err := m.saveJournal(j); err != nil {
			return moved, err
		}
	}
	sweepErr := m.sweep(ctx, j, target)
	if err := os.Remove(m.file(moveJournalFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return moved, err
	}
	return moved, errors.Join(append(restarts, leaseErr, policyErr, sweepErr)...)
}

// settledNetwork is the network a journaled move ends on, made where it's gone:
// as it moves, or, where Docker refuses that, as it was.
func (m *Manager) settledNetwork(ctx context.Context, j *moveJournal) (string, *docker.NetworkCreate, error) {
	n, err := m.Docker.NetworkNamed(ctx, j.Name)
	switch {
	case err == nil && n.ID == j.OldID:
		return n.ID, &j.Old, nil
	case err == nil:
		made := &j.Old
		if slices.ContainsFunc(n.IPAM.Config, func(c docker.IPAMConfig) bool { return c.Subnet == j.New.IPAM.Config[0].Subnet }) {
			made = &j.New
		}
		return n.ID, made, nil
	case !docker.IsNotFound(err):
		return "", nil, fmt.Errorf("docker couldn't read network %s to finish moving it: %w", j.Name, err)
	}
	moved := j.New
	id, err := m.Docker.CreateNetwork(ctx, &moved)
	if err == nil {
		return id, &j.New, nil
	}
	back := j.Old
	id, backErr := m.Docker.CreateNetwork(ctx, &back)
	if backErr != nil {
		return "", nil, fmt.Errorf("docker couldn't make network %s on %s (%w) or where it was (%w), so its containers are off it until it can. Dockwell tries again every %s; check that Docker answers on this server",
			j.Name, j.New.IPAM.Config[0].Subnet, err, backErr, moveRetry)
	}
	return id, &j.Old, nil
}

// putBack puts c on network target as it was on the old one, unless it's there, or
// gone. A stopped container that still names the old network's ID comes off it
// first, else it wouldn't start.
func (m *Manager) putBack(ctx context.Context, target string, j *moveJournal, c *movedContainer) error {
	var err error
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("couldn't put %s back on network %s before the move's time ran out: %w", c.Name, j.Name, ctx.Err())
			case <-time.After(time.Second):
			}
		}
		var ctr *docker.Container
		ctr, err = m.Docker.InspectContainer(ctx, c.ID)
		if docker.IsNotFound(err) {
			return nil
		}
		if err != nil {
			continue
		}
		if ep := ctr.NetworkEndpoint(j.Name, target); ep != nil {
			// A container connected while stopped has no network ID until it starts.
			if ep.NetworkID == target || ep.NetworkID == "" {
				return nil
			}
			if err = m.Docker.DisconnectNetwork(ctx, ep.NetworkID, c.ID); err != nil && !docker.IsNotFound(err) {
				continue
			}
		}
		if err = m.Docker.ConnectEndpoint(ctx, target, c.ID, c.Endpoint); err == nil {
			return nil
		}
	}
	return fmt.Errorf("docker couldn't put %s back on network %s: %w", c.Name, j.Name, err)
}

// sweep puts on target what a deploy made on the old network while it moved, which
// would otherwise name a network that's gone and not start.
func (m *Manager) sweep(ctx context.Context, j *moveJournal, target string) error {
	if target == j.OldID {
		return nil
	}
	listed, err := m.Docker.ListContainers(ctx, nil)
	if err != nil {
		return fmt.Errorf("docker couldn't list containers to check what's on network %s: %w", j.Name, err)
	}
	var errs []error
	for i := range listed {
		ep := listed[i].NetworkSettings.Networks[j.Name]
		if ep == nil || ep.NetworkID != j.OldID || slices.ContainsFunc(j.Containers, func(c movedContainer) bool { return c.ID == listed[i].ID }) {
			continue
		}
		c := movedContainer{ID: listed[i].ID, Name: strings.TrimPrefix(slices.Concat(listed[i].Names, []string{listed[i].ID})[0], "/")}
		if full, err := m.Docker.InspectContainer(ctx, c.ID); err == nil {
			if ep := full.NetworkEndpoint(j.Name, j.OldID); ep != nil {
				c.Endpoint = docker.EndpointSettings{Aliases: ownAliases(full, ep)}
			}
		}
		errs = append(errs, m.putBack(ctx, target, j, &c))
	}
	return errors.Join(errs...)
}

// probeMove makes the network as the move would, under a name of its own, and removes
// it: Docker takes it, so the network can be made again once the old one has gone.
func (m *Manager) probeMove(ctx context.Context, req docker.NetworkCreate) error {
	req.Name += "-dwmove"
	req.Labels = nil
	id, err := m.Docker.CreateNetwork(ctx, &req)
	if err != nil {
		return err
	}
	gone, cancel := resource.Finishing(ctx, time.Minute)
	defer cancel()
	if err := m.Docker.RemoveNetwork(gone, id); err != nil && !docker.IsNotFound(err) {
		return fmt.Errorf("docker made the trial network %s but couldn't remove it: %w", req.Name, err)
	}
	return nil
}

func (m *Manager) readJournal() (*moveJournal, error) {
	raw, err := m.readFile(moveJournalFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j moveJournal
	if err := json.Unmarshal(raw, &j); err != nil || j.Name == "" || j.New.IPAM == nil || len(j.New.IPAM.Config) == 0 {
		return nil, fmt.Errorf("the journal of a network move in %s can't be read: %w. Check the network and its containers with docker network inspect, then remove the file", m.file(moveJournalFile), err)
	}
	return &j, nil
}

func (m *Manager) saveJournal(j *moveJournal) error {
	body, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return writeFile(m.file(moveJournalFile), body)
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

// movedNetwork is what a move reads of its network before it changes anything.
type movedNetwork struct {
	network *docker.Network
	scope   string
	// containers are what's on the network, by full ID: running or not, with what
	// each has there.
	containers map[string]movedContainer
}

// readMove reads the network a reviewed move names and what's on it, and checks
// both are as reviewed: the private network's lease in this server's fleet range,
// with the same containers on it, and none with what a move can't carry over.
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
	if n.EnableIPv6 {
		return movedNetwork{}, fmt.Errorf("network %s has IPv6, which a move can't carry to the new subnet, so it can't move. Turn IPv6 off on it, then review the move again", n.Name)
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
	out := movedNetwork{network: n, scope: scope, containers: map[string]movedContainer{}}
	for _, id := range slices.Sorted(maps.Keys(reviewed)) {
		c, err := m.readMoved(ctx, n, id, reviewed[id])
		if err != nil {
			return movedNetwork{}, err
		}
		out.containers[id] = c
	}
	return out, nil
}

// readMoved reads what a container has on network n, which goes back on with it,
// and refuses one that can't move: one that keeps restarting, which Docker can't
// take off a network, and one with a setting there that a move can't carry over.
func (m *Manager) readMoved(ctx context.Context, n *docker.Network, id, name string) (movedContainer, error) {
	c, err := m.Docker.InspectContainer(ctx, id)
	if err != nil {
		return movedContainer{}, fmt.Errorf("docker couldn't read container %s: %w. Review the move again", name, err)
	}
	ep := c.NetworkEndpoint(n.Name, n.ID)
	if ep == nil {
		return movedContainer{}, fmt.Errorf("what's on network %s changed since the plan was made. Review the move again", n.Name)
	}
	if c.State.Restarting {
		return movedContainer{}, fmt.Errorf("%s keeps restarting, and Docker can't take a restarting container off a network, so network %s can't move with it on. Stop it, then review the move again", name, n.Name)
	}
	o, err := m.Docker.InspectOptions(ctx, id)
	if err != nil {
		return movedContainer{}, fmt.Errorf("docker couldn't read container %s: %w. Review the move again", name, err)
	}
	raw := o.NetworkSettings.Networks[n.Name]
	if raw == nil {
		raw = o.NetworkSettings.Networks[n.ID]
	}
	if fixed := fixedOn(raw); len(fixed) > 0 {
		return movedContainer{}, fmt.Errorf("%s keeps a fixed %s on network %s, so the network can't move without it. Move that service to another server first, or take the setting off it",
			name, strings.Join(fixed, " and "), n.Name)
	}
	keep := docker.EndpointSettings{Aliases: ownAliases(c, ep)}
	// Since API 1.44 an endpoint takes its MAC address on connect, so it keeps it;
	// before, a MAC set for the container goes on its first network alone.
	if m.Docker.AtLeast("1.44") {
		keep.MACAddress = ep.MACAddress
	} else if !isZeroRaw(o.Config["MacAddress"]) {
		return movedContainer{}, fmt.Errorf("%s keeps a fixed MAC address, which this Docker can't carry to the moved network, so the network can't move with it on. Update Docker to 25 or later, then review the move again", name)
	}
	running := c.State.Running && !c.State.Paused
	return movedContainer{ID: id, Name: name, Endpoint: keep, Running: running}, nil
}

// fixedOn names what a container's endpoint asks of its network that the moved
// network can't give it: a fixed address, driver options, a gateway priority or
// legacy links.
func fixedOn(raw map[string]json.RawMessage) []string {
	var out []string
	for _, s := range []struct{ key, name string }{
		{"IPAMConfig", "address"}, {"DriverOpts", "set of driver options"}, {"GwPriority", "gateway priority"}, {"Links", "set of links"},
	} {
		if !isZeroRaw(raw[s.key]) {
			out = append(out, s.name)
		}
	}
	return out
}

// isZeroRaw says a JSON value is absent or empty: null, "", 0, false, {} or [],
// or an object whose values all are, as Docker's IPAMConfig is with no address.
func isZeroRaw(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", `""`, "0", "false", "{}", "[]":
		return true
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil {
		for _, v := range object {
			if !isZeroRaw(v) {
				return false
			}
		}
		return true
	}
	return false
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

// oldRequest is n as it is, to make again where it was.
func oldRequest(n *docker.Network) *docker.NetworkCreate {
	return &docker.NetworkCreate{
		Name: n.Name, Driver: "bridge", Internal: n.Internal, Labels: maps.Clone(n.Labels), Options: maps.Clone(n.Options),
		IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: n.IPAM.Config[0].Subnet}}},
	}
}

// movedRequest is n as it's made again on subnet: its name, labels and options,
// with the private network's lease and bridge options for subnet.
func (m *Manager) movedRequest(n *docker.Network, scope string, subnet netip.Prefix) *docker.NetworkCreate {
	req := &docker.NetworkCreate{Name: n.Name, Driver: "bridge", Internal: n.Internal, Labels: maps.Clone(n.Labels), Options: maps.Clone(n.Options)}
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
