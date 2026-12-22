// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCachedStatementAllowsOverlappingRows(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const query = "SELECT ? UNION ALL SELECT ?"
	for range 3 {
		if err := db.View(ctx, func(tx *Tx) error {
			var n int
			return tx.queryRow(ctx, query, 1, 2).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.View(ctx, func(tx *Tx) error {
		if stmt, _ := db.readStatements.find(query, 2); stmt == nil {
			return errors.New("query was not cached")
		}
		a, err := tx.query(ctx, query, 1, 2)
		if err != nil {
			return err
		}
		defer a.Close()
		b, err := tx.query(ctx, query, 3, 4)
		if err != nil {
			return err
		}
		defer b.Close()
		for _, want := range []struct{ first, second int }{{1, 3}, {2, 4}} {
			if !a.Next() || !b.Next() {
				return errors.Join(errors.New("expected both rows"), a.Err(), b.Err())
			}
			var first, second int
			if err := errors.Join(a.Scan(&first), b.Scan(&second)); err != nil {
				return err
			}
			if first != want.first || second != want.second {
				return fmt.Errorf("got (%d, %d), want (%d, %d)", first, second, want.first, want.second)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStatementAdmissionBounds(t *testing.T) {
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cache := db.readStatements
	for _, query := range []string{
		"SELECT 1 WHERE 1 IN (?, ?)",
		"VALUES (?), (?)",
		"SELECT '" + strings.Repeat("x", maxStatementSQL) + "'",
	} {
		for range 3 {
			cache.find(query, 2)
		}
		cache.prepare(t.Context(), db.read)
	}
	if len(cache.statements) != 0 {
		t.Fatalf("cached excluded statements: %v", cache.statements)
	}
	for i := range cachedStatements + 1 {
		query := fmt.Sprintf("SELECT %d", i)
		for range 3 {
			cache.find(query, 0)
		}
		cache.prepare(t.Context(), db.read)
	}
	if len(cache.statements) != cachedStatements {
		t.Fatalf("cached %d statements, want %d", len(cache.statements), cachedStatements)
	}
}

func BenchmarkSQLiteStatements(b *testing.B) {
	for _, cached := range []bool{false, true} {
		mode := "direct"
		if cached {
			mode = "cached"
		}
		for _, write := range []bool{false, true} {
			operation := "read"
			if write {
				operation = "write"
			}
			b.Run(operation+"/"+mode, func(b *testing.B) {
				ctx := b.Context()
				db, err := Open(ctx, filepath.Join(b.TempDir(), "state.db"))
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = db.Close() })
				if !cached {
					db.readStatements, db.writeStatements = nil, nil
				}
				event := Event{ID: "event", At: time.Unix(1, 0), Action: "benchmark"}
				if err := db.Update(ctx, func(tx *Tx) error { return tx.RecordEvent(ctx, event) }); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					if write {
						event.At = event.At.Add(time.Millisecond)
						err = db.Update(ctx, func(tx *Tx) error { return tx.UpdateEvent(ctx, event) })
					} else {
						err = db.View(ctx, func(tx *Tx) error {
							_, err := tx.GetEvent(ctx, event.ID)
							return err
						})
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
