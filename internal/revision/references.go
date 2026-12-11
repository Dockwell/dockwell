// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
)

// live is a resource as it stands once a change applies.
type live struct {
	ref  resource.Ref
	spec proto.Message // read only for a kind that names others
	// servers are where it runs, less removed servers.
	servers []string
}

// checkCacheReadLinks refuses to mix unscoped replica readers with scoped app
// users, even when the ACLs live on different servers. An earlier deployment
// still counts until its delete has run, as creates can run before deletes.
// The same check runs again inside the commit transaction.
func (e *Engine) checkCacheReadLinks(ctx context.Context, tx *store.Tx, items []item) error {
	type account struct {
		name string
		user *resourcev1.DatabaseUser
	}
	unscopedReader := func(u *resourcev1.DatabaseUser) bool {
		return u.GetCacheReadOnly() && u.GetKeyPrefix() == ""
	}
	scoped := func(u *resourcev1.DatabaseUser) bool {
		return u.GetKeyPrefix() != "" || u.GetKeepsApart()
	}
	accounts := map[string][]account{}
	for i := range items {
		it := &items[i]
		user, _ := it.spec.(*resourcev1.DatabaseUser)
		if !unscopedReader(user) && !scoped(user) {
			continue
		}
		env := it.ref.Scope
		peers, known := accounts[env]
		if !known {
			rows, err := tx.ListDesiredAndDeployed(ctx, env, string(database.UserKind))
			if err != nil {
				return err
			}
			for _, row := range rows {
				spec, err := e.decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
				if err != nil {
					return err
				}
				peers = append(peers, account{row.Name, spec.(*resourcev1.DatabaseUser)})
			}
			for j := range items {
				other := &items[j]
				if u, ok := other.spec.(*resourcev1.DatabaseUser); ok && other.ref.Scope == env {
					peers = append(peers, account{other.ref.Name, u})
				}
			}
			accounts[env] = peers
		}
		for _, peer := range peers {
			if peer.name == it.ref.Name || peer.user.GetService() != user.GetService() {
				continue
			}
			switch {
			case scoped(user) && unscopedReader(peer.user):
				return fault.New(ErrInvalid, "read-only user %s can read every key on %s. Disconnect its app and remove that user in an earlier change before adding scoped access", peer.name, user.GetService())
			case unscopedReader(user) && scoped(peer.user):
				return fault.New(ErrInvalid, "%s has scoped users. Connect the app with its own key prefix before creating a read-only link", user.GetService())
			}
		}
	}
	return nil
}

// checkDatabaseLinkReaders prevents a topology change from dropping an active
// cross-server link. Readers moved beside it in the same change can keep it.
func (e *Engine) checkDatabaseLinkReaders(ctx context.Context, tx *store.Tx, items []item, db *item, engine resourcev1.LinkEngine, purpose string) error {
	links, err := e.allLinks(ctx, tx, items)
	if err != nil {
		return err
	}
	for _, l := range links {
		if l.GetEngine() != engine || l.GetReplicaServer() != "" || l.GetService() != db.ref.Name || l.meets() != db.ref.Scope {
			continue
		}
		all, err := e.standing(ctx, tx, items, l.ref.Scope, true)
		if err != nil {
			return err
		}
		for _, r := range all {
			svc, ok := r.spec.(*resourcev1.Service)
			if ok && readsLink(svc, l.Link) && slices.ContainsFunc(r.servers, func(s string) bool { return !slices.Contains(db.servers, s) }) {
				return fault.New(ErrInvalid, "%s needs a single %s address for its link to %s. Run %s beside %s or disconnect it before %s",
					r.ref.Name, engineName(engine), db.ref.Name, r.ref.Name, db.ref.Name, purpose)
			}
		}
	}
	return nil
}

// checkReferences refuses a change that would leave a resource naming one
// that isn't there once it applies (resource.Referrer): a service that
// mounts a volume, or joins a network, its environment won't have, or
// won't have on a server the service runs on. So a volume or network in
// use can't be deleted, or taken off a server where it is used.
//
// It looks at what is stored and what the change makes, deletes and
// moves, but only at the pairs the change touches: a resource it makes or
// changes, and one it deletes or moves that a live one names. So what was
// stored before the check existed holds up only a change to it. The agent
// checks again as it applies, for what was made outside Dockwell.
func (e *Engine) checkReferences(ctx context.Context, tx *store.Tx, items []item) error {
	for i := range items {
		it := &items[i]
		had, _ := it.current.(*resourcev1.Service)
		next, _ := it.spec.(*resourcev1.Service)
		if engine := database.Recognise(next.GetApp().GetImage()); engine != nil && engine.Name == "MongoDB" &&
			database.MongoStandaloneCommand(had.GetApp().GetCommand()) && !database.MongoStandaloneCommand(next.GetApp().GetCommand()) {
			if err := e.checkDatabaseLinkReaders(ctx, tx, items, it, resourcev1.LinkEngine_LINK_ENGINE_MONGODB, "enabling discovery"); err != nil {
				return err
			}
		}
		if engine := database.Recognise(had.GetApp().GetImage()); next.GetApp() != nil && engine != nil && engine.KeyValue() {
			linkEngine := resourcev1.LinkEngine(engine.Kind)
			if database.CacheLinkProblem(linkEngine, had.GetApp()) == "" && database.CacheLinkProblem(linkEngine, next.GetApp()) != "" ||
				linkEngine == resourcev1.LinkEngine_LINK_ENGINE_REDIS && had.GetApp().GetImage() != next.GetApp().GetImage() && !database.RedisLinkVersionAt(ctx, tx, it.id, next.GetApp().GetImage()) {
				if err := e.checkDatabaseLinkReaders(ctx, tx, items, it, linkEngine, "changing the cache to an unsupported topology or version"); err != nil {
					return err
				}
			}
		}
		if next == nil || !database.HasSQLReplicaSettings(had.GetApp().GetCommand()) ||
			database.HasSQLReplicaSettings(next.GetApp().GetCommand()) {
			continue
		}
		all, err := e.standing(ctx, tx, items, it.ref.Scope, false)
		if err != nil {
			return err
		}
		for _, r := range all {
			replica, _ := r.spec.(*resourcev1.PostgresReplica)
			if replica.GetService() == it.ref.Name && !replica.GetPromoted() && database.ReplicaSQL(replica.GetEngine()) {
				return fault.New(ErrInvalid, "a replica still follows %s. Remove it before turning off primary replication settings", it.ref.Name)
			}
		}
	}

	if !e.kinds.HasReferrers() {
		return nil
	}
	inChange := make(map[resource.Ref]*item, len(items))
	var scopes []string
	for i := range items {
		it := &items[i]
		if it.ref.Kind != pgreplica.Kind || it.spec != nil || it.removal != nil {
			continue
		}
		was, ok := it.current.(*resourcev1.PostgresReplica)
		if !ok {
			continue
		}
		links, err := e.linksAfter(ctx, tx, items, it.ref.Scope)
		if err != nil {
			return err
		}
		for _, name := range slices.Sorted(maps.Keys(links)) {
			l := links[name]
			if l.GetService() == was.GetService() && l.GetReplicaServer() == was.GetServer() {
				return fault.New(ErrInvalid, "app link %s reads from this standby. Change the link before removing the replica", name)
			}
		}
	}
	for i := range items {
		inChange[items[i].ref] = &items[i]
		if !slices.Contains(scopes, items[i].ref.Scope) {
			scopes = append(scopes, items[i].ref.Scope)
		}
	}
	names := map[string]string{} // server ID → name
	serverName := func(id string) (string, error) {
		if n, ok := names[id]; ok {
			return n, nil
		}
		s, err := tx.GetServer(ctx, id)
		if err != nil {
			return "", err
		}
		names[id] = s.Name
		return s.Name, nil
	}
	for _, scopeID := range scopes {
		all, err := e.standing(ctx, tx, items, scopeID, false)
		if err != nil {
			return err
		}
		byRef := make(map[resource.Ref]*live, len(all))
		for i := range all {
			byRef[all[i].ref] = &all[i]
		}
		for i := range all {
			r := &all[i]
			_, changed := inChange[r.ref]
			for _, use := range e.kinds.References(r.ref.Kind, r.spec) {
				target := resource.Ref{Kind: use.Kind, Scope: scopeID, Name: use.Name}
				ti, touched := inChange[target]
				if !changed && !touched {
					continue
				}
				t, ok := byRef[target]
				switch {
				case !ok && touched && ti.spec == nil && changed:
					return fault.New(ErrInvalid, "this change deletes %s %s, but %s %s %ss it. Keep %s, or change %s so it doesn't %s it",
						use.Kind, use.Name, r.ref.Kind, r.ref.Name, use.Verb, use.Name, r.ref.Name, use.Verb)
				case !ok && touched && ti.spec == nil && ti.forget && r.ref.Kind == linkKind:
					// A removal lets go of a database a link names on the server leaving:
					// it cuts the link, which its plan says (ADR 0134).
				case !ok && touched && ti.spec == nil:
					return fault.New(ErrInvalid, "%s %s can't go while %s %s %ss it. Change %s so it doesn't, or delete it, first, in this change or an earlier one",
						use.Kind, use.Name, r.ref.Kind, r.ref.Name, use.Verb, r.ref.Name)
				case !ok:
					if kt, _ := e.kinds.Type(r.ref.Kind); kt != nil && kt.Level() == resource.LevelOrganization {
						return fault.New(ErrInvalid, "%s %s %ss %s %s, which isn't on this install. Add %s first, in this change or an earlier one",
							r.ref.Kind, r.ref.Name, use.Verb, use.Kind, use.Name, use.Name)
					}
					return fault.New(ErrInvalid, "%s %s %ss %s %s, which isn't in its environment. Add %s to it, in this change or an earlier one",
						r.ref.Kind, r.ref.Name, use.Verb, use.Kind, use.Name, use.Name)
				}
				user, _ := r.spec.(*resourcev1.DatabaseUser)
				if slot := user.GetCacheReplicaSlot(); slot != "" {
					if !slices.ContainsFunc(all, func(target live) bool {
						replica, _ := target.spec.(*resourcev1.PostgresReplica)
						engine := replica.GetEngine()
						return (engine == resourcev1.ReplicaEngine_REPLICA_ENGINE_REDIS || engine == resourcev1.ReplicaEngine_REPLICA_ENGINE_VALKEY) &&
							!replica.GetPromoted() && replica.GetService() == user.GetService() && replica.GetSlot() == slot &&
							slices.Equal(r.servers, []string{replica.GetServer()})
					}) {
						return fault.New(ErrInvalid, "database user %s needs its cache replica on its server. Check the replica and review the link again", r.ref.Name)
					}
					continue
				}
				servers := r.servers
				if r.ref.Kind == pgreplica.Kind {
					replica := r.spec.(*resourcev1.PostgresReplica)
					server := replica.GetPrimaryServer()
					if replica.GetPromoted() {
						server = replica.GetServer()
					}
					// Only the armed failover standby explicitly disarmed by RemoveServer
					// stays behind while its primary server leaves; every non-failover
					// replica keeps main's refusal behavior (ADR 0137 C4 / D1).
					if !replica.GetPromoted() && isRemovalFailoverDisarm(inChange[r.ref], server) {
						continue
					}
					servers = []string{server}
				}
				for _, s := range servers {
					if slices.Contains(t.servers, s) || use.Anywhere {
						continue
					}
					// A link network stays where its database runs, and a service
					// elsewhere joins none: it reaches the database through a port
					// path, by the private name its link holds (ADR 0134). A network
					// the change doesn't touch is read as stored, as standing reads
					// only the specs of kinds that name others (the re-check's R1).
					spec := t.spec
					if spec == nil && r.ref.Kind == serviceKind && use.Kind == network.Kind {
						if spec, err = e.specAfter(ctx, tx, items, target); err != nil {
							return err
						}
					}
					if r.ref.Kind == serviceKind && linkNetwork(spec, scopeID) {
						named, err := e.linkHoldsPrivateName(ctx, tx, items, scopeID, use.Name)
						if err != nil {
							return err
						}
						if named {
							continue
						}
					}
					name, err := serverName(s)
					if err != nil {
						return err
					}
					return fault.New(ErrInvalid, "%s %s runs on %s, but %s %s isn't placed there, so %s can't %s it. Place %s on %s too, or %s where %s is",
						r.ref.Kind, r.ref.Name, name, use.Kind, use.Name, r.ref.Name, use.Verb, use.Name, name, r.ref.Name, use.Name)
				}
			}
		}
	}
	return nil
}

// checkAnswers refuses a change that leaves two resources in a scope answering
// to one name on a network, on a server they share, as each could get the other's
// traffic: such as a service whose container_name is another's name. A name is
// looked up without regard to case, as DNS names are. What other scopes run on a
// network the server has is on the server, where the agent checks it (the
// container driver's checkExternalNetworks).
//
// It looks only at what the change makes answer to something new, or moves: so a
// clash stored before it holds up only a change to one of the two, and a new image
// or a rotation opens no other service's spec, as they leave every name where it
// was (ADR 0022).
func (e *Engine) checkAnswers(ctx context.Context, tx *store.Tx, items []item) error {
	moved := map[resource.Ref]bool{}
	var scopes []string
	for i := range items {
		it := &items[i]
		if it.spec == nil {
			continue
		}
		answers := e.kinds.Answers(it.ref, it.spec)
		if len(answers) == 0 || sameAnswers(answers, e.kinds.Answers(it.ref, it.current)) && slices.Equal(it.servers, it.placed) {
			continue
		}
		moved[it.ref] = true
		if !slices.Contains(scopes, it.ref.Scope) {
			scopes = append(scopes, it.ref.Scope)
		}
	}
	for _, scopeID := range scopes {
		all, err := e.standing(ctx, tx, items, scopeID, true)
		if err != nil {
			return err
		}
		answering := map[resource.Answer][]*live{}
		for i := range all {
			r := &all[i]
			for _, c := range e.kinds.Answers(r.ref, r.spec) {
				key := c
				key.Name = strings.ToLower(c.Name)
				for _, other := range answering[key] {
					if other.ref == r.ref || !moved[r.ref] && !moved[other.ref] || !shareServer(r, other) {
						continue
					}
					first, second := other.ref, r.ref
					if moved[first] && !moved[second] {
						first, second = second, first
					}
					return fault.New(ErrInvalid, "%s %s and %s %s would both answer to %s on the network %s, so each could get the other's traffic. "+
						"Rename one, or change its container_name, or take one off the network", first.Kind, first.Name, second.Kind, second.Name, c.Name, c.Network)
				}
				answering[key] = append(answering[key], r)
			}
		}
	}
	return nil
}

// sameAnswers reports two lists that hold the same names on the same networks.
func sameAnswers(a, b []resource.Answer) bool {
	if len(a) != len(b) {
		return false
	}
	have := make(map[resource.Answer]bool, len(b))
	for _, c := range b {
		have[c] = true
	}
	return !slices.ContainsFunc(a, func(c resource.Answer) bool { return !have[c] })
}

// shareServer reports two resources placed on a server in common.
func shareServer(a, b *live) bool {
	return slices.ContainsFunc(a.servers, func(s string) bool { return slices.Contains(b.servers, s) })
}

// standing lists what lives in a scope once the change applies, with
// where each runs: what is stored there, less what the change deletes,
// with what it makes and changes. open says the caller reads what is stored
// whatever the change touches.
func (e *Engine) standing(ctx context.Context, tx *store.Tx, items []item, scopeID string, open bool) ([]live, error) {
	stored, err := tx.ListResources(ctx, scopeID, "")
	if err != nil {
		return nil, err
	}
	inChange := map[resource.Ref]*item{}
	for i := range items {
		if items[i].ref.Scope == scopeID {
			inChange[items[i].ref] = &items[i]
		}
	}
	// What is stored and not in the change matters only for what it names,
	// and only if the change touches a kind it can name. Otherwise its spec
	// stays sealed: a rotation opens the services it pins again, and no
	// others (ADR 0022). Alert channels can reference only SMTP connections,
	// so an S3-only connection change never opens stored alert channels (M1, #833).
	named := open
	touchesSMTP := false
	readCacheReplicas := false
	for ref, it := range inChange {
		named = named || e.kinds.Named(ref.Kind)
		user, _ := it.spec.(*resourcev1.DatabaseUser)
		readCacheReplicas = readCacheReplicas || user.GetCacheReplicaSlot() != ""
		if ref.Kind == variable.ConnectionKind {
			before, _ := it.current.(*resourcev1.ConnectionSpec)
			after, _ := it.spec.(*resourcev1.ConnectionSpec)
			if before.GetKind() == resourcev1.LinkKind_LINK_KIND_SMTP || after.GetKind() == resourcev1.LinkKind_LINK_KIND_SMTP {
				touchesSMTP = true
			}
		}
	}
	var out []live
	for _, r := range stored {
		ref := resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}
		if _, ok := inChange[ref]; ok {
			continue
		}
		l := live{ref: ref}
		if named && e.isReferrer(ref.Kind) && (open || ref.Kind != alertChannelKind || touchesSMTP) ||
			readCacheReplicas && ref.Kind == pgreplica.Kind {
			if l.spec, err = e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec); err != nil {
				return nil, err
			}
		}
		placed, err := tx.Placement(ctx, r.ID, r.Revision)
		if err != nil {
			return nil, err
		}
		for _, s := range placed {
			gone, err := serverGone(ctx, tx, s)
			if err != nil {
				return nil, err
			}
			if !gone {
				l.servers = append(l.servers, s)
			}
		}
		out = append(out, l)
	}
	for i := range items {
		it := &items[i]
		if it.ref.Scope == scopeID && it.spec != nil {
			out = append(out, live{ref: it.ref, spec: it.spec, servers: it.servers})
		}
	}
	return out, nil
}

// isReferrer reports a kind whose specs name others.
func (e *Engine) isReferrer(kind resource.Kind) bool {
	t, err := e.kinds.Type(kind)
	if err != nil {
		return false
	}
	_, ok := t.(resource.Referrer)
	return ok
}

// orderByReference puts what a resource names, in the change, before it:
// so what it needs is made first, and taken down last, as deletes run last
// first. Otherwise the proposal's order stays. A route the change only holds
// goes before the service it sends to, so a stranger never reaches what
// restarts held (ADR 0084).
func (e *Engine) orderByReference(items []item) []item {
	items = e.privateFirst(items)
	at := make(map[resource.Ref]int, len(items))
	holds := map[resource.Ref][]int{} // routes only held, by their service
	for i := range items {
		at[items[i].ref] = i
		if r, ok := onlyHolds(&items[i]); ok {
			to := resource.Ref{Kind: "service", Scope: items[i].ref.Scope, Name: r.GetService()}
			holds[to] = append(holds[to], i)
		}
	}
	const visiting, done = 1, 2
	state := make([]int, len(items))
	out := make([]item, 0, len(items))
	var visit func(i int)
	visit = func(i int) {
		if state[i] != 0 {
			return // done, or a cycle, which keeps the proposal's order
		}
		state[i] = visiting
		it := &items[i]
		for _, j := range holds[it.ref] {
			visit(j)
		}
		// A route only held needs nothing first: it closes what it sends to as it is.
		_, held := onlyHolds(it)
		for _, spec := range []proto.Message{it.spec, it.current} {
			if held {
				break
			}
			for _, use := range e.kinds.References(it.ref.Kind, spec) {
				if j, ok := at[resource.Ref{Kind: use.Kind, Scope: it.ref.Scope, Name: use.Name}]; ok {
					visit(j)
				}
			}
		}
		state[i] = done
		out = append(out, *it)
	}
	for i := range items {
		visit(i)
	}
	return out
}

// privateFirst puts what keeps anyone out ahead of the rest of its kind, keeping the
// proposal's order otherwise: a private path is made before the public route above
// it, and as deletes run last first, taken down after it. So when a domain's routes
// move to another server together, neither server serves the path open while the
// change runs (#606's review, L4).
func (e *Engine) privateFirst(items []item) []item {
	keepsOut := func(it *item) bool {
		t, err := e.kinds.Type(it.ref.Kind)
		if err != nil {
			return false
		}
		o, ok := t.(resource.Opener)
		if !ok {
			return false
		}
		spec := it.spec
		if spec == nil {
			spec = it.current
		}
		return spec != nil && o.KeepsOut(spec)
	}
	// Within the places a kind's items have, those that keep anyone out go first, each
	// group in the proposal's order; other kinds keep their places.
	out := slices.Clone(items)
	places := map[resource.Kind][]int{}
	for i := range out {
		places[out[i].ref.Kind] = append(places[out[i].ref.Kind], i)
	}
	for _, at := range places {
		var first, rest []item
		for _, i := range at {
			if keepsOut(&items[i]) {
				first = append(first, items[i])
			} else {
				rest = append(rest, items[i])
			}
		}
		ordered := slices.Concat(first, rest)
		for j := range ordered {
			out[at[j]] = ordered[j]
		}
	}
	return out
}

// onlyHolds reports a route the change only holds: as it was, but answering that it
// isn't open.
func onlyHolds(it *item) (*resourcev1.Route, bool) {
	was, wok := it.current.(*resourcev1.Route)
	now, nok := it.spec.(*resourcev1.Route)
	if !wok || !nok || was.GetHeld() || !now.GetHeld() || now.GetService() == "" {
		return nil, false
	}
	open := proto.CloneOf(now)
	open.Held = false
	return now, proto.Equal(open, was)
}

// isRemovalFailoverDisarm reports whether it is the explicit armed-failover
// standby disarm edit added by RemoveServer for the primary server leaving.
// Non-failover replicas are never edited by RemoveServer, so they return false
// and keep main's refusal behavior (ADR 0137 C4 / D1).
func isRemovalFailoverDisarm(it *item, server string) bool {
	if it == nil || it.removal == nil || it.removal.Server != server {
		return false
	}
	was, okWas := it.current.(*resourcev1.PostgresReplica)
	next, okNext := it.spec.(*resourcev1.PostgresReplica)
	return okWas && okNext && !was.GetPromoted() && !next.GetPromoted() &&
		was.GetAutomaticFailover() && !next.GetAutomaticFailover() &&
		was.GetPrimaryServer() == server
}
