// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// ControlSnapshot identifies the captured installation, schema, and backup settings.
type ControlSnapshot struct {
	Schema  int
	Install string
	Backup  ControlBackup
}

// SnapshotControl fills an empty private file with a consistent SQLite copy, for
// a backup. It leaves out which servers are down now: a backup restored later would
// read an outage that ended since as one still going, and the recorder finds a
// server that's still down again. The audit log keeps each server.down (ADR 0130).
func (db *DB) SnapshotControl(ctx context.Context, path string) (ControlSnapshot, error) {
	return db.snapshotControl(ctx, path, false)
}

// SnapshotControlForMove is SnapshotControl for a move to another machine, which
// opens the copy at once: it keeps which servers are down, so the control plane
// there ends their outages rather than recording each again (ADR 0126, ADR 0130).
func (db *DB) SnapshotControlForMove(ctx context.Context, path string) (ControlSnapshot, error) {
	return db.snapshotControl(ctx, path, true)
}

func (db *DB) snapshotControl(ctx context.Context, path string, keepOutages bool) (ControlSnapshot, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // private backup staging directory
	if err != nil {
		return ControlSnapshot{}, err
	}
	if err := f.Close(); err != nil {
		return ControlSnapshot{}, err
	}
	if db.Backend() == Postgres {
		if err := db.copyControlToSQLite(ctx, path, keepOutages); err != nil {
			return ControlSnapshot{}, err
		}
	} else {
		if _, err := db.read.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
			return ControlSnapshot{}, fmt.Errorf("copy the SQLite store: %w", err)
		}
		copyDB, err := openControlSnapshot(path, false)
		if err != nil {
			return ControlSnapshot{}, err
		}
		defer copyDB.Close()
		live := ""
		if !keepOutages {
			live = "DELETE FROM server_outages;"
		}
		if _, err := copyDB.ExecContext(ctx, `PRAGMA secure_delete = ON;
			DELETE FROM dns_rrset_leases; DELETE FROM history_chunks; DELETE FROM history_series; DELETE FROM server_history;
			DELETE FROM database_failover_evidence; `+live+` VACUUM`); err != nil {
			return ControlSnapshot{}, fmt.Errorf("remove history from the snapshot: %w", err)
		}
	}
	return VerifyControlSnapshot(ctx, path)
}

func openControlSnapshot(path string, readOnly bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	if readOnly {
		u.RawQuery = "mode=ro"
	}
	db, err := sql.Open("sqlite", u.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

// VerifyControlSnapshot checks a snapshot without opening or migrating it as a live store.
func VerifyControlSnapshot(ctx context.Context, path string) (ControlSnapshot, error) {
	db, err := openControlSnapshot(path, true)
	if err != nil {
		return ControlSnapshot{}, err
	}
	defer db.Close()
	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return ControlSnapshot{}, err
	}
	if check != "ok" {
		return ControlSnapshot{}, fmt.Errorf("snapshot failed the SQLite integrity check: %s", check)
	}
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return ControlSnapshot{}, err
	}
	if rows.Next() {
		_ = rows.Close()
		return ControlSnapshot{}, errors.New("snapshot failed the SQLite foreign key check")
	}
	if err := rows.Err(); err != nil {
		return ControlSnapshot{}, err
	}
	var s ControlSnapshot
	if err := db.QueryRowContext(ctx, `SELECT MAX(version),
		COALESCE((SELECT CAST(value AS TEXT) FROM settings WHERE key = 'install.id'), '') FROM schema_migrations`).Scan(&s.Schema, &s.Install); err != nil {
		return s, err
	}
	s.Backup, err = scanControlBackup(db.QueryRowContext(ctx, "SELECT "+controlBackupColumns+" FROM control_backup WHERE singleton = 1"))
	return s, err
}

// ClearPendingCIStatusesInSnapshot marks any pending CI deploy status outbox
// rows in an extracted snapshot as superseded so a restored control plane does
// not replay historical statuses to GitHub or GitLab.
func ClearPendingCIStatusesInSnapshot(ctx context.Context, path string) error {
	db, err := openControlSnapshot(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	var exists int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'ci_status_outbox'`).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking ci_status_outbox in snapshot: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE ci_status_outbox SET delivery_state = ? WHERE delivery_state = ?`,
		CIStatusDeliverySuperseded, CIStatusDeliveryPending); err != nil {
		return fmt.Errorf("clearing pending CI statuses in snapshot: %w", err)
	}
	return nil
}

// HoldGitHookRegistrationsInSnapshot prevents a recovered backup from changing
// GitLab or accepting a staged rotation until a person reviews provider work.
func HoldGitHookRegistrationsInSnapshot(ctx context.Context, path string) error {
	db, err := openControlSnapshot(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	var exists int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'git_hook_registrations'`).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE git_hook_registrations SET held = 1, overlap_until = 0`)
	return err
}

func (db *DB) copyControlToSQLite(ctx context.Context, path string, keepOutages bool) error {
	dst, err := openControlSnapshot(path, false)
	if err != nil {
		return err
	}
	defer dst.Close()
	return db.View(ctx, func(src *Tx) error {
		var version int
		if err := src.queryRow(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil {
			return err
		}
		all, err := loadMigrations()
		if err != nil {
			return err
		}
		if version < 58 || version > len(all) {
			return fmt.Errorf("can't snapshot store schema %d", version)
		}
		tx, err := dst.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)"); err != nil {
			return err
		}
		for _, m := range all[:version] {
			if _, err := tx.ExecContext(ctx, m.sql(sqliteDialect)); err != nil {
				return fmt.Errorf("build snapshot schema at %s: %w", m.name, err)
			}
		}
		// Foreign keys stay off while copying: revisions and resources refer
		// to one another. VerifyControlSnapshot checks every key afterwards.
		rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
			ORDER BY (name = 'control_backup'), name`)
		if err != nil {
			return err
		}
		var tables []string
		for rows.Next() {
			var table string
			if err := rows.Scan(&table); err != nil {
				_ = rows.Close()
				return err
			}
			tables = append(tables, table)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, table := range tables {
			switch table {
			case "dns_rrset_leases", "history_chunks", "history_series", "server_history", "database_failover_evidence":
				continue
			case "server_outages":
				if !keepOutages {
					continue
				}
			case "control_backup", "drain_sender", "drain_streams":
				// Replace rows seeded by migrations with the source's live state.
				if _, err := tx.ExecContext(ctx, "DELETE FROM "+identifier(table)); err != nil { //nolint:gosec // quoted name from the three fixed cases above
					return err
				}
			}
			if err := copyControlTable(ctx, src, tx, table); err != nil {
				return fmt.Errorf("copy snapshot table %s: %w", table, err)
			}
		}
		return tx.Commit()
	})
}

func identifier(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func copyControlTable(ctx context.Context, src *Tx, dst *sql.Tx, table string) error {
	// Read the SQLite schema's columns so the copy never depends on the order
	// Postgres and SQLite chose while migrating a table.
	rows, err := dst.QueryContext(ctx, "SELECT * FROM "+identifier(table)+" LIMIT 0") //nolint:gosec // quoted name from the snapshot schema
	if err != nil {
		return err
	}
	columns, err := rows.Columns()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for i := range columns {
		columns[i] = identifier(columns[i])
	}
	names := strings.Join(columns, ", ")
	rows, err = src.query(ctx, "SELECT "+names+" FROM "+identifier(table))
	if err != nil {
		return err
	}
	defer rows.Close()
	write, err := dst.PrepareContext(ctx, "INSERT INTO "+identifier(table)+" ("+names+") VALUES (?"+strings.Repeat(", ?", len(columns)-1)+")") //nolint:gosec // only quoted schema identifiers are joined
	if err != nil {
		return err
	}
	defer write.Close()
	values, into := make([]any, len(columns)), make([]any, len(columns))
	for i := range values {
		into[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return err
		}
		if _, err := write.ExecContext(ctx, values...); err != nil {
			return err
		}
	}
	return rows.Err()
}
