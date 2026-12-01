// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"

	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// PendingUndoFile marks, in the control plane's folder, an undo that took the
// control plane back though the new control server couldn't be reached: the
// control plane goes on asking it to stop leading until it answers, or the way
// back ends (ADR 0126).
const PendingUndoFile = "undo-pending.json"

// Audit actions of an undo that went on without the new control server.
const (
	ActionNewServerStopped = "control_move.new_server_stopped"
	ActionNewServerLeads   = "control_move.new_server_leads"
)

// UndoRetry is how often a control plane that took a move back asks the new
// control server again to stop leading.
var UndoRetry = time.Minute

type pendingUndo struct {
	Move       string `json:"move"`
	Address    string `json:"address"`
	Generation int64  `json:"generation"`
	ID         string `json:"generation_id"`
	// ControlURL is where the new control server sends its servers back to.
	ControlURL string    `json:"control_url"`
	Until      time.Time `json:"until,omitzero"`
}

func writePendingUndo(controlDir string, p pendingUndo) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(controlDir, PendingUndoFile), raw); err != nil {
		return err
	}
	return syncDir(controlDir)
}

func readPendingUndo(controlDir string) (pendingUndo, bool, error) {
	path := filepath.Join(controlDir, PendingUndoFile)
	raw, err := os.ReadFile(path) //nolint:gosec // the control plane's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return pendingUndo{}, false, nil
	}
	if err != nil {
		return pendingUndo{}, false, err
	}
	var p pendingUndo
	if err := json.Unmarshal(raw, &p); err != nil || p.Move == "" || p.Address == "" || p.Generation <= 0 || p.ID == "" {
		if err == nil {
			err = errors.New("it names no move")
		}
		return pendingUndo{}, false, fmt.Errorf("can't read %s: %w", path, err)
	}
	return p, true, nil
}

// PendingUndoConfig is a control plane that took a move back though the new
// control server couldn't be reached.
type PendingUndoConfig struct {
	DB         *store.DB
	Key        *seal.Key
	Install    string
	ControlDir string
	// AgentDir holds this server's own agent's identity, whose certificate the
	// new control server knows this server by.
	AgentDir string
	Logger   *slog.Logger
	Now      func() time.Time
	// Dial reaches the new control server, in a test; nil dials it.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Every is how often it asks; zero is UndoRetry.
	Every time.Duration
}

// KeepUndoing asks the new control server, while an undo that went on without
// reaching it is pending, to stop leading for good and send its servers back
// here, with this server's own agent's certificate and the undo's generation,
// until it answers or the way back ends (ADR 0126).
func KeepUndoing(ctx context.Context, cfg PendingUndoConfig) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Every <= 0 {
		cfg.Every = UndoRetry
	}
	p, ok, err := readPendingUndo(cfg.ControlDir)
	if err != nil {
		cfg.Logger.ErrorContext(ctx, "can't tell whether the new control server still has to be asked to stop leading after an undo", slog.String("error", err.Error()))
		return
	}
	if !ok {
		return
	}
	cfg.Logger.WarnContext(ctx, "the new control server wasn't reached when this server took the control plane back, so it's asked to stop leading until it answers",
		slog.String("move", p.Move), slog.String("new_control_server", p.Address))
	logged := false
	for {
		if !p.Until.IsZero() && !cfg.Now().Before(p.Until) {
			cfg.Logger.ErrorContext(ctx, "the way back from the move ended before the new control server answered, so it isn't asked to stop leading any more. "+
				"If it starts again, stop Dockwell there for good with sudo systemctl disable --now dockwell", slog.String("new_control_server", p.Address))
			endPendingUndo(ctx, cfg, ActionNewServerLeads, p, fmt.Sprintf("The way back from the move ended before the new control server at %s answered, so it isn't asked to stop leading any more", p.Address))
			return
		}
		told, err := askToStop(ctx, cfg, p)
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			cfg.Logger.WarnContext(ctx, "the new control server stopped leading for good, and sent its servers back here",
				slog.String("new_control_server", p.Address), slog.Int("servers_told", told))
			endPendingUndo(ctx, cfg, ActionNewServerStopped, p, fmt.Sprintf("The new control server at %s stopped leading for good, and sent %d of its servers back here", p.Address, told))
			return
		case errors.Is(err, ErrConfirmed):
			cfg.Logger.ErrorContext(ctx, "the move was confirmed on the new control server after this server took the control plane back, so both lead. "+
				"Servers that reach this one follow it. Stop Dockwell for good on the one you don't keep, and repoint its servers to the other",
				slog.String("new_control_server", p.Address))
			endPendingUndo(ctx, cfg, ActionNewServerLeads, p, fmt.Sprintf("The move was confirmed on the new control server at %s after the undo, so it still leads too", p.Address))
			return
		case refusedForGood(err):
			cfg.Logger.ErrorContext(ctx, "the new control server refused to stop leading, so both lead. Stop Dockwell there for good with sudo systemctl disable --now dockwell",
				slog.String("new_control_server", p.Address), slog.String("error", err.Error()))
			endPendingUndo(ctx, cfg, ActionNewServerLeads, p, fmt.Sprintf("The new control server at %s refused to stop leading: %s", p.Address, describeAt("the new control server", p.Address, err)))
			return
		case !logged:
			cfg.Logger.WarnContext(ctx, "can't reach the new control server yet to stop it leading; this server goes on asking every minute",
				slog.String("new_control_server", p.Address), slog.String("error", err.Error()))
			logged = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.Every):
		}
	}
}

// askToStop asks the new control server once, with this server's own agent's
// certificate as it is now, which its renewals change.
func askToStop(ctx context.Context, cfg PendingUndoConfig, p pendingUndo) (int, error) {
	self, err := enroll.Load(cfg.AgentDir)
	if err != nil {
		return 0, connect.NewError(connect.CodeUnavailable, fmt.Errorf("this server's own agent identity can't be read: %w", err))
	}
	return fenceNewServer(ctx, cfg.Dial, self, p.Address, p.Move, Signed(cfg.Key, cfg.Install, p.Generation, p.ID), p.ControlURL)
}

// refusedForGood reports an answer that asking again won't change.
func refusedForGood(err error) bool {
	code := connect.CodeOf(err)
	return code == connect.CodePermissionDenied || code == connect.CodeNotFound || code == connect.CodeFailedPrecondition ||
		code == connect.CodeInvalidArgument || code == connect.CodeUnauthenticated
}

// endPendingUndo records how the pending undo ended, and forgets it.
func endPendingUndo(ctx context.Context, cfg PendingUndoConfig, action string, p pendingUndo, detail string) {
	if err := cfg.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: cfg.Now(), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: action, Subject: p.Move, Detail: detail,
		})
	}); err != nil {
		cfg.Logger.WarnContext(ctx, "can't record how the undo ended on the new control server", slog.String("error", err.Error()))
	}
	if err := os.Remove(filepath.Join(cfg.ControlDir, PendingUndoFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		cfg.Logger.ErrorContext(ctx, "can't remove the mark of an undo the new control server answered", slog.String("error", err.Error()))
		return
	}
	_ = syncDir(cfg.ControlDir)
}
