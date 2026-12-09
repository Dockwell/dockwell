// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
)

// Ends that come apart (ADR 0134): a link that holds the need's name, made while
// its app and its database shared a server, gets the database's private name in
// the change that first puts one of its readers on a server the database doesn't
// run on: a scale, a drain, a placement or a recovery, each of which the scheduler
// decides before the change is built. Only Docker's resolver on the database's own
// server knows the need's name; the private name is answered on every server. The
// link's values are written again in the same change, and withUsers then takes in
// each service that reads them, which restarts the app with them. A link that has
// the private name keeps it, wherever its ends go.

// linkApart is why a link takes its database's private name: the reader the
// change puts where its database isn't, and where.
type linkApart struct {
	app, database, name string
	servers             []string
}

// withLinksApart adds, for each service the change places on a server that a
// database it reads through a link doesn't run on, the link and its values with
// the database's private name.
func (e *Engine) withLinksApart(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool) ([]item, error) {
	n := len(items)
	for i := range n {
		it := &items[i]
		svc, ok := it.spec.(*resourcev1.Service)
		if it.ref.Kind != serviceKind || !ok {
			continue
		}
		added := slices.DeleteFunc(slices.Clone(it.servers), func(s string) bool { return slices.Contains(it.placed, s) })
		if len(added) == 0 {
			continue
		}
		rows, err := tx.ListResources(ctx, it.ref.Scope, string(linkKind))
		if err != nil {
			return items, err
		}
		for k := range rows {
			row := &rows[k]
			ref := resource.Ref{Kind: linkKind, Scope: row.Scope, Name: row.Name}
			if row.Spec == nil || named[ref] {
				continue
			}
			l := &resourcev1.Link{}
			if err := proto.Unmarshal(row.Spec, l); err != nil {
				return items, err
			}
			if l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED || l.GetPrivateName() != "" ||
				l.GetReplicaServer() != "" || !readsLink(svc, l) {
				continue
			}
			db := resource.Ref{Kind: serviceKind, Scope: cmp.Or(l.GetMeetsEnvironment(), row.Scope), Name: l.GetService()}
			on, err := e.runsOn(ctx, tx, items, db)
			if err != nil {
				return items, err
			}
			apart := slices.DeleteFunc(slices.Clone(added), func(s string) bool { return slices.Contains(on, s) })
			if len(on) == 0 || len(apart) == 0 {
				continue
			}
			ok, err := holdsNeedsName(ctx, tx, row, l, db)
			if err != nil {
				return items, err
			}
			if !ok {
				continue
			}
			edits, _, err := repointLinks(ctx, tx, rows[k:k+1], db, "", "", 0, "", e.decode)
			if err != nil {
				return items, err
			}
			if db.Scope != row.Scope {
				// Across environments, through a port path: the database pinned
				// where it serves, and the link network on its server answering to
				// the private name too.
				more, err := e.acrossApart(ctx, tx, items, it.ref.Name, row, l, db, on, apart, privateNameOf(edits))
				if err != nil {
					return items, err
				}
				edits = append(edits, more...)
			}
			for j := range edits {
				ed := &edits[j]
				if named[ed.Ref] {
					continue
				}
				x, err := e.load(ctx, tx, ed.Ref)
				if err != nil {
					return items, err
				}
				x.spec = ed.Spec
				if x.encoded, err = resource.Encode(x.spec); err != nil {
					return items, err
				}
				if x.servers, err = e.place(ctx, tx, x, nil); err != nil {
					return items, err
				}
				if ed.Ref.Kind == linkKind {
					name := ""
					if next, ok := ed.Spec.(*resourcev1.Link); ok {
						name = next.GetPrivateName()
					}
					x.apart = &linkApart{app: it.ref.Name, database: db.Name, name: name, servers: apart}
				}
				named[ed.Ref] = true
				items = append(items, x)
			}
		}
	}
	return items, nil
}

// runsOn is where a service runs once the change applies: where the change places
// it, or else where it's deployed now.
func (e *Engine) runsOn(ctx context.Context, tx *store.Tx, items []item, ref resource.Ref) ([]string, error) {
	for i := range items {
		if items[i].ref == ref {
			return items[i].servers, nil
		}
	}
	r, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil
	case err != nil || r.Spec == nil:
		return nil, err
	}
	return tx.Placement(ctx, r.ID, r.Revision)
}

// holdsNeedsName says every endpoint a link sets holds its database's service name,
// or the link network's alias for it, as a link made on one server does: what
// takes the private name. A link whose values hold anything else is left as it is.
func holdsNeedsName(ctx context.Context, tx *store.Tx, row *store.Resource, l *resourcev1.Link, db resource.Ref) (bool, error) {
	held := false
	for _, set := range l.GetSets() {
		if p := set.GetPart(); p != resourcev1.LinkPart_LINK_PART_HOST && p != resourcev1.LinkPart_LINK_PART_ADDRESS {
			continue
		}
		r, err := tx.GetResource(ctx, string(variable.VariableKind), row.Scope, set.GetName())
		switch {
		case errors.Is(err, store.ErrNotFound):
			return false, nil
		case err != nil:
			return false, err
		}
		v := &resourcev1.Variable{}
		if err := proto.Unmarshal(r.Spec, v); err != nil {
			return false, err
		}
		host, _ := splitHostPort(v.GetValue())
		if v.GetFrom() != nil || host != db.Name && host != row.Name+"-link" {
			return false, nil
		}
		held = true
	}
	return held, nil
}

// apartNote says why a link takes its database's private name.
func (e *Engine) apartNote(ctx context.Context, it *item) (Note, error) {
	a := it.apart
	names, err := e.serverNames(ctx, a.servers)
	if err != nil {
		return Note{}, err
	}
	where := human.List(namesOf(names, a.servers))
	return Note{
		Reason: "link_apart", Ref: it.ref, Names: []string{a.app, where, a.database, it.ref.Name, a.name},
		Message: fmt.Sprintf("%s runs on %s, where %s doesn't, so its link %s takes %s's private name, %s, and %s restarts with it",
			a.app, where, a.database, it.ref.Name, a.database, a.name, a.app),
	}, nil
}

// privateNameOf is the private name the link among edits takes.
func privateNameOf(edits []Edit) string {
	for i := range edits {
		if l, ok := edits[i].Spec.(*resourcev1.Link); ok {
			return l.GetPrivateName()
		}
	}
	return ""
}

// acrossApart are the edits a link across environments takes as its ends come
// apart, beside its values: the database's pin at the address it serves at now,
// and the link network's alias for it, on its server, as the private name. What
// the private network can't carry is refused, as a person may place an app
// themselves where the scheduler wouldn't.
func (e *Engine) acrossApart(ctx context.Context, tx *store.Tx, items []item, app string, row *store.Resource, l *resourcev1.Link, db resource.Ref, on, apart []string, name string) ([]Edit, error) {
	names, err := e.serverNames(ctx, append(slices.Clone(on), apart...))
	if err != nil {
		return nil, err
	}
	where, dbOn := human.List(namesOf(names, apart)), human.List(namesOf(names, on))
	if l.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL {
		return nil, fault.New(ErrInvalid, "%s on %s couldn't reach %s, a %s in another environment, which only its own server reaches. Keep %s on %s",
			app, where, db.Name, engineName(l.GetEngine()), app, dbOn)
	}
	var out []Edit
	dbItem, err := e.itemOrLoad(ctx, tx, items, db)
	if err != nil {
		return nil, err
	}
	svc, _ := cmp.Or(dbItem.spec, dbItem.current).(*resourcev1.Service)
	if svc.GetApp() != nil && svc.GetApp().GetPostgresPrimaryAddress() == "" {
		address := ""
		if e.meshAddress != nil && len(on) == 1 {
			address = e.meshAddress(on[0], db.Scope, db.Name)
		}
		if address == "" {
			return nil, fault.New(ErrInvalid, "%s hasn't reported where %s serves yet, which the path to it needs. Try again in a minute, or open private network to check %s", dbOn, db.Name, dbOn)
		}
		next := proto.CloneOf(svc)
		next.GetApp().PostgresPrimaryAddress = address
		out = append(out, Edit{Ref: db, Base: dbItem.base, Spec: next})
	}
	net, err := tx.GetResource(ctx, "network", row.Scope, row.Name+"-link")
	switch {
	case errors.Is(err, store.ErrNotFound):
		return out, nil
	case err != nil:
		return nil, err
	}
	msg, err := e.decode(ctx, tx, store.InRevision(net.ID, net.Kind, net.Revision), net.Spec)
	if err != nil {
		return nil, err
	}
	nw, ok := msg.(*resourcev1.Network)
	if !ok {
		return out, nil
	}
	if next, changed := aliasAs(nw, db, name); changed {
		out = append(out, Edit{Ref: resource.Ref{Kind: "network", Scope: row.Scope, Name: net.Name}, Base: net.Revision, Spec: next})
	}
	return out, nil
}

// itemOrLoad is ref's item in the change, or as it stands.
func (e *Engine) itemOrLoad(ctx context.Context, tx *store.Tx, items []item, ref resource.Ref) (item, error) {
	for i := range items {
		if items[i].ref == ref {
			return items[i], nil
		}
	}
	return e.load(ctx, tx, ref)
}

// aliasAs is a link network with db answering to name on it, and whether that
// changed it.
func aliasAs(nw *resourcev1.Network, db resource.Ref, name string) (*resourcev1.Network, bool) {
	next := proto.CloneOf(nw)
	changed := false
	for _, m := range next.GetMembers() {
		if m.GetEnvironment() == db.Scope && m.GetService() == db.Name && m.GetAlias() != name {
			m.Alias, changed = name, true
		}
	}
	return next, changed
}

// portPathKeys are, for each service the change makes or replaces, by server, the
// keys of the port paths it waits for there before it starts (ADR 0134): one for
// each link of its environment that it reads, to a PostgreSQL in another
// environment that runs on one other server, pinned, once the change applies, as
// the control plane derives them (linkpaths).
func (e *Engine) portPathKeys(ctx context.Context, tx *store.Tx, items []item) (map[resource.Ref]map[string][]string, error) {
	var out map[resource.Ref]map[string][]string
	byEnv := map[string]map[string]*resourcev1.Link{}
	for i := range items {
		it := &items[i]
		svc, ok := it.spec.(*resourcev1.Service)
		if it.ref.Kind != serviceKind || !ok || len(it.servers) == 0 {
			continue
		}
		links, read := byEnv[it.ref.Scope]
		if !read {
			var err error
			if links, err = e.linksAfter(ctx, tx, items, it.ref.Scope); err != nil {
				return nil, err
			}
			byEnv[it.ref.Scope] = links
		}
		for _, name := range slices.Sorted(maps.Keys(links)) {
			l := links[name]
			dbEnv := cmp.Or(l.GetMeetsEnvironment(), it.ref.Scope)
			if l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED || l.GetReplicaServer() != "" ||
				dbEnv == it.ref.Scope || l.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL || !readsLink(svc, l) {
				continue
			}
			db := resource.Ref{Kind: serviceKind, Scope: dbEnv, Name: l.GetService()}
			on, err := e.runsOn(ctx, tx, items, db)
			if err != nil {
				return nil, err
			}
			if len(on) != 1 {
				continue
			}
			spec, err := e.specAfter(ctx, tx, items, db)
			if err != nil {
				return nil, err
			}
			if dbSvc, ok := spec.(*resourcev1.Service); !ok || dbSvc.GetApp().GetPostgresPrimaryAddress() == "" {
				continue
			}
			for _, server := range it.servers {
				if server == on[0] {
					continue
				}
				if out == nil {
					out = map[resource.Ref]map[string][]string{}
				}
				if out[it.ref] == nil {
					out[it.ref] = map[string][]string{}
				}
				out[it.ref][server] = append(out[it.ref][server], it.ref.Scope+"/"+name)
			}
		}
	}
	return out, nil
}

// portPathNotes say, for each service that waits for its paths on a server, that
// it starts there once each is held at both ends.
func (e *Engine) portPathNotes(ctx context.Context, paths map[resource.Ref]map[string][]string) ([]Note, error) {
	var out []Note
	for _, ref := range slices.SortedFunc(maps.Keys(paths), func(a, b resource.Ref) int { return cmp.Compare(a.String(), b.String()) }) {
		servers := slices.Sorted(maps.Keys(paths[ref]))
		names, err := e.serverNames(ctx, servers)
		if err != nil {
			return nil, err
		}
		for _, server := range servers {
			var links []string
			for _, key := range paths[ref][server] {
				links = append(links, key[strings.LastIndexByte(key, '/')+1:])
			}
			on := cmp.Or(names[server], server)
			out = append(out, Note{
				Reason: "port_path_wait", Ref: ref, Names: []string{ref.Name, on, human.List(links)},
				Message: fmt.Sprintf("%s starts on %s once the private network holds the path of its link %s at both ends", ref.Name, on, human.List(links)),
			})
		}
	}
	return out, nil
}

// networksPlaced records, for each service that names a network not placed on
// every server it runs on, the networks it joins on each server: those placed
// there, by the change or before it.
func (e *Engine) networksPlaced(ctx context.Context, tx *store.Tx, items []item) error {
	for i := range items {
		it := &items[i]
		if it.ref.Kind != serviceKind {
			continue
		}
		var named []string
		for _, spec := range []proto.Message{it.spec, it.current} {
			if svc, ok := spec.(*resourcev1.Service); ok {
				for _, n := range svc.GetApp().GetNetworks() {
					if !slices.Contains(named, n) {
						named = append(named, n)
					}
				}
			}
		}
		if len(named) == 0 {
			continue
		}
		// Only a network Dockwell places: one it doesn't, such as Docker's own,
		// is joined as named.
		on := map[string][]string{}
		for _, n := range named {
			ref := resource.Ref{Kind: "network", Scope: it.ref.Scope, Name: n}
			if !slices.ContainsFunc(items, func(o item) bool { return o.ref == ref }) {
				if _, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name); errors.Is(err, store.ErrNotFound) {
					continue
				} else if err != nil {
					return err
				}
			}
			servers, err := e.runsOn(ctx, tx, items, ref)
			if err != nil {
				return err
			}
			on[n] = servers
		}
		var by map[string][]string
		for _, server := range slices.Concat(it.servers, it.placed) {
			keep := slices.DeleteFunc(slices.Clone(named), func(n string) bool {
				servers, placed := on[n]
				return placed && !slices.Contains(servers, server)
			})
			if len(keep) == len(named) {
				continue
			}
			if by == nil {
				by = map[string][]string{}
			}
			by[server] = keep
		}
		it.networksOn = by
	}
	return nil
}

// linkNetwork says a network takes in a service of another environment than
// scope's: a link's, which stays on that service's server.
func linkNetwork(spec proto.Message, scope string) bool {
	nw, ok := spec.(*resourcev1.Network)
	return ok && slices.ContainsFunc(nw.GetMembers(), func(m *resourcev1.NetworkMember) bool {
		return m.GetEnvironment() != "" && m.GetEnvironment() != scope
	})
}
