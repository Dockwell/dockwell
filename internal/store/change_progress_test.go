// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestUpgradeFrom97KeepsChangeProgress(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		location := storetest.New(t, backend)
		old, err := store.OpenAt(ctx, location, 97)
		if err != nil {
			t.Fatal(err)
		}
		checkpoint := []byte(`{"steps":[{"state":3},{"state":1}],"accepted_fleet_outage":true}`)
		c := exportChange("chg_resume")
		revise(t, old, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			return tx.StartApplying(ctx, c.ID, c.Actor, "panel", checkpoint, time.Now())
		})
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetChange(ctx, c.ID)
			if err == nil && (!bytes.Equal(got.Progress, checkpoint) || !bytes.Equal(got.Plan, c.Plan) || got.State != store.ChangeApplying) {
				t.Errorf("upgraded change: %+v", got)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		revise(t, db, func(tx *store.RevisionTx) error {
			return tx.SetStepProgress(ctx, c.ID, 1, []byte(`{"state":3}`))
		})
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetChange(ctx, c.ID)
			if err == nil && string(got.Progress) != `{"accepted_fleet_outage":true,"steps":[{"state":3},{"state":3}]}` {
				t.Errorf("after resuming: %s", got.Progress)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// Check each projection while a change is still applying. A reader that
// selects the checkpoint alone will see "queued" instead of "done".
func TestAllChangeReadersIncludeRecordedSteps(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		c := exportChange("chg_undo")
		c.Reverts = "chg_original"
		checkpoint := []byte(`{"steps":[{"message":"first"},{"message":"queued"}],"other":{"count":9007199254740993}}`)
		revise(t, db, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, exportChange(c.Reverts)); err != nil {
				return err
			}
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, c.ID, c.Actor, "panel", checkpoint, time.Now()); err != nil {
				return err
			}
			if err := tx.SetStepProgress(ctx, c.ID, 1, []byte(`{"message":"running","activity":"working"}`)); err != nil {
				return err
			}
			return tx.SetStepProgress(ctx, c.ID, 1, []byte(`{"message":"done"}`))
		})
		abort := errors.New("stop before committing the checkpoint")
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.SetChangeProgress(ctx, c.ID, []byte(`{"steps":[]}`)); err != nil {
				return err
			}
			return abort
		}); !errors.Is(err, abort) {
			t.Fatal(err)
		}
		check := func(reader string, raw []byte) {
			t.Helper()
			var got struct {
				Steps []struct{ Message, Activity string }
				Other struct{ Count int64 }
			}
			if err := json.Unmarshal(raw, &got); err != nil || len(got.Steps) != 2 || got.Steps[0].Message != "first" || got.Steps[1].Message != "done" || got.Steps[1].Activity != "" || got.Other.Count != 9007199254740993 {
				t.Errorf("%s: %s, %v", reader, raw, err)
			}
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			ids := []string{c.ID, c.Reverts}
			got, err := tx.GetChange(ctx, c.ID)
			if err != nil {
				return err
			}
			check("GetChange", got.Progress)
			if !bytes.Equal(got.Plan, c.Plan) {
				t.Errorf("plan changed: %s", got.Plan)
			}
			many, err := tx.GetChanges(ctx, ids)
			if err != nil {
				return err
			}
			check("GetChanges", many[c.ID].Progress)
			if many[c.Reverts].Progress != nil {
				t.Error("another change picked up the step")
			}
			builds, err := tx.GetChangeProgress(ctx, ids)
			if err != nil {
				return err
			}
			check("GetChangeProgress", builds[c.ID].Progress)
			entries, err := tx.TimelineEntries(ctx, []store.TimelinePlace{{ID: c.ID, Change: true}})
			if err != nil {
				return err
			}
			check("TimelineEntries", entries[0].Change.Progress)
			list, err := tx.ListChanges(ctx, store.ChangePage{Started: true}, 10)
			if err != nil {
				return err
			}
			check("ListChanges", list[0].Progress)
			applying, err := tx.ListApplyingAndRecentFleetChanges(ctx, nil, nil, time.Time{})
			if err != nil {
				return err
			}
			check("ListApplyingAndRecentFleetChanges", applying[0].Progress)
			undo, err := tx.Reverting(ctx, []string{c.Reverts})
			if err != nil {
				return err
			}
			check("Reverting", undo[0].Progress)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		revise(t, db, func(tx *store.RevisionTx) error { return tx.SetChangeProgress(ctx, c.ID, checkpoint) })
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetChange(ctx, c.ID)
			if !bytes.Equal(got.Progress, checkpoint) {
				t.Errorf("stale step after checkpoint: %s", got.Progress)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
