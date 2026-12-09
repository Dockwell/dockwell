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
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// A removal and the links across servers it touches (ADR 0134): it names each it
// would cut as a warning on its plan, which asks for its typed code beside the
// passkey as every removal does; it refuses a move of the apps to a server with no
// working path to a database one reads; and marking an app's server compromised
// gives each database user a link across servers gave an app there a new password,
// ending every session it has open in the same step.

// crossLink is a link, with where its database and its readers run.
type crossLink struct {
	row      *store.Resource
	link     *resourcev1.Link
	dbEnv    string
	dbID     string
	dbServer []string
	readers  map[string][]string // by reader service, its servers
	ids      map[string]string   // by reader service, its ID
}

// crossLinks are the links whose database or readers run on server.
func (e *Engine) crossLinks(ctx context.Context, tx *store.Tx, server string) ([]crossLink, error) {
	rows, err := tx.ListKind(ctx, string(linkKind))
	if err != nil {
		return nil, err
	}
	var out []crossLink
	for i := range rows {
		row := &rows[i]
		l := &resourcev1.Link{}
		if row.Spec == nil || proto.Unmarshal(row.Spec, l) != nil || l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED {
			continue
		}
		c := crossLink{row: row, link: l, dbEnv: cmp.Or(l.GetMeetsEnvironment(), row.Scope), readers: map[string][]string{}, ids: map[string]string{}}
		db, err := tx.GetResource(ctx, string(serviceKind), c.dbEnv, l.GetService())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var names []string
		for _, set := range l.GetSets() {
			names = append(names, set.GetName())
		}
		ids := []string{db.ID}
		readers := map[string]string{}
		if len(names) > 0 {
			uses, err := tx.UsersOf(ctx, row.Scope, "", names...)
			if err != nil {
				return nil, err
			}
			for j := range uses {
				if u := &uses[j]; u.Scope == row.Scope && u.Kind == string(serviceKind) {
					readers[u.ID] = u.Name
					ids = append(ids, u.ID)
				}
			}
		}
		deps, err := tx.LatestDeployments(ctx, ids)
		if err != nil {
			return nil, err
		}
		on := func(id string) []string {
			var out []string
			for j := range deps[id] {
				if d := &deps[id][j]; d.State != store.DeploymentSuperseded && !slices.Contains(out, d.Server) {
					out = append(out, d.Server)
				}
			}
			return out
		}
		c.dbID, c.dbServer = db.ID, on(db.ID)
		for id, name := range readers {
			c.readers[name], c.ids[name] = on(id), id
		}
		if slices.Contains(c.dbServer, server) || slices.ContainsFunc(slices.Collect(maps.Values(c.readers)), func(s []string) bool { return slices.Contains(s, server) }) {
			out = append(out, c)
		}
	}
	return out, nil
}

// apart says a link's readers run on a server other than its database's.
func (c crossLink) apart() bool {
	for _, servers := range c.readers {
		for _, s := range servers {
			if !slices.Contains(c.dbServer, s) {
				return true
			}
		}
	}
	return false
}

// readersOn are the link's readers that run on server, by name.
func (c crossLink) readersOn(server string) []string {
	var out []string
	for name, servers := range c.readers {
		if slices.Contains(servers, server) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// removalLinks are the notes and edits a removal of server takes for the links it
// touches, or a refusal.
func (e *Engine) removalLinks(ctx context.Context, tx *store.Tx, r RemoveServer, apps, name string) ([]Edit, []Note, error) {
	links, err := e.crossLinks(ctx, tx, r.Server)
	if err != nil {
		return nil, nil, err
	}
	serverName := func(id string) string {
		if s, err := tx.GetServer(ctx, id); err == nil {
			return s.Name
		}
		return id
	}
	var edits []Edit
	var notes []Note
	for _, c := range links {
		l := c.link
		db := l.GetService()
		onRemoved := slices.Contains(c.dbServer, r.Server)
		readersHere := c.readersOn(r.Server)
		switch {
		case apps == AppsMove && len(readersHere) > 0 && !slices.Contains(c.dbServer, r.MoveTo) && !onRemoved:
			// The readers move to a server it names, which doesn't go through the
			// scheduler: it has to reach the database.
			for _, dbServer := range c.dbServer {
				if e.meshPeerPath != nil && !e.meshPeerPath(r.MoveTo, dbServer) {
					return nil, nil, fault.New(ErrInvalid, "%s has no working path to %s, so %s would lose %s. Open private network to repair the path, or move the apps to another server",
						serverName(r.MoveTo), serverName(dbServer), readersHere[0], db)
				}
				// Across environments, through a port path both agents keep.
				if c.dbEnv != c.row.Scope {
					for _, server := range []string{r.MoveTo, dbServer} {
						if !e.keepsPaths(server) {
							return nil, nil, fault.New(ErrInvalid, "%s's agent can't keep this link's path, so %s would lose %s. Update the agent on %s, or move the apps to another server",
								serverName(server), readersHere[0], db, serverName(server))
						}
					}
				}
			}
		case onRemoved && apps != AppsMove && c.apart():
			// With the database's and the first reader's IDs, for the note's Move and
			// Use another database (the review's L6).
			elsewhere := c.readersElsewhere(r.Server)
			notes = append(notes, Note{
				Reason: "link_cut", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name},
				Names:   []string{name, joinNames(elsewhere), db, "database", c.dbID, c.ids[firstOf(elsewhere)]},
				Message: fmt.Sprintf("Removing %s cuts the link of %s to %s, which runs there. Move %s first, or use another database for it", name, joinNames(elsewhere), db, db),
			})
		case !onRemoved && len(readersHere) > 0 && apps != AppsMove && !r.Compromised:
			notes = append(notes, Note{
				Reason: "link_cut", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name}, Names: []string{name, joinNames(readersHere), db, "app"},
				Message: fmt.Sprintf("Removing %s cuts the link of %s on it to %s, whose path closes", name, joinNames(readersHere), db),
			})
		}
		if !r.Compromised || onRemoved || len(readersHere) == 0 {
			continue
		}
		if l.GetUser() == "" || database.CacheLink(l.GetEngine()) && l.GetUser() == "default" {
			if database.CacheLink(l.GetEngine()) {
				ref := resource.Ref{Kind: serviceKind, Scope: c.dbEnv, Name: db}
				if !slices.ContainsFunc(notes, func(n Note) bool { return n.Reason == "cache_admin_password_stays" && n.Ref == ref }) {
					notes = append(notes, Note{
						Reason: "cache_admin_password_stays", Ref: ref, Names: []string{name, db, c.dbID},
						Message: fmt.Sprintf("%s may have held the administrator password for %s. Change it from the database page", name, db),
					})
				}
			}
			continue
		}
		// The server held the user's password, sealed to it: it gets a new one,
		// and every session it has open ends with the old.
		if l.GetSetOnce() && !r.RotateSetOnce {
			notes = append(notes, Note{
				Reason: "link_set_once", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name}, Names: []string{joinNames(readersHere), db},
				Message: fmt.Sprintf("%s keeps the password it installed with, so its old password still signs in to %s. Rotate anyway gives it a new one, which cuts %s off until it's given that", joinNames(readersHere), db, joinNames(readersHere)),
			})
			continue
		}
		more, takenOn, err := e.newPassword(ctx, tx, c.dbEnv, l.GetUser())
		if err != nil {
			return nil, nil, err
		}
		apps := joinNames(slices.Sorted(maps.Keys(c.readers)))
		if takenOn {
			// The app brought this user and its password with it: Dockwell never
			// sets it, so the person changes it, in the app and then in its
			// secret (the review's M5).
			notes = append(notes, Note{
				Reason: "link_taken_on", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name},
				// With the first reader's ID, for the note's way to its secret (the
				// re-check's R7).
				Names: []string{name, l.GetUser(), db, apps, c.ids[firstOf(slices.Sorted(maps.Keys(c.readers)))]},
				Message: fmt.Sprintf("%s held the password %s signs in to %s with, which %s brought with it, so Dockwell doesn't change it. Change it in %s, then in its secret",
					name, l.GetUser(), db, apps, apps),
			})
			continue
		}
		if len(more) == 0 {
			continue
		}
		edits = append(edits, more...)
		// An older cache agent still rotates the password. The removal can
		// revoke the server's access even when the database agent needs updating.
		endsCache := database.CacheLink(l.GetEngine()) && len(c.dbServer) > 0 &&
			!slices.ContainsFunc(c.dbServer, func(s string) bool { return !e.revokesCacheSessions(s) })
		ends, words := "ends", "every session it has open ends"
		if l.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL && !endsCache {
			ends, words = "stays", fmt.Sprintf("the sessions it has open keep running until they close, which restarting %s ends", db)
		}
		notes = append(notes, Note{
			Reason: "link_new_password", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name}, Names: []string{name, l.GetUser(), db, apps, ends},
			Message: fmt.Sprintf("%s held the password %s signs in to %s with, so %s gets a new one, and %s. %s on other servers restarts with it. A database server away from the control plane takes it no sooner than it takes %s's revocation",
				name, l.GetUser(), db, l.GetUser(), words, apps, name),
		})
	}
	return edits, notes, nil
}

// readersElsewhere are the link's readers on servers but the one named.
func (c crossLink) readersElsewhere(server string) []string {
	var out []string
	for name, servers := range c.readers {
		if slices.ContainsFunc(servers, func(s string) bool { return s != server }) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// newPassword is a database user's new password, and its sessions ended with the
// old: the secret its password is in, set anew, and the user, which then ends what
// it has open.
func (e *Engine) newPassword(ctx context.Context, tx *store.Tx, env, user string) ([]Edit, bool, error) {
	u, err := e.load(ctx, tx, resource.Ref{Kind: "database.user", Scope: env, Name: user})
	if err != nil {
		return nil, false, err
	}
	spec, ok := u.current.(*resourcev1.DatabaseUser)
	if !ok || spec.GetPassword() == "" {
		return nil, false, nil
	}
	if spec.GetTakenOn() {
		return nil, true, nil
	}
	secret, err := e.load(ctx, tx, resource.Ref{Kind: "secret", Scope: env, Name: spec.GetPassword()})
	if err != nil || secret.current == nil {
		return nil, false, err
	}
	next := proto.CloneOf(spec)
	return []Edit{
		{Ref: secret.ref, Spec: &resourcev1.Secret{Value: rand.Text()}, Base: secret.base},
		{Ref: u.ref, Spec: next, Base: u.base, Servers: slices.Clone(u.placed), endsDatabaseSessions: true},
	}, false, nil
}

// joinNames says names as a person reads them.
func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return "its app"
	case 1:
		return names[0]
	}
	var out strings.Builder
	for i, n := range names {
		switch {
		case i == 0:
		case i == len(names)-1:
			out.WriteString(" and ")
		default:
			out.WriteString(", ")
		}
		out.WriteString(n)
	}
	return out.String()
}

// firstOf is the first of names, or nothing.
func firstOf(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}
