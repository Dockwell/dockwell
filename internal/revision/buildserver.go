// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// serverNames says which server had a name when: every server that ever joined,
// and each one's renames, oldest first (ADR 0128).
type serverNames struct {
	servers []store.Server
	renames map[string][]store.Event // by server ID
}

func readServerNames(ctx context.Context, tx *store.Tx) (serverNames, error) {
	servers, err := tx.ListServersEver(ctx)
	if err != nil {
		return serverNames{}, err
	}
	events, err := tx.EventsOfAction(ctx, store.ActionServerRename)
	if err != nil {
		return serverNames{}, err
	}
	n := serverNames{servers: servers, renames: map[string][]store.Event{}}
	for i := range events {
		n.renames[events[i].Subject] = append(n.renames[events[i].Subject], events[i])
	}
	return n, nil
}

// known says whether id is a server's that ever joined.
func (n serverNames) known(server string) bool {
	return slices.ContainsFunc(n.servers, func(s store.Server) bool { return s.ID == server })
}

// nameAt is what s was called at t: its name now, with each rename since put back.
func (n serverNames) nameAt(s *store.Server, at time.Time) string {
	name := s.Name
	renames := n.renames[s.ID]
	for i := len(renames) - 1; i >= 0 && renames[i].At.After(at); i-- {
		var r store.ServerRenaming
		if json.Unmarshal([]byte(renames[i].Detail), &r) == nil && r.Previous != "" {
			name = r.Previous
		}
	}
	return name
}

// at is the ID of the server that had name at t, as only one server in the fleet
// has a name at a time.
func (n serverNames) at(name string, at time.Time) (string, bool) {
	for i := range n.servers {
		s := &n.servers[i]
		if s.CreatedAt.After(at) || s.RevokedAt != nil && !s.RevokedAt.After(at) {
			continue
		}
		if n.nameAt(s, at) == name {
			return s.ID, true
		}
	}
	return "", false
}

// current is the names the fleet's servers have now, for a refusal to offer.
func (n serverNames) current() []string {
	var names []string
	for i := range n.servers {
		if n.servers[i].RevokedAt == nil {
			names = append(names, n.servers[i].Name)
		}
	}
	slices.Sort(names)
	return names
}

// buildServerOf is the build server a project or a service's setting names, by
// name or ID, and where it's kept, or nil for one that names none.
func buildServerOf(m proto.Message) *spec.BuildServer {
	switch s := m.(type) {
	case *spec.Project:
		return s.GetBuildServer()
	case *spec.Service:
		return s.GetBuild().GetBuildServer()
	}
	return nil
}

// nameBuilders keeps a build server by its ID, whichever way a change names it
// (ADR 0128): a name becomes the ID of the server that had it, now for what's
// asked now, as at namesAt for what an undo or a roll-back puts back, and as at
// its saving for a name the setting held already, never as of now, so a server
// since renamed, or a new one since given the name, is never taken for it. A name
// or an ID that meant no server is refused, and so is a server removed from the
// fleet, unless the setting held that one already, so a change of something else
// still goes through. Naming the same server by its ID isn't a change of how the
// app builds, so nothing is built again for it.
func (e *Engine) nameBuilders(ctx context.Context, items []item, namesAt time.Time) error {
	asked := func(it *item) string { return buildServerOf(it.spec).GetServer() }
	if e.namesAsGiven || !slices.ContainsFunc(items, func(it item) bool { return asked(&it) != "" }) {
		return nil
	}
	var names serverNames
	// When what each item holds now was saved, for a name it holds.
	saved := map[int]time.Time{}
	if err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		if names, err = readServerNames(ctx, tx); err != nil {
			return err
		}
		for i := range items {
			was := buildServerOf(items[i].current).GetServer()
			if was == "" || names.known(was) || items[i].id == "" {
				continue
			}
			rev, err := tx.GetRevision(ctx, items[i].id, items[i].rev)
			if err != nil {
				return err
			}
			saved[i] = rev.CreatedAt
		}
		return nil
	}); err != nil {
		return err
	}
	if namesAt.IsZero() {
		namesAt = e.now()
	}
	for i := range items {
		it := &items[i]
		given := asked(it)
		if given == "" {
			continue
		}
		was := buildServerOf(it.current).GetServer()
		held, heldOK := was, names.known(was)
		if !heldOK && was != "" {
			held, heldOK = names.at(normalName(was), saved[i])
		}
		server := given
		if !names.known(given) {
			at := namesAt
			if given == was {
				at = saved[i]
			}
			sid, ok := names.at(normalName(given), at)
			switch {
			case ok:
				server = sid
			case given == was:
				return fault.New(ErrInvalid, "%s's build server %s is gone: no server in the fleet has had that name, so it can't build. Choose another build server: %s", it.ref.Name, given, human.Either(names.current()))
			case strings.HasPrefix(given, id.Server+"_"):
				return fault.New(ErrInvalid, "no server has the ID %s, so %s can't build there. Choose a server in the fleet: %s", given, it.ref.Name, human.Either(names.current()))
			default:
				return fault.New(ErrInvalid, "no server is named %s, so %s can't build there. Choose a server in the fleet, by name or ID: %s", given, it.ref.Name, human.Either(names.current()))
			}
		}
		if s := names.server(server); s != nil && s.RevokedAt != nil && (!heldOK || held != server) {
			return fault.New(ErrInvalid, "%s left the fleet, so %s can't build there. Choose another build server: %s", s.Name, it.ref.Name, human.Either(names.current()))
		}
		if server != given {
			buildServerOf(it.spec).Selection = &spec.BuildServer_Server{Server: server}
			encoded, err := resource.Encode(it.spec)
			if err != nil {
				return err
			}
			it.encoded = encoded
		}
		if was != "" && was != server && heldOK && held == server {
			it.namesBuilder = true
		}
	}
	return nil
}

// normalName is a name as a server has it: trimmed, and lowercase.
func normalName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// server is the server with the ID, removed ones too, or nil.
func (n serverNames) server(server string) *store.Server {
	for i := range n.servers {
		if n.servers[i].ID == server {
			return &n.servers[i]
		}
	}
	return nil
}

// resolveBuildersGone resolves the "Build server gone" notice of each project and
// app a change leaves with a build server by its ID, or none.
func resolveBuildersGone(ctx context.Context, tx *store.Tx, items []item, now time.Time) error {
	for i := range items {
		it := &items[i]
		if it.id == "" || it.ref.Kind != projectKind && it.ref.Kind != serviceKind {
			continue
		}
		if held := buildServerOf(it.spec).GetServer(); held != "" && !strings.HasPrefix(held, id.Server+"_") {
			continue
		}
		if err := resolveFleetAlerts(ctx, tx, store.BuildServerGoneAlertRule, it.id, now); err != nil {
			return err
		}
	}
	return nil
}

// KeepBuildServersByID names by its ID each build server a project or an app still
// names by a name, as saved before ADR 0128, as the control plane starts: the server
// that had the name when the setting was saved, in one change of Dockwell's own that
// takes no step on any server. One that meant a server removed since is kept by that
// server's ID, so no server that joins, or is renamed, with the name ever takes its
// builds. One that meant no server is left as it is, and its project or app gets a
// "Build server gone" alert, until a change names another; the next save of it
// refuses the name. With nothing named by a name, it makes no change.
func (e *Engine) KeepBuildServersByID(ctx context.Context) error {
	type gone struct {
		ref  resource.Ref
		id   string
		held string
	}
	var edits []Edit
	var lost []gone
	err := e.db.View(ctx, func(tx *store.Tx) error {
		names, err := readServerNames(ctx, tx)
		if err != nil {
			return err
		}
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
				held := buildServerOf(current).GetServer()
				if held == "" || names.known(held) {
					continue
				}
				rev, err := tx.GetRevision(ctx, r.ID, r.Revision)
				if err != nil {
					return err
				}
				ref := resource.Ref{Kind: kind, Scope: r.Scope, Name: r.Name}
				server, ok := names.at(normalName(held), rev.CreatedAt)
				if !ok {
					lost = append(lost, gone{ref: ref, id: r.ID, held: held})
					continue
				}
				it, err := e.load(ctx, tx, ref)
				if err != nil {
					return err
				}
				next := proto.Clone(it.current)
				buildServerOf(next).Selection = &spec.BuildServer_Server{Server: server}
				edits = append(edits, Edit{Ref: ref, Spec: next, Servers: it.placed, Base: it.base, NamesBuilder: true})
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("can't read which build settings name a server by its name: %w", err)
	}
	if len(edits) > 0 {
		if err := e.keepBuildersByID(ctx, edits, "Keep build servers by their IDs"); err != nil {
			return err
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return e.db.Update(ctx, func(tx *store.Tx) error {
		open, err := tx.OpenAlerts(ctx)
		if err != nil {
			return err
		}
		for _, g := range lost {
			if slices.ContainsFunc(open, func(a store.Alert) bool { return a.RuleID == store.BuildServerGoneAlertRule && a.Thing == g.id }) {
				continue
			}
			path := "/apps/" + g.id
			if g.ref.Kind == projectKind {
				path = "/projects/" + g.id
			}
			if err := tx.OpenAlert(ctx, store.Alert{
				ID: id.New(id.Alert), RuleID: store.BuildServerGoneAlertRule, RuleName: "Build server gone", Thing: g.id,
				Condition: int32(spec.AlertRule_CONDITION_CHANGE_FAILED), Severity: int32(spec.AlertRule_SEVERITY_WARNING),
				SubjectID: g.id, SubjectName: g.ref.Name, Title: g.ref.Name + "'s build server is gone",
				Detail: "Its build setting names " + g.held + ", which no server in the fleet has had, so it can't build. Choose another build server.",
				Path:   path, OpenedAt: e.now(),
			}); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
		}
		return nil
	})
}

// keepBuildersByID proposes and applies Dockwell's own change of edits that name
// build servers by their IDs, and discards it if its plan would do anything on a
// server, which naming a builder never should.
func (e *Engine) keepBuildersByID(ctx context.Context, edits []Edit, summary string) error {
	plan, err := e.Propose(ctx, Proposal{Actor: system.Actor, Via: system.Via, Edits: edits, Summary: summary})
	if err != nil {
		return err
	}
	for _, s := range plan.Servers {
		for i := range s.Steps {
			if s.Steps[i].Action != resource.ActionNone {
				_ = e.Discard(context.WithoutCancel(ctx), plan.Change, system)
				return fault.New(ErrRenameTakesSteps, "%w, so the build settings keep the names they have", ErrRenameTakesSteps)
			}
		}
	}
	if err := e.Apply(ctx, plan.Change); err != nil {
		_ = e.Discard(context.WithoutCancel(ctx), plan.Change, system)
		return err
	}
	return nil
}
