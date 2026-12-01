// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// Notice is what the old control server keeps of a move, beside its sealed
// copy, to say where the panel went and to undo the move.
type Notice struct {
	Move         string    `json:"move"`
	Install      string    `json:"install"`
	Address      string    `json:"address"`
	Panel        string    `json:"panel,omitempty"`
	PanelDomain  string    `json:"panel_domain,omitempty"`
	PanelAddress string    `json:"panel_address,omitempty"`
	Generation   int64     `json:"generation"`
	GenerationID string    `json:"generation_id"`
	MovedAt      time.Time `json:"moved_at"`
	WayBackUntil time.Time `json:"way_back_until"`
	// Postgres says the store was in Postgres, which stays there, fenced.
	Postgres bool `json:"postgres,omitempty"`
}

// settingPanelAddress is where the running control plane records where it
// serves the panel (internal/cli).
const settingPanelAddress = "panel.address"

// ConvertConfig is the old control server as it starts.
type ConvertConfig struct {
	Dir datadir.Dir
	// Database is where the control plane keeps its state: the SQLite file in
	// the data directory, or a postgres:// URL.
	Database string
	Logger   *slog.Logger
}

// Convert starts the old control server as an agent of the new control plane
// once a move finished: it keeps the sealed copy and the key that undoes the
// move in the agent's folder, points the agent at the new control server,
// keeps the move's generation, and takes the control plane's folder away, so
// dockwell run takes the agent's role. It reports whether it did.
//
// A handover that was under way as the server stopped is given back, and the
// control plane leads again.
func Convert(ctx context.Context, cfg ConvertConfig) (bool, error) {
	if _, err := os.Stat(cfg.Dir.SealKey()); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	// A handover leaves its folder from its start, so without one there's no
	// move to finish or give back, and the store needn't be opened.
	if _, err := os.Stat(filepath.Join(cfg.Dir.Control(), MovingFolder)); err != nil {
		return false, nil
	}
	key, err := seal.Load(cfg.Dir.SealKey())
	if err != nil {
		return false, err
	}
	if !store.IsPostgres(cfg.Database) {
		if _, err := os.Stat(cfg.Database); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
	}
	db, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var m store.ControlMove
	var install string
	var panelAddress []byte
	err = db.View(ctx, func(tx *store.Tx) error {
		var err error
		if m, err = tx.FencingControlMove(ctx); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		raw, err := tx.GetSetting(ctx, "install.id")
		if err != nil {
			return err
		}
		install = string(raw)
		panelAddress, err = tx.GetSetting(ctx, settingPanelAddress)
		if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The mark a commit leaves once it's durable is the commit, even when the
	// store lost it to a power cut: the new machine and the agents may have heard
	// of it already.
	if committed, ok := readCommitted(cfg.Dir.Control(), ""); ok && (m.ID == "" || m.ID == committed.ID) && m.State != store.ControlMoveMoved {
		if m.ID != "" {
			cfg.Logger.WarnContext(ctx, "the store lost the move's commit, as a power cut can; the move stands as the mark beside it says", slog.String("move", committed.ID))
		}
		m = committed
	}
	switch m.State {
	case "":
		// No move fences the store: a handover's folder left by a start that
		// failed before it recorded one.
		_ = os.RemoveAll(filepath.Join(cfg.Dir.Control(), MovingFolder))
		return false, nil
	case store.ControlMoveHandingOver:
		now := time.Now()
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if _, err := tx.ResetControlMove(ctx, m.ID, now); err != nil {
				return err
			}
			return tx.RecordEvent(ctx, store.Event{
				ID: id.New(id.Event), At: now, Actor: "system", Surface: store.SurfaceAutomatic,
				Action: ActionCancelled, Subject: m.ID, Target: m.FromServer,
				Detail: "The control server started again while it handed the control plane over, so it leads again",
			})
		}); err != nil {
			return false, err
		}
		_ = os.RemoveAll(filepath.Join(cfg.Dir.Control(), MovingFolder))
		cfg.Logger.WarnContext(ctx, "this control server stopped while it handed the control plane over, so the move was given back and it leads again. "+
			"Run the command on the new machine again while the ticket works, or make a new one", slog.String("move", m.ID))
		return false, nil
	}

	moved := filepath.Join(cfg.Dir.Agent(), agent.MovedFolder)
	if err := os.MkdirAll(moved, 0o700); err != nil {
		return false, err
	}
	moving := filepath.Join(cfg.Dir.Control(), MovingFolder)
	for _, name := range []string{m.ID + ".bundle", m.ID + ".key"} {
		err := os.Rename(filepath.Join(moving, name), filepath.Join(moved, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("can't keep the sealed copy of the control plane in %s: %w", moved, err)
		}
	}
	if _, err := os.Stat(filepath.Join(moved, m.ID+".bundle")); err != nil {
		return false, fmt.Errorf("the control plane moved, but its sealed copy isn't in %s or %s, so this server keeps its control plane's folder until it is: %w", moving, moved, err)
	}
	n := Notice{
		Move: m.ID, Install: install, Address: m.Address, Panel: m.Panel, PanelDomain: m.PanelDomain, PanelAddress: string(panelAddress),
		Generation: m.Generation, GenerationID: m.GenerationID, MovedAt: m.MovedAt, WayBackUntil: m.WayBackUntil,
		Postgres: store.IsPostgres(cfg.Database),
	}
	raw, err := json.MarshalIndent(n, "", "  ")
	if err != nil {
		return false, err
	}
	if err := writePrivate(filepath.Join(moved, m.ID+".json"), raw); err != nil {
		return false, err
	}
	if err := agent.KeepGeneration(cfg.Dir.Agent(), Signed(key, install, m.Generation, m.GenerationID)); err != nil {
		return false, err
	}
	self, err := enroll.Load(cfg.Dir.Agent())
	if err != nil {
		return false, fmt.Errorf("the control plane moved, but this server's own agent identity can't be read, so it can't follow: %w", err)
	}
	self.SetControlURL(m.Address)
	if err := self.Save(cfg.Dir.Agent()); err != nil {
		return false, err
	}
	// The panel's certificate goes on saying where the panel went, over HTTPS.
	if _, err := os.Stat(cfg.Dir.ACME()); err == nil {
		_ = os.RemoveAll(filepath.Join(moved, "acme"))
		if err := os.Rename(cfg.Dir.ACME(), filepath.Join(moved, "acme")); err != nil {
			cfg.Logger.WarnContext(ctx, "can't keep the panel's certificate to say where the panel went over HTTPS", slog.String("error", err.Error()))
		}
	}
	if err := db.Close(); err != nil {
		return false, err
	}
	// The install's key and the store leave this server's disk in the clear: the
	// sealed copy holds both. One rename takes the control plane's folder away,
	// so a stop at any point leaves this server either leading as it was or an
	// agent; what's renamed is removed after.
	aside := cfg.Dir.Control() + ".moved-" + m.ID
	_ = os.RemoveAll(aside)
	if err := os.Rename(cfg.Dir.Control(), aside); err != nil {
		return false, fmt.Errorf("the control plane moved, but its folder %s can't be set aside, so this server would lead again: %w. Remove it by hand", cfg.Dir.Control(), err)
	}
	_ = syncDir(cfg.Dir.Root)
	if err := os.RemoveAll(aside); err != nil {
		cfg.Logger.ErrorContext(ctx, "the control plane moved, but what's left of its folder can't be removed, and it holds the install's key in the clear. Remove it by hand",
			slog.String("folder", aside), slog.String("error", err.Error()))
	}
	cfg.Logger.InfoContext(ctx, "the control plane moved; this server runs as one of its servers now, with what runs here still placed here",
		slog.String("move", m.ID), slog.String("control_plane", m.Address), slog.Time("way_back_until", m.WayBackUntil))
	return true, nil
}

// SweepMovedFolders removes what a stop left of a control plane's folder that a
// move set aside, which holds the install's key in the clear.
func SweepMovedFolders(dir datadir.Dir) {
	matches, _ := filepath.Glob(dir.Control() + ".moved-*")
	for _, m := range matches {
		_ = os.RemoveAll(m)
	}
}

// LatestNotice is the newest move the old control server keeps, if any.
func LatestNotice(agentDir string) (Notice, bool) {
	dir := filepath.Join(agentDir, agent.MovedFolder)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Notice{}, false
	}
	var notices []Notice
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // the agent's own folder
		if err != nil {
			continue
		}
		var n Notice
		if json.Unmarshal(raw, &n) == nil && n.Move != "" {
			notices = append(notices, n)
		}
	}
	if len(notices) == 0 {
		return Notice{}, false
	}
	slices.SortFunc(notices, func(a, b Notice) int { return b.MovedAt.Compare(a.MovedAt) })
	return notices[0], true
}

// WayBackOpen reports whether the old control server still holds the key that
// undoes a move.
func WayBackOpen(agentDir, move string) bool {
	_, err := os.Stat(filepath.Join(agentDir, agent.MovedFolder, move+".key"))
	return err == nil
}

// SweepMoved removes what a move left past its way back: the sealed copy, its
// notice and the panel's certificate.
func SweepMoved(agentDir string, now time.Time) {
	n, ok := LatestNotice(agentDir)
	if !ok || n.WayBackUntil.IsZero() || now.Before(n.WayBackUntil) {
		return
	}
	dir := filepath.Join(agentDir, agent.MovedFolder)
	for _, name := range []string{n.Move + ".bundle", n.Move + ".key", n.Move + ".json", "acme"} {
		_ = os.RemoveAll(filepath.Join(dir, name))
	}
}
