// SPDX-License-Identifier: AGPL-3.0-only

package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

// ScaleService plans how many replicas a service runs and where: a placement the
// scheduler keeps, or servers named, which pin it there (ADR 0118). Like
// DeployService, it carries the rest of the spec as it is on the record.
func (h *Handler) ScaleService(ctx context.Context, req *connect.Request[dockwellv1.ScaleServiceRequest]) (*connect.Response[dockwellv1.ScaleServiceResponse], error) {
	m := req.Msg
	pinned := len(m.GetServerIds()) > 0
	switch {
	case pinned && m.GetSelector() != "":
		return nil, authapi.Invalid(errors.New("name servers to pin it to, or a selector for the scheduler to choose from, not both"))
	case pinned && m.GetReplicas() != 0 && int(m.GetReplicas()) != len(m.GetServerIds()):
		return nil, authapi.Invalid(fmt.Errorf("it runs one replica on each server named, so %d servers run %d. Leave replicas out, or name as many servers", len(m.GetServerIds()), len(m.GetServerIds())))
	case !pinned && (m.GetReplicas() < 1 || m.GetReplicas() > scheduler.MaxReplicas):
		return nil, authapi.Invalid(fmt.Errorf("say how many replicas, 1 to %d, one on each server, or name the servers it runs on", scheduler.MaxReplicas))
	}
	if _, err := labels.ParseSelector(m.GetSelector()); err != nil {
		return nil, authapi.Invalid(err)
	}
	r, err := h.find(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	var spec *resourcev1.Service
	var placed []string
	err = h.db.View(ctx, func(tx *store.Tx) error {
		decoded, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		if spec, err = asService(decoded); err != nil {
			return err
		}
		placed, err = tx.Placement(ctx, r.ID, r.Revision)
		return err
	})
	if err != nil {
		return nil, h.internal(ctx, "reading a service", err)
	}
	ref := resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}
	edit := &dockwellv1.Edit{Resource: resourcepb.Ref(ref)}
	was := proto.CloneOf(spec.GetPlacement())
	var summary string
	if pinned {
		spec.Placement = nil
		edit.Servers = slices.Clone(m.GetServerIds())
		summary = fmt.Sprintf("Pin %s to %s", r.Name, servers(len(edit.Servers)))
	} else {
		spec.Placement = &resourcev1.Placement{Replicas: m.GetReplicas(), Selector: m.GetSelector()}
		if was != nil {
			spec.Placement.RescheduleOnLoss, spec.Placement.LossBoundSeconds = was.RescheduleOnLoss, was.GetLossBoundSeconds()
		}
		summary = fmt.Sprintf("Scale %s to %s", r.Name, scheduler.Replicas(int(m.GetReplicas())))
		if m.GetSelector() != "" {
			summary += " in " + m.GetSelector()
		}
	}
	nothing := fmt.Errorf("%s runs that way already, so there's nothing to change", r.Name)
	// A placement as asked may still place what's missing, as after a server left,
	// so the plan says whether it does anything; a pin to where it runs doesn't.
	if pinned && was == nil && sameSet(placed, edit.Servers) {
		return nil, authapi.Invalid(nothing)
	}
	// Pinning a service that keeps data on its server elsewhere moves it with none
	// of that data: a scale is never a quiet data move (ADR 0118).
	if pinned && !sameSet(placed, edit.Servers) && len(placed) > 0 {
		if why := h.engine.Stateful(ctx, ref, spec, append(slices.Clone(placed), edit.Servers...)); why != "" {
			return nil, authapi.Invalid(revision.Stays(why))
		}
	}
	edit.Spec = &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: spec}}
	c, err := h.changes.Propose(ctx, cmp.Or(m.GetSummary(), summary), []*dockwellv1.Edit{edit}, nil, changes.Also{
		Base: r.Revision, IfNothing: nothing, SetsPlacement: map[resource.Ref]bool{ref: true},
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.ScaleServiceResponse{Change: c}), nil
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

func servers(n int) string {
	if n == 1 {
		return "1 server"
	}
	return fmt.Sprintf("%d servers", n)
}

// GetServicePlacement says where a service's replicas run and why, and where a
// count would put them, changing nothing (ADR 0118).
func (h *Handler) GetServicePlacement(ctx context.Context, req *connect.Request[dockwellv1.GetServicePlacementRequest]) (*connect.Response[dockwellv1.GetServicePlacementResponse], error) {
	m := req.Msg
	if m.GetReplicas() < 0 || m.GetReplicas() > scheduler.MaxReplicas {
		return nil, authapi.Invalid(fmt.Errorf("try a count of 1 to %d replicas, or leave it out for the one it has", scheduler.MaxReplicas))
	}
	if _, err := labels.ParseSelector(m.GetSelector()); err != nil {
		return nil, authapi.Invalid(err)
	}
	r, err := h.find(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	p, err := h.engine.ExplainPlacement(ctx, resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}, int(m.GetReplicas()), m.GetSelector())
	if errors.Is(err, revision.ErrInvalid) {
		return nil, authapi.Invalid(err)
	}
	if err != nil {
		return nil, h.internal(ctx, "reading where a service runs", err)
	}
	out := &dockwellv1.GetServicePlacementResponse{
		ServiceId: p.Service, Name: p.Name, Placement: p.Placed, PinnedBecause: p.PinnedBecause,
		CanReschedule: p.PinnedBecause == "" && p.Placed != nil && len(p.Servers) > 1,
		Pools:         p.Pools, Refusal: p.Refusal, Eligible: int32(min(p.Eligible, scheduler.MaxReplicas)), //nolint:gosec // at most the fleet's servers, held to 250
	}
	if out.CanReschedule {
		out.RebalanceServers, err = h.engine.PreviewRebalance(ctx, r.ID, "")
		if err != nil {
			return nil, h.internal(ctx, "reading preferred replica placement", err)
		}
	}
	if p.PinnedBecause != "" && len(p.Servers) > 1 {
		can, back, until, err := h.engine.FleetMoveStatus(ctx, r.ID)
		if err != nil {
			return nil, h.internal(ctx, "reading where the service can move", err)
		}
		out.CanMoveData, out.MoveBackChangeId = can, back
		if !until.IsZero() {
			out.MoveBackUntil = timestamppb.New(until)
		}
	}
	for _, s := range p.Servers {
		out.Servers = append(out.Servers, &dockwellv1.PlacementServer{
			ServerId: s.ID, ServerName: s.Name, Replica: s.Replica, Chosen: s.Chosen, Reason: s.Reason, Eligible: s.Eligible, Cordoned: s.Cordon,
			ReasonCode: s.Code, ReasonArgs: s.Args,
		})
	}
	return connect.NewResponse(out), nil
}
