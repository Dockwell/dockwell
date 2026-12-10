// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/store"
)

type fleetCacheReader struct {
	App, User resource.Ref
	Server    string
	Link      string
	Port      uint32
}

// FleetMoveReplicaError points to the replica that must be handled before a move.
type FleetMoveReplicaError struct{ Service string }

func (e *FleetMoveReplicaError) Error() string {
	return e.Service + " has a read replica. Review promotion from the database's Replicas page"
}

func (*FleetMoveReplicaError) Unwrap() error { return ErrInvalid }

func (e *Engine) fleetCacheUsers(ctx context.Context, tx *store.Tx, ref resource.Ref, source, target string) ([]resource.Ref, []Edit, error) {
	rows, err := tx.ListResources(ctx, ref.Scope, string(database.UserKind))
	if err != nil {
		return nil, nil, err
	}
	var users []resource.Ref
	var edits []Edit
	for i := range rows {
		row := &rows[i]
		var account spec.DatabaseUser
		if err := proto.Unmarshal(row.Spec, &account); err != nil {
			return nil, nil, err
		}
		if account.GetService() != ref.Name {
			continue
		}
		if account.GetCacheReplicaSlot() != "" {
			return nil, nil, &FleetMoveReplicaError{Service: ref.Name}
		}
		user := resource.Ref{Kind: database.UserKind, Scope: ref.Scope, Name: row.Name}
		it, err := e.load(ctx, tx, user)
		if err != nil {
			return nil, nil, err
		}
		if len(it.placed) != 1 || it.placed[0] != source {
			return nil, nil, fault.New(ErrPlanChanged, "%s is being placed on another server. Review the cache move again once that change finishes", user.Name)
		}
		users = append(users, user)
		edits = append(edits, Edit{Ref: user, Spec: it.current, Base: it.base, Servers: []string{target}})
	}
	return users, edits, nil
}

func (m *FleetMove) addCacheReaders(ctx context.Context, tx *store.Tx, row *store.Resource, link *spec.Link, databaseID string, app *spec.Container) error {
	readers, err := remoteLinkReaders(ctx, tx, row, link, "", databaseID)
	if err != nil {
		return err
	}
	ports := database.LinkPorts(link.GetEngine(), app.GetCommand())
	if len(ports) == 0 {
		return fault.New(ErrInvalid, "%s has no known cache port. Review the cache's network settings", m.Service.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(readers)) {
		for _, server := range readers[name] {
			m.CacheReaders = append(m.CacheReaders, fleetCacheReader{
				App:    resource.Ref{Kind: serviceKind, Scope: row.Scope, Name: name},
				User:   resource.Ref{Kind: database.UserKind, Scope: m.Service.Scope, Name: link.GetUser()},
				Server: server, Link: row.Name, Port: ports[0],
			})
		}
	}
	return nil
}

type fleetCacheChecker interface {
	ChecksFleetCache() bool
	CheckFleetCache(context.Context, *agentv1.CheckFleetCacheCall, string, resource.Ref, *spec.DatabaseUser) error
}

func (e *Engine) cacheReaderAgent(server string) (fleetCacheChecker, error) {
	a, online := e.agents.Agent(server)
	if !online {
		return nil, fault.New(ErrOffline, "a cache reader's server disconnected. Check its agent and try again")
	}
	checker, ok := a.(fleetCacheChecker)
	if !ok || !checker.ChecksFleetCache() {
		return nil, &FleetCacheAgentError{Server: server}
	}
	return checker, nil
}

// FleetCacheAgentError identifies the reader whose agent needs the cache check.
type FleetCacheAgentError struct{ Server, Why string }

func (e *FleetCacheAgentError) Error() string {
	return cmp.Or(e.Why, "a reader's agent can't check the cache before cutover. Update the agent and review the move again")
}

func (*FleetCacheAgentError) Unwrap() error { return ErrInvalid }

func (e *Engine) checkFleetCache(ctx context.Context, m *FleetMove, account func(resource.Ref) *spec.DatabaseUser) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for i := range m.CacheReaders {
		reader := &m.CacheReaders[i]
		checker, err := e.cacheReaderAgent(reader.Server)
		if err != nil {
			return err
		}
		user := account(reader.User)
		if user == nil {
			return fault.New(ErrPlanChanged, "cache user %s changed. Review the move again", reader.User.Name)
		}
		check := &agentv1.CheckFleetCacheCall{
			Environment: reader.App.Scope, Reader: reader.App.Name,
			CacheEnvironment: m.Service.Scope, Cache: m.Service.Name,
			Address: m.Endpoint, Port: reader.Port, User: reader.User.Name,
		}
		if reader.Server == m.Target {
			check.Address = ""
			if reader.App.Scope != m.Service.Scope {
				check.LinkNetwork = reader.Link + "-link"
			}
		}
		if err := checker.CheckFleetCache(ctx, check, m.Target, reader.User, user); err != nil {
			return fmt.Errorf("%s could not sign in to %s as %s on the destination: %w", reader.App.Name, m.Service.Name, reader.User.Name, err)
		}
	}
	return nil
}

func returnFleetCache(previous, edits []Edit) []Edit {
	for i := range previous {
		ed := &previous[i]
		// The reverse also puts the old links, endpoint values, and link network
		// back. The current volume data still travels through the normal copy.
		for j := range edits {
			if edits[j].Ref == ed.Ref {
				ed.Base = edits[j].Base
				edits[j] = *ed
				ed = nil
				break
			}
		}
		if ed != nil {
			edits = append(edits, *ed)
		}
	}
	return edits
}

// checkFleetCacheReview runs inside the revision transaction so a newly linked
// account or a changed reader placement cannot slip past the reviewed probe list.
func (e *Engine) checkFleetCacheReview(ctx context.Context, tx *store.Tx, m *FleetMove) error {
	if m == nil {
		return nil
	}
	cache, err := e.load(ctx, tx, m.Service)
	if err != nil {
		return err
	}
	svc, _ := cache.current.(*spec.Service)
	if engine := database.Recognise(svc.GetApp().GetImage()); engine == nil || !engine.KeyValue() {
		return nil
	}
	users, _, err := e.fleetCacheUsers(ctx, tx, m.Service, m.Source, m.Target)
	if err != nil {
		return err
	}
	if !slices.Equal(users, m.CacheUsers) {
		return fault.New(ErrPlanChanged, "the cache users changed. Review the move again")
	}
	if len(users) == 0 {
		return nil
	}
	review := FleetMove{Service: m.Service}
	links, err := tx.ListKind(ctx, string(linkKind))
	if err != nil {
		return err
	}
	for i := range links {
		row := &links[i]
		var link spec.Link
		if err := proto.Unmarshal(row.Spec, &link); err != nil {
			return err
		}
		user := resource.Ref{Kind: database.UserKind, Scope: m.Service.Scope, Name: link.GetUser()}
		if link.GetService() == m.Service.Name && cmp.Or(link.GetMeetsEnvironment(), row.Scope) == m.Service.Scope && slices.Contains(users, user) {
			if err := review.addCacheReaders(ctx, tx, row, &link, cache.id, svc.GetApp()); err != nil {
				return err
			}
		}
	}
	if !slices.Equal(review.CacheReaders, m.CacheReaders) {
		return fault.New(ErrPlanChanged, "the cache's readers changed. Review the move again")
	}
	return nil
}

func (e *Engine) restoreFleetCacheAccounts(ctx context.Context, change string, agent resource.Agent, m *FleetMove, items []item) error {
	stage := resource.FleetCacheStage{}
	for _, ref := range m.CacheUsers {
		stage.Users = append(stage.Users, ref.Name)
	}
	ctx = resource.WithFleetCacheStage(ctx, stage)
	for i := range items {
		it := &items[i]
		if it.desiredOn(m.Source) == nil || !slices.Contains(m.CacheUsers, it.ref) {
			continue
		}
		callCtx := resource.WithDeploy(ctx, resource.Deploy{Revision: it.rev, Change: change, Rollback: true})
		if err := e.applyStep(callCtx, agent, m.Source, resource.Step{Ref: it.ref, Action: resource.ActionUpdate}, it.desiredOn(m.Source)); err != nil {
			return fmt.Errorf("restoring %s on the source: %w", it.ref.Name, err)
		}
	}
	return nil
}

// fleetCacheCleanupSteps also removes a restart record when the cache no longer
// has the matching ACL and the agent sees no user to delete.
func fleetCacheCleanupSteps(m *FleetMove, rollback bool, server string, steps []resource.Step, items []*item) []resource.Step {
	if m == nil || !rollback && server != m.Source || rollback && server != m.Target {
		return steps
	}
	for _, ref := range m.CacheUsers {
		it := itemOf(items, ref)
		if it == nil || it.desiredOn(server) != nil {
			continue
		}
		i := slices.IndexFunc(steps, func(step resource.Step) bool { return step.Ref == ref })
		switch {
		case i < 0:
			steps = append(steps, resource.Step{Ref: ref, Action: resource.ActionDelete})
		case steps[i].Action == resource.ActionNone:
			steps[i].Action = resource.ActionDelete
		}
	}
	return steps
}

func (m *FleetMove) localCacheNetworks() []resource.Ref {
	var refs []resource.Ref
	for i := range m.CacheReaders {
		reader := &m.CacheReaders[i]
		if reader.Server != m.Target || reader.App.Scope == m.Service.Scope {
			continue
		}
		ref := resource.Ref{Kind: network.Kind, Scope: reader.App.Scope, Name: reader.Link + "-link"}
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs
}

func (e *Engine) publishLocalCacheNetworks(ctx context.Context, change string, m *FleetMove) error {
	for _, ref := range m.localCacheNetworks() {
		var it item
		err := e.db.View(ctx, func(tx *store.Tx) error {
			var err error
			it, err = e.load(ctx, tx, ref)
			return err
		})
		if err != nil {
			return err
		}
		agent, online := e.agents.Agent(m.Target)
		if !online || agent == nil {
			return resource.ErrNotConnected
		}
		callCtx := resource.WithDeploy(ctx, resource.Deploy{Revision: it.base, Change: change})
		if err := e.applyStep(callCtx, agent, m.Target, resource.Step{Ref: ref, Action: resource.ActionUpdate}, it.current); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) stageFleetCache(ctx context.Context, change string, it *item, server string, p *Progress, image resource.Image) error {
	return e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := writeProgress(ctx, tx, change, p); err != nil {
			return err
		}
		// Keep the placement pending so discovery cannot publish it. Keep the
		// image with the placement so a resumed cutover can mark it live.
		return tx.SetDeploymentState(ctx, store.Deployment{
			ResourceID: it.id, Revision: it.rev, Server: server,
			State: store.DeploymentPending, UpdatedAt: e.now(), Digest: image.Digest, LocalImageID: image.ID,
		})
	})
}
