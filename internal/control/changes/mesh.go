// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/revision"
)

// Mesh enables proposals of the install-wide private network.
func (h *Handler) Mesh(m interface {
	Plan(context.Context, *v1.PlanServerMeshRequest, revision.By) (*revision.Plan, error)
},
) {
	h.mesh = m
}

// PlanServerMesh returns a reviewable change to the fleet private network.
func (h *Handler) PlanServerMesh(ctx context.Context, req *connect.Request[v1.PlanServerMeshRequest]) (*connect.Response[v1.PlanServerMeshResponse], error) {
	if h.mesh == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("this control plane has no fleet mesh. Connect the control server's agent"))
	}
	c, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.mesh.Plan(ctx, req.Msg, by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.PlanServerMeshResponse{Change: c}), nil
}
