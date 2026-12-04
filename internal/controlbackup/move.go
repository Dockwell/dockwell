// SPDX-License-Identifier: AGPL-3.0-only

package controlbackup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// MoveBundle is the store, sealed for a move as a bundle is (ADR 0126).
type MoveBundle struct {
	// Path is the sealed bundle.
	Path string
	// Key is the bundle's own key, which opens it without the passphrase.
	Key    []byte
	Header Header
	Size   int64
	// Digest is the SHA-256 of the sealed bundle.
	Digest []byte
	// State is the store's backup state as the snapshot has it.
	State store.ControlBackup
}

// SealForMove snapshots db into dir and seals it with the install's key, as a
// bundle under the recovery passphrase, so the old control server's copy opens
// with the passphrase, as any bundle does, and with the bundle's own key until
// the move is confirmed.
func SealForMove(ctx context.Context, db *store.DB, key *seal.Key, keyFile, install string, build buildinfo.Info, dir string, now time.Time) (MoveBundle, error) {
	snapshotPath := filepath.Join(dir, "state.db")
	snapshot, err := db.SnapshotControlForMove(ctx, snapshotPath)
	if err != nil {
		return MoveBundle{}, err
	}
	defer os.Remove(snapshotPath)
	if snapshot.Install != install {
		return MoveBundle{}, errors.New("the snapshot belongs to a different installation")
	}
	r, err := OpenRecovery(key, install, snapshot.Backup)
	if err != nil {
		return MoveBundle{}, err
	}
	defer clear(r.Base)
	in, err := os.Open(snapshotPath) //nolint:gosec // this move's private snapshot
	if err != nil {
		return MoveBundle{}, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return MoveBundle{}, err
	}
	installKey, err := os.ReadFile(keyFile) //nolint:gosec // the install's own key file
	if err != nil {
		return MoveBundle{}, err
	}
	defer clear(installKey)
	path := filepath.Join(dir, "bundle")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // inside the move's private folder
	if err != nil {
		return MoveBundle{}, err
	}
	s := snapshot.Backup
	h := Header{
		Install: install, Bundle: id.New("cbk"), Generation: s.Generation, GenerationID: s.GenerationID,
		Schema: snapshot.Schema, Version: build.Version, Commit: build.Commit, Taken: now.UTC(),
	}
	sum := sha256.New()
	bundleKey, h, err := sealBundle(io.MultiWriter(out, sum), in, info.Size(), installKey, h, r)
	if err == nil {
		err = out.Sync()
	}
	if err := errors.Join(err, out.Close()); err != nil {
		clear(bundleKey)
		_ = os.Remove(path)
		return MoveBundle{}, err
	}
	sealed, err := os.Stat(path)
	if err != nil {
		clear(bundleKey)
		return MoveBundle{}, err
	}
	return MoveBundle{Path: path, Key: bundleKey, Header: h, Size: sealed.Size(), Digest: sum.Sum(nil), State: s}, nil
}

// Generation is a store's generation: its number and random ID.
type Generation struct {
	Number int64  `json:"number"`
	ID     string `json:"id"`
}

// settingSucceeds names the generations a store took over from, as a move or an
// undo does: the off-site marker of one of them gives way to the store's own.
const settingSucceeds = "control_backup.succeeds"

// Succeeds records, in a store that takes over under a new generation as a move
// or an undo does, the generations it took over from, so its first off-site
// copy publishes its own generation's marker in place of theirs, with a write
// conditional on the marker it read (ADR 0073, ADR 0126).
func Succeeds(ctx context.Context, tx *store.Tx, gens []Generation) error {
	var keep []Generation
	for _, g := range gens {
		if g.Number > 0 && g.ID != "" && !slices.Contains(keep, g) {
			keep = append(keep, g)
		}
	}
	raw, err := json.Marshal(keep)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, settingSucceeds, raw)
}

func succeeded(ctx context.Context, tx *store.Tx) ([]Generation, error) {
	raw, err := tx.GetSetting(ctx, settingSucceeds)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var gens []Generation
	if err := json.Unmarshal(raw, &gens); err != nil {
		return nil, fmt.Errorf("can't read %s: %w", settingSucceeds, err)
	}
	return gens, nil
}

// ExtractWithKeyFile opens the bundle at path with its own key into dir, as
// Extract does, and checks it is the install's.
func ExtractWithKeyFile(ctx context.Context, path string, key []byte, dir, install string) (Header, error) {
	f, err := os.Open(path) //nolint:gosec // a bundle the caller names
	if err != nil {
		return Header{}, err
	}
	defer f.Close()
	h, err := ExtractWithKey(ctx, f, key, dir)
	if err != nil {
		return h, err
	}
	if h.Install != install {
		_ = os.RemoveAll(dir)
		return h, errors.New("the bundle belongs to another install")
	}
	return h, nil
}
