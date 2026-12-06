// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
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
	// moveRetry is how often Maintain tries again to finish a journaled move.
	moveRetry = 30 * time.Second
	// moveRestarts is how many containers restart at once.
	moveRestarts = 8
	// engineGrace is how long Docker gives a container to stop when it sets none.
	engineGrace = 10 * time.Second
	// labelTrial marks the network a move makes to prove Docker takes it.
	labelTrial = docker.OwnPrefix + "mesh.trial"
)

// moveJournal is a move under way, as the agent finishes or undoes it.
type moveJournal struct {
	Name  string `json:"name"`
	OldID string `json:"old_id"`
	// OldLease is the lease the network had, which goes back with it.
	OldLease string `json:"old_lease,omitempty"`
	// Old is the network as it was, and New as it moves: unset until its lease is
	// taken, before which nothing has come off.
	Old        docker.NetworkCreate `json:"old"`
	New        docker.NetworkCreate `json:"new"`
	Containers []movedContainer     `json:"containers"`
}

// newSubnet is the subnet the network moves to, or "" before it has one.
func (j *moveJournal) newSubnet() string {
	if j.New.IPAM == nil || len(j.New.IPAM.Config) == 0 {
		return ""
	}
	return j.New.IPAM.Config[0].Subnet
}

// movedContainer is a container on the network as the move found it.
type movedContainer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Endpoint is what it had on the network, which it gets back.
	Endpoint docker.EndpointSettings `json:"endpoint"`
	// Running says the reviewed plan restarts it once it's back, if it came Off.
	Running bool `json:"running,omitempty"`
	// StopTimeout is its own time to stop, in seconds; nil takes the engine's.
	StopTimeout *int `json:"stop_timeout,omitempty"`
	Off         bool `json:"off,omitempty"`
	Restarted   bool `json:"restarted,omitempty"`
}

// grace is how long c has to stop as it restarts.
func (c *movedContainer) grace() time.Duration {
	if c.StopTimeout != nil && *c.StopTimeout >= 0 {
		return time.Duration(*c.StopTimeout) * time.Second
	}
	return engineGrace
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
	return fmt.Errorf("an earlier move of network %s isn't finished, so another can't start. Dockwell keeps trying to finish it; review the move again once it has", j.Name)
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
	// The journal comes before the lease changes, so an agent that stops in between
	// puts the lease back as it starts.
	m.mu.Lock()
	leases, err := m.allocations()
	m.mu.Unlock()
	if err != nil {
		return netip.Prefix{}, err
	}
	j := &moveJournal{Name: n.Name, OldID: n.ID, OldLease: leases[n.Name], Old: *oldRequest(n)}
	for _, id := range slices.Sorted(maps.Keys(read.containers)) {
		j.Containers = append(j.Containers, read.containers[id])
	}
	if err := m.saveJournal(j); err != nil {
		return netip.Prefix{}, err
	}
	m.mu.Lock()
	next, err := m.moveLease(ctx, n.Name)
	m.mu.Unlock()
	if err != nil {
		return netip.Prefix{}, errors.Join(err, m.abandon(j))
	}
	j.New = *m.movedRequest(n, read.scope, next)
	if err := m.probeMove(ctx, j); err != nil {
		return netip.Prefix{}, errors.Join(fmt.Errorf("docker refuses network %s as it would move to %s, so nothing moved: %w", n.Name, next, err), m.abandon(j))
	}
	if err := m.saveJournal(j); err != nil {
		return netip.Prefix{}, errors.Join(err, m.abandon(j))
	}
	// From here the move finishes or goes back, whatever becomes of the call.
	finish, cancel := resource.Finishing(ctx, finishLimit(j.Containers))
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

// abandon puts back a move that took nothing off: its lease, and no journal.
func (m *Manager) abandon(j *moveJournal) error {
	m.mu.Lock()
	err := m.setLease(j.Name, j.OldLease)
	m.mu.Unlock()
	if rmErr := os.Remove(m.file(moveJournalFile)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		err = errors.Join(err, rmErr)
	}
	return err
}

// ResumeFleetRangeMove finishes a move the agent journaled and didn't see through,
// as after a restart, or puts it back, whichever what's there now allows.
func (m *Manager) ResumeFleetRangeMove(ctx context.Context) error {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	return m.resumeLocked(ctx)
}

// resumeLocked is ResumeFleetRangeMove, with defaultMu held.
func (m *Manager) resumeLocked(ctx context.Context) error {
	j, err := m.readJournal()
	if err != nil || j == nil {
		return err
	}
	m.sweepTrials(ctx, j.Name)
	finish, cancel := resource.Finishing(ctx, finishLimit(j.Containers))
	defer cancel()
	_, err = m.converge(finish, j)
	return err
}

// finishLimit is how long a move of these containers has to finish past its call:
// they restart moveRestarts at a time, each in its own time to stop.
func finishLimit(containers []movedContainer) time.Duration {
	limit := 2 * time.Minute
	var longest time.Duration
	for i := range containers {
		limit += 5 * time.Second
		longest = max(longest, containers[i].grace())
	}
	rounds := (len(containers) + moveRestarts - 1) / moveRestarts
	return limit + time.Duration(rounds)*(longest+5*time.Second)
}

// takeOff takes each container off the old network, then removes it, noting each
// once it's off. It stops at the first that fails, for converge to put back.
func (m *Manager) takeOff(ctx context.Context, j *moveJournal) error {
	for i := range j.Containers {
		c := &j.Containers[i]
		if err := m.Docker.DisconnectNetwork(ctx, j.OldID, c.ID); err != nil && !docker.IsNotFound(err) {
			return fmt.Errorf("docker couldn't take %s off network %s: %w", c.Name, j.Name, err)
		}
		c.Off = true
		if err := m.saveJournal(j); err != nil {
			return err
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
// network there is, with what it had there, each the plan restarts and that came
// off restarts, and the lease follows the network. It reports whether the network
// moved. While a container can't go back, the journal stays, and Maintain tries
// again.
func (m *Manager) converge(ctx context.Context, j *moveJournal) (bool, error) {
	if j.newSubnet() == "" {
		// Stopped before the lease was taken: nothing came off.
		return false, m.abandon(j)
	}
	target, made, err := m.settledNetwork(ctx, j)
	if err != nil {
		return false, err
	}
	moved := target != j.OldID && made == &j.New
	lease := j.OldLease
	if moved {
		lease = j.newSubnet()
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
	restarts := m.restartMoved(ctx, j)
	if err := m.saveJournal(j); err != nil {
		return moved, err
	}
	sweepErr := m.sweep(ctx, j, target)
	if err := os.Remove(m.file(moveJournalFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return moved, err
	}
	return moved, errors.Join(restarts, leaseErr, policyErr, sweepErr)
}

// restartMoved restarts, moveRestarts at a time, each container the plan restarts
// that came off and hasn't restarted yet, each in its own time to stop.
func (m *Manager) restartMoved(ctx context.Context, j *moveJournal) error {
	var due []*movedContainer
	for i := range j.Containers {
		if c := &j.Containers[i]; c.Off && c.Running && !c.Restarted {
			due = append(due, c)
		}
	}
	errs := make([]error, len(due))
	slots := make(chan struct{}, moveRestarts)
	var wg sync.WaitGroup
	for i, c := range due {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			var err error
			if c.StopTimeout != nil {
				err = m.Docker.RestartContainer(ctx, c.ID, c.grace())
			} else {
				err = m.Docker.RestartContainerInItsTime(ctx, c.ID)
			}
			if err != nil && !docker.IsNotFound(err) {
				errs[i] = fmt.Errorf("docker couldn't restart %s on network %s: %w. Restart it to have what reaches it find it again", c.Name, j.Name, err)
			}
		})
	}
	wg.Wait()
	for _, c := range due {
		c.Restarted = true
	}
	return errors.Join(errs...)
}

// settledNetwork is the network a journaled move ends on, made where it's gone:
// as it moves, or, where Docker refuses that, as it was. A network by the name
// that neither the move nor the network it moves made is left alone.
func (m *Manager) settledNetwork(ctx context.Context, j *moveJournal) (string, *docker.NetworkCreate, error) {
	n, err := m.Docker.NetworkNamed(ctx, j.Name)
	switch {
	case err == nil && n.ID == j.OldID:
		return n.ID, &j.Old, nil
	case err == nil:
		scope, subnet := n.Labels[labelScope], n.Labels[labelSubnet]
		on := func(want string) bool {
			return subnet == want && slices.ContainsFunc(n.IPAM.Config, func(c docker.IPAMConfig) bool { return c.Subnet == want })
		}
		switch {
		case scope != j.Old.Labels[labelScope]:
		case on(j.newSubnet()):
			return n.ID, &j.New, nil
		case on(j.Old.IPAM.Config[0].Subnet):
			return n.ID, &j.Old, nil
		}
		return "", nil, fmt.Errorf("something else made a network named %s while it moved, so Dockwell leaves it and the containers that were on the old one as they are. Check it with docker network inspect %s",
			j.Name, j.Name)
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
			j.Name, j.newSubnet(), err, backErr, moveRetry)
	}
	return id, &j.Old, nil
}

// putBack puts c on network target as it was on the old one, unless it's there
// with what it had there, or gone, and then reads it back: on the network,
// answering to its aliases. One that came back on its own, as a container whose
// restart policy started it with no network brings back its network mode bare,
// comes off and goes on again with what it had. A stopped container that names a
// network that's gone, the old one, goes on as Docker replaces that.
func (m *Manager) putBack(ctx context.Context, target string, j *moveJournal, c *movedContainer) error {
	var last error
	for tries := 0; ; {
		ctr, err := m.Docker.InspectContainer(ctx, c.ID)
		switch {
		case docker.IsNotFound(err):
			return nil
		case err == nil:
			ep := ctr.NetworkEndpoint(j.Name, target)
			// A container connected while stopped has no network ID until it starts.
			on := ep != nil && (ep.NetworkID == target || ep.NetworkID == "")
			if on && holds(ep, c.Endpoint) {
				return nil
			}
			if ep != nil {
				// Docker drops a stopped container's endpoint by the network's name, the
				// way to clear one that names the removed network's ID; a running one is
				// on the network it names.
				ref := cmp.Or(ep.NetworkID, target)
				if !ctr.State.Running && ep.NetworkID != target {
					ref = j.Name
				}
				last = m.Docker.DisconnectNetwork(ctx, ref, c.ID)
				if last != nil && !docker.IsNotFound(last) && !m.networkGone(ctx, ep.NetworkID) {
					break
				}
			}
			last = m.Docker.ConnectEndpoint(ctx, target, c.ID, c.Endpoint)
			if last == nil {
				c.Off = true // came off and went back on, so its address changed
			}
		default:
			last = err
		}
		tries++
		if tries >= 4 {
			return fmt.Errorf("docker couldn't put %s back on network %s with what it had there: %w", c.Name, j.Name, cmp.Or(last, errors.New("docker doesn't report the aliases it was given")))
		}
		if last != nil {
			select {
			case <-ctx.Done():
				return fmt.Errorf("couldn't put %s back on network %s before the move's time ran out: %w", c.Name, j.Name, ctx.Err())
			case <-time.After(time.Second):
			}
		}
	}
}

// holds says the endpoint on the network answers to each alias the container had
// there. That's what Docker guarantees of a connect: from API 1.45 Aliases holds
// exactly the aliases asked for, and before, the short container ID too; from 1.44
// DNSNames holds every name it answers to, those aliases among them, with its name
// and short ID, in no order Docker promises (its API changelog, v1.44 and v1.45).
// A container that came back with none of them, as one that rejoined bare, fails it.
// A MAC address isn't compared: Docker gives a reconnected endpoint a new one.
func holds(ep *docker.EndpointSettings, want docker.EndpointSettings) bool {
	for _, a := range want.Aliases {
		if !slices.Contains(ep.Aliases, a) && !slices.Contains(ep.DNSNames, a) {
			return false
		}
	}
	return true
}

// networkGone says the network id names is no more.
func (m *Manager) networkGone(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	_, err := m.Docker.InspectNetwork(ctx, id)
	return docker.IsNotFound(err)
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

// probeMove makes the network as the move would, under a name of its own and a
// trial label, and removes it: Docker takes it, so the network can be made again
// once the old one has gone. A trial an earlier move left goes first.
func (m *Manager) probeMove(ctx context.Context, j *moveJournal) error {
	m.sweepTrials(ctx, j.Name)
	req := j.New
	req.Name = fmt.Sprintf("%s-dwmove-%d", j.Name, time.Now().UnixNano()%1_000_000)
	req.Labels = map[string]string{labelTrial: j.Name}
	id, err := m.Docker.CreateNetwork(ctx, &req)
	if err != nil {
		return err
	}
	gone, cancel := resource.Finishing(ctx, time.Minute)
	defer cancel()
	if err := m.Docker.RemoveNetwork(gone, id); err != nil && !docker.IsNotFound(err) {
		return fmt.Errorf("docker made the trial network %s but couldn't remove it: %w. Dockwell removes it before the next move", req.Name, err)
	}
	return nil
}

// sweepTrials removes trial networks an earlier move of name left, as when the
// agent stopped between making one and removing it.
func (m *Manager) sweepTrials(ctx context.Context, name string) {
	listed, err := m.Docker.ListCleanupNetworks(ctx, 1200)
	if err != nil {
		return
	}
	for i := range listed {
		if listed[i].Labels[labelTrial] == name {
			_ = m.Docker.RemoveNetwork(ctx, listed[i].ID)
		}
	}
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
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, fmt.Errorf("the journal of a network move in %s can't be read: %w. Check the network and its containers with docker network inspect, then remove the file", m.file(moveJournalFile), err)
	}
	if j.Name == "" || j.OldID == "" || j.Old.IPAM == nil || len(j.Old.IPAM.Config) == 0 {
		return nil, fmt.Errorf("the journal of a network move in %s names no network. Check the network and its containers with docker network inspect, then remove the file", m.file(moveJournalFile))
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
	if n.EnableIPv6 && !move.GetRemove() {
		return movedNetwork{}, fmt.Errorf("network %s has IPv6, which a move can't carry to a new subnet, so it stays in the fleet range. Move the apps on it to another server, then review the conflict again", n.Name)
	}
	reviewed := make(map[string]string, len(move.GetContainers()))
	restarts := make(map[string]bool, len(move.GetContainers()))
	for _, c := range move.GetContainers() {
		reviewed[c.GetContainerId()] = c.GetName()
		restarts[c.GetContainerId()] = c.GetRestarts()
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
		// It restarts exactly what the plan said would: one that started or stopped
		// since makes the plan stale (#1060's re-check, N2).
		if c.Running != restarts[id] {
			return movedNetwork{}, fmt.Errorf("what's on network %s changed since the plan was made: %s has started or stopped. Review the move again", n.Name, c.Name)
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
	// Docker takes an endpoint's MAC address on connect from API 1.54 alone: before,
	// it accepts the field and ignores it, and gives the endpoint a new one, as it
	// does on any reconnect (its API changelog, v1.44 and v1.54). So a MAC address
	// set for the container can't come with it, and refuses the move by name.
	if m.Docker.AtLeast("1.54") {
		keep.MACAddress = ep.MACAddress
	} else if configuredMAC(o) {
		return movedContainer{}, fmt.Errorf("%s keeps a fixed MAC address, which Docker can't carry to a network made again, so network %s can't move with it on. Take the MAC address off it, then review the move again", name, n.Name)
	}
	running := c.State.Running && !c.State.Paused
	return movedContainer{ID: id, Name: name, Endpoint: keep, Running: running, StopTimeout: c.Config.StopTimeout}, nil
}

// configuredMAC says a container was made with a MAC address of its own, which
// Docker reports in its Config.
func configuredMAC(o *docker.Options) bool { return !isZeroRaw(o.Config["MacAddress"]) }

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
// has, which the journal holds to put back. Under mu.
func (m *Manager) moveLease(ctx context.Context, name string) (netip.Prefix, error) {
	leases, err := m.allocations()
	if err != nil {
		return netip.Prefix{}, err
	}
	old := leases[name]
	if err := m.setLease(name, ""); err != nil {
		return netip.Prefix{}, err
	}
	// allocate never gives the last /26, the fleet range's, so the next is outside it.
	next, err := m.allocate(ctx, name)
	if err != nil {
		return netip.Prefix{}, errors.Join(err, m.setLease(name, old))
	}
	return next, nil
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
