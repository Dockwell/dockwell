// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"cmp"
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
	var refused []string
	var to string
	if set.rollout != nil {
		set.rollout.Servers = nil
	}
	for i := range set.servers {
		s := &set.servers[i]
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
		edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: host.Kind, Scope: s.ID, Name: host.Name}, DockerUpgrade: u})
		if set.rollout != nil {
			set.rollout.Servers = append(set.rollout.Servers, s.ID)
		}
	}
	if len(edits) == 0 {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New(strings.Join(refused, ". ")), "docker_unavailable")
	}
	proposal := revision.Proposal{Summary: strings.TrimSpace(m.Summary), Actor: who.Actor, Via: who.Via, Edits: edits, Notes: set.notes, Rollout: set.rollout}
	if proposal.Summary == "" {
		proposal.SummaryMessage = changesummary.New(changesummary.UpgradeDocker, map[string]string{"servers": cmp.Or(m.Selector, set.on("")), "version": to})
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
