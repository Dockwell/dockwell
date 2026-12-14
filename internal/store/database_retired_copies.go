// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
)

// DatabaseRetiredCopy identifies a volume preserved by a promotion revision.
// It outlives the database and server that used it.
type DatabaseRetiredCopy struct {
	VolumeID   string
	DatabaseID string
	ServerID   string
	ServerName string
	Slot       string
}

// KeepDatabaseRetiredCopy records a former primary's volume with its revision.
func (t *RevisionTx) KeepDatabaseRetiredCopy(ctx context.Context, retired DatabaseRetiredCopy) error {
	_, err := t.exec(ctx, `INSERT INTO database_retired_copies (volume_id, database_id, server_id, server_name, slot)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (volume_id) DO NOTHING`,
		retired.VolumeID, retired.DatabaseID, retired.ServerID, retired.ServerName, retired.Slot)
	return err
}

// ForgetDatabaseRetiredCopy leaves a newly created replacement free to use
// the retired volume's resource name.
func (t *RevisionTx) ForgetDatabaseRetiredCopy(ctx context.Context, volumeID string) error {
	_, err := t.exec(ctx, `DELETE FROM database_retired_copies WHERE volume_id = ?`, volumeID)
	return err
}

// DatabaseRetiredCopy reads a volume's former primary, or ErrNotFound.
func (t *Tx) DatabaseRetiredCopy(ctx context.Context, volumeID string) (DatabaseRetiredCopy, error) {
	var retired DatabaseRetiredCopy
	err := t.queryRow(ctx, `SELECT volume_id, database_id, server_id, server_name, slot
		FROM database_retired_copies WHERE volume_id = ?`, volumeID).
		Scan(&retired.VolumeID, &retired.DatabaseID, &retired.ServerID, &retired.ServerName, &retired.Slot)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return retired, err
}

// DatabaseRetiredVolume reads the volume ID associated with a promotion.
func (t *Tx) DatabaseRetiredVolume(ctx context.Context, databaseID, slot string) (string, error) {
	var volumeID string
	err := t.queryRow(ctx, `SELECT volume_id FROM database_retired_copies
		WHERE database_id = ? AND slot = ?`, databaseID, slot).Scan(&volumeID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return volumeID, err
}

// DatabaseReplicaFenceKey names a placement's durable fence receipt.
func DatabaseReplicaFenceKey(databaseID, slot string) string {
	return "postgres.replica.fenced." + databaseID + "." + slot
}
