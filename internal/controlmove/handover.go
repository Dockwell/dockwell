// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/identity"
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
	// Leader is the control plane's generation keeper, which sends agents that
	// connect once a move committed to where it went, and stops leading when the
	// old control server takes a move back.
	Leader *Leader
	Logger *slog.Logger
	Now    func() time.Time
	// Moved is called once a move finished, to start again as an agent of the
	// new control plane after RestartAfter.
	Moved func(moveID string)
	// testCrash, in a test, stops the process right after a move's commit was
	// made durable, before anyone hears of it (DOCKWELL_TEST).
	testCrash func()
	// beforeApplyingCheck, in a test, runs just before a handover reads whether
	// a change is applying.
	beforeApplyingCheck func()
	// checkpoint and markCommit, in a test, stand in for the store's checkpoint
	// and the commit's mark.
	checkpoint func(context.Context) error
	markCommit func(controlDir string, m store.ControlMove) error
	// beforeUncommit, in a test, runs just before a commit that isn't durable
	// is taken back, and fails that with what it returns.
	beforeUncommit func() error
	// beforeUndoHold and afterUndoHold bracket the undo's fence in tests.
	// afterUndoRead runs after the undo reads the move again under the fence.
	beforeUndoHold  func()
	afterUndoHold   func()
	afterUndoRead   func()
	writeUndoMarker func(string, *agentv1.Generation, time.Time) error
}

// TestCrashAfterCommit has a handover stop the process at once after a move's
// commit is durable and before anyone hears of it, for a test of a crash there
// (DOCKWELL_TEST).
var TestCrashAfterCommit func()

// Handover hands the control plane to a new machine. It implements
// agentapi.Mover.
type Handover struct {
	undoMu sync.Mutex
	cfg    HandoverConfig

	// telling orders a commit and its answer with a finish asked again, so the
	// second never answers before the first made the commit durable.
	telling sync.Mutex

	mu sync.Mutex
	// under is the handover under way, at most one.
	under *underWay
	// untold is a move committed in the store whose commit couldn't be made
	// durable nor taken back, so nobody heard of it: a finish asked again makes
	// it durable, then tells.
	untold string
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

// fence stops the store taking writes for a handover.
func (h *Handover) fence(why string) {
	if h.cfg.Leader != nil {
		h.cfg.Leader.Fence(why)
		return
	}
	h.cfg.DB.Fence(why)
}

// lift lets the store take writes again, unless the control plane stopped
// leading for good, whose fence stays.
func (h *Handover) lift() {
	if h.cfg.Leader != nil {
		h.cfg.Leader.Lift()
		return
	}
	h.cfg.DB.Lift()
}

// stopped refuses a handover from a control plane that stopped leading for
// good.
func (h *Handover) stopped() error {
	if h.cfg.Leader != nil && h.cfg.Leader.Superseded() != nil {
		return refused(connect.CodeFailedPrecondition, "this control server stopped leading, as a newer control plane leads, so it can't hand the control plane over")
	}
	return nil
}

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
	if h.cfg.DB.Backend() != store.SQLite {
		return refused(connect.CodeFailedPrecondition, errPostgres)
	}
	if err := h.stopped(); err != nil {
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

	// The folder a handover keeps is made before the move is recorded as handing
	// over, so a start finds it whenever the record says so, and gives the
	// handover back.
	dir := filepath.Join(h.cfg.ControlDir, MovingFolder)
	if err := os.RemoveAll(dir); err != nil {
		release()
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		release()
		return err
	}

	// Nothing is written from here on but the move's own record, so the bundle
	// is the whole control plane as it stops. The fence goes up before looking
	// for a change that's applying, since starting one is a write: none can start
	// once it's up, and one that is applying is waited for with the fence down.
	if err := h.fenceWhenNoneApplies(ctx, m.Address, send); err != nil {
		release()
		_ = os.RemoveAll(dir)
		return err
	}
	// The wait for a change may have been long: the ticket's life and the
	// generation go by the time the fence went up.
	now = h.cfg.Now()
	var current store.ControlBackup
	if err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.ControlBackup(ctx)
		return err
	}); err != nil {
		release()
		h.lift()
		_ = os.RemoveAll(dir)
		return err
	}
	gen := Signed(h.cfg.Key, h.cfg.Install, Next(now, current.Generation), NewGenerationID())
	u.gen = gen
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
		h.lift()
		_ = os.RemoveAll(dir)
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

// fenceWhenNoneApplies fences the store once no change is applying, waiting up
// to ApplyingWait for one that is, so a handover never cuts one in half. The
// fence goes up first, then the store is read under it: starting a change is a
// write, so none starts after, and while one applies the fence comes down again
// until it ends.
func (h *Handover) fenceWhenNoneApplies(ctx context.Context, to string, send func(*agentv1.ReceiveControlResponse) error) error {
	deadline := h.cfg.Now().Add(ApplyingWait)
	told := false
	for {
		h.fence("the control plane is being handed over to " + to)
		if h.cfg.beforeApplyingCheck != nil {
			h.cfg.beforeApplyingCheck()
		}
		var applying bool
		if err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			applying, err = tx.AnyApplying(ctx)
			return err
		}); err != nil {
			h.lift()
			return err
		}
		if !applying {
			return nil
		}
		h.lift()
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
	if err != nil {
		// The handover's folder stays, so the next start gives the move back
		// before this control plane leads again.
		h.cfg.Logger.ErrorContext(ctx, "a handover didn't finish, and the control plane couldn't record that it leads again, so it stays fenced. Restart Dockwell on this server, which gives the handover back",
			slog.String("move", u.move), slog.String("error", err.Error()))
		return
	}
	_ = os.RemoveAll(filepath.Join(h.cfg.ControlDir, MovingFolder))
	h.lift()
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
		h.telling.Lock()
		defer h.telling.Unlock()
		h.mu.Lock()
		untold := h.untold == m.ID
		if untold {
			h.untold = ""
		}
		h.mu.Unlock()
		if !untold {
			return &agentv1.FinishControlMoveResponse{Generation: gen}, nil
		}
		// The commit stands, but nobody heard of it, as it wasn't durable: it is
		// made so first, as at the commit.
		return h.tell(ctx, m, gen)
	}
	if err := h.stopped(); err != nil {
		return nil, err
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

	h.telling.Lock()
	defer h.telling.Unlock()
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
	m.State, m.BundleDigest, m.MovedAt, m.WayBackUntil = store.ControlMoveMoved, req.GetDigest(), now, now.Add(WayBack)
	return h.tell(ctx, m, gen)
}

// tell makes a committed move durable, then tells the agents, the new machine
// and the restart. Nothing outside this server hears of the commit until it's
// durable: the store's own checkpoint, and a mark beside the bundle that the
// start honours even if the store lost the commit to a power cut. The caller
// holds h.telling.
func (h *Handover) tell(ctx context.Context, m store.ControlMove, gen *agentv1.Generation) (*agentv1.FinishControlMoveResponse, error) {
	checkpoint, mark := h.cfg.DB.Checkpoint, writeCommitted
	if h.cfg.checkpoint != nil {
		checkpoint = h.cfg.checkpoint
	}
	if h.cfg.markCommit != nil {
		mark = h.cfg.markCommit
	}
	checkpointErr := checkpoint(ctx)
	markErr := mark(h.cfg.ControlDir, m)
	if checkpointErr != nil && markErr != nil {
		h.cfg.Logger.ErrorContext(ctx, "the move's commit couldn't be made durable, so it's given back",
			slog.String("move", m.ID), slog.String("checkpoint", checkpointErr.Error()), slog.String("mark", markErr.Error()))
		return nil, h.notDurable(ctx, m)
	}
	if h.cfg.testCrash != nil {
		h.cfg.testCrash()
	} else if TestCrashAfterCommit != nil {
		TestCrashAfterCommit()
	}
	moved := &agentv1.ControlMoved{ControlUrl: m.Address, Generation: gen}
	if h.cfg.Leader != nil {
		// Servers that connect before this one starts again as an agent are told
		// too.
		h.cfg.Leader.Moved(moved, h.cfg.ControlServer())
	}
	told := h.cfg.Agents.TellControlMoved(moved, h.cfg.ControlServer())
	h.cfg.Logger.WarnContext(ctx, "the control plane moved; this server starts again as one of its servers shortly, and what runs here keeps running",
		slog.String("move", m.ID), slog.String("to", m.Address), slog.Int("servers_told", len(told)), slog.Int64("generation", gen.GetNumber()))
	if h.cfg.Moved != nil {
		h.cfg.Moved(m.ID)
	}
	return &agentv1.FinishControlMoveResponse{Generation: gen, Told: int32(len(told))}, nil //nolint:gosec // servers fit
}

// notDurable takes back a commit nobody heard of, which couldn't be made
// durable, and gives the handover back. A mark partly written, or written
// whole with its sync failing, would convert this server as it starts, so it
// goes first. When either fails, the commit stands, untold, and a finish asked
// again makes it durable before it answers.
func (h *Handover) notDurable(ctx context.Context, m store.ControlMove) error {
	ctx = context.WithoutCancel(ctx)
	keep := func(why error) error {
		h.mu.Lock()
		h.untold = m.ID
		h.mu.Unlock()
		h.cfg.Logger.ErrorContext(ctx, "can't take back a commit that isn't durable, so it stands, and nobody hears of it until a finish asked again makes it durable",
			slog.String("move", m.ID), slog.String("error", why.Error()))
		return refused(connect.CodeUnavailable, "the old control server couldn't make the move durable. Run the command again with the same ticket")
	}
	if err := removeCommitted(h.cfg.ControlDir); err != nil {
		return keep(err)
	}
	if h.cfg.beforeUncommit != nil {
		if err := h.cfg.beforeUncommit(); err != nil {
			return keep(err)
		}
	}
	if err := h.cfg.DB.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
		_, err := tx.UncommitControlMove(ctx, m.ID)
		return err
	}); err != nil {
		return keep(err)
	}
	h.giveBack(ctx, &underWay{move: m.ID}, "The move couldn't be made durable on disk")
	return refused(connect.CodeFailedPrecondition, "the old control server couldn't make the move durable on disk, so it leads again. Run the command again with the same ticket while it works")
}

// CommittedFile marks, in the handover's folder, a move whose commit is
// durable: the start converts the old control server with what it says, even
// when the store lost the commit (ADR 0126).
const CommittedFile = "committed.json"

func writeCommitted(controlDir string, m store.ControlMove) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	dir := filepath.Join(controlDir, MovingFolder)
	if err := writePrivate(filepath.Join(dir, CommittedFile), raw); err != nil {
		return err
	}
	return syncDir(dir)
}

// removeCommitted removes a commit's mark, for good.
func removeCommitted(controlDir string) error {
	dir := filepath.Join(controlDir, MovingFolder)
	if err := os.Remove(filepath.Join(dir, CommittedFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := syncDir(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func readCommitted(controlDir, move string) (store.ControlMove, bool) {
	raw, err := os.ReadFile(filepath.Join(controlDir, MovingFolder, CommittedFile)) //nolint:gosec // the handover's own folder
	if err != nil {
		return store.ControlMove{}, false
	}
	var m store.ControlMove
	if json.Unmarshal(raw, &m) != nil || m.ID == "" || move != "" && m.ID != move || m.State != store.ControlMoveMoved || m.Generation <= 0 {
		return store.ControlMove{}, false
	}
	return m, true
}

// syncDir makes a folder's entries durable, as a file made or renamed in it.
func syncDir(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // a folder Dockwell keeps
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Undo hands the control plane a move brought here back to the old control
// server, which asks with its own certificate (agentapi.Mover); replaced says
// that certificate isn't the one this store holds for the server, nor the one
// it replaced, which only the move's old control server may ask with. Once the
// old control server shows the generation it takes it back under, above this
// one's, with the install's MAC, this control plane stops leading for good and
// sends its servers back; a move the owner confirmed here isn't undone.
func (h *Handover) Undo(ctx context.Context, server string, replaced bool, req *agentv1.CommitControlUndoRequest) (*agentv1.CommitControlUndoResponse, error) {
	if h.cfg.Leader == nil {
		return nil, errors.New("this control plane can't stop leading")
	}
	// Every refusal comes before the fence, so no caller can keep the store
	// from taking writes by asking.
	m, err := h.undoable(ctx, server, replaced, req)
	if err != nil {
		return nil, err
	}
	if m.State == store.ControlMoveConfirmed {
		return &agentv1.CommitControlUndoResponse{Confirmed: true}, nil
	}
	h.undoMu.Lock()
	defer h.undoMu.Unlock()
	if h.cfg.beforeUndoHold != nil {
		h.cfg.beforeUndoHold()
	}
	release := h.cfg.Leader.Hold("the old control server is taking the control plane back")
	defer release()
	if h.cfg.afterUndoHold != nil {
		h.cfg.afterUndoHold()
	}

	var decision store.ControlUndo
	err = h.cfg.DB.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
		var err error
		m, err = tx.ControlMove(ctx, req.GetMoveId())
		if err != nil {
			return err
		}
		if h.cfg.afterUndoRead != nil {
			h.cfg.afterUndoRead()
		}
		if m.State == store.ControlMoveConfirmed {
			return nil
		}
		decision, err = tx.ControlUndo(ctx)
		if err == nil {
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		cur, err := tx.ControlBackup(ctx)
		if err != nil {
			return err
		}
		if m.State != store.ControlMoveMoved || cur.Generation != m.Generation || cur.GenerationID != m.GenerationID {
			return refused(connect.CodeFailedPrecondition, "the move no longer leads this control plane, so it can't be undone here")
		}
		if req.GetGeneration().GetNumber() <= cur.Generation {
			return refused(connect.CodeFailedPrecondition, "the generation the old control server named isn't above this control server's")
		}
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		decision, err = makeReturnDecision(h.cfg.Key, h.cfg.Install, m.ID, req.GetGeneration(), req.GetControlUrl(), servers)
		if err != nil {
			return err
		}
		ok, err := tx.CommitControlUndo(ctx, decision)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("the move changed before its undo could be recorded")
		}
		if err := tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: h.cfg.Now(), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionSuperseded, Subject: server,
			Detail: fmt.Sprintf("The old control server took the control plane back, under generation %d", req.GetGeneration().GetNumber()),
		}); err != nil {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: h.cfg.Now(), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionUndone, Subject: m.ID, Target: m.FromServer,
			Detail: "Committed the undo from the old control server",
		})
	})
	if err != nil {
		var remote *connect.Error
		if errors.As(err, &remote) {
			return nil, err
		}
		h.cfg.Leader.Fence("the undo decision could not be recorded")
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("can't record the undo decision: %w. Retry the undo once the store is available", err))
	}
	if m.State == store.ControlMoveConfirmed {
		return &agentv1.CommitControlUndoResponse{Confirmed: true}, nil
	}
	proof, err := verifyReturnDecision(h.cfg.Key, h.cfg.Install, decision)
	if err != nil || !proof.matches(m.ID, req.GetGeneration(), req.GetControlUrl()) {
		h.cfg.Leader.Fence("this control plane already committed an undo")
		return nil, refused(connect.CodeFailedPrecondition, "this control plane recorded a different undo. Use the pending undo on the old control server")
	}

	// Keep the runtime fence up on every failure. Recovery startup also finds
	// the store decision even if the marker was never written.
	h.cfg.Leader.Fence("this control plane committed the undo")
	if err := h.cfg.DB.Checkpoint(ctx); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("can't sync the undo decision: %w. Retry the undo once the store is available", err))
	}
	writeMarker := h.cfg.writeUndoMarker
	if writeMarker == nil {
		writeMarker = writeSuperseded
	}
	if err := writeMarker(h.cfg.ControlDir, req.GetGeneration(), h.cfg.Now()); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("can't sync the undo fence: %w. Retry the undo once the control directory is writable", err))
	}
	moved := &agentv1.ControlMoved{ControlUrl: req.GetControlUrl(), Generation: req.GetGeneration()}
	h.cfg.Leader.returned(req.GetGeneration(), moved, h.cfg.ControlServer())
	var told []string
	if h.cfg.Agents != nil {
		told = h.cfg.Agents.TellControlMoved(moved, h.cfg.ControlServer())
	}
	h.cfg.Logger.WarnContext(ctx, "the old control server took the control plane back, so this one stopped leading",
		slog.String("move", m.ID), slog.String("to", req.GetControlUrl()), slog.Int("servers_told", len(told)))
	return &agentv1.CommitControlUndoResponse{Told: int32(len(told)), ReturnProof: decision.Proof, ReturnProofMac: decision.MAC}, nil //nolint:gosec // servers fit
}

// errReplacedCertificate refuses an undo asked with a certificate this store
// replaced, from any server but the move's old control server.
var errReplacedCertificate = connect.NewError(connect.CodePermissionDenied, identity.ErrStaleCertificate)

// undoable reads the move an undo names, without the fence, and refuses the
// undo unless the move came here from server and the generation it names is
// the install's and above this control plane's. A confirmed move is returned
// as it is.
func (h *Handover) undoable(ctx context.Context, server string, replaced bool, req *agentv1.CommitControlUndoRequest) (store.ControlMove, error) {
	var m store.ControlMove
	err := h.cfg.DB.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, req.GetMoveId()); return err })
	switch {
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return m, err
	case replaced && (err != nil || !m.Here() || m.FromServer != server):
		return m, errReplacedCertificate
	case err != nil:
		return m, refused(connect.CodeNotFound, "this control server has no record of that move, so it can't be undone here")
	case !m.Here():
		return m, refused(connect.CodeFailedPrecondition, "that move didn't bring the control plane here, so it can't be undone here")
	case m.FromServer != server:
		return m, refused(connect.CodePermissionDenied, "only the old control server can undo the move")
	case m.State == store.ControlMoveConfirmed:
		return m, nil
	case !Valid(h.cfg.Key, h.cfg.Install, req.GetGeneration()):
		return m, refused(connect.CodePermissionDenied, "the generation the old control server named isn't one this install made")
	}
	if replaced {
		return m, errReplacedCertificate
	}
	if err := validControlURL(req.GetControlUrl()); err != nil {
		return m, refused(connect.CodeInvalidArgument, err.Error())
	}
	if cur := h.cfg.Leader.Current(); cur != nil && req.GetGeneration().GetNumber() <= cur.GetNumber() {
		return m, refused(connect.CodeFailedPrecondition, "the generation the old control server named isn't above this control server's")
	}
	return m, nil
}

func validControlURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("%q isn't an https address of a control server", raw)
	}
	return nil
}

// errPostgres refuses a move of a control plane whose store is in Postgres.
const errPostgres = "this control plane keeps its state in PostgreSQL, and moving one isn't supported yet. Move a control plane that keeps its state in SQLite, in its data directory"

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

// writeDurable publishes a whole record and syncs its directory entry.
func writeDurable(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, "."+name+"-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDir(dir)
}
