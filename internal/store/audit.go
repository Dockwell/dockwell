// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// AuditFilter narrows the audit log as a person reads it. Each part that is
// set must hold. See docs/adr/0047-the-audit-log-for-a-person.md.
type AuditFilter struct {
	IncludeOwnerEvents bool
	// Since keeps what happened at or after it. Zero keeps everything.
	Since time.Time
	// ActorPrefixes keeps what actors whose names start with one of these
	// did, as TimelineFilter's do: "user:", or a whole name such as
	// "dockwell".
	ActorPrefixes []string
	// Surface keeps what came from one place, such as SurfacePanel.
	Surface string
	// Query keeps the events it is in, whatever its case: in the action, the
	// actor and what the event acted on, by ID or by the name of the person,
	// token or server, and in the event's words for people. Each event is
	// matched with LIKE across several columns, so callers keep it short, as
	// MaxAuditQuery says. On SQLite, whose lower() folds only ASCII, "Ä"
	// matches "Ä" but not "ä"; Postgres folds every letter.
	Query string
}

// MaxAuditQuery is the most characters AuditFilter.Query holds.
const MaxAuditQuery = 200

// RecordFileAccessUndo keeps the binary Undo entries beside their audit event.
func (t *Tx) RecordFileAccessUndo(ctx context.Context, eventID string, data []byte) error {
	if _, err := t.exec(ctx, `INSERT INTO file_access_undo (event_id, data) VALUES (?, ?)`, eventID, data); err != nil {
		return fmt.Errorf("can't record undo for a file permission change: %w", err)
	}
	return nil
}

// FileAccessUndo reads the binary Undo entries for a single audit event.
func (t *Tx) FileAccessUndo(ctx context.Context, eventID string) ([]byte, error) {
	var data []byte
	if err := t.queryRow(ctx, `SELECT data FROM file_access_undo WHERE event_id = ?`, eventID).Scan(&data); err != nil {
		return nil, fmt.Errorf("can't read undo for a file permission change: %w", err)
	}
	return data, nil
}

// AuditEvents returns a page of the audit log, newest first: at most limit
// events from before cursor, or from the newest with a zero cursor.
func (t *Tx) AuditEvents(ctx context.Context, f AuditFilter, before TimelineCursor, limit int) ([]Event, error) {
	var w []string
	var args []any
	if !f.IncludeOwnerEvents {
		w = append(w, "NOT EXISTS (SELECT 1 FROM drain_owner_events WHERE event_id=audit_events.id)")
	}
	if !f.Since.IsZero() {
		w = append(w, "at >= ?")
		args = append(args, millis(f.Since))
	}
	if len(f.ActorPrefixes) > 0 {
		var alts []string
		for _, p := range f.ActorPrefixes {
			if strings.HasSuffix(p, ":") {
				alts = append(alts, "actor LIKE ?")
				args = append(args, p+"%")
			} else {
				alts = append(alts, "actor = ?")
				args = append(args, p)
			}
		}
		w = append(w, "("+strings.Join(alts, " OR ")+")")
	}
	if f.Surface != "" {
		w = append(w, "surface = ?")
		args = append(args, f.Surface)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + escapeLike(strings.ToLower(q)) + "%"
		// A name is the person's, token's or server's as it is now.
		const named = `SELECT 'user:' || id FROM users WHERE lower(name) LIKE ? ESCAPE '\'
			UNION ALL SELECT 'token:' || id FROM api_tokens WHERE lower(name) LIKE ? ESCAPE '\'
			UNION ALL SELECT 'server:' || id FROM servers WHERE lower(name) LIKE ? ESCAPE '\'`
		const targets = `SELECT id FROM users WHERE lower(name) LIKE ? ESCAPE '\'
			UNION ALL SELECT id FROM api_tokens WHERE lower(name) LIKE ? ESCAPE '\'
			UNION ALL SELECT id FROM servers WHERE lower(name) LIKE ? ESCAPE '\'`
		w = append(w, `(lower(action) LIKE ? ESCAPE '\' OR lower(actor) LIKE ? ESCAPE '\' OR lower(target) LIKE ? ESCAPE '\'
			OR lower(subject) LIKE ? ESCAPE '\' OR lower(detail) LIKE ? ESCAPE '\'
			OR actor IN (`+named+`) OR target IN (`+targets+`))`)
		for range 11 {
			args = append(args, like)
		}
	}
	if before.ID != "" {
		w = append(w, "(at < ? OR (at = ? AND id < ?))")
		args = append(args, millis(before.At), millis(before.At), before.ID)
	}
	query := `SELECT ` + eventColumns + ` FROM audit_events`
	if len(w) > 0 {
		query += ` WHERE ` + strings.Join(w, " AND ")
	}
	query += ` ORDER BY at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := t.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read the audit log: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read the audit log: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// escapeLike makes s match itself in a LIKE pattern with ESCAPE '\'.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
