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
	VolumeID      string
	DatabaseID    string
	ServerID      string
	ServerName    string
	Slot          string
	DatabaseName  string
	Image         string
	VolumeCreated string
	Destroyed     bool
}

// HasExportIdentity reports whether an export can verify the original volume.
func (r DatabaseRetiredCopy) HasExportIdentity() bool {
	return r.VolumeCreated != "" && r.Image != ""
}

// KeepDatabaseRetiredCopy records a former primary's volume with its revision.
func (t *RevisionTx) KeepDatabaseRetiredCopy(ctx context.Context, retired DatabaseRetiredCopy) error {
	_, err := t.exec(ctx, `INSERT INTO database_retired_copies (volume_id, database_id, server_id, server_name, slot, database_name, image, volume_created)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (volume_id) DO NOTHING`,
		retired.VolumeID, retired.DatabaseID, retired.ServerID, retired.ServerName, retired.Slot, retired.DatabaseName, retired.Image, retired.VolumeCreated)
	return err
}

// DestroyDatabaseRetiredCopies records that the provider deleted the server's disks.
func (t *RevisionTx) DestroyDatabaseRetiredCopies(ctx context.Context, serverID string) error {
	_, err := t.exec(ctx, `UPDATE database_retired_copies SET destroyed = 1 WHERE server_id = ?`, serverID)
	return err
}

// DatabaseRetiredCopiesOnServer lists surviving old primary volumes on a server.
func (t *Tx) DatabaseRetiredCopiesOnServer(ctx context.Context, serverID string) ([]string, error) {
	rows, err := t.query(ctx, `SELECT volume_id FROM database_retired_copies WHERE server_id = ? AND destroyed = 0 ORDER BY volume_id`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var volumes []string
	for rows.Next() {
		var volumeID string
		if err := rows.Scan(&volumeID); err != nil {
			return nil, err
		}
		volumes = append(volumes, volumeID)
	}
	return volumes, rows.Err()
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
	var destroyed int
	err := t.queryRow(ctx, `SELECT volume_id, database_id, server_id, server_name, slot, database_name, image, volume_created, destroyed
		FROM database_retired_copies WHERE volume_id = ?`, volumeID).
		Scan(&retired.VolumeID, &retired.DatabaseID, &retired.ServerID, &retired.ServerName, &retired.Slot,
			&retired.DatabaseName, &retired.Image, &retired.VolumeCreated, &destroyed)
	retired.Destroyed = destroyed != 0
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return retired, err
}

// DatabaseRetiredVolume reads the volume ID associated with a promotion.
func (t *Tx) DatabaseRetiredVolume(ctx context.Context, databaseID, slot string) (string, error) {
	var volumeID string
	err := t.queryRow(ctx, `SELECT volume_id FROM database_retired_copies
		WHERE database_id = ? AND slot = ? AND destroyed = 0`, databaseID, slot).Scan(&volumeID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return volumeID, err
}

// DatabaseReplicaFenceKey names a placement's durable fence receipt.
func DatabaseReplicaFenceKey(databaseID, slot string) string {
	return "postgres.replica.fenced." + databaseID + "." + slot
}
