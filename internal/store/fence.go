// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"fmt"
)

// ErrFenced is what a write gets once a move or a newer generation has fenced
// the store: the control plane no longer leads, and nothing it writes would
// reach the one that does (ADR 0126).
var ErrFenced = errors.New("this control plane no longer leads")

// Fence stops every write but those made through it (ThroughFence), with why,
// and returns once no write is under way. Writes after it fail with an error
// that wraps ErrFenced. Lift takes the fence down, as when a handover that
// didn't finish is cancelled.
func (db *DB) Fence(why string) {
	db.gate.Lock()
	defer db.gate.Unlock()
	err := fmt.Errorf("%w: %s", ErrFenced, why)
	db.fence.Store(&err)
}

// Lift takes a fence down.
func (db *DB) Lift() {
	db.gate.Lock()
	defer db.gate.Unlock()
	db.fence.Store(nil)
}

// Fenced is why the store takes no writes, or nil while it does.
func (db *DB) Fenced() error {
	if why := db.fence.Load(); why != nil {
		return *why
	}
	return nil
}

type throughFenceKey struct{}

// ThroughFence lets the writes made with ctx through a fence: the move's own,
// which record how it goes.
func ThroughFence(ctx context.Context) context.Context {
	return context.WithValue(ctx, throughFenceKey{}, true)
}

func throughFence(ctx context.Context) bool {
	through, _ := ctx.Value(throughFenceKey{}).(bool)
	return through
}

// Checkpoint makes every write committed so far durable on disk, beyond a
// process's crash: SQLite in WAL mode with synchronous=NORMAL can lose its last
// commits to a power cut or a kernel's crash until the WAL is checkpointed. A
// move's commit is made durable this way before anyone hears of it (ADR 0126).
// Postgres commits durably already.
func (db *DB) Checkpoint(ctx context.Context) error {
	if db.Backend() != SQLite {
		return nil
	}
	var busy, logged, checkpointed int
	if err := db.write.QueryRowContext(ctx, "PRAGMA wal_checkpoint(FULL)").Scan(&busy, &logged, &checkpointed); err != nil {
		return fmt.Errorf("can't checkpoint the store: %w", err)
	}
	if busy != 0 {
		return errors.New("can't checkpoint the store: a reader held it")
	}
	return nil
}
