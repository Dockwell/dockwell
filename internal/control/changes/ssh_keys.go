// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func rotationOperation(m *v1.PlanSshKeyRotationRequest) (string, error) {
	if m.Account == "" || len(m.Account) > 64 || strings.ContainsAny(m.Account, ":, \r\n") {
		return "", errors.New("choose a local SSH account")
	}
	for _, fp := range []string{m.Remove, m.Replace, m.Keep} {
		if fp == "" {
			continue
		}
		digest, ok := strings.CutPrefix(fp, "SHA256:")
		raw, err := base64.RawStdEncoding.Strict().DecodeString(digest)
		if !ok || len(digest) != 43 || err != nil || len(raw) != 32 {
			return "", errors.New("choose a key by its SHA256 fingerprint")
		}
	}
	if m.PublicKey != "" {
		line := strings.TrimSpace(m.PublicKey)
		if len(line) > 16384 || strings.ContainsAny(line, "\r\n\x00") || strings.Contains(line, "PRIVATE KEY") || strings.HasPrefix(line, "PuTTY-") {
			return "", errors.New("choose one OpenSSH public key from a .pub file")
		}
		key, _, options, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil || len(options) > 0 || strings.Fields(line)[0] != key.Type() {
			return "", errors.New("paste one OpenSSH public key without options")
		}
	}
	if m.PasswordRoute && (len(m.ServerIds) != 1 || m.Selector != "" || m.Remove == "" || m.Keep != "") {
		return "", errors.New("password sign-in is an alternative to proof only when removing a key on one server")
	}
	if m.Rollout.GetNoCanary() && (m.Remove != "" || m.Replace != "") {
		return "", errors.New("use a canary for Replace and Remove. Start with one server")
	}
	switch {
	case m.PublicKey != "" && m.Remove == "" && m.Keep == "":
		if m.Replace != "" {
			return "Replace", nil
		}
		if !m.AddWhereMissing {
			return "Add", nil
		}
	case m.PublicKey == "" && m.Replace == "" && m.Remove != "" && !m.AddWhereMissing && (m.PasswordRoute || m.Keep != "" && m.Keep != m.Remove):
		return "Remove", nil
	}
	return "", errors.New("choose Add, Replace or Remove and a different key to keep")
}

// PlanSshKeyRotation reviews a public key edit on each eligible server.
//
//nolint:revive // generated RPC spelling
func (h *Handler) PlanSshKeyRotation(ctx context.Context, req *connect.Request[v1.PlanSshKeyRotationRequest]) (*connect.Response[v1.PlanSshKeyRotationResponse], error) {
	who, p, err := by(ctx)
	if err != nil {
		return nil, err
	}
	if p.Token != nil || p.Session.ID == "" {
		return nil, authapi.ReasonError(connect.CodePermissionDenied, errors.New("sign in to rotate SSH keys"), authapi.ReasonNeedsSession)
	}
	m := req.Msg
	op, err := rotationOperation(m)
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	var set targets
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		set, err = h.targetsOf(ctx, tx, m.ServerIds, m.Selector, m.Rollout, "rotate SSH keys on")
		return err
	}); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	if set.rollout != nil {
		set.rollout.Servers = nil
	}
	var edits []revision.Edit
	var refused []string
	var included []store.Server
	single := proto.CloneOf(m)
	single.ServerIds, single.Selector, single.Rollout, single.Summary = nil, "", nil, ""
	for i := range set.servers {
		s := &set.servers[i]
		ed, err := h.engine.PreviewSSHKeys(ctx, s.ID, s.Name, single)
		if err != nil {
			message := s.Name + ": " + err.Error()
			refused = append(refused, message)
			reason := "ssh_keys_unavailable"
			if errors.Is(err, agentapi.ErrOlderAgent) {
				reason = "ssh_keys_upgrade"
			}
			set.notes = append(set.notes, revision.Note{Reason: reason, Names: []string{s.Name}, From: s.ID, Message: message})
			continue
		}
		edits = append(edits, ed)
		included = append(included, *s)
		if set.rollout != nil {
			set.rollout.Servers = append(set.rollout.Servers, s.ID)
		}
	}
	if len(edits) == 0 {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New(strings.Join(refused, ". ")), "ssh_keys_unavailable")
	}
	set.servers = included
	proposal := revision.Proposal{Summary: strings.TrimSpace(m.Summary), Actor: who.Actor, Via: who.Via, Edits: edits, Notes: set.notes, Rollout: set.rollout}
	if proposal.Summary == "" {
		proposal.SummaryMessage = changesummary.New(changesummary.RotateSSHKey, map[string]string{"servers": set.on(m.Selector), "account": m.Account, "operation": op})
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
	return connect.NewResponse(&v1.PlanSshKeyRotationResponse{Change: c}), nil
}

// ManageSshKeyRotation manages a rollout or resolves a held removal.
//
//nolint:revive // generated RPC spelling
func (h *Handler) ManageSshKeyRotation(ctx context.Context, req *connect.Request[v1.ManageSshKeyRotationRequest]) (*connect.Response[v1.ManageSshKeyRotationResponse], error) {
	m := req.Msg
	if m.Action == "retry" || m.Action == "release" {
		who, p, err := by(ctx)
		if err != nil {
			return nil, err
		}
		if p.Token != nil || p.Session.ID == "" {
			return nil, authapi.ReasonError(connect.CodePermissionDenied, auth.ErrNeedsSession, authapi.ReasonNeedsSession)
		}
		r, err := h.engine.Change(ctx, m.Id)
		if err != nil {
			return nil, h.rpcError(ctx, err)
		}
		if !r.Plan.HasSSHKeys() || r.State != store.ChangeFailed {
			return nil, authapi.Invalid(errors.New("choose a failed SSH key change"))
		}
		target := r.ID + ":" + r.Fingerprint + ":" + m.ServerId + ":" + m.Action
		if m.Proof == "" {
			return nil, stepUpNeeded(auth.ErrNeedsStepUp, v1.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE, target)
		}
		client, _ := authapi.ClientFrom(ctx)
		if err := h.auth.UseStepUp(ctx, client, p, m.Proof, auth.StepUpApproveChange, target); err != nil {
			return nil, stepUpNeeded(err, v1.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE, target)
		}
		if err := h.engine.RecoverSSHKeys(ctx, m.Id, m.ServerId, m.Action, who); err != nil {
			return nil, h.rpcError(ctx, err)
		}
	} else if err := h.engine.ManageSSHKeys(ctx, m.Id, m.ServerId, m.Action); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	c, err := h.change(ctx, m.Id)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.ManageSshKeyRotationResponse{Change: c}), nil
}
