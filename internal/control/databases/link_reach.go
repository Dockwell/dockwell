// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// ListLinkReach lists how each link across servers a service is an end of reaches
// its database (ADR 0134).
func (h *Handler) ListLinkReach(ctx context.Context, req *connect.Request[dockwellv1.ListLinkReachRequest]) (*connect.Response[dockwellv1.ListLinkReachResponse], error) {
	links, err := h.linkReach(ctx, req.Msg.GetServiceId())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.ListLinkReachResponse{Links: links}), nil
}

// linkReach is filled in by the control plane's port paths.
func (h *Handler) linkReach(context.Context, string) ([]*dockwellv1.DatabaseLinkedApp, error) {
	return nil, nil
}
