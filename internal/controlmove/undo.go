// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

// UndoConfig is the old control server taking the control plane back.
type UndoConfig struct {
	Dir      datadir.Dir
	Hostname string
	Now      func() time.Time
}

// Undone is what taking the control plane back did.
type Undone struct {
	Notice     Notice
	Generation int64
	// AgentURL is where servers reach this control server again.
	AgentURL string
	// Servers are the servers the move took along, by name.
	Servers []string
}

// ErrNoWayBack is a move whose way back ended.
var ErrNoWayBack = errors.New("there's no move to undo on this server")

// Undo takes the control plane back from the move this server keeps the key
// of, as it was when it moved, under a generation above the move's, so every
// server that reaches this one again follows it, and none follows the new one
// after. What the new control server changed since isn't in it.
func Undo(ctx context.Context, cfg UndoConfig) (Undone, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if _, err := os.Stat(cfg.Dir.SealKey()); err == nil {
		return Undone{}, fmt.Errorf("this server runs a control plane again, in %s, so there's nothing to undo", cfg.Dir.Control())
	}
	n, ok := LatestNotice(cfg.Dir.Agent())
	if !ok {
		return Undone{}, ErrNoWayBack
	}
	moved := filepath.Join(cfg.Dir.Agent(), agent.MovedFolder)
	key, err := os.ReadFile(filepath.Join(moved, n.Move+".key")) //nolint:gosec // the agent's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return Undone{}, errors.New("the move was confirmed on the new control server, so it can't be undone from here any more. " +
			"Its sealed copy opens with the recovery passphrase alone, with dockwell open-backup")
	}
	if err != nil {
		return Undone{}, err
	}
	defer clear(key)
	now := cfg.Now()
	if !n.WayBackUntil.IsZero() && now.After(n.WayBackUntil) {
		return Undone{}, fmt.Errorf("the way back from this move ended on %s", n.WayBackUntil.Format(time.DateOnly))
	}
	stage := filepath.Join(cfg.Dir.Root, "control.undo")
	if err := os.RemoveAll(stage); err != nil {
		return Undone{}, err
	}
	if _, err := controlbackup.ExtractWithKeyFile(ctx, filepath.Join(moved, n.Move+".bundle"), key, stage, n.Install); err != nil {
		return Undone{}, fmt.Errorf("the sealed copy doesn't open: %w", err)
	}
	db, err := store.Open(ctx, filepath.Join(stage, "state.db"))
	if err != nil {
		_ = os.RemoveAll(stage)
		return Undone{}, err
	}
	var out Undone
	err = db.Update(ctx, func(tx *store.Tx) error {
		gen, err := tx.ControlBackup(ctx)
		if err != nil {
			return err
		}
		number := Next(now, max(gen.Generation, n.Generation))
		if err := tx.SetControlGeneration(ctx, number, NewGenerationID(), now); err != nil {
			return err
		}
		out.Generation = number
		if _, err := tx.CancelControlMove(ctx, n.Move, "Undone from the old control server"); err != nil {
			return err
		}
		if raw, err := tx.GetSetting(ctx, "agent.url"); err == nil {
			out.AgentURL = string(raw)
		}
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		for i := range servers {
			out.Servers = append(out.Servers, servers[i].Name)
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: "root on " + cfg.Hostname, Surface: store.SurfaceCLI,
			Action: ActionUndone, Subject: n.Move,
			Detail: fmt.Sprintf("Took the control plane back from %s, as it was when it moved", n.Address),
		})
	})
	if err := errors.Join(err, db.Close()); err != nil {
		_ = os.RemoveAll(stage)
		return Undone{}, err
	}
	if err := os.Rename(stage, cfg.Dir.Control()); err != nil {
		return Undone{}, fmt.Errorf("can't put the control plane back in %s: %w", cfg.Dir.Control(), err)
	}
	// The panel's certificate goes back where the control plane keeps it.
	if _, err := os.Stat(filepath.Join(moved, "acme")); err == nil {
		_ = os.Rename(filepath.Join(moved, "acme"), cfg.Dir.ACME())
	}
	for _, name := range []string{n.Move + ".bundle", n.Move + ".key", n.Move + ".json"} {
		_ = os.Remove(filepath.Join(moved, name))
	}
	out.Notice = n
	return out, nil
}
