// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/revision"
)

// PlanCordonServer plans cordoning servers: the scheduler places no new replica on
// them, and what runs there stays (ADR 0118).
func (h *Handler) PlanCordonServer(ctx context.Context, req *connect.Request[dockwellv1.PlanCordonServerRequest]) (*connect.Response[dockwellv1.PlanCordonServerResponse], error) {
	c, err := h.cordon(ctx, req.Msg.GetServerIds(), true, req.Msg.GetSummary())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanCordonServerResponse{Change: c}), nil
}

// PlanUncordonServer plans taking cordoned servers back (ADR 0118).
func (h *Handler) PlanUncordonServer(ctx context.Context, req *connect.Request[dockwellv1.PlanUncordonServerRequest]) (*connect.Response[dockwellv1.PlanUncordonServerResponse], error) {
	c, err := h.cordon(ctx, req.Msg.GetServerIds(), false, req.Msg.GetSummary())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanUncordonServerResponse{Change: c}), nil
}

func (h *Handler) cordon(ctx context.Context, servers []string, cordon bool, summary string) (*dockwellv1.Change, error) {
	who, _, err := by(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := h.engine.Cordon(ctx, servers, cordon, summary, who)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return h.change(ctx, plan.Change)
}

// PlanDrainServer plans draining servers: each cordoned, and its replicas moved to
// other servers that may take them, each new one healthy before the old one goes
// (ADR 0118).
func (h *Handler) PlanDrainServer(ctx context.Context, req *connect.Request[dockwellv1.PlanDrainServerRequest]) (*connect.Response[dockwellv1.PlanDrainServerResponse], error) {
	who, _, err := by(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := h.engine.Drain(ctx, req.Msg.GetServerIds(), req.Msg.GetSummary(), who)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	c, err := h.change(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanDrainServerResponse{Change: c}), nil
}

// PlanFleetPlacement reviews a loss policy or a one-replica rebalance.
func (h *Handler) PlanFleetPlacement(ctx context.Context, req *connect.Request[dockwellv1.PlanFleetPlacementRequest]) (*connect.Response[dockwellv1.PlanFleetPlacementResponse], error) {
	m := req.Msg
	c, err := h.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		if m.GetRebalance() {
			if m.Enabled != nil || m.GetPool() != "" || m.GetBoundSeconds() != 0 {
				return nil, fault.New(revision.ErrInvalid, "review a rebalance separately from a loss policy")
			}
			return h.engine.PlanRebalance(ctx, m.GetServiceId(), m.GetServerId(), by)
		}
		if m.GetServerId() != "" {
			return nil, fault.New(revision.ErrInvalid, "choose a service or pool for its policy")
		}
		return h.engine.PlanLossPolicy(ctx, m.GetServiceId(), m.GetPool(), m.Enabled, m.GetBoundSeconds(), by)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanFleetPlacementResponse{Change: c}), nil
}
