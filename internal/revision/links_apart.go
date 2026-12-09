// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	neturl "net/url"
	"regexp"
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
// the database's private name. It reads the links and values as the change leaves
// them, so a link the change makes, as an install does, is seen too. A link
// across environments whose values hold something the private name can't stand
// in for is refused: its reader there would reach nothing.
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
		links, err := e.linksAfter(ctx, tx, items, it.ref.Scope)
		if err != nil {
			return items, err
		}
		for _, linkName := range slices.Sorted(maps.Keys(links)) {
			l := links[linkName]
			if l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED || l.GetPrivateName() != "" ||
				l.GetReplicaServer() != "" || !readsLink(svc, l) {
				continue
			}
			db := resource.Ref{Kind: serviceKind, Scope: cmp.Or(l.GetMeetsEnvironment(), it.ref.Scope), Name: l.GetService()}
			on, err := e.runsOn(ctx, tx, items, db)
			if err != nil {
				return items, err
			}
			apart := slices.DeleteFunc(slices.Clone(added), func(s string) bool { return slices.Contains(on, s) })
			if len(on) == 0 || len(apart) == 0 {
				continue
			}
			edits, why, stands, err := e.apartEdits(ctx, tx, items, it.ref.Scope, linkName, l, db)
			if err != nil {
				return items, err
			}
			if why != "" {
				// Within one environment, a value a person set stands where it still
				// works, or where the app already runs away from its database with
				// it: a recovery of a replica there breaks nothing that wasn't (the
				// third check's C6).
				already := slices.ContainsFunc(it.placed, func(s string) bool { return !slices.Contains(on, s) })
				if db.Scope == it.ref.Scope && (stands || already) {
					continue
				}
				names, err := e.serverNames(ctx, append(slices.Clone(on), apart...))
				if err != nil {
					return items, err
				}
				return items, fault.New(ErrInvalid, "%s on %s couldn't reach %s: its link %s %s, which only %s answers. Keep %s on %s, or connect it again from its page",
					it.ref.Name, human.List(namesOf(names, apart)), db.Name, linkName, why, human.List(namesOf(names, on)), it.ref.Name, human.List(namesOf(names, on)))
			}
			if db.Scope != it.ref.Scope {
				// Across environments, through a port path: the database pinned
				// where it serves, and the link network on its server answering to
				// the private name too.
				more, err := e.acrossApart(ctx, tx, items, it.ref.Name, it.ref.Scope, linkName, l, db, on, apart, privateNameOf(edits))
				if err != nil {
					return items, err
				}
				edits = append(edits, more...)
			}
			if items, err = e.withEdits(ctx, tx, items, named, edits, func(x *item) {
				if x.ref.Kind == linkKind {
					x.apart = &linkApart{app: it.ref.Name, database: db.Name, name: privateNameOf(edits), servers: apart}
				}
			}); err != nil {
				return items, err
			}
			it = &items[i]
		}
	}
	return items, nil
}

// withEdits puts edits the engine makes for a change into it: an item the change
// has already takes the edit's spec, and any other joins it. each sees each item.
func (e *Engine) withEdits(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool, edits []Edit, each func(*item)) ([]item, error) {
	for j := range edits {
		ed := &edits[j]
		if k := slices.IndexFunc(items, func(o item) bool { return o.ref == ed.Ref }); k >= 0 {
			x := &items[k]
			x.spec = ed.Spec
			var err error
			if x.encoded, err = resource.Encode(x.spec); err != nil {
				return items, err
			}
			each(x)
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
		if x.servers, err = e.place(ctx, tx, x, ed.Servers); err != nil {
			return items, err
		}
		each(&x)
		named[ed.Ref] = true
		items = append(items, x)
	}
	return items, nil
}

// apartEdits are the edits that give link l, of env, its database's private name,
// as the change leaves it: the link, and each variable it sets that holds the
// database's service name, or the link network's alias, as a host, followed into
// the variables a URL it sets is made from. why says what stands in the way
// instead, as words after "its link db": a value that holds something else, or a
// URL that isn't made from its parts.
func (e *Engine) apartEdits(ctx context.Context, tx *store.Tx, items []item, env, linkName string, l *resourcev1.Link, db resource.Ref) (edits []Edit, why string, stands bool, err error) {
	var private privateNames
	name, err := private.of(ctx, tx, db, env)
	if err != nil {
		return nil, "", false, err
	}
	var hosts []string
	for _, set := range l.GetSets() {
		switch set.GetPart() {
		case resourcev1.LinkPart_LINK_PART_HOST, resourcev1.LinkPart_LINK_PART_ADDRESS:
			hosts = append(hosts, set.GetName())
		case resourcev1.LinkPart_LINK_PART_URL:
			url, err := e.valueAfter(ctx, tx, items, env, set.GetName())
			if err != nil {
				return nil, "", false, err
			}
			valued, _ := url.(interface{ GetFrom() *resourcev1.ValueFrom })
			var template *resourcev1.ValueTemplate
			if valued != nil {
				template = valued.GetFrom().GetTemplate()
			}
			if template == nil {
				// Within one environment, a URL a person wrote whole stands, unless
				// its host is the name only the database's own server answers (the
				// re-check's R5).
				written, _ := url.(*resourcev1.Variable)
				host := writtenHost(written.GetValue())
				return nil, fmt.Sprintf("sets %s as written, not from its parts", set.GetName()), host != db.Name && host != linkName+"-link", nil
			}
			// Only what fills the URL's host changes: its user or database name
			// may be the service's name too (the re-check's R3). A host written
			// into the template can't change: the reader stays beside its
			// database, as for a URL written whole (the fourth check's D3).
			inHost := hostNamesOf(set.GetTemplate(), template)
			if len(inHost) == 0 {
				host := writtenHost(template.GetText())
				return nil, fmt.Sprintf("writes its host into the template of %s, not from its parts", set.GetName()), host != db.Name && host != linkName+"-link", nil
			}
			for _, name := range inHost {
				if !slices.Contains(hosts, name) {
					hosts = append(hosts, name)
				}
			}
		default:
		}
	}
	took := false
	for _, v := range hosts {
		ref := resource.Ref{Kind: variable.VariableKind, Scope: env, Name: v}
		spec, err := e.specAfter(ctx, tx, items, ref)
		if err != nil {
			return nil, "", false, err
		}
		value, ok := spec.(*resourcev1.Variable)
		if !ok || value.GetFrom() != nil {
			continue // a secret, or a value made from others: not a host
		}
		host, rest := splitHostPort(value.GetValue())
		switch host {
		case name:
		case db.Name, linkName + "-link":
			next := proto.CloneOf(value)
			next.Value = name + rest
			edits = append(edits, Edit{Ref: ref, Spec: next, Base: e.baseOf(ctx, tx, items, ref)})
			took = true
		default:
			if l.GetSets() != nil && slices.ContainsFunc(l.GetSets(), func(s *resourcev1.LinkSet) bool {
				return s.GetName() == v && (s.GetPart() == resourcev1.LinkPart_LINK_PART_HOST || s.GetPart() == resourcev1.LinkPart_LINK_PART_ADDRESS)
			}) || isAddress(host) {
				return nil, fmt.Sprintf("holds %s in %s", value.GetValue(), v), true, nil
			}
		}
	}
	if !took {
		return nil, "", false, nil
	}
	next := proto.CloneOf(l)
	next.PrivateName = name
	linkRef := resource.Ref{Kind: linkKind, Scope: env, Name: linkName}
	return append(edits, Edit{Ref: linkRef, Spec: next, Base: e.baseOf(ctx, tx, items, linkRef)}), "", false, nil
}

// writtenHost is the host a URL written whole names, or nothing for one Dockwell
// can't read, as a secret is.
func writtenHost(value string) string {
	if u, err := neturl.Parse(value); err == nil && u.Host != "" {
		return u.Hostname()
	}
	host, _ := splitHostPort(value)
	return host
}

// baseOf is the revision an edit of ref builds on: its item's, or the latest.
func (e *Engine) baseOf(ctx context.Context, tx *store.Tx, items []item, ref resource.Ref) int {
	if k := slices.IndexFunc(items, func(o item) bool { return o.ref == ref }); k >= 0 {
		return items[k].base
	}
	if r, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name); err == nil {
		return r.Revision
	}
	return 0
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
func (e *Engine) acrossApart(ctx context.Context, tx *store.Tx, items []item, app, env, linkName string, l *resourcev1.Link, db resource.Ref, on, apart []string, name string) ([]Edit, error) {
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
	net, err := tx.GetResource(ctx, "network", env, linkName+"-link")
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
		out = append(out, Edit{Ref: resource.Ref{Kind: "network", Scope: env, Name: net.Name}, Base: net.Revision, Spec: next})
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
				// A step waits only on a path both agents keep (ADR 0134).
				for _, end := range []string{server, on[0]} {
					if !e.keepsPaths(end) {
						names, err := e.serverNames(ctx, []string{end})
						if err != nil {
							return nil, err
						}
						return nil, fault.New(ErrInvalid, "%s's agent can't keep this link's path, so %s would lose %s. Update the agent on %s, or run %s beside %s",
							cmp.Or(names[end], end), it.ref.Name, db.Name, cmp.Or(names[end], end), it.ref.Name, db.Name)
					}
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
				Message: fmt.Sprintf("%s starts on %s once the private network holds the path of its link %s at both ends. One that doesn't reach its database within 30 s of starting fails its step, and the change rolls back", ref.Name, on, human.List(links)),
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

// linkHoldsPrivateName says the link a link network of env is for, by the
// network's name, holds its database's private name once the change applies.
func (e *Engine) linkHoldsPrivateName(ctx context.Context, tx *store.Tx, items []item, env, network string) (bool, error) {
	name, ok := strings.CutSuffix(network, "-link")
	if !ok {
		return false, nil
	}
	spec, err := e.specAfter(ctx, tx, items, resource.Ref{Kind: linkKind, Scope: env, Name: name})
	if err != nil {
		return false, err
	}
	l, ok := spec.(*resourcev1.Link)
	return ok && l.GetPrivateName() != "", nil
}

// hostNamesOf are the names of a URL's value template that fill its host, none of
// them secret: where the link set's own template puts {host} or {address}, when
// the two line up; else where a URL's host goes, in its authority or a host=
// parameter (urlHostNames), which takes every name of text it can't place. None
// is a host written into the template, which no name holds (the third check's
// C2, the fourth's D3).
func hostNamesOf(setTemplate string, t *resourcev1.ValueTemplate) []string {
	secret := func(name string) bool {
		return slices.ContainsFunc(t.GetNames(), func(n *resourcev1.TemplateName) bool { return n.GetName() == name && n.GetSecret() })
	}
	names := alignedHostNames(setTemplate, t.GetText())
	if names == nil {
		names = urlHostNames(t.GetText())
	}
	return slices.DeleteFunc(names, secret)
}

var (
	setPlaceholder   = regexp.MustCompile(`\{([a-z_]+)\}`)
	valuePlaceholder = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)\}`)
)

// alignedHostNames are the value template's names where the link set's template,
// with the same text between them, has {host}, or {address}, which a need writes
// as its host and its port; nil where the two don't line up (the fourth check's
// D4).
func alignedHostNames(setTemplate, text string) []string {
	if setTemplate == "" {
		return nil
	}
	setTemplate = strings.ReplaceAll(setTemplate, "{address}", "{host}:{port}")
	text = strings.ReplaceAll(text, "$$", "\x00")
	parts, names := setPlaceholder.Split(setTemplate, -1), setPlaceholder.FindAllStringSubmatch(setTemplate, -1)
	vparts, vnames := valuePlaceholder.Split(text, -1), valuePlaceholder.FindAllStringSubmatch(text, -1)
	if len(names) != len(vnames) || !slices.Equal(parts, vparts) {
		return nil
	}
	out := []string{}
	for i, n := range names {
		if n[1] == "host" && !slices.Contains(out, vnames[i][1]) {
			out = append(out, vnames[i][1])
		}
	}
	return out
}

// urlHostNames are the names a URL template writes where its host goes: after
// the scheme and any user, before the port or the path. A user, password or
// database name that happens to hold the service's name isn't one (the re-check's
// R3).
func urlHostNames(text string) []string {
	start := 0
	if i := strings.Index(text, "://"); i >= 0 {
		start = i + 3
	} else if hostParam.MatchString(text) {
		// A connection string of keys and values, as libpq takes: its host key.
		return hostParams(text, nil)
	}
	// The authority runs to the path, query or fragment; a name is whole.
	type piece struct {
		name string // a ${NAME}, or "" for one character of text
		char byte
	}
	var authority []piece
	for i := start; i < len(text); {
		switch {
		case strings.HasPrefix(text[i:], "$$"):
			authority = append(authority, piece{char: '$'})
			i += 2
			continue
		case strings.HasPrefix(text[i:], "${"):
			end := strings.IndexByte(text[i:], '}')
			if end < 0 {
				i = len(text)
				continue
			}
			authority = append(authority, piece{name: text[i+2 : i+end]})
			i += end + 1
			continue
		case text[i] == '/' || text[i] == '?' || text[i] == '#':
			i = len(text)
			continue
		}
		authority = append(authority, piece{char: text[i]})
		i++
	}
	// The host is after the last @, and before a port's colon outside brackets.
	host := authority
	for i := len(authority) - 1; i >= 0; i-- {
		if authority[i].name == "" && authority[i].char == '@' {
			host = authority[i+1:]
			break
		}
	}
	var out []string
	bracket := false
	for _, p := range host {
		switch {
		case p.name != "":
			if !slices.Contains(out, p.name) {
				out = append(out, p.name)
			}
		case p.char == '[':
			bracket = true
		case p.char == ']':
			bracket = false
		case p.char == ':' && !bracket:
			return append(out, hostParams(text, out)...)
		}
	}
	return append(out, hostParams(text, out)...)
}

// hostParam is libpq's host or hostaddr, as a URL's parameter or a connection
// string's key, with its value up to the next & or space.
var hostParam = regexp.MustCompile(`(?:^|[?&\s])(?:host|hostaddr)=([^&\s]*)`)

// hostParams are the names a host= or hostaddr= parameter writes, as
// postgresql:///app?host=${DB_HOST} does, but those in have.
func hostParams(text string, have []string) []string {
	var out []string
	for _, m := range hostParam.FindAllStringSubmatch(text, -1) {
		for _, n := range valuePlaceholder.FindAllStringSubmatch(m[1], -1) {
			if !slices.Contains(have, n[1]) && !slices.Contains(out, n[1]) {
				out = append(out, n[1])
			}
		}
	}
	return out
}
