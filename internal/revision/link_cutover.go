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

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
)

// RepointServiceLinks revises the endpoint parts of managed links and lists the
// apps whose pinned variables cause a rollout as part of the change.
func RepointServiceLinks(ctx context.Context, tx *store.Tx, ref resource.Ref, oldAddress, address string, port uint32, promoted string,
	decode func(context.Context, *store.Tx, store.SpecAt, []byte) (proto.Message, error),
) ([]Edit, []Note, error) {
	links, err := tx.ListKind(ctx, "link")
	if err != nil {
		return nil, nil, err
	}
	var edits []Edit
	apps := map[string]bool{}
	values := map[string]*spec.Variable{}
	for i := range links {
		row := &links[i]
		var l spec.Link
		if err := proto.Unmarshal(row.Spec, &l); err != nil {
			return nil, nil, err
		}
		if l.GetService() != ref.Name || cmp.Or(l.GetMeetsEnvironment(), row.Scope) != ref.Scope {
			continue
		}
		if row.Scope != ref.Scope {
			return nil, nil, fault.New(ErrInvalid, "%s links from another environment. Review its private network link before moving %s", row.Name, ref.Name)
		}
		if promoted != "" && l.GetReplicaServer() == promoted {
			l.ReplicaServer = ""
			edits = append(edits, Edit{Ref: resource.Ref{Kind: "link", Scope: row.Scope, Name: row.Name}, Base: row.Revision, Spec: &l})
		}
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
			case spec.LinkPart_LINK_PART_HOST:
				names[name] = address
			case spec.LinkPart_LINK_PART_ADDRESS:
				required[name] = true
				names[name] = ""
				if port != 0 {
					names[name] = fmt.Sprintf("%s:%d", address, port)
				}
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
			urlParts[name] = nil
			for _, part := range value.GetFrom().GetTemplate().GetNames() {
				if !part.GetSecret() {
					key := part.GetName()
					if _, present := names[key]; !present {
						names[key] = ""
					}
					urlParts[name] = append(urlParts[name], key)
				}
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
				switch {
				case v.GetValue() == ref.Name:
					value = address
				case strings.HasPrefix(v.GetValue(), ref.Name+":"):
					value = address + strings.TrimPrefix(v.GetValue(), ref.Name)
				case oldAddress != "" && v.GetValue() == oldAddress:
					value = address
				case oldAddress != "" && strings.HasPrefix(v.GetValue(), oldAddress+":"):
					value = address + strings.TrimPrefix(v.GetValue(), oldAddress)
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
