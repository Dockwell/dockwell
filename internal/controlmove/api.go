// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

// APIConfig is what the public API of moves reads and acts with.
type APIConfig struct {
	DB      *store.DB
	Auth    *auth.Service
	Agents  *agentapi.Agents
	Install string
	// ControlServer is this server's ID.
	ControlServer func() string
	// AgentURL is where the servers reach this control plane now.
	AgentURL func(context.Context) (string, error)
	// JoinURLs are where a new machine reaches it, in the order to try.
	JoinURLs func(context.Context) ([]string, error)
	CAPin    string
	// PanelDomain is the panel's domain now, and whether a tunnel or a proxy
	// serves it.
	PanelDomain func() (string, bool)
	// ControlDir is the control plane's folder.
	ControlDir string
	Logger     *slog.Logger
	Now        func() time.Time
}

// API serves ControlMoveService.
type API struct {
	cfg APIConfig
}

var _ dockwellv1connect.ControlMoveServiceHandler = (*API)(nil)

// NewAPI serves the public API of moves.
func NewAPI(cfg APIConfig) *API {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &API{cfg: cfg}
}

func (a *API) unavailable(ctx context.Context, err error) error {
	var refused *connect.Error
	if errors.As(err, &refused) {
		return refused
	}
	a.cfg.Logger.ErrorContext(ctx, "can't read or record a control plane move", "error", err)
	return connect.NewError(connect.CodeUnavailable, errors.New("the control plane's moves can't be read right now. Try again"))
}

func owner(ctx context.Context) (auth.Principal, auth.Client, error) {
	p, _ := authapi.PrincipalFrom(ctx)
	client, _ := authapi.ClientFrom(ctx)
	if p.Token != nil || p.Session.ID == "" {
		return p, client, authapi.StepUpRefused(auth.ErrNeedsSession)
	}
	if p.User.Role != store.RoleOwner {
		return p, client, connect.NewError(connect.CodePermissionDenied, errors.New("only the owner can move the control plane"))
	}
	return p, client, nil
}

func requireOwner(ctx context.Context, tx *store.Tx, p auth.Principal) error {
	current, err := tx.Owner(ctx)
	if err != nil {
		return err
	}
	if current.ID != p.User.ID {
		return connect.NewError(connect.CodePermissionDenied, errors.New("only the current owner can move the control plane"))
	}
	return nil
}

func (a *API) env(ctx context.Context) (PlanEnv, error) {
	agentURL, err := a.cfg.AgentURL(ctx)
	if err != nil {
		return PlanEnv{}, err
	}
	domain, behind := a.cfg.PanelDomain()
	return PlanEnv{
		DB: a.cfg.DB, Install: a.cfg.Install, ControlServer: a.cfg.ControlServer(), AgentURL: agentURL,
		PanelDomain: domain, PanelBehindProxy: behind, Now: a.cfg.Now, ControlDir: a.cfg.ControlDir,
		Follows: func(server string) bool {
			if a.cfg.Agents == nil {
				return false
			}
			s, ok := a.cfg.Agents.Session(server)
			return ok && s.FollowsControlMoves()
		},
	}, nil
}

func panelOf(p dockwellv1.ControlMovePanel) string {
	switch p {
	case dockwellv1.ControlMovePanel_CONTROL_MOVE_PANEL_DNS:
		return PanelDNS
	case dockwellv1.ControlMovePanel_CONTROL_MOVE_PANEL_PROXY:
		return PanelProxy
	default:
		return ""
	}
}

func panelProto(p string) dockwellv1.ControlMovePanel {
	switch p {
	case PanelDNS:
		return dockwellv1.ControlMovePanel_CONTROL_MOVE_PANEL_DNS
	case PanelProxy:
		return dockwellv1.ControlMovePanel_CONTROL_MOVE_PANEL_PROXY
	default:
		return dockwellv1.ControlMovePanel_CONTROL_MOVE_PANEL_UNSPECIFIED
	}
}

func followProto(f string) dockwellv1.ControlMoveFollow {
	switch f {
	case FollowDNS:
		return dockwellv1.ControlMoveFollow_CONTROL_MOVE_FOLLOW_DNS
	case FollowTold:
		return dockwellv1.ControlMoveFollow_CONTROL_MOVE_FOLLOW_TOLD
	case FollowCommand:
		return dockwellv1.ControlMoveFollow_CONTROL_MOVE_FOLLOW_COMMAND
	case FollowOld:
		return dockwellv1.ControlMoveFollow_CONTROL_MOVE_FOLLOW_OLD_CONTROL_SERVER
	default:
		return dockwellv1.ControlMoveFollow_CONTROL_MOVE_FOLLOW_UNSPECIFIED
	}
}

// PlanProto is a plan as the API says it.
func PlanProto(p Plan) *dockwellv1.ControlMovePlan {
	out := &dockwellv1.ControlMovePlan{
		Address: p.Address, Digest: p.Digest, Steps: p.Steps, Blockers: p.Blockers, Warnings: p.Warnings,
		PanelDomain: p.PanelDomain, Panel: panelProto(p.Panel), WayBackDays: int32(p.WayBackDays), //nolint:gosec // days fit
	}
	for _, s := range p.Servers {
		out.Servers = append(out.Servers, &dockwellv1.ControlMoveServer{Id: s.ID, Name: s.Name, Follow: followProto(s.Follow), RepointCommand: s.RepointCommand})
	}
	return out
}

func stamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// moveProto is a move as the API says it, with each server's arrival on the
// control server it moved to.
func (a *API) moveProto(ctx context.Context, tx *store.Tx, m store.ControlMove) (*dockwellv1.ControlMove, error) {
	out := &dockwellv1.ControlMove{
		Id: m.ID, Address: m.Address, Here: m.Here(), MovedAt: stamp(m.MovedAt), ConfirmedAt: stamp(m.ConfirmedAt),
		FromServer: m.FromServer, WayBackUntil: stamp(m.WayBackUntil), Problem: m.Problem,
		Panel: panelProto(m.Panel), PanelDomain: m.PanelDomain, Actor: m.Actor, Receiver: m.Receiver,
	}
	switch m.State {
	case store.ControlMoveReady:
		out.State, out.Expires = dockwellv1.ControlMoveState_CONTROL_MOVE_STATE_READY, stamp(m.ExpiresAt)
		if !a.cfg.Now().Before(m.ExpiresAt) {
			out.State, out.Problem = dockwellv1.ControlMoveState_CONTROL_MOVE_STATE_CANCELLED, "The ticket ran out before the new machine used it"
		}
	case store.ControlMoveHandingOver:
		out.State = dockwellv1.ControlMoveState_CONTROL_MOVE_STATE_HANDING_OVER
	case store.ControlMoveMoved:
		out.State = dockwellv1.ControlMoveState_CONTROL_MOVE_STATE_MOVED
	case store.ControlMoveConfirmed:
		out.State = dockwellv1.ControlMoveState_CONTROL_MOVE_STATE_CONFIRMED
	default:
		out.State = dockwellv1.ControlMoveState_CONTROL_MOVE_STATE_CANCELLED
	}
	if !m.Here() {
		return out, nil
	}
	servers, err := tx.ListServers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range servers {
		s := &servers[i]
		if s.ID == m.FromServer {
			out.FromServerName = s.Name
		}
		if s.ID == a.cfg.ControlServer() {
			continue
		}
		ms := &dockwellv1.ControlMoveServer{Id: s.ID, Name: s.Name}
		if a.cfg.Agents != nil {
			_, ms.Arrived = a.cfg.Agents.Session(s.ID)
		}
		if !ms.Arrived && s.LastSeenAt != nil && !s.LastSeenAt.Before(m.ReceivedAt) {
			ms.Arrived = true
		}
		switch {
		case s.ID == m.FromServer:
			ms.Follow = dockwellv1.ControlMoveFollow_CONTROL_MOVE_FOLLOW_OLD_CONTROL_SERVER
		case !ms.Arrived:
			ms.Follow, ms.RepointCommand = dockwellv1.ControlMoveFollow_CONTROL_MOVE_FOLLOW_COMMAND, RepointCommand(m.Address)
		}
		out.Servers = append(out.Servers, ms)
	}
	return out, nil
}

// GetControlMove says where the newest move stands.
func (a *API) GetControlMove(ctx context.Context, _ *connect.Request[dockwellv1.GetControlMoveRequest]) (*connect.Response[dockwellv1.GetControlMoveResponse], error) {
	out := &dockwellv1.GetControlMoveResponse{}
	err := a.cfg.DB.View(ctx, func(tx *store.Tx) error {
		m, err := tx.LatestControlMove(ctx)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		out.Move, err = a.moveProto(ctx, tx, m)
		return err
	})
	if err != nil {
		return nil, a.unavailable(ctx, err)
	}
	return connect.NewResponse(out), nil
}

// PlanControlMove says what a move would do.
func (a *API) PlanControlMove(ctx context.Context, req *connect.Request[dockwellv1.PlanControlMoveRequest]) (*connect.Response[dockwellv1.PlanControlMoveResponse], error) {
	if _, _, err := owner(ctx); err != nil {
		return nil, err
	}
	env, err := a.env(ctx)
	if err != nil {
		return nil, a.unavailable(ctx, err)
	}
	p, err := MakePlan(ctx, env, PlanInput{Address: req.Msg.GetAddress(), Panel: panelOf(req.Msg.GetPanel())})
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	return connect.NewResponse(&dockwellv1.PlanControlMoveResponse{Plan: PlanProto(p)}), nil
}

// StartControlMove makes a move's ticket, with the owner's fresh passkey bound
// to the plan they read.
func (a *API) StartControlMove(ctx context.Context, req *connect.Request[dockwellv1.StartControlMoveRequest]) (*connect.Response[dockwellv1.StartControlMoveResponse], error) {
	p, client, err := owner(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.GetDigest() == "" {
		return nil, authapi.Invalid(errors.New("read the plan first: starting a move takes its digest"))
	}
	env, err := a.env(ctx)
	if err != nil {
		return nil, a.unavailable(ctx, err)
	}
	urls, err := a.cfg.JoinURLs(ctx)
	if err != nil {
		return nil, a.unavailable(ctx, err)
	}
	started, err := Start(ctx, env, StartInput{
		PlanInput: PlanInput{Address: req.Msg.GetAddress(), Panel: panelOf(req.Msg.GetPanel())},
		Digest:    req.Msg.GetDigest(), Actor: p.Actor(), Surface: client.Surface(p), JoinURLs: urls, CAPin: a.cfg.CAPin,
		Within: func(ctx context.Context, tx *store.Tx) error {
			if err := requireOwner(ctx, tx, p); err != nil {
				return err
			}
			if err := a.cfg.Auth.UseStepUpIn(ctx, tx, client, p, req.Msg.GetProof(), auth.StepUpStartControlMove, req.Msg.GetDigest()); err != nil {
				return authapi.StepUpRefused(err)
			}
			return nil
		},
	})
	switch {
	case errors.Is(err, ErrPlanChanged):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	case err != nil:
		var refused *connect.Error
		if errors.As(err, &refused) {
			return nil, refused
		}
		var invalid invalidPlan
		if errors.As(err, &invalid) {
			return nil, authapi.Invalid(err)
		}
		return nil, a.unavailable(ctx, err)
	}
	var out *dockwellv1.ControlMove
	if err := a.cfg.DB.View(ctx, func(tx *store.Tx) error {
		m, err := tx.ControlMove(ctx, started.Move.ID)
		if err != nil {
			return err
		}
		out, err = a.moveProto(ctx, tx, m)
		return err
	}); err != nil {
		return nil, a.unavailable(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.StartControlMoveResponse{
		Move: out, Ticket: started.Ticket, InstallCommand: InstallCommand(), ReceiveCommand: ReceiveCommand(),
	}), nil
}

// CancelControlMove voids a move's ticket.
func (a *API) CancelControlMove(ctx context.Context, req *connect.Request[dockwellv1.CancelControlMoveRequest]) (*connect.Response[dockwellv1.CancelControlMoveResponse], error) {
	p, client, err := owner(ctx)
	if err != nil {
		return nil, err
	}
	now := a.cfg.Now()
	err = a.cfg.DB.Update(ctx, func(tx *store.Tx) error {
		if err := requireOwner(ctx, tx, p); err != nil {
			return err
		}
		m, err := tx.ControlMove(ctx, req.Msg.GetMoveId())
		if errors.Is(err, store.ErrNotFound) {
			return connect.NewError(connect.CodeNotFound, errors.New("there's no such move"))
		}
		if err != nil {
			return err
		}
		if m.State != store.ControlMoveReady {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("this move is past waiting for the new machine, so it can't be cancelled here"))
		}
		if _, err := tx.CancelControlMove(ctx, m.ID, "Cancelled before the new machine used the ticket"); err != nil {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: p.Actor(), Surface: client.Surface(p),
			Action: ActionCancelled, Subject: m.ID, Target: m.FromServer, Detail: "Cancelled before the new machine used the ticket",
		})
	})
	if err != nil {
		return nil, a.unavailable(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.CancelControlMoveResponse{}), nil
}

// ConfirmControlMove confirms a move that brought the control plane here, and
// ends the way back from the old control server.
func (a *API) ConfirmControlMove(ctx context.Context, req *connect.Request[dockwellv1.ConfirmControlMoveRequest]) (*connect.Response[dockwellv1.ConfirmControlMoveResponse], error) {
	p, client, err := owner(ctx)
	if err != nil {
		return nil, err
	}
	now := a.cfg.Now()
	var m store.ControlMove
	err = a.cfg.DB.Update(ctx, func(tx *store.Tx) error {
		if err := requireOwner(ctx, tx, p); err != nil {
			return err
		}
		var err error
		m, err = tx.ControlMove(ctx, req.Msg.GetMoveId())
		if errors.Is(err, store.ErrNotFound) {
			return connect.NewError(connect.CodeNotFound, errors.New("there's no such move"))
		}
		if err != nil {
			return err
		}
		if !m.Here() || m.State != store.ControlMoveMoved {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("only a move that brought the control plane here, and isn't confirmed yet, can be confirmed"))
		}
		if err := a.cfg.Auth.UseStepUpIn(ctx, tx, client, p, req.Msg.GetProof(), auth.StepUpConfirmControlMove, m.ID); err != nil {
			return authapi.StepUpRefused(err)
		}
		return recordConfirmation(ctx, tx, m, p.Actor(), client.Surface(p), now)
	})
	if err != nil {
		return nil, a.unavailable(ctx, err)
	}
	if err := a.cfg.DB.Checkpoint(ctx); err != nil {
		return nil, a.unavailable(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.ConfirmControlMoveResponse{WayBackEnded: a.EndWayBack(ctx, m.FromServer)}), nil
}

func recordConfirmation(ctx context.Context, tx *store.Tx, m store.ControlMove, actor, surface string, now time.Time) error {
	ok, err := tx.ConfirmControlMove(ctx, m.ID, now)
	if err != nil {
		return err
	}
	if !ok {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("the move can no longer be confirmed. Check the move's status"))
	}
	return tx.RecordEvent(ctx, store.Event{
		ID: id.New(id.Event), At: now, Actor: actor, Surface: surface,
		Action: ActionConfirmed, Subject: m.ID, Target: m.FromServer,
		Detail: "Confirmed the move; the old control server can't undo it any more",
	})
}

// KeepEndingWayBack asks the old control server to drop the key that undoes a
// confirmed move each minute until it has, including moves confirmed by the CLI.
func (a *API) KeepEndingWayBack(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		var m store.ControlMove
		err := a.cfg.DB.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.PendingWayBack(ctx); return err })
		if err == nil {
			a.EndWayBack(ctx, m.FromServer)
		}
	}
}

// EndWayBack has the old control server drop the key that undoes a confirmed
// move, when server is it and it's connected, and reports whether that's done.
// The control plane calls it as each server connects too.
func (a *API) EndWayBack(ctx context.Context, server string) bool {
	var m store.ControlMove
	err := a.cfg.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		m, err = tx.PendingWayBack(ctx)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		// No confirmed move waits for its way back to end.
		return true
	}
	if err != nil || m.FromServer != server {
		return false
	}
	if a.cfg.Agents == nil {
		return false
	}
	session, ok := a.cfg.Agents.Session(server)
	if !ok {
		return false
	}
	if _, err := session.EndControlWayBack(ctx, m.ID); err != nil {
		a.cfg.Logger.WarnContext(ctx, "the old control server didn't drop the key that undoes the move yet; it's asked again as it next connects",
			slog.String("server", server), slog.String("error", err.Error()))
		return false
	}
	if err := a.cfg.DB.Update(ctx, func(tx *store.Tx) error { return tx.EndControlWayBack(ctx, m.ID) }); err != nil {
		return false
	}
	return true
}
