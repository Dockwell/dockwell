// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/human"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	networkkind "github.com/dockwell/dockwell/internal/resource/network"
)

// Port paths (ADR 0134): a link whose database runs on one server and whose app
// runs on another, in another environment, opens the database's one port to the
// link's readers alone. At the app's end, the agent keeps the readers from Docker
// and binds each to its port on the bridge, every frame and its ARP, marking what
// a reader sends with PortPathMark, which the forward rule asks of every packet
// onto the path. At the database's end, it admits the path only while the
// container at the pinned address is the database, by its labels, bound the same
// way. The sets and the bindings are written into every load of the tables, and
// changed element by element between loads as Docker's events say.

// bindTable is the bridge family's table that binds each reader, and each linked
// database, to its port.
const bindTable = "bridge dockwell_mesh_bind"

// portPathCheckTimeout is how long a link's check waits for the database, and
// portPathDials how many checks dial at once (the review's M3).
const (
	portPathCheckTimeout = 5 * time.Second
	portPathDials        = 4
)

// portMember is a container's place on a bridge the agent binds: the port Docker
// gave it, its MAC and its address there, and what Dockwell's labels say it is.
type portMember struct {
	container, network, bridge, port string
	mac                              string
	addr                             netip.Addr
	// project and service are its Compose labels: the environment, as the mesh
	// scopes it, and the service.
	scope, service string
	// sandbox is its network namespace's path, and pid its process, for a check
	// from its network.
	sandbox string
	pid     int
}

func (p portMember) key() string { return p.container + "/" + p.network }

// portPath is a MeshPortPath with this server's end of it, as it stands here.
type portPath struct {
	path *agentv1.MeshPortPath
	// app says this server is the app's end; otherwise it's the database's.
	app bool
	// local is the bridge here: the app environment's, or the database's.
	local network
	db    netip.Addr
	// appSubnet is the app environment's bridge on the app's server.
	appSubnet netip.Prefix
	port      uint16
	// set names the nft set of the path's readers, at the app's end, or of the
	// database's address while it's bound, at the database's.
	set string
}

// portSetName is a set's name for a path's key, the same in every load.
func portSetName(prefix, key string) string {
	sum := sha256.Sum256([]byte(key))
	return prefix + hex.EncodeToString(sum[:8])
}

// resolvePortPaths are the port paths this server is an end of, each checked
// against what the private network says of both ends: an end binds its server,
// environment and subnet, so a bridge leased to another environment later grants
// nothing. A path either end can't place is left out, and so admits nothing.
func resolvePortPaths(desired *agentv1.MeshDesired, local []network) []portPath {
	block, err := netip.ParsePrefix(desired.GetContainerBlock())
	if err != nil || len(desired.GetPortPaths()) == 0 {
		return nil
	}
	peerHas := func(server, scope string, contains func(netip.Prefix) bool) bool {
		for _, peer := range desired.GetPeers() {
			if peer.GetServerId() != server {
				continue
			}
			remote, _ := netip.ParsePrefix(peer.GetContainerBlock())
			for _, n := range peer.GetNetworks() {
				if subnet, ok := fleet.NetworkPrefix(n.GetSubnet(), remote); ok && n.GetScope() == scope && contains(subnet) {
					return true
				}
			}
		}
		return false
	}
	var out []portPath
	seen := map[string]bool{}
	for _, p := range desired.GetPortPaths() {
		db, err1 := netip.ParseAddr(p.GetDatabaseAddress())
		appSubnet, err2 := netip.ParsePrefix(p.GetAppSubnet())
		ok := err2 == nil && appSubnet == appSubnet.Masked() && appSubnet.Bits() == fleet.NetworkBits && appSubnet.Addr().Is4()
		if err1 != nil || !db.Is4() || !ok || p.GetPort() == 0 || p.GetPort() > 65535 || p.GetKey() == "" || seen[p.GetKey()] ||
			p.GetAppScope() == "" || p.GetDatabaseScope() == "" || p.GetDatabaseService() == "" {
			continue
		}
		path := portPath{path: p, db: db, appSubnet: appSubnet, port: uint16(p.GetPort())} //nolint:gosec // checked under 65536 above
		switch {
		case block.Contains(appSubnet.Addr()) && !block.Contains(db) && len(p.GetReaders()) > 0:
			i := slices.IndexFunc(local, func(n network) bool { return n.scope == p.GetAppScope() && n.subnet == appSubnet })
			if i < 0 || !peerHas(p.GetDatabaseServer(), p.GetDatabaseScope(), func(s netip.Prefix) bool { return s.Contains(db) }) {
				continue
			}
			path.app, path.local, path.set = true, local[i], portSetName("pp_", p.GetKey())
		case p.GetAppScope() != p.GetDatabaseScope() && block.Contains(db) && !block.Contains(appSubnet.Addr()):
			i := slices.IndexFunc(local, func(n network) bool { return n.scope == p.GetDatabaseScope() && n.subnet.Contains(db) })
			if i < 0 || !peerHas(p.GetAppServer(), p.GetAppScope(), func(s netip.Prefix) bool { return s == appSubnet }) {
				continue
			}
			path.local, path.set = local[i], portSetName("pq_", p.GetKey())
		default:
			continue
		}
		seen[p.GetKey()] = true
		out = append(out, path)
	}
	return out
}

func (p portPath) sameEnvironment() bool {
	return p.path.GetAppScope() != "" && p.path.GetAppScope() == p.path.GetDatabaseScope()
}

// environmentAddress is the link's answer when its reader and database share
// the environment's ordinary DNS. The destination must be the pinned address.
func (m *Manager) environmentAddress(p portPath) netip.Addr {
	name := strings.ToLower(strings.TrimSuffix(p.path.GetPrivateName(), ".")) + "."
	var answer netip.Addr
	m.dns.eachAddress(name, p.local.subnet, func(ip netip.Addr) bool {
		if ip != p.db {
			return true
		}
		answer = ip
		return false
	})
	return answer
}

// reads says whether a member is one of a path's readers.
func (p portPath) reads(m portMember) bool {
	return p.app && m.bridge == p.local.bridge && m.scope == p.path.GetAppScope() && slices.Contains(p.path.GetReaders(), m.service) && m.addr.IsValid()
}

// holds says whether a member is the database a path's end binds: the container
// at the pinned address, by its labels.
func (p portPath) holds(m portMember) bool {
	return !p.app && m.bridge == p.local.bridge && m.addr == p.db && m.scope == p.path.GetDatabaseScope() && m.service == p.path.GetDatabaseService()
}

// portBinding is what the binding table holds now: each bound member, and the
// bridges they're on.
type portBinding struct {
	members []portMember
	bridges []network
}

// bindings are the members every path here binds, and the readers of each path,
// by its set.
func bindings(paths []portPath, members map[string]portMember) (portBinding, map[string][]netip.Addr) {
	var out portBinding
	sets := map[string][]netip.Addr{}
	bound := map[string]bool{}
	bridged := map[string]bool{}
	for k := range paths {
		p := &paths[k]
		if p.sameEnvironment() {
			continue
		}
		sets[p.set] = nil
		for _, key := range slices.Sorted(maps.Keys(members)) {
			m := members[key]
			if !p.reads(m) && !p.holds(m) {
				continue
			}
			if !slices.Contains(sets[p.set], m.addr) {
				sets[p.set] = append(sets[p.set], m.addr)
			}
			if m.port == "" || m.mac == "" || bound[m.key()] {
				continue
			}
			bound[m.key()] = true
			out.members = append(out.members, m)
			if !bridged[p.local.bridge] {
				bridged[p.local.bridge] = true
				out.bridges = append(out.bridges, p.local)
			}
		}
	}
	for _, s := range sets {
		slices.SortFunc(s, netip.Addr.Compare)
	}
	return out, sets
}

// addrList writes addresses as an nft set's elements.
func addrList(addrs []netip.Addr) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

// writePortPathSets declares each path's set, with its members now, in the mesh's
// own table.
func writePortPathSets(b *strings.Builder, paths []portPath, sets map[string][]netip.Addr) {
	for k := range paths {
		p := &paths[k]
		if p.sameEnvironment() {
			continue
		}
		fmt.Fprintf(b, "set %s { type ipv4_addr;", p.set)
		if s := sets[p.set]; len(s) > 0 {
			fmt.Fprintf(b, " elements = { %s }", addrList(s))
		}
		b.WriteString(" }\n")
	}
}

// writePortPathRules writes ADR 0134's forward rules for each path's end here,
// with the forward mark, so preserve_source keeps a reader's own address.
func writePortPathRules(b *strings.Builder, paths []portPath) {
	w := strconv.Quote(fleet.Interface)
	for k := range paths {
		p := &paths[k]
		if p.sameEnvironment() {
			continue
		}
		bridge := strconv.Quote(p.local.bridge)
		if p.app {
			fmt.Fprintf(b, "iifname %s oifname %s meta mark & %#x == %#x ip saddr @%s ip daddr %s tcp dport %d ct state { new, established } meta mark set meta mark | %#x accept\n",
				bridge, w, nftables.PortPathMark, nftables.PortPathMark, p.set, p.db, p.port, nftables.MeshForwardMark)
			fmt.Fprintf(b, "iifname %s oifname %s ip saddr %s tcp sport %d ip daddr @%s ct state established meta mark set meta mark | %#x accept\n",
				w, bridge, p.db, p.port, p.set, nftables.MeshForwardMark)
			continue
		}
		fmt.Fprintf(b, "iifname %s oifname %s ip saddr %s ip daddr @%s tcp dport %d ct state { new, established } meta mark set meta mark | %#x accept\n",
			w, bridge, p.appSubnet, p.set, p.port, nftables.MeshForwardMark)
		fmt.Fprintf(b, "iifname %s oifname %s meta mark & %#x == %#x ip saddr @%s tcp sport %d ip daddr %s ct state established meta mark set meta mark | %#x accept\n",
			bridge, w, nftables.PortPathMark, nftables.PortPathMark, p.set, p.port, p.appSubnet, nftables.MeshForwardMark)
	}
}

// bindingTable is the bridge family's table: with nothing bound, none.
func bindingTable(bind portBinding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table %s {}\ndelete table %s\n", bindTable, bindTable)
	if len(bind.members) == 0 {
		return b.String()
	}
	fmt.Fprintf(&b, "table %s {\n", bindTable)
	var ports, macs, addrs, portMACs, portAddrs, bound, bridges, gateways []string
	for k := range bind.members {
		m := &bind.members[k]
		port := strconv.Quote(m.port)
		ports = append(ports, port)
		macs = append(macs, m.mac)
		addrs = append(addrs, m.addr.String())
		portMACs = append(portMACs, port+" . "+m.mac)
		portAddrs = append(portAddrs, port+" . "+m.addr.String())
		bound = append(bound, port+" . "+m.mac+" . "+m.addr.String())
	}
	for _, n := range bind.bridges {
		bridges = append(bridges, strconv.Quote(n.bridge))
		gateways = append(gateways, strconv.Quote(n.bridge)+" . "+n.subnet.Addr().Next().String())
	}
	set := func(name, kind string, elements []string) {
		fmt.Fprintf(&b, "set %s { type %s;", name, kind)
		if len(elements) > 0 {
			slices.Sort(elements)
			fmt.Fprintf(&b, " elements = { %s }", strings.Join(slices.Compact(elements), ", "))
		}
		b.WriteString(" }\n")
	}
	set("ports", "ifname", ports)
	set("macs", "ether_addr", macs)
	set("addrs", "ipv4_addr", addrs)
	set("port_macs", "ifname . ether_addr", portMACs)
	set("port_addrs", "ifname . ipv4_addr", portAddrs)
	set("bound", "ifname . ether_addr . ipv4_addr", bound)
	set("bridges", "ifname", bridges)
	set("gateways", "ifname . ipv4_addr", gateways)
	mark := uint32(nftables.PortPathMark)
	fmt.Fprintf(&b, `chain prerouting { type filter hook prerouting priority -300; policy accept;
meta mark set meta mark & %#x
meta ibrname @bridges ether type { 8021q, 8021ad } drop
meta ibrname . arp saddr ip @gateways drop
iifname @ports iifname . ether saddr != @port_macs drop
iifname @ports iifname . arp saddr ether != @port_macs drop
iifname @ports iifname . arp saddr ip != @port_addrs drop
iifname @ports iifname . ip saddr != @port_addrs drop
ether saddr @macs iifname . ether saddr != @port_macs drop
ip saddr @addrs iifname . ip saddr != @port_addrs drop
arp saddr ip @addrs iifname . arp saddr ip != @port_addrs drop
iifname . ether saddr . ip saddr @bound meta mark set meta mark | %#x
}
chain output { type filter hook output priority -300; policy accept;
ip daddr @addrs oifname . ip daddr != @port_addrs drop
}
}
`, ^mark, mark)
	return b.String()
}

// portElements is what an event changes between loads: elements added to or
// deleted from the mesh's sets and the binding table's.
func portElements(before, after portBinding, setsBefore, setsAfter map[string][]netip.Addr) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(setsAfter)) {
		was, now := setsBefore[name], setsAfter[name]
		var add, del []netip.Addr
		for _, a := range now {
			if !slices.Contains(was, a) {
				add = append(add, a)
			}
		}
		for _, a := range was {
			if !slices.Contains(now, a) {
				del = append(del, a)
			}
		}
		if len(del) > 0 {
			fmt.Fprintf(&b, "delete element %s %s { %s }\n", table, name, addrList(del))
		}
		if len(add) > 0 {
			fmt.Fprintf(&b, "add element %s %s { %s }\n", table, name, addrList(add))
		}
	}
	elements := func(bind portBinding) map[string][]string {
		out := map[string][]string{}
		for k := range bind.members {
			m := &bind.members[k]
			port := strconv.Quote(m.port)
			out["ports"] = append(out["ports"], port)
			out["macs"] = append(out["macs"], m.mac)
			out["addrs"] = append(out["addrs"], m.addr.String())
			out["port_macs"] = append(out["port_macs"], port+" . "+m.mac)
			out["port_addrs"] = append(out["port_addrs"], port+" . "+m.addr.String())
			out["bound"] = append(out["bound"], port+" . "+m.mac+" . "+m.addr.String())
		}
		for _, n := range bind.bridges {
			out["bridges"] = append(out["bridges"], strconv.Quote(n.bridge))
			out["gateways"] = append(out["gateways"], strconv.Quote(n.bridge)+" . "+n.subnet.Addr().Next().String())
		}
		for k, v := range out {
			slices.Sort(v)
			out[k] = slices.Compact(v)
		}
		return out
	}
	was, now := elements(before), elements(after)
	for _, name := range []string{"ports", "macs", "addrs", "port_macs", "port_addrs", "bound", "bridges", "gateways"} {
		var add, del []string
		for _, e := range now[name] {
			if !slices.Contains(was[name], e) {
				add = append(add, e)
			}
		}
		for _, e := range was[name] {
			if !slices.Contains(now[name], e) {
				del = append(del, e)
			}
		}
		if len(del) > 0 {
			fmt.Fprintf(&b, "delete element %s %s { %s }\n", bindTable, name, strings.Join(del, ", "))
		}
		if len(add) > 0 {
			fmt.Fprintf(&b, "add element %s %s { %s }\n", bindTable, name, strings.Join(add, ", "))
		}
	}
	return b.String()
}

// sameBindingShape says whether two bindings differ only in elements: with
// something bound in both, the table stays and its elements change; from or to
// nothing bound, the table goes or comes, which takes a load.
func sameBindingShape(a, b portBinding) bool {
	return len(a.members) > 0 == (len(b.members) > 0)
}

// portBook is what the agent knows of the containers on the bridges its port
// paths use, from Docker's list and its events.
type portBook struct {
	members map[string]portMember
	// known are every address on each bridge, readers or not, as last read, which
	// tells the resolver a container it can't answer from one it hasn't seen yet.
	known map[string]map[netip.Addr]bool
	// gone is when an event took out a member, by the event's sequence, so a full
	// read begun before it never puts it back; added is when an event put one in,
	// so a full read begun before it never takes it out (the review's L1).
	gone  map[string]uint64
	added map[string]uint64
	seq   uint64
	// ports are the bridge ports Docker gave endpoints, by endpoint ID, and labels
	// each container's, by ID, neither of which changes while it's there.
	ports  map[string]string
	labels map[string][2]string
	// held are the database addresses other containers hold, at the database's
	// end: ADDRESS_TAKEN.
	taken map[netip.Addr]bool
	// states are the last check of each path, by key.
	states map[string]*agentv1.MeshPortPathState
	// read is when the last full read finished.
	read time.Time
}

func (b *portBook) init() {
	if b.members == nil {
		b.members, b.known, b.gone, b.added = map[string]portMember{}, map[string]map[netip.Addr]bool{}, map[string]uint64{}, map[string]uint64{}
		b.ports, b.labels, b.taken = map[string]string{}, map[string][2]string{}, map[netip.Addr]bool{}
		b.states = map[string]*agentv1.MeshPortPathState{}
	}
}

// take records a full read of bridges begun at sequence from: what it found
// replaces what was there, but a member an event took out after it began.
func (b *portBook) take(bridges []string, found []portMember, endpoints map[string][]netip.Addr, from uint64) {
	b.init()
	for key := range b.members {
		m := b.members[key]
		if slices.Contains(bridges, m.bridge) && b.added[key] <= from {
			delete(b.members, key)
		}
	}
	for k := range found {
		m := &found[k]
		if at, ok := b.gone[m.key()]; ok && at > from {
			continue
		}
		if b.added[m.key()] > from {
			continue // an event put it in as the read ran, which is newer
		}
		b.members[m.key()] = *m
	}
	for _, bridge := range bridges {
		known := map[netip.Addr]bool{}
		for _, a := range endpoints[bridge] {
			known[a] = true
		}
		b.known[bridge] = known
	}
	for key, at := range b.gone {
		if at <= from {
			delete(b.gone, key)
		}
	}
	for key, at := range b.added {
		if at <= from {
			delete(b.added, key)
		}
	}
	b.read = time.Now()
}

// add records a member an event says joined.
func (b *portBook) add(m portMember) {
	b.init()
	b.seq++
	delete(b.gone, m.key())
	b.added[m.key()] = b.seq
	b.members[m.key()] = m
	if b.known[m.bridge] == nil {
		b.known[m.bridge] = map[netip.Addr]bool{}
	}
	b.known[m.bridge][m.addr] = true
}

// remove records a container leaving a network, or going, with network "".
func (b *portBook) remove(container, network string) {
	b.init()
	b.seq++
	for key := range b.members {
		m := b.members[key]
		if m.container == container && (network == "" || m.network == network) {
			delete(b.members, key)
			delete(b.added, key)
			b.gone[key] = b.seq
		}
	}
	if network != "" {
		b.gone[container+"/"+network] = b.seq
	}
}

// memberOf is a container's member on a network, from its inspection, or false
// where it isn't on that bridge with an address.
func memberOf(c *docker.Container, n network) (portMember, bool) {
	for _, ep := range c.NetworkSettings.Networks {
		if ep == nil || ep.NetworkID != n.id {
			continue
		}
		addr, err := netip.ParseAddr(ep.IPAddress)
		mac, macErr := net.ParseMAC(ep.MACAddress)
		if err != nil || macErr != nil || !n.subnet.Contains(addr) {
			return portMember{}, false
		}
		return portMember{
			container: c.ID, network: n.id, bridge: n.bridge, addr: addr, mac: mac.String(),
			scope: networkkind.EnvironmentOf(c.Config.Labels[docker.LabelProject]), service: c.Config.Labels[docker.LabelService],
			sandbox: c.NetworkSettings.SandboxKey, pid: c.State.Pid,
		}, true
	}
	return portMember{}, false
}

// portStates are the last checks of the paths here, for the report.
func (b *portBook) portStates(paths []portPath) []*agentv1.MeshPortPathState {
	var out []*agentv1.MeshPortPathState
	for k := range paths {
		p := &paths[k]
		if s := b.states[p.path.GetKey()]; s != nil {
			out = append(out, s)
		}
	}
	return out
}

// setState records a path's check, keeping since while nothing changes.
func (b *portBook) setState(next *agentv1.MeshPortPathState, now time.Time) bool {
	b.init()
	was := b.states[next.GetKey()]
	if was != nil && was.GetOk() == next.GetOk() && was.GetProblem() == next.GetProblem() {
		next.SinceUnix = was.GetSinceUnix()
	} else {
		next.SinceUnix = now.Unix()
	}
	changed := was == nil || was.GetOk() != next.GetOk() || was.GetProblem() != next.GetProblem() ||
		was.GetReaders() != next.GetReaders() || was.GetBound() != next.GetBound() ||
		rttBucket(was.GetRttMicros()) != rttBucket(next.GetRttMicros())
	b.states[next.GetKey()] = next
	return changed
}

// rttBucket rounds a round trip so a report goes out when it moves by about a
// millisecond, not on every check.
func rttBucket(micros uint32) uint32 { return (micros + 500) / 1000 }

// portName is one name the resolver answers to a path's readers alone.
type portName struct {
	bridge  string
	subnet  netip.Prefix
	address netip.Addr
	readers map[netip.Addr]bool
	known   map[netip.Addr]bool
}

// portNames are the names the resolver answers to readers, by lowercase name with
// its dot.
func portNames(paths []portPath, sets map[string][]netip.Addr, known map[string]map[netip.Addr]bool) map[string][]portName {
	out := map[string][]portName{}
	for k := range paths {
		p := &paths[k]
		name := strings.ToLower(strings.TrimSuffix(p.path.GetPrivateName(), ".")) + "."
		if !p.app || p.sameEnvironment() || !fleet.OwnsDNSName(name) {
			continue
		}
		readers := map[netip.Addr]bool{}
		for _, a := range sets[p.set] {
			readers[a] = true
		}
		// The resolver reads its own copy: the port book's maps change under the
		// agent's lock as events come, and a reader they hold before its set is
		// loaded would read as a container known not to read the link.
		out[name] = append(out[name], portName{bridge: p.local.bridge, subnet: p.local.subnet, address: p.db, readers: readers, known: maps.Clone(known[p.local.bridge])})
	}
	return out
}

// portPathWait is how long a service that reads a database on another server
// waits for its paths before its step fails: past an agent's report, the control
// plane's distribution, and both agents' loads, with room for a busy server.
var portPathWait = 60 * time.Second

// WaitPortPaths waits until this server's rules hold the app's end of each port
// path named, by key, which the control plane sends only once the database's end
// holds it (ADR 0134): what a service that reads those links waits for before it
// starts. It tells the control plane of this server's bridges at once, as a bridge
// the service's step just made is what such a path waits for.
func (m *Manager) WaitPortPaths(ctx context.Context, keys []string) error {
	if m == nil || m.Fake || len(keys) == 0 {
		return nil
	}
	m.signalChange()
	ctx, cancel := context.WithTimeout(ctx, portPathWait)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		missing := m.portPathsMissing(keys)
		if len(missing) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			links := make([]string, 0, len(missing))
			for _, key := range missing {
				links = append(links, key[strings.LastIndexByte(key, '/')+1:])
			}
			return fmt.Errorf("the private network didn't hold the path of its link %s at both ends within %s. Open private network to check the path",
				strings.Join(links, ", "), human.Duration(portPathWait))
		case <-tick.C:
		}
	}
}

// portPathsMissing are the keys whose app end this server's loaded rules don't
// hold yet.
func (m *Manager) portPathsMissing(keys []string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, key := range keys {
		if !slices.ContainsFunc(m.portPaths, func(p portPath) bool {
			if !p.app || p.path.GetKey() != key || m.lastFirewall == "" {
				return false
			}
			if p.sameEnvironment() {
				return m.environmentAddress(p).IsValid()
			}
			return strings.Contains(m.lastFirewall, p.set)
		}) {
			out = append(out, key)
		}
	}
	return out
}
