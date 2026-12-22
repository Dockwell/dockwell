// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"unicode/utf8"
)

var validStepProgress = json.Valid

// RegisterStepProgressValidator lets revision check its own JSON fields at
// read time. Otherwise a valid object with (say) a string state can still
// break the whole page when revision decodes it. Called only at init.
func RegisterStepProgressValidator(valid func([]byte) bool) {
	validStepProgress = valid
}

// progressColumns and scanProgress keep the checkpoint and its newer steps
// in one read, even for pages of changes. The primary key starts with change_id.
func (t *Tx) progressColumns() string {
	// Keep the bytes opaque here. One malformed row must not abort a whole
	// page in the database's JSON parser before we can use its checkpoint.
	aggregate := "json_group_object(position, hex(progress))"
	if t.dialect.backend == Postgres {
		aggregate = "json_object_agg(position, encode(progress, 'hex'))::text"
	}
	return "changes.progress, (SELECT " + aggregate + " FROM change_step_progress WHERE change_id = changes.id)"
}

// scanProgress reads the supplied columns followed by progressColumns. Only
// the steps array is interpreted here. The revision engine owns its contents
// and the other fields, including ones added by future versions.
func (t *Tx) scanProgress(row interface{ Scan(...any) error }, progress *[]byte, id *string, columns ...any) error {
	var updates []byte
	dest := make([]any, 1, len(columns)+3)
	dest[0] = id
	dest = append(dest, columns...)
	if err := row.Scan(append(dest, progress, &updates)...); err != nil {
		return err
	}
	if len(updates) == 0 || string(updates) == "{}" {
		return nil
	}
	merged, err := mergeProgress(*progress, updates)
	if err != nil {
		t.warnBadProgress(*id, err)
		return nil
	}
	*progress = merged
	return nil
}

func mergeProgress(checkpoint, updates []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	var steps []json.RawMessage
	var changed map[int]string
	if err := json.Unmarshal(checkpoint, &fields); err != nil {
		return nil, fmt.Errorf("can't read the progress checkpoint: %w", err)
	}
	if err := json.Unmarshal(fields["steps"], &steps); err != nil {
		return nil, fmt.Errorf("can't read the checkpoint's steps: %w", err)
	}
	if err := json.Unmarshal(updates, &changed); err != nil {
		return nil, fmt.Errorf("can't read step progress: %w", err)
	}
	for i, encoded := range changed {
		if i < 0 || i >= len(steps) {
			return nil, fmt.Errorf("step %d is outside the checkpoint's %d steps", i, len(steps))
		}
		step, err := hex.DecodeString(encoded)
		step = bytes.TrimSpace(step)
		if err != nil || len(step) == 0 || step[0] != '{' || !utf8.Valid(step) || !validStepProgress(step) {
			return nil, fmt.Errorf("step %d has invalid progress", i)
		}
		steps[i] = step
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}
	fields["steps"] = b
	return json.Marshal(fields)
}

// Warn once per change on this store, bounding the cache as for history chunks.
func (t *Tx) warnBadProgress(id string, err error) {
	if t.db != nil {
		t.db.badProgressMu.Lock()
		if t.db.badProgress == nil {
			t.db.badProgress = make(map[string]struct{})
		}
		if _, seen := t.db.badProgress[id]; seen {
			t.db.badProgressMu.Unlock()
			return
		}
		if len(t.db.badProgress) >= 4096 {
			clear(t.db.badProgress)
		}
		t.db.badProgress[id] = struct{}{}
		t.db.badProgressMu.Unlock()
	}
	slog.Warn("using the change's checkpoint because a step is unreadable", slog.String("change", id), slog.Any("error", err))
}

// SetStepProgress records just one step, in the transaction that records
// its deployment. SetChangeProgress folds these rows into the next checkpoint.
func (t *RevisionTx) SetStepProgress(ctx context.Context, changeID string, position int, progress []byte) error {
	_, err := t.exec(ctx, `INSERT INTO change_step_progress (change_id, position, progress) VALUES (?, ?, ?)
		ON CONFLICT (change_id, position) DO UPDATE SET progress = excluded.progress`, changeID, position, progress)
	if err != nil {
		return fmt.Errorf("can't record step %d of change %s: %w", position, changeID, err)
	}
	return t.markDrainProgress(ctx, changeID)
}
