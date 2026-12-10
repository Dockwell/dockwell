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
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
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
	app, database, link, name string
	servers                   []string
	password                  Note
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
			if l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED ||
				!readsLink(svc, l) {
				continue
			}
			db := resource.Ref{Kind: serviceKind, Scope: cmp.Or(l.GetMeetsEnvironment(), it.ref.Scope), Name: l.GetService()}
			if replica := l.GetReplicaServer(); replica != "" {
				if database.CacheLink(l.GetEngine()) && slices.ContainsFunc(added, func(s string) bool { return s != replica }) {
					it.partAgain = append(it.partAgain, linkApart{password: linkPasswordNote(db, l)})
				}
				continue
			}
			on, err := e.runsOn(ctx, tx, items, db)
			if err != nil {
				return items, err
			}
			apart := slices.DeleteFunc(slices.Clone(added), func(s string) bool { return slices.Contains(on, s) })
			if len(on) == 0 || len(apart) == 0 {
				continue
			}
			already := slices.ContainsFunc(it.placed, func(s string) bool { return !slices.Contains(on, s) })
			if legacyEnvironmentLink(l, db.Scope == it.ref.Scope) && already && l.GetPrivateName() != "" {
				it.partAgain = append(it.partAgain, linkApart{password: linkPasswordNote(db, l)})
				continue
			}
			if l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE && !l.GetDedicatedUser() {
				return items, fault.New(ErrInvalid, "connect %s to %s with a dedicated ClickHouse user before placing it on another server", it.ref.Name, db.Name)
			}
			var edits []Edit
			name := l.GetPrivateName()
			if name == "" || database.CacheLink(l.GetEngine()) {
				var why string
				var stands bool
				edits, why, stands, err = e.apartEdits(ctx, tx, items, it.ref.Scope, linkName, l, db)
				if err != nil {
					return items, err
				}
				if why != "" {
					if db.Scope == it.ref.Scope && (stands || already) {
						continue
					}
					names, err := serverNamesIn(ctx, tx, append(slices.Clone(on), apart...))
					if err != nil {
						return items, err
					}
					return items, fault.New(ErrInvalid, "%s on %s couldn't reach %s: its link %s %s, which only %s answers. Keep %s on %s, or connect it again from its page",
						it.ref.Name, human.List(namesOf(names, apart)), db.Name, linkName, why, human.List(namesOf(names, on)), it.ref.Name, human.List(namesOf(names, on)))
				}
				name = cmp.Or(privateNameOf(edits), name)
			}
			if db.Scope != it.ref.Scope || database.LinkChecksInEnvironment(l.GetEngine()) {
				more, err := e.acrossApart(ctx, tx, items, it.ref.Name, it.ref.Scope, linkName, l, db, on, apart, name)
				if err != nil {
					return items, err
				}
				edits = append(edits, more...)
			}
			parting := linkApart{app: it.ref.Name, database: db.Name, link: linkName, name: name, servers: apart, password: linkPasswordNote(db, l)}
			if l.GetPrivateName() != "" && (len(edits) > 0 || parting.password.Reason != "") {
				if len(edits) == 0 {
					parting.link = ""
				}
				it.partAgain = append(it.partAgain, parting)
			}
			if items, err = e.withEdits(ctx, tx, items, named, edits, func(x *item) {
				if x.ref.Kind == linkKind {
					x.apart = &parting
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
	private := privateNames{items: items}
	name, err := private.of(ctx, tx, db, env)
	if err != nil {
		return nil, "", false, err
	}
	var hosts []string
	checkEndpoint := database.LinkChecksInEnvironment(l.GetEngine())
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
			if l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_MONGODB &&
				(isMongoSRV(set.GetTemplate()) || isMongoSRV(template.GetText())) {
				return nil, "requires DNS SRV records. Use a mongodb:// URL with a host and port", false, nil
			}
			if database.CacheLink(l.GetEngine()) && (database.CacheDiscoveryURL(set.GetTemplate()) || database.CacheDiscoveryURL(template.GetText())) {
				return nil, "uses cache discovery. Use a standalone cache endpoint", false, nil
			}
			if template == nil {
				// Within one environment, a URL a person wrote whole stands, unless
				// its host is the name only the database's own server answers (the
				// re-check's R5).
				written, _ := url.(*resourcev1.Variable)
				host := writtenHost(written.GetValue())
				return nil, fmt.Sprintf("sets %s as written, not from its parts", set.GetName()), host != "" && host != db.Name && host != linkName+"-link" && !checkEndpoint, nil
			}
			// Only what fills the URL's host changes: its user or database name
			// may be the service's name too (the re-check's R3). A host written
			// into the template can't change: the reader stays beside its
			// database, as for a URL written whole (the fourth check's D3).
			inHost := hostNamesOf(set.GetTemplate(), template)
			if len(inHost) == 0 {
				host := writtenHost(template.GetText())
				return nil, fmt.Sprintf("writes its host into the template of %s, not from its parts", set.GetName()), host != "" && host != db.Name && host != linkName+"-link" && !checkEndpoint, nil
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
			if checkEndpoint {
				return nil, fmt.Sprintf("uses an endpoint in %s that Dockwell can't rewrite. Connect it with a managed host", v), false, nil
			}
			continue
		}
		host, rest := splitHostPort(value.GetValue())
		switch host {
		case name:
			took = took || checkEndpoint
		case db.Name, linkName + "-link":
			next := proto.CloneOf(value)
			next.Value = name + rest
			edits = append(edits, Edit{Ref: ref, Spec: next, Base: e.baseOf(ctx, tx, items, ref)})
			took = true
		default:
			if checkEndpoint || slices.ContainsFunc(l.GetSets(), func(s *resourcev1.LinkSet) bool {
				return s.GetName() == v && (s.GetPart() == resourcev1.LinkPart_LINK_PART_HOST || s.GetPart() == resourcev1.LinkPart_LINK_PART_ADDRESS)
			}) || isAddress(host) {
				return nil, fmt.Sprintf("holds %s in %s", value.GetValue(), v), !checkEndpoint, nil
			}
		}
	}
	if !took {
		if checkEndpoint || db.Scope != env {
			return nil, "sets no host that Dockwell can place. Connect it with a managed endpoint", false, nil
		}
		return nil, "", false, nil
	}
	if l.GetPrivateName() == name {
		return edits, "", false, nil
	}
	next := proto.CloneOf(l)
	next.PrivateName = name
	linkRef := resource.Ref{Kind: linkKind, Scope: env, Name: linkName}
	return append(edits, Edit{Ref: linkRef, Spec: next, Base: e.baseOf(ctx, tx, items, linkRef)}), "", false, nil
}

func isMongoSRV(text string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), "mongodb+srv://")
}

// writtenHost is the host a URL written whole names, or nothing for one Dockwell
// can't read, as a secret is.
func writtenHost(value string) string {
	if host := link.ConnectionHost(value); host != "" {
		return host
	}
	if u, err := neturl.Parse(value); err == nil && u.Host != "" {
		return u.Hostname()
	}
	if strings.ContainsAny(value, "= /?;\t\r\n") || strings.Contains(value, "://") {
		return ""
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

// ClickHouseLinkPasswordNote describes the transport of an app user's password.
func ClickHouseLinkPasswordNote(ref resource.Ref) Note {
	return Note{
		Reason: "clickhouse_link_password", Ref: ref,
		Message: "ClickHouse sends the app password in clear text inside each server. WireGuard encrypts it between servers",
	}
}

// CacheLinkPasswordNote says where Redis and Valkey send the password in the clear.
func CacheLinkPasswordNote(ref resource.Ref) Note {
	return Note{
		Reason: "cache_link_password", Ref: ref,
		Message: "Cache authentication sends the app password in clear text on each server's bridge. WireGuard encrypts it between servers",
	}
}

func cacheDefaultUser(l *resourcev1.Link) bool { return l.GetUser() == "" || l.GetUser() == "default" }

func cachePasswordNote(ref resource.Ref, l *resourcev1.Link) Note {
	if cacheDefaultUser(l) {
		return Note{
			Reason: "cache_admin_link_password", Ref: ref, Names: []string{ref.Name},
			Message: fmt.Sprintf("The administrator password for %s crosses each server's bridge in clear text. WireGuard encrypts it between servers", ref.Name),
		}
	}
	return CacheLinkPasswordNote(ref)
}

func linkPasswordNote(ref resource.Ref, l *resourcev1.Link) Note {
	switch {
	case database.CacheLink(l.GetEngine()):
		return cachePasswordNote(ref, l)
	case l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE:
		return ClickHouseLinkPasswordNote(ref)
	default:
		return Note{}
	}
}

func appendLinkPasswordNote(notes []Note, note Note) []Note {
	// The install or a link edit can already have disclosed the same password.
	if note.Reason == "" || slices.ContainsFunc(notes, func(n Note) bool { return n.Reason == note.Reason && n.Ref == note.Ref }) {
		return notes
	}
	return append(notes, note)
}

// cacheLinkEditNote checks a changed login against the placements the change
// leaves in place. The API can edit a link without placing any new readers.
func (e *Engine) cacheLinkEditNote(ctx context.Context, tx *store.Tx, items []item, it *item, l *resourcev1.Link) (Note, error) {
	before, ok := it.current.(*resourcev1.Link)
	if !ok || l.GetService() == "" || l.GetConnection() != "" ||
		before.GetUser() == l.GetUser() && before.GetService() == l.GetService() &&
			before.GetMeetsEnvironment() == l.GetMeetsEnvironment() && before.GetEngine() == l.GetEngine() &&
			before.GetReplicaServer() == l.GetReplicaServer() {
		return Note{}, nil
	}
	db := resource.Ref{Kind: serviceKind, Scope: cmp.Or(l.GetMeetsEnvironment(), it.ref.Scope), Name: l.GetService()}
	if !database.CacheLink(l.GetEngine()) {
		// An edit may also change the declared engine. Use the database's
		// image to recognise a cache even when the link declares another engine.
		msg, err := e.specAfter(ctx, tx, items, db)
		if err != nil {
			return Note{}, err
		}
		svc, _ := msg.(*resourcev1.Service)
		actual := database.Recognise(svc.GetApp().GetImage())
		if actual == nil || !database.CacheLink(resourcev1.LinkEngine(actual.Kind)) {
			return Note{}, nil
		}
	}
	on, err := e.runsOn(ctx, tx, items, db)
	if err != nil {
		return Note{}, err
	}
	if replica := l.GetReplicaServer(); replica != "" {
		on = []string{replica}
	}
	if len(on) == 0 {
		return Note{}, nil
	}
	all, err := e.standing(ctx, tx, items, it.ref.Scope, true)
	if err != nil {
		return Note{}, err
	}
	for _, r := range all {
		svc, ok := r.spec.(*resourcev1.Service)
		if !ok || !readsLink(svc, l) || !slices.ContainsFunc(r.servers, func(s string) bool { return !slices.Contains(on, s) }) {
			continue
		}
		if db.Scope != it.ref.Scope {
			scoped, err := e.cacheLinkHasScopedUser(ctx, tx, items, l, db)
			if err != nil {
				return Note{}, err
			}
			if !scoped {
				return Note{}, fault.New(ErrInvalid, "%s", cacheUserRefusal(db))
			}
		}
		return cachePasswordNote(db, l), nil
	}
	return Note{}, nil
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
	names, err := serverNamesIn(ctx, tx, append(slices.Clone(on), apart...))
	if err != nil {
		return nil, err
	}
	where, dbOn := human.List(namesOf(names, apart)), human.List(namesOf(names, on))
	if !database.LinkCarriesAcross(l.GetEngine()) {
		return nil, fault.New(ErrInvalid, "%s on %s couldn't reach %s, a %s in another environment, which only its own server reaches. Keep %s on %s",
			app, where, db.Name, engineName(l.GetEngine()), app, dbOn)
	}
	var out []Edit
	dbItem, err := e.itemOrLoad(ctx, tx, items, db)
	if err != nil {
		return nil, err
	}
	svc, _ := cmp.Or(dbItem.spec, dbItem.current).(*resourcev1.Service)
	if why, err := e.cacheLinkRefusal(ctx, tx, items, l, db, dbItem.id, svc.GetApp(), on[0], dbOn, db.Scope != env); err != nil {
		return nil, err
	} else if why != "" {
		return nil, fault.New(ErrInvalid, "%s", why)
	}
	if topology, err := mongoLinkTopology(ctx, tx, l.GetEngine(), dbItem.id, dbItem.base, svc.GetApp()); err != nil {
		return nil, err
	} else if topology != "" {
		return nil, fault.New(ErrInvalid, "%s %s. %s, or keep %s on %s", db.Name, topology, database.MongoStandaloneLink, app, dbOn)
	}
	if svc.GetApp() != nil && svc.GetApp().GetPostgresPrimaryAddress() == "" {
		address := ""
		if e.meshAddress != nil && len(on) == 1 {
			address = e.meshAddress(on[0], db.Scope, db.Name)
		}
		// A database the change makes within its readers' environment, as an install
		// makes one beside an app on several servers, has no address to pin yet. The
		// environment's own network reaches it by its private name, and its readers
		// are checked at the address its server reports once it serves (ADR 0134).
		if address == "" && db.Scope == env && dbItem.current == nil {
			return out, nil
		}
		if address == "" {
			return nil, fault.New(ErrInvalid, "%s hasn't reported where %s serves yet, which the path to it needs. Try again in a minute, or open private network to check %s", dbOn, db.Name, dbOn)
		}
		next := proto.CloneOf(svc)
		next.GetApp().PostgresPrimaryAddress = address
		out = append(out, Edit{Ref: db, Base: dbItem.base, Spec: next})
	}
	if db.Scope == env {
		return out, nil
	}
	net := resource.Ref{Kind: "network", Scope: env, Name: linkName + "-link"}
	msg, err := e.specAfter(ctx, tx, items, net)
	if err != nil {
		return nil, err
	}
	nw, ok := msg.(*resourcev1.Network)
	if !ok {
		return out, nil
	}
	if next, changed := aliasAs(nw, db, name); changed {
		out = append(out, Edit{Ref: net, Base: e.baseOf(ctx, tx, items, net), Spec: next})
	}
	return out, nil
}

// cacheLinkRefusal checks a new reader placement. A same-environment reader
// uses the cache it already owns, on the ordinary environment network.
func (e *Engine) cacheLinkRefusal(ctx context.Context, tx *store.Tx, items []item, l *resourcev1.Link, db resource.Ref, dbID string, app *resourcev1.Container, server, serverName string, shared bool) (string, error) {
	if why := cacheTopologyRefusal(ctx, tx, l.GetEngine(), db, dbID, app); why != "" || !database.CacheLink(l.GetEngine()) || !shared {
		return why, nil
	}
	if why := cacheSessionRefusal(e.revokesCacheSessions(server), db, serverName); why != "" {
		return why, nil
	}
	scoped, err := e.cacheLinkHasScopedUser(ctx, tx, items, l, db)
	if err != nil || scoped {
		return "", err
	}
	return cacheUserRefusal(db), nil
}

func (e *Engine) cacheLinkHasScopedUser(ctx context.Context, tx *store.Tx, items []item, l *resourcev1.Link, db resource.Ref) (bool, error) {
	if cacheDefaultUser(l) {
		return false, nil
	}
	ref := resource.Ref{Kind: database.UserKind, Scope: db.Scope, Name: l.GetUser()}
	proposed, _ := ctx.Value(proposedCacheUsersKey{}).(map[resource.Ref]*resourcev1.DatabaseUser)
	u, found := proposed[ref]
	if items != nil || !found {
		spec, err := e.specAfter(ctx, tx, items, ref)
		if err != nil {
			return false, err
		}
		u, _ = spec.(*resourcev1.DatabaseUser)
	}
	return scopedCacheUser(u, db), nil
}

func cacheTopologyRefusal(ctx context.Context, tx *store.Tx, engine resourcev1.LinkEngine, db resource.Ref, dbID string, app *resourcev1.Container) string {
	if why := database.CacheLinkProblem(engine, app); why != "" {
		return fmt.Sprintf("%s %s. %s", db.Name, why, database.CacheStandaloneLink)
	}
	if engine == resourcev1.LinkEngine_LINK_ENGINE_REDIS && !database.RedisLinkVersionAt(ctx, tx, dbID, app.GetImage()) {
		return db.Name + " needs a confirmed Redis version of 6.2 or later for a cross-server link. Update its image, or choose another cache"
	}
	return ""
}

func cacheSessionRefusal(supported bool, db resource.Ref, serverName string) string {
	if supported {
		return ""
	}
	return fmt.Sprintf("the agent on %s can't end sessions when it rotates a cache password. Update it before moving %s or placing an app away from it", serverName, db.Name)
}

func scopedCacheUser(u *resourcev1.DatabaseUser, db resource.Ref) bool {
	return u.GetService() == db.Name && u.GetShared() && u.GetKeyPrefix() != "" && !u.GetTakenOn()
}

func cacheUserRefusal(db resource.Ref) string {
	return fmt.Sprintf("the link to %s needs a dedicated cache user limited to a key prefix. Reconnect the app with its own prefixed user, or run it beside %s", db.Name, db.Name)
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
// each port of a linked database on one other server, pinned once the change applies, as
// the control plane derives them (linkpaths). Its notes say where a reader starts
// unchecked, as its agent is too old to check it.
func (e *Engine) portPathKeys(ctx context.Context, tx *store.Tx, items []item) (map[resource.Ref]map[string][]string, []Note, error) {
	var notes []Note
	noted := map[string]bool{}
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
				return nil, nil, err
			}
			byEnv[it.ref.Scope] = links
		}
		for _, name := range slices.Sorted(maps.Keys(links)) {
			l := links[name]
			dbEnv := cmp.Or(l.GetMeetsEnvironment(), it.ref.Scope)
			if l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED || l.GetReplicaServer() != "" ||
				!database.LinkCarriesAcross(l.GetEngine()) || !readsLink(svc, l) ||
				dbEnv == it.ref.Scope && (l.GetPrivateName() == "" || l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE && !l.GetDedicatedUser()) {
				continue
			}
			db := resource.Ref{Kind: serviceKind, Scope: dbEnv, Name: l.GetService()}
			on, err := e.runsOn(ctx, tx, items, db)
			if err != nil {
				return nil, nil, err
			}
			if len(on) != 1 {
				continue
			}
			dbItem, err := e.itemOrLoad(ctx, tx, items, db)
			if err != nil {
				return nil, nil, err
			}
			dbSvc, ok := cmp.Or(dbItem.spec, dbItem.current).(*resourcev1.Service)
			// A database the change makes within its readers' environment, as an
			// install makes one beside an app on several servers, has no pin yet: its
			// readers away from it wait for the environment's DNS to answer its name
			// at the address its server reports, as the control plane derives their
			// paths once it serves, so none starts to be told the name doesn't exist
			// (the review's M3). This holds for PostgreSQL too; otherwise PostgreSQL
			// within one environment keeps slice 1's readers, which don't wait.
			made := ok && dbEnv == it.ref.Scope && dbItem.current == nil
			if !ok || dbSvc.GetApp().GetPostgresPrimaryAddress() == "" && !made ||
				dbEnv == it.ref.Scope && !database.LinkChecksInEnvironment(l.GetEngine()) && !made {
				continue
			}
			for _, server := range it.servers {
				if server == on[0] {
					continue
				}
				legacy := dbEnv == it.ref.Scope && database.CacheLink(l.GetEngine()) && l.GetPrivateName() != "" &&
					slices.ContainsFunc(it.placed, func(s string) bool { return !slices.Contains(on, s) })
				if legacy && (!e.checksPortsInEnvironment(server) || cacheTopologyRefusal(ctx, tx, l.GetEngine(), db, dbItem.id, dbSvc.GetApp()) != "") {
					continue
				}
				if database.CacheLink(l.GetEngine()) && !slices.Contains(it.placed, server) {
					names, err := serverNamesIn(ctx, tx, on)
					if err != nil {
						return nil, nil, err
					}
					if why, err := e.cacheLinkRefusal(ctx, tx, items, l, db, dbItem.id, dbSvc.GetApp(), on[0], cmp.Or(names[on[0]], on[0]), dbEnv != it.ref.Scope); err != nil {
						return nil, nil, err
					} else if why != "" {
						return nil, nil, fault.New(ErrInvalid, "%s", why)
					}
				}
				if dbEnv == it.ref.Scope && !e.checksPortsInEnvironment(server) {
					names, err := serverNamesIn(ctx, tx, []string{server})
					if err != nil {
						return nil, nil, err
					}
					where := cmp.Or(names[server], server)
					// A new PostgreSQL's reader whose agent can't check starts without
					// waiting, as slice 1's readers did, and the plan says so with its
					// way to update the agent (the check's C4). The other engines'
					// readers within an environment are checked, so they're refused.
					if !database.LinkChecksInEnvironment(l.GetEngine()) {
						if key := it.ref.String() + "\x00" + server + "\x00" + name; !noted[key] {
							noted[key] = true
							notes = append(notes, Note{
								Reason: "link_unchecked_agent", Ref: it.ref, Names: []string{it.ref.Name, where, db.Name, server},
								Message: fmt.Sprintf("The agent on %s is too old to check whether %s reaches %s, so %s starts there without waiting for %s's name. Update the agent on %s", where, it.ref.Name, db.Name, it.ref.Name, db.Name, where),
							})
						}
						continue
					}
					return nil, nil, fault.New(ErrInvalid, "the agent on %s can't check whether %s reaches %s. Update it or run %s beside %s", where, it.ref.Name, db.Name, it.ref.Name, db.Name)
				}
				// A step waits only on a path both agents keep (ADR 0134).
				ends := []string{}
				if dbEnv != it.ref.Scope {
					ends = []string{server, on[0]}
				}
				for _, end := range ends {
					if !e.keepsPaths(end) {
						names, err := serverNamesIn(ctx, tx, []string{end})
						if err != nil {
							return nil, nil, err
						}
						return nil, nil, fault.New(ErrInvalid, "%s's agent can't keep this link's path, so %s would lose %s. Update the agent on %s, or run %s beside %s",
							cmp.Or(names[end], end), it.ref.Name, db.Name, cmp.Or(names[end], end), it.ref.Name, db.Name)
					}
				}
				if out == nil {
					out = map[resource.Ref]map[string][]string{}
				}
				if out[it.ref] == nil {
					out[it.ref] = map[string][]string{}
				}
				ports := database.LinkPorts(l.GetEngine(), dbSvc.GetApp().GetCommand())
				out[it.ref][server] = append(out[it.ref][server], database.LinkPathKeys(it.ref.Scope+"/"+name, ports)...)
			}
		}
	}
	return out, notes, nil
}

// portPathNotes explains each startup wait using the link's network scope.
func (e *Engine) portPathNotes(ctx context.Context, tx *store.Tx, items []item, paths map[resource.Ref]map[string][]string) ([]Note, error) {
	var out []Note
	for _, ref := range slices.SortedFunc(maps.Keys(paths), func(a, b resource.Ref) int { return cmp.Compare(a.String(), b.String()) }) {
		servers := slices.Sorted(maps.Keys(paths[ref]))
		names, err := serverNamesIn(ctx, tx, servers)
		if err != nil {
			return nil, err
		}
		links, err := e.linksAfter(ctx, tx, items, ref.Scope)
		if err != nil {
			return nil, err
		}
		for _, server := range servers {
			var across, within []string
			for _, key := range paths[ref][server] {
				name, _, _ := strings.Cut(key[strings.LastIndexByte(key, '/')+1:], ":")
				list := &across
				if cmp.Or(links[name].GetMeetsEnvironment(), ref.Scope) == ref.Scope {
					list = &within
				}
				if !slices.Contains(*list, name) {
					*list = append(*list, name)
				}
			}
			on := cmp.Or(names[server], server)
			const failure = ". One that doesn't reach its database within 30 s of starting fails its step, and the change rolls back"
			if len(across) > 0 {
				out = append(out, Note{
					Reason: "port_path_wait", Ref: ref, Names: []string{ref.Name, on, human.List(across)},
					Message: fmt.Sprintf("%s starts on %s once the private network holds the path of its link %s at both ends", ref.Name, on, human.List(across)) + failure,
				})
			}
			if len(within) > 0 {
				out = append(out, Note{
					Reason: "environment_link_wait", Ref: ref, Names: []string{ref.Name, on, human.List(within)},
					Message: fmt.Sprintf("%s starts on %s once DNS answers for its link %s on the environment's private network", ref.Name, on, human.List(within)) + failure,
				})
			}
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
// parameter (urlHostNames). None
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

func urlHostNames(text string) []string { return link.URLHostNames(text) }
