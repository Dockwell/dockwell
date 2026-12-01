// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// Audit actions of a move.
const (
	ActionStarted     = "control_move.started"
	ActionHandingOver = "control_move.handing_over"
	ActionMoved       = "control_move.moved"
	ActionCancelled   = "control_move.cancelled"
	ActionReceived    = "control_move.received"
	ActionConfirmed   = "control_move.confirmed"
	ActionUndone      = "control_move.undone"
	ActionSuperseded  = "control_move.superseded"
)

// Actions are a move's audit entries, which the owner and admins see.
var Actions = []string{ActionStarted, ActionHandingOver, ActionMoved, ActionCancelled, ActionReceived, ActionConfirmed, ActionUndone, ActionSuperseded}

// Timing of a handover.
var (
	// PrepareTimeout is how long the new machine has, from when it has the whole
	// bundle, to finish. Past it, the old control server leads again.
	PrepareTimeout = 2 * time.Minute
	// ApplyingWait is how long a handover waits for a change that's applying.
	ApplyingWait = 10 * time.Minute
	// applyingPoll is how often it looks.
	applyingPoll = 2 * time.Second
	// RestartAfter is how long the old control server goes on answering after a
	// move finished, so the new machine can ask again for an answer it lost,
	// before it starts again as an agent.
	RestartAfter = 15 * time.Second
	// WayBack is how long the old control server keeps its sealed copy.
	WayBack = 30 * 24 * time.Hour
)

// partSize is the largest part of a bundle one message carries.
const partSize = 1 << 20

// MovingFolder holds, in the control plane's folder, what a handover under way
// keeps: the bundle it sent and its key, until the old control server starts
// again as an agent and keeps them as its way back.
const MovingFolder = "moving"

// HandoverConfig is what the old control server hands over with.
type HandoverConfig struct {
	DB      *store.DB
	Key     *seal.Key
	KeyFile string
	Install string
	Build   buildinfo.Info
	// ControlDir is the control plane's folder, which MovingFolder is made in.
	ControlDir string
	// ControlServer is this server's ID, which stays as a server.
	ControlServer func() string
	Agents        *agentapi.Agents
	Logger        *slog.Logger
	Now           func() time.Time
	// Moved is called once a move finished, to start again as an agent of the
	// new control plane after RestartAfter.
	Moved func(moveID string)
}

// Handover hands the control plane to a new machine. It implements
// agentapi.Mover.
type Handover struct {
	cfg HandoverConfig

	mu sync.Mutex
	// under is the handover under way, at most one.
	under *underWay
}

type underWay struct {
	move   string
	digest []byte
	gen    *agentv1.Generation
	timer  *time.Timer
	done   bool
}

var _ agentapi.Mover = (*Handover)(nil)

// NewHandover makes the old control server's side of a move.
func NewHandover(cfg HandoverConfig) *Handover {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Handover{cfg: cfg}
}

func refused(code connect.Code, msg string) error { return connect.NewError(code, errors.New(msg)) }

var errBadTicket = refused(connect.CodePermissionDenied, "this move ticket isn't valid here. Make a new one with Move control server on the control server")

// checkTicket reads a move and checks its secret.
func (h *Handover) checkTicket(ctx context.Context, moveID string, secret []byte) (store.ControlMove, error) {
	var m store.ControlMove
	err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		m, err = tx.ControlMove(ctx, moveID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return m, errBadTicket
	}
	if err != nil {
		return m, err
	}
	sum := sha256.Sum256(secret)
	if len(secret) != SecretSize || subtle.ConstantTimeCompare(sum[:], m.SecretHash) != 1 {
		return m, errBadTicket
	}
	return m, nil
}

// Receive hands the control plane over to the machine with the move's ticket.
func (h *Handover) Receive(ctx context.Context, req *agentv1.ReceiveControlRequest, peer string, send func(*agentv1.ReceiveControlResponse) error) error {
	m, err := h.checkTicket(ctx, req.GetMoveId(), req.GetSecret())
	if err != nil {
		return err
	}
	now := h.cfg.Now()
	switch {
	case m.State == store.ControlMoveHandingOver:
		return refused(connect.CodeAborted, "the control plane is already being handed over with this ticket. Wait for that to finish, or for it to time out in two minutes, and run the command again")
	case m.State != store.ControlMoveReady:
		return refused(connect.CodeFailedPrecondition, "this move ticket was used or cancelled. Make a new one with Move control server on the control server")
	case !now.Before(m.ExpiresAt):
		return refused(connect.CodeFailedPrecondition, "this move ticket ran out. Make a new one with Move control server on the control server")
	case len(req.GetReceiverKey()) != 32:
		return refused(connect.CodeInvalidArgument, "the new machine sent no key for the move; run the command again with the same ticket")
	}
	if int(req.GetSchema()) < store.SchemaVersion() {
		return refused(connect.CodeFailedPrecondition, fmt.Sprintf(
			"the new machine's Dockwell is older than this control server's, so it can't open this store. Install %s or newer on the new machine, then run the command again; the ticket still works",
			h.cfg.Build.Version))
	}
	if err := h.waitForChanges(ctx, send); err != nil {
		return err
	}

	// One handover at a time: this one holds the place before it fences anything,
	// so a second can't lift its fence.
	u := &underWay{move: m.ID}
	h.mu.Lock()
	if h.under != nil && !h.under.done {
		h.mu.Unlock()
		return refused(connect.CodeAborted, "another handover is under way. Wait for it to finish, or to time out in two minutes")
	}
	h.under = u
	h.mu.Unlock()
	release := func() {
		h.mu.Lock()
		u.done = true
		h.mu.Unlock()
	}

	var current store.ControlBackup
	if err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.ControlBackup(ctx)
		return err
	}); err != nil {
		release()
		return err
	}
	gen := Signed(h.cfg.Key, h.cfg.Install, Next(now, current.Generation), NewGenerationID())
	u.gen = gen

	// Nothing is written from here on but the move's own record, so the bundle
	// is the whole control plane as it stops.
	h.cfg.DB.Fence("the control plane is being handed over to " + m.Address)
	through := store.ThroughFence(ctx)
	prepared := false
	if err := h.cfg.DB.Update(through, func(tx *store.Tx) error {
		ok, err := tx.PrepareControlMove(ctx, m.ID, req.GetHostname(), req.GetReceiverKey(), gen.GetNumber(), gen.GetId(), now)
		if err != nil || !ok {
			return err
		}
		prepared = true
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionHandingOver, Subject: m.ID, Target: m.FromServer,
			Detail: fmt.Sprintf("Handing the control plane over to %s, from %s", req.GetHostname(), peer),
		})
	}); err != nil || !prepared {
		release()
		h.cfg.DB.Lift()
		if err == nil {
			err = refused(connect.CodeFailedPrecondition, "this move ticket was used, cancelled or ran out. Make a new one with Move control server on the control server")
		}
		return err
	}
	h.cfg.Logger.WarnContext(ctx, "handing the control plane over; it takes no writes until the move finishes or times out",
		slog.String("move", m.ID), slog.String("to", m.Address), slog.String("receiver", req.GetHostname()), slog.Int64("generation", gen.GetNumber()))

	// A send that stalls ends as the agent listener closes a connection nothing
	// can be written to; once the whole bundle is sent, the new machine has
	// PrepareTimeout to finish.
	if err := h.send(ctx, m, req, u, gen, send); err != nil {
		h.giveBack(context.WithoutCancel(ctx), u, "The handover stopped before the new machine had the whole control plane: "+err.Error())
		return err
	}
	h.mu.Lock()
	if !u.done {
		u.timer = time.AfterFunc(PrepareTimeout, func() {
			h.giveBack(context.WithoutCancel(ctx), u, "The new machine didn't finish taking the control plane over within two minutes of having all of it")
		})
	}
	h.mu.Unlock()
	return nil
}

// waitForChanges waits, up to ApplyingWait, for no change to be applying, so a
// handover never cuts one in half.
func (h *Handover) waitForChanges(ctx context.Context, send func(*agentv1.ReceiveControlResponse) error) error {
	deadline := h.cfg.Now().Add(ApplyingWait)
	told := false
	for {
		var applying bool
		if err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			applying, err = tx.AnyApplying(ctx)
			return err
		}); err != nil {
			return err
		}
		if !applying {
			return nil
		}
		if !h.cfg.Now().Before(deadline) {
			return refused(connect.CodeUnavailable, "a change has been applying for ten minutes, so the control plane wasn't handed over. Let it finish or cancel it on Changes, then run the command again; the ticket still works")
		}
		if !told {
			if err := send(&agentv1.ReceiveControlResponse{Message: &agentv1.ReceiveControlResponse_Waiting{Waiting: "a change is applying; the handover starts once it ends"}}); err != nil {
				return err
			}
			told = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(applyingPoll):
		}
	}
}

// send seals the store and sends it.
func (h *Handover) send(ctx context.Context, m store.ControlMove, req *agentv1.ReceiveControlRequest, u *underWay, gen *agentv1.Generation, send func(*agentv1.ReceiveControlResponse) error) error {
	dir := filepath.Join(h.cfg.ControlDir, MovingFolder)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	bundle, err := controlbackup.SealForMove(ctx, h.cfg.DB, h.cfg.Key, h.cfg.KeyFile, h.cfg.Install, h.cfg.Build, dir, h.cfg.Now())
	if err != nil {
		return fmt.Errorf("can't seal the control plane: %w", err)
	}
	defer clear(bundle.Key)
	// The old control server keeps the bundle and its key as its way back,
	// until the move is confirmed.
	if err := writePrivate(filepath.Join(dir, m.ID+".key"), bundle.Key); err != nil {
		return err
	}
	if err := os.Rename(bundle.Path, filepath.Join(dir, m.ID+".bundle")); err != nil {
		return err
	}
	wrapped, err := WrapKey(bundle.Key, req.GetReceiverKey(), req.GetSecret(), m.ID, h.cfg.Install)
	if err != nil {
		return err
	}
	h.mu.Lock()
	u.digest = bundle.Digest
	h.mu.Unlock()
	if err := send(&agentv1.ReceiveControlResponse{Message: &agentv1.ReceiveControlResponse_Header{Header: &agentv1.ControlMoveHeader{
		Size: bundle.Size, Generation: gen, SealedKey: wrapped, Schema: int32(bundle.Header.Schema), //nolint:gosec // a schema version is small
		FromServer: m.FromServer,
	}}}); err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(dir, m.ID+".bundle")) //nolint:gosec // the move's own bundle
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, partSize)
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			if err := send(&agentv1.ReceiveControlResponse{Message: &agentv1.ReceiveControlResponse_Part{Part: buf[:n]}}); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	return send(&agentv1.ReceiveControlResponse{Message: &agentv1.ReceiveControlResponse_Digest{Digest: bundle.Digest}})
}

// giveBack ends a handover that didn't finish: the ticket works again while it
// lasts, and the control plane leads again.
func (h *Handover) giveBack(ctx context.Context, u *underWay, why string) {
	h.mu.Lock()
	if u.done {
		h.mu.Unlock()
		return
	}
	u.done = true
	if u.timer != nil {
		u.timer.Stop()
	}
	h.mu.Unlock()
	now := h.cfg.Now()
	err := h.cfg.DB.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
		m, err := tx.ControlMove(ctx, u.move)
		if err != nil {
			return err
		}
		if m.State != store.ControlMoveHandingOver {
			return nil
		}
		if _, err := tx.ResetControlMove(ctx, u.move, now); err != nil {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionCancelled, Subject: u.move, Target: m.FromServer, Detail: why,
		})
	})
	_ = os.RemoveAll(filepath.Join(h.cfg.ControlDir, MovingFolder))
	h.cfg.DB.Lift()
	if err != nil {
		h.cfg.Logger.ErrorContext(ctx, "a handover didn't finish, and the control plane couldn't record it; it leads again", slog.String("move", u.move), slog.String("error", err.Error()))
		return
	}
	h.cfg.Logger.WarnContext(ctx, "a handover didn't finish, so the control plane leads again", slog.String("move", u.move), slog.String("why", why))
}

// Finish commits a move the new machine holds the whole bundle of.
func (h *Handover) Finish(ctx context.Context, req *agentv1.FinishControlMoveRequest) (*agentv1.FinishControlMoveResponse, error) {
	m, err := h.checkTicket(ctx, req.GetMoveId(), req.GetSecret())
	if err != nil {
		return nil, err
	}
	gen := Signed(h.cfg.Key, h.cfg.Install, m.Generation, m.GenerationID)
	if m.State == store.ControlMoveMoved && !m.Here() {
		// The new machine lost the answer and asks again.
		if !bytes.Equal(m.BundleDigest, req.GetDigest()) {
			return nil, errBadTicket
		}
		return &agentv1.FinishControlMoveResponse{Generation: gen}, nil
	}
	h.mu.Lock()
	u := h.under
	if u == nil || u.done || u.move != m.ID || m.State != store.ControlMoveHandingOver {
		h.mu.Unlock()
		return nil, refused(connect.CodeFailedPrecondition, "this handover was given back, as it didn't finish in time. Run the command again with the same ticket while it works, or make a new one")
	}
	if !bytes.Equal(u.digest, req.GetDigest()) {
		h.mu.Unlock()
		return nil, refused(connect.CodeDataLoss, "the bundle the new machine holds isn't the one sent. Run the command again with the same ticket")
	}
	u.done = true
	if u.timer != nil {
		u.timer.Stop()
	}
	h.mu.Unlock()

	now := h.cfg.Now()
	committed := false
	if err := h.cfg.DB.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
		ok, err := tx.CommitControlMove(ctx, m.ID, req.GetDigest(), now, now.Add(WayBack))
		if err != nil || !ok {
			return err
		}
		committed = true
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionMoved, Subject: m.ID, Target: m.FromServer,
			Detail: "The control plane moved to " + m.Address + "; this server stays as one of its servers",
		})
	}); err != nil || !committed {
		// Not committed: the control plane leads again, and the new machine is told.
		h.giveBack(context.WithoutCancel(ctx), &underWay{move: m.ID}, "The move couldn't be recorded")
		if err == nil {
			err = refused(connect.CodeFailedPrecondition, "the move couldn't be recorded, so the control plane leads here again. Run the command again with the same ticket while it works")
		}
		return nil, err
	}
	told := h.cfg.Agents.TellControlMoved(&agentv1.ControlMoved{ControlUrl: m.Address, Generation: gen}, h.cfg.ControlServer())
	h.cfg.Logger.WarnContext(ctx, "the control plane moved; this server starts again as one of its servers shortly, and what runs here keeps running",
		slog.String("move", m.ID), slog.String("to", m.Address), slog.Int("servers_told", len(told)), slog.Int64("generation", gen.GetNumber()))
	if h.cfg.Moved != nil {
		h.cfg.Moved(m.ID)
	}
	return &agentv1.FinishControlMoveResponse{Generation: gen, Told: int32(len(told))}, nil //nolint:gosec // servers fit
}

func writePrivate(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // inside the control plane's private folder
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
