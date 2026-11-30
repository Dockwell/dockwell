// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// CloudAsset is the durable receipt for a cloud operation. TokenID is the ID of
// the single-use join ticket, and never contains its secret.
type CloudAsset struct {
	ResourceID, ChangeID, Marker, Kind, Name, Location string
	ProviderID, ActionID                               int64
	TokenID, ServerID, IPv4, IPv6, State, Configured   string
	ExpiresAt                                          time.Time
}

const cloudColumns = "resource_id, change_id, marker, kind, name, location, provider_id, action_id, token_id, server_id, ipv4, ipv6, state, configured, expires_at"

func scanCloudAsset(row interface{ Scan(...any) error }) (CloudAsset, error) {
	var a CloudAsset
	var expires int64
	err := row.Scan(&a.ResourceID, &a.ChangeID, &a.Marker, &a.Kind, &a.Name, &a.Location,
		&a.ProviderID, &a.ActionID, &a.TokenID, &a.ServerID, &a.IPv4, &a.IPv6, &a.State, &a.Configured, &expires)
	if expires != 0 {
		a.ExpiresAt = time.UnixMilli(expires).UTC()
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return a, err
}

// CloudAsset reads the receipt for one resource.
func (t *Tx) CloudAsset(ctx context.Context, resourceID string) (CloudAsset, error) {
	return scanCloudAsset(t.queryRow(ctx, "SELECT "+cloudColumns+" FROM cloud_assets WHERE resource_id = ?", resourceID))
}

// CloudJoinAddresses returns the provider-owned addresses for a cloud ticket.
func (t *Tx) CloudJoinAddresses(ctx context.Context, tokenID string) (ipv4, ipv6 string, err error) {
	err = t.queryRow(ctx, "SELECT ipv4, ipv6 FROM cloud_assets WHERE token_id = ?", tokenID).Scan(&ipv4, &ipv6)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return ipv4, ipv6, err
}

// CloudAssets lists provider receipts of the given kind.
func (t *Tx) CloudAssets(ctx context.Context, kind string) ([]CloudAsset, error) {
	rows, err := t.query(ctx, "SELECT "+cloudColumns+" FROM cloud_assets WHERE kind = ? ORDER BY name", kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CloudAsset
	for rows.Next() {
		a, err := scanCloudAsset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PutCloudAsset records the latest provider operation state.
func (t *Tx) PutCloudAsset(ctx context.Context, a CloudAsset) error {
	var expires int64
	if !a.ExpiresAt.IsZero() {
		expires = a.ExpiresAt.UnixMilli()
	}
	_, err := t.exec(ctx, `INSERT INTO cloud_assets (`+cloudColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (resource_id) DO UPDATE SET
			change_id = excluded.change_id, marker = excluded.marker, kind = excluded.kind, name = excluded.name,
			location = excluded.location, provider_id = excluded.provider_id, action_id = excluded.action_id,
			token_id = excluded.token_id, server_id = excluded.server_id, ipv4 = excluded.ipv4, ipv6 = excluded.ipv6,
			state = excluded.state, configured = excluded.configured, expires_at = excluded.expires_at`,
		a.ResourceID, a.ChangeID, a.Marker, a.Kind, a.Name, a.Location, a.ProviderID, a.ActionID,
		a.TokenID, a.ServerID, a.IPv4, a.IPv6, a.State, a.Configured, expires)
	return err
}

// DeleteCloudAsset removes a receipt after the provider asset is gone.
func (t *Tx) DeleteCloudAsset(ctx context.Context, resourceID string) error {
	_, err := t.exec(ctx, "DELETE FROM cloud_assets WHERE resource_id = ?", resourceID)
	return err
}

// SettingServerRemoval records the latest committed removal for a server.
func SettingServerRemoval(server string) string { return "server.removal." + server }

// ServerRemovalPending reports whether the server is being removed.
func (t *Tx) ServerRemovalPending(ctx context.Context, server string) (bool, error) {
	key, err := t.GetSetting(ctx, SettingServerRemoval(server))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	change, err := t.GetChange(ctx, string(key))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return change.State == ChangeApplying, err
}
