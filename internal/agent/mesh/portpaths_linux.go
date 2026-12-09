// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/netif"
	networkkind "github.com/dockwell/dockwell/internal/resource/network"
)

const (
	// portReadEvery is how often the agent reads the bridges its port paths use
	// whole, beside Docker's events, and portCheckEvery how often it checks each
	// link from one of its readers (ADR 0134).
	portReadEvery  = 30 * time.Second
	portCheckEvery = 60 * time.Second
	// portAskEvery is how often a query for a link's name from an address the
	// agent hasn't seen may have the agent read that bridge again.
	portAskEvery = time.Second
)

// portCache keeps what doesn't change while a container is on a bridge: its
// labels, by container, and its port and namespace, by endpoint.
type portCache struct {
	mu     sync.Mutex
	labels map[string][2]string
	ends   map[string]portEnd
	asked  map[string]time.Time
}

// portEnd is an endpoint's port on its bridge and the namespace it's in.
type portEnd struct {
	port, sandbox string
	pid           int
}

func (c *portCache) label(id string) ([2]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l, ok := c.labels[id]
	return l, ok
}

func (c *portCache) end(id string) (portEnd, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.ends[id]
	return e, ok
}

func (c *portCache) keep(container string, labels [2]string, endpoint string, e portEnd) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.labels == nil {
		c.labels, c.ends = map[string][2]string{}, map[string]portEnd{}
	}
	if len(c.labels) > 4096 {
		clear(c.labels)
		clear(c.ends)
	}
	c.labels[container] = labels
	if endpoint != "" && e.port != "" {
		c.ends[endpoint] = e
	}
}

// ask says whether a bridge may be read for the resolver now, at most once a
// portAskEvery.
func (c *portCache) ask(bridge string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.asked == nil {
		c.asked = map[string]time.Time{}
	}
	if now.Sub(c.asked[bridge]) < portAskEvery {
		return false
	}
	c.asked[bridge] = now
	return true
}

// endpointPort is the port on bridge of the container's interface with mac: its
// veth's other end, found from inside the container's network namespace, whose
// path Docker makes before the container's process starts. Where that path isn't
// there, it reads the process's. A namespace without that MAC, or a port on
// another bridge, finds nothing.
func endpointPort(sandbox string, pid int, mac, bridge string) (string, error) {
	fd, err := openNetwork(sandbox, pid)
	if err != nil {
		return "", err
	}
	defer unix.Close(fd)
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return "", err
	}
	peer, err := netif.InNetwork(fd, func() (int, error) {
		links, err := netlink.LinkList()
		if err != nil {
			return 0, err
		}
		for _, l := range links {
			if l.Type() == "veth" && slices.Equal(l.Attrs().HardwareAddr, hw) && l.Attrs().ParentIndex > 0 {
				return l.Attrs().ParentIndex, nil
			}
		}
		return 0, fmt.Errorf("the container has no interface with MAC %s", mac)
	})
	if err != nil {
		return "", err
	}
	link, err := netlink.LinkByIndex(peer)
	if err != nil {
		return "", err
	}
	master, err := netlink.LinkByIndex(link.Attrs().MasterIndex)
	if err != nil || master.Attrs().Name != bridge {
		return "", fmt.Errorf("the container's interface isn't a port of %s", bridge)
	}
	return link.Attrs().Name, nil
}

func openNetwork(sandbox string, pid int) (int, error) {
	if sandbox != "" {
		fd, err := unix.Open(sandbox, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			return fd, nil
		}
	}
	if pid > 0 {
		return unix.Open(fmt.Sprintf("/proc/%d/ns/net", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	}
	return -1, errors.New("the container's network namespace isn't there")
}

// portRulesFor are the port paths a load of policy writes, with what the agent
// knows of their readers and databases now. Under mu.
func (m *Manager) portRulesFor(policy *agentv1.MeshDesired, local []network) *portRules {
	paths := resolvePortPaths(policy, local)
	bind, sets := bindings(paths, m.ports.members)
	if !samePortPaths(m.portPaths, paths) {
		m.kickPorts()
	}
	// The resolver answers them once the load holds them (loadFirewall).
	m.portPaths, m.portBind, m.portSets = paths, bind, sets
	return &portRules{paths: paths, sets: sets, bind: bind}
}

func samePortPaths(a, b []portPath) bool {
	return slices.EqualFunc(a, b, func(x, y portPath) bool {
		return x.app == y.app && x.local == y.local && x.set == y.set && proto.Equal(x.path, y.path)
	})
}

// publishPortNames has the resolver answer each path's name to its readers now,
// once the kernel holds them in their sets: a reader is answered only once its
// first packet gets through. Under mu.
func (m *Manager) publishPortNames() {
	if len(m.portPaths) == 0 {
		m.dns.ports.Store(nil)
		return
	}
	names := portNames(m.portPaths, m.portSets, m.ports.known)
	m.dns.ports.Store(&names)
}

func (m *Manager) kickPorts() {
	if m.portKick == nil {
		return
	}
	select {
	case m.portKick <- struct{}{}:
	default:
	}
}

// applyPortChange writes what the book says now: element by element where the
// tables keep their shape, or a load where they don't. Under mu.
func (m *Manager) applyPortChange(ctx context.Context) error {
	if !m.running || m.Fake || len(m.portPaths) == 0 {
		return nil
	}
	bind, sets := bindings(m.portPaths, m.ports.members)
	if !sameBindingShape(m.portBind, bind) {
		return m.updateFirewall(ctx) // which publishes once it loads
	}
	script := portElements(m.portBind, bind, m.portSets, sets)
	m.portBind, m.portSets = bind, sets
	if script == "" {
		m.publishPortNames() // what it knows of the bridge may still be new
		return nil
	}
	if err := m.runNft(ctx, script, false); err != nil {
		// A load writes every element as it is.
		return errors.Join(err, m.updateFirewall(ctx))
	}
	m.publishPortNames()
	m.firewallHash, _ = m.firewallState(ctx)
	return nil
}

// portNetworks are the bridges the port paths here use, each once, and which
// of them a read is limited to, where only is set.
func portNetworks(paths []portPath, only string) []network {
	var out []network
	for k := range paths {
		p := &paths[k]
		if (only == "" || p.local.bridge == only) && !slices.Contains(out, p.local) {
			out = append(out, p.local)
		}
	}
	return out
}

// readPorts reads the bridges the port paths use whole, or only one, from Docker:
// each endpoint's address, and each reader's or database's port, MAC and address.
func (m *Manager) readPorts(ctx context.Context, only string) {
	if m.Docker == nil || m.Fake {
		return
	}
	m.mu.Lock()
	paths := m.portPaths
	from := m.ports.seq
	m.mu.Unlock()
	nets := portNetworks(paths, only)
	if len(nets) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var bridges []string
	var found, unread []portMember
	endpoints := map[string][]netip.Addr{}
	for _, n := range nets {
		info, err := m.Docker.InspectNetwork(ctx, n.id)
		if err != nil {
			continue
		}
		bridges = append(bridges, n.bridge)
		for id, ep := range info.Containers {
			addr, err := netip.ParseAddr(strings.Split(ep.IPv4Address, "/")[0])
			if err != nil || !n.subnet.Contains(addr) {
				continue
			}
			member, outcome := m.portMember(ctx, paths, n, id, ep.EndpointID, ep.MacAddress, addr)
			switch outcome {
			case portFound:
				found = append(found, member)
				endpoints[n.bridge] = append(endpoints[n.bridge], addr)
			case portOther:
				endpoints[n.bridge] = append(endpoints[n.bridge], addr)
			case portUnread:
				// Not known either way: its lookup waits, and never reads as a
				// container known not to read the link (the fourth check's D2).
				unread = append(unread, portMember{container: id, bridge: n.bridge})
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A reader the book holds already stays, though this read couldn't inspect it.
	for i := range unread {
		u := &unread[i]
		for key := range m.ports.members {
			if held := m.ports.members[key]; held.container == u.container && held.bridge == u.bridge {
				found = append(found, held)
				endpoints[held.bridge] = append(endpoints[held.bridge], held.addr)
			}
		}
	}
	m.ports.take(bridges, found, endpoints, from)
	if err := m.applyPortChange(ctx); err != nil && m.Log != nil {
		m.Log.WarnContext(ctx, "can't bind the readers of a link to their ports yet; the agent tries again", "error", err)
	}
}

// portOutcome is what a read made of a container on a path's bridge.
type portOutcome int

const (
	// portUnread is a container it couldn't tell: its inspection or its port
	// failed, as on a slow Docker.
	portUnread portOutcome = iota
	// portOther is one whose labels say it reads no path and is no database.
	portOther
	// portFound is a reader or a database, with its port.
	portFound
)

// portMember is a container on a path's bridge where it's a reader or the
// database there, with its port found; or why not: it's neither, or the agent
// couldn't tell.
func (m *Manager) portMember(ctx context.Context, paths []portPath, n network, container, endpoint, mac string, addr netip.Addr) (portMember, portOutcome) {
	labels, known := m.portCache.label(container)
	end, ended := m.portCache.end(endpoint)
	if !known || !ended {
		c, err := m.Docker.InspectContainer(ctx, container)
		if err != nil {
			return portMember{}, portUnread
		}
		labels = [2]string{networkkind.EnvironmentOf(c.Config.Labels[docker.LabelProject]), c.Config.Labels[docker.LabelService]}
		end.sandbox, end.pid = c.NetworkSettings.SandboxKey, c.State.Pid
	}
	member := portMember{container: container, network: n.id, bridge: n.bridge, mac: strings.ToLower(mac), addr: addr, scope: labels[0], service: labels[1], sandbox: end.sandbox, pid: end.pid}
	if hw, err := net.ParseMAC(mac); err == nil {
		member.mac = hw.String()
	}
	if !slices.ContainsFunc(paths, func(p portPath) bool { return p.reads(member) || p.holds(member) }) {
		m.portCache.keep(container, labels, "", portEnd{})
		return portMember{}, portOther
	}
	if end.port == "" {
		port, err := endpointPort(end.sandbox, end.pid, member.mac, n.bridge)
		if err != nil {
			return portMember{}, portUnread
		}
		end.port = port
	}
	m.portCache.keep(container, labels, endpoint, end)
	member.port = end.port
	return member, portFound
}

// portEvent takes in one of Docker's events between reads.
func (m *Manager) portEvent(ctx context.Context, e docker.EndpointEvent) {
	m.mu.Lock()
	paths := m.portPaths
	switch e.Action {
	case "disconnect", "die", "destroy":
		network := e.Network
		if e.Action != "disconnect" {
			network = ""
		}
		before := len(m.ports.members)
		m.ports.remove(e.Container, network)
		if len(m.ports.members) != before {
			if err := m.applyPortChange(ctx); err != nil && m.Log != nil {
				m.Log.WarnContext(ctx, "can't unbind a link's reader yet; the agent tries again", "error", err)
			}
		}
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	i := slices.IndexFunc(paths, func(p portPath) bool { return p.local.id == e.Network })
	if i < 0 {
		return
	}
	n := paths[i].local
	c, err := m.Docker.InspectContainer(ctx, e.Container)
	if err != nil {
		return
	}
	ep := c.NetworkSettings.Networks
	var endpoint string
	for _, s := range ep {
		if s != nil && s.NetworkID == n.id {
			endpoint = s.EndpointID
		}
	}
	member, ok := memberOf(c, n)
	if !ok {
		return
	}
	m.portCache.keep(c.ID, [2]string{member.scope, member.service}, "", portEnd{})
	member, outcome := m.portMember(ctx, paths, n, c.ID, endpoint, member.mac, member.addr)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch outcome {
	case portFound:
		m.ports.add(member)
		if portEventHold != nil {
			portEventHold()
		}
	case portUnread:
		// The next read, or the resolver's, tells (the fourth check's D2).
		return
	case portOther:
		if m.ports.known[n.bridge] == nil {
			m.ports.init()
			m.ports.known[n.bridge] = map[netip.Addr]bool{}
		}
		for _, s := range ep {
			if s == nil || s.NetworkID != n.id {
				continue
			}
			if a, err := netip.ParseAddr(s.IPAddress); err == nil {
				m.ports.known[n.bridge][a] = true
			}
		}
	}
	if err := m.applyPortChange(ctx); err != nil && m.Log != nil {
		m.Log.WarnContext(ctx, "can't bind a link's reader to its port yet; the agent tries again", "error", err)
	}
}

// watchPorts follows Docker's events for as long as ctx lasts, and reads the
// bridges whole each time the stream opens again, as after Docker restarts.
func (m *Manager) watchPorts(ctx context.Context) {
	if m.Docker == nil || m.Fake {
		return
	}
	for ctx.Err() == nil {
		err := m.Docker.EndpointEvents(ctx, func() { go m.readPorts(ctx, "") }, func(e docker.EndpointEvent) { m.portEvent(ctx, e) })
		if ctx.Err() != nil {
			return
		}
		if err != nil && m.Log != nil {
			m.Log.DebugContext(ctx, "Docker's event stream closed; the agent opens it again", "error", err)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// askPorts is the resolver's: for an address on a path's bridge the agent hasn't
// seen, it reads that bridge again, at most once a second, and says whether it did.
func (m *Manager) askPorts(bridge string) bool {
	if !m.portCache.ask(bridge, time.Now()) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	m.readPorts(ctx, bridge)
	return true
}

// checkPorts checks each link from one of its readers here: it dials the
// database's port from the reader's own network, and keeps the round trip, or
// why it failed. At the database's end, it says whether the database holds its
// address.
func (m *Manager) checkPorts(ctx context.Context) {
	// What the book says of each path is read under the lock, as Docker's events
	// and bridge reads change it under the lock too (the fourth check's D1).
	m.mu.Lock()
	paths := slices.Clone(m.portPaths)
	members := m.ports.members
	readers := map[string][]portMember{}
	bound, taken := map[string]bool{}, map[string]bool{}
	for k := range paths {
		p := &paths[k]
		for _, key := range slicesSortedKeys(members) {
			if p.reads(members[key]) {
				readers[p.path.GetKey()] = append(readers[p.path.GetKey()], members[key])
			}
			if p.holds(members[key]) {
				bound[p.path.GetKey()] = true
			}
		}
		taken[p.path.GetKey()] = m.ports.known[p.local.bridge][p.db]
	}
	down := m.dns.reach.Load()
	m.mu.Unlock()
	now := time.Now()
	var states []*agentv1.MeshPortPathState
	// The dials go a few at a time, each bounded, so many links to a database
	// that doesn't answer take seconds, not a minute (the review's M3).
	var dials sync.WaitGroup
	slots := make(chan struct{}, portPathDials)
	for k := range paths {
		p := &paths[k]
		s := &agentv1.MeshPortPathState{Key: p.path.GetKey()}
		if !p.app {
			held := bound[p.path.GetKey()]
			s.Bound, s.Ok = held, held
			switch {
			case held:
			case taken[p.path.GetKey()]:
				s.Problem = agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_ADDRESS_TAKEN
			default:
				s.Problem = agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_NOT_ANSWERED
			}
			states = append(states, s)
			continue
		}
		rs := readers[p.path.GetKey()]
		s.Readers = uint32(len(rs)) //nolint:gosec // a server's containers
		if len(rs) == 0 {
			states = append(states, s)
			continue
		}
		states = append(states, s)
		// With the database's server known down, the path has no way there: no
		// dial waits it out.
		if down != nil && (*down)[p.path.GetDatabaseServer()] {
			s.Problem = agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_NO_PATH
			continue
		}
		dials.Add(1)
		slots <- struct{}{}
		go func(reader portMember, path portPath) {
			defer func() { <-slots; dials.Done() }()
			answer := m.portPathAddress(path, reader)
			if !answer.IsValid() {
				s.Problem = agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_NOT_ANSWERED
				return
			}
			rtt, err := dialFrom(ctx, reader, netip.AddrPortFrom(answer, path.port))
			switch {
			case err == nil:
				s.Ok, s.RttMicros = true, uint32(min(rtt.Microseconds(), int64(^uint32(0)))) //nolint:gosec // bounded above
			case errors.Is(err, syscall.ECONNREFUSED):
				s.Problem = agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_REFUSED
			default:
				s.Problem = agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_TIMED_OUT
			}
		}(rs[0], *p)
	}
	dials.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for _, s := range states {
		if m.ports.setState(s, now) {
			changed = true
		}
	}
	for key := range m.ports.states {
		if !slices.ContainsFunc(m.portPaths, func(p portPath) bool { return p.path.GetKey() == key }) {
			delete(m.ports.states, key)
			changed = true
		}
	}
	if changed {
		m.signalChange()
	}
}

func slicesSortedKeys(members map[string]portMember) []string {
	keys := make([]string, 0, len(members))
	for k := range members {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// dialFrom connects to the database from a reader's own network, as the app
// would, and says how long the connection took.
func dialFrom(ctx context.Context, reader portMember, to netip.AddrPort) (time.Duration, error) {
	fd, err := openNetwork(reader.sandbox, reader.pid)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	ctx, cancel := context.WithTimeout(ctx, portPathCheckTimeout)
	defer cancel()
	start := time.Now()
	conn, err := netif.InNetwork(fd, func() (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp4", to.String())
	})
	if err != nil {
		return 0, err
	}
	rtt := time.Since(start)
	_ = conn.Close()
	return rtt, nil
}

// fakePortStates are what an agent in the end-to-end fixture says of its port
// paths: each held, a reader at the app's end, a round trip under a millisecond.
func fakePortStates(desired *agentv1.MeshDesired) []*agentv1.MeshPortPathState {
	block, err := netip.ParsePrefix(desired.GetContainerBlock())
	if err != nil {
		return nil
	}
	var out []*agentv1.MeshPortPathState
	for _, p := range desired.GetPortPaths() {
		app, _ := netip.ParsePrefix(p.GetAppSubnet())
		db, _ := netip.ParseAddr(p.GetDatabaseAddress())
		switch {
		case block.Contains(app.Addr()):
			out = append(out, &agentv1.MeshPortPathState{Key: p.GetKey(), Ok: true, RttMicros: 800, Readers: 1})
		case block.Contains(db):
			out = append(out, &agentv1.MeshPortPathState{Key: p.GetKey(), Ok: true, Bound: true})
		}
	}
	return out
}

// portBindState hashes the binding table beside the mesh's, where there is one,
// so repair sees it gone or changed.
func (m *Manager) portBindState(ctx context.Context) ([]byte, error) {
	if len(m.portBind.members) == 0 {
		return nil, nil
	}
	res, err := m.Tools.Run(ctx, nftables.Tool, 5*time.Second, nil, "-nn", "-t", "list", "table", "bridge", "dockwell_mesh_bind")
	if err != nil {
		return nil, err
	}
	if res.Code != 0 {
		return nil, os.ErrNotExist
	}
	return res.Out, nil
}

// portPathReach is how long a reader just started gets to reach its database over
// each of its links before its step fails, as ADR 0134's step 5 says.
var portPathReach = 30 * time.Second

// dialPort is how a check reaches a database from a reader's own network; a test
// stands in for it.
var dialPort = dialFrom

// portEventHold is nil but in a test, which holds an event between the port book
// taking a reader and its set loading, the moment its first lookup may come.
var portEventHold func()

// CheckPortPaths checks each port path named, by key, from the container just
// started, as the app would reach its database: it asks the resolver the link's
// private name as the container's own address, then dials the answer from the
// container's network, on the database's port. A link it doesn't reach within
// 30 s fails the step, so the change rolls back (ADR 0134, step 5).
func (m *Manager) CheckPortPaths(ctx context.Context, keys []string, container string) error {
	if m == nil || m.Fake || len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, portPathReach)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	why := map[string]string{}
	for {
		left := m.reachFrom(ctx, keys, container, why)
		if len(left) == 0 {
			return nil
		}
		keys = left
		select {
		case <-ctx.Done():
			var said []string
			for _, key := range left {
				said = append(said, why[key])
			}
			return fmt.Errorf("%s within %s, so the change rolls back. Open private network to check the path",
				strings.Join(said, "; "), human.Duration(portPathReach))
		case <-tick.C:
		}
	}
}

// reachFrom dials each path named from the container, once, and says which it
// didn't reach, with why, by key.
func (m *Manager) reachFrom(ctx context.Context, keys []string, container string, why map[string]string) []string {
	var left []string
	for _, key := range keys {
		m.mu.Lock()
		var path *portPath
		for k := range m.portPaths {
			if p := &m.portPaths[k]; p.app && p.path.GetKey() == key {
				c := *p
				path = &c
			}
		}
		var reader *portMember
		if path != nil {
			for _, mk := range slicesSortedKeys(m.ports.members) {
				if r := m.ports.members[mk]; r.container == container && path.reads(r) {
					reader = &r
					break
				}
			}
		}
		down := m.dns.reach.Load()
		m.mu.Unlock()
		link := key[strings.LastIndexByte(key, '/')+1:]
		switch {
		case path == nil:
			why[key] = "the private network didn't hold the path of its link " + link
		case reader == nil:
			// Its connect event may not have come yet: the bridge is read again.
			m.readPorts(ctx, path.local.bridge)
			why[key] = fmt.Sprintf("the agent didn't find it on its link %s's network", link)
		case down != nil && (*down)[path.path.GetDatabaseServer()]:
			why[key] = fmt.Sprintf("its link %s has no way to %s's server", link, path.path.GetDatabaseService())
		default:
			// The name as its resolver answers it (the re-check's R9).
			answer := m.portPathAddress(*path, *reader)
			if !answer.IsValid() {
				why[key] = fmt.Sprintf("its resolver didn't answer %s to it", path.path.GetPrivateName())
				break
			}
			_, err := dialPort(ctx, *reader, netip.AddrPortFrom(answer, path.port))
			if err == nil {
				continue
			}
			if errors.Is(err, syscall.ECONNREFUSED) {
				why[key] = fmt.Sprintf("%s refused its link %s on port %d", path.path.GetDatabaseService(), link, path.port)
			} else {
				why[key] = fmt.Sprintf("%s didn't answer its link %s on port %d", path.path.GetDatabaseService(), link, path.port)
			}
		}
		left = append(left, key)
	}
	return left
}

// portPathAddress resolves the name with the same rules the reader's bridge uses.
func (m *Manager) portPathAddress(path portPath, reader portMember) netip.Addr {
	name := strings.ToLower(strings.TrimSuffix(path.path.GetPrivateName(), ".")) + "."
	answer, code, found := m.dns.answerPort(name, path.local.subnet, reader.addr)
	if found && code == dnsmessage.RCodeSuccess {
		return answer
	}
	if path.sameEnvironment() && !found {
		m.dns.eachAddress(name, path.local.subnet, func(ip netip.Addr) bool {
			if ip != path.db {
				return true
			}
			answer = ip
			return false
		})
	}
	return answer
}
