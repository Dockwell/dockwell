// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
)

// RepointServiceLinks revises the endpoint parts of managed links and lists the
// apps whose pinned variables cause a rollout as part of the change (ADR 0134): a
// link that holds the database's private name keeps its values, as the name
// follows the database; one that holds the need's name, in the database's
// environment or another, gets the private name, once; and one that holds an
// address, as a replica's read link does, gets the new address.
func RepointServiceLinks(ctx context.Context, tx *store.Tx, ref resource.Ref, oldAddress, address string, port uint32, promoted string,
	decode func(context.Context, *store.Tx, store.SpecAt, []byte) (proto.Message, error),
) ([]Edit, []Note, error) {
	links, err := tx.ListKind(ctx, "link")
	if err != nil {
		return nil, nil, err
	}
	return repointLinks(ctx, tx, links, ref, oldAddress, address, port, promoted, decode)
}

// UpgradeServiceLinksToPrivateName upgrades non-replica links to ref that still
// hold a short service name, link alias, or literal primary IP address to use
// Link.private_name while the primary is healthy (ADR 0137 section 4 / M11).
// It also returns names of linked apps currently placed exclusively on primaryID
// so the arming plan can warn that those apps stay down with the primary.
func UpgradeServiceLinksToPrivateName(ctx context.Context, tx *store.Tx, ref resource.Ref, primaryAddress, primaryID string,
	decode func(context.Context, *store.Tx, store.SpecAt, []byte) (proto.Message, error),
) ([]Edit, []Note, []string, error) {
	links, err := tx.ListKind(ctx, "link")
	if err != nil {
		return nil, nil, nil, err
	}
	var edits []Edit
	appsUpgraded := map[string]bool{}
	appsOnlyOnPrimary := map[string]bool{}
	values := map[string]*spec.Variable{}
	var private privateNames
	for i := range links {
		row := &links[i]
		var l spec.Link
		if err := proto.Unmarshal(row.Spec, &l); err != nil {
			return nil, nil, nil, err
		}
		if l.GetService() != ref.Name || cmp.Or(l.GetMeetsEnvironment(), row.Scope) != ref.Scope {
			continue
		}
		// Check which apps use this link and whether any run exclusively on primaryID.
		var linkUsers []string
		for _, set := range l.GetSets() {
			kind := variable.VariableKind
			if link.SecretIn(&l, set) {
				kind = variable.SecretKind
			}
			users, err := tx.UsersOf(ctx, row.Scope, string(kind), set.GetName())
			if err != nil {
				return nil, nil, nil, err
			}
			for j := range users {
				u := &users[j]
				if u.Kind == "service" && u.Name != ref.Name {
					linkUsers = append(linkUsers, u.Name)
					if primaryID != "" {
						if dep, derr := tx.GetResource(ctx, "service", row.Scope, u.Name); derr == nil {
							if deps, serr := tx.LatestDeployments(ctx, []string{dep.ID}); serr == nil {
								var activeSrvs []string
								list := deps[dep.ID]
								for k := range list {
									if list[k].State != store.DeploymentSuperseded && !slices.Contains(activeSrvs, list[k].Server) {
										activeSrvs = append(activeSrvs, list[k].Server)
									}
								}
								if len(activeSrvs) == 1 && activeSrvs[0] == primaryID {
									appsOnlyOnPrimary[u.Name] = true
								}
							}
						}
					}
				}
			}
		}
		// Leave read-only replica links and links already holding private_name alone.
		if l.GetReplicaServer() != "" || l.GetPrivateName() != "" {
			continue
		}
		named, err := private.of(ctx, tx, ref, row.Scope)
		if err != nil {
			return nil, nil, nil, err
		}
		alias := row.Name + "-link"
		names := make(map[string]bool)
		required := make(map[string]bool)
		for _, set := range l.GetSets() {
			name := set.GetName()
			kind := variable.VariableKind
			if link.SecretIn(&l, set) {
				kind = variable.SecretKind
			}
			switch set.GetPart() {
			case spec.LinkPart_LINK_PART_HOST, spec.LinkPart_LINK_PART_ADDRESS:
				required[name] = true
				names[name] = true
			case spec.LinkPart_LINK_PART_URL:
				url, err := tx.GetResource(ctx, string(kind), row.Scope, name)
				if errors.Is(err, store.ErrNotFound) && kind == variable.VariableKind {
					url, err = tx.GetResource(ctx, string(variable.SecretKind), row.Scope, name)
				}
				if errors.Is(err, store.ErrNotFound) {
					return nil, nil, nil, fault.New(ErrInvalid, "%s is missing the managed endpoint %s. Review that link", row.Name, name)
				}
				if err != nil {
					return nil, nil, nil, err
				}
				decoded, err := decode(ctx, tx, store.InRevision(url.ID, url.Kind, url.Revision), url.Spec)
				if err != nil {
					return nil, nil, nil, err
				}
				value, ok := decoded.(interface{ GetFrom() *spec.ValueFrom })
				if !ok || value.GetFrom().GetTemplate() == nil {
					return nil, nil, nil, fault.New(ErrInvalid, "%s uses a URL without a managed endpoint. Review that link", row.Name)
				}
				for _, key := range hostNamesOf(set.GetTemplate(), value.GetFrom().GetTemplate()) {
					names[key] = true
				}
			default:
				// Only host, address and URL parts carry endpoints.
			}
		}
		upgraded := false
		for _, name := range slices.Sorted(maps.Keys(names)) {
			r, err := tx.GetResource(ctx, string(variable.VariableKind), row.Scope, name)
			if err != nil {
				return nil, nil, nil, err
			}
			var v spec.Variable
			if err := proto.Unmarshal(r.Spec, &v); err != nil {
				return nil, nil, nil, err
			}
			if v.GetFrom() != nil {
				return nil, nil, nil, fault.New(ErrInvalid, "%s uses a custom endpoint in %s. Review that link before arming failover", row.Name, name)
			}
			host, rest := splitHostPort(v.GetValue())
			if host != ref.Name && host != alias && (primaryAddress == "" || host != primaryAddress) {
				if required[name] {
					return nil, nil, nil, fault.New(ErrInvalid, "%s has an endpoint in %s that cannot be repointed. Review that link", row.Name, name)
				}
				continue
			}
			upgraded = true
			if values[name] == nil {
				v.Value = named + rest
				values[name] = &v
				edits = append(edits, Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: row.Scope, Name: name}, Base: r.Revision, Spec: values[name]})
			}
		}
		if upgraded {
			l.PrivateName = named
			edits = append(edits, Edit{Ref: resource.Ref{Kind: "link", Scope: row.Scope, Name: row.Name}, Base: row.Revision, Spec: &l})
			for _, app := range linkUsers {
				appsUpgraded[app] = true
			}
		}
	}
	var notes []Note
	if len(appsUpgraded) > 0 {
		names := slices.Sorted(maps.Keys(appsUpgraded))
		notes = append(notes, Note{
			Reason: "database_failover_links_upgraded", Ref: ref, Names: names,
			Message: fmt.Sprintf("Switch linked apps %s to %s's private name so they follow automatic failover without restarting.", strings.Join(names, ", "), ref.Name),
		})
	}
	return edits, notes, slices.Sorted(maps.Keys(appsOnlyOnPrimary)), nil
}

// repointLinks is RepointServiceLinks for the links named, of those to ref's
// database.
func repointLinks(ctx context.Context, tx *store.Tx, links []store.Resource, ref resource.Ref, oldAddress, address string, port uint32, promoted string,
	decode func(context.Context, *store.Tx, store.SpecAt, []byte) (proto.Message, error),
) ([]Edit, []Note, error) {
	var edits []Edit
	apps := map[string]bool{}
	values := map[string]*spec.Variable{}
	var private privateNames
	for i := range links {
		row := &links[i]
		var l spec.Link
		if err := proto.Unmarshal(row.Spec, &l); err != nil {
			return nil, nil, err
		}
		if l.GetService() != ref.Name || cmp.Or(l.GetMeetsEnvironment(), row.Scope) != ref.Scope {
			continue
		}
		linkChanged := false
		if promoted != "" && l.GetReplicaServer() == promoted {
			l.ReplicaServer = ""
			linkChanged = true
		}
		// A link that holds the private name keeps its values: the name follows.
		if l.GetPrivateName() != "" {
			if linkChanged {
				edits = append(edits, Edit{Ref: resource.Ref{Kind: "link", Scope: row.Scope, Name: row.Name}, Base: row.Revision, Spec: &l})
			}
			continue
		}
		named, err := private.of(ctx, tx, ref, row.Scope)
		if err != nil {
			return nil, nil, err
		}
		// What a link network on one server answers to: the service, or the link's
		// own name where that's taken beside the app.
		alias := row.Name + "-link"
		tookName := false
		names := make(map[string]string)
		required := make(map[string]bool)
		kinds := make(map[string]resource.Kind)
		urlParts := make(map[string][]string)
		for _, set := range l.GetSets() {
			name := set.GetName()
			kind := variable.VariableKind
			if link.SecretIn(&l, set) {
				kind = variable.SecretKind
			}
			kinds[name] = kind
			switch set.GetPart() {
			case spec.LinkPart_LINK_PART_HOST, spec.LinkPart_LINK_PART_ADDRESS:
				// Each takes the private name where it holds the need's, and the new
				// address where it holds the old one, as read below.
				required[name] = true
				names[name] = ""
			default:
				// Only the endpoint parts change.
			}
			if set.GetPart() != spec.LinkPart_LINK_PART_URL {
				continue
			}
			url, err := tx.GetResource(ctx, string(kind), row.Scope, name)
			if errors.Is(err, store.ErrNotFound) && kind == variable.VariableKind {
				// Some existing ClickHouse links store their URL as a secret even
				// when the original template didn't include a password.
				url, err = tx.GetResource(ctx, string(variable.SecretKind), row.Scope, name)
				kinds[name] = variable.SecretKind
			}
			if errors.Is(err, store.ErrNotFound) {
				return nil, nil, fault.New(ErrInvalid, "%s is missing the managed endpoint %s. Review that link", row.Name, name)
			}
			if err != nil {
				return nil, nil, err
			}
			decoded, err := decode(ctx, tx, store.InRevision(url.ID, url.Kind, url.Revision), url.Spec)
			if err != nil {
				return nil, nil, err
			}
			value, ok := decoded.(interface{ GetFrom() *spec.ValueFrom })
			if !ok || value.GetFrom().GetTemplate() == nil {
				return nil, nil, fault.New(ErrInvalid, "%s uses a URL without a managed endpoint. Review that link", row.Name)
			}
			if l.GetEngine() == spec.LinkEngine_LINK_ENGINE_MONGODB &&
				(isMongoSRV(set.GetTemplate()) || isMongoSRV(value.GetFrom().GetTemplate().GetText())) {
				return nil, nil, fault.New(ErrInvalid, "%s requires DNS SRV records. Use a mongodb:// URL with a host and port before moving the database", row.Name)
			}
			urlParts[name] = nil
			// Only what fills the URL's host is an endpoint (the re-check's R3).
			for _, key := range hostNamesOf(set.GetTemplate(), value.GetFrom().GetTemplate()) {
				if _, present := names[key]; !present {
					names[key] = ""
				}
				urlParts[name] = append(urlParts[name], key)
			}
		}
		repointed := make(map[string]bool)
		for _, name := range slices.Sorted(maps.Keys(names)) {
			value := names[name]
			r, err := tx.GetResource(ctx, string(variable.VariableKind), row.Scope, name)
			if err != nil {
				return nil, nil, err
			}
			var v spec.Variable
			if err := proto.Unmarshal(r.Spec, &v); err != nil {
				return nil, nil, err
			}
			if value == "" {
				host, rest := splitHostPort(v.GetValue())
				switch {
				case host == ref.Name || host == alias:
					value, tookName = named+rest, true
				case address != "" && (oldAddress != "" && host == oldAddress || oldAddress == "" && isAddress(host)):
					value = address + rest
					if rest == "" && port != 0 && kindIsAddress(&l, name) {
						value = fmt.Sprintf("%s:%d", address, port)
					}
				default:
					if required[name] {
						return nil, nil, fault.New(ErrInvalid, "%s has an endpoint in %s that cannot be repointed. Review that link", row.Name, name)
					}
					continue
				}
			}
			if v.GetFrom() != nil {
				return nil, nil, fault.New(ErrInvalid, "%s uses a custom endpoint in %s. Review that link before moving", row.Name, name)
			}
			repointed[name] = true
			if values[name] == nil {
				v.Value = value
				values[name] = &v
				edits = append(edits, Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: row.Scope, Name: name}, Base: r.Revision, Spec: values[name]})
			}
		}
		if tookName {
			l.PrivateName, linkChanged = named, true
		}
		if linkChanged {
			edits = append(edits, Edit{Ref: resource.Ref{Kind: "link", Scope: row.Scope, Name: row.Name}, Base: row.Revision, Spec: &l})
		}
		if promoted == "" {
			for _, name := range slices.Sorted(maps.Keys(urlParts)) {
				if !slices.ContainsFunc(urlParts[name], func(part string) bool { return repointed[part] }) {
					return nil, nil, fault.New(ErrInvalid, "%s has a URL in %s without a repointable endpoint. Review that link", row.Name, name)
				}
			}
		}
		for _, set := range l.GetSets() {
			users, err := tx.UsersOf(ctx, row.Scope, string(kinds[set.GetName()]), set.GetName())
			if err != nil {
				return nil, nil, err
			}
			for i := range users {
				user := &users[i]
				if user.Kind == "service" && user.Name != ref.Name {
					apps[user.Name] = true
				}
			}
		}
	}
	var notes []Note
	if len(apps) > 0 {
		names := slices.Sorted(maps.Keys(apps))
		notes = append(notes, Note{
			Reason: "fleet_move_links", Ref: ref, Names: names,
			Message: fmt.Sprintf("Repoint and restart linked apps %s so they use the service on its destination server", strings.Join(names, ", ")),
		})
	}
	return edits, notes, nil
}

// splitHostPort is a value's host and what follows it, ":5432" or "".
func splitHostPort(value string) (string, string) {
	if i := strings.LastIndexByte(value, ':'); i > 0 && !strings.Contains(value[:i], ":") {
		return value[:i], value[i:]
	}
	return value, ""
}

// isAddress says a host is an IP address, as a link that holds one has.
func isAddress(host string) bool {
	_, err := netip.ParseAddr(host)
	return err == nil
}

// kindIsAddress says a name a link sets holds its address, host and port.
func kindIsAddress(l *spec.Link, name string) bool {
	return slices.ContainsFunc(l.GetSets(), func(s *spec.LinkSet) bool {
		return s.GetName() == name && s.GetPart() == spec.LinkPart_LINK_PART_ADDRESS
	})
}

// privateNames are a database's private names, as a link from an environment holds
// it: its service and environment from its own, with its project too from another
// (ADR 0121, 0134), read once.
type privateNames struct {
	env, project string
	// items are the change's, whose environment and project an install makes in
	// the same change as the database it names (ADR 0134).
	items []item
}

func (p *privateNames) of(ctx context.Context, tx *store.Tx, ref resource.Ref, from string) (string, error) {
	if p.env == "" {
		env, err := p.named(ctx, tx, ref.Scope)
		if err != nil {
			return "", err
		}
		project, err := p.named(ctx, tx, env.Scope)
		if err != nil {
			return "", err
		}
		p.env, p.project = env.Name, project.Name
	}
	if from == ref.Scope {
		return mesh.DNSName(ref.Name, p.env), nil
	}
	return mesh.LinkedDNSName(ref.Name, p.env, p.project), nil
}

// named is the scope of ID id as the change leaves it: one the change makes, or
// as stored.
func (p *privateNames) named(ctx context.Context, tx *store.Tx, id string) (resource.Ref, error) {
	for i := range p.items {
		if p.items[i].id == id {
			return p.items[i].ref, nil
		}
	}
	r, err := tx.GetResourceByID(ctx, id)
	if err != nil {
		return resource.Ref{}, err
	}
	return resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}, nil
}

// remoteLinkReaders pairs each reader of a managed link with the servers that
// will be away from the database after an endpoint move.
func remoteLinkReaders(ctx context.Context, tx *store.Tx, row *store.Resource, l *spec.Link, target, databaseID string) (map[string][]string, error) {
	var names []string
	for _, set := range l.GetSets() {
		names = append(names, set.GetName())
	}
	if len(names) == 0 {
		return nil, nil
	}
	uses, err := tx.UsersOf(ctx, row.Scope, "", names...)
	if err != nil {
		return nil, err
	}
	readers := map[string]string{}
	for i := range uses {
		if u := &uses[i]; u.Scope == row.Scope && u.Kind == "service" && u.ID != databaseID {
			readers[u.ID] = u.Name
		}
	}
	if len(readers) == 0 {
		return nil, nil
	}
	deps, err := tx.LatestDeployments(ctx, slices.Collect(maps.Keys(readers)))
	if err != nil {
		return nil, err
	}
	away := map[string][]string{}
	for id, reader := range readers {
		for i := range deps[id] {
			d := &deps[id][i]
			if d.State != store.DeploymentSuperseded && d.Server != target {
				away[reader] = append(away[reader], d.Server)
			}
		}
		if servers, ok := away[reader]; ok {
			slices.Sort(servers)
		}
	}
	return away, nil
}

// CacheMoveReaderError identifies the app that must move before its cache.
type CacheMoveReaderError struct {
	Reader, ReaderID, Environment string
	Target, TargetID, Cache       string
}

func (e *CacheMoveReaderError) Error() string {
	return fmt.Sprintf("%s signs in to %s as its administrator. Moving the cache would send that password across servers in clear text. Move %s to %s first",
		e.Reader, e.Cache, e.Reader, e.Target)
}

func (*CacheMoveReaderError) Unwrap() error { return ErrInvalid }

// cacheCutoverProblems checks a remote cache link at its new primary. A
// fleet move refuses these problems, and a promotion discloses them.
func cacheCutoverProblems(ctx context.Context, tx *store.Tx, env string, l *spec.Link, ref resource.Ref, app *spec.Container,
	databaseID, targetName string, revokesSessions bool,
) ([]Note, error) {
	var notes []Note
	if why := cacheTopologyRefusal(ctx, tx, l.GetEngine(), ref, databaseID, app); why != "" {
		notes = append(notes, Note{Reason: "promotion_cache_topology", Ref: ref, Message: why, Names: []string{ref.Name}})
	}
	if why := cacheSessionRefusal(revokesSessions, ref, targetName); why != "" {
		notes = append(notes, Note{Reason: "promotion_cache_agent", Ref: ref, Message: why, Names: []string{targetName}})
	}
	if env != ref.Scope && !cacheDefaultUser(l) {
		account, err := tx.GetResource(ctx, string(database.UserKind), ref.Scope, l.GetUser())
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		var u spec.DatabaseUser
		if account.Spec != nil {
			if err := proto.Unmarshal(account.Spec, &u); err != nil {
				return nil, err
			}
		}
		if !scopedCacheUser(&u, ref) {
			notes = append(notes, Note{Reason: "promotion_cache_scope", Ref: ref, Message: cacheUserRefusal(ref), Names: []string{ref.Name}})
		}
	}
	return notes, nil
}

// readersReach refuses a move if the remote readers can't use the target.
func (e *Engine) readersReach(ctx context.Context, tx *store.Tx, l *spec.Link, readers map[string][]string, target, dbName string, across bool) error {
	name := func(id string) string {
		if s, err := tx.GetServer(ctx, id); err == nil {
			return s.Name
		}
		return id
	}
	for _, reader := range slices.Sorted(maps.Keys(readers)) {
		for _, server := range readers[reader] {
			if e.meshPeerPath != nil && !e.meshPeerPath(server, target) {
				return fault.New(ErrInvalid, "%s has no working path to %s, so %s would lose %s. Open private network to repair the path, or pick another server",
					name(server), name(target), reader, dbName)
			}
			if l.GetEngine() == spec.LinkEngine_LINK_ENGINE_CLICKHOUSE && !l.GetDedicatedUser() {
				return fault.New(ErrInvalid, "connect %s to %s with a dedicated ClickHouse user before moving the database", reader, dbName)
			}
			if !across && database.LinkChecksInEnvironment(l.GetEngine()) && !e.checksPortsInEnvironment(server) {
				return fault.New(ErrInvalid, "the agent on %s can't check this link. Update it before moving %s", name(server), dbName)
			}
			// Across environments, through a port path both agents keep.
			for _, end := range []string{server, target} {
				if across && !e.keepsPaths(end) {
					return fault.New(ErrInvalid, "%s's agent can't keep this link's path, so %s would lose %s. Update the agent on %s, or pick another server",
						name(end), reader, dbName, name(end))
				}
			}
		}
	}
	return nil
}

// ReadersAway are notes for each server a reader of a link to ref runs on that has
// no working path to target, where a promotion puts the database: a warning, never
// a refusal, as a person may need to promote in an emergency (ADR 0134). path says
// whether one server reaches another.
func ReadersAway(ctx context.Context, tx *store.Tx, ref resource.Ref, databaseID, target string, path func(from, to string) bool,
	cache *spec.Container, revokesSessions bool,
) ([]Note, error) {
	links, err := tx.ListKind(ctx, "link")
	if err != nil {
		return nil, err
	}
	name := func(id string) string {
		if s, err := tx.GetServer(ctx, id); err == nil {
			return s.Name
		}
		return id
	}
	var out []Note
	for i := range links {
		row := &links[i]
		var l spec.Link
		if row.Spec == nil || proto.Unmarshal(row.Spec, &l) != nil || l.GetService() != ref.Name || cmp.Or(l.GetMeetsEnvironment(), row.Scope) != ref.Scope {
			continue
		}
		readers, err := remoteLinkReaders(ctx, tx, row, &l, target, databaseID)
		if err != nil {
			return nil, err
		}
		if database.CacheLink(l.GetEngine()) && len(readers) > 0 {
			targetName := name(target)
			problems, err := cacheCutoverProblems(ctx, tx, row.Scope, &l, ref, cache, databaseID, targetName, revokesSessions)
			if err != nil {
				return nil, err
			}
			for i := range problems {
				note := &problems[i]
				if !slices.ContainsFunc(out, func(n Note) bool { return n.Reason == note.Reason && n.Ref == note.Ref }) {
					out = append(out, *note)
				}
			}
			if cacheDefaultUser(&l) {
				for _, reader := range slices.Sorted(maps.Keys(readers)) {
					app, err := tx.GetResource(ctx, string(serviceKind), row.Scope, reader)
					if err != nil {
						return nil, err
					}
					out = append(out, Note{
						Reason: "promotion_cache_admin_password", Ref: ref,
						Names: []string{reader, app.ID, row.Scope, ref.Name, targetName, target},
						Message: fmt.Sprintf("%s will send the administrator password for %s across each server's bridge in clear text. The promotion can go ahead. Give %s its own cache user or move it to %s",
							reader, ref.Name, reader, targetName),
					})
				}
			} else {
				out = appendLinkPasswordNote(out, linkPasswordNote(ref, &l))
			}
		}
		for _, reader := range slices.Sorted(maps.Keys(readers)) {
			for _, server := range readers[reader] {
				if path(server, target) {
					continue
				}
				out = append(out, Note{
					Reason: "promotion_no_path", Ref: ref, Names: []string{reader, name(server), name(target), ref.Name},
					Message: fmt.Sprintf("%s on %s has no working path to %s, so it loses %s", reader, name(server), name(target), ref.Name),
				})
			}
		}
	}
	return out, nil
}
