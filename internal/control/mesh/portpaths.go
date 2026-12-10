// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/linkpaths"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/store"
)

// Port paths (ADR 0134): each link whose database runs on another server than
// its app, in another environment, is the database's one port open to the link's
// readers, derived here from links and placements on each distribution, as
// fleet ingress's paths are from routes. Each agent keeps its paths with its
// policy, so they hold while the control plane is away.

// PortLinks reads the links across environments, and names by key each that
// couldn't be read.
type PortLinks func(ctx context.Context) (links []linkpaths.Link, unreadable []string, err error)

// PortSupport says whether a server's agent keeps port paths (Hello.port_paths).
type PortSupport func(server string) bool

// SetPortPaths has every server's policy carry the port paths of links across
// servers that links reads, where supports says both agents keep them. Wake
// sends them.
func (m *Manager) SetPortPaths(links PortLinks, supports PortSupport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.portLinks, m.portSupport = links, supports
}

// SetSameEnvironmentPortChecks supplies the reader agent's probe capability.
func (m *Manager) SetSameEnvironmentPortChecks(supports PortSupport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sameEnvironmentPortChecks = supports
}

// readPortLinks reads the links across environments for this distribution, and
// where their readers are placed.
func (m *Manager) readPortLinks(ctx context.Context, s *snapshot) error {
	m.mu.Lock()
	read := m.portLinks
	m.mu.Unlock()
	if read == nil {
		return nil
	}
	links, unreadable, err := read(ctx)
	if err != nil {
		return err
	}
	// A database within its readers' environment that isn't pinned, as one an
	// install made new beside an app on several servers, is checked at the address
	// its server reports, once it serves (ADR 0134).
	// One that stops keeps the address it served at, while it's placed, so its
	// readers' checks say it isn't running rather than stop (the review's L5).
	for i := range links {
		l := &links[i]
		if !l.Observed || l.Address != "" || len(l.DatabaseServers) != 1 {
			continue
		}
		seen := m.Observed(l.DatabaseServers[0], l.DatabaseEnvironment, l.DatabaseService)
		m.mu.Lock()
		if seen.GetServing() && seen.GetAddress() != "" {
			if m.served == nil {
				m.served = map[string]string{}
			}
			m.served[l.Key] = seen.GetAddress()
		}
		l.Address = m.served[l.Key]
		m.mu.Unlock()
	}
	// A link that can't be read opens no path, but keeps its reach row, from when
	// it last read, so its card row and its alert say why its path closed (the
	// re-check's R6): from this control plane's last read, or, after a restart,
	// from the store (the third check's C5).
	var kept map[string]linkpaths.Link
	if len(unreadable) > 0 {
		kept = m.keptPortLinks(ctx)
	}
	m.mu.Lock()
	for _, key := range unreadable {
		last, ok := kept[key]
		if i := slices.IndexFunc(m.lastPortLinks, func(l linkpaths.Link) bool { return l.Key == key }); i >= 0 {
			last, ok = m.lastPortLinks[i], true
		}
		if ok {
			last.Unreadable = true
			links = append(links, last)
		}
	}
	m.mu.Unlock()
	s.portLinks, s.pathScopes = links, map[string]map[string]bool{}
	for i := range links {
		l := &links[i]
		if !l.Carried() {
			continue
		}
		if l.Staged {
			db := l.DatabaseServers[0]
			if s.pathScopes[db] == nil {
				s.pathScopes[db] = map[string]bool{}
			}
			s.pathScopes[db][l.DatabaseEnvironment] = true
		}
		for _, server := range l.AppServers {
			if s.pathScopes[server] == nil {
				s.pathScopes[server] = map[string]bool{}
			}
			s.pathScopes[server][l.AppEnvironment] = true
		}
	}
	return nil
}

// advertisable are the environments whose bridges a server may advertise: those
// with a live deployment there (ADR 0117), and the app end of a port path being
// deployed there, whose service makes its bridge and waits for its path before
// it starts (ADR 0134).
func (s snapshot) advertisable(server string) map[string]bool {
	if len(s.pathScopes[server]) == 0 {
		return s.scopes[server]
	}
	out := maps.Clone(s.scopes[server])
	if out == nil {
		out = map[string]bool{}
	}
	for env := range s.pathScopes[server] {
		if s.placed[server][env] {
			out[env] = true
		}
	}
	return out
}

// collectPortPaths derives each server's port paths for this distribution, from
// the links readPortLinks read, or says why they couldn't be read.
func (m *Manager) collectPortPaths(ctx context.Context, s *snapshot, readErr error) error {
	if readErr != nil {
		return readErr
	}
	m.mu.Lock()
	read := m.portLinks
	m.mu.Unlock()
	if read == nil {
		return nil
	}
	links := s.portLinks
	s.portPaths = m.databaseEndFirst(m.keptByBoth(linkpaths.Paths(links, s.networks)))
	m.mu.Lock()
	m.lastPortLinks = links
	m.mu.Unlock()
	m.keepPortLinks(ctx, links)
	return nil
}

// portLinksSetting keeps the links last read, without their values: names,
// servers and port, which a link's reach row needs after a restart (C5).
const portLinksSetting = "mesh.port_links"

// keepPortLinks writes the links read to the store, when they changed.
func (m *Manager) keepPortLinks(ctx context.Context, links []linkpaths.Link) {
	if m.db == nil {
		return
	}
	raw, err := json.Marshal(links)
	if err != nil {
		return
	}
	sum := sha256.Sum256(raw)
	m.mu.Lock()
	same := sum == m.keptSum
	m.mu.Unlock()
	if same {
		return
	}
	if err := m.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, portLinksSetting, raw) }); err != nil {
		if m.log != nil {
			m.log.WarnContext(ctx, "can't keep the links across servers for a restart; a link that can't be read then has no row until it reads again", "error", err)
		}
		return
	}
	m.mu.Lock()
	m.keptSum = sum
	m.mu.Unlock()
}

// keptPortLinks are the links the store kept, by key, read once after a start.
func (m *Manager) keptPortLinks(ctx context.Context) map[string]linkpaths.Link {
	m.mu.Lock()
	read, kept := m.keptRead, m.keptLinks
	m.mu.Unlock()
	if read || m.db == nil {
		return kept
	}
	var links []linkpaths.Link
	_ = m.db.View(ctx, func(tx *store.Tx) error {
		raw, err := tx.GetSetting(ctx, portLinksSetting)
		if err == nil {
			_ = json.Unmarshal(raw, &links)
		}
		return nil
	})
	kept = make(map[string]linkpaths.Link, len(links))
	for i := range links {
		kept[links[i].Key] = links[i]
	}
	m.mu.Lock()
	m.keptRead, m.keptLinks = true, kept
	m.mu.Unlock()
	return kept
}

// keptByBoth are the paths whose two agents keep port paths: one an agent can't
// keep goes to neither end (the review's H4).
func (m *Manager) keptByBoth(paths map[string][]*agentv1.MeshPortPath) map[string][]*agentv1.MeshPortPath {
	m.mu.Lock()
	supports, checks := m.portSupport, m.sameEnvironmentPortChecks
	m.mu.Unlock()
	out := map[string][]*agentv1.MeshPortPath{}
	for server, list := range paths {
		for _, p := range list {
			if !sameEnvironmentCheck(p) && supports != nil && (!supports(p.GetAppServer()) || !supports(p.GetDatabaseServer())) {
				continue
			}
			if sameEnvironmentCheck(p) && checks != nil && !checks(p.GetAppServer()) {
				continue
			}
			out[server] = append(out[server], p)
		}
	}
	return out
}

func sameEnvironmentCheck(p *agentv1.MeshPortPath) bool {
	return p.GetAppScope() != "" && p.GetAppScope() == p.GetDatabaseScope()
}

// databaseEndFirst holds each path back from its app's server until the
// database's agent reports a policy that holds it, so a path the app's server
// holds is held at both ends, and a service there that waits for it starts only
// then (ADR 0134). A path the app's server was sent already stays, as the
// database's server going away mustn't close it.
func (m *Manager) databaseEndFirst(paths map[string][]*agentv1.MeshPortPath) map[string][]*agentv1.MeshPortPath {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The same path, whole: a new pin or app subnet is another path, which the
	// database's end holds first (the review's L3).
	holds := func(d *agentv1.MeshDesired, p *agentv1.MeshPortPath) bool {
		return slices.ContainsFunc(d.GetPortPaths(), func(q *agentv1.MeshPortPath) bool { return proto.Equal(q, p) })
	}
	// What the app's agent reports holding counts too, as after the control
	// plane restarts, before the database's agent is heard (the review's M1).
	reported := func(server string, p *agentv1.MeshPortPath) bool {
		return slices.ContainsFunc(m.reports[server].GetPortPaths(), func(st *agentv1.MeshPortPathState) bool { return st.GetKey() == p.GetKey() })
	}
	out := map[string][]*agentv1.MeshPortPath{}
	for server, list := range paths {
		for _, p := range list {
			if p.GetAppServer() == server && !sameEnvironmentCheck(p) {
				db, app := m.streams[p.GetDatabaseServer()], m.streams[server]
				fresh := app == nil || app.last == nil
				held := db != nil && holds(db.applied, p) || app != nil && (holds(app.last, p) || holds(app.applied, p)) || fresh && reported(server, p)
				if !held {
					continue
				}
			}
			out[server] = append(out[server], p)
		}
	}
	return out
}

// rememberRTT keeps the round trip of each peer's last echo that came back, as a
// report that samples no echoes says nothing of them. Under mu.
func (m *Manager) rememberRTT(server string, report *agentv1.MeshReport) {
	if len(report.GetPeers()) == 0 {
		return
	}
	if m.rtts == nil {
		m.rtts = map[string]map[string]uint32{}
	}
	if m.rtts[server] == nil {
		m.rtts[server] = map[string]uint32{}
	}
	for _, p := range report.GetPeers() {
		if p.GetRttMicros() > 0 {
			m.rtts[server][p.GetServerId()] = p.GetRttMicros()
		} else if !p.GetProbePassed() {
			delete(m.rtts[server], p.GetServerId())
		}
	}
}

// rememberPortFailures keeps when this control plane first saw each of a server's
// port path checks fail, of any kind, and lets it go once one passes or the path
// is gone. A link's failure is measured by it, not by the agent's own since, which
// restarts when the kind of failure changes and runs on the agent's clock, so a
// path that fails on and off, or a clock set wrong, still counts its 2 minutes as
// the control plane sees them (ADR 0134). Under mu.
func (m *Manager) rememberPortFailures(server string, report *agentv1.MeshReport, now time.Time) {
	seen := map[string]bool{}
	for _, st := range report.GetPortPaths() {
		k := failKey(server, st.GetKey())
		seen[k] = true
		switch {
		case st.GetProblem() != agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED:
			if _, ok := m.failing[k]; !ok {
				if m.failing == nil {
					m.failing = map[string]time.Time{}
				}
				m.failing[k] = now
			}
		case st.GetOk():
			delete(m.failing, k)
		}
	}
	prefix := server + "\x00"
	for k := range m.failing {
		if strings.HasPrefix(k, prefix) && !seen[k] {
			delete(m.failing, k)
		}
	}
}

func failKey(server, key string) string { return server + "\x00" + key }

// failingSince is when a server's check of a path began to fail, as this control
// plane first saw it, or the agent's own since where it hasn't seen it yet.
func (m *Manager) failingSince(server string, state *agentv1.MeshPortPathState) time.Time {
	if at, ok := m.failing[failKey(server, state.GetKey())]; ok {
		return at
	}
	return time.Unix(state.GetSinceUnix(), 0)
}

// RTT is the round trip between two servers' agents, as the first last measured
// it, in microseconds, and false before one is.
func (m *Manager) RTT(from, to string) (uint32, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rtt, ok := m.rtts[from][to]
	if !ok {
		rtt, ok = m.rtts[to][from]
	}
	return rtt, ok
}

// Reaches says whether from's agent, while it's connected, last found to
// answering through the private network, by its own echo of it. Only from's
// own echo counts, as a path can fail one way. Fleet ingress counts a replica
// held for its link as a drain's alternate at an ingress only where this says
// the ingress's server reaches it (ADR 0134).
func (m *Manager) Reaches(from, to string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.streams[from] == nil || m.removed[from] {
		return false
	}
	_, ok := m.rtts[from][to]
	return ok
}

// Reach is how one of a link's app servers reaches its database now.
type Reach struct {
	Link                   linkpaths.Link
	AppServer, DBServer    string
	RTTMicros, ProblemPort uint32
	Problem                v1.LinkReachProblem
	Since                  time.Time
	Readers                uint32
	Checked, AgentOutdated bool
}

// LinkReach is how each app server of each link across servers reaches its
// database, as both agents last reported: the app's end's check, and the
// database's end's binding, which says first why the path admits nothing.
func (m *Manager) LinkReach() []Reach {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Reach
	for k := range m.lastPortLinks {
		l := &m.lastPortLinks[k]
		if !l.Across() {
			continue
		}
		db := l.DatabaseServers[0]
		for _, server := range l.AppServers {
			if server == db || quietPostgres(l, m.sameEnvironmentPortChecks, server) {
				continue
			}
			r := m.linkPortReach(*l, server, 0)
			out = append(out, r)
		}
	}
	return out
}

// linkPortReach combines the checks so a link is healthy only when all of its
// ports work. A card row can ask about one port. The failing port is kept
// for the linked app's row and alert. The caller holds m.mu.
func (m *Manager) linkPortReach(l linkpaths.Link, server string, only uint32) Reach {
	db := l.DatabaseServers[0]
	r := Reach{Link: l, AppServer: server, DBServer: db}
	if l.Unreadable {
		r.Problem, r.Checked = v1.LinkReachProblem_LINK_REACH_PROBLEM_UNREADABLE, true
		return r
	}
	if !l.SameEnvironment() && m.portSupport != nil && (!m.portSupport(server) || !m.portSupport(db)) ||
		l.SameEnvironment() && m.sameEnvironmentPortChecks != nil && !m.sameEnvironmentPortChecks(server) {
		r.Problem, r.AgentOutdated = v1.LinkReachProblem_LINK_REACH_PROBLEM_AGENT_OUTDATED, true
		return r
	}
	ports := l.Ports()
	r.Checked = true
	for i, key := range database.LinkPathKeys(l.Key, ports) {
		if only != 0 && ports[i] != only {
			continue
		}
		state := portState(m.reports[server], key)
		var since time.Time
		if state.GetProblem() != agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED {
			since = m.failingSince(server, state)
		}
		if !l.SameEnvironment() {
			if bound := portState(m.reports[db], key); !bound.GetOk() && bound.GetProblem() != agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED {
				// The database's end says first why, and the link has failed since either
				// end first said it did.
				if at := m.failingSince(db, bound); since.IsZero() || at.Before(since) {
					since = at
				}
				state = bound
			}
		}
		r.Readers = max(r.Readers, state.GetReaders())
		switch {
		case state.GetProblem() != agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED:
			r.Problem = v1.LinkReachProblem(state.GetProblem())
			r.ProblemPort, r.Checked, r.RTTMicros = ports[i], true, 0
			r.Since = since
			return r
		case state.GetOk():
			r.RTTMicros = max(r.RTTMicros, state.GetRttMicros())
		default:
			r.Checked = false
		}
	}
	return r
}

// quietPostgres says a PostgreSQL link within one environment is read from a
// server whose agent can't check it: it reaches its database by the private name
// as slice 1's readers do, unchecked, rather than say its agent is out of date
// (the review's M4).
func quietPostgres(l *linkpaths.Link, checks PortSupport, server string) bool {
	return l.SameEnvironment() && l.Engine == resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL && checks != nil && !checks(server)
}

func portState(report *agentv1.MeshReport, key string) *agentv1.MeshPortPathState {
	for _, s := range report.GetPortPaths() {
		if s.GetKey() == key {
			return s
		}
	}
	return nil
}

// portPathStatus lists the port paths a server is an end of, for the private
// network card: which app, in which environment, on which server, reaches which
// database on which port, with its readers' state.
func (m *Manager) portPathStatus(s *snapshot, server string) []*v1.ServerMeshPortPath {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*v1.ServerMeshPortPath
	for k := range s.portLinks {
		l := &s.portLinks[k]
		if l.SameEnvironment() || !l.Carried() && (!l.Unreadable || !l.Across()) {
			continue
		}
		db := l.DatabaseServers[0]
		for _, app := range l.AppServers {
			if app == db || server != app && server != db {
				continue
			}
			appName, dbName := s.names[l.AppEnvironment], s.names[l.DatabaseEnvironment]
			for _, port := range l.Ports() {
				row := &v1.ServerMeshPortPath{
					App: firstOr(l.Readers), AppProject: appName.project, AppEnvironment: appName.environment,
					AppServerId: app, AppServer: s.server(app).GetName(),
					Database: l.DatabaseService, DatabaseProject: dbName.project, DatabaseEnvironment: dbName.environment,
					DatabaseServerId: db, DatabaseServer: s.server(db).GetName(), Port: port, Link: l.Name,
					AppId: firstOr(l.ReaderIDs), DatabaseId: l.DatabaseID, Engine: v1.DatabaseEngine(l.Engine),
				}
				r := m.linkPortReach(*l, app, port)
				row.Readers, row.RttMicros, row.Problem = r.Readers, r.RTTMicros, r.Problem
				out = append(out, row)
			}
		}
	}
	return out
}

func firstOr(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// linkReachRow is a Reach as the API says it.
func linkReachRow(r *Reach, name func(string) string) *v1.LinkReach {
	row := &v1.LinkReach{
		ServerId: r.AppServer, Server: name(r.AppServer), DatabaseServerId: r.DBServer, DatabaseServer: name(r.DBServer),
		RttMicros: r.RTTMicros, Problem: r.Problem, ProblemPort: r.ProblemPort,
		Engine: v1.DatabaseEngine(r.Link.Engine), Ports: r.Link.Ports(),
	}
	if !r.Since.IsZero() {
		row.Since = timestamppb.New(r.Since)
	}
	return row
}

// ReachByLink is how each app server of each link across servers reaches its
// database, by the link's key, each server by name too.
func (m *Manager) ReachByLink() map[string][]*v1.LinkReach {
	names := map[string]string{}
	for _, srv := range m.fleet.List() {
		names[srv.GetId()] = srv.GetName()
	}
	name := func(id string) string { return names[id] }
	out := map[string][]*v1.LinkReach{}
	all := m.LinkReach()
	for i := range all {
		out[all[i].Link.Key] = append(out[all[i].Link.Key], linkReachRow(&all[i], name))
	}
	for _, rows := range out {
		slices.SortFunc(rows, func(a, b *v1.LinkReach) int { return strings.Compare(a.GetServer(), b.GetServer()) })
	}
	return out
}

// heldPortPaths are the paths each server holds now, for a distribution that
// couldn't read the links: they stay as they were rather than close.
func (m *Manager) heldPortPaths() map[string][]*agentv1.MeshPortPath {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string][]*agentv1.MeshPortPath{}
	for id, stream := range m.streams {
		if stream.last != nil {
			out[id] = stream.last.GetPortPaths()
		}
	}
	return out
}

// Observed is what a server's agent last said of a service's container on its
// environment's bridge: its address there, whether it serves, and whether it was
// deployed before the private network, or nil where it said nothing of it.
func (m *Manager) Observed(server, env, service string) *agentv1.MeshDNSObservation {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.dnsLast[server]
	if rows == nil {
		rows = m.reports[server].GetDnsObservations()
	}
	for _, row := range rows {
		if row.GetScope() == env && row.GetService() == service {
			return row
		}
	}
	return nil
}

// Failures are, for fleet ingress, the replicas whose links to a database on
// another server fail the check their server's agent last made (ADR 0134): each
// reader of a failing link on that server. Only what a check measured counts: an
// agent too old to keep the path, or a link Dockwell can't read, says nothing of
// the link itself. Where the database itself doesn't serve, isn't running or
// refuses its port, every reader can't reach it: the one on its own server, which
// reaches it on the link network with no check of its own, and any whose check
// hasn't run since. So ingress keeps every replica rather than send them all its
// requests.
func Failures(all []Reach) []fleetingress.LinkFailure {
	var out []fleetingress.LinkFailure
	add := func(r *Reach, server string) {
		for _, reader := range r.Link.Readers {
			f := fleetingress.LinkFailure{
				Replica: fleetingress.Replica{Server: server, Environment: r.Link.AppEnvironment, Service: reader},
				Link:    r.Link.Name, Database: r.Link.DatabaseService, DatabaseID: r.Link.DatabaseID, DatabaseServer: r.DBServer,
				Problem: r.Problem, Port: cmp.Or(r.ProblemPort, r.Link.Port), Since: r.Since,
			}
			if i := slices.IndexFunc(out, func(o fleetingress.LinkFailure) bool { return o.Replica == f.Replica && o.Link == f.Link }); i >= 0 {
				if f.Since.Before(out[i].Since) {
					out[i] = f
				}
				continue
			}
			out = append(out, f)
		}
	}
	for i := range all {
		r := &all[i]
		if !measured(r.Problem) || r.Since.IsZero() {
			continue
		}
		add(r, r.AppServer)
		// The database's own problem fails every reader, wherever it runs, those
		// whose checks haven't run since or can't run among them (the review's L2).
		if databaseDown(r.Problem) {
			for _, server := range r.Link.AppServers {
				add(r, server)
			}
		}
	}
	return out
}

// measured says a link's problem is what its check found.
func measured(p v1.LinkReachProblem) bool {
	switch p {
	case v1.LinkReachProblem_LINK_REACH_PROBLEM_NOT_ANSWERED, v1.LinkReachProblem_LINK_REACH_PROBLEM_NO_PATH,
		v1.LinkReachProblem_LINK_REACH_PROBLEM_REFUSED, v1.LinkReachProblem_LINK_REACH_PROBLEM_TIMED_OUT,
		v1.LinkReachProblem_LINK_REACH_PROBLEM_ADDRESS_TAKEN:
		return true
	default:
		return false
	}
}

// databaseDown says a link's problem is the database's own, which a reader on any
// server meets.
func databaseDown(p v1.LinkReachProblem) bool {
	return p == v1.LinkReachProblem_LINK_REACH_PROBLEM_NOT_ANSWERED || p == v1.LinkReachProblem_LINK_REACH_PROBLEM_REFUSED
}

// ReachOf is LinkReach for links and reports read outside the control plane's own
// streams, each report as first seen at seen: what a test that runs real agents
// reads of them, through the same rules (ADR 0134).
func ReachOf(links []linkpaths.Link, reports map[string]*agentv1.MeshReport, seen map[string]time.Time) []Reach {
	m := &Manager{lastPortLinks: links, reports: reports}
	for server, report := range reports {
		m.rememberPortFailures(server, report, seen[server])
	}
	return m.LinkReach()
}
