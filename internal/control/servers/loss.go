// SPDX-License-Identifier: AGPL-3.0-only

package servers

import (
	"context"

	"connectrpc.com/connect"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/revision"
)

// Scheduler supplies the read-only inspection of fleet placement.
func (s *Service) Scheduler(e *revision.Engine) *Service {
	s.scheduler = e
	return s
}

// PreviewServerLoss shows the results of placing eligible replicas off a server.
func (s *Service) PreviewServerLoss(ctx context.Context, req *connect.Request[v1.PreviewServerLossRequest]) (*connect.Response[v1.PreviewServerLossResponse], error) {
	out := &v1.PreviewServerLossResponse{}
	if s.scheduler == nil {
		return connect.NewResponse(out), nil
	}
	server, err := s.fleet.Get(req.Msg.GetServerId())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	out.Pool = server.GetLabels()["pool"]
	out.RebalanceServers, err = s.scheduler.PreviewRebalance(ctx, "", server.GetId())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	if out.Pool != "" {
		out.PoolEnabled, out.PoolBoundSeconds, err = s.scheduler.PoolLossPolicy(ctx, out.Pool)
		if err != nil {
			return nil, err
		}
	}
	rows, err := s.scheduler.PreviewFleetLoss(ctx, server.GetId())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	for _, r := range rows {
		candidate := &v1.ServerLossCandidate{ServiceId: r.ID, ServiceName: r.Name, StaysReason: r.Stays, StaysCode: r.StaysCode, StaysArgs: r.StaysArgs, Pinned: r.Pinned}
		for _, target := range r.Targets {
			candidate.Targets = append(candidate.Targets, &v1.ServerLossTarget{ServerId: target.Server, ServerName: target.Name, Reason: target.Reason, ReasonCode: target.Code, ReasonArgs: target.Args})
		}
		out.Candidates = append(out.Candidates, candidate)
	}
	return connect.NewResponse(out), nil
}
