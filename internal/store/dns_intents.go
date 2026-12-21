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

// EntryDNSIntents lists interrupted entry writes, including an earlier
// change that may have created a record without receiving a response.
func (t *Tx) EntryDNSIntents(ctx context.Context, routeID string) ([]DNSWriteIntent, error) {
	rows, err := t.query(ctx, "SELECT change_id, identity_json FROM dns_write_intents WHERE route_id = ? AND operation = 'entry'", routeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var intents []DNSWriteIntent
	for rows.Next() {
		w := DNSWriteIntent{RouteID: routeID, Operation: "entry"}
		if err := rows.Scan(&w.ChangeID, &w.IdentityJSON); err != nil {
			return nil, err
		}
		intents = append(intents, w)
	}
	return intents, rows.Err()
}

// RouteDNSIntents counts the writes of a route's records that a change began and
// no answer has settled yet, of any operation: the fleet guard reads each as a
// record whose state it can't tell (ADR 0147).
func (t *Tx) RouteDNSIntents(ctx context.Context, routeID string) (int, error) {
	var n int
	err := t.queryRow(ctx, "SELECT COUNT(*) FROM dns_write_intents WHERE route_id = ?", routeID).Scan(&n)
	return n, err
}
