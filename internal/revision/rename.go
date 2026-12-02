// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

const projectKind resource.Kind = "project"

// ErrRenameTakesSteps is a change that would name a server by its ID and also
// do something on a server, which naming it never should.
var ErrRenameTakesSteps = errors.New("naming a server by its ID would change what a server runs")

// KeepServerNamed keeps what names a server by its name right as the server is
// renamed from was to now (ADR 0128). Every change keeps a build server by its ID
// (nameBuilders), but a project or a service saved before that may hold its name,
// so each that names it was names it by its ID instead, in a change of by's that
// takes no step on any server, as only the control plane reads it. With nothing
// that names it, it makes no change.
func (e *Engine) KeepServerNamed(ctx context.Context, serverID, was, now string, by By) error {
	var edits []Edit
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, kind := range []resource.Kind{projectKind, serviceKind} {
			rows, err := tx.ListKind(ctx, string(kind))
			if err != nil {
				return err
			}
			for _, r := range rows {
				current, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				if namedBuildServer(current) != was {
					continue
				}
				it, err := e.load(ctx, tx, resource.Ref{Kind: kind, Scope: r.Scope, Name: r.Name})
				if err != nil {
					return err
				}
				next := proto.Clone(it.current)
				switch s := next.(type) {
				case *spec.Project:
					s.BuildServer = &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: serverID}}
				case *spec.Service:
					s.Build.BuildServer = &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: serverID}}
				}
				edits = append(edits, Edit{Ref: it.ref, Spec: next, Servers: it.placed, Base: it.base, NamesBuilder: true})
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("can't read which build settings name %s: %w", was, err)
	}
	if len(edits) == 0 {
		return nil
	}
	plan, err := e.Propose(ctx, Proposal{
		Actor: by.Actor, Via: by.Via, Edits: edits,
		Summary: fmt.Sprintf("Build settings name %s by its ID, for its rename to %s", was, now),
	})
	if err != nil {
		return err
	}
	for _, s := range plan.Servers {
		for i := range s.Steps {
			if s.Steps[i].Action != resource.ActionNone {
				_ = e.Discard(context.WithoutCancel(ctx), plan.Change, by)
				return fault.New(ErrRenameTakesSteps, "%w, so %s keeps its name. Try again, and report it if it keeps failing", ErrRenameTakesSteps, was)
			}
		}
	}
	if err := e.ApplyBy(ctx, plan.Change, by); err != nil {
		_ = e.Discard(context.WithoutCancel(ctx), plan.Change, by)
		return err
	}
	return nil
}

// namedBuildServer is the server a project's or a service's build setting names,
// by name or ID, or empty when it names none.
func namedBuildServer(m proto.Message) string {
	switch s := m.(type) {
	case *spec.Project:
		return s.GetBuildServer().GetServer()
	case *spec.Service:
		return s.GetBuild().GetBuildServer().GetServer()
	}
	return ""
}
