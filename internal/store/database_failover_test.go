// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"errors"
	"fmt"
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

		// First adopt from zero produces 1.
		var gen uint64
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			gen, err = tx.AdoptDatabaseFailoverGeneration(ctx, "svc_db1", 1, now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if gen != 1 {
			t.Fatalf("first adopt = %d, want 1", gen)
		}

		// Cancel persistence survives reads and clears cleanly without changing generation.
		cancelAt := now.Add(30 * time.Second)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.SetDatabaseFailoverCancelled(ctx, "svc_db1", "srv_p", cancelAt)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetDatabaseFailoverState(ctx, "svc_db1")
			if err != nil {
				return err
			}
			if !got.CancelledOutageAt.Equal(cancelAt) || got.CancelledPrimaryServer != "srv_p" || got.Generation != 1 {
				t.Fatalf("after cancel = %+v", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.ClearDatabaseFailoverCancelled(ctx, "svc_db1", cancelAt.Add(time.Second))
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetDatabaseFailoverState(ctx, "svc_db1")
			if err != nil {
				return err
			}
			if !got.CancelledOutageAt.IsZero() || got.CancelledPrimaryServer != "" || got.Generation != 1 {
				t.Fatalf("after clear cancel = %+v", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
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
				DatabaseID:           "svc_db1",
				Generation:           3,
				LastFailoverAt:       failAt,
				LastChangeID:         "chg_auto1",
				LastFromServer:       "srv_p",
				LastFromName:         "db-1",
				LastToServer:         "srv_r",
				LastToName:           "db-2",
				LastLagSeconds:       0,
				LastLagBytes:         128,
				LastLossBoundSeconds: new(int64(39)),
				LastOutcome:          "promoted",
				LastReason:           "corroborated_loss",
				UpdatedAt:            failAt,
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
			if got.LastLossBoundSeconds == nil || *got.LastLossBoundSeconds != 39 {
				t.Fatalf("unexpected write-loss bound: %+v", got)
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

func TestListApplyingAndRecentFleetChangesFindsOldApplyingPast50Changes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			// Old applying reboot change on srv_p.
			if err := tx.CreateChange(ctx, store.Change{
				ID: "chg_reboot_old", Summary: "Reboot db-1", Actor: "alice",
				State: store.ChangePlanned, Fingerprint: "fp0", Plan: []byte("{}"), CreatedAt: now,
				Fleet: store.FleetReboot, Servers: []string{"srv_p"},
			}); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, "chg_reboot_old", "alice", "panel", nil, now.Add(time.Second)); err != nil {
				return err
			}
			// 60 newer applied app deploys so a LIMIT 50 query would miss chg_reboot_old.
			for i := range 60 {
				id := fmt.Sprintf("chg_deploy_%02d", i)
				at := now.Add(time.Duration(i+2) * time.Second)
				if err := tx.CreateChange(ctx, store.Change{
					ID: id, Summary: "Deploy web", Actor: "alice",
					State: store.ChangePlanned, Fingerprint: id, Plan: []byte("{}"), CreatedAt: at,
					Servers: []string{"srv_app"},
				}); err != nil {
					return err
				}
				if err := tx.StartApplying(ctx, id, "alice", "panel", nil, at); err != nil {
					return err
				}
				if err := tx.SetChangeState(ctx, id, store.ChangeApplied, "", at); err != nil {
					return err
				}
			}
			// Recent applied update on srv_p.
			updAt := now.Add(2 * time.Minute)
			if err := tx.CreateChange(ctx, store.Change{
				ID: "chg_upd_recent", Summary: "Install updates on db-1", Actor: "alice",
				State: store.ChangePlanned, Fingerprint: "fpu", Plan: []byte("{}"), CreatedAt: updAt,
				Fleet: store.FleetInstallUpdates, Servers: []string{"srv_p"},
			}); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, "chg_upd_recent", "alice", "panel", nil, updAt); err != nil {
				return err
			}
			return tx.SetChangeState(ctx, "chg_upd_recent", store.ChangeApplied, "", updAt)
		}); err != nil {
			t.Fatal(err)
		}

		var found []store.Change
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			found, err = tx.ListApplyingAndRecentFleetChanges(
				ctx,
				[]string{"srv_p"},
				[]string{store.FleetReboot, store.FleetInstallUpdates, store.FleetAgentUpgrade},
				now.Add(time.Minute),
			)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		gotIDs := make(map[string]bool, len(found))
		for _, ch := range found {
			gotIDs[ch.ID] = true
		}
		if !gotIDs["chg_reboot_old"] {
			t.Fatalf("missing old applying reboot change past 60 newer changes: got %v", gotIDs)
		}
		if !gotIDs["chg_upd_recent"] {
			t.Fatalf("missing recent fleet update change: got %v", gotIDs)
		}
		if len(found) != 2 {
			t.Fatalf("got %d changes (%v), want exactly 2", len(found), gotIDs)
		}
	})
}

func TestFailoverEvidenceForcesPostgresCommitDurability(t *testing.T) {
	storetest.Require(t, store.Postgres)
	db, location := storetest.Open(t, store.Postgres)
	ctx := t.Context()
	storetest.Exec(t, location, `
		CREATE FUNCTION evidence_unsynced() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM set_config('synchronous_commit', 'off', true);
			RETURN NEW;
		END $$;
		CREATE TRIGGER evidence_unsynced BEFORE INSERT OR UPDATE ON database_failover_evidence
			FOR EACH ROW EXECUTE FUNCTION evidence_unsynced();
		CREATE FUNCTION evidence_assert_synced() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF current_setting('synchronous_commit') <> 'on' THEN
				RAISE EXCEPTION 'evidence committed without synchronous_commit';
			END IF;
			RETURN NULL;
		END $$;
		CREATE CONSTRAINT TRIGGER evidence_assert_synced AFTER INSERT OR UPDATE ON database_failover_evidence
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION evidence_assert_synced();
	`)
	if err := db.Update(ctx, func(tx *store.Tx) error {
		return tx.SaveDatabaseFailoverEvidence(ctx, "svc_db1", "latest position")
	}); err != nil {
		t.Fatal(err)
	}
}
