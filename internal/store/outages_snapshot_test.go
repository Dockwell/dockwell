// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A backup taken while a server is down leaves the outage out, as a backup restored
// later would read it as going on, and keeps its down event; a move's copy, opened at
// once, keeps it, so the control plane there ends the outage (the re-check's N2).
func TestABackupLeavesOutWhichServersAreDown(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		down := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.CreateServer(ctx, store.Server{ID: "srv_web3", Name: "web-3", CreatedAt: down, CertSerial: "a", CertNotAfter: down}); err != nil {
				return err
			}
			return tx.RecordServerDown(ctx, store.Event{
				ID: "evt_down", At: down.Add(time.Minute), Actor: "system", Action: "server.down",
				Subject: "srv_web3", Target: "srv_web3", Surface: store.SurfaceAutomatic, Detail: `{"down":"2026-12-03T10:00:00Z"}`,
			}, down)
		}); err != nil {
			t.Fatal(err)
		}
		read := func(path string) (outages, downs int) {
			t.Helper()
			u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
			copyDB, err := sql.Open("sqlite", u.String())
			if err != nil {
				t.Fatal(err)
			}
			defer copyDB.Close()
			if err := copyDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_outages`).Scan(&outages); err != nil {
				t.Fatal(err)
			}
			if err := copyDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'server.down'`).Scan(&downs); err != nil {
				t.Fatal(err)
			}
			return outages, downs
		}
		dir := t.TempDir()
		backup := filepath.Join(dir, "backup.db")
		if _, err := db.SnapshotControl(ctx, backup); err != nil {
			t.Fatal(err)
		}
		if outages, downs := read(backup); outages != 0 || downs != 1 {
			t.Errorf("a backup holds %d outages and %d down events, want none and its event", outages, downs)
		}
		move := filepath.Join(dir, "move.db")
		if _, err := db.SnapshotControlForMove(ctx, move); err != nil {
			t.Fatal(err)
		}
		if outages, downs := read(move); outages != 1 || downs != 1 {
			t.Errorf("a move's copy holds %d outages and %d down events, want the one going on and its event", outages, downs)
		}
	})
}

func TestControlSnapshotsOmitFailoverEvidence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if _, err := tx.AdoptDatabaseFailoverGeneration(ctx, "svc_db", 7, time.Now()); err != nil {
				return err
			}
			return tx.SaveDatabaseFailoverEvidence(ctx, "svc_db", "current boot")
		}); err != nil {
			t.Fatal(err)
		}
		for _, snapshot := range []func(context.Context, string) (store.ControlSnapshot, error){db.SnapshotControl, db.SnapshotControlForMove} {
			path := filepath.Join(t.TempDir(), "snapshot.db")
			if _, err := snapshot(ctx, path); err != nil {
				t.Fatal(err)
			}
			copyDB, err := store.OpenExisting(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = copyDB.Close() })
			if err := copyDB.View(ctx, func(tx *store.Tx) error {
				copied, err := tx.DatabaseFailoverEvidence(ctx, "svc_db")
				if err != nil {
					return err
				}
				state, err := tx.GetDatabaseFailoverState(ctx, "svc_db")
				if err == nil && (copied != "" || state.Generation != 7) {
					t.Fatalf("snapshot has evidence %q and generation %d", copied, state.Generation)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
