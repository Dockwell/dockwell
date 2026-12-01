// SPDX-License-Identifier: AGPL-3.0-only

package controlbackup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/backup/keep"
	"github.com/dockwell/dockwell/internal/backup/s3/s3test"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Off-site copies go on after a move, and after an undo: the store that takes
// over under a new generation publishes its marker in place of the one it took
// over from, keeping the nonce the owner approved, and a control plane left
// behind can't publish over it (ADR 0126, M1).
func TestOffsiteCopiesGoOnAfterAMoveAndAnUndo(t *testing.T) {
	t.Parallel()
	db, _ := storetest.Open(t, store.SQLite)
	fake := s3test.New(t)
	m := New(Config{
		DB: db, Logger: slog.New(slog.DiscardHandler), LocalS3: true,
		Destination: func(context.Context, *store.Tx, string) (string, map[string]string, error) {
			return "destination-id", map[string]string{"endpoint": fake.URL(), "bucket": "bucket", "access_key": "key", "secret_key": "secret"}, nil
		},
	})
	ctx := t.Context()
	now := time.Now().UTC()
	install := id.New("ins")
	read := func() store.ControlBackup {
		t.Helper()
		var s store.ControlBackup
		if err := db.View(ctx, func(tx *store.Tx) (err error) { s, err = tx.ControlBackup(ctx); return err }); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := Generation{Number: 1, ID: id.New("gen")}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.SetControlGeneration(ctx, first.Number, first.ID, now); err != nil {
			return err
		}
		d, err := m.destination(ctx, tx, "archive")
		if err != nil {
			return err
		}
		return tx.SetControlBackupDestination(ctx, "archive", d.pin, id.New("cbs"), now)
	}); err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp(t.TempDir(), "bundle")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	body := []byte("sealed backup")
	if _, err := file.Write(body); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	marker := "/bucket/dockwell-control/" + install + "/current.json"
	deliver := func(gen Generation) bool {
		t.Helper()
		now = now.Add(time.Hour)
		state := read()
		name := keep.Name(now, id.New("cbk"), id.New("phrase"))
		m.deliverOffsite(ctx, state, takenBundle{
			header: Header{Install: install, Generation: gen.Number, GenerationID: gen.ID}, state: state, name: name,
			file: file, size: int64(len(body)), sum: sum[:],
		})
		return fake.Objects()["/bucket/"+keep.Prefix(install, gen.Number)+name] != nil
	}
	markerSays := func() generationMarker {
		t.Helper()
		var g generationMarker
		if err := json.Unmarshal(fake.Objects()[marker], &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	takeOver := func(gen Generation, from ...Generation) {
		t.Helper()
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.SetControlGeneration(ctx, gen.Number, gen.ID, now); err != nil {
				return err
			}
			if len(from) == 0 {
				return nil
			}
			return Succeeds(ctx, tx, from)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !deliver(first) {
		t.Fatal("the first off-site copy wasn't sent")
	}
	nonce := markerSays().Nonce

	// A store that took over without saying from what can't replace the marker,
	// as before.
	moved := Generation{Number: 2, ID: id.New("gen")}
	takeOver(moved)
	if deliver(moved) {
		t.Fatal("a store that doesn't say what it took over from replaced the marker")
	}
	// The move says so, and copies go on, under the same nonce.
	takeOver(moved, first)
	if !deliver(moved) {
		t.Fatal("no off-site copy after the move")
	}
	if g := markerSays(); g.Generation != moved.Number || g.GenerationID != moved.ID || g.Nonce != nonce {
		t.Fatalf("the marker after the move = %+v, want generation %d with nonce %s", g, moved.Number, nonce)
	}

	// The undo takes over from either generation.
	undone := Generation{Number: 3, ID: id.New("gen")}
	takeOver(undone, first, moved)
	if !deliver(undone) {
		t.Fatal("no off-site copy after the undo")
	}
	if g := markerSays(); g.Generation != undone.Number || g.Nonce != nonce {
		t.Fatalf("the marker after the undo = %+v", g)
	}

	// The control plane the undo left behind can't take the marker back.
	takeOver(moved, first)
	if deliver(moved) {
		t.Fatal("a control plane with an older generation replaced the marker")
	}
	if g := markerSays(); g.Generation != undone.Number {
		t.Fatalf("the marker went back to %d", g.Generation)
	}
}
