// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/store"
)

// Ends that come together (ADR 0134): on its database's own server a reader of a
// link across environments reaches the database on the link network, where the
// database answers to the link's private name; no port path joins two bridges of
// one server. A link made across servers, by an install or Connect, has no link
// network, so the change that first puts a reader beside its database, as a
// drain, a scale, a placement, a recovery, a removal's move or the database's own
// move does, makes it, or places it there, and has the reader join it.

// linkTogether says why a link network joins a change: a reader the change puts
// beside its database, on servers.
type linkTogether struct {
	app, database string
	servers       []string
}

// withLinksTogether adds, for each reader of a link across environments with the
// private name that the change places on its database's server, or whose database
// it moves onto the reader's, the link network there, answering to the private
// name, and the reader joining it.
func (e *Engine) withLinksTogether(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool) ([]item, error) {
	n := len(items)
	for i := range n {
		if items[i].ref.Kind != serviceKind || items[i].spec == nil {
			continue
		}
		var err error
		if items, err = e.togetherAsReader(ctx, tx, items, named, i); err != nil {
			return items, err
		}
	}
	// A database the change places on servers its readers run on, as a move does:
	// those readers join too, though the change doesn't touch them otherwise.
	for i := range n {
		db := items[i]
		if db.ref.Kind != serviceKind || db.spec == nil || len(slices.DeleteFunc(slices.Clone(db.servers), func(s string) bool { return slices.Contains(db.placed, s) })) == 0 {
			continue
		}
		readers, err := e.readersOf(ctx, tx, items, db.ref)
		if err != nil {
			return items, err
		}
		for _, r := range readers {
			if slices.ContainsFunc(items, func(o item) bool { return o.ref == r }) {
				continue // a reader the change places is seen above
			}
			x, err := e.load(ctx, tx, r)
			if err != nil {
				return items, err
			}
			if x.current == nil || !slices.ContainsFunc(x.placed, func(s string) bool { return slices.Contains(db.servers, s) }) {
				continue
			}
			x.spec, x.servers = x.current, slices.Clone(x.placed)
			if x.encoded, err = resource.Encode(x.spec); err != nil {
				return items, err
			}
			named[r] = true
			items = append(items, x)
			if items, err = e.togetherAsReader(ctx, tx, items, named, len(items)-1); err != nil {
				return items, err
			}
		}
	}
	return items, nil
}

// togetherAsReader has the service at items[i] join each of its links' networks
// on the servers it shares with the link's database.
func (e *Engine) togetherAsReader(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool, i int) ([]item, error) {
	it := &items[i]
	svc, ok := it.spec.(*resourcev1.Service)
	if !ok || svc.GetApp() == nil {
		return items, nil
	}
	links, err := e.linksAfter(ctx, tx, items, it.ref.Scope)
	if err != nil {
		return items, err
	}
	for _, linkName := range slices.Sorted(maps.Keys(links)) {
		l := links[linkName]
		if l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED || l.GetReplicaServer() != "" || l.GetPrivateName() == "" ||
			l.GetMeetsEnvironment() == "" || l.GetMeetsEnvironment() == it.ref.Scope || !readsLink(svc, l) {
			continue
		}
		db := resource.Ref{Kind: serviceKind, Scope: l.GetMeetsEnvironment(), Name: l.GetService()}
		on, err := e.runsOn(ctx, tx, items, db)
		if err != nil {
			return items, err
		}
		beside := slices.DeleteFunc(slices.Clone(it.servers), func(s string) bool { return !slices.Contains(on, s) })
		if len(beside) == 0 {
			continue
		}
		netName := linkName + "-link"
		netRef := resource.Ref{Kind: network.Kind, Scope: it.ref.Scope, Name: netName}
		spec, err := e.specAfter(ctx, tx, items, netRef)
		if err != nil {
			return items, err
		}
		placed, err := e.runsOn(ctx, tx, items, netRef)
		if err != nil {
			return items, err
		}
		want := slices.Clone(placed)
		for _, s := range beside {
			if !slices.Contains(want, s) {
				want = append(want, s)
			}
		}
		slices.Sort(want)
		var next *resourcev1.Network
		switch nw, ok := spec.(*resourcev1.Network); {
		case !ok || nw == nil:
			subnet, err := e.freeLinkSubnet(ctx, tx, items)
			if err != nil {
				return items, err
			}
			next = &resourcev1.Network{Internal: true, Subnet: subnet, Members: []*resourcev1.NetworkMember{
				{Environment: db.Scope, Service: db.Name, Alias: l.GetPrivateName()},
			}}
		default:
			if !linkNetwork(nw, it.ref.Scope) {
				return items, fault.New(ErrInvalid, "%s has a network %s already, which isn't its link's, so it can't reach %s beside it. Rename that network, then plan this again",
					it.ref.Name, netName, db.Name)
			}
			var changed bool
			if next, changed = aliasAs(nw, db, l.GetPrivateName()); !changed && slices.Equal(want, placed) {
				next = nil
			}
		}
		if next != nil {
			if items, err = e.withEdits(ctx, tx, items, named, []Edit{{Ref: netRef, Spec: next, Base: e.baseOf(ctx, tx, items, netRef), Servers: want}}, func(x *item) {
				x.together = &linkTogether{app: items[i].ref.Name, database: db.Name, servers: beside}
				if !slices.Equal(x.servers, want) {
					x.servers = want
				}
			}); err != nil {
				return items, err
			}
		}
		it = &items[i]
		if !slices.Contains(svc.GetApp().GetNetworks(), netName) {
			joined := proto.CloneOf(svc)
			joined.GetApp().Networks = append(joined.GetApp().Networks, netName)
			it.spec, svc = joined, joined
			if it.encoded, err = resource.Encode(it.spec); err != nil {
				return items, err
			}
		}
	}
	return items, nil
}

// readersOf are the services of other environments that read a link to db, by
// the links as the change leaves them.
func (e *Engine) readersOf(ctx context.Context, tx *store.Tx, items []item, db resource.Ref) ([]resource.Ref, error) {
	rows, err := tx.ListKind(ctx, string(linkKind))
	if err != nil {
		return nil, err
	}
	envs := map[string]bool{}
	for i := range rows {
		if rows[i].Scope != db.Scope {
			envs[rows[i].Scope] = true
		}
	}
	for i := range items {
		if items[i].ref.Kind == linkKind && items[i].ref.Scope != db.Scope {
			envs[items[i].ref.Scope] = true
		}
	}
	var out []resource.Ref
	for _, env := range slices.Sorted(maps.Keys(envs)) {
		links, err := e.linksAfter(ctx, tx, items, env)
		if err != nil {
			return nil, err
		}
		// Only an environment with a link to db has readers of it: no other's
		// services are read (the re-check's nit).
		maps.DeleteFunc(links, func(_ string, l *resourcev1.Link) bool {
			return l.GetService() != db.Name || l.GetMeetsEnvironment() != db.Scope || l.GetPrivateName() == ""
		})
		if len(links) == 0 {
			continue
		}
		services, err := tx.ListResources(ctx, env, string(serviceKind))
		if err != nil {
			return nil, err
		}
		for _, l := range links {
			for k := range services {
				ref := resource.Ref{Kind: serviceKind, Scope: env, Name: services[k].Name}
				spec, err := e.specAfter(ctx, tx, items, ref)
				if err != nil {
					return nil, err
				}
				if svc, ok := spec.(*resourcev1.Service); ok && readsLink(svc, l) && !slices.Contains(out, ref) {
					out = append(out, ref)
				}
			}
		}
	}
	return out, nil
}

// freeLinkSubnet is a /29 for a link network that no network on record, or in the
// change, has.
func (e *Engine) freeLinkSubnet(ctx context.Context, tx *store.Tx, items []item) (string, error) {
	rows, err := tx.ListKind(ctx, string(network.Kind))
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for i := range rows {
		if rows[i].Spec == nil {
			continue
		}
		msg, err := e.decode(ctx, tx, store.InRevision(rows[i].ID, rows[i].Kind, rows[i].Revision), rows[i].Spec)
		if err != nil {
			return "", err
		}
		if nw, ok := msg.(*resourcev1.Network); ok && nw.GetSubnet() != "" {
			taken[nw.GetSubnet()] = true
		}
	}
	for i := range items {
		if nw, ok := items[i].spec.(*resourcev1.Network); ok && nw.GetSubnet() != "" {
			taken[nw.GetSubnet()] = true
		}
	}
	if p := network.FreeLinkSubnet(taken); p != "" {
		return p, nil
	}
	return "", fault.New(ErrInvalid, "every network Dockwell keeps addresses for links is taken. Remove a link you don't use, then plan this again")
}

// togetherNote says a reader joins its database's link network beside it.
func (e *Engine) togetherNote(ctx context.Context, it *item) (Note, error) {
	a := it.together
	names, err := e.serverNames(ctx, a.servers)
	if err != nil {
		return Note{}, err
	}
	on := human.List(namesOf(names, a.servers))
	return Note{
		Reason: "link_together", Ref: it.ref, Names: []string{a.app, on, a.database, it.ref.Name},
		Message: fmt.Sprintf("%s runs on %s beside %s, so it reaches %s there on the link network %s, by the same private name", a.app, on, a.database, a.database, it.ref.Name),
	}, nil
}
