// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ServerOutages are the active servers recorded as down, with when each went quiet:
// one row a server at most, read without the audit log (ADR 0130).
func (t *Tx) ServerOutages(ctx context.Context) (map[string]time.Time, error) {
	rows, err := t.query(ctx, `SELECT o.server_id, o.down_at FROM server_outages o
		JOIN servers s ON s.id = o.server_id WHERE s.revoked_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("can't read which servers are down: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, fmt.Errorf("can't read which servers are down: %w", err)
		}
		out[id] = fromMillis(at)
	}
	return out, rows.Err()
}

// RecordServerDown records e, a server going down, with the outage it opens, at
// down. It holds the server's row first, so a removal can't commit between
// finding the server active and recording it: ErrNotFound says it isn't active,
// and ErrConflict that it's recorded as down already. Either records nothing.
func (t *Tx) RecordServerDown(ctx context.Context, e Event, down time.Time) error {
	if err := t.holdActiveServer(ctx, e.Target); err != nil {
		return err
	}
	res, err := t.exec(ctx, `INSERT INTO server_outages (server_id, down_at) VALUES (?, ?) ON CONFLICT DO NOTHING`, e.Target, millis(down))
	if err != nil {
		return fmt.Errorf("can't record server %s as down: %w", e.Target, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("server %s is down already: %w", e.Target, ErrConflict)
	}
	return t.RecordEvent(ctx, e)
}

// RecordServerBack records e, a server coming back, and ends its outage, as
// RecordServerDown records one: ErrNotFound says it isn't active, and ErrConflict
// that it isn't recorded as down.
func (t *Tx) RecordServerBack(ctx context.Context, e Event) error {
	if err := t.holdActiveServer(ctx, e.Target); err != nil {
		return err
	}
	res, err := t.exec(ctx, `DELETE FROM server_outages WHERE server_id = ?`, e.Target)
	if err != nil {
		return fmt.Errorf("can't record server %s as back: %w", e.Target, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("server %s isn't down: %w", e.Target, ErrConflict)
	}
	return t.RecordEvent(ctx, e)
}

// holdActiveServer finds server active and, on Postgres, locks its row until the
// transaction ends, as a revocation updates it. SQLite has one writer at a time.
func (t *Tx) holdActiveServer(ctx context.Context, server string) error {
	query := `SELECT id FROM servers WHERE id = ? AND revoked_at IS NULL`
	if t.dialect.backend == Postgres {
		query += ` FOR UPDATE`
	}
	var id string
	err := t.queryRow(ctx, query, server).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("active server %s: %w", server, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("can't read server %s: %w", server, err)
	}
	return nil
}
