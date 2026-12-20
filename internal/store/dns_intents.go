// SPDX-License-Identifier: AGPL-3.0-only

package store

import "context"

// DNSWriteIntent identifies a reviewed change and its exact provider request.
// A new change for the same request supersedes an interrupted attempt.
type DNSWriteIntent struct {
	RouteID, ChangeID, Operation, IdentityJSON string
}

// PutDNSWriteIntent records a planned operation before contacting the provider.
func (t *Tx) PutDNSWriteIntent(ctx context.Context, w DNSWriteIntent) error {
	_, err := t.exec(ctx, `INSERT INTO dns_write_intents(route_id, operation, identity_json, change_id)
        VALUES (?, ?, ?, ?) ON CONFLICT(route_id, operation, identity_json)
        DO UPDATE SET change_id = excluded.change_id`, w.RouteID, w.Operation, w.IdentityJSON, w.ChangeID)
	return err
}

// HasDNSWriteIntent reports whether this change started the same operation.
func (t *Tx) HasDNSWriteIntent(ctx context.Context, w DNSWriteIntent) (bool, error) {
	var found bool
	err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM dns_write_intents
        WHERE route_id = ? AND operation = ? AND identity_json = ? AND change_id = ?)`,
		w.RouteID, w.Operation, w.IdentityJSON, w.ChangeID).Scan(&found)
	return found, err
}

// DeleteDNSWriteIntent retires only this attempt, leaving a newer change intact.
func (t *Tx) DeleteDNSWriteIntent(ctx context.Context, w DNSWriteIntent) error {
	_, err := t.exec(ctx, `DELETE FROM dns_write_intents
        WHERE route_id = ? AND operation = ? AND identity_json = ? AND change_id = ?`,
		w.RouteID, w.Operation, w.IdentityJSON, w.ChangeID)
	return err
}
