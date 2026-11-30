// SPDX-License-Identifier: AGPL-3.0-only

package services

import (
	"context"

	"connectrpc.com/connect"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
)

// RelocateService reviews the transfer of a service's volumes to another server.
func (h *Handler) RelocateService(ctx context.Context, req *connect.Request[v1.RelocateServiceRequest]) (*connect.Response[v1.RelocateServiceResponse], error) {
	m := req.Msg
	r, err := h.find(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	c, err := h.changes.Planned(ctx, func(who revision.By) (*revision.Plan, error) {
		ref := resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}
		return h.engine.PlanFleetMove(ctx, ref, m.GetTargetServerId(), m.GetMoveBackChangeId(), who)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.RelocateServiceResponse{Change: c}), nil
}
