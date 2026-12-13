// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// DatabaseFailoverState records the never-reused generation high-water mark and
// the last automatic failover outcome for one database (ADR 0137). The active
// fencing generation authority lives in the committed database.replica revision;
// this table guarantees generations never go backwards and records outcomes.
type DatabaseFailoverState struct {
	DatabaseID     string
	Generation     uint64
	LastFailoverAt time.Time
	LastChangeID   string
	LastFromServer string
	LastFromName   string
	LastToServer   string
	LastToName     string
	// Negative values mean unknown.
	LastLagSeconds         int64
	LastLagBytes           int64
	LastLossBoundSeconds   *int64
	LastSyncMode           bool
	LastOutcome            string
	LastReason             string
	CancelledOutageAt      time.Time
	CancelledPrimaryServer string
	UpdatedAt              time.Time
}

const failoverStateColumns = `database_id, generation, last_failover_at, last_change_id, last_from_server, last_from_name, last_to_server, last_to_name, last_lag_seconds, last_lag_bytes, last_loss_bound_seconds, last_sync_mode, last_outcome, last_reason, cancelled_outage_at, cancelled_primary_server, updated_at`

func scanFailoverState(scan func(...any) error) (DatabaseFailoverState, error) {
	var s DatabaseFailoverState
	var gen, failoverAt, syncMode, cancelledAt, updatedAt int64
	if err := scan(
		&s.DatabaseID, &gen, &failoverAt, &s.LastChangeID,
		&s.LastFromServer, &s.LastFromName, &s.LastToServer, &s.LastToName,
		&s.LastLagSeconds, &s.LastLagBytes, &s.LastLossBoundSeconds, &syncMode,
		&s.LastOutcome, &s.LastReason, &cancelledAt, &s.CancelledPrimaryServer, &updatedAt,
	); err != nil {
		return DatabaseFailoverState{}, err
	}
	if gen > 0 {
		s.Generation = uint64(gen)
	}
	if failoverAt > 0 {
		s.LastFailoverAt = fromMillis(failoverAt)
	}
	s.LastSyncMode = syncMode != 0
	if cancelledAt > 0 {
		s.CancelledOutageAt = fromMillis(cancelledAt)
	}
	if updatedAt > 0 {
		s.UpdatedAt = fromMillis(updatedAt)
	}
	return s, nil
}

// GetDatabaseFailoverState returns the persisted failover state for databaseID,
// or ErrNotFound if none has been recorded yet.
func (t *Tx) GetDatabaseFailoverState(ctx context.Context, databaseID string) (DatabaseFailoverState, error) {
	row := t.queryRow(ctx, `SELECT `+failoverStateColumns+` FROM database_failover_state WHERE database_id = ?`, databaseID)
	s, err := scanFailoverState(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return DatabaseFailoverState{}, fmt.Errorf("database failover state %s: %w", databaseID, ErrNotFound)
	}
	if err != nil {
		return DatabaseFailoverState{}, fmt.Errorf("can't read database failover state %s: %w", databaseID, err)
	}
	return s, nil
}

// ListDatabaseFailoverStates returns every recorded database failover state row.
func (t *Tx) ListDatabaseFailoverStates(ctx context.Context) ([]DatabaseFailoverState, error) {
	rows, err := t.query(ctx, `SELECT `+failoverStateColumns+` FROM database_failover_state ORDER BY database_id`)
	if err != nil {
		return nil, fmt.Errorf("can't list database failover states: %w", err)
	}
	defer rows.Close()
	var out []DatabaseFailoverState
	for rows.Next() {
		s, err := scanFailoverState(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("can't read database failover state: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AdoptDatabaseFailoverGeneration raises the stored generation high-water mark
// for databaseID to at least seen without ever moving it backwards (ADR 0137 M1).
func (t *Tx) AdoptDatabaseFailoverGeneration(ctx context.Context, databaseID string, seen uint64, now time.Time) (uint64, error) {
	if databaseID == "" {
		return 0, errors.New("database_id is required")
	}
	if seen == 0 {
		cur, err := t.GetDatabaseFailoverState(ctx, databaseID)
		if errors.Is(err, ErrNotFound) {
			return 0, nil
		}
		return cur.Generation, err
	}
	//nolint:gosec // generation counters fit in signed 64-bit SQL INTEGER.
	seenInt := int64(seen)
	_, err := t.exec(ctx, `INSERT INTO database_failover_state (database_id, generation, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT (database_id) DO UPDATE SET
			generation = CASE WHEN excluded.generation > database_failover_state.generation THEN excluded.generation ELSE database_failover_state.generation END,
			updated_at = CASE WHEN excluded.generation > database_failover_state.generation THEN excluded.updated_at ELSE database_failover_state.updated_at END`,
		databaseID, seenInt, millis(now))
	if err != nil {
		return 0, fmt.Errorf("can't adopt database failover generation for %s: %w", databaseID, err)
	}
	cur, err := t.GetDatabaseFailoverState(ctx, databaseID)
	if err != nil {
		return 0, err
	}
	return cur.Generation, nil
}

// SetDatabaseFailoverCancelled records that an operator cancelled automatic
// failover for the current outage on primaryServer so the cancellation survives
// a control-plane restart (ADR 0137).
func (t *Tx) SetDatabaseFailoverCancelled(ctx context.Context, databaseID, primaryServer string, at time.Time) error {
	if databaseID == "" {
		return errors.New("database_id is required")
	}
	ts := millis(at)
	_, err := t.exec(ctx, `INSERT INTO database_failover_state (database_id, cancelled_outage_at, cancelled_primary_server, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (database_id) DO UPDATE SET
			cancelled_outage_at = excluded.cancelled_outage_at,
			cancelled_primary_server = excluded.cancelled_primary_server,
			updated_at = excluded.updated_at`,
		databaseID, ts, primaryServer, ts)
	if err != nil {
		return fmt.Errorf("can't record failover cancellation for %s: %w", databaseID, err)
	}
	return nil
}

// ClearDatabaseFailoverCancelled clears any persisted outage cancellation for
// databaseID once the primary returns or failover state resets.
func (t *Tx) ClearDatabaseFailoverCancelled(ctx context.Context, databaseID string, now time.Time) error {
	if databaseID == "" {
		return errors.New("database_id is required")
	}
	_, err := t.exec(ctx, `UPDATE database_failover_state
		SET cancelled_outage_at = 0, cancelled_primary_server = '', updated_at = ?
		WHERE database_id = ? AND (cancelled_outage_at <> 0 OR cancelled_primary_server <> '')`,
		millis(now), databaseID)
	if err != nil {
		return fmt.Errorf("can't clear failover cancellation for %s: %w", databaseID, err)
	}
	return nil
}

// SaveDatabaseFailoverOutcome persists the last automatic failover outcome for
// state.DatabaseID without ever lowering its generation high-water mark.
func (t *Tx) SaveDatabaseFailoverOutcome(ctx context.Context, s DatabaseFailoverState) error {
	if s.DatabaseID == "" {
		return errors.New("database_id is required")
	}
	var failoverAt, cancelledAt, updatedAt, syncMode int64
	if !s.LastFailoverAt.IsZero() {
		failoverAt = millis(s.LastFailoverAt)
	}
	if !s.CancelledOutageAt.IsZero() {
		cancelledAt = millis(s.CancelledOutageAt)
	}
	if !s.UpdatedAt.IsZero() {
		updatedAt = millis(s.UpdatedAt)
	}
	if s.LastSyncMode {
		syncMode = 1
	}
	//nolint:gosec // generation counters fit in signed 64-bit SQL INTEGER.
	genInt := int64(s.Generation)
	_, err := t.exec(ctx, `INSERT INTO database_failover_state (`+failoverStateColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (database_id) DO UPDATE SET
			generation = CASE WHEN excluded.generation > database_failover_state.generation THEN excluded.generation ELSE database_failover_state.generation END,
			last_failover_at = CASE WHEN excluded.last_failover_at > 0 THEN excluded.last_failover_at ELSE database_failover_state.last_failover_at END,
			last_change_id = CASE WHEN excluded.last_change_id <> '' THEN excluded.last_change_id ELSE database_failover_state.last_change_id END,
			last_from_server = CASE WHEN excluded.last_from_server <> '' THEN excluded.last_from_server ELSE database_failover_state.last_from_server END,
			last_from_name = CASE WHEN excluded.last_from_name <> '' THEN excluded.last_from_name ELSE database_failover_state.last_from_name END,
			last_to_server = CASE WHEN excluded.last_to_server <> '' THEN excluded.last_to_server ELSE database_failover_state.last_to_server END,
			last_to_name = CASE WHEN excluded.last_to_name <> '' THEN excluded.last_to_name ELSE database_failover_state.last_to_name END,
			last_lag_seconds = excluded.last_lag_seconds,
			last_lag_bytes = excluded.last_lag_bytes,
			last_loss_bound_seconds = excluded.last_loss_bound_seconds,
			last_sync_mode = excluded.last_sync_mode,
			last_outcome = excluded.last_outcome,
			last_reason = excluded.last_reason,
			cancelled_outage_at = CASE WHEN excluded.last_outcome = 'promoted' THEN 0 ELSE database_failover_state.cancelled_outage_at END,
			cancelled_primary_server = CASE WHEN excluded.last_outcome = 'promoted' THEN '' ELSE database_failover_state.cancelled_primary_server END,
			updated_at = excluded.updated_at`,
		s.DatabaseID, genInt, failoverAt, s.LastChangeID,
		s.LastFromServer, s.LastFromName, s.LastToServer, s.LastToName,
		s.LastLagSeconds, s.LastLagBytes, s.LastLossBoundSeconds, syncMode,
		s.LastOutcome, s.LastReason, cancelledAt, s.CancelledPrimaryServer, updatedAt)
	if err != nil {
		return fmt.Errorf("can't save database failover outcome for %s: %w", s.DatabaseID, err)
	}
	return nil
}

// RecentServerFailover reports whether serverID participated in a recorded
// automatic failover at or after since.
func (t *Tx) RecentServerFailover(ctx context.Context, serverID string, since time.Time) (DatabaseFailoverState, bool, error) {
	if serverID == "" {
		return DatabaseFailoverState{}, false, nil
	}
	row := t.queryRow(ctx, `SELECT `+failoverStateColumns+` FROM database_failover_state
		WHERE last_failover_at >= ? AND (last_from_server = ? OR last_to_server = ?)
		ORDER BY last_failover_at DESC LIMIT 1`,
		millis(since), serverID, serverID)
	s, err := scanFailoverState(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return DatabaseFailoverState{}, false, nil
	}
	if err != nil {
		return DatabaseFailoverState{}, false, fmt.Errorf("can't read recent failover for server %s: %w", serverID, err)
	}
	return s, true, nil
}

// RecentServerDown reports whether serverID recorded a server.down outage event
// at or after since (ADR 0137 24-hour recent-outage plan warning).
func (t *Tx) RecentServerDown(ctx context.Context, serverID string, since time.Time) (bool, error) {
	if serverID == "" {
		return false, nil
	}
	var one int
	err := t.queryRow(ctx, `SELECT 1 FROM audit_events WHERE action = 'server.down' AND target = ? AND at >= ? LIMIT 1`,
		serverID, millis(since)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("can't read recent outage for server %s: %w", serverID, err)
	}
	return true, nil
}

// DatabaseFailoverEvidence reads the coordinator's boot-scoped evidence, if any.
func (t *Tx) DatabaseFailoverEvidence(ctx context.Context, databaseID string) (string, error) {
	var evidence string
	err := t.queryRow(ctx, "SELECT evidence FROM database_failover_evidence WHERE database_id = ?", databaseID).Scan(&evidence)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return evidence, err
}

// SaveDatabaseFailoverEvidence checkpoints boot-scoped primary replication
// evidence. The caller verifies the armed revisions in this transaction.
func (t *Tx) SaveDatabaseFailoverEvidence(ctx context.Context, databaseID, evidence string) error {
	if evidence == "" {
		return t.DeleteDatabaseFailoverEvidence(ctx, databaseID)
	}
	result, err := t.exec(ctx, `INSERT INTO database_failover_evidence (database_id, evidence) VALUES (?, ?)
		ON CONFLICT (database_id) DO UPDATE SET evidence = excluded.evidence
		WHERE database_failover_evidence.evidence <> excluded.evidence`, databaseID, evidence)
	if err != nil {
		return err
	}
	return t.durableFailoverEvidenceCommit(ctx, result)
}

// DeleteDatabaseFailoverEvidence removes obsolete primary evidence.
func (t *Tx) DeleteDatabaseFailoverEvidence(ctx context.Context, databaseID string) error {
	result, err := t.exec(ctx, "DELETE FROM database_failover_evidence WHERE database_id = ?", databaseID)
	if err != nil {
		return err
	}
	return t.durableFailoverEvidenceCommit(ctx, result)
}

func (t *Tx) durableFailoverEvidenceCommit(ctx context.Context, result sql.Result) error {
	if t.dialect.backend != Postgres {
		// SQLite WAL with synchronous=NORMAL survives a process crash. A
		// kernel crash or power loss changes the boot used to trust evidence.
		return nil
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	// The setting is checked at COMMIT, so a no-op write needs no override.
	_, err = t.exec(ctx, "SET LOCAL synchronous_commit = on")
	return err
}
