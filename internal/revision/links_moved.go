// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// A move to another environment or project changes a service's private name,
// which names its environment, and its project from another (ADR 0121, 0134). So
// a link the move takes, or that follows the database it moves, and that holds a
// private name, takes the one its database has where it ends up, in the move's
// own change, with every value made from it and the link network's name for it.
// One that ends up across environments is carried only as a port path is, for a
// PostgreSQL pinned where it serves.

// renameMovedLinks gives each link among edits that holds a private name the one
// its database has after the move, and adds or changes the values and the link
// network that hold the old one; or says what holds the move back.
func (e *Engine) renameMovedLinks(ctx context.Context, tx *store.Tx, tree scope.Tree, ask AppMove, edits []Edit) ([]Edit, []MoveBlock, error) {
	names := func(env string) (string, string) {
		for i := range tree.Projects {
			for _, en := range tree.Projects[i].Environments {
				if en.ID == env {
					return en.Name, tree.Projects[i].Name
				}
			}
		}
		if env == ask.To && ask.NewProject != "" {
			return scope.DefaultEnvironment, ask.NewProject
		}
		return "", ""
	}
	var blocks []MoveBlock
	n := len(edits)
	for i := range n {
		l, ok := edits[i].Spec.(*resourcev1.Link)
		if !ok || l.GetPrivateName() == "" {
			continue
		}
		env, linkName := edits[i].Ref.Scope, edits[i].Ref.Name
		dbEnv := cmp.Or(l.GetMeetsEnvironment(), env)
		envName, projectName := names(dbEnv)
		if envName == "" {
			continue
		}
		next := mesh.DNSName(l.GetService(), envName)
		if dbEnv != env {
			next = mesh.LinkedDNSName(l.GetService(), envName, projectName)
		}
		old := l.GetPrivateName()
		if next == old {
			continue
		}
		// The database itself moves, named or taken along with its app (the third
		// check's C1), out of its environment or into the link's own (the fourth
		// check's D5): it has a new address only once it runs there, which a reader
		// on another server can't reach, so the move waits for that reader to run
		// beside it. The block names the reader, whose placement is a step away (C9).
		if dbEnv == ask.To {
			reader, server, err := e.readersAway(ctx, tx, env, l, resource.Ref{Kind: serviceKind, Scope: ask.From, Name: l.GetService()})
			if err != nil {
				return nil, nil, err
			}
			if reader != "" {
				db := l.GetService()
				blocks = append(blocks, MoveBlock{
					Ref: resource.Ref{Kind: serviceKind, Scope: env, Name: reader},
					Why: fmt.Sprintf("%s on %s reads %s over the private network, and moving %s to %s gives it a new address, which %s can't reach from %s. Run %s beside %s first, then move %s",
						reader, server, db, db, envName, reader, server, reader, db, db),
				})
				continue
			}
		}
		renamed := proto.CloneOf(l)
		renamed.PrivateName = next
		edits[i].Spec = renamed
		if dbEnv != env || database.LinkChecksInEnvironment(l.GetEngine()) {
			pin, err := e.pinForMove(ctx, tx, ask, edits, l, resource.Ref{Kind: serviceKind, Scope: dbEnv, Name: l.GetService()}, linkName)
			if err != nil {
				return nil, nil, err
			}
			edits = append(edits, pin...)
		}
		// The values made from it: what the link sets as a host or an address, and
		// what a URL it sets is made from.
		var hosts []string
		for _, set := range l.GetSets() {
			switch set.GetPart() {
			case resourcev1.LinkPart_LINK_PART_HOST, resourcev1.LinkPart_LINK_PART_ADDRESS:
				hosts = append(hosts, set.GetName())
			case resourcev1.LinkPart_LINK_PART_URL:
				url, err := e.movedSpec(ctx, tx, edits, resource.Ref{Kind: variable.VariableKind, Scope: env, Name: set.GetName()})
				if err != nil {
					return nil, nil, err
				}
				if url == nil {
					if url, err = e.movedSpec(ctx, tx, edits, resource.Ref{Kind: variable.SecretKind, Scope: env, Name: set.GetName()}); err != nil {
						return nil, nil, err
					}
				}
				if v, ok := url.(interface{ GetFrom() *resourcev1.ValueFrom }); ok {
					hosts = append(hosts, hostNamesOf(set.GetTemplate(), v.GetFrom().GetTemplate())...)
				}
			default:
			}
		}
		for _, name := range hosts {
			ref := resource.Ref{Kind: variable.VariableKind, Scope: env, Name: name}
			var err error
			if edits, err = e.rewriteMoved(ctx, tx, edits, ref, func(m proto.Message) (proto.Message, bool) {
				v, ok := m.(*resourcev1.Variable)
				if !ok || v.GetFrom() != nil {
					return nil, false
				}
				host, rest := splitHostPort(v.GetValue())
				if host != old {
					return nil, false
				}
				out := proto.CloneOf(v)
				out.Value = next + rest
				return out, true
			}); err != nil {
				return nil, nil, err
			}
		}
		netRef := resource.Ref{Kind: "network", Scope: env, Name: linkName + "-link"}
		var err error
		if edits, err = e.rewriteMoved(ctx, tx, edits, netRef, func(m proto.Message) (proto.Message, bool) {
			nw, ok := m.(*resourcev1.Network)
			if !ok {
				return nil, false
			}
			out := proto.CloneOf(nw)
			changed := false
			for _, member := range out.GetMembers() {
				if member.GetService() == l.GetService() && (member.GetAlias() == old || member.GetAlias() == l.GetService()) {
					member.Alias, changed = next, true
				}
			}
			return out, changed
		}); err != nil {
			return nil, nil, err
		}
	}
	return edits, blocks, nil
}

// movedSpec is ref's spec after the move: as an edit among edits has it, or as
// stored, or nil.
func (e *Engine) movedSpec(ctx context.Context, tx *store.Tx, edits []Edit, ref resource.Ref) (proto.Message, error) {
	if i := slices.IndexFunc(edits, func(ed Edit) bool { return ed.Ref == ref }); i >= 0 {
		return edits[i].Spec, nil
	}
	if !e.runsKind(ref.Kind) {
		return nil, nil
	}
	it, err := e.load(ctx, tx, ref)
	if err != nil {
		return nil, err
	}
	return it.current, nil
}

// runsKind says this install runs kind: one it doesn't has nothing a move changes.
func (e *Engine) runsKind(kind resource.Kind) bool {
	_, err := e.kinds.Type(kind)
	return err == nil
}

// rewriteMoved changes ref's spec after the move by fn: the edit among edits that
// makes it, or a new edit of it as stored.
func (e *Engine) rewriteMoved(ctx context.Context, tx *store.Tx, edits []Edit, ref resource.Ref, fn func(proto.Message) (proto.Message, bool)) ([]Edit, error) {
	if !e.runsKind(ref.Kind) {
		return edits, nil // a kind this install doesn't run has none to change
	}
	if i := slices.IndexFunc(edits, func(ed Edit) bool { return ed.Ref == ref }); i >= 0 {
		if edits[i].Spec == nil {
			return edits, nil
		}
		if next, ok := fn(edits[i].Spec); ok {
			edits[i].Spec = next
		}
		return edits, nil
	}
	it, err := e.load(ctx, tx, ref)
	if err != nil || it.current == nil {
		return edits, err
	}
	if next, ok := fn(it.current); ok {
		edits = append(edits, Edit{Ref: ref, Spec: next, Base: it.base})
	}
	return edits, nil
}

// pinForMove is the database's pin, where a link the move takes across
// environments, with a private name, needs its port path: as the move leaves it,
// or at the address its server reports it serving at. What the private network
// doesn't carry, or can't pin yet, holds the move back with why.
func (e *Engine) pinForMove(ctx context.Context, tx *store.Tx, ask AppMove, edits []Edit, l *resourcev1.Link, db resource.Ref, linkName string) ([]Edit, error) {
	// The database itself moves: its readers run beside it, which reach it on its
	// link network, and need no pin (the re-check's R2); one elsewhere held the
	// move back above.
	if db.Scope == ask.To {
		return nil, nil
	}
	if l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE && !l.GetDedicatedUser() {
		return nil, fault.New(ErrInvalid, "connect the app to %s with a dedicated ClickHouse user before moving it away", db.Name)
	}
	if !database.LinkCarriesAcross(l.GetEngine()) {
		return nil, fault.New(ErrInvalid, "the move leaves link %s meeting %s, a %s, from another environment on another server, which the private network doesn't carry. Move %s with it",
			linkName, db.Name, engineName(l.GetEngine()), db.Name)
	}
	spec, err := e.movedSpec(ctx, tx, edits, db)
	if err != nil {
		return nil, err
	}
	svc, ok := spec.(*resourcev1.Service)
	if !ok || svc.GetApp() == nil {
		return nil, fault.New(ErrInvalid, "the move leaves link %s meeting %s, which isn't there. Move it with the app", linkName, db.Name)
	}
	r, err := tx.GetResource(ctx, string(db.Kind), db.Scope, db.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if topology, err := mongoLinkTopology(ctx, tx, l.GetEngine(), r.ID, r.Revision, svc.GetApp()); err != nil {
		return nil, err
	} else if topology != "" {
		return nil, fault.New(ErrInvalid, "%s %s. %s, or move %s with the app", db.Name, topology, database.MongoStandaloneLink, db.Name)
	}
	if svc.GetApp().GetPostgresPrimaryAddress() != "" {
		return nil, nil
	}
	on, err := tx.Placement(ctx, r.ID, r.Revision)
	if err != nil {
		return nil, err
	}
	address := ""
	if e.meshAddress != nil && len(on) == 1 {
		address = e.meshAddress(on[0], db.Scope, db.Name)
	}
	if address == "" {
		return nil, fault.New(ErrInvalid, "the move leaves link %s meeting %s from another environment, and %s's server hasn't reported where it serves, which its path needs. Try again in a minute, or move %s with it",
			linkName, db.Name, db.Name, db.Name)
	}
	pinned := proto.CloneOf(svc)
	pinned.GetApp().PostgresPrimaryAddress = address
	if i := slices.IndexFunc(edits, func(ed Edit) bool { return ed.Ref == db }); i >= 0 {
		edits[i].Spec = pinned
		return nil, nil
	}
	return []Edit{{Ref: db, Spec: pinned, Base: r.Revision}}, nil
}

// readersAway names the first reader of link l in env that runs on a server db,
// as stored, doesn't, and that server, by name, or nothing.
func (e *Engine) readersAway(ctx context.Context, tx *store.Tx, env string, l *resourcev1.Link, db resource.Ref) (reader, server string, err error) {
	r, err := tx.GetResource(ctx, string(db.Kind), db.Scope, db.Name)
	if errors.Is(err, store.ErrNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	on, err := tx.Placement(ctx, r.ID, r.Revision)
	if err != nil {
		return "", "", err
	}
	services, err := tx.ListResources(ctx, env, string(serviceKind))
	if err != nil {
		return "", "", err
	}
	for i := range services {
		s := &services[i]
		if s.Spec == nil {
			continue
		}
		msg, err := e.decode(ctx, tx, store.InRevision(s.ID, s.Kind, s.Revision), s.Spec)
		if err != nil {
			return "", "", err
		}
		svc, ok := msg.(*resourcev1.Service)
		if !ok || !readsLink(svc, l) {
			continue
		}
		placed, err := tx.Placement(ctx, s.ID, s.Revision)
		if err != nil {
			return "", "", err
		}
		for _, id := range placed {
			if !slices.Contains(on, id) {
				name := id
				if srv, err := tx.GetServer(ctx, id); err == nil {
					name = srv.Name
				}
				return s.Name, name, nil
			}
		}
	}
	return "", "", nil
}
