// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A move goes ready, handing over, moved, and on the new control server,
// received and confirmed; each step takes only the state before it.
func TestAControlMoveGoesThroughItsStatesInOrder(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		step := func(name string, want bool, fn func(tx *store.Tx) (bool, error)) {
			t.Helper()
			var got bool
			if err := db.Update(ctx, func(tx *store.Tx) (err error) { got, err = fn(tx); return err }); err != nil || got != want {
				t.Fatalf("%s = %v, %v; want %v", name, got, err, want)
			}
		}
		read := func(id string) store.ControlMove {
			t.Helper()
			var m store.ControlMove
			if err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, id); return err }); err != nil {
				t.Fatal(err)
			}
			return m
		}
		create := func(id string) {
			t.Helper()
			if err := db.Update(ctx, func(tx *store.Tx) error {
				return tx.CreateControlMove(ctx, store.ControlMove{
					ID: id, Address: "https://203.0.113.9:7443", PlanDigest: "d", SecretHash: []byte("h"),
					ExpiresAt: now.Add(time.Hour), Actor: "tests", CreatedAt: now, FromServer: "srv_old",
				})
			}); err != nil {
				t.Fatal(err)
			}
		}
		create("mov_1")
		create("mov_2")
		if read("mov_1").State != store.ControlMoveCancelled {
			t.Fatal("a newer move didn't replace the one waiting")
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			_, err := tx.FencingControlMove(ctx)
			return err
		}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a move that waits fences the store: %v", err)
		}
		step("prepare after it ran out", false, func(tx *store.Tx) (bool, error) {
			return tx.PrepareControlMove(ctx, "mov_2", "new", []byte("k"), 5, "gen_5", now.Add(2*time.Hour))
		})
		step("prepare", true, func(tx *store.Tx) (bool, error) {
			return tx.PrepareControlMove(ctx, "mov_2", "new", []byte("k"), 5, "gen_5", now)
		})
		step("prepare again", false, func(tx *store.Tx) (bool, error) {
			return tx.PrepareControlMove(ctx, "mov_2", "new", []byte("k"), 5, "gen_5", now)
		})
		var fencing store.ControlMove
		_ = db.View(ctx, func(tx *store.Tx) (err error) { fencing, err = tx.FencingControlMove(ctx); return err })
		if fencing.ID != "mov_2" || !fencing.Fences() || fencing.Generation != 5 {
			t.Fatalf("fencing move = %+v", fencing)
		}
		step("give back", true, func(tx *store.Tx) (bool, error) { return tx.ResetControlMove(ctx, "mov_2", now) })
		if m := read("mov_2"); m.State != store.ControlMoveReady || m.Generation != 0 || m.Receiver != "" {
			t.Fatalf("a move given back = %+v, want ready again", m)
		}
		step("prepare once more", true, func(tx *store.Tx) (bool, error) {
			return tx.PrepareControlMove(ctx, "mov_2", "new", []byte("k"), 6, "gen_6", now)
		})
		step("commit", true, func(tx *store.Tx) (bool, error) {
			return tx.CommitControlMove(ctx, "mov_2", []byte("digest"), now, now.Add(30*24*time.Hour))
		})
		step("cancel once moved", false, func(tx *store.Tx) (bool, error) { return tx.CancelControlMove(ctx, "mov_2", "no") })
		if m := read("mov_2"); m.State != store.ControlMoveMoved || m.Here() || !m.Fences() || m.MovedAt.IsZero() {
			t.Fatalf("a committed move = %+v", m)
		}
		step("confirm where it moved from", false, func(tx *store.Tx) (bool, error) { return tx.ConfirmControlMove(ctx, "mov_2", now) })
		// The same row, as the new control server takes it in.
		step("receive", true, func(tx *store.Tx) (bool, error) {
			return tx.ReceiveControlMove(ctx, "mov_2", []byte("digest"), now, now.Add(30*24*time.Hour))
		})
		if m := read("mov_2"); !m.Here() || m.Fences() {
			t.Fatalf("a received move = %+v, want here, fencing nothing", m)
		}
		step("confirm", true, func(tx *store.Tx) (bool, error) { return tx.ConfirmControlMove(ctx, "mov_2", now) })
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.EndControlWayBack(ctx, "mov_2") }); err != nil {
			t.Fatal(err)
		}
		if m := read("mov_2"); m.State != store.ControlMoveConfirmed || !m.WayBackEnded {
			t.Fatalf("a confirmed move = %+v", m)
		}
		var latest store.ControlMove
		_ = db.View(ctx, func(tx *store.Tx) (err error) { latest, err = tx.LatestControlMove(ctx); return err })
		if latest.ID != "mov_2" {
			t.Fatalf("latest = %s, want mov_2", latest.ID)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.SetControlGeneration(ctx, 99, "gen_99", now) }); err != nil {
			t.Fatal(err)
		}
		var cb store.ControlBackup
		_ = db.View(ctx, func(tx *store.Tx) (err error) { cb, err = tx.ControlBackup(ctx); return err })
		if cb.Generation != 99 || cb.GenerationID != "gen_99" {
			t.Fatalf("generation = %d %s, want 99 gen_99", cb.Generation, cb.GenerationID)
		}
	})
}

// A fence stops every write but those made through it, until it's lifted, and
// waits for a write under way.
func TestAFenceStopsWritesButTheMovesOwn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		put := func(ctx context.Context, k string) error {
			return db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, k, []byte("v")) })
		}
		started, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- db.Update(ctx, func(tx *store.Tx) error {
				close(started)
				<-release
				return tx.PutSetting(ctx, "tests.under-way", []byte("v"))
			})
		}()
		<-started
		fenced := make(chan struct{})
		go func() {
			db.Fence("tests")
			close(fenced)
		}()
		select {
		case <-fenced:
			t.Fatal("the fence went up while a write was under way")
		case <-time.After(100 * time.Millisecond):
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		<-fenced
		if err := put(ctx, "tests.after"); !errors.Is(err, store.ErrFenced) {
			t.Fatalf("a write behind the fence = %v, want ErrFenced", err)
		}
		if err := put(store.ThroughFence(ctx), "tests.through"); err != nil {
			t.Fatalf("a write through the fence = %v", err)
		}
		db.Lift()
		if err := put(ctx, "tests.lifted"); err != nil || db.Fenced() != nil {
			t.Fatalf("a write once the fence is down = %v", err)
		}
	})
}

// A confirmed move's way back is ended even once a newer move exists: the old
// control server is asked for the newest confirmed move whose way back it
// hasn't ended, not the newest move (L8). A commit that couldn't be made
// durable goes back to handing over, so it can be given back.
func TestAConfirmedMovesWayBackOutlivesANewerMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		update := func(fn func(tx *store.Tx) error) {
			t.Helper()
			if err := db.Update(ctx, fn); err != nil {
				t.Fatal(err)
			}
		}
		pending := func() (store.ControlMove, error) {
			var m store.ControlMove
			err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.PendingWayBack(ctx); return err })
			return m, err
		}
		create := func(id string, at time.Time) {
			t.Helper()
			update(func(tx *store.Tx) error {
				return tx.CreateControlMove(ctx, store.ControlMove{
					ID: id, Address: "https://203.0.113.9:7443", PlanDigest: "d", SecretHash: []byte("h"),
					ExpiresAt: at.Add(time.Hour), Actor: "tests", CreatedAt: at, FromServer: "srv_old",
				})
			})
		}
		// The move that brought the control plane here, confirmed.
		create("mov_here", now)
		update(func(tx *store.Tx) error {
			if _, err := tx.PrepareControlMove(ctx, "mov_here", "new", []byte("k"), 5, "gen_5", now); err != nil {
				return err
			}
			if _, err := tx.ReceiveControlMove(ctx, "mov_here", []byte("d"), now, now.Add(time.Hour)); err != nil {
				return err
			}
			_, err := tx.ConfirmControlMove(ctx, "mov_here", now)
			return err
		})
		// A newer move from here, waiting for its new machine.
		create("mov_next", now.Add(time.Minute))
		if m, err := pending(); err != nil || m.ID != "mov_here" {
			t.Fatalf("pending way back with a newer move = %+v, %v; want mov_here", m, err)
		}
		update(func(tx *store.Tx) error { return tx.EndControlWayBack(ctx, "mov_here") })
		if _, err := pending(); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("pending way back once ended = %v, want none", err)
		}

		// A commit taken back.
		update(func(tx *store.Tx) error {
			if _, err := tx.PrepareControlMove(ctx, "mov_next", "new", []byte("k"), 6, "gen_6", now); err != nil {
				return err
			}
			_, err := tx.CommitControlMove(ctx, "mov_next", []byte("d"), now, now.Add(time.Hour))
			return err
		})
		var back bool
		update(func(tx *store.Tx) (err error) { back, err = tx.UncommitControlMove(ctx, "mov_next"); return err })
		var m store.ControlMove
		if err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, "mov_next"); return err }); err != nil || !back ||
			m.State != store.ControlMoveHandingOver || !m.MovedAt.IsZero() || m.Generation != 6 {
			t.Fatalf("a commit taken back = %+v, %v, %v; want handing over again, with its generation", m, back, err)
		}
		if err := db.Checkpoint(ctx); err != nil {
			t.Fatalf("checkpoint: %v", err)
		}
	})
}

// An empty store holds nothing a person made; a change is something (L10).
func TestAStoreSaysWhetherItHoldsManagedState(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		held := func() bool {
			t.Helper()
			var h bool
			if err := db.View(ctx, func(tx *store.Tx) (err error) { h, err = tx.HoldsManagedState(ctx); return err }); err != nil {
				t.Fatal(err)
			}
			return h
		}
		if held() {
			t.Fatal("an empty store holds managed state")
		}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{ID: "chg_1", Summary: "s", Actor: "tests", State: store.ChangePlanned, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: time.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		if !held() {
			t.Fatal("a store with a change holds no managed state")
		}
	})
}
