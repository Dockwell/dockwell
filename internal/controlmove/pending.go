// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/dockwell/dockwell/internal/datadir"
)

// PendingUndoFile records the staged undo alongside the data directory.
const PendingUndoFile = "undo-pending.json"

// ActionNewServerStopped records the acknowledged undo on the restored server.
const ActionNewServerStopped = "control_move.new_server_stopped"

// ActionReceiverDestroyed records the owner's disaster recovery attestation.
const ActionReceiverDestroyed = "control_move.receiver_destroyed"

// UndoRetry is how often a staged undo asks the new control server again.
var UndoRetry = time.Minute

type pendingUndo struct {
	Move          string   `json:"move"`
	Address       string   `json:"address"`
	Generation    int64    `json:"generation"`
	ID            string   `json:"generation_id"`
	ControlURL    string   `json:"control_url"`
	Notice        Notice   `json:"notice"`
	Servers       []string `json:"servers"`
	Retry         bool     `json:"retry"`
	Problem       string   `json:"problem,omitempty"`
	AbandonedBy   string   `json:"abandoned_by,omitempty"`
	RecoveryEvent string   `json:"recovery_event,omitempty"`
}

func writePendingUndo(dir string, p pendingUndo) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeDurable(dir, PendingUndoFile, raw)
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

// currentPendingUndo ignores a cleanup file from another move.
func currentPendingUndo(dir datadir.Dir) (pendingUndo, bool, error) {
	p, ok, err := readPendingUndo(dir.Root)
	if ok {
		if latest, found := LatestNotice(dir.Agent()); found && latest.Move != p.Move {
			return pendingUndo{}, false, nil
		}
	}
	return p, ok, err
}

func pendingUndoMessage(p pendingUndo) string {
	if p.Problem != "" {
		return "The staged undo cannot proceed. The receiving control server confirmed the move. Use its panel to manage your servers."
	}
	if p.AbandonedBy != "" {
		return "The owner confirmed the receiving server's data was destroyed. The undo is still staged, so this server takes no changes. Run sudo dockwell control move undo to finish recovery."
	}
	return fmt.Sprintf("The undo is staged. This server takes no changes until %s confirms it stopped leading. Start or update Dockwell there and retry the undo. If you permanently destroyed its control data and every copy that could start it again, run sudo dockwell control move undo --abandon-new-server and confirm with your passkey in the original panel.", p.Address)
}

// PendingUndoStatus describes the staged undo for the CLI and the moved panel.
func PendingUndoStatus(root string) string {
	dir := datadir.Dir{Root: root}
	if exists(dir.SealKey()) {
		return ""
	}
	p, ok, err := currentPendingUndo(dir)
	if err != nil {
		return "The staged undo cannot be read. This server takes no control plane changes. Repair the pending undo file, then check the move status."
	}
	if !ok {
		return ""
	}
	return pendingUndoMessage(p)
}

// CheckLegacyPending refuses to open a store restored by an older build
// without the receiving server's durable answer.
func CheckLegacyPending(controlDir string) error {
	_, ok, err := readPendingUndo(controlDir)
	if err != nil {
		return err
	}
	if ok {
		return errors.New("an older Dockwell put the control plane back without proof that the receiving server stopped, so this server takes no changes. Use the receiving control server if it still leads, or recover the install from a backup after stopping it")
	}
	return nil
}

// KeepUndoing retries an explicitly queued undo. The caller restarts Dockwell
// after the stage has been published as the control store.
func KeepUndoing(ctx context.Context, cfg UndoConfig, every time.Duration) bool {
	if every <= 0 {
		every = UndoRetry
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		p, ok, err := currentPendingUndo(cfg.Dir)
		if err == nil && ok && p.Retry && p.Problem == "" {
			out, err := undo(ctx, cfg, p.ID)
			if err == nil && out.Told >= 0 {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}
