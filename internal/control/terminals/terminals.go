// SPDX-License-Identifier: AGPL-3.0-only

// Package terminals serves dockwell.v1.TerminalService: a person's shell on a
// server, through its agent, which holds the shell apart from any stream. A
// terminal ends with the session that opened it. Its owner can share its output
// or hand off control. Opening one takes a passkey. Access goes on record;
// what's typed and printed goes nowhere. Nothing here is a revision: a shell isn't
// managed state. See docs/adr/0037-a-terminal-on-a-server.md and
// docs/security/terminal.md.
package terminals

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/agent/terminal"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// Audit events, each naming the terminal as its subject and its server as its
// target. eventOpening goes on record before a shell starts, and what can't go on
// record doesn't start; the rest are on Activity.
const (
	eventOpening     = "terminal.opening"
	EventOpen        = "terminal.open"
	EventOpenFailed  = "terminal.open_failed"
	EventClose       = "terminal.close"
	EventUnconfirmed = "terminal.open_unconfirmed"
)

// Actions are the events of terminals that go on Activity and a server's timeline.
var Actions = []string{EventOpen, EventOpenFailed, EventClose, EventUnconfirmed}

// Told is what a terminal's event on Activity says. It holds nothing typed or
// printed, and only this package writes it.
type Told struct {
	ID        string `json:"id,omitempty"`        // none for one that asked for a passkey and never opened
	Server    string `json:"server,omitempty"`    // by name, for whoever reads the audit log
	Container string `json:"container,omitempty"` // by name, as the agent found it
	// ContainerID is that container's full ID.
	ContainerID string    `json:"container_id,omitempty"`
	Title       string    `json:"title,omitempty"`
	Opened      time.Time `json:"opened,omitzero"`
	Reason      int32     `json:"reason,omitempty"`
	ExitCode    int32     `json:"exit_code,omitempty"`
	Ended       time.Time `json:"ended,omitzero"`
	Message     string    `json:"message,omitempty"`
	Error       string    `json:"error,omitempty"`
}

// ReadTold reads what a terminal's event says.
func ReadTold(detail string) (Told, bool) {
	var t Told
	err := json.Unmarshal([]byte(detail), &t)
	return t, err == nil
}

// Proto is t as the timeline says it.
func (t Told) Proto() *dockwellv1.EventTerminal {
	out := &dockwellv1.EventTerminal{Id: t.ID, Title: t.Title, Error: t.Error, Container: t.Container, ContainerId: t.ContainerID}
	if !t.Opened.IsZero() {
		out.OpenTime = timestamppb.New(t.Opened)
	}
	if t.Reason != 0 {
		out.End = &dockwellv1.TerminalEnd{Reason: dockwellv1.TerminalEndReason(t.Reason), ExitCode: t.ExitCode, Message: t.Message}
		if !t.Ended.IsZero() {
			out.End.Time = timestamppb.New(t.Ended)
		}
	}
	return out
}

func (t Told) String() string {
	b, _ := json.Marshal(t)
	return string(b)
}

// MaxOpen is how many terminals the control plane holds, across servers.
const MaxOpen = 32

// What one session may hold of those: half a server's, and half the control
// plane's, so a session, a stolen one included, can't take every place there is.
const (
	MaxPerSession      = terminal.MaxOpen / 2
	MaxPerSessionInAll = MaxOpen / 2
)

// HeartbeatEvery is how often an attachment says it's still there. A Handler reads
// it, and RemovedEvery, once, as it's made, so a test that sets them sets them for
// the control planes it starts after, and no goroutine of one before reads them.
var HeartbeatEvery = 10 * time.Second

// RemovedEvery is how often a terminal looks for its server, which may have been
// removed from the fleet, as its agent can't say so once it is.
var RemovedEvery = 30 * time.Second

// Handler implements TerminalService.
type Handler struct {
	fleet  *fleet.Hub
	agents *agentapi.Agents
	auth   *auth.Service
	db     *store.DB
	logger *slog.Logger
	now    func() time.Time
	// heartbeatEvery and removedEvery are HeartbeatEvery and RemovedEvery as the
	// Handler was made.
	heartbeatEvery, removedEvery time.Duration

	mu    sync.Mutex
	terms map[string]*entry

	watchMu        sync.Mutex
	sharingChanged chan struct{}
}

var _ dockwellv1connect.TerminalServiceHandler = (*Handler)(nil)

// entry is a terminal the control plane knows of: whose it is, and its attachment.
type entry struct {
	id, server     string
	container      string // by name, for a shell in a container, as the agent found it
	containerID    string // and its full ID
	user, session  string // the session that opened and owns the terminal
	ownerName      string
	actor, surface string
	title          string
	opened         time.Time
	cols, rows     uint32
	stop           func() // lets go of the session it's tied to

	mu                         sync.Mutex
	closed, everShared         bool
	ownerAttachment            *terminalAttachment
	shares                     map[string]*share
	writer                     *share // nil is the owner
	generation, nextGeneration uint64
	writerUnconfirmed          bool
	writerPending              *writerMove
	notifySharing              func()
	changed                    chan struct{}
}

// New returns a handler that opens terminals through agents. people checks the
// passkey opening one takes, and ties each to the session that opened it.
func New(hub *fleet.Hub, agents *agentapi.Agents, people *auth.Service, db *store.DB, logger *slog.Logger) *Handler {
	h := &Handler{
		fleet: hub, agents: agents, auth: people, db: db, logger: logger, now: time.Now, terms: map[string]*entry{},
		heartbeatEvery: HeartbeatEvery, removedEvery: RemovedEvery,
		sharingChanged: make(chan struct{}),
	}
	agents.OnTerminalEnded(h.ended)
	agents.OnConnect(h.reconcile)
	return h
}

// person is who is asking. The interceptor refuses tokens already, as these
// methods need a session; this holds if it didn't.
func person(ctx context.Context) (auth.Principal, error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok {
		return auth.Principal{}, authapi.ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, authapi.ReasonUnauthenticated)
	}
	if p.Token != nil || p.Session.ID == "" {
		return auth.Principal{}, authapi.ReasonError(connect.CodePermissionDenied, auth.ErrNeedsSession, authapi.ReasonNeedsSession)
	}
	return p, nil
}

func (h *Handler) server(ctx context.Context, serverID string) (*dockwellv1.Server, error) {
	srv, err := h.fleet.Get(serverID)
	if errors.Is(err, fleet.ErrNotFound) {
		return nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no server %s. List them with ListServers", serverID), "not_found")
	}
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return srv, nil
}

func (h *Handler) session(ctx context.Context, srv *dockwellv1.Server) (*agentapi.Session, error) {
	session, ok := h.agents.SessionPastMove(ctx, srv.GetId(), agentapi.MoveGrace)
	if !ok {
		return nil, authapi.ReasonError(connect.CodeUnavailable,
			fmt.Errorf("%s's agent isn't connected, so Dockwell can't reach its terminals. Try again once it reconnects", srv.GetName()), "server_offline")
	}
	return session, nil
}

// mine finds one of p's terminals. Anyone else's reads as not there.
func (h *Handler) mine(p auth.Principal, terminalID string) (*entry, error) {
	h.mu.Lock()
	e := h.terms[terminalID]
	h.mu.Unlock()
	if e == nil || !e.owns(p) {
		return nil, terminalNotFound(terminalID)
	}
	return e, nil
}

// where is the container a shell runs in: its name and full ID. Empty for a server's.
type where struct{ name, id string }

// held is what goes on record of e's shell, read under its lock, as the container is
// known only once the agent finds it.
func (e *entry) held() (title string, in where) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.title, where{e.container, e.containerID}
}

func (e *entry) proto() *dockwellv1.Terminal {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.protoLocked()
}

func (e *entry) protoLocked() *dockwellv1.Terminal {
	return &dockwellv1.Terminal{
		Id: e.id, ServerId: e.server, Title: e.title, OpenTime: timestamppb.New(e.opened), Columns: e.cols, Rows: e.rows, Container: e.container,
	}
}

// OpenTerminal starts root's login shell on a server, once everything else is
// checked and a passkey confirms it.
func (h *Handler) OpenTerminal(ctx context.Context, req *connect.Request[dockwellv1.OpenTerminalRequest]) (*connect.Response[dockwellv1.OpenTerminalResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	cols, rows := req.Msg.GetColumns(), req.Msg.GetRows()
	if cols < 2 || cols > terminal.MaxColumns || rows < 1 || rows > terminal.MaxRows {
		return nil, authapi.Invalid(fmt.Errorf("a terminal is %d × %d, and it can be from 2 × 1 to %d × %d characters. Make it fit, then open it again",
			cols, rows, terminal.MaxColumns, terminal.MaxRows))
	}
	srv, err := h.server(ctx, req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	session, err := h.session(ctx, srv)
	if err != nil {
		return nil, err
	}
	if !session.Terminals() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("%s's agent is too old to open terminals. Update the agent on %s, then try again", srv.GetName(), srv.GetName()), "agent_outdated")
	}
	name, exact, argv := req.Msg.GetContainer(), req.Msg.GetContainerId(), req.Msg.GetArgv()
	databaseConsole, dbName := req.Msg.GetDatabaseConsole(), req.Msg.GetDatabase()
	if err := terminal.ValidateContainerTarget(name, exact, argv); err != nil {
		return nil, authapi.Invalid(err)
	}
	if err := terminal.ValidateDatabaseConsole(name, exact, argv, databaseConsole, dbName); err != nil {
		return nil, authapi.Invalid(err)
	}
	directory := req.Msg.GetWorkingDirectory()
	if err := terminal.ValidateWorkingDirectory(directory, name, exact); err != nil {
		return nil, authapi.Invalid(err)
	}
	if directory != "" && !session.FilesRest() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("update the agent to open a terminal in a folder"), "agent_outdated")
	}
	if exact != "" && !session.ExactTerminal() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("update the agent to open a terminal by Docker ID"), "agent_outdated")
	}
	if databaseConsole && !session.DatabaseConsole() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("%s's agent is too old to open a database console. Update the agent on %s, then try again", srv.GetName(), srv.GetName()), "agent_outdated")
	}
	container := cmp.Or(exact, name)
	if container != "" {
		if len(container) > 255 || strings.ContainsFunc(container, func(r rune) bool { return r <= ' ' || r == '/' || r == ':' }) {
			return nil, authapi.Invalid(errors.New("name a container as Docker does, by its name or full ID, with no spaces, slashes or colons"))
		}
		if !session.ContainerTerminals() {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s's agent is too old to open a shell in a container. Update the agent on %s, then try again", srv.GetName(), srv.GetName()), "agent_outdated")
		}
	}
	if err := h.room(srv, p.Session.ID); err != nil {
		return nil, err
	}
	rec := h.recorder(ctx, p, srv)
	// A server's terminal is root, so it takes a passkey for that server. A shell in
	// a container takes one for that container where the agent finds it as good as
	// root, as only the agent can tell, so it asks once the agent has said.
	target := srv.GetId()
	if container != "" {
		target += ":" + container
	} else if directory != "" {
		target += ":" + directory
	}
	// asked says a passkey is needed, and records it if none follows, naming the
	// container the agent found, where it found one.
	asked := func(name, containerID string) error {
		h.auth.AskedForStepUp(p, auth.StepUpOpenTerminal, target, func() {
			told := Told{Server: srv.GetName(), Container: name, ContainerID: containerID, Error: "asked for a passkey, and none came"}
			if _, err := rec.record(EventUnconfirmed, "", told.String()); err != nil {
				h.logger.WarnContext(ctx, "can't record a terminal that wasn't confirmed", slog.String("server", srv.GetId()), slog.String("error", err.Error()))
			}
		})
		if name != "" {
			return authapi.ReasonError(connect.CodePermissionDenied,
				fmt.Errorf("%s reaches as far as root on %s, so a shell in it takes your passkey. Confirm with it, then open it again", name, srv.GetName()),
				authapi.ReasonNeedsStepUp)
		}
		return authapi.ReasonError(connect.CodePermissionDenied,
			fmt.Errorf("a terminal on %s is a root shell, so opening one takes your passkey. Confirm with it, then open it again", srv.GetName()),
			authapi.ReasonNeedsStepUp)
	}
	// A proof opens one terminal, and is held until the shell starts, as opening it
	// can still be refused. With none, the session's cover may stand in (ADR 0075):
	// for a server's terminal now, and for a container's once the agent asks.
	proof := req.Msg.GetProof()
	client, _ := authapi.ClientFrom(ctx)
	giveBack, confirmed := func() {}, false
	if proof != "" || container == "" {
		back, err := h.auth.HoldStepUp(ctx, client, p, proof, auth.StepUpOpenTerminal, target)
		if err != nil {
			if proof == "" && errors.Is(err, auth.ErrNeedsStepUp) {
				return nil, asked("", "")
			}
			return nil, authapi.StepUpRefused(err)
		}
		giveBack, confirmed = back, true
	}
	ctx = context.WithoutCancel(ctx)
	termID := id.New(id.Terminal)
	e := &entry{
		id: termID, server: srv.GetId(), user: p.User.ID, session: p.Session.ID, actor: p.Actor(), surface: client.Surface(p),
		opened: h.now(), cols: cols, rows: rows, container: container, ownerName: p.User.Name, changed: make(chan struct{}), notifySharing: h.notifySharing,
	}
	// Its place is taken before the shell starts, so two can't both take the last,
	// and a shell that ends at once finds what it ends.
	if err := h.reserve(srv, e); err != nil {
		giveBack()
		return nil, err
	}
	what := "a terminal on " + srv.GetName()
	if container != "" {
		what = "a shell in " + container + " on " + srv.GetName()
	} else if directory != "" {
		what += " in " + directory
	}
	opening, err := rec.record(eventOpening, termID, "opening "+what)
	if err != nil {
		h.forget(termID)
		giveBack()
		return nil, h.rpcError(ctx, err)
	}
	call := &agentv1.OpenTerminalCall{
		Id: termID, Columns: cols, Rows: rows, Record: opening, Container: name, ContainerId: exact, Argv: argv, Confirmed: confirmed, WorkingDirectory: directory,
		DatabaseConsole: databaseConsole, Database: dbName,
	}
	opened, err := session.OpenTerminal(ctx, call)
	if err == nil && opened.GetNeedsStepUp() && !confirmed {
		// The agent found the container as good as root: the session's cover may
		// stand in for the passkey, and then it opens confirmed, once.
		if _, cerr := h.auth.HoldStepUp(ctx, client, p, "", auth.StepUpOpenTerminal, target); cerr == nil {
			call.Confirmed = true
			opened, err = session.OpenTerminal(ctx, call)
		}
	}
	if err == nil && opened.GetNeedsStepUp() {
		// Being asked isn't a failure: what matters is whether a passkey follows.
		h.forget(termID)
		giveBack()
		return nil, asked(cmp.Or(opened.GetContainerName(), container), opened.GetContainerId())
	}
	if err != nil {
		h.forget(termID)
		giveBack()
		err = h.rpcError(ctx, err)
		why := Told{ID: termID, Server: srv.GetName(), Container: container, Error: connect.NewError(connect.CodeUnknown, err).Message()}
		if _, rerr := rec.record(EventOpenFailed, termID, why.String()); rerr != nil {
			h.logger.WarnContext(ctx, "can't record a terminal that didn't open", slog.String("server", srv.GetId()), slog.String("error", rerr.Error()))
		}
		return nil, err
	}
	e.mu.Lock()
	e.title = opened.GetTitle()
	// What goes on record is the container the agent found, exactly, not what was asked.
	if container != "" {
		e.container, e.containerID = cmp.Or(opened.GetContainerName(), container), opened.GetContainerId()
	}
	told := Told{ID: termID, Server: srv.GetName(), Container: e.container, ContainerID: e.containerID, Title: opened.GetTitle(), Opened: e.opened}
	e.mu.Unlock()
	if _, err := rec.record(EventOpen, termID, told.String()); err != nil {
		// What can't go on record doesn't stay open.
		if _, cerr := session.CloseTerminal(ctx, termID, dockwellv1.TerminalEndReason_TERMINAL_END_REASON_CLOSED); cerr != nil {
			h.logger.ErrorContext(ctx, "opened a terminal that can't go on record, and can't close it; it closes once nobody is attached",
				slog.String("terminal", termID), slog.String("error", cerr.Error()))
		}
		return nil, h.rpcError(ctx, err)
	}
	// It ends with the session that opened it: signed out, revoked or past its limits.
	// Following it isn't use: a terminal nobody is attached to keeps no session alive,
	// and its address stays the one the session last really came from.
	tied, stop := h.auth.Follow(context.Background(), client, p)
	h.mu.Lock()
	if h.terms[termID] == nil {
		// It ended as it opened, and went on record so.
		h.mu.Unlock()
		stop()
		return connect.NewResponse(&dockwellv1.OpenTerminalResponse{Terminal: e.proto()}), nil
	}
	e.stop = stop
	h.mu.Unlock()
	go h.watch(tied, e) //nolint:gosec // it lasts as long as the terminal, past the request, and ends with the session tied to it
	h.logger.InfoContext(ctx, "opened a terminal", slog.String("terminal", termID), slog.String("server", srv.GetId()), slog.String("user", p.User.ID))
	return connect.NewResponse(&dockwellv1.OpenTerminalResponse{Terminal: e.proto()}), nil
}

// reserve takes e's place, if there's room.
func (h *Handler) reserve(srv *dockwellv1.Server, e *entry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.roomLocked(srv, e.session); err != nil {
		return err
	}
	h.terms[e.id] = e
	return nil
}

// room refuses a terminal past what a server, and the control plane, hold, and
// past what one session may hold of those.
func (h *Handler) room(srv *dockwellv1.Server, session string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.roomLocked(srv, session)
}

func (h *Handler) roomLocked(srv *dockwellv1.Server, session string) error {
	here, mine, mineHere := 0, 0, 0
	for _, e := range h.terms {
		if e.server == srv.GetId() {
			here++
		}
		if e.session == session {
			mine++
			if e.server == srv.GetId() {
				mineHere++
			}
		}
	}
	switch {
	case mineHere >= MaxPerSession:
		return authapi.ReasonError(connect.CodeResourceExhausted,
			fmt.Errorf("you have %d terminals open on %s from this session, which is as many as one session keeps there. Close one, then open another", MaxPerSession, srv.GetName()), "too_many_terminals")
	case mine >= MaxPerSessionInAll:
		return authapi.ReasonError(connect.CodeResourceExhausted,
			fmt.Errorf("you have %d terminals open from this session, which is as many as one session keeps. Close one, then open another", MaxPerSessionInAll), "too_many_terminals")
	case here >= terminal.MaxOpen:
		return authapi.ReasonError(connect.CodeResourceExhausted,
			fmt.Errorf("%s has %d terminals open, which is as many as it keeps. Close one, then open another", srv.GetName(), terminal.MaxOpen), "too_many_terminals")
	case len(h.terms) >= MaxOpen:
		return authapi.ReasonError(connect.CodeResourceExhausted,
			fmt.Errorf("this control plane has %d terminals open across its servers, which is as many as it keeps. Close one, then open another", MaxOpen), "too_many_terminals")
	}
	return nil
}

// ListTerminals returns p's open terminals on a server, from this session.
func (h *Handler) ListTerminals(ctx context.Context, req *connect.Request[dockwellv1.ListTerminalsRequest]) (*connect.Response[dockwellv1.ListTerminalsResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	srv, err := h.server(ctx, req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	var list []*entry
	for _, e := range h.terms {
		if e.server == srv.GetId() {
			list = append(list, e)
		}
	}
	h.mu.Unlock()
	slices.SortFunc(list, func(a, b *entry) int { return a.opened.Compare(b.opened) })
	out := &dockwellv1.ListTerminalsResponse{}
	for _, e := range list {
		h.listShared(e, p, out)
	}
	return connect.NewResponse(out), nil
}

// AttachTerminal carries what a terminal prints to the client, from where it asks,
// across the agent's moves to new streams, until the terminal ends, it's attached
// from somewhere else, or the client goes.
func (h *Handler) AttachTerminal(ctx context.Context, req *connect.Request[dockwellv1.AttachTerminalRequest], stream *connect.ServerStream[dockwellv1.AttachTerminalResponse]) error {
	p, err := person(ctx)
	if err != nil {
		return err
	}
	e, grant, err := h.reachable(p, req.Msg.GetTerminalId())
	if err != nil {
		return err
	}
	srv, err := h.server(ctx, e.server)
	if err != nil {
		return err
	}
	participant, readOnly := "", false
	if grant != nil {
		participant, readOnly = grant.id, grant.mode == view
		e.mu.Lock()
		if e.closed || !grant.live(h.now()) || e.shares[grant.user] != grant {
			e.mu.Unlock()
			return terminalNotFound(e.id)
		}
		grant.readers++
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			grant.readers--
			if grant.draining && grant.readers == 0 {
				grant.stop()
			}
		}()
	}
	// Every attachment of a revoked grant stops, including a superseded one.
	var beating sync.WaitGroup
	defer beating.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if grant != nil {
		defer interruptAttachment(ctx, grant.accepted, cancel)()
	}
	a := &terminalAttachment{id: rand.Text()}
	var sendMu sync.Mutex
	var lastControl *dockwellv1.TerminalControl
	send := func(m *dockwellv1.AttachTerminalResponse, generation uint64) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		if ctx.Err() != nil || (grant != nil && (grant.access.Err() != nil || grant.accepted.Err() != nil)) {
			return context.Canceled
		}
		if m.GetAttached() {
			e.mu.Lock()
			m.Control = e.control(grant, a)
			e.mu.Unlock()
			if m.Control.GetGeneration() != generation {
				m.InputOffset = 0
			}
			lastControl = m.Control
		}
		return stream.Send(m)
	}
	beating.Go(func() {
		beat := time.NewTicker(h.heartbeatEvery)
		defer beat.Stop()
		for ctx.Err() == nil {
			sendMu.Lock()
			e.mu.Lock()
			changed := e.changed
			control := e.control(grant, a)
			current := e.attachment(grant) == a
			e.mu.Unlock()
			var err error
			if lastControl != nil && current &&
				(lastControl.GetGeneration() != control.GetGeneration() || lastControl.GetCanWrite() != control.GetCanWrite() ||
					lastControl.GetRequesting() != control.GetRequesting() || lastControl.GetChangePending() != control.GetChangePending()) &&
				ctx.Err() == nil && (grant == nil || (grant.access.Err() == nil && grant.accepted.Err() == nil)) {
				err = stream.Send(&dockwellv1.AttachTerminalResponse{Control: control})
				lastControl = control
			}
			sendMu.Unlock()
			if err != nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
			case <-beat.C:
				if send(&dockwellv1.AttachTerminalResponse{Heartbeat: true}, 0) != nil {
					cancel()
					return
				}
			}
		}
	})
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.attachment(grant) != a {
			return
		}
		if grant == nil {
			e.ownerAttachment = nil
		} else {
			grant.attachment = nil
			grant.requesting = false
			if !e.closed && e.shares[grant.user] == grant {
				h.expireShare(e, grant, terminal.DetachedFor)
				e.notify()
			}
		}
	}()
	offset, cols, rows := req.Msg.GetOffset(), req.Msg.GetColumns(), req.Msg.GetRows()
	if cols > 0 && rows > 0 {
		cols, rows = min(max(cols, 2), terminal.MaxColumns), min(max(rows, 1), terminal.MaxRows)
	}
	first, sentEnd := true, false
	for {
		session, err := h.session(ctx, srv)
		if err != nil {
			return err
		}
		if grant != nil && !session.SharesTerminals() {
			return terminalNotFound(e.id)
		}
		attached := func(l *agentapi.TerminalLink) {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.closed || ctx.Err() != nil {
				return
			}
			if grant == nil {
				e.ownerAttachment = a
			} else {
				if e.shares[grant.user] != grant || !grant.live(h.now()) {
					cancel()
					return
				}
				grant.attachment = a
				h.expireShare(e, grant, 0)
			}
			a.link = l
			if grant != nil {
				e.notify()
			}
		}
		res, err := session.AttachTerminal(ctx, &agentv1.AttachTerminalCall{
			Id: e.id, Offset: offset, Columns: cols, Rows: rows, Participant: participant, ReadOnly: readOnly,
		}, attached,
			func(up *agentv1.TerminalRequest) error {
				if up.GetEnd() != nil {
					sentEnd = true
					return send(&dockwellv1.AttachTerminalResponse{End: up.GetEnd()}, 0)
				}
				if up.GetColumns() > 0 && up.GetRows() > 0 {
					e.mu.Lock()
					e.cols, e.rows = up.GetColumns(), up.GetRows()
					e.mu.Unlock()
				}
				down := &dockwellv1.AttachTerminalResponse{Columns: up.GetColumns(), Rows: up.GetRows()}
				if up.GetStream() != 0 {
					offset = up.GetOffset()
					if first {
						first = false
						down.Attached, down.Offset, down.InputOffset = true, offset, up.GetInputOffset()
						return send(down, up.GetGeneration())
					}
				}
				if len(up.GetData()) > 0 {
					offset = up.GetOffset() + uint64(len(up.GetData()))
					down.Offset, down.Data = up.GetOffset(), up.GetData()
				} else if down.GetColumns() == 0 {
					return nil
				}
				return send(down, 0)
			})
		e.mu.Lock()
		a.link = nil
		if grant != nil && !e.closed && e.attachment(grant) == a {
			e.notify()
		}
		e.mu.Unlock()
		switch {
		case sentEnd:
			return nil
		case errors.Is(err, agentapi.ErrMoving):
			cols, rows = 0, 0
			continue // the agent is on its way back, and its terminal with it
		case err != nil && ctx.Err() != nil:
			return nil
		case err != nil:
			return h.rpcError(ctx, err)
		case res.GetMoved():
			return send(&dockwellv1.AttachTerminalResponse{Moved: true}, 0)
		case res.GetEnd() != nil:
			return send(&dockwellv1.AttachTerminalResponse{End: res.GetEnd()}, 0)
		}
		// The agent let it go with no reason, as when its own stream ended.
		return authapi.ReasonError(connect.CodeUnavailable,
			fmt.Errorf("%s's agent stopped carrying the terminal. Attach again", srv.GetName()), "server_offline")
	}
}

// WriteTerminal types into a terminal, through its attachment.
func (h *Handler) WriteTerminal(ctx context.Context, req *connect.Request[dockwellv1.WriteTerminalRequest]) (*connect.Response[dockwellv1.WriteTerminalResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	data := req.Msg.GetData()
	if len(data) > terminal.MaxWrite {
		return nil, authapi.Invalid(fmt.Errorf("that write is %d bytes, and one carries %d at most. Send it in parts", len(data), terminal.MaxWrite))
	}
	cols, rows := req.Msg.GetColumns(), req.Msg.GetRows()
	if (cols > 0 || rows > 0) && (cols < 2 || cols > terminal.MaxColumns || rows < 1 || rows > terminal.MaxRows) {
		return nil, authapi.Invalid(fmt.Errorf("a terminal can be from 2 × 1 to %d × %d characters, not %d × %d", terminal.MaxColumns, terminal.MaxRows, cols, rows))
	}
	e, grant, err := h.reachable(p, req.Msg.GetTerminalId())
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	a := e.attachment(grant)
	var link *agentapi.TerminalLink
	if a != nil && (a.id == req.Msg.GetAttachmentId() || (!e.everShared && req.Msg.GetAttachmentId() == "")) {
		link = a.link
	}
	if e.closed || (grant != nil && (!grant.live(h.now()) || e.shares[grant.user] != grant)) {
		e.mu.Unlock()
		return nil, terminalNotFound(e.id)
	}
	if e.writerUnconfirmed || req.Msg.GetGeneration() > e.generation {
		e.mu.Unlock()
		return nil, noControl()
	}
	e.mu.Unlock()
	if link == nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("this terminal isn't attached here, so nothing was typed. Attach to it, then type again"), "not_attached")
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	taken, err := link.Write(wait, req.Msg.GetGeneration(), req.Msg.GetOffset(), data, cols, rows)
	switch {
	case errors.Is(err, agentapi.ErrNoTerminalControl):
		return nil, noControl()
	case errors.Is(err, agentapi.ErrNotAttached):
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("this terminal's attachment ended as you typed. Attach to it again, then send what it hasn't taken"), "not_attached")
	case err != nil && ctx.Err() == nil && wait.Err() != nil:
		return nil, authapi.ReasonError(connect.CodeDeadlineExceeded,
			errors.New("the terminal didn't say what it took within 10 s. Send it again; nothing is typed twice"), "agent_timeout")
	case err != nil:
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.WriteTerminalResponse{Offset: taken}), nil
}

func noControl() error {
	return authapi.ReasonError(connect.CodePermissionDenied, agentapi.ErrNoTerminalControl, "no_control")
}

// CloseTerminal hangs up a terminal's shell.
func (h *Handler) CloseTerminal(ctx context.Context, req *connect.Request[dockwellv1.CloseTerminalRequest]) (*connect.Response[dockwellv1.CloseTerminalResponse], error) {
	p, err := person(ctx)
	if err != nil {
		return nil, err
	}
	e, err := h.mine(p, req.Msg.GetTerminalId())
	if err != nil {
		return nil, err
	}
	srv, err := h.server(ctx, e.server)
	if err != nil {
		return nil, err
	}
	session, err := h.session(ctx, srv)
	if err != nil {
		return nil, err
	}
	end, err := session.CloseTerminal(context.WithoutCancel(ctx), e.id, dockwellv1.TerminalEndReason_TERMINAL_END_REASON_CLOSED)
	if err != nil {
		var failed *resource.ServerError
		if !errors.As(err, &failed) {
			return nil, h.rpcError(ctx, err)
		}
		// It had ended already; how is on its way, and goes on record then.
		end = &dockwellv1.TerminalEnd{Reason: dockwellv1.TerminalEndReason_TERMINAL_END_REASON_CLOSED, Time: timestamppb.New(h.now()), Message: "It had ended."}
	}
	return connect.NewResponse(&dockwellv1.CloseTerminalResponse{End: end}), nil
}

// watch ends a terminal with the session that opened it, or with its server, once
// it's removed from the fleet: nobody can reach a removed server's terminal, and its
// agent, which can't reach the control plane either, hangs it up once nobody has
// been attached for a while.
func (h *Handler) watch(tied context.Context, e *entry) {
	tick := time.NewTicker(h.removedEvery)
	defer tick.Stop()
	for {
		select {
		case <-tied.Done():
			if h.forget(e.id) == nil {
				return // it ended first
			}
			h.closeFor(e, dockwellv1.TerminalEndReason_TERMINAL_END_REASON_SIGNED_OUT)
			return
		case <-tick.C:
			if _, err := h.fleet.Get(e.server); !errors.Is(err, fleet.ErrNotFound) || h.forget(e.id) == nil {
				continue
			}
			title, in := e.held()
			h.recordClose(context.Background(), e.server, e.id, e.actor, e.surface, title, in, e.opened, &dockwellv1.TerminalEnd{
				Reason: dockwellv1.TerminalEndReason_TERMINAL_END_REASON_SERVER_REMOVED, Time: timestamppb.New(h.now()),
				Message: "Its server was removed from Dockwell.",
			})
			return
		}
	}
}

// forget drops a terminal the control plane knows of, and returns it if it was there.
func (h *Handler) forget(terminalID string) *entry {
	return h.forgetTerminal(terminalID, false)
}

func (h *Handler) forgetTerminal(terminalID string, drain bool) *entry {
	h.mu.Lock()
	e := h.terms[terminalID]
	delete(h.terms, terminalID)
	var stop func()
	if e != nil {
		stop = e.stop
	}
	h.mu.Unlock()
	if stop != nil {
		stop()
	}
	if e != nil {
		e.mu.Lock()
		e.closed = true
		for _, g := range e.shares {
			if drain && g.readers > 0 {
				g.draining = true
				if g.timer != nil {
					g.timer.Stop()
				}
			} else {
				g.stop()
			}
		}
		if len(e.shares) > 0 {
			e.notify()
		}
		e.shares = nil
		e.mu.Unlock()
	}
	return e
}

// closeFor hangs up a terminal the control plane let go of, for reason. How it
// ended goes on record as the agent says it.
func (h *Handler) closeFor(e *entry, reason dockwellv1.TerminalEndReason) {
	ctx := context.Background()
	session, ok := h.agents.Session(e.server)
	if !ok {
		// Its agent ends it once nobody has been attached for a while, and says so
		// when it's back.
		return
	}
	if _, err := session.CloseTerminal(ctx, e.id, reason); err != nil {
		h.logger.WarnContext(ctx, "can't close a terminal; it closes once nobody has been attached for a while",
			slog.String("terminal", e.id), slog.String("error", err.Error()))
	}
}

// ended puts on record how a terminal ended, as its agent says, for whoever opened
// it. An agent speaks for its own server alone, so it has to name a terminal there.
func (h *Handler) ended(server string, msg *agentv1.TerminalEnded) {
	ctx := context.Background()
	h.mu.Lock()
	found := h.terms[msg.GetId()]
	h.mu.Unlock()
	if found != nil && found.server != server {
		h.logger.WarnContext(ctx, "an agent said a terminal on another server ended", slog.String("server", server), slog.String("terminal", msg.GetId()))
		return
	}
	e := h.forgetTerminal(msg.GetId(), true)
	var actor, surface, title string
	var in where
	var opened time.Time
	if e != nil {
		title, in = e.held()
		actor, surface, opened = e.actor, e.surface, e.opened
	} else {
		// One this control plane doesn't know, as it restarted since: its opening
		// says whose it was.
		var opening store.Event
		err := h.db.View(ctx, func(tx *store.Tx) (err error) {
			opening, err = tx.GetEvent(ctx, msg.GetRecord())
			return err
		})
		if err != nil || opening.Action != eventOpening || opening.Target != server || opening.Subject != msg.GetId() {
			h.logger.WarnContext(ctx, "an agent said how a terminal ended, and it can't go on record", slog.String("server", server), slog.String("terminal", msg.GetId()))
			return
		}
		actor, surface, opened = opening.Actor, opening.Surface, msg.GetOpened().AsTime()
	}
	h.recordClose(ctx, server, msg.GetId(), actor, surface, title, in, opened, msg.GetEnd())
}

func (h *Handler) recordClose(ctx context.Context, server, terminalID, actor, surface, title string, in where, opened time.Time, end *dockwellv1.TerminalEnd) {
	if end.GetReason() == dockwellv1.TerminalEndReason_TERMINAL_END_REASON_AGENT_RESTARTED && h.removed(ctx, server) {
		end = asRemoved(end)
	}
	name := server
	if srv, err := h.fleet.Get(server); err == nil {
		name = srv.GetName()
	}
	at := h.now()
	if end.GetTime() != nil {
		at = end.GetTime().AsTime()
	}
	detail := Told{
		ID: terminalID, Server: name, Container: in.name, ContainerID: in.id, Title: title, Opened: opened, Reason: int32(end.GetReason()), ExitCode: end.GetExitCode(), Ended: at, Message: end.GetMessage(),
	}.String()
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: h.now(), Actor: actor, Action: EventClose, Subject: terminalID, Target: server,
			Surface: surface, Detail: detail,
		})
	}); err != nil {
		h.logger.ErrorContext(ctx, "can't record that a terminal closed", slog.String("terminal", terminalID), slog.String("error", err.Error()))
	}
}

// removed says a server was removed from Dockwell: off the fleet, or its
// certificate revoked, which comes first. Its agent may say its terminals ended
// as it stopped before the control plane sees it go.
func (h *Handler) removed(ctx context.Context, server string) bool {
	if _, err := h.fleet.Get(server); errors.Is(err, fleet.ErrNotFound) {
		return true
	}
	revoked := false
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		srv, err := tx.GetServer(ctx, server)
		revoked = err == nil && srv.RevokedAt != nil
		return nil
	}); err != nil {
		h.logger.WarnContext(ctx, "can't read whether a terminal's server was removed", slog.String("server", server), slog.String("error", err.Error()))
	}
	return revoked
}

// asRemoved is how the end of a terminal whose server was removed goes on record:
// its agent stopped, or restarted, with its shell, as its server was removed, and
// whoever reads the audit log needs to see that it was removed (#714).
func asRemoved(end *dockwellv1.TerminalEnd) *dockwellv1.TerminalEnd {
	return &dockwellv1.TerminalEnd{
		Reason: dockwellv1.TerminalEndReason_TERMINAL_END_REASON_SERVER_REMOVED, Time: end.GetTime(),
		Message: "Its server was removed from Dockwell.",
	}
}

// reconcile squares what a server's agent has with what the control plane knows,
// as the agent connects: a terminal the agent doesn't have ended with it, and one
// the control plane doesn't know, as it restarted, is closed, as nobody can reach it.
func (h *Handler) reconcile(server string) {
	session, ok := h.agents.Session(server)
	if !ok || !session.Terminals() {
		return
	}
	has := session.OpenTerminals()
	ctx := context.Background()
	h.mu.Lock()
	var gone []*entry
	for _, e := range h.terms {
		if e.server == server && e.opened.Before(session.Opened()) && !slices.Contains(has, e.id) {
			gone = append(gone, e)
		}
	}
	var unknown []string
	for _, termID := range has {
		if h.terms[termID] == nil {
			unknown = append(unknown, termID)
		}
	}
	h.mu.Unlock()
	for _, e := range gone {
		if h.forget(e.id) == nil {
			continue
		}
		title, in := e.held()
		h.recordClose(ctx, server, e.id, e.actor, e.surface, title, in, e.opened, &dockwellv1.TerminalEnd{
			Reason: dockwellv1.TerminalEndReason_TERMINAL_END_REASON_AGENT_RESTARTED, Time: timestamppb.New(h.now()),
			Message: "Its server's agent restarted, and its shell with it.",
		})
	}
	for _, termID := range unknown {
		if _, err := session.CloseTerminal(ctx, termID, dockwellv1.TerminalEndReason_TERMINAL_END_REASON_CONTROL_PLANE_RESTARTED); err != nil {
			h.logger.WarnContext(ctx, "can't close a terminal the control plane doesn't know; it closes once nobody has been attached for a while",
				slog.String("terminal", termID), slog.String("error", err.Error()))
		}
	}
}

// recorder writes a server's audit events for what p does with its terminals.
type recorder struct {
	h      *Handler
	ctx    context.Context //nolint:containedctx // outlives the call, as what's recorded must
	p      auth.Principal
	client auth.Client
	srv    *dockwellv1.Server
}

func (h *Handler) recorder(ctx context.Context, p auth.Principal, srv *dockwellv1.Server) *recorder {
	client, _ := authapi.ClientFrom(ctx)
	return &recorder{h: h, ctx: context.WithoutCancel(ctx), p: p, client: client, srv: srv}
}

func (r *recorder) record(action, subject, detail string) (string, error) {
	event := id.New(id.Event)
	return event, r.h.db.Update(r.ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(r.ctx, store.Event{
			ID: event, At: r.h.now(), Actor: r.p.Actor(), Action: action, Subject: subject, Target: r.srv.GetId(),
			Surface: r.client.Surface(r.p), Detail: detail,
		})
	})
}

func (h *Handler) rpcError(ctx context.Context, err error) error {
	var cerr *connect.Error
	var failed *resource.ServerError
	switch {
	case errors.As(err, &cerr):
		return cerr
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, resource.ErrLost), errors.Is(err, resource.ErrNotConnected):
		return authapi.ReasonError(connect.CodeUnavailable, err, "server_offline")
	case errors.Is(err, context.DeadlineExceeded):
		return authapi.ReasonError(connect.CodeDeadlineExceeded, err, "agent_timeout")
	case errors.As(err, &failed):
		return authapi.ReasonError(connect.CodeFailedPrecondition, err, "agent_failed")
	}
	h.logger.ErrorContext(ctx, "terminal call failed", slog.String("error", err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't reach that terminal. Try again, and check its logs if it keeps failing"))
}
