// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"time"
)

// PreviewSeed is a generation's database result. Only "verified" exposes
// backup metadata to readers. An empty result means the restore is pending.
type PreviewSeed struct {
	Service, BackupID, Result string
	TakenAt                   time.Time
}

// PutPreviewSeed records the result or pending backup of a new generation.
func (t *Tx) PutPreviewSeed(ctx context.Context, env, change string, s PreviewSeed) error {
	_, err := t.exec(ctx, `INSERT INTO preview_seeds (environment_id, service, change_id, backup_id, taken_at, result)
 VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (environment_id, service) DO UPDATE SET
 change_id=excluded.change_id, backup_id=excluded.backup_id, taken_at=excluded.taken_at, result=excluded.result`,
		env, s.Service, change, s.BackupID, millis(s.TakenAt), s.Result)
	return err
}

// PreviewSeeds lists the generation’s databases in card order.
func (t *Tx) PreviewSeeds(ctx context.Context, env string) ([]PreviewSeed, error) {
	rows, err := t.query(ctx, `SELECT service, backup_id, taken_at, result FROM preview_seeds WHERE environment_id=? ORDER BY service`, env)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PreviewSeed
	for rows.Next() {
		var s PreviewSeed
		var at int64
		if err := rows.Scan(&s.Service, &s.BackupID, &at, &s.Result); err != nil {
			return nil, err
		}
		s.TakenAt = fromMillis(at)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ReservePreviewSeed runs in a serialized write transaction on both backends.
// A resumed step replaces its own reservation, never another step's. The
// returned sum goes to the agent for its check against current free space.
func (t *Tx) ReservePreviewSeed(ctx context.Context, change, env, service, server string, need, free int64) (int64, bool, error) {
	if need <= 0 || free < need {
		return 0, false, nil
	}
	var used int64
	if err := t.queryRow(ctx, `SELECT COALESCE(SUM(reserved_bytes),0) FROM preview_seed_reservations WHERE server_id=? AND NOT (change_id=? AND service=?)`, server, change, service).Scan(&used); err != nil {
		return 0, false, err
	}
	if free-need < used {
		return 0, false, nil
	}
	_, err := t.exec(ctx, `INSERT INTO preview_seed_reservations (change_id,environment_id,service,server_id,reserved_bytes)
 VALUES (?,?,?,?,?) ON CONFLICT (change_id,service) DO UPDATE SET reserved_bytes=excluded.reserved_bytes`, change, env, service, server, need)
	return used, err == nil, err
}

// FinishPreviewSeed records the agent’s result and returns the reserved space.
func (t *Tx) FinishPreviewSeed(ctx context.Context, change, service, result string) error {
	if _, err := t.exec(ctx, `UPDATE preview_seeds SET result=? WHERE change_id=? AND service=?`, result, change, service); err != nil {
		return err
	}
	_, err := t.exec(ctx, `DELETE FROM preview_seed_reservations WHERE change_id=? AND service=?`, change, service)
	return err
}

// ReleasePreviewSeeds frees all space held by a change that stopped running.
func (t *Tx) ReleasePreviewSeeds(ctx context.Context, change, reason string) error {
	if _, err := t.exec(ctx, `UPDATE preview_seeds SET result=? WHERE change_id=? AND result=''`, reason, change); err != nil {
		return err
	}
	_, err := t.exec(ctx, `DELETE FROM preview_seed_reservations WHERE change_id=?`, change)
	return err
}

// ReleaseStalePreviewSeeds never expires an active restore by wall clock.
// An interrupted applying change owns its space until resume or rollback.
func (t *Tx) ReleaseStalePreviewSeeds(ctx context.Context) error {
	if _, err := t.exec(ctx, `UPDATE preview_seeds SET result='change_blocked' WHERE result='' AND EXISTS
 (SELECT 1 FROM previews WHERE previews.environment_id=preview_seeds.environment_id
 AND state IN (?,?,?))`, PreviewClosed, PreviewExpired, PreviewTeardownBlocked); err != nil {
		return err
	}
	_, err := t.exec(ctx, `DELETE FROM preview_seed_reservations WHERE NOT EXISTS
 (SELECT 1 FROM changes WHERE changes.id=preview_seed_reservations.change_id AND state=?)
 OR EXISTS (SELECT 1 FROM previews WHERE previews.environment_id=preview_seed_reservations.environment_id
 AND state IN (?,?,?))`, ChangeApplying, PreviewClosed, PreviewExpired, PreviewTeardownBlocked)
	return err
}
