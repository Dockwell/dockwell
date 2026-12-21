// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// PlanReboot plans rebooting servers: an edit of each server's host that makes no
// revision, as good as root, whose step passes once the server's agent connects
// from another boot (ADR 0064).
func (h *Handler) PlanReboot(ctx context.Context, req *connect.Request[dockwellv1.PlanRebootRequest]) (*connect.Response[dockwellv1.PlanRebootResponse], error) {
	who, _, err := by(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	var edits []revision.Edit
	var set targets
	var drains []string
	if m.GetDrain() {
		// What the drain needs to know of what runs there is read outside the
		// transaction that plans it (ADR 0118).
		var ids []string
		_ = h.db.View(ctx, func(tx *store.Tx) error {
			found, err := h.targetsOf(ctx, tx, m.GetServerIds(), m.GetSelector(), m.GetRollout(), "reboot")
			for i := range found.servers {
				ids = append(ids, found.servers[i].ID)
			}
			return err
		})
		h.engine.WarmDrain(ctx, ids)
	}
	err = h.db.View(ctx, func(tx *store.Tx) (err error) {
		if set, err = h.targetsOf(ctx, tx, m.GetServerIds(), m.GetSelector(), m.GetRollout(), "reboot"); err != nil {
			return err
		}
		ids := make([]string, 0, len(set.servers))
		for i := range set.servers {
			ids = append(ids, set.servers[i].ID)
			edits = append(edits, revision.Edit{
				Ref:    resource.Ref{Kind: host.Kind, Scope: set.servers[i].ID, Name: host.Name},
				Reboot: true,
			})
		}
		if m.GetDrain() {
			drains = ids
		}
		return nil
	})
	if cerr := (*connect.Error)(nil); errors.As(err, &cerr) {
		return nil, cerr
	}
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	// Each server's replicas move to servers this change doesn't reboot, first
	// (ADR 0118), and replacement first where the fleet guard would refuse the
	// move: its reboot waits for each source to come off (ADR 0147).
	var replaces []revision.Replacement
	if len(drains) > 0 {
		moves, notes, reps, err := h.engine.RebootDrainEdits(ctx, drains)
		if err != nil {
			return nil, h.rpcError(ctx, err)
		}
		edits = append(edits, moves...)
		set.notes = append(set.notes, notes...)
		replaces = reps
	}
	summary := strings.TrimSpace(m.GetSummary())
	if summary == "" {
		summary = "Reboot " + set.on(m.GetSelector())
	}
	plan, err := h.engine.Propose(ctx, revision.Proposal{Summary: summary, Actor: who.Actor, Via: who.Via, Edits: edits, Notes: set.notes, Rollout: set.rollout, Drains: drains, Replaces: replaces})
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	c, err := h.change(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanRebootResponse{Change: c}), nil
}
