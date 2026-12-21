// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// LogDrain is an internal snapshot. Only its projected grant goes to a server.
type LogDrain struct {
	Revision        int64
	ID, Name, Scope string
	Spec            *r.DrainSpec
	Connection      *r.ConnectionSpec
	Held            bool
}

func (e *Engine) storedDrains(ctx context.Context, tx *store.Tx) ([]LogDrain, error) {
	rows, err := tx.ListKind(ctx, "drain")
	if err != nil {
		return nil, err
	}
	var out []LogDrain
	for _, row := range rows {
		m, err := e.decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
		if err != nil {
			return nil, err
		}
		d, ok := m.(*r.DrainSpec)
		if !ok {
			return nil, errors.New("the log drain cannot be decoded")
		}
		out = append(out, LogDrain{Revision: int64(row.Revision), ID: row.ID, Name: row.Name, Scope: row.Scope, Spec: d})
	}
	return out, nil
}

func (e *Engine) resolveDrain(ctx context.Context, tx *store.Tx, scopeID string, d *r.DrainSpec) error {
	var resolved []*r.DrainAllow
	seen := map[string]bool{}
	for _, entry := range d.GetAllow() {
		service, err := tx.GetResourceByID(ctx, entry.GetService())
		if err != nil || service.Kind != "service" || service.Spec == nil || service.Scope != entry.GetEnvironment() || seen[service.ID] {
			return fault.New(ErrInvalid, "choose each service once, in its own environment")
		}
		seen[service.ID] = true
		env, err := tx.GetResourceByID(ctx, service.Scope)
		if err != nil || env.Kind != "environment" || env.Spec == nil || strings.HasPrefix(scopeID, "prj_") && env.Scope != scopeID {
			return ErrOutOfReach
		}
		project, err := tx.GetResourceByID(ctx, env.Scope)
		if err != nil || project.Kind != "project" || project.Spec == nil {
			return ErrOutOfReach
		}
		servers, err := tx.Placement(ctx, service.ID, service.Revision)
		if err != nil {
			return err
		}
		slices.Sort(servers)
		selector, err := e.drainSelector(ctx, tx, service)
		if err != nil {
			return err
		}
		resolved = append(resolved, &r.DrainAllow{ApprovalRevision: entry.GetApprovalRevision(), ServiceRevision: int64(service.Revision), EnvironmentRevision: int64(env.Revision), Selector: selector, Service: service.ID, ServiceName: service.Name, Environment: env.ID, EnvironmentName: env.Name, Project: project.ID, ProjectName: project.Name, Protected: scope.ProtectedSpec(env.Name, env.Spec), Servers: servers})
	}
	d.Allow = resolved
	return e.resolveDrainServers(ctx, tx, d)
}

// resolveDrainServers resolves the servers a drain reads its own sources on
// (ADR 0141 slice 4a): those its label selector matches now; with no selector,
// those it names, or with neither, every server now. Each is an ID, so a server
// that comes to match later isn't read until a plan adds it, and each keeps the
// revision that began its run.
func (e *Engine) resolveDrainServers(ctx context.Context, tx *store.Tx, d *r.DrainSpec) error {
	if !drain.OnServers(d.GetSources()) {
		d.Servers, d.ServerSelector = nil, ""
		return nil
	}
	sel, err := labels.ParseSelector(d.GetServerSelector())
	if err != nil {
		return fault.New(ErrInvalid, "%w", err)
	}
	// A selector of no labels, as blanks are, would read every server.
	if d.GetServerSelector() != "" && len(sel) == 0 {
		return fault.New(ErrInvalid, "the server selector %q names no label, so it would read every server. Choose a label, or every server", d.GetServerSelector())
	}
	all, err := tx.ListServers(ctx)
	if err != nil {
		return err
	}
	hosts, err := e.hostsOf(ctx, tx)
	if err != nil {
		return err
	}
	revisions, err := hostRevisions(ctx, tx)
	if err != nil {
		return err
	}
	approved := map[string]map[string]int64{}
	for _, s := range d.GetServers() {
		approved[s.GetServer()] = s.GetSourceApprovals()
	}
	explicit := d.GetServerSelector() == "" && len(d.GetServers()) > 0
	var out []*r.DrainServer
	for i := range all {
		srv := &all[i]
		_, listed := approved[srv.ID]
		if explicit && !listed || !explicit && !sel.Matches(hosts[srv.ID].GetLabels()) {
			continue
		}
		s := &r.DrainServer{Server: srv.ID, Name: srv.Name, SourceApprovals: maps.Clone(approved[srv.ID])}
		// A selector's servers are pinned to their labels' revision; servers
		// named, every server's included once resolved, aren't by labels.
		if d.GetServerSelector() != "" {
			s.HostRevision = revisions[srv.ID].revision
		}
		out = append(out, s)
	}
	if explicit && len(out) != len(d.GetServers()) {
		return fault.New(ErrInvalid, "choose servers that are in the fleet")
	}
	if len(out) == 0 {
		return fault.New(ErrInvalid, "no server matches %q. Choose a label selector that matches one", d.GetServerSelector())
	}
	d.Servers = out
	return nil
}

// hostRevision is a server's labels' resource and its revision now.
type hostRevision struct {
	id       string
	revision int64
}

// hostRevisions is each server's labels' resource and revision, by server.
func hostRevisions(ctx context.Context, tx *store.Tx) (map[string]hostRevision, error) {
	rows, err := tx.ListKind(ctx, "server.host")
	if err != nil {
		return nil, err
	}
	out := make(map[string]hostRevision, len(rows))
	for i := range rows {
		out[rows[i].Scope] = hostRevision{id: rows[i].ID, revision: int64(rows[i].Revision)}
	}
	return out, nil
}

// serversStillMatch says each server a selector resolved to has matched it in
// every revision of its labels since the plan: one that left, even to come back,
// needs a new plan (ADR 0141 slice 4a).
func (e *Engine) serversStillMatch(ctx context.Context, tx *store.Tx, d *r.DrainSpec) bool {
	if d.GetServerSelector() == "" {
		return true
	}
	sel, err := labels.ParseSelector(d.GetServerSelector())
	if err != nil || len(sel) == 0 {
		return false
	}
	revisions, err := hostRevisions(ctx, tx)
	if err != nil {
		return false
	}
	for _, s := range d.GetServers() {
		now := revisions[s.GetServer()]
		if now.revision < s.GetHostRevision() {
			return false
		}
		if now.id == "" {
			continue
		}
		if !e.drainHistory.permits(drainInterval{now.id, s.GetHostRevision(), "selector " + normalSelector(d.GetServerSelector())}, now.revision, func(n int) (bool, error) {
			host, err := tx.GetRevision(ctx, now.id, n)
			if err != nil || host.Spec == nil {
				return false, err
			}
			m, err := e.decode(ctx, tx, store.InRevision(host.ID, host.Kind, n), host.Spec)
			if err != nil {
				return false, err
			}
			h, ok := m.(*r.ServerHost)
			return ok && sel.Matches(h.GetLabels()), nil
		}) {
			return false
		}
	}
	return true
}

func (e *Engine) drainSelector(ctx context.Context, tx *store.Tx, service store.Resource) (string, error) {
	m, err := e.decode(ctx, tx, store.InRevision(service.ID, service.Kind, service.Revision), service.Spec)
	if err != nil {
		return "", err
	}
	svc, ok := m.(*r.Service)
	if !ok {
		return "", ErrInvalid
	}
	return svc.GetPlacement().GetSelector(), nil
}

// Revisions are immutable. Cache only a verified interval for this exact
// approval, never a decision about the current resource or its placement.
// A failed read grants no authority and can be retried on the next request.
type drainInterval struct {
	resource string
	approved int64
	// want is what each revision is held to, normalized, as two drains may
	// pin the same revision and hold it to different things: a selector, a
	// protection, a placement (ADR 0141 slice 4a, R3).
	want string
}

// normalSelector is a selector as one decision keys it: its terms sorted.
func normalSelector(sel string) string {
	terms := strings.Fields(sel)
	slices.Sort(terms)
	return strings.Join(slices.Compact(terms), " ")
}

type drainProgress struct {
	through int64
	blocked int64
}
type drainHistoryCache struct {
	mu       sync.Mutex
	progress map[drainInterval]drainProgress
}

func (c *drainHistoryCache) permits(key drainInterval, current int64, check func(int) (bool, error)) bool {
	if current <= key.approved+1 {
		return true
	}
	c.mu.Lock()
	p := c.progress[key]
	c.mu.Unlock()
	if p.blocked != 0 && p.blocked < current {
		return false
	}
	if p.through >= current-1 {
		return true
	}
	for n := max(p.through, key.approved) + 1; n < current; n++ {
		ok, err := check(int(n))
		if err != nil {
			return false
		}
		if !ok {
			p.blocked = n
			break
		}
		p.through = n
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.progress == nil || len(c.progress) >= 4096 {
		c.progress = make(map[drainInterval]drainProgress)
	}
	c.progress[key] = p
	return p.blocked == 0 || p.blocked >= current
}

// Check every intervening placement and protection state. Returning to the
// reviewed servers after a move never revives an old authorization.
func (e *Engine) stillAllowed(ctx context.Context, tx *store.Tx, scopeID string, d *r.DrainSpec) bool {
	// A stored spec naming a source this build doesn't know is held.
	if drain.ControlOnly(d.GetSources()) {
		org, err := tx.Organization(ctx)
		return err == nil && scopeID == org.ID && d.GetInstall() && len(d.GetAllow()) == 0 && len(d.GetServers()) == 0 && d.GetServerSelector() == ""
	}
	if slices.Contains(d.GetSources(), drain.SourceUnmanagedLogs) {
		// Even an earlier build's positive approval under the retired name
		// needs a new plan before we can export unmasked logs.
		for _, server := range d.GetServers() {
			if server.GetSourceApprovals()[drain.ApprovalKey(drain.SourceUnmanagedLogs)] <= 0 {
				return false
			}
		}
	}
	if !drain.Known(d.GetSources()) {
		return false
	}
	check := proto.CloneOf(d)
	if e.resolveDrain(ctx, tx, scopeID, check) != nil {
		return false
	}
	for i, old := range d.GetAllow() {
		now := check.GetAllow()[i]
		if old.GetServiceRevision() < 1 || old.GetEnvironmentRevision() < 1 ||
			old.GetServiceRevision() > now.GetServiceRevision() || old.GetEnvironmentRevision() > now.GetEnvironmentRevision() {
			return false
		}
		if !e.drainHistory.permits(drainInterval{old.GetEnvironment(), old.GetEnvironmentRevision(), fmt.Sprintf("protected %t", old.GetProtected())}, now.GetEnvironmentRevision(), func(n int) (bool, error) {
			env, err := tx.GetRevision(ctx, old.GetEnvironment(), n)
			if err != nil {
				return false, err
			}
			return env.Spec != nil && scope.ProtectedSpec(env.Name, env.Spec) == old.GetProtected(), nil
		}) {
			return false
		}
		if !e.drainHistory.permits(drainInterval{old.GetService(), old.GetServiceRevision(), "placement " + normalSelector(old.GetSelector()) + " on " + strings.Join(old.GetServers(), ",")}, now.GetServiceRevision(), func(n int) (bool, error) {
			svc, err := tx.GetRevision(ctx, old.GetService(), n)
			if err != nil || svc.Spec == nil {
				return false, err
			}
			selector, err := e.drainSelector(ctx, tx, svc.Resource)
			if err != nil || selector != old.GetSelector() {
				return false, err
			}
			where, err := tx.Placement(ctx, old.GetService(), n)
			return slices.Equal(where, old.GetServers()), err
		}) {
			return false
		}
		now.ServiceRevision, now.EnvironmentRevision = old.GetServiceRevision(), old.GetEnvironmentRevision()
	}
	// A server that left the selector, or the fleet, holds the drain; one that
	// came to match it waits for a plan to add it, and a new name changes
	// nothing.
	for _, s := range d.GetServers() {
		if !slices.ContainsFunc(check.GetServers(), func(n *r.DrainServer) bool { return n.GetServer() == s.GetServer() }) {
			return false
		}
	}
	if !e.serversStillMatch(ctx, tx, d) {
		return false
	}
	check.Servers = d.GetServers()
	return proto.Equal(d, check)
}

func (e *Engine) drainConnection(ctx context.Context, tx *store.Tx, name string) (*r.ConnectionSpec, int64, error) {
	org, err := tx.Organization(ctx)
	if err != nil {
		return nil, 0, err
	}
	it, err := e.load(ctx, tx, resource.Ref{Kind: "connection", Scope: org.ID, Name: name})
	if err != nil {
		return nil, 0, err
	}
	c, _ := it.current.(*r.ConnectionSpec)
	if connection.DrainURL(c) == "" || c.GetShared() {
		return nil, 0, fault.New(ErrInvalid, "choose a dedicated Loki, OTLP, Datadog, syslog or JSON lines connection")
	}
	return c, int64(it.base), nil
}

// Take the authorization identity only from committed state, never the
// proposal. An unrelated edit must not reset another service's progress.
// Logs newly enabled start a new authorization for every service, as a
// re-added service does, and metrics newly enabled a new run: a server reads
// neither from before, even one that missed the changes between.
func stampDrainApprovals(previous, next *r.DrainSpec, revision int64) {
	running := previous != nil && !previous.GetPaused()
	next.MetricsRevision = revision
	if running && drain.Metrics(previous.GetSources()) && previous.GetMetricsRevision() > 0 {
		next.MetricsRevision = previous.GetMetricsRevision()
	}
	old := make(map[string]*r.DrainAllow, len(previous.GetAllow()))
	if running && drain.Logs(previous.GetSources()) {
		for _, a := range previous.GetAllow() {
			old[a.GetService()] = a
		}
	}
	for _, a := range next.GetAllow() {
		a.ApprovalRevision = revision
		if prior := old[a.GetService()]; prior.GetApprovalRevision() > 0 &&
			prior.GetEnvironment() == a.GetEnvironment() && prior.GetProtected() == a.GetProtected() &&
			prior.GetSelector() == a.GetSelector() && slices.Equal(prior.GetServers(), a.GetServers()) {
			a.ApprovalRevision = prior.GetApprovalRevision()
		}
	}
	// A server's own sources run on from where they were while the server
	// stays, as a service's do; a server added, or sources turned on, start
	// a new run, read from then.
	// Each source on each server has its own run: one that was on, on the
	// same server, keeps it; one turned on, or on a server added, starts one.
	servers := map[string]map[string]int64{}
	if running {
		for _, s := range previous.GetServers() {
			servers[s.GetServer()] = s.GetSourceApprovals()
		}
	}
	on := drain.ServerSources(next.GetSources())
	for _, s := range next.GetServers() {
		approvals := make(map[string]int64, len(on))
		for _, src := range on {
			key := drain.ApprovalKey(src)
			approvals[key] = revision
			if prior := servers[s.GetServer()][key]; prior > 0 && slices.Contains(previous.GetSources(), src) {
				approvals[key] = prior
			}
		}
		s.SourceApprovals = approvals
	}
}

func (e *Engine) prepareDrain(ctx context.Context, tx *store.Tx, it *item, d *r.DrainSpec) error {
	previous, _ := it.current.(*r.DrainSpec)
	d.ReplicaKey = slices.Clone(previous.GetReplicaKey())
	if len(d.ReplicaKey) == 0 {
		d.ReplicaKey = make([]byte, 32)
		if _, err := rand.Read(d.ReplicaKey); err != nil {
			return err
		}
	}
	if err := e.resolveDrain(ctx, tx, it.ref.Scope, d); err != nil {
		return err
	}
	// A drain held since its last plan starts every run afresh: whatever it
	// read before the hold isn't read on from (R3).
	if previous != nil && !e.stillAllowed(ctx, tx, it.ref.Scope, previous) {
		previous = nil
	}
	stampDrainApprovals(previous, d, int64(it.base)+1)
	org, err := tx.Organization(ctx)
	if err != nil {
		return err
	}
	// Only a drain of the organization carries install facts (section 6).
	d.Install = it.ref.Scope == org.ID
	_, revision, err := e.drainConnection(ctx, tx, d.GetConnection())
	d.ConnectionRevision = revision
	return err
}

// LogDrains checks all pinned identities again before any grant is issued.
// Neither a moved service nor a changed connection silently gains a reader.
func (e *Engine) LogDrains(ctx context.Context) (out []LogDrain, err error) {
	err = e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		out, err = e.storedDrains(ctx, tx)
		if err != nil {
			return err
		}
		for i := range out {
			row := &out[i]
			d := row.Spec
			c, rev, err := e.drainConnection(ctx, tx, d.GetConnection())
			if err != nil {
				return err
			}
			row.Connection = c
			row.Held = rev != d.GetConnectionRevision() || !e.stillAllowed(ctx, tx, row.Scope, d)
		}
		return nil
	})
	return out, err
}

func drainRelated(items []item) bool {
	for i := range items {
		switch items[i].ref.Kind {
		case "connection", "drain", "link", "secret":
			return true
		}
	}
	return false
}

func (e *Engine) checkDrains(ctx context.Context, tx *store.Tx, items []item) error {
	if !drainRelated(items) {
		return nil
	}
	rows, err := e.storedDrains(ctx, tx)
	if err != nil {
		return err
	}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != "drain" {
			continue
		}
		rows = slices.DeleteFunc(rows, func(row LogDrain) bool { return row.ID == it.id })
		d, ok := it.spec.(*r.DrainSpec)
		if !ok {
			continue
		}
		check := proto.CloneOf(d)
		if err := e.resolveDrain(ctx, tx, it.ref.Scope, check); err != nil {
			return err
		}
		if !proto.Equal(check, d) {
			return fault.New(ErrStale, "the services, their protection or their servers changed. Review a new plan")
		}
		_, revision, err := e.drainConnection(ctx, tx, d.GetConnection())
		if err != nil {
			return err
		}
		if revision != d.GetConnectionRevision() {
			return fault.New(ErrStale, "the log connection changed. Review a new plan")
		}
		rows = append(rows, LogDrain{ID: it.id, Scope: it.ref.Scope, Name: it.ref.Name, Spec: d})
	}
	if len(rows) == 0 {
		return nil
	}
	links, err := e.allLinks(ctx, tx, items)
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for i := range links {
		used[links[i].GetConnection()] = true
	}
	secrets, err := tx.ListKind(ctx, "secret")
	if err != nil {
		return err
	}
	var values []string
	for _, s := range secrets {
		m, err := e.decode(ctx, tx, store.InRevision(s.ID, s.Kind, s.Revision), s.Spec)
		if err != nil {
			return err
		}
		if sec, ok := m.(*r.Secret); ok {
			values = append(values, sec.GetValue())
		}
	}
	for i := range items {
		if sec, ok := items[i].spec.(*r.Secret); ok {
			values = append(values, sec.GetValue())
		}
		if old, ok := items[i].current.(*r.Link); ok {
			used[old.GetConnection()] = true
		}
	}
	org, err := tx.Organization(ctx)
	if err != nil {
		return err
	}
	for name := range used {
		if name == "" {
			continue
		}
		m, err := e.specAfter(ctx, tx, items, resource.Ref{Scope: org.ID, Kind: "connection", Name: name})
		if err != nil {
			return err
		}
		app, _ := m.(*r.ConnectionSpec)
		values = append(values, app.GetSmtp().GetPassword(), app.GetS3().GetSecretKey())
		for _, field := range app.GetCustom().GetFields() {
			values = append(values, field.GetSecretValue(), string(field.GetFileValue()))
		}
	}
	// What each server would hold (ADR 0141 section 5).
	planned := map[string]bool{}
	for i := range items {
		if items[i].ref.Kind == "drain" {
			planned[items[i].id] = true
		}
	}
	perServer := map[string][]placed{}
	for _, row := range rows {
		d := row.Spec
		name := d.GetConnection()
		m, err := e.specAfter(ctx, tx, items, resource.Ref{Scope: org.ID, Kind: "connection", Name: name})
		if err != nil {
			return err
		}
		c, _ := m.(*r.ConnectionSpec)
		if c == nil || connection.DrainURL(c) == "" {
			return fault.New(ErrInvalid, "log drain %s uses connection %s. Remove it first", row.Name, name)
		}
		if used[name] || c.GetShared() || connection.DrainHeldByApp(c, values) {
			return fault.New(ErrInvalid, "a log destination cannot share a key with an app. Use a dedicated ingest key")
		}
		if row.Scope == org.ID && c.GetReach() != r.ConnectionReach_CONNECTION_REACH_EVERY || row.Scope != org.ID && !connection.Reaches(c, row.Scope) {
			return fault.New(ErrInvalid, "the connection does not reach the log drain's projects")
		}
		if err := drainSends(d, c, row.Scope == org.ID); err != nil {
			return err
		}
		if d.GetPaused() {
			continue
		}
		for _, server := range drainServers(d) {
			var services []string
			for _, allow := range d.GetAllow() {
				if slices.Contains(allow.GetServers(), server) {
					services = append(services, allow.GetService())
				}
			}
			inv := drain.Inventory{}
			if e.drainInventory != nil {
				inv = e.drainInventory(server, services)
			}
			perServer[server] = append(perServer[server], placed{name: row.Name, shape: drain.ShapeOf(d, c), need: drain.NeedOf(inv, d.GetSources()), planned: planned[row.ID]})
		}
	}
	for _, server := range slices.Sorted(maps.Keys(perServer)) {
		list := perServer[server]
		if admitServer("", list) == "" {
			continue
		}
		srv, err := tx.GetServer(ctx, server)
		if err != nil {
			return err
		}
		return fault.New(ErrInvalid, "%s", admitServer(srv.Name, list))
	}
	return nil
}

// placed is a drain as a plan would leave it on one server.
type placed struct {
	name    string
	shape   drain.Shape
	need    drain.Need
	planned bool
}

// admitServer says why a server can't hold its drains, naming it, or ""
// when it can. The drains the plan changes are checked first, so a refusal
// names them.
func admitServer(server string, list []placed) string {
	slices.SortStableFunc(list, func(a, b placed) int { return cmp.Compare(boolRank(b.planned), boolRank(a.planned)) })
	shapes, needs := make([]drain.Shape, len(list)), make([]drain.Need, len(list))
	for i := range list {
		shapes[i], needs[i] = list[i].shape, list[i].need
	}
	misfit, which, room := drain.Admit(shapes, needs)
	switch misfit {
	case drain.Fits:
		return ""
	case drain.TooMany:
		return server + " has room for 2 drains. Remove one, or narrow this drain's servers"
	case drain.NoRoom:
		return server + " has no room for another drain over gRPC beside its log drains. Send over HTTP, or remove a drain"
	case drain.TooManyServices:
		return fmt.Sprintf("%s sends metrics for %d services on %s, and a drain sends them for at most %d. Choose fewer services, or turn off container metrics", list[which].name, list[which].need.Services, server, room)
	case drain.TooManySeries:
	}
	fix := "Turn off container metrics, or choose fewer services"
	if list[which].need.Services == 0 {
		fix = "Turn off server metrics, or narrow this drain's servers"
	}
	return fmt.Sprintf("%s has room for about %d metric series a drain, and %s needs %d. %s", server, room, list[which].name, list[which].need.Entries, fix)
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// drainSends checks what a drain sends against where it sends it and its
// authority (ADR 0141 sections 2 and 6).
func drainSends(d *r.DrainSpec, c *r.ConnectionSpec, install bool) error {
	if slices.ContainsFunc(d.GetSources(), drain.ControlSource) && (!install || !drain.ControlOnly(d.GetSources()) || len(d.GetAllow()) != 0 || len(d.GetServers()) != 0 || d.GetServerSelector() != "") {
		return fault.New(ErrInvalid, "send Activity and the audit log from an install drain without apps or servers")
	}
	if drain.OnServers(d.GetSources()) && !install {
		return fault.New(ErrInvalid, "a server's own logs need install authority. Send them from a drain for every project")
	}
	if !drain.Metrics(d.GetSources()) {
		return nil
	}
	if c.GetLoki() != nil {
		return fault.New(ErrInvalid, "Loki takes logs only. Choose an OTLP, Datadog or JSON lines connection to send metrics")
	}
	if c.GetSyslog() != nil {
		return fault.New(ErrInvalid, "syslog takes logs only. Choose an OTLP, Datadog or JSON lines connection to send metrics")
	}
	if drain.MetricsURL(c) == "" {
		return fault.New(ErrInvalid, "metrics over OTLP HTTP need a URL ending in /v1/logs. Use the logs URL, or gRPC")
	}
	if slices.Contains(d.GetSources(), drain.SourceHostMetrics) && !install {
		return fault.New(ErrInvalid, "server metrics need install authority. Send them from a drain for every project")
	}
	return nil
}

// MayExportControl is shared by plan, apply, undo, connection edits,
// form checks and reads. No caller is never an owner session.
func MayExportControl(ctx context.Context, sources []string) bool {
	caller, ok := place.CallerFrom(ctx)
	role := place.Holds(caller.Grants, place.Install)
	if !ok || !drain.ControlOnly(sources) {
		return false
	}
	if slices.Contains(sources, drain.SourceAudit) {
		return caller.UserID != "" && caller.TokenID == "" && role == store.RoleOwner
	}
	return store.RoleRank(role) >= store.RoleRank(store.RoleAdmin) && (caller.TokenID == "" || caller.TokenExports)
}

// exportSpecs checks the stricter of before and after, including all users
// of a changed connection.
func (e *Engine) exportSpecs(ctx context.Context, tx *store.Tx, it *item) ([]*r.DrainSpec, error) {
	var specs []*r.DrainSpec
	switch it.ref.Kind {
	case "drain":
		for _, m := range []proto.Message{it.current, it.spec} {
			if d, ok := m.(*r.DrainSpec); ok && d != nil {
				specs = append(specs, d)
			}
		}
	case "connection":
		rows, err := e.storedDrains(ctx, tx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Spec.GetConnection() == it.ref.Name {
				specs = append(specs, row.Spec)
			}
		}
	}
	return specs, nil
}

func (e *Engine) exportSends(ctx context.Context, tx *store.Tx, it *item) (logs, metrics, session bool, err error) {
	specs, err := e.exportSpecs(ctx, tx, it)
	if err != nil {
		return false, false, false, err
	}
	for _, d := range specs {
		sources := d.GetSources()
		if slices.ContainsFunc(sources, drain.ControlSource) && !MayExportControl(ctx, sources) {
			return false, false, false, fault.New(ErrNeedsRole, "only an install admin can export Activity. Only the owner signed in with a session can export the audit log")
		}
		logs = logs || drain.Reads(sources)
		metrics = metrics || drain.Metrics(sources)
		session = session || drain.SessionOnly(sources)
	}
	return logs, metrics, session, nil
}

func drainServers(d *r.DrainSpec) []string {
	var ids []string
	for _, a := range d.GetAllow() {
		ids = append(ids, a.GetServers()...)
	}
	for _, s := range d.GetServers() {
		ids = append(ids, s.GetServer())
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (e *Engine) exportProtection(ctx context.Context, tx *store.Tx, it *item) (protected, private bool, err error) {
	specs, err := e.exportSpecs(ctx, tx, it)
	if err != nil {
		return false, false, err
	}
	for _, d := range specs {
		private = private || d.GetPrivateDestination()
		// Dockwell's own logs and the system log are a session's alone, with
		// a passkey, as the journal is (ADR 0141 section 6).
		protected = protected || drain.SessionOnly(d.GetSources())
		for _, entry := range d.GetAllow() {
			env, err := tx.GetResourceByID(ctx, entry.GetEnvironment())
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, false, err
			}
			protected = protected || entry.GetProtected() || env.Spec == nil || scope.ProtectedSpec(env.Name, env.Spec)
		}
	}
	return protected, private, nil
}

// ControlProbe checks a destination inside the control plane.
type ControlProbe func(context.Context, *r.ConnectionSpec) *a.DrainCheckResult

// OnControlProbe supplies the probe used during planning and apply.
func (e *Engine) OnControlProbe(check ControlProbe) { e.controlProbe = check }

type logChecker interface {
	CheckDrain(context.Context, *r.ConnectionSpec, []string) (*a.DrainCheckResult, error)
}

func (e *Engine) drainNotes(ctx context.Context, items []item) ([]Note, error) {
	if !drainRelated(items) {
		return nil, nil
	}
	var notes []Note
	for i := range items {
		it := &items[i]
		if it.ref.Kind == "connection" {
			err := e.db.View(ctx, func(tx *store.Tx) error {
				rows, err := e.storedDrains(ctx, tx)
				if err != nil {
					return err
				}
				for _, row := range rows {
					if row.Spec.GetConnection() == it.ref.Name {
						notes = append(notes, Note{Reason: "drain_hold", Ref: it.ref, Message: "Stops sending " + row.Name + " until you review its new destination"})
					}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			continue
		}
		if it.ref.Kind != "drain" {
			continue
		}
		d, _ := it.spec.(*r.DrainSpec)
		previous, _ := it.current.(*r.DrainSpec)
		var c *r.ConnectionSpec
		if d != nil {
			if err := e.db.View(ctx, func(tx *store.Tx) error {
				var err error
				c, _, err = e.drainConnection(ctx, tx, d.GetConnection())
				return err
			}); err != nil {
				return nil, err
			}
		}
		all := slices.Concat(drainServers(d), drainServers(previous))
		slices.Sort(all)
		names, err := e.serverNames(ctx, slices.Compact(all))
		if err != nil {
			return nil, err
		}
		for id, name := range names {
			if id == name {
				names[id] = ""
			}
		}
		serverName := func(id string) string {
			if names[id] == "" {
				return "a removed server"
			}
			return names[id]
		}
		for _, server := range drainServers(previous) {
			if _, ok := e.agents.Agent(server); !ok {
				notes = append(notes, Note{Reason: "drain_offline", Ref: it.ref, Message: serverName(server) + " is offline. It may send for up to 7 days. Rotate the key to stop it now."})
			}
		}
		// Give the panel the same reviewed names as the CLI. Never ask it
		// to resolve historical IDs against today's potentially different fleet.
		describe := func(allow *r.DrainAllow, reason, action string) {
			facts := []string{allow.GetProjectName(), allow.GetEnvironmentName(), allow.GetServiceName()}
			var shown []string
			for _, id := range allow.GetServers() {
				facts = append(facts, names[id])
				shown = append(shown, serverName(id))
			}
			notes = append(notes, Note{Reason: reason, Ref: it.ref, Names: facts, ServerIDs: allow.GetServers(), Message: fmt.Sprintf("%s %s from %s", action, strings.Join(facts[:3], "/"), strings.Join(shown, ", "))})
		}
		for _, old := range previous.GetAllow() {
			if d.GetPaused() || !slices.ContainsFunc(d.GetAllow(), func(a *r.DrainAllow) bool {
				return a.GetService() == old.GetService() && slices.Equal(a.GetServers(), old.GetServers())
			}) {
				describe(old, "drain_stop", "Stops sending")
			}
		}
		if d == nil || d.GetPaused() {
			notes = append(notes, serverNotes(it.ref, previous, nil, serverName)...)
		}
		if d == nil || d.GetPaused() {
			continue
		}
		// Said before any server is asked to check what it can't send.
		if err := drainSends(d, c, !strings.HasPrefix(it.ref.Scope, "prj_")); err != nil {
			return nil, err
		}
		host, err := drainHost(c)
		if err != nil {
			return nil, err
		}
		if drain.ControlOnly(d.GetSources()) {
			if e.controlProbe == nil {
				return nil, fault.New(ErrInvalid, "the control server cannot check this connection")
			}
			result := e.controlProbe(ctx, c)
			if !result.GetPassed() {
				return nil, fault.New(ErrInvalid, "the control server cannot send to %s. Check the destination and its key", host)
			}
			if result.GetPrivate() && !d.GetPrivateDestination() {
				return nil, fault.New(ErrInvalid, "the destination is private. Request an install admin's approval")
			}
			notes = append(notes, Note{Reason: "drain_events", Ref: it.ref, Names: append([]string{host}, d.GetSources()...), Message: "The control server sends " + strings.Join(d.GetSources(), " and ") + " to " + host})
			notes = append(notes, kindNotes(c, it.ref, 0)...)
			for j := range items {
				other, ok := items[j].spec.(*r.DrainSpec)
				if ok && other.GetConnection() == d.GetConnection() && !drain.ControlOnly(other.GetSources()) {
					notes = append(notes, Note{Reason: "drain_split", Ref: it.ref, Message: "Two drains share this connection, one for the control server and one for the agents."})
					break
				}
			}
			continue
		}
		for _, allow := range d.GetAllow() {
			describe(allow, "drain_service", "Sends")
		}
		notes = append(notes, serverNotes(it.ref, previous, d, serverName)...)
		// What it sends, third, for the panel's words: logs, metrics or both.
		what := "logs"
		switch {
		case drain.Metrics(d.GetSources()) && drain.Reads(d.GetSources()):
			what = "both"
		case drain.Metrics(d.GetSources()):
			what = "metrics"
		}
		notes = append(notes, Note{Reason: "drain_limits", Ref: it.ref, Names: []string{host, strconv.FormatUint(uint64(d.GetPace()), 10), what}, Message: fmt.Sprintf("Each server holds this key and sends to %s at up to %d bytes/s at %s or above. Use a key that can only send.", host, d.GetPace(), d.GetMinLevel())})
		if servers, hosts, apps := e.DrainSeries(d); servers > 0 {
			total := hosts + apps
			message := fmt.Sprintf("About %d series from %d servers: %d for hosts, %d for apps.", about(total), servers, about(hosts), about(apps))
			if servers == 1 {
				message = fmt.Sprintf("About %d series from 1 server: %d for hosts, %d for apps.", about(total), about(hosts), about(apps))
			}
			notes = append(notes, Note{Reason: "drain_series", Ref: it.ref, Names: []string{strconv.Itoa(total), strconv.Itoa(servers), strconv.Itoa(hosts), strconv.Itoa(apps)}, Message: message})
			notes = append(notes, kindNotes(c, it.ref, total)...)
		} else {
			notes = append(notes, kindNotes(c, it.ref, 0)...)
		}
		for _, id := range drainServers(d) {
			agent, online := e.agents.Agent(id)
			check, ok := agent.(logChecker)
			if !ok || !online {
				return nil, fault.New(ErrInvalid, "%s cannot check the log destination. Connect or upgrade its agent", serverName(id))
			}
			result, err := check.CheckDrain(ctx, c, d.GetSources())
			if err != nil || !result.GetPassed() {
				return nil, fault.New(ErrInvalid, "%s cannot send to %s. Check the destination and its key", serverName(id), host)
			}
			if result.GetPrivate() && !d.GetPrivateDestination() {
				return nil, fault.New(ErrInvalid, "the destination is private. Request an install admin's approval")
			}
			if result.GetPrivate() && result.GetCode() != "accepted" {
				notes = append(notes, Note{Reason: "drain_private", Ref: it.ref, Message: "Reachable. Credentials are checked once an admin approves."})
			}
		}
	}
	return notes, nil
}

// sourceWords are a server source's words in a plan's message.
var sourceWords = map[string]string{
	drain.SourceDockwellLogs:  "Dockwell's own logs",
	drain.SourceSystemLog:     "the system log",
	drain.SourceUnmanagedLogs: "logs of containers Dockwell didn't make",
	drain.SourceAccessLogs:    "access logs",
}

// serverNotes say what a drain sends from each server's own sources, and what
// it stops sending (ADR 0141 slice 4a): a note for each source, naming the
// servers it reads, with the source first in Names and the servers' IDs. They say
// too how access logs are sent.
func serverNotes(ref resource.Ref, before, after *r.DrainSpec, name func(string) string) []Note {
	var notes []Note
	ids := func(d *r.DrainSpec) []string {
		var out []string
		for _, s := range d.GetServers() {
			out = append(out, s.GetServer())
		}
		return out
	}
	say := func(reason, verb, src string, servers []string) {
		if len(servers) == 0 {
			return
		}
		names := []string{src}
		shown := make([]string, 0, len(servers))
		for _, id := range servers {
			names = append(names, name(id))
			shown = append(shown, name(id))
		}
		notes = append(notes, Note{Reason: reason, Ref: ref, Names: names, ServerIDs: servers, Message: fmt.Sprintf("%s %s from %s", verb, sourceWords[src], strings.Join(shown, ", "))})
	}
	now := ids(after)
	for _, src := range drain.ServerSources(before.GetSources()) {
		var gone []string
		for _, id := range ids(before) {
			if !slices.Contains(drain.ServerSources(after.GetSources()), src) || !slices.Contains(now, id) {
				gone = append(gone, id)
			}
		}
		say("drain_server_stop", "Stops sending", src, gone)
	}
	if after == nil {
		return notes
	}
	for _, src := range drain.ServerSources(after.GetSources()) {
		say("drain_server", "Sends", src, now)
	}
	if slices.Contains(after.GetSources(), drain.SourceUnmanagedLogs) {
		notes = append(notes, Note{Reason: "drain_unmasked", Ref: ref, Message: "Dockwell doesn't know these containers' secrets, so their lines are sent unmasked."})
	}
	if slices.Contains(after.GetSources(), drain.SourceAccessLogs) {
		addresses, queries := "masked", "off"
		message := "Client addresses are cut to their /24 or /48"
		if after.GetClientAddresses() == drain.AddressesFull {
			addresses, message = "full", "Client addresses are sent whole"
		}
		if after.GetQueryStrings() {
			queries, message = "on", message+", with query strings."
		} else {
			message += ", without query strings."
		}
		notes = append(notes, Note{Reason: "drain_access", Ref: ref, Names: []string{addresses, queries}, Message: message})
	}
	return notes
}

// drainHost is where a drain's connection sends, for the plan's words, or an
// error a person can act on when its address can't be read.
func drainHost(c *r.ConnectionSpec) (string, error) {
	if connection.DrainURL(c) == "" {
		return "", fault.New(ErrInvalid, "choose a dedicated Loki, OTLP, Datadog, syslog or JSON lines connection")
	}
	host, err := drain.EndpointHost(c)
	if err != nil {
		return "", fault.New(ErrInvalid, "the connection's address can't be read. Edit the connection and enter it again")
	}
	return host, nil
}

// kindNotes says what a drain's kind means for the plan beyond the rest:
// Datadog bills each series it sends as a custom metric, counted as Datadog
// counts them, each name and tag set, .max included, as the estimate is;
// syslog has no receipt.
func kindNotes(c *r.ConnectionSpec, ref resource.Ref, series int) []Note {
	switch {
	case c.GetDatadog() != nil && series > 0:
		return []Note{{Reason: "drain_custom_metrics", Ref: ref, Names: []string{strconv.Itoa(series)}, Message: fmt.Sprintf("Datadog bills these as about %d custom metrics.", about(series))}}
	case c.GetSyslog() != nil:
		return []Note{{Reason: "drain_best_effort", Ref: ref, Message: "Syslog has no receipt. Lines in flight when the connection drops can be lost."}}
	}
	return nil
}

// drainInventory reads what a server reports now, for the services a drain
// reads there.
type drainInventory func(server string, services []string) drain.Inventory

// OnDrainInventory says what each server reports now, for the series a
// drain's plan states: its filesystems, disks and interfaces, and the
// replicas of the services it runs.
func (e *Engine) OnDrainInventory(fn func(server string, services []string) drain.Inventory) {
	e.drainInventory = fn
}

// DrainSeries estimates the metric series a drain adds, from each server's
// observed inventory, as its agents build them (ADR 0141 section 7).
func (e *Engine) DrainSeries(d *r.DrainSpec) (servers, hosts, apps int) {
	if !drain.Metrics(d.GetSources()) {
		return 0, 0, 0
	}
	for _, server := range drainServers(d) {
		var services []string
		for _, allow := range d.GetAllow() {
			if slices.Contains(allow.GetServers(), server) {
				services = append(services, allow.GetService())
			}
		}
		inv := drain.Inventory{}
		if e.drainInventory != nil {
			inv = e.drainInventory(server, services)
		}
		host, app := drain.Series(inv, d.GetSources())
		servers, hosts, apps = servers+1, hosts+host, apps+app
	}
	return servers, hosts, apps
}

// about rounds a count for the plan's words, as an estimate is one.
func about(n int) int {
	if n < 100 {
		return n
	}
	return (n + 5) / 10 * 10
}

// OnLogDrains refreshes grants immediately after the reviewed state commits.
func (e *Engine) OnLogDrains(fn func(context.Context)) { e.exportChanged = fn }

// LogDrainForm resolves only explicit service identities. Checks never accept
// raw server IDs from a caller as authority to send a saved key there.
// It holds the form to the plan's rule for what it sends, so a check says no
// more than a plan would: host series only with install authority.
func (e *Engine) LogDrainForm(ctx context.Context, name string, allow []*r.DrainAllow, sources []string, scopeID, selector string, servers []string) (LogDrain, error) {
	row := LogDrain{Spec: &r.DrainSpec{Connection: name, Allow: allow, Sources: sources, ServerSelector: selector}}
	// Servers named, as a saved drain lists them, with no selector.
	if selector == "" {
		for _, id := range servers {
			row.Spec.Servers = append(row.Spec.Servers, &r.DrainServer{Server: id})
		}
	}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		servers := drain.OnServers(sources) || drain.ControlOnly(sources)
		if len(allow) == 0 && !servers {
			return ErrOutOfReach
		}
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		if err := e.resolveDrain(ctx, tx, org.ID, row.Spec); err != nil {
			return err
		}
		// A server's own sources are the install's, as the plan makes them.
		row.Scope = org.ID
		if !servers {
			row.Scope = row.Spec.GetAllow()[0].GetProject()
		}
		for _, a := range row.Spec.GetAllow() {
			if a.GetProject() != row.Scope {
				row.Scope = org.ID
			}
		}
		// A drain of every project lives in the organization, even over one
		// project's services, as the plan makes it.
		switch scopeID {
		case "", row.Scope:
		case org.ID:
			row.Scope = org.ID
		default:
			return ErrOutOfReach
		}
		c, _, err := e.drainConnection(ctx, tx, name)
		if err != nil || row.Scope == org.ID && c.GetReach() != r.ConnectionReach_CONNECTION_REACH_EVERY || row.Scope != org.ID && !connection.Reaches(c, row.Scope) {
			return ErrOutOfReach
		}
		row.Connection = c
		return drainSends(row.Spec, c, row.Scope == org.ID)
	})
	return row, err
}

func drainPlacementChanged(it *item) bool {
	before, _ := it.current.(*r.Service)
	after, _ := it.spec.(*r.Service)
	return after == nil || before.GetPlacement().GetSelector() != after.GetPlacement().GetSelector() || !slices.Equal(it.servers, it.placed)
}

// withDrainKey recognizes only a password, a single OTLP header value, a
// Datadog API key, a syslog token, or a JSON lines header's value or
// signing secret.
// A complete edit (in particular one supplying a URL) takes the usual path.
// Invalid partial edits fail normal validation without inheriting any fields.
func withDrainKey(saved, edit *r.ConnectionSpec) *r.ConnectionSpec {
	if password := edit.GetLoki().GetPassword(); password != "" && saved.GetLoki() != nil && proto.Equal(edit, &r.ConnectionSpec{Loki: &r.ConnectionLoki{Password: password}}) {
		next := proto.CloneOf(saved)
		next.Loki.Password = password
		return next
	}
	if key := edit.GetDatadog().GetApiKey(); key != "" && saved.GetDatadog() != nil && proto.Equal(edit, &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{ApiKey: key}}) {
		next := proto.CloneOf(saved)
		next.Datadog.ApiKey = key
		return next
	}
	if token := edit.GetSyslog().GetToken(); token != "" && saved.GetSyslog().GetTokenElement() != "" && proto.Equal(edit, &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Token: token}}) {
		next := proto.CloneOf(saved)
		next.Syslog.Token = token
		return next
	}
	// JSON lines rotate whichever secret the connection has: the header's
	// value, which needs a saved header, the signing secret, or both.
	if j := edit.GetHttpsJson(); saved.GetHttpsJson() != nil && (j.GetValue() != "" || j.GetSecret() != "") &&
		(j.GetValue() == "" || saved.GetHttpsJson().GetHeader() != "") &&
		proto.Equal(edit, &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Value: j.GetValue(), Secret: j.GetSecret()}}) {
		next := proto.CloneOf(saved)
		if j.GetValue() != "" {
			next.HttpsJson.Value = j.GetValue()
		}
		if j.GetSecret() != "" {
			next.HttpsJson.Secret = j.GetSecret()
		}
		return next
	}
	h := edit.GetOtlp().GetHeaders()
	if len(h) == 1 && h[0].GetValue() != "" && proto.Equal(edit, &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Headers: h}}) {
		for i, old := range saved.GetOtlp().GetHeaders() {
			if strings.EqualFold(old.GetName(), h[0].GetName()) || h[0].GetName() == "" && len(saved.GetOtlp().GetHeaders()) == 1 {
				next := proto.CloneOf(saved)
				next.Otlp.Headers[i].Value = h[0].GetValue()
				return next
			}
		}
	}
	return edit
}
