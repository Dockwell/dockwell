// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/fault"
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
	return nil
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
		if !e.drainHistory.permits(drainInterval{old.GetEnvironment(), old.GetEnvironmentRevision()}, now.GetEnvironmentRevision(), func(n int) (bool, error) {
			env, err := tx.GetRevision(ctx, old.GetEnvironment(), n)
			if err != nil {
				return false, err
			}
			return env.Spec != nil && scope.ProtectedSpec(env.Name, env.Spec) == old.GetProtected(), nil
		}) {
			return false
		}
		if !e.drainHistory.permits(drainInterval{old.GetService(), old.GetServiceRevision()}, now.GetServiceRevision(), func(n int) (bool, error) {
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
		return nil, 0, fault.New(ErrInvalid, "choose a dedicated Loki or OTLP connection")
	}
	return c, int64(it.base), nil
}

// Take the authorization identity only from committed state, never the
// proposal. An unrelated edit must not reset another service's progress.
func stampDrainApprovals(previous, next *r.DrainSpec, revision int64) {
	old := make(map[string]*r.DrainAllow, len(previous.GetAllow()))
	if !previous.GetPaused() {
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
	stampDrainApprovals(previous, d, int64(it.base)+1)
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
	counts := map[string]int{}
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
		for _, server := range drainServers(d) {
			if !d.GetPaused() {
				counts[server]++
			}
			if !drain.Admits(counts[server]) {
				srv, err := tx.GetServer(ctx, server)
				if err != nil {
					return err
				}
				return fault.New(ErrInvalid, "%s has room for 2 drains. Remove one, or narrow this drain's servers", srv.Name)
			}
		}
	}
	return nil
}

func drainServers(d *r.DrainSpec) []string {
	var ids []string
	for _, a := range d.GetAllow() {
		ids = append(ids, a.GetServers()...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (e *Engine) exportProtection(ctx context.Context, tx *store.Tx, it *item) (protected, private bool, err error) {
	var specs []*r.DrainSpec
	switch it.ref.Kind {
	case "connection":
		rows, err := e.storedDrains(ctx, tx)
		if err != nil {
			return false, false, err
		}
		for _, row := range rows {
			if row.Spec.GetConnection() == it.ref.Name {
				specs = append(specs, row.Spec)
			}
		}
	case "drain":
		for _, m := range []proto.Message{it.current, it.spec} {
			if d, ok := m.(*r.DrainSpec); ok {
				specs = append(specs, d)
			}
		}
	}
	for _, d := range specs {
		private = private || d.GetPrivateDestination()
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

type logChecker interface {
	CheckDrain(context.Context, *r.ConnectionSpec) (*a.DrainCheckResult, error)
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
			continue
		}
		u, _ := url.Parse(connection.DrainURL(c))
		for _, allow := range d.GetAllow() {
			describe(allow, "drain_service", "Sends")
		}
		notes = append(notes, Note{Reason: "drain_limits", Ref: it.ref, Names: []string{u.Host, strconv.FormatUint(uint64(d.GetPace()), 10)}, Message: fmt.Sprintf("Each server holds this key and sends to %s at up to %d bytes/s at %s or above. Use a key that can only send.", u.Host, d.GetPace(), d.GetMinLevel())})
		for _, id := range drainServers(d) {
			agent, online := e.agents.Agent(id)
			check, ok := agent.(logChecker)
			if !ok || !online {
				return nil, fault.New(ErrInvalid, "%s cannot check the log destination. Connect or upgrade its agent", serverName(id))
			}
			result, err := check.CheckDrain(ctx, c)
			if err != nil || !result.GetPassed() {
				return nil, fault.New(ErrInvalid, "%s cannot send to %s. Check the destination and its key", serverName(id), u.Host)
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

// OnLogDrains refreshes grants immediately after the reviewed state commits.
func (e *Engine) OnLogDrains(fn func(context.Context)) { e.exportChanged = fn }

// LogDrainForm resolves only explicit service identities. Checks never accept
// raw server IDs from a caller as authority to send a saved key there.
func (e *Engine) LogDrainForm(ctx context.Context, name string, allow []*r.DrainAllow) (LogDrain, error) {
	row := LogDrain{Spec: &r.DrainSpec{Connection: name, Allow: allow}}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		if len(allow) == 0 {
			return ErrOutOfReach
		}
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		if err := e.resolveDrain(ctx, tx, org.ID, row.Spec); err != nil {
			return err
		}
		row.Scope = row.Spec.GetAllow()[0].GetProject()
		for _, a := range row.Spec.GetAllow() {
			if a.GetProject() != row.Scope {
				row.Scope = org.ID
			}
		}
		c, _, err := e.drainConnection(ctx, tx, name)
		if err != nil || row.Scope == org.ID && c.GetReach() != r.ConnectionReach_CONNECTION_REACH_EVERY || row.Scope != org.ID && !connection.Reaches(c, row.Scope) {
			return ErrOutOfReach
		}
		row.Connection = c
		return nil
	})
	return row, err
}

func drainPlacementChanged(it *item) bool {
	before, _ := it.current.(*r.Service)
	after, _ := it.spec.(*r.Service)
	return after == nil || before.GetPlacement().GetSelector() != after.GetPlacement().GetSelector() || !slices.Equal(it.servers, it.placed)
}

// withDrainKey recognizes only a password or a single OTLP header value.
// A complete edit (in particular one supplying a URL) takes the usual path.
// Invalid partial edits fail normal validation without inheriting any fields.
func withDrainKey(saved, edit *r.ConnectionSpec) *r.ConnectionSpec {
	if password := edit.GetLoki().GetPassword(); password != "" && saved.GetLoki() != nil && proto.Equal(edit, &r.ConnectionSpec{Loki: &r.ConnectionLoki{Password: password}}) {
		next := proto.CloneOf(saved)
		next.Loki.Password = password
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
