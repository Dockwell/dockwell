// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// Two servers: the app's, web, with block 10.112.0.0/20, and the database's, db,
// with 10.112.16.0/20. The app's environment is env_APP and the database's
// env_DATA.
const (
	appScope, dataScope = "env_APP", "env_DATA"
	appBridge, dbBridge = "br-aaaaaaaaaaaa", "br-dddddddddddd"
)

func portPathFixture() (web, db *agentv1.MeshDesired, webLocal, dbLocal []network) {
	path := &agentv1.MeshPortPath{
		Key: "env_APP/db", AppServer: "web", AppSubnet: "10.112.0.0/26", AppScope: appScope, Readers: []string{"blog"},
		DatabaseServer: "db", DatabaseAddress: "10.112.16.10", Port: 5432, DatabaseScope: dataScope, DatabaseService: "shared-db",
		PrivateName: "shared-db.production.data.dockwell.internal",
	}
	web = &agentv1.MeshDesired{
		Address: "10.111.0.1/32", ContainerBlock: "10.112.0.0/20", PortPaths: []*agentv1.MeshPortPath{path},
		Peers: []*agentv1.MeshPeer{{ServerId: "db", ContainerBlock: "10.112.16.0/20", Networks: []*agentv1.MeshNetwork{{Scope: dataScope, Subnet: "10.112.16.0/26"}}}},
	}
	db = &agentv1.MeshDesired{
		Address: "10.111.0.2/32", ContainerBlock: "10.112.16.0/20", PortPaths: []*agentv1.MeshPortPath{path},
		Peers: []*agentv1.MeshPeer{{ServerId: "web", ContainerBlock: "10.112.0.0/20", Networks: []*agentv1.MeshNetwork{{Scope: appScope, Subnet: "10.112.0.0/26"}}}},
	}
	webLocal = []network{{name: "app", id: "aaaaaaaaaaaa0", scope: appScope, bridge: appBridge, subnet: netip.MustParsePrefix("10.112.0.0/26")}}
	dbLocal = []network{{name: "data", id: "dddddddddddd0", scope: dataScope, bridge: dbBridge, subnet: netip.MustParsePrefix("10.112.16.0/26")}}
	return web, db, webLocal, dbLocal
}

func reader(container, addr, port, mac string) portMember {
	return portMember{container: container, network: "aaaaaaaaaaaa0", bridge: appBridge, port: port, mac: mac, addr: netip.MustParseAddr(addr), scope: appScope, service: "blog"}
}

func TestPortPathsResolveEachEnd(t *testing.T) {
	web, db, webLocal, dbLocal := portPathFixture()
	got := resolvePortPaths(web, webLocal)
	if len(got) != 1 || !got[0].app || got[0].local.bridge != appBridge || got[0].db != netip.MustParseAddr("10.112.16.10") || got[0].port != 5432 {
		t.Fatalf("the app's end: %+v", got)
	}
	got = resolvePortPaths(db, dbLocal)
	if len(got) != 1 || got[0].app || got[0].local.bridge != dbBridge || got[0].appSubnet != netip.MustParsePrefix("10.112.0.0/26") {
		t.Fatalf("the database's end: %+v", got)
	}

	// A bridge leased to another environment grants nothing, at either end.
	web.Peers[0].Networks[0].Scope = "env_OTHER"
	if got := resolvePortPaths(web, webLocal); len(got) != 0 {
		t.Fatalf("the database's address on another environment's bridge opened a path: %+v", got)
	}
	db.Peers[0].Networks[0].Scope = "env_OTHER"
	if got := resolvePortPaths(db, dbLocal); len(got) != 0 {
		t.Fatalf("the app's subnet leased to another environment opened a path: %+v", got)
	}
	_, _, webLocal2, _ := portPathFixture()
	webLocal2[0].scope = "env_OTHER"
	web2, _, _, _ := portPathFixture()
	if got := resolvePortPaths(web2, webLocal2); len(got) != 0 {
		t.Fatalf("a local bridge of another environment opened a path: %+v", got)
	}
	// No readers, no path.
	web3, _, webLocal3, _ := portPathFixture()
	web3.PortPaths[0].Readers = nil
	if got := resolvePortPaths(web3, webLocal3); len(got) != 0 {
		t.Fatalf("a path with no readers: %+v", got)
	}
}

func TestPortPathRulesAtEachEnd(t *testing.T) {
	web, db, webLocal, dbLocal := portPathFixture()
	paths := resolvePortPaths(web, webLocal)
	members := map[string]portMember{}
	r := reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10")
	other := portMember{container: "c2", network: "aaaaaaaaaaaa0", bridge: appBridge, port: "veth2", mac: "02:00:00:00:00:11", addr: netip.MustParseAddr("10.112.0.11"), scope: appScope, service: "wiki"}
	members[r.key()], members[other.key()] = r, other
	bind, sets := bindings(paths, members)
	script := firewallWith(web, webLocal, true, ingressSockets{}, nil, &portRules{paths: paths, sets: sets, bind: bind})
	set := paths[0].set
	for _, want := range []string{
		"set " + set + " { type ipv4_addr; elements = { 10.112.0.10 } }",
		`iifname "br-aaaaaaaaaaaa" oifname "dockwell-mesh" meta mark & 0x800 == 0x800 ip saddr @` + set + ` ip daddr 10.112.16.10 tcp dport 5432 ct state { new, established } meta mark set meta mark | 0x200 accept`,
		`iifname "dockwell-mesh" oifname "br-aaaaaaaaaaaa" ip saddr 10.112.16.10 tcp sport 5432 ip daddr @` + set + ` ct state established meta mark set meta mark | 0x200 accept`,
		"table bridge dockwell_mesh_bind {",
		`set bound { type ifname . ether_addr . ipv4_addr; elements = { "veth1" . 02:00:00:00:00:10 . 10.112.0.10 } }`,
		`set gateways { type ifname . ipv4_addr; elements = { "br-aaaaaaaaaaaa" . 10.112.0.1 } }`,
		"iifname . ether saddr . ip saddr @bound meta mark set meta mark | 0x800",
		"ip daddr @addrs oifname . ip daddr != @port_addrs drop",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("the app's end has no %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "10.112.0.11") {
		t.Fatalf("a container that doesn't read the link is bound or admitted:\n%s", script)
	}
	// The path's rules come before the forward chain's final drops.
	if strings.Index(script, "ip saddr @"+set) > strings.Index(script, "iifname \"dockwell-mesh\" drop\noifname \"dockwell-mesh\" drop\n}") {
		t.Fatalf("the path's rules come after the forward chain's drops:\n%s", script)
	}

	paths = resolvePortPaths(db, dbLocal)
	dbMember := portMember{container: "d1", network: "dddddddddddd0", bridge: dbBridge, port: "vethd", mac: "02:00:00:00:10:10", addr: netip.MustParseAddr("10.112.16.10"), scope: dataScope, service: "shared-db"}
	bind, sets = bindings(paths, map[string]portMember{dbMember.key(): dbMember})
	script = firewallWith(db, dbLocal, true, ingressSockets{}, nil, &portRules{paths: paths, sets: sets, bind: bind})
	set = paths[0].set
	for _, want := range []string{
		"set " + set + " { type ipv4_addr; elements = { 10.112.16.10 } }",
		`iifname "dockwell-mesh" oifname "br-dddddddddddd" ip saddr 10.112.0.0/26 ip daddr @` + set + ` tcp dport 5432 ct state { new, established } meta mark set meta mark | 0x200 accept`,
		`iifname "br-dddddddddddd" oifname "dockwell-mesh" meta mark & 0x800 == 0x800 ip saddr @` + set + ` tcp sport 5432 ip daddr 10.112.0.0/26 ct state established meta mark set meta mark | 0x200 accept`,
		`"vethd" . 02:00:00:00:10:10 . 10.112.16.10`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("the database's end has no %q:\n%s", want, script)
		}
	}

	// Another container at the database's address, not the database by its
	// labels, admits nothing and is bound to nothing.
	squatter := dbMember
	squatter.service = "other"
	bind, sets = bindings(paths, map[string]portMember{squatter.key(): squatter})
	script = firewallWith(db, dbLocal, true, ingressSockets{}, nil, &portRules{paths: paths, sets: sets, bind: bind})
	if !strings.Contains(script, "set "+set+" { type ipv4_addr; }") || strings.Contains(script, "table bridge dockwell_mesh_bind {\n") {
		t.Fatalf("a container that isn't the database holds the path:\n%s", script)
	}
}

func TestPortBindingTableGoesWithNothingBound(t *testing.T) {
	if got := bindingTable(portBinding{}); got != "table bridge dockwell_mesh_bind {}\ndelete table bridge dockwell_mesh_bind\n" {
		t.Fatalf("with nothing bound: %q", got)
	}
}

func TestPortElementsChangeOneByOne(t *testing.T) {
	web, _, webLocal, _ := portPathFixture()
	paths := resolvePortPaths(web, webLocal)
	a := reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10")
	b := reader("c3", "10.112.0.12", "veth3", "02:00:00:00:00:12")
	before, setsBefore := bindings(paths, map[string]portMember{a.key(): a})
	after, setsAfter := bindings(paths, map[string]portMember{b.key(): b})
	if !sameBindingShape(before, after) {
		t.Fatal("one reader for another changed the table's shape")
	}
	script := portElements(before, after, setsBefore, setsAfter)
	for _, want := range []string{
		"delete element inet dockwell_mesh " + paths[0].set + " { 10.112.0.10 }",
		"add element inet dockwell_mesh " + paths[0].set + " { 10.112.0.12 }",
		`delete element bridge dockwell_mesh_bind bound { "veth1" . 02:00:00:00:00:10 . 10.112.0.10 }`,
		`add element bridge dockwell_mesh_bind bound { "veth3" . 02:00:00:00:00:12 . 10.112.0.12 }`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("no %q in:\n%s", want, script)
		}
	}
	if strings.Contains(script, "gateways") {
		t.Fatalf("the bridge's elements changed though it's still bound:\n%s", script)
	}
	none, _ := bindings(paths, nil)
	if sameBindingShape(before, none) {
		t.Fatal("the last reader going kept the table's shape")
	}
}

func TestPortBookKeepsANewerRemoval(t *testing.T) {
	var book portBook
	a := reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10")
	book.add(a)
	from := book.seq
	// A full read begins, an event takes the reader out, then the read, which
	// still saw it, finishes.
	book.remove("c1", "")
	book.take([]string{appBridge}, []portMember{a}, map[string][]netip.Addr{appBridge: {a.addr}}, from)
	if _, ok := book.members[a.key()]; ok {
		t.Fatal("a full read put back a reader an event newer than it took out")
	}
	// The next read, begun after the event, puts it back.
	book.take([]string{appBridge}, []portMember{a}, nil, book.seq)
	if _, ok := book.members[a.key()]; !ok {
		t.Fatal("a read begun after the removal didn't take the reader in")
	}
	// A read leaves other bridges as they are.
	d := portMember{container: "d1", network: "x", bridge: dbBridge, addr: netip.MustParseAddr("10.112.16.10")}
	book.add(d)
	book.take([]string{appBridge}, nil, nil, book.seq)
	if _, ok := book.members[d.key()]; !ok {
		t.Fatal("a read of one bridge forgot another's")
	}
}

// A reader an event adds while a full read runs stays: the read, begun before it,
// didn't see it (the review's L1).
func TestPortBookKeepsANewerAddition(t *testing.T) {
	var book portBook
	a := reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10")
	b := reader("c2", "10.112.0.11", "veth2", "02:00:00:00:00:11")
	book.add(a)
	from := book.seq
	// A full read begins, an event adds a second reader, then the read, which
	// saw only the first, finishes.
	book.add(b)
	book.take([]string{appBridge}, []portMember{a}, map[string][]netip.Addr{appBridge: {a.addr}}, from)
	if _, ok := book.members[b.key()]; !ok {
		t.Fatal("a full read took out a reader an event newer than it added")
	}
	if _, ok := book.members[a.key()]; !ok {
		t.Fatal("a full read lost the reader it saw")
	}
	// A read begun after the event, which no longer sees it, takes it out.
	book.take([]string{appBridge}, []portMember{a}, nil, book.seq)
	if _, ok := book.members[b.key()]; ok {
		t.Fatal("a read begun after the addition kept a reader it didn't see")
	}
	if len(book.added) != 0 {
		t.Errorf("additions a read has seen past stay on the book: %v", book.added)
	}
}

func TestPortStateKeepsSince(t *testing.T) {
	var book portBook
	now := time.Unix(1000, 0)
	book.setState(&agentv1.MeshPortPathState{Key: "k", Ok: true, RttMicros: 800}, now)
	if changed := book.setState(&agentv1.MeshPortPathState{Key: "k", Ok: true, RttMicros: 900}, now.Add(time.Minute)); changed {
		t.Fatal("a round trip that moved by a tenth of a millisecond read as a change")
	}
	if got := book.states["k"].GetSinceUnix(); got != 1000 {
		t.Fatalf("since moved while nothing changed: %d", got)
	}
	if changed := book.setState(&agentv1.MeshPortPathState{Key: "k", Problem: agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_TIMED_OUT}, now.Add(2*time.Minute)); !changed {
		t.Fatal("a failure read as no change")
	}
	if got := book.states["k"].GetSinceUnix(); got != 1120 {
		t.Fatalf("since didn't move with the failure: %d", got)
	}
}

func TestPortNameAnsweredToReadersAlone(t *testing.T) {
	web, _, webLocal, _ := portPathFixture()
	paths := resolvePortPaths(web, webLocal)
	a := reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10")
	_, sets := bindings(paths, map[string]portMember{a.key(): a})
	known := map[string]map[netip.Addr]bool{appBridge: {netip.MustParseAddr("10.112.0.10"): true, netip.MustParseAddr("10.112.0.11"): true}}
	names := portNames(paths, sets, known)
	var d meshDNS
	d.ports.Store(&names)
	reads := 0
	read := func(string) bool { reads++; return true }
	d.portRead.Store(&read)
	query := func(source string) dnsmessage.Message {
		t.Helper()
		q := dnsmessage.Message{Header: dnsmessage.Header{ID: 7, RecursionDesired: true}, Questions: []dnsmessage.Question{{
			Name: dnsmessage.MustNewName("Shared-DB.production.data.dockwell.internal."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
		}}}
		raw, err := q.Pack()
		if err != nil {
			t.Fatal(err)
		}
		var got dnsmessage.Message
		if err := got.Unpack(d.answer(raw, netip.MustParsePrefix("10.112.0.0/26"), netip.MustParseAddr(source), false, nil)); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := query("10.112.0.10"); got.RCode != dnsmessage.RCodeSuccess || len(got.Answers) != 1 ||
		got.Answers[0].Body.(*dnsmessage.AResource).A != [4]byte{10, 112, 16, 10} {
		t.Fatalf("the reader got %v", got)
	}
	if got := query("10.112.0.11"); got.RCode != dnsmessage.RCodeNameError || len(got.Answers) != 0 {
		t.Fatalf("a container that doesn't read the link got %v", got)
	}
	if reads != 0 {
		t.Fatal("a known address had the agent read the bridge")
	}
	// An address it still doesn't know after reading the bridge, and waiting, gets
	// SERVFAIL, which resolvers try again.
	waitWas := portAnswerWait
	t.Cleanup(func() { portAnswerWait = waitWas })
	portAnswerWait = 200 * time.Millisecond
	if got := query("10.112.0.20"); got.RCode != dnsmessage.RCodeServerFailure || len(got.Answers) != 0 || reads == 0 {
		t.Fatalf("an address not seen yet got %v, with %d reads", got, reads)
	}
}

// A reader whose Docker event has come, but whose set isn't loaded yet, is never
// answered as a container known not to read the link: its first lookup waits for
// the agent to load its set, and gets the database's address (the CI failure on
// 49f1762b2: "Name does not resolve", and a race on the port book's map).
func TestANewReaderIsAnsweredOnceItsSetIsLoaded(t *testing.T) {
	web, _, webLocal, _ := portPathFixture()
	m := &Manager{changed: make(chan struct{}, 1)}
	m.portPaths = resolvePortPaths(web, webLocal)
	load := func() {
		_, m.portSets = bindings(m.portPaths, m.ports.members)
		m.publishPortNames()
	}
	m.mu.Lock()
	m.ports.add(reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10"))
	load()
	// The event for a second reader: the book holds it, its set isn't loaded.
	m.ports.add(reader("c2", "10.112.0.12", "veth2", "02:00:00:00:00:12"))
	m.mu.Unlock()
	loaded := false
	read := func(string) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		load()
		loaded = true
		return true
	}
	m.dns.portRead.Store(&read)
	address, rcode, ok := m.dns.answerPort("shared-db.production.data.dockwell.internal.", netip.MustParsePrefix("10.112.0.0/26"), netip.MustParseAddr("10.112.0.12"))
	if !ok || rcode != dnsmessage.RCodeSuccess || address != netip.MustParseAddr("10.112.16.10") || !loaded {
		t.Fatalf("the new reader got %v %v %v, after its set loaded: %v", address, rcode, ok, loaded)
	}
}

// A service that reads a database on another server waits until the rules this
// server loaded hold its path's app end, which the control plane sends only once
// the database's end holds it, and says which link didn't come in time (ADR 0134).
func TestAServiceWaitsForItsPathsLoaded(t *testing.T) {
	web, _, webLocal, _ := portPathFixture()
	m := &Manager{changed: make(chan struct{}, 1)}
	m.portPaths = resolvePortPaths(web, webLocal)
	m.lastFirewall = firewallWith(web, webLocal, true, ingressSockets{}, nil, &portRules{paths: m.portPaths})
	if err := m.WaitPortPaths(t.Context(), []string{"env_APP/db"}); err != nil {
		t.Fatalf("a path its rules hold: %v", err)
	}
	select {
	case <-m.changed:
	default:
		t.Error("waiting didn't tell the control plane of this server's bridges")
	}

	defer func(was time.Duration) { portPathWait = was }(portPathWait)
	portPathWait = 300 * time.Millisecond
	m.lastFirewall = ""
	err := m.WaitPortPaths(t.Context(), []string{"env_APP/db"})
	if err == nil || err.Error() != "the private network didn't hold the path of its link db at both ends within 0.3 s. Open private network to check the path" {
		t.Fatalf("rules that don't hold it yet: %v", err)
	}
	m.lastFirewall = firewallWith(web, webLocal, true, ingressSockets{}, nil, &portRules{paths: m.portPaths})
	if err := m.WaitPortPaths(t.Context(), []string{"env_APP/db", "env_APP/cache"}); err == nil || !strings.Contains(err.Error(), "its link cache at both ends") {
		t.Fatalf("a path it hasn't been sent: %v", err)
	}
}

func TestAnEnvironmentPortCheckWaitsForItsDNSWithoutOpeningRules(t *testing.T) {
	web, db, webLocal, dbLocal := portPathFixture()
	path := web.GetPortPaths()[0]
	path.DatabaseScope = path.GetAppScope()
	path.PrivateName = "shared-db.production.dockwell.internal"
	path.Port = 27017
	web.Peers[0].Networks[0].Scope = path.GetAppScope()
	dbLocal[0].scope = path.GetAppScope()
	if got := resolvePortPaths(db, dbLocal); len(got) != 0 {
		t.Fatalf("the database end adds no path on its own environment: %v", got)
	}
	m := &Manager{lastFirewall: "ordinary environment policy"}
	m.portPaths = resolvePortPaths(web, webLocal)
	if len(m.portPaths) != 1 {
		t.Fatalf("the reader's check: %v", m.portPaths)
	}
	m.ports.add(reader("reader", "10.112.0.10", "veth1", "02:00:00:00:00:10"))
	bind, sets := bindings(m.portPaths, m.ports.members)
	var rules strings.Builder
	writePortPathSets(&rules, m.portPaths, sets)
	writePortPathRules(&rules, m.portPaths)
	if rules.Len() != 0 || len(bind.members) != 0 || len(portNames(m.portPaths, sets, nil)) != 0 {
		t.Fatalf("the ordinary environment network got custom firewall or DNS rules: %s", rules.String())
	}
	keys := []string{path.GetKey()}
	if got := m.portPathsMissing(keys); len(got) != 1 {
		t.Fatal("the app could start before the database's name is published")
	}
	m.dns.install([]*agentv1.MeshDNSRecord{{
		Name: path.GetPrivateName(), Address: path.GetDatabaseAddress(), ServerId: path.GetDatabaseServer(),
		Sources: []string{path.GetAppSubnet()},
	}})
	if got := m.portPathsMissing(keys); len(got) != 0 {
		t.Fatalf("the app must start once ordinary DNS is ready: %v", got)
	}
}
