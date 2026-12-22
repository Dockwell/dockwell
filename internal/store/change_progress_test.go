// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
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

func TestBadStepDoesNotHideOtherChanges(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		checkpoint := []byte(`{"steps":[{"state":1},{"state":1}]}`)
		changes := []struct {
			id    string
			index int
			step  []byte
		}{
			{"chg_good", 1, []byte(`{"state":2}`)},
			{"chg_range", 5, []byte(`{"state":2}`)},
			{"chg_broken", 1, []byte(`{"state":`)},
			{"chg_binary", 1, []byte{0xff}},
			{"chg_null", 1, []byte("null")},
			{"chg_type", 1, []byte(`{"state":"bad"}`)},
		}
		revise(t, db, func(tx *store.RevisionTx) error {
			for _, test := range changes {
				c := exportChange(test.id)
				if err := tx.CreateChange(ctx, c); err != nil {
					return err
				}
				if err := tx.StartApplying(ctx, c.ID, c.Actor, "panel", checkpoint, time.Now()); err != nil {
					return err
				}
				if err := tx.SetStepProgress(ctx, c.ID, 0, []byte(`{"state":3}`)); err != nil {
					return err
				}
				if err := tx.SetStepProgress(ctx, c.ID, test.index, test.step); err != nil {
					return err
				}
			}
			return nil
		})
		logs := &captureLogHandler{}
		previous := slog.Default()
		slog.SetDefault(slog.New(logs))
		t.Cleanup(func() { slog.SetDefault(previous) })
		for range 2 {
			if err := db.View(ctx, func(tx *store.Tx) error {
				list, err := tx.ListChanges(ctx, store.ChangePage{Started: true}, 10)
				if err != nil {
					return err
				}
				if len(list) != len(changes) {
					t.Errorf("got %d changes, want %d", len(list), len(changes))
				}
				for i := range list {
					want := checkpoint
					if list[i].ID == "chg_good" {
						want = []byte(`{"steps":[{"state":3},{"state":2}]}`)
					}
					if !bytes.Equal(list[i].Progress, want) {
						t.Errorf("%s: got %s, want %s", list[i].ID, list[i].Progress, want)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if n := logs.countMsg("using the change's checkpoint because a step is unreadable"); n != len(changes)-1 {
			t.Errorf("logged %d warnings across two reads, want one per damaged change", n)
		}
	})
}

// New readers must fetch the step rows in the same statement as the
// checkpoint. Include projections assembled from local SQL fragments.
func TestOnlyProgressColumnsReadsTheCheckpoint(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "progressColumns" {
				continue
			}
			ast.Inspect(d, func(n ast.Node) bool {
				expr, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				switch expr.(type) {
				case *ast.BasicLit, *ast.BinaryExpr:
					if checkpointRead.MatchString(sqlFragment(expr)) {
						t.Errorf("%s reads the checkpoint without progressColumns()", fset.Position(n.Pos()))
						return false
					}
				}
				return true
			})
		}
	}
}

var checkpointRead = regexp.MustCompile(`(?i)\bchanges\s*\.\s*(?:progress\b|\*)|\bselect\b[^;]*(?:\bprogress\b|(?:\s|\.)\*)[^;]*\b(?:from|join)\s+changes\b`)

func TestCheckpointReadGuard(t *testing.T) {
	for query, want := range map[string]bool{
		"changes.progress":                          true,
		"SELECT id, progress FROM changes":          true,
		"select c.progress\nfrom changes c":         true,
		"SELECT * FROM changes":                     true,
		"SELECT count(*) FROM changes":              false,
		"SELECT progress FROM change_step_progress": false,
		"UPDATE changes SET progress = ?":           false,
	} {
		if checkpointRead.MatchString(query) != want {
			t.Errorf("%q: want checkpoint read = %t", query, want)
		}
	}
}
