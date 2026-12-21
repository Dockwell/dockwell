// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// PlanDockerUpgrade previews each host before freezing the eligible set.
func (h *Handler) PlanDockerUpgrade(ctx context.Context, req *connect.Request[v1.PlanDockerUpgradeRequest]) (*connect.Response[v1.PlanDockerUpgradeResponse], error) {
	who, _, err := by(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if m.Version != "" && m.Major != 0 {
		return nil, authapi.Invalid(errors.New("choose either an exact Docker version or a major release"))
	}
	var set targets
	err = h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		set, err = h.targetsOf(ctx, tx, m.ServerIds, m.Selector, m.Rollout, "upgrade Docker on")
		return err
	})
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	var edits []revision.Edit
	var refused, ids []string
	var to string
	if set.rollout != nil {
		set.rollout.Servers = nil
	}
	for i := range set.servers {
		s := &set.servers[i]
		// Checking for a possible move only needs placement. The actual
		// proposal repeats it with the servers whose packages can upgrade.
		if m.CheckDrain {
			ids = append(ids, s.ID)
			continue
		}
		u, err := h.engine.PreviewDockerUpgrade(ctx, s.ID, m.Version, m.Major)
		if err != nil {
			message := s.Name + ": " + err.Error()
			refused = append(refused, message)
			set.notes = append(set.notes, revision.Note{Reason: "docker_unavailable", Names: []string{s.Name}, Named: true, Message: message})
			continue
		}
		if to == "" {
			to = u.To
		} else if to != u.To {
			to = "the selected releases"
		}
		ids = append(ids, s.ID)
		edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: host.Kind, Scope: s.ID, Name: host.Name}, DockerUpgrade: u})
		if set.rollout != nil {
			set.rollout.Servers = append(set.rollout.Servers, s.ID)
		}
	}
	var drains []string
	var replaces []revision.Replacement
	if m.Drain || m.CheckDrain {
		h.engine.WarmDrain(ctx, ids)
		var moves []revision.Edit
		var notes []revision.Note
		if len(ids) > 0 {
			// Replacement first where the fleet guard would refuse a move: the
			// upgrade of a server waits for each source there to come off (ADR 0147).
			moves, notes, replaces, err = h.engine.RebootDrainEdits(ctx, ids)
			if err != nil {
				return nil, h.rpcError(ctx, err)
			}
		}
		for i := range notes {
			note := &notes[i]
			if note.Reason == "drain_pinned" {
				note.Message = "Pinned services stay on their servers during the Docker upgrade. Give them a placement to move them first: " + strings.Join(note.Names, ", ")
			}
		}
		if m.CheckDrain {
			return connect.NewResponse(&v1.PlanDockerUpgradeResponse{CanDrain: len(moves) > 0}), nil
		}
		if len(ids) > 0 && len(moves) == 0 {
			why := []string{"No scheduled replica can move to a server outside this upgrade. Select fewer servers or plan without moving replicas"}
			for i := range notes {
				why = append(why, notes[i].Message)
			}
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New(strings.Join(why, ". ")), "docker_drain_unavailable")
		}
		drains = ids
		edits = append(edits, moves...)
		set.notes = append(set.notes, notes...)
	}
	if len(edits) == 0 {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New(strings.Join(refused, ". ")), "docker_unavailable")
	}
	proposal := revision.Proposal{Drains: drains, Replaces: replaces, Summary: strings.TrimSpace(m.Summary), Actor: who.Actor, Via: who.Via, Edits: edits, Notes: set.notes, Rollout: set.rollout}
	if proposal.Summary == "" {
		proposal.SummaryMessage = changesummary.New(changesummary.UpgradeDocker, map[string]string{"servers": set.on(""), "version": to})
		proposal.Summary = changesummary.English(proposal.SummaryMessage)
	}
	plan, err := h.engine.Propose(ctx, proposal)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	c, err := h.change(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.PlanDockerUpgradeResponse{Change: c}), nil
}

// ManageDockerUpgrade rechecks a gate, stops a rollout or verifies a held server.
func (h *Handler) ManageDockerUpgrade(ctx context.Context, req *connect.Request[v1.ManageDockerUpgradeRequest]) (*connect.Response[v1.ManageDockerUpgradeResponse], error) {
	who, _, err := by(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.engine.ManageDockerUpgrade(ctx, m.Id, m.ServerId, m.Action); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	// Once the decision has taken effect, record it even if the caller left.
	ctx = context.WithoutCancel(ctx)
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: time.Now(), Actor: who.Actor, Surface: who.Via, Action: "docker_upgrade.manage", Subject: m.Id, Target: m.ServerId, Detail: m.Action})
	}); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	c, err := h.change(ctx, m.Id)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.ManageDockerUpgradeResponse{Change: c}), nil
}
