// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"encoding/json"
	"fmt"
)

// progressColumns and scanProgress keep the checkpoint and its newer steps
// in one read, even for pages of changes. The primary key starts with change_id.
func (t *Tx) progressColumns() string {
	aggregate := "json_group_object(position, json(CAST(progress AS TEXT)))"
	if t.dialect.backend == Postgres {
		aggregate = "json_object_agg(position, convert_from(progress, 'UTF8')::json)::text"
	}
	return "changes.progress, (SELECT " + aggregate + " FROM change_step_progress WHERE change_id = changes.id)"
}

// scanProgress reads the supplied columns followed by progressColumns. Only
// the steps array is interpreted here. The revision engine owns its contents
// and the other fields, including ones added by future versions.
func scanProgress(row interface{ Scan(...any) error }, progress *[]byte, columns ...any) error {
	var updates []byte
	if err := row.Scan(append(columns, progress, &updates)...); err != nil {
		return err
	}
	if len(updates) == 0 || string(updates) == "{}" {
		return nil
	}
	var fields map[string]json.RawMessage
	var steps []json.RawMessage
	var changed map[int]json.RawMessage
	if err := json.Unmarshal(*progress, &fields); err != nil {
		return fmt.Errorf("can't read the progress checkpoint: %w", err)
	}
	if err := json.Unmarshal(fields["steps"], &steps); err != nil {
		return fmt.Errorf("can't read the checkpoint's steps: %w", err)
	}
	if err := json.Unmarshal(updates, &changed); err != nil {
		return fmt.Errorf("can't read step progress: %w", err)
	}
	for i, step := range changed {
		if i < 0 || i >= len(steps) {
			return fmt.Errorf("step %d is outside the checkpoint's %d steps", i, len(steps))
		}
		steps[i] = step
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return err
	}
	fields["steps"] = b
	*progress, err = json.Marshal(fields)
	return err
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
