// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// CloudAsset is the durable receipt for a cloud operation. TokenID is the ID of
// the single-use join ticket, and never contains its secret.
type CloudAsset struct {
	ResourceID, ChangeID, Marker, Kind, Name, Location string
	ProviderID, ActionID                               int64
	TokenID, ServerID, IPv4, IPv6, State, Configured   string
	ExpiresAt                                          time.Time
	// Provider is where it is, "hetzner" unless it says otherwise (ADR 0146).
	Provider string
	// ProviderKey is the provider's ID for it, as text, for display and
	// operations. ProviderClaim is the same ID on the one receipt of this kind that
	// holds the claim to it, which no other receipt at the provider can hold.
	ProviderKey, ProviderClaim string
	// AttemptedAt is when a create was sent, zero before it was.
	AttemptedAt time.Time
	// FailedAt is when a delete at the provider last failed, zero if none did.
	FailedAt time.Time
	// Account is the provider account it was made under, which a new token
	// must reach while the receipt stays open (ADR 0146).
	Account string
	// PendingDelete are the servers a reviewed resolution deletes, by their IDs,
	// comma-separated, until the provider confirms each gone.
	PendingDelete string
	// Version is how many times the receipt was written: every write advances
	// it, whatever it sets (ADR 0146).
	Version int64
}

const cloudColumns = "resource_id, change_id, marker, kind, name, location, provider_id, action_id, token_id, server_id, ipv4, ipv6, state, configured, expires_at, provider, provider_key, provider_claim, attempted_at, failed_at, account, pending_delete, version"

func scanCloudAsset(row interface{ Scan(...any) error }) (CloudAsset, error) {
	var a CloudAsset
	var expires, attempted, failed int64
	err := row.Scan(&a.ResourceID, &a.ChangeID, &a.Marker, &a.Kind, &a.Name, &a.Location,
		&a.ProviderID, &a.ActionID, &a.TokenID, &a.ServerID, &a.IPv4, &a.IPv6, &a.State, &a.Configured, &expires,
		&a.Provider, &a.ProviderKey, &a.ProviderClaim, &attempted, &failed, &a.Account, &a.PendingDelete, &a.Version)
	if failed != 0 {
		a.FailedAt = time.UnixMilli(failed).UTC()
	}
	if expires != 0 {
		a.ExpiresAt = time.UnixMilli(expires).UTC()
	}
	if attempted != 0 {
		a.AttemptedAt = time.UnixMilli(attempted).UTC()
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
	var expires, attempted, failed int64
	if !a.FailedAt.IsZero() {
		failed = a.FailedAt.UnixMilli()
	}
	if !a.ExpiresAt.IsZero() {
		expires = a.ExpiresAt.UnixMilli()
	}
	if !a.AttemptedAt.IsZero() {
		attempted = a.AttemptedAt.UnixMilli()
	}
	provider := a.Provider
	if provider == "" {
		provider = "hetzner"
	}
	_, err := t.exec(ctx, `INSERT INTO cloud_assets (`+cloudColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT (resource_id) DO UPDATE SET
			change_id = excluded.change_id, marker = excluded.marker, kind = excluded.kind, name = excluded.name,
			location = excluded.location, provider_id = excluded.provider_id, action_id = excluded.action_id,
			token_id = excluded.token_id, server_id = excluded.server_id, ipv4 = excluded.ipv4, ipv6 = excluded.ipv6,
			state = excluded.state, configured = excluded.configured, expires_at = excluded.expires_at,
			provider = excluded.provider, provider_key = excluded.provider_key, provider_claim = excluded.provider_claim,
			attempted_at = excluded.attempted_at, failed_at = excluded.failed_at, account = excluded.account,
			pending_delete = excluded.pending_delete, version = cloud_assets.version + 1`,
		a.ResourceID, a.ChangeID, a.Marker, a.Kind, a.Name, a.Location, a.ProviderID, a.ActionID,
		a.TokenID, a.ServerID, a.IPv4, a.IPv6, a.State, a.Configured, expires,
		provider, a.ProviderKey, a.ProviderClaim, attempted, failed, a.Account, a.PendingDelete)
	if t.unique(err) {
		if a.Kind == "fleet.entry" {
			return fmt.Errorf("another receipt already claims %s at %s. Review both entries: %w", a.ProviderClaim, provider, ErrConflict)
		}
		return fmt.Errorf("another receipt already claims %s server %s, so this one can't, and the step stops here. Review the servers in Dockwell: %w", provider, a.ProviderClaim, ErrConflict)
	}
	return err
}

// PutCloudAssetIf records a receipt only while it's still at the version it
// was read at, and reports whether it did, so a search or a run that read it
// before another write can't write back an older state (ADR 0146).
func (t *Tx) PutCloudAssetIf(ctx context.Context, a CloudAsset) (bool, error) {
	current, err := t.CloudAsset(ctx, a.ResourceID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.Version != a.Version || current.ChangeID != a.ChangeID {
		return false, nil
	}
	return true, t.PutCloudAsset(ctx, a)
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

// EntryPublishes reports whether the entry still owns DNS, including while
// a holder change is in review and before removal restores direct records.
func (a CloudAsset) EntryPublishes() bool {
	return a.Kind == "fleet.entry" && !HistoricalEntry(a.State) && (a.State == "ready" || a.State == "switching" || a.State == "review" && a.ProviderClaim != "" && a.IPv4 != "")
}

// InterruptedCutover reports a reserved IP whose DNS switch timed out.
// A successful switch clears its deadline. A completed drain clears IPv4.
func (a CloudAsset) InterruptedCutover() bool {
	return a.Kind == "fleet.entry" && a.Provider == "digitalocean" && a.State == "review" && !a.ExpiresAt.IsZero() && a.IPv4 != ""
}

// HistoricalEntry is the single boundary between managed fleet entries and
// billing history, including Hetzner's deleted entries (ADR 0148).
func HistoricalEntry(state string) bool {
	return state == "closed" || state == "released" || state == "retired"
}

// ArchiveEntry frees the domain's resource ID in the same transaction as
// the final receipt write. Later incarnations may have the same write count,
// so keep advancing the version until the history key is unused.
func (t *Tx) ArchiveEntry(ctx context.Context, a CloudAsset) error {
	if a.Kind != "fleet.entry" || !HistoricalEntry(a.State) {
		return ErrConflict
	}
	if a.State != "retired" {
		a.ProviderClaim = ""
	}
	if ok, err := t.PutCloudAssetIf(ctx, a); err != nil {
		return err
	} else if !ok {
		return ErrConflict
	}
	for {
		a.Version++
		key := fmt.Sprintf("%s/%d", a.ResourceID, a.Version)
		if _, err := t.CloudAsset(ctx, key); errors.Is(err, ErrNotFound) {
			_, err = t.exec(ctx, "UPDATE cloud_assets SET resource_id = ?, version = ? WHERE resource_id = ?", key, a.Version, a.ResourceID)
			return err
		} else if err != nil {
			return err
		}
	}
}

// EntryRetired distinguishes receipts awaiting an account's confirmation
// from receipts whose provider work is finished.
func (a CloudAsset) EntryRetired() bool {
	return a.Kind == "fleet.entry" && HistoricalEntry(a.State) && a.State == "retired"
}

// EntryClosed reports whether the provider confirmed the address gone.
func (a CloudAsset) EntryClosed() bool {
	return a.Kind == "fleet.entry" && HistoricalEntry(a.State) && a.State == "closed"
}

// ServerClosed reports a resolved server receipt, which can reopen if a
// tagged server turns up after the resolution (ADR 0146).
func (a CloudAsset) ServerClosed() bool { return a.Kind == "cloud.server" && a.State == "closed" }

// ServerRetired reports a server receipt retired under a revoked token.
func (a CloudAsset) ServerRetired() bool { return a.Kind == "cloud.server" && a.State == "retired" }
