// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// linkedPlace is an app environment's place, as a linked app's row says it.
type linkedPlace struct{ project, projectName, environment string }

// ReachWith has the database lists and ListLinkReach say how each link across
// servers reaches its database, as the private network's agents last checked it.
func (h *Handler) ReachWith(fn func() map[string][]*dockwellv1.LinkReach) { h.reachByLink = fn }

// linkedApp is a link's app, as a database's page lists it: the services that
// read the link, where.
func (h *Handler) linkedApp(ctx context.Context, tx *store.Tx, row store.Resource, l *resourcev1.Link, where linkedPlace) (*dockwellv1.DatabaseLinkedApp, error) {
	var names []string
	for _, set := range l.GetSets() {
		names = append(names, set.GetName())
	}
	var readers []string
	if len(names) > 0 {
		uses, err := tx.UsersOf(ctx, row.Scope, "", names...)
		if err != nil {
			return nil, err
		}
		for i := range uses {
			if u := &uses[i]; u.Scope == row.Scope && u.Kind == string(service.Kind) && !slices.Contains(readers, u.Name) {
				readers = append(readers, u.Name)
			}
		}
	}
	slices.Sort(readers)
	return &dockwellv1.DatabaseLinkedApp{
		App: cmp.Or(strings.Join(readers, ", "), row.Name), EnvironmentId: row.Scope, Environment: where.environment,
		ProjectId: where.project, Project: where.projectName, Link: row.Name,
	}, nil
}

// ListLinkReach lists how each link across servers a service is an end of reaches
// its database (ADR 0134): a database's, or an app's, by its service's ID. Apps in
// projects the caller can't see are left out.
func (h *Handler) ListLinkReach(ctx context.Context, req *connect.Request[dockwellv1.ListLinkReachRequest]) (*connect.Response[dockwellv1.ListLinkReachResponse], error) {
	id := req.Msg.GetServiceId()
	if id == "" {
		return nil, authapi.Invalid(errors.New("the request names no service. Pass the database's, or the app's, service ID"))
	}
	reach := map[string][]*dockwellv1.LinkReach{}
	if h.reachByLink != nil {
		reach = h.reachByLink()
	}
	var out []*dockwellv1.DatabaseLinkedApp
	err := h.db.View(ctx, func(tx *store.Tx) error {
		svc, err := tx.GetResourceByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) || err == nil && svc.Kind != string(service.Kind) {
			return notFound(id)
		}
		if err != nil {
			return err
		}
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		envOf := map[string]linkedPlace{}
		for _, p := range place.Reachable(ctx, tree).Projects {
			for _, e := range p.Environments {
				envOf[e.ID] = linkedPlace{project: p.ID, projectName: cmp.Or(p.DisplayName, p.Name), environment: cmp.Or(e.DisplayName, e.Name)}
			}
		}
		rows, err := tx.ListKind(ctx, linkKind)
		if err != nil {
			return err
		}
		for _, row := range rows {
			where, visible := envOf[row.Scope]
			if row.Spec == nil || !visible {
				continue
			}
			decoded, _, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec}})
			if err != nil {
				return err
			}
			if len(decoded) != 1 {
				continue
			}
			l, ok := decoded[0].(*resourcev1.Link)
			if !ok || l.GetService() == "" {
				continue
			}
			app, err := h.linkedApp(ctx, tx, row, l, where)
			if err != nil {
				return err
			}
			isDB := cmp.Or(l.GetMeetsEnvironment(), row.Scope) == svc.Scope && l.GetService() == svc.Name
			isApp := row.Scope == svc.Scope && slices.Contains(strings.Split(app.GetApp(), ", "), svc.Name)
			if !isDB && !isApp {
				continue
			}
			app.Reach = reach[row.Scope+"/"+row.Name]
			out = append(out, app)
		}
		return nil
	})
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.ListLinkReachResponse{Links: out}), nil
}
