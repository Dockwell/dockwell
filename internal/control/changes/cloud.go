// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/provision"
	"github.com/dockwell/dockwell/internal/revision"
)

// SetProvision wires the control plane's cloud manager into change planning.
func (h *Handler) SetProvision(p *provision.Manager) { h.provision = p }

func provisionUnavailable() error {
	return connect.NewError(connect.CodeUnavailable, errors.New("this control plane cannot provision with Hetzner"))
}

// PlanHetznerProject proposes a project connection change.
func (h *Handler) PlanHetznerProject(ctx context.Context, req *connect.Request[api.PlanHetznerProjectRequest]) (*connect.Response[api.PlanHetznerProjectResponse], error) {
	if h.provision == nil {
		return nil, provisionUnavailable()
	}
	change, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.provision.PlanProject(ctx, req.Msg, by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&api.PlanHetznerProjectResponse{Change: change}), nil
}

// PlanProvisionServer reviews a new server and its enrollment.
func (h *Handler) PlanProvisionServer(ctx context.Context, req *connect.Request[api.PlanProvisionServerRequest]) (*connect.Response[api.PlanProvisionServerResponse], error) {
	if h.provision == nil {
		return nil, provisionUnavailable()
	}
	change, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.provision.PlanServer(ctx, req.Msg, by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&api.PlanProvisionServerResponse{Change: change}), nil
}

// PlanDeleteCloudServer reviews a separate provider deletion.
func (h *Handler) PlanDeleteCloudServer(ctx context.Context, req *connect.Request[api.PlanDeleteCloudServerRequest]) (*connect.Response[api.PlanDeleteCloudServerResponse], error) {
	if h.provision == nil {
		return nil, provisionUnavailable()
	}
	change, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.provision.PlanDeleteServer(ctx, req.Msg.GetName(), by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&api.PlanDeleteCloudServerResponse{Change: change}), nil
}

// PlanCloudProject proposes connecting, replacing or disconnecting a
// provider's token (ADR 0146).
func (h *Handler) PlanCloudProject(ctx context.Context, req *connect.Request[api.PlanCloudProjectRequest]) (*connect.Response[api.PlanCloudProjectResponse], error) {
	if h.provision == nil {
		return nil, provisionUnavailable()
	}
	change, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.provision.PlanCloudProject(ctx, req.Msg, by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&api.PlanCloudProjectResponse{Change: change}), nil
}

// PlanResolveCloudCreate reviews resolving a create whose answer was lost
// (ADR 0146).
func (h *Handler) PlanResolveCloudCreate(ctx context.Context, req *connect.Request[api.PlanResolveCloudCreateRequest]) (*connect.Response[api.PlanResolveCloudCreateResponse], error) {
	if h.provision == nil {
		return nil, provisionUnavailable()
	}
	change, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.provision.PlanResolve(ctx, req.Msg, by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&api.PlanResolveCloudCreateResponse{Change: change}), nil
}

// PlanFleetEntry reviews a fleet domain's entry change.
func (h *Handler) PlanFleetEntry(ctx context.Context, req *connect.Request[api.PlanFleetEntryRequest]) (*connect.Response[api.PlanFleetEntryResponse], error) {
	if h.provision == nil {
		return nil, provisionUnavailable()
	}
	change, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.provision.PlanEntry(ctx, req.Msg, by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&api.PlanFleetEntryResponse{Change: change}), nil
}
