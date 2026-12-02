// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/control/identity"
)

// Mover hands the control plane to a new machine for a move (ADR 0126). Its
// methods take no client certificate: the move's ticket lets the new machine
// in, as a join ticket lets a new server in.
type Mover interface {
	Receive(ctx context.Context, req *agentv1.ReceiveControlRequest, peer string, send func(*agentv1.ReceiveControlResponse) error) error
	Finish(ctx context.Context, req *agentv1.FinishControlMoveRequest) (*agentv1.FinishControlMoveResponse, error)
	// Undo hands the control plane a move brought here back to the old control
	// server, server, which asks with its own certificate. replaced says that
	// certificate is one this store replaced, which only the move's old control
	// server may ask with.
	Undo(ctx context.Context, server string, replaced bool, req *agentv1.CommitControlUndoRequest) (*agentv1.CommitControlUndoResponse, error)
}

// Generations says the generation the control plane leads under, for each
// welcome, and hears what each agent says it has seen (ADR 0126).
type Generations interface {
	// Current is the generation to welcome agents with, nil before the
	// control plane knows it.
	Current() *agentv1.Generation
	// Admit hears the highest generation a server's agent says it has seen, and
	// says how to answer its hello: welcome it, tell it where the control plane
	// went (moved), or refuse it, as when that generation is a valid one above
	// this control plane's, which stops it leading. follows says the agent
	// follows a ControlMoved.
	Admit(ctx context.Context, server string, seen *agentv1.Generation, follows bool) (moved *agentv1.ControlMoved, err error)
}

// WithMover has the agent listener hand the control plane over for moves.
func WithMover(m Mover) Option {
	return func(h *Handler) { h.mover = m }
}

// WithGenerations welcomes agents with the control plane's generation, and
// stops leading when one has seen a higher one.
func WithGenerations(g Generations) Option {
	return func(h *Handler) { h.generations = g }
}

var errNoMove = connect.NewError(connect.CodeFailedPrecondition, errors.New("this control plane has no move waiting. Start one under Settings, Control plane, on the control server"))

// ReceiveControl hands the control plane over to the machine that holds a
// move's ticket.
func (h *Handler) ReceiveControl(ctx context.Context, req *connect.Request[agentv1.ReceiveControlRequest], stream *connect.ServerStream[agentv1.ReceiveControlResponse]) error {
	if h.mover == nil {
		return errNoMove
	}
	return h.mover.Receive(ctx, req.Msg, req.Peer().Addr, stream.Send)
}

// FinishControlMove commits a move the new machine holds the whole bundle of.
func (h *Handler) FinishControlMove(ctx context.Context, req *connect.Request[agentv1.FinishControlMoveRequest]) (*connect.Response[agentv1.FinishControlMoveResponse], error) {
	if h.mover == nil {
		return nil, errNoMove
	}
	res, err := h.mover.Finish(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// UndoControlMove refuses requesters that cannot verify the durable return proof.
func (h *Handler) UndoControlMove(context.Context, *connect.Request[agentv1.UndoControlMoveRequest]) (*connect.Response[agentv1.UndoControlMoveResponse], error) {
	return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the old control server needs an update to finish the undo safely. Update Dockwell there and run the undo again"))
}

// CommitControlUndo asks the receiving server for its durable return proof.
func (h *Handler) CommitControlUndo(ctx context.Context, req *connect.Request[agentv1.CommitControlUndoRequest]) (*connect.Response[agentv1.CommitControlUndoResponse], error) {
	if h.mover == nil {
		return nil, errNoMove
	}
	peer, err := requireServer(ctx)
	if err != nil {
		return nil, err
	}
	// Check the identity even for a replaced credential, so Handover can
	// authenticate the request and give the appropriate refusal.
	replaced := false
	if _, err := h.auth.CheckConnection(ctx, peer.ServerID, peer.Serial); err != nil {
		if !errors.Is(err, identity.ErrStaleCertificate) {
			return nil, h.rpcError(ctx, err)
		}
		if _, err := h.auth.CheckServer(ctx, peer.ServerID); err != nil {
			return nil, h.rpcError(ctx, err)
		}
		replaced = true
	}
	res, err := h.mover.Undo(ctx, peer.ServerID, replaced, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// takeOnce takes the certificate a server connected with as its current one,
// once, when the control plane went back to a store from before the CA signed
// it, as an undone move does (ADR 0073, ADR 0126). It reports whether it did.
func (h *Handler) takeOnce(ctx context.Context, peer Peer) bool {
	if !h.auth.TakesCertificates() {
		return false
	}
	took, err := h.auth.TakeOnce(ctx, peer.ServerID, peer.Cert)
	if err != nil {
		h.logger.WarnContext(ctx, "can't take a certificate signed while another control plane of the install led", slog.String("server", peer.ServerID), slog.String("error", err.Error()))
	}
	return took
}

// FollowsControlMoves reports an agent that follows a ControlMoved.
func (s *Session) FollowsControlMoves() bool { return s.followsControlMoves }

// TellControlMoved tells each connected agent but skip's where the control
// plane went, and returns the servers whose agents follow it.
func (a *Agents) TellControlMoved(moved *agentv1.ControlMoved, skip string) []string {
	a.mu.Lock()
	sessions := make([]*Session, 0, len(a.sessions))
	for server, s := range a.sessions {
		if server != skip && s.followsControlMoves {
			sessions = append(sessions, s)
		}
	}
	a.mu.Unlock()
	var told []string
	for _, s := range sessions {
		if err := s.write(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_ControlMoved{ControlMoved: moved}}); err == nil {
			told = append(told, s.server)
		}
	}
	return told
}

// EndControlWayBack has the old control server drop the key that undoes a move
// there, and reports whether it held one.
func (s *Session) EndControlWayBack(ctx context.Context, moveID string) (bool, error) {
	if !s.followsControlMoves {
		return false, ErrOlderAgent
	}
	result, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_EndControlWayBack{EndControlWayBack: &agentv1.EndControlWayBackCall{MoveId: moveID}}}, EndControlWayBackTimeout, nil)
	if err != nil {
		return false, err
	}
	return result.GetEndControlWayBack().GetDropped(), nil
}

// EndControlWayBackTimeout bounds dropping a move's key, a file's removal.
const EndControlWayBackTimeout = 20 * time.Second
