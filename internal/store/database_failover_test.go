// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDatabaseFailoverStateMonotonicAndOutcomes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

		if err := db.View(ctx, func(tx *store.Tx) error {
			_, err := tx.GetDatabaseFailoverState(ctx, "svc_db1")
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("expected ErrNotFound, got %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Bump from zero produces 1.
		var gen uint64
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			gen, err = tx.BumpDatabaseFailoverGeneration(ctx, "svc_db1", 0, now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if gen != 1 {
			t.Fatalf("first bump = %d, want 1", gen)
		}

		// Adopt raises high-water mark and never goes backwards.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			got, err := tx.AdoptDatabaseFailoverGeneration(ctx, "svc_db1", 5, now.Add(time.Second))
			if err != nil {
				return err
			}
			if got != 5 {
				t.Fatalf("adopt(5) = %d, want 5", got)
			}
			got, err = tx.AdoptDatabaseFailoverGeneration(ctx, "svc_db1", 2, now.Add(2*time.Second))
			if err != nil {
				return err
			}
			if got != 5 {
				t.Fatalf("adopt(2) regressed to %d, want 5", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Save outcome with lower generation keeps high-water mark 5.
		failAt := now.Add(time.Minute)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID:     "svc_db1",
				Generation:     3,
				LastFailoverAt: failAt,
				LastChangeID:   "chg_auto1",
				LastFromServer: "srv_p",
				LastFromName:   "db-1",
				LastToServer:   "srv_r",
				LastToName:     "db-2",
				LastLagSeconds: 0,
				LastLagBytes:   128,
				LastOutcome:    "promoted",
				LastReason:     "corroborated_loss",
				UpdatedAt:      failAt,
			})
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetDatabaseFailoverState(ctx, "svc_db1")
			if err != nil {
				return err
			}
			if got.Generation != 5 {
				t.Fatalf("generation = %d, want 5", got.Generation)
			}
			if got.LastChangeID != "chg_auto1" || got.LastFromServer != "srv_p" || got.LastToServer != "srv_r" || got.LastOutcome != "promoted" {
				t.Fatalf("unexpected outcome: %+v", got)
			}
			if got.LastLagSeconds != 0 || got.LastLagBytes != 128 {
				t.Fatalf("unexpected lag: %d s / %d B", got.LastLagSeconds, got.LastLagBytes)
			}
			recent, ok, err := tx.RecentServerFailover(ctx, "srv_p", failAt.Add(-time.Hour))
			if err != nil || !ok || recent.DatabaseID != "svc_db1" {
				t.Fatalf("RecentServerFailover(srv_p) = (%+v, %v, %v)", recent, ok, err)
			}
			_, ok, err = tx.RecentServerFailover(ctx, "srv_p", failAt.Add(time.Minute))
			if err != nil || ok {
				t.Fatalf("RecentServerFailover past window = (%v, %v), want false", ok, err)
			}
			all, err := tx.ListDatabaseFailoverStates(ctx)
			if err != nil || len(all) != 1 {
				t.Fatalf("ListDatabaseFailoverStates = (%d, %v), want 1", len(all), err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
