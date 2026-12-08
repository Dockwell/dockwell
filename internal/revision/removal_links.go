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
	dbServer []string
	readers  map[string][]string // by reader service, its servers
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
		c := crossLink{row: row, link: l, dbEnv: cmp.Or(l.GetMeetsEnvironment(), row.Scope), readers: map[string][]string{}}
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
		c.dbServer = on(db.ID)
		for id, name := range readers {
			c.readers[name] = on(id)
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
			}
		case onRemoved && apps != AppsMove && c.apart():
			notes = append(notes, Note{
				Reason: "link_cut", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name}, Names: []string{name, joinNames(c.readersElsewhere(r.Server)), db, "database"},
				Message: fmt.Sprintf("Removing %s cuts the link of %s to %s, which runs there. Move %s first, or use another database for it", name, joinNames(c.readersElsewhere(r.Server)), db, db),
			})
		case !onRemoved && len(readersHere) > 0 && apps != AppsMove && !r.Compromised:
			notes = append(notes, Note{
				Reason: "link_cut", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name}, Names: []string{name, joinNames(readersHere), db, "app"},
				Message: fmt.Sprintf("Removing %s cuts the link of %s on it to %s, whose path closes", name, joinNames(readersHere), db),
			})
		}
		if !r.Compromised || onRemoved || len(readersHere) == 0 || l.GetUser() == "" {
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
		more, err := e.newPassword(ctx, tx, c.dbEnv, l.GetUser())
		if err != nil {
			return nil, nil, err
		}
		if len(more) == 0 {
			continue
		}
		edits = append(edits, more...)
		notes = append(notes, Note{
			Reason: "link_new_password", Ref: resource.Ref{Kind: linkKind, Scope: c.row.Scope, Name: c.row.Name}, Names: []string{name, l.GetUser(), db, joinNames(slices.Sorted(maps.Keys(c.readers)))},
			Message: fmt.Sprintf("%s held the password %s signs in to %s with, so %s gets a new one, and every session it has open ends. %s on other servers restarts with it. A database server away from the control plane takes it no sooner than it takes %s's revocation",
				name, l.GetUser(), db, l.GetUser(), joinNames(slices.Sorted(maps.Keys(c.readers))), name),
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
func (e *Engine) newPassword(ctx context.Context, tx *store.Tx, env, user string) ([]Edit, error) {
	u, err := e.load(ctx, tx, resource.Ref{Kind: "database.user", Scope: env, Name: user})
	if err != nil {
		return nil, err
	}
	spec, ok := u.current.(*resourcev1.DatabaseUser)
	if !ok || spec.GetPassword() == "" || spec.GetTakenOn() {
		return nil, nil
	}
	secret, err := e.load(ctx, tx, resource.Ref{Kind: "secret", Scope: env, Name: spec.GetPassword()})
	if err != nil || secret.current == nil {
		return nil, err
	}
	next := proto.CloneOf(spec)
	next.EndsSessions = true
	return []Edit{
		{Ref: secret.ref, Spec: &resourcev1.Secret{Value: rand.Text()}, Base: secret.base},
		{Ref: u.ref, Spec: next, Base: u.base, Servers: slices.Clone(u.placed)},
	}, nil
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
