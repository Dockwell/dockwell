// SPDX-License-Identifier: AGPL-3.0-only

package terminals

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/terminal"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

// Audit actions for changes to a shared terminal.
const (
	EventInvite  = "terminal.invite"
	EventAccept  = "terminal.accept"
	EventControl = "terminal.control"
	EventRevoke  = "terminal.revoke"

	inviteFor = 5 * time.Minute
	maxShares = 8
	view      = dockwellv1.TerminalShareMode_TERMINAL_SHARE_MODE_VIEW
	join      = dockwellv1.TerminalShareMode_TERMINAL_SHARE_MODE_JOIN
)

// ShareActions are the sharing events shown on Activity.
var ShareActions = []string{EventInvite, EventAccept, EventControl, EventRevoke}

// ShareEvent holds only access metadata, including the affected member.
type ShareEvent struct {
	UserID string                       `json:"user_id"`
	Mode   dockwellv1.TerminalShareMode `json:"mode,omitempty"`
	Reason string                       `json:"reason,omitempty"`
}

type share struct {
	id, user, name                 string
	mode                           dockwellv1.TerminalShareMode
	access                         context.Context //nolint:containedctx // follows the member, even before they accept
	stopAccess                     func()
	session                        string
	accepted                       context.Context //nolint:containedctx // follows the signed-in session that accepted
	stopAccepted                   func()
	requesting                     bool
	preparing, accepting, draining bool
	readers                        int
	expires                        time.Time // invite expiry or detached grace deadline; zero while attached
	timer                          *time.Timer
	attachment                     *terminalAttachment
}

type terminalAttachment struct {
	id   string
	link *agentapi.TerminalLink
}

func (g *share) live(now time.Time) bool {
	return g.access.Err() == nil && (g.accepted == nil || g.accepted.Err() == nil) &&
		(g.expires.IsZero() || now.Before(g.expires))
}

func (g *share) stop() {
	if g.timer != nil {
		g.timer.Stop()
	}
	if g.stopAccepted != nil {
		g.stopAccepted()
	}
	g.stopAccess()
}

func (e *entry) owns(p auth.Principal) bool {
	return e.user == p.User.ID && e.session == p.Session.ID
}

// The caller holds e.mu.
func (e *entry) grant(p auth.Principal, now time.Time) *share {
	if g := e.shares[p.User.ID]; g != nil && g.session == p.Session.ID && g.live(now) {
		return g
	}
	return nil
}

func (e *entry) attachment(g *share) *terminalAttachment {
	if g == nil {
		return e.ownerAttachment
	}
	return g.attachment
}

func (e *entry) notify() {
	if e.notifySharing != nil {
		e.notifySharing()
	}
	if e.changed != nil {
		close(e.changed)
	}
	e.changed = make(chan struct{})
}

func (e *entry) control(g *share, a *terminalAttachment) *dockwellv1.TerminalControl {
	return &dockwellv1.TerminalControl{
		AttachmentId:  a.id,
		CanWrite:      !e.writerUnconfirmed && e.writer == g && (g == nil || g.mode == join),
		Generation:    e.generation,
		Requesting:    g != nil && g.requesting,
		ChangePending: e.writerPending != nil,
	}
}

func (h *Handler) reachable(p auth.Principal, terminalID string) (*entry, *share, error) {
	h.mu.Lock()
	e := h.terms[terminalID]
	h.mu.Unlock()
	if e != nil {
		e.mu.Lock()
		g := e.grant(p, h.now())
		open := !e.closed && (e.owns(p) || g != nil)
		e.mu.Unlock()
		if open {
			return e, g, nil
		}
	}
	return nil, nil, terminalNotFound(terminalID)
}

func noInvitation() error {
	return authapi.ReasonError(connect.CodeNotFound,
		errors.New("this terminal invitation is no longer available. Ask the terminal owner for a new one"), "not_found")
}

func (h *Handler) sharingAgent(ctx context.Context, e *entry) (*agentapi.Session, error) {
	srv, err := h.server(ctx, e.server)
	if err != nil {
		return nil, err
	}
	s, err := h.session(ctx, srv)
	if err != nil {
		return nil, err
	}
	if !s.SharesTerminals() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("update this server's agent to share a terminal"), "agent_outdated")
	}
	return s, nil
}

// terminalMember applies OpenTerminal's install-admin boundary.
func terminalMember(ctx context.Context, tx *store.Tx, userID string) (store.User, error) {
	user, err := tx.GetUser(ctx, userID)
	if err != nil {
		return store.User{}, err
	}
	if user.RemovedAt == nil {
		grants, err := tx.Grants(ctx, userID)
		if err != nil {
			return store.User{}, err
		}
		for _, g := range grants {
			if g.ProjectID == store.Install && store.RoleRank(g.Role) >= store.RoleRank(store.RoleAdmin) {
				return user, nil
			}
		}
	}
	return store.User{}, store.ErrNotFound
}

func (h *Handler) shareEvent(ctx context.Context, tx *store.Tx, e *entry, actor, action string, detail ShareEvent) error {
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return tx.RecordEvent(ctx, store.Event{
		ID: id.New(id.Event), At: h.now(), Subject: e.id, Target: e.server, Actor: actor,
		Action: action, Surface: store.SurfaceOf(actor), Detail: string(body),
	})
}

func (h *Handler) recordShare(ctx context.Context, e *entry, actor, action string, detail ShareEvent) error {
	ctx = context.WithoutCancel(ctx)
	return h.db.Update(ctx, func(tx *store.Tx) error {
		return h.shareEvent(ctx, tx, e, actor, action, detail)
	})
}

// InviteTerminal offers one member a short-lived, single-use invitation.
func (h *Handler) InviteTerminal(ctx context.Context, req *connect.Request[dockwellv1.InviteTerminalRequest]) (*connect.Response[dockwellv1.InviteTerminalResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	e, err := h.mine(p, m.GetTerminalId())
	if err != nil {
		return nil, err
	}
	mode, userID := m.GetMode(), m.GetUserId()
	if mode != view && mode != join {
		return nil, authapi.Invalid(errors.New("choose whether the member can view or join the terminal"))
	}
	if userID == p.User.ID || userID == "" {
		return nil, authapi.Invalid(errors.New("choose another member to invite"))
	}
	if _, err := h.sharingAgent(ctx, e); err != nil {
		return nil, err
	}
	access, stop := h.auth.FollowUserAccess(context.Background(), userID)
	g := &share{id: rand.Text(), user: userID, mode: mode, access: access, stopAccess: stop, preparing: true}
	e.mu.Lock()
	var oldMove *writerMove
	oldReason := ""
	old := e.shares[userID]
	if !e.closed && old != nil && !old.preparing && !old.live(h.now()) {
		oldReason = shareEnding(old, h.now())
		oldMove = e.removeShare(old)
	} else {
		old = nil
	}
	switch {
	case e.closed:
		err = terminalNotFound(e.id)
	case e.shares[userID] != nil:
		err = authapi.ReasonError(connect.CodeAlreadyExists, errors.New("this member already has access or an invitation"), "already_shared")
	case len(e.shares) >= maxShares:
		err = authapi.ReasonError(connect.CodeResourceExhausted, errors.New("this terminal has eight shares. Revoke one to invite another member"), "too_many_shares")
	default:
		if e.shares == nil {
			e.shares = make(map[string]*share)
		}
		e.shares[userID] = g
	}
	e.mu.Unlock()
	if old != nil {
		h.recordDroppedShare(e, old, oldMove, oldReason)
	}
	if err != nil {
		stop()
		return nil, err
	}

	client, _ := authapi.ClientFrom(ctx)
	var giveBack func()
	var name string
	ctx = context.WithoutCancel(ctx)
	err = h.db.Update(ctx, func(tx *store.Tx) error {
		member, err := terminalMember(ctx, tx, userID)
		if errors.Is(err, store.ErrNotFound) || access.Err() != nil {
			return authapi.ReasonError(connect.CodeNotFound,
				errors.New("this member can't open a terminal on this server. Choose an admin or the install owner"), "not_found")
		}
		if err != nil {
			return err
		}
		name = member.Name
		if mode == join {
			giveBack, err = h.auth.HoldStepUp(ctx, client, p, m.GetProof(), auth.StepUpInviteTerminalJoin, e.id+":"+userID)
			if err != nil {
				return authapi.StepUpRefused(err)
			}
		}
		return h.shareEvent(ctx, tx, e, p.Actor(), EventInvite, ShareEvent{UserID: userID, Mode: mode})
	})
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.shares[userID] != g {
		if err != nil && giveBack != nil {
			giveBack()
		}
		return nil, terminalNotFound(e.id)
	}
	if err != nil || access.Err() != nil {
		delete(e.shares, userID)
		g.stop()
		if err == nil {
			return nil, noInvitation()
		}
		if giveBack != nil {
			giveBack()
		}
		return nil, h.rpcError(ctx, err)
	}
	g.name, g.preparing = name, false
	e.everShared = true
	h.expireShare(e, g, inviteFor)
	context.AfterFunc(access, func() { h.shareAccessEnded(e, g) })
	e.notify()
	return connect.NewResponse(&dockwellv1.InviteTerminalResponse{}), nil
}

// AcceptTerminal binds a personal invitation to the browser session accepting it.
func (h *Handler) AcceptTerminal(ctx context.Context, req *connect.Request[dockwellv1.AcceptTerminalRequest]) (*connect.Response[dockwellv1.AcceptTerminalResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	e := h.terms[req.Msg.GetTerminalId()]
	h.mu.Unlock()
	if e == nil {
		return nil, noInvitation()
	}
	e.mu.Lock()
	g := e.shares[p.User.ID]
	if e.closed || g == nil || g.preparing || g.accepting || g.session != "" || g.id != req.Msg.GetInvitationId() || !g.live(h.now()) {
		e.mu.Unlock()
		return nil, noInvitation()
	}
	g.accepting = true
	deadline := g.expires
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		g.accepting = false
		e.mu.Unlock()
	}()

	client, _ := authapi.ClientFrom(ctx)
	var giveBack func()
	if g.mode == join {
		giveBack, err = h.auth.HoldStepUp(ctx, client, p, req.Msg.GetProof(), auth.StepUpAcceptTerminalJoin, e.id+":"+g.id)
		if err != nil {
			return nil, authapi.StepUpRefused(err)
		}
	}
	accepted, stop := h.auth.Follow(context.Background(), client, p)
	ctx = context.WithoutCancel(ctx)
	err = h.db.Update(ctx, func(tx *store.Tx) error {
		if _, err := terminalMember(ctx, tx, p.User.ID); errors.Is(err, store.ErrNotFound) {
			return noInvitation()
		} else if err != nil {
			return err
		}
		if accepted.Err() != nil || g.access.Err() != nil || !h.now().Before(deadline) {
			return noInvitation()
		}
		return h.shareEvent(ctx, tx, e, p.Actor(), EventAccept, ShareEvent{UserID: p.User.ID, Mode: g.mode})
	})
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		stop()
		if giveBack != nil {
			giveBack()
		}
		return nil, h.rpcError(ctx, err)
	}
	if e.closed || e.shares[p.User.ID] != g || !g.live(h.now()) || accepted.Err() != nil {
		stop()
		return nil, noInvitation()
	}
	g.session, g.accepted, g.stopAccepted = p.Session.ID, accepted, stop
	h.expireShare(e, g, terminal.DetachedFor)
	context.AfterFunc(accepted, func() { h.shareAccessEnded(e, g) })
	e.notify()
	t := e.protoLocked()
	t.ShareMode = g.mode
	return connect.NewResponse(&dockwellv1.AcceptTerminalResponse{Terminal: t}), nil
}

type writerMove struct {
	to         *share
	generation uint64
}

// UpdateTerminalControl lets a participant request or cancel, and the owner decide.
func (h *Handler) UpdateTerminalControl(ctx context.Context, req *connect.Request[dockwellv1.UpdateTerminalControlRequest]) (*connect.Response[dockwellv1.UpdateTerminalControlResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	e, g, err := h.reachable(p, req.Msg.GetTerminalId())
	if err != nil {
		return nil, err
	}
	move, reason, err := h.decideControl(e, p, g, req.Msg)
	if err != nil {
		return nil, err
	}
	if move != nil {
		if err := h.changeWriter(ctx, e, move, p.Actor(), reason); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(&dockwellv1.UpdateTerminalControlResponse{}), nil
}

func (h *Handler) decideControl(e *entry, p auth.Principal, g *share, req *dockwellv1.UpdateTerminalControlRequest) (*writerMove, string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, "", terminalNotFound(e.id)
	}
	switch req.GetAction() {
	case dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_REQUEST, dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_CANCEL_REQUEST:
		if g == nil || g.mode != join || !g.live(h.now()) || !g.connected() {
			return nil, "", noControl()
		}
		if e.writerPending != nil && e.writerPending.to == g {
			return nil, "", authapi.ReasonError(connect.CodeAborted, errors.New("control is changing. Try again in a moment"), "control_pending")
		}
		g.requesting = req.GetAction() == dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_REQUEST && e.writer != g
		e.notify()
		return nil, "", nil
	case dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_HAND_OFF, dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_DECLINE_REQUEST,
		dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_TAKE_BACK:
		if !e.owns(p) {
			return nil, "", terminalNotFound(e.id)
		}
		if e.writerPending != nil {
			return nil, "", authapi.ReasonError(connect.CodeAborted, errors.New("control is changing. Try again in a moment"), "control_pending")
		}
		if req.GetAction() == dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_TAKE_BACK {
			if e.writer != nil || e.writerUnconfirmed {
				return e.reserveWriter(nil), "took back", nil
			}
			return nil, "", nil
		}
		to := e.shares[req.GetUserId()]
		if to == nil || to.mode != join || !to.live(h.now()) || !to.connected() || !to.requesting {
			return nil, "", authapi.ReasonError(connect.CodeFailedPrecondition,
				errors.New("there's no current request from this member. Ask them to open the terminal and request control"), "no_control_request")
		}
		if req.GetAction() == dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_DECLINE_REQUEST {
			to.requesting = false
			e.notify()
			return nil, "", nil
		}
		return e.reserveWriter(to), "handed off", nil
	default:
		return nil, "", authapi.Invalid(errors.New("choose how to change control of this terminal"))
	}
}

func (g *share) connected() bool {
	return g.attachment != nil && g.attachment.link != nil
}

// reserveWriter orders decisions without keeping the terminal locked over I/O.
// The old writer remains authorized until the agent applies the move.
func (e *entry) reserveWriter(to *share) *writerMove {
	e.nextGeneration++
	move := &writerMove{to: to, generation: e.nextGeneration}
	e.writerPending = move
	e.notify()
	return move
}

func (h *Handler) changeWriter(ctx context.Context, e *entry, move *writerMove, actor, reason string) error {
	ctx = context.WithoutCancel(ctx)
	user, participant := e.user, ""
	if to := move.to; to != nil {
		user, participant = to.user, to.id
	}
	s, err := h.sharingAgent(ctx, e)
	if err == nil {
		err = h.recordShare(ctx, e, actor, EventControl, ShareEvent{UserID: user, Reason: reason})
	}
	// A revoke can reserve a newer move while the audit record is being written.
	e.mu.Lock()
	current := !e.closed && e.writerPending == move
	e.mu.Unlock()
	if !current {
		return authapi.ReasonError(connect.CodeAborted, errors.New("control changed. Try again"), "control_pending")
	}
	attempted := err == nil
	if attempted {
		err = s.SetTerminalWriter(ctx, e.id, participant, move.generation)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.writerPending != move {
		return authapi.ReasonError(connect.CodeAborted, errors.New("control changed. Try again"), "control_pending")
	}
	e.writerPending = nil
	if err == nil {
		e.writer, e.generation, e.writerUnconfirmed = move.to, move.generation, false
		if move.to != nil {
			move.to.requesting = false
		}
	} else if attempted {
		// The agent may have applied the move without acknowledging it.
		e.writerUnconfirmed = true
	}
	e.notify()
	if err != nil {
		return h.rpcError(ctx, err)
	}
	return nil
}

// RevokeTerminalShare removes an invitation or accepted share.
func (h *Handler) RevokeTerminalShare(ctx context.Context, req *connect.Request[dockwellv1.RevokeTerminalShareRequest]) (*connect.Response[dockwellv1.RevokeTerminalShareResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	e := h.terms[req.Msg.GetTerminalId()]
	h.mu.Unlock()
	if e == nil {
		return nil, noInvitation()
	}
	e.mu.Lock()
	user, reason := req.Msg.GetUserId(), "revoked"
	owner := e.owns(p)
	if !owner {
		if user != "" && user != p.User.ID {
			e.mu.Unlock()
			return nil, noInvitation()
		}
		user, reason = p.User.ID, "left"
	}
	g := e.shares[user]
	if e.closed || g == nil || g.preparing {
		e.mu.Unlock()
		return nil, noInvitation()
	}
	if g.session == "" {
		reason = "invitation revoked"
		if !owner {
			reason = "invitation declined"
			if !g.live(h.now()) || req.Msg.GetInvitationId() != g.id {
				e.mu.Unlock()
				return nil, noInvitation()
			}
		}
	} else if !owner && (g.session != p.Session.ID || req.Msg.GetInvitationId() != "") {
		e.mu.Unlock()
		return nil, noInvitation()
	}
	move := e.removeShare(g)
	e.mu.Unlock()
	err = h.recordShare(ctx, e, p.Actor(), EventRevoke, ShareEvent{UserID: g.user, Mode: g.mode, Reason: reason})
	h.restoreOwner(e, move)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.RevokeTerminalShareResponse{}), nil
}

func (h *Handler) shareAccessEnded(e *entry, g *share) {
	e.mu.Lock()
	if e.closed || e.shares[g.user] != g {
		e.mu.Unlock()
		return
	}
	reason := shareEnding(g, h.now())
	move := e.removeShare(g)
	e.mu.Unlock()
	h.recordDroppedShare(e, g, move, reason)
}

func shareEnding(g *share, now time.Time) string {
	expired := !g.expires.IsZero() && !now.Before(g.expires)
	switch {
	case g.session == "" && expired:
		return "invitation expired"
	case g.session == "":
		return "invitation revoked"
	case expired:
		return "access expired"
	case g.access.Err() == nil:
		return "session ended"
	default:
		return "access ended"
	}
}

// expireShare sets the deadline of an offer or detached grant under e.mu.
func (h *Handler) expireShare(e *entry, g *share, after time.Duration) {
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.expires = time.Time{}
	if after <= 0 {
		return
	}
	deadline := h.now().Add(after)
	g.expires = deadline
	g.timer = time.AfterFunc(after, func() {
		e.mu.Lock()
		if e.closed || e.shares[g.user] != g || !g.expires.Equal(deadline) {
			e.mu.Unlock()
			return
		}
		reason := "access expired"
		if g.session == "" {
			reason = "invitation expired"
		}
		move := e.removeShare(g)
		e.mu.Unlock()
		h.recordDroppedShare(e, g, move, reason)
	})
}

func (h *Handler) recordDroppedShare(e *entry, g *share, move *writerMove, reason string) {
	if err := h.recordShare(context.Background(), e, "system", EventRevoke, ShareEvent{UserID: g.user, Mode: g.mode, Reason: reason}); err != nil {
		h.logger.Error("can't record a terminal share ending", slog.String("terminal", e.id), slog.Any("error", err))
	}
	h.restoreOwner(e, move)
}

func (h *Handler) restoreOwner(e *entry, move *writerMove) {
	if move != nil {
		if err := h.changeWriter(context.Background(), e, move, "system", "participant access ended"); err != nil {
			h.logger.Warn("can't give terminal control back to its owner", slog.String("terminal", e.id), slog.Any("error", err))
		}
	}
}

func (e *entry) removeShare(g *share) *writerMove {
	delete(e.shares, g.user)
	g.stop()
	if e.writer == g || (e.writerPending != nil && e.writerPending.to == g) {
		return e.reserveWriter(nil)
	}
	e.notify()
	return nil
}

func (h *Handler) listShared(e *entry, p auth.Principal, out *dockwellv1.ListTerminalsResponse) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	if e.owns(p) {
		t := e.protoLocked()
		for _, g := range e.shares {
			if g.preparing || !g.live(h.now()) {
				continue
			}
			shared := &dockwellv1.TerminalShare{
				UserId: g.user, Name: g.name, Mode: g.mode, Connected: g.connected(), RequestingControl: g.requesting, HasControl: g == e.writer && !e.writerUnconfirmed,
			}
			if g.session == "" {
				shared.ExpireTime = timestamppb.New(g.expires)
			}
			t.Shares = append(t.Shares, shared)
		}
		slices.SortFunc(t.Shares, func(a, b *dockwellv1.TerminalShare) int {
			if n := strings.Compare(a.GetName(), b.GetName()); n != 0 {
				return n
			}
			return strings.Compare(a.GetUserId(), b.GetUserId())
		})
		out.Terminals = append(out.Terminals, t)
	} else if g := e.shares[p.User.ID]; g != nil && !g.preparing && g.live(h.now()) {
		switch g.session {
		case "":
			out.Invitations = append(out.Invitations, &dockwellv1.TerminalInvitation{
				TerminalId: e.id, ServerId: e.server, InvitationId: g.id, Title: e.title, OwnerName: e.ownerName, Mode: g.mode, ExpireTime: timestamppb.New(g.expires),
			})
		case p.Session.ID:
			t := e.protoLocked()
			t.ShareMode = g.mode
			out.Terminals = append(out.Terminals, t)
		}
	}
}

func terminalNotFound(terminalID string) error {
	return authapi.ReasonError(connect.CodeNotFound,
		fmt.Errorf("you have no open terminal %s here. It may have ended; open another", terminalID), "not_found")
}

func (h *Handler) notifySharing() {
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	close(h.sharingChanged)
	h.sharingChanged = make(chan struct{})
}

// WatchTerminalSharing sends only shares reachable from this sign-in.
func (h *Handler) WatchTerminalSharing(ctx context.Context, req *connect.Request[dockwellv1.WatchTerminalSharingRequest], stream *connect.ServerStream[dockwellv1.WatchTerminalSharingResponse]) error {
	p, err := person(ctx)
	if err != nil {
		return err
	}
	beat := time.NewTicker(h.heartbeatEvery)
	defer beat.Stop()
	for {
		h.watchMu.Lock()
		changed := h.sharingChanged
		h.watchMu.Unlock()
		h.mu.Lock()
		list := make([]*entry, 0, len(h.terms))
		for _, e := range h.terms {
			list = append(list, e)
		}
		h.mu.Unlock()
		slices.SortFunc(list, func(a, b *entry) int { return a.opened.Compare(b.opened) })
		out := &dockwellv1.ListTerminalsResponse{}
		for _, e := range list {
			h.listShared(e, p, out)
		}
		shared := slices.DeleteFunc(out.GetTerminals(), func(t *dockwellv1.Terminal) bool {
			return t.GetShareMode() == 0 && len(t.GetShares()) == 0
		})
		if err := stream.Send(&dockwellv1.WatchTerminalSharingResponse{Invitations: out.GetInvitations(), Terminals: shared}); err != nil {
			return err
		}
		if req.Msg.GetSnapshotOnly() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		case <-beat.C:
		}
	}
}
