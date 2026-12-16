// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestPreviewSeedReservations(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		start := make(chan struct{})
		type attempt struct {
			change string
			ok     bool
			err    error
		}
		done := make(chan attempt, 2)
		for _, change := range []string{"a", "b"} {
			go func() {
				<-start
				var ok bool
				err := db.Update(ctx, func(tx *store.Tx) error {
					var err error
					_, ok, err = tx.ReservePreviewSeed(ctx, change, change, "db", "s", 60, 100)
					return err
				})
				done <- attempt{change, ok, err}
			}()
		}
		close(start)
		a, c := <-done, <-done
		if a.err != nil || c.err != nil || a.ok == c.ok {
			t.Fatalf("racing attempts = %+v, %+v", a, c)
		}
		if !a.ok {
			a, c = c, a
		}
		seed := store.PreviewSeed{Service: "db", BackupID: "bak", TakenAt: time.Now().UTC().Truncate(time.Millisecond)}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			reserve := func(change, service, server string, want bool) {
				_, ok, err := tx.ReservePreviewSeed(ctx, change, change, service, server, 60, 100)
				if err != nil || ok != want {
					t.Fatalf("reserve %s %s on %s = %v, %v", change, service, server, ok, err)
				}
			}
			reserve(a.change, "db", "s", true)
			reserve(a.change, "db2", "s", false)
			reserve(c.change, "db2", "other", true)
			if err := tx.PutPreviewSeed(ctx, a.change, a.change, seed); err != nil {
				return err
			}
			if err := tx.FinishPreviewSeed(ctx, a.change, "db", "verified"); err != nil {
				return err
			}
			reserve(c.change, "db", "s", true)
			if err := tx.ReleaseStalePreviewSeeds(ctx); err != nil {
				return err
			}
			reserve(a.change, "db", "s", true)
			rows, err := tx.PreviewSeeds(ctx, a.change)
			seed.Result = "verified"
			if err != nil || len(rows) != 1 || rows[0] != seed {
				t.Fatalf("preview seeds = %+v, %v", rows, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// An interrupted change can remain applying until its agent reconnects.
// Blocked teardown or closing its generation must still release the space.
func TestPreviewReservationTeardownRecovery(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		now := time.Now().UTC()
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_restore", Actor: "test", Summary: "Restore", State: store.ChangeApplying, CreatedAt: now, Plan: []byte("{}")}); err != nil {
				return err
			}
			p := store.Preview{ID: "pvw_test", SourceEnvironmentID: "env_source", EnvironmentID: "env_preview", EnvironmentName: "pr-1", ProjectID: "prj_test", Generation: 1, State: store.PreviewDeploying, CreatedAt: now}
			if err := tx.CreatePreview(ctx, p); err != nil {
				return err
			}
			reserve := func(change string, want bool) {
				_, ok, err := tx.ReservePreviewSeed(ctx, change, p.EnvironmentID, "db", "srv", 60, 100)
				if err != nil || ok != want {
					t.Fatalf("%s: %v %v", change, ok, err)
				}
			}
			reserve("chg_restore", true)
			if err := tx.ReleaseStalePreviewSeeds(ctx); err != nil {
				return err
			}
			reserve("other", false)
			for _, state := range []string{store.PreviewTeardownBlocked, store.PreviewClosed, store.PreviewExpired} {
				p.State = state
				if err := tx.UpdatePreview(ctx, p); err != nil {
					return err
				}
				if err := tx.ReleaseStalePreviewSeeds(ctx); err != nil {
					return err
				}
				reserve("other", true)
				if err := tx.ReleasePreviewSeeds(ctx, "other", "change_blocked"); err != nil {
					return err
				}
				reserve("chg_restore", true)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPreviewSeedDispatchCountsOnlyOtherLiveReservations(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		if err := db.Update(ctx, func(tx *store.Tx) error {
			// B planned with 200 free. C finished and used 100. A now owns
			// 60, so B must deduct 60 even though its stale plan admits it.
			reserve := func(change string, need, free, wantOthers int64) {
				others, ok, err := tx.ReservePreviewSeed(ctx, change, change, "db", "server", need, free)
				if err != nil || !ok || others != wantOthers {
					t.Fatalf("%s: others=%d, admitted=%v, err=%v", change, others, ok, err)
				}
			}
			reserve("C", 100, 200, 0)
			if err := tx.FinishPreviewSeed(ctx, "C", "db", "verified"); err != nil {
				return err
			}
			reserve("A", 60, 100, 0)
			reserve("B", 60, 200, 60)
			reserve("B", 60, 200, 60)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPreviewSeedStoppedChange(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		for state, want := range map[string]string{store.ChangeFailed: "change_failed", store.ChangeDiscarded: "change_discarded", "blocked": "change_blocked"} {
			if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
				if err := tx.CreateChange(ctx, store.Change{ID: state, Actor: "test", Summary: "Restore", State: store.ChangeApplying, CreatedAt: time.Now(), Plan: []byte("{}")}); err != nil {
					return err
				}
				for _, seed := range []store.PreviewSeed{{Service: "a"}, {Service: "b", Result: "verified"}} {
					if err := tx.PutPreviewSeed(ctx, state, state, seed); err != nil {
						return err
					}
				}
				if state == "blocked" {
					if err := tx.ReleasePreviewSeeds(ctx, state, "change_blocked"); err != nil {
						return err
					}
				} else if err := tx.SetChangeState(ctx, state, state, "", time.Time{}); err != nil {
					return err
				}
				rows, err := tx.PreviewSeeds(ctx, state)
				if err != nil || len(rows) != 2 || rows[0].Result != want || rows[1].Result != "verified" {
					t.Fatalf("%s: %+v, %v", state, rows, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
