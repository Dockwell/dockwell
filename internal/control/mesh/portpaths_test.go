// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/linkpaths"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The database's server is sent a path first, and the app's server only once the
// database's agent reports a policy that holds it, so a service on the app's
// server that waits for its path starts with both ends open (ADR 0134). A path the
// app's server holds already stays while the database's server is away.
func TestAPathReachesTheAppsServerAfterTheDatabases(t *testing.T) {
	path := &agentv1.MeshPortPath{Key: "env_APP/db", AppServer: "web", DatabaseServer: "vps"}
	derived := func() map[string][]*agentv1.MeshPortPath {
		return map[string][]*agentv1.MeshPortPath{"web": {path}, "vps": {path}}
	}
	m := &Manager{streams: map[string]*stream{"web": {}, "vps": {}}}
	got := m.databaseEndFirst(derived())
	if len(got["vps"]) != 1 || len(got["web"]) != 0 {
		t.Fatalf("before the database's end holds it: %v", got)
	}
	m.streams["vps"].applied = &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}
	got = m.databaseEndFirst(derived())
	if len(got["vps"]) != 1 || len(got["web"]) != 1 {
		t.Fatalf("once the database's end holds it: %v", got)
	}
	// The database's server goes away: the app's server keeps what it was sent.
	m.streams["web"].last = &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}
	delete(m.streams, "vps")
	if got = m.databaseEndFirst(derived()); len(got["web"]) != 1 {
		t.Fatalf("with the database's server away: %v", got)
	}
}

// After the control plane restarts, an app's server keeps a path its agent
// reports holding, before the database's agent is heard (the review's M1); a path
// that changes, as a new pin does, waits for the database's end again (L3).
func TestAPathTheAppHoldsSurvivesARestart(t *testing.T) {
	path := &agentv1.MeshPortPath{Key: "env_APP/db", AppServer: "web", DatabaseServer: "vps", DatabaseAddress: "10.112.16.10"}
	derived := func(p *agentv1.MeshPortPath) map[string][]*agentv1.MeshPortPath {
		return map[string][]*agentv1.MeshPortPath{"web": {p}, "vps": {p}}
	}
	m := &Manager{
		streams: map[string]*stream{"web": {}},
		reports: map[string]*agentv1.MeshReport{"web": {PortPaths: []*agentv1.MeshPortPathState{{Key: "env_APP/db", Ok: true}}}},
	}
	if got := m.databaseEndFirst(derived(path)); len(got["web"]) != 1 {
		t.Fatalf("after a restart the app's server lost its path: %v", got)
	}
	m.streams["web"].last = &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}
	m.streams["vps"] = &stream{applied: &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}}
	moved := proto.CloneOf(path)
	moved.DatabaseAddress = "10.112.16.11"
	if got := m.databaseEndFirst(derived(moved)); len(got["web"]) != 0 || len(got["vps"]) != 1 {
		t.Fatalf("a path with a new pin went to the app's server before the database's: %v", got)
	}
}

// A path goes to neither end where either agent can't keep port paths, so no step
// waits on one, and an old agent never holds half of it (the review's H4).
func TestAPathAnAgentCantKeepGoesToNeitherEnd(t *testing.T) {
	path := &agentv1.MeshPortPath{Key: "env_APP/db", AppServer: "web", DatabaseServer: "vps"}
	other := &agentv1.MeshPortPath{Key: "env_APP/cache", AppServer: "web2", DatabaseServer: "vps"}
	derived := map[string][]*agentv1.MeshPortPath{"web": {path}, "web2": {other}, "vps": {path, other}}
	m := &Manager{portSupport: func(server string) bool { return server != "web" }}
	got := m.keptByBoth(derived)
	if len(got["web"]) != 0 || len(got["vps"]) != 1 || got["vps"][0].GetKey() != "env_APP/cache" || len(got["web2"]) != 1 {
		t.Fatalf("with web's agent behind, the paths went to %v", got)
	}
	m.portSupport = nil
	if got := m.keptByBoth(derived); len(got["web"]) != 1 || len(got["vps"]) != 2 {
		t.Fatalf("with every agent current: %v", got)
	}
}

// A link the control plane can't read opens no path, but keeps its reach row, as
// it last read, with a problem of its own, so the card and the alert say why its
// app lost its database (the re-check's R6).
func TestALinkThatCantBeReadSaysSo(t *testing.T) {
	link := linkpaths.Link{
		Key: "env_APP/db", Name: "db", AppEnvironment: "env_APP", Readers: []string{"blog"}, ReaderIDs: []string{"svc_blog"}, AppServers: []string{"web"},
		DatabaseEnvironment: "env_DATA", DatabaseService: "shared-db", DatabaseServers: []string{"vps"},
		Address: "10.112.16.10", Port: 5432, Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
	}
	var unreadable []string
	m := &Manager{}
	m.SetPortPaths(func(context.Context) ([]linkpaths.Link, []string, error) {
		if len(unreadable) > 0 {
			return nil, unreadable, nil
		}
		return []linkpaths.Link{link}, nil, nil
	}, nil)
	read := func() *snapshot {
		t.Helper()
		s := &snapshot{networks: map[string][]*agentv1.MeshNetwork{"web": {{Scope: "env_APP", Subnet: "10.112.0.0/26"}}}}
		if err := m.collectPortPaths(t.Context(), s, m.readPortLinks(t.Context(), s)); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Read, its path goes out, to the database's end first.
	if s := read(); len(s.portPaths["vps"]) != 1 {
		t.Fatalf("a link read: %v", s.portPaths)
	}
	unreadable = []string{"env_APP/db"}
	s := read()
	if len(s.portPaths["web"]) != 0 || len(s.portPaths["vps"]) != 0 {
		t.Fatalf("a link that can't be read opened %v", s.portPaths)
	}
	reach := m.LinkReach()
	if len(reach) != 1 || reach[0].Problem != v1.LinkReachProblem_LINK_REACH_PROBLEM_UNREADABLE || reach[0].AppServer != "web" {
		t.Fatalf("its reach: %+v", reach)
	}
	// Read again, it's as it was.
	unreadable = nil
	read()
	if reach := m.LinkReach(); len(reach) != 1 || reach[0].Problem == v1.LinkReachProblem_LINK_REACH_PROBLEM_UNREADABLE {
		t.Fatalf("read again: %+v", reach)
	}
}

// A link that can't be read after the control plane starts again still has its
// row, from the read the store kept (the third check's C5).
func TestALinkThatCantBeReadAfterARestartSaysSo(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		link := linkpaths.Link{
			Key: "env_APP/db", Name: "db", AppEnvironment: "env_APP", Readers: []string{"blog"}, ReaderIDs: []string{"svc_blog"}, AppServers: []string{"web"},
			DatabaseEnvironment: "env_DATA", DatabaseService: "shared-db", DatabaseServers: []string{"vps"},
			Address: "10.112.16.10", Port: 5432, Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
		}
		read := func(m *Manager, unreadable []string) {
			t.Helper()
			m.SetPortPaths(func(context.Context) ([]linkpaths.Link, []string, error) {
				if len(unreadable) > 0 {
					return nil, unreadable, nil
				}
				return []linkpaths.Link{link}, nil, nil
			}, nil)
			s := &snapshot{networks: map[string][]*agentv1.MeshNetwork{"web": {{Scope: "env_APP", Subnet: "10.112.0.0/26"}}}}
			if err := m.collectPortPaths(t.Context(), s, m.readPortLinks(t.Context(), s)); err != nil {
				t.Fatal(err)
			}
		}
		read(&Manager{db: db}, nil)
		// Started again, it reads nothing of the link before it fails to.
		again := &Manager{db: db}
		read(again, []string{"env_APP/db"})
		reach := again.LinkReach()
		if len(reach) != 1 || reach[0].Problem != v1.LinkReachProblem_LINK_REACH_PROBLEM_UNREADABLE || reach[0].AppServer != "web" ||
			reach[0].Link.DatabaseService != "shared-db" || reach[0].Link.Readers[0] != "blog" {
			t.Fatalf("after a restart its reach is %+v", reach)
		}
	})
}

func TestAnOlderAgentCanKeepPortPathsButNotSameEnvironmentChecks(t *testing.T) {
	path := &agentv1.MeshPortPath{Key: "env_APP/db", AppServer: "web", DatabaseServer: "vps", AppScope: "env_APP", DatabaseScope: "env_APP"}
	m := &Manager{}
	m.SetSameEnvironmentPortChecks(func(server string) bool { return server != "web" })
	paths := map[string][]*agentv1.MeshPortPath{"web": {path}}
	if got := m.keptByBoth(paths); len(got["web"]) > 0 {
		t.Fatalf("a check went to an older reader agent: %v", got)
	}
	m.SetSameEnvironmentPortChecks(func(string) bool { return true })
	m.portSupport = func(string) bool { return false }
	if got := m.databaseEndFirst(m.keptByBoth(paths)); len(got["web"]) != 1 {
		t.Fatalf("no new rule on the database's server should hold a same-environment check back: %v", got)
	}
}

func TestClickHouseReachRequiresBothPorts(t *testing.T) {
	link := linkpaths.Link{
		Key: "env_APP/db", AppEnvironment: "env_APP", DatabaseEnvironment: "env_DATA", Readers: []string{"blog"},
		AppServers: []string{"web"}, DatabaseServers: []string{"vps"},
		Port: 8123, NativePort: 9000, Engine: resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE,
	}
	primary := &agentv1.MeshPortPathState{Key: link.Key, Ok: true, Readers: 1, RttMicros: 800}
	m := &Manager{lastPortLinks: []linkpaths.Link{link}, reports: map[string]*agentv1.MeshReport{
		"web": {PortPaths: []*agentv1.MeshPortPathState{primary}},
	}}
	if got := m.LinkReach(); len(got) != 1 || got[0].Checked {
		t.Fatalf("the link was checked before its second port was: %v", got)
	}
	native := &agentv1.MeshPortPathState{Key: link.Key + ":9000", Readers: 1, Problem: agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_REFUSED}
	m.reports["web"].PortPaths = append(m.reports["web"].PortPaths, native)
	if got := m.LinkReach(); len(got) != 1 || !got[0].Checked || got[0].ProblemPort != 9000 || got[0].Problem != v1.LinkReachProblem_LINK_REACH_PROBLEM_REFUSED {
		t.Fatalf("the native port failure was lost: %v", got)
	}
	native.Ok, native.Problem, native.RttMicros = true, agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED, 1000
	if got := m.LinkReach(); len(got) != 1 || !got[0].Checked || got[0].ProblemPort != 0 || got[0].RTTMicros != 1000 {
		t.Fatalf("the recovered link: %v", got)
	}
	primary.Ok, primary.Problem = false, agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_TIMED_OUT
	m.reports["vps"] = &agentv1.MeshReport{PortPaths: []*agentv1.MeshPortPathState{
		{Key: link.Key, Problem: agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_ADDRESS_TAKEN},
		{Key: native.Key, Problem: agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_ADDRESS_TAKEN},
	}}
	if got := m.LinkReach(); len(got) != 1 || !got[0].Checked || got[0].Problem != v1.LinkReachProblem_LINK_REACH_PROBLEM_ADDRESS_TAKEN {
		t.Fatalf("the reader's timeout hid the database's address conflict from the alert: %v", got)
	}
}

func TestAStagedCachePathAdvertisesTheDestinationBridge(t *testing.T) {
	m := &Manager{}
	for _, staged := range []bool{true, false} {
		m.SetPortPaths(func(context.Context) ([]linkpaths.Link, []string, error) {
			return []linkpaths.Link{{
				Key: "env_APP/cache", AppEnvironment: "env_APP", Readers: []string{"web"}, AppServers: []string{"app"},
				DatabaseEnvironment: "env_CACHE", DatabaseServers: []string{"destination"}, DatabaseService: "cache",
				Engine: resourcev1.LinkEngine_LINK_ENGINE_REDIS, PrivateName: "cache.dockwell.internal",
				Address: "10.112.16.10", Port: 6379, Staged: staged,
			}}, nil, nil
		}, nil)
		// No live deployment on the destination is visible before cutover.
		s := &snapshot{placed: map[string]map[string]bool{"destination": {"env_CACHE": true}}}
		if err := m.readPortLinks(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if got := s.advertisable("destination")["env_CACHE"]; got != staged {
			t.Fatalf("destination bridge advertised = %t with staged = %t", got, staged)
		}
	}
}

// A database within its readers' environment that an install made new beside an
// app on several servers isn't pinned: its readers on other servers are checked at
// the address its server reports, once it serves, and at a new one if it moves
// (ADR 0134).
func TestAnUnpinnedDatabaseIsCheckedWhereItServes(t *testing.T) {
	link := linkpaths.Link{
		Key: "env_APP/db", Name: "db", AppEnvironment: "env_APP", Readers: []string{"wordpress"}, ReaderIDs: []string{"svc_wp"},
		AppServers: []string{"vps", "web"}, DatabaseEnvironment: "env_APP", DatabaseService: "db", DatabaseServers: []string{"vps"},
		Port: 3306, Engine: resourcev1.LinkEngine_LINK_ENGINE_MARIADB, PrivateName: "db.production.dockwell.internal", Observed: true,
	}
	m := &Manager{}
	m.SetPortPaths(func(context.Context) ([]linkpaths.Link, []string, error) { return []linkpaths.Link{link}, nil, nil }, nil)
	read := func() *snapshot {
		t.Helper()
		s := &snapshot{networks: map[string][]*agentv1.MeshNetwork{"web": {{Scope: "env_APP", Subnet: "10.112.0.0/26"}}}}
		if err := m.collectPortPaths(t.Context(), s, m.readPortLinks(t.Context(), s)); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := read(); len(s.portPaths["web"]) != 0 {
		t.Fatalf("a database that hasn't served yet has a path: %v", s.portPaths)
	}
	m.mu.Lock()
	m.reports = map[string]*agentv1.MeshReport{"vps": {DnsObservations: []*agentv1.MeshDNSObservation{{Scope: "env_APP", Service: "db", Address: "10.112.16.7", Serving: true}}}}
	m.mu.Unlock()
	s := read()
	if p := s.portPaths["web"]; len(p) != 1 || p[0].GetDatabaseAddress() != "10.112.16.7" || p[0].GetPort() != 3306 || len(s.portPaths["vps"]) != 0 {
		t.Fatalf("once it serves: %v", s.portPaths)
	}
	// It stops: its readers are still checked at the address it served at, so
	// they say it isn't running (the review's L5).
	m.mu.Lock()
	m.reports = map[string]*agentv1.MeshReport{"vps": {DnsObservations: []*agentv1.MeshDNSObservation{{Scope: "env_APP", Service: "db"}}}}
	m.mu.Unlock()
	if p := read().portPaths["web"]; len(p) != 1 || p[0].GetDatabaseAddress() != "10.112.16.7" {
		t.Fatalf("once it stops: %v", p)
	}
	// A pinned database keeps its pin, whatever its server reports.
	link.Observed, link.Address = false, "10.112.16.9"
	if p := read().portPaths["web"]; len(p) != 1 || p[0].GetDatabaseAddress() != "10.112.16.9" {
		t.Fatalf("a pinned database: %v", p)
	}
}

// A link fails from when this control plane first saw its check fail, of any kind,
// and starts again only once a check passes: a path that times out, then has no
// path once the echo probes mark its peer down, has failed since the first, and
// an agent's clock set wrong doesn't move it (the review's M1 and L4).
func TestALinkFailsFromItsFirstFailedCheckUntilOnePasses(t *testing.T) {
	link := linkpaths.Link{
		Key: "env_APP/db", Name: "db", AppEnvironment: "env_APP", Readers: []string{"blog"}, ReaderIDs: []string{"svc_blog"}, AppServers: []string{"web"},
		DatabaseEnvironment: "env_DATA", DatabaseService: "shared-db", DatabaseServers: []string{"vps"},
		Address: "10.112.16.10", Port: 5432, Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
	}
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := &Manager{lastPortLinks: []linkpaths.Link{link}, reports: map[string]*agentv1.MeshReport{}}
	check := func(at time.Time, problem agentv1.MeshPortPathProblem, agentSince time.Time) {
		t.Helper()
		st := &agentv1.MeshPortPathState{Key: link.Key, Problem: problem, Ok: problem == agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED, SinceUnix: agentSince.Unix()}
		report := &agentv1.MeshReport{PortPaths: []*agentv1.MeshPortPathState{st}}
		m.mu.Lock()
		m.rememberPortFailures("web", report, at)
		m.reports["web"] = report
		m.mu.Unlock()
	}
	since := func() time.Time {
		t.Helper()
		reach := m.LinkReach()
		if len(reach) != 1 {
			t.Fatalf("reach: %+v", reach)
		}
		return reach[0].Since
	}
	// The agent's clock runs 3 minutes behind.
	check(t0, agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_TIMED_OUT, t0.Add(-3*time.Minute))
	if got := since(); !got.Equal(t0) {
		t.Fatalf("failing since %s, want when the control plane first saw it, %s", got, t0)
	}
	check(t0.Add(90*time.Second), agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_NO_PATH, t0.Add(90*time.Second))
	if got := since(); !got.Equal(t0) {
		t.Fatalf("a failure that changed kind restarted at %s", got)
	}
	// So ingress holds the replica 2 minutes after the first failed check.
	failures := []fleetingress.LinkFailure{{Replica: fleetingress.Replica{Server: "web", Environment: "env_APP", Service: "blog"}, Since: since()}}
	routes := []fleetingress.Route{{Environment: "env_APP", Service: "blog", Replicas: []string{"web", "other"}}}
	if len(fleetingress.HoldsFor(routes, failures, t0.Add(2*time.Minute))) != 1 {
		t.Fatal("not held 2 minutes after the first failed check")
	}
	// A check that passes ends it; the next failure starts again.
	check(t0.Add(150*time.Second), agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED, t0)
	check(t0.Add(160*time.Second), agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_TIMED_OUT, t0.Add(160*time.Second))
	if got := since(); !got.Equal(t0.Add(160 * time.Second)) {
		t.Fatalf("after a pass, failing since %s", got)
	}
	// A path the report no longer carries is forgotten.
	m.mu.Lock()
	m.rememberPortFailures("web", &agentv1.MeshReport{}, t0.Add(170*time.Second))
	left := len(m.failing)
	m.mu.Unlock()
	if left != 0 {
		t.Fatalf("a path gone from the report is still failing: %d", left)
	}
}

// A PostgreSQL link within one environment is checked from a reader's server whose
// agent can, and held, alerted on and shown as any other; from one whose agent
// can't, it says nothing, as slice 1's readers reach it unchecked (the review's M4).
func TestAPostgreSQLLinkWithinAnEnvironmentIsChecked(t *testing.T) {
	link := linkpaths.Link{
		Key: "env_APP/db", Name: "db", AppEnvironment: "env_APP", Readers: []string{"blog"}, ReaderIDs: []string{"svc_blog"},
		AppServers: []string{"old", "vps", "web"}, DatabaseEnvironment: "env_APP", DatabaseService: "db", DatabaseServers: []string{"vps"},
		Port: 5432, Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, PrivateName: "db.production.dockwell.internal", Observed: true,
	}
	m := &Manager{reports: map[string]*agentv1.MeshReport{
		"vps": {DnsObservations: []*agentv1.MeshDNSObservation{{Scope: "env_APP", Service: "db", Address: "10.112.16.7", Serving: true}}},
	}}
	m.SetPortPaths(func(context.Context) ([]linkpaths.Link, []string, error) { return []linkpaths.Link{link}, nil, nil }, nil)
	m.SetSameEnvironmentPortChecks(func(server string) bool { return server != "old" })
	s := &snapshot{networks: map[string][]*agentv1.MeshNetwork{
		"web": {{Scope: "env_APP", Subnet: "10.112.0.0/26"}}, "old": {{Scope: "env_APP", Subnet: "10.112.32.0/26"}},
	}}
	if err := m.collectPortPaths(t.Context(), s, m.readPortLinks(t.Context(), s)); err != nil {
		t.Fatal(err)
	}
	if p := s.portPaths["web"]; len(p) != 1 || p[0].GetDatabaseAddress() != "10.112.16.7" || p[0].GetAppScope() != p[0].GetDatabaseScope() {
		t.Fatalf("web's check: %v", s.portPaths)
	}
	if len(s.portPaths["old"]) != 0 {
		t.Fatalf("an agent that can't check was sent %v", s.portPaths["old"])
	}
	reach := m.LinkReach()
	if len(reach) != 1 || reach[0].AppServer != "web" || reach[0].AgentOutdated {
		t.Fatalf("its reach: %+v", reach)
	}
}

func TestAServerReachesAnotherOnlyByItsOwnEcho(t *testing.T) {
	m := &Manager{streams: map[string]*stream{"web": {}, "vps": {}}, removed: map[string]bool{}}
	echo := func(server, peer string, passed bool) {
		t.Helper()
		row := &agentv1.MeshHandshake{ServerId: peer, ProbePassed: passed}
		if passed {
			row.RttMicros = 900
		}
		m.mu.Lock()
		m.rememberRTT(server, &agentv1.MeshReport{Peers: []*agentv1.MeshHandshake{row}})
		m.mu.Unlock()
	}
	if m.Reaches("web", "vps") {
		t.Fatal("web reaches vps before any echo")
	}
	echo("vps", "web", true)
	if m.Reaches("web", "vps") {
		t.Fatal("web reaches vps by vps's echo of web")
	}
	echo("web", "vps", true)
	if !m.Reaches("web", "vps") {
		t.Fatal("web doesn't reach vps after its echo passed")
	}
	// A report with no echo says nothing; one that fails takes it back.
	m.mu.Lock()
	m.rememberRTT("web", &agentv1.MeshReport{})
	m.mu.Unlock()
	if !m.Reaches("web", "vps") {
		t.Fatal("a report with no echo took web's reach back")
	}
	echo("web", "vps", false)
	if m.Reaches("web", "vps") {
		t.Fatal("web still reaches vps after its echo failed")
	}
	echo("web", "vps", true)
	m.removed["web"] = true
	if m.Reaches("web", "vps") {
		t.Fatal("a removed server reaches vps")
	}
}
