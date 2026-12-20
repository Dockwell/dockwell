// SPDX-License-Identifier: AGPL-3.0-only

package store

import "context"

// ReleasedDNSRecord describes an address the operator manages, independent of
// the managed receipts the fleet keeper can change.
type ReleasedDNSRecord struct {
	Provider, ZoneID, Name, Type, Address, ServerID string
	RecordID, Comment                               string
	Proxied, TakenOn                                bool
	OriginalTTL                                     int
}

// PutReleasedDNSRecord remembers an address handed to the operator.
func (t *Tx) PutReleasedDNSRecord(ctx context.Context, routeID string, r ReleasedDNSRecord) error {
	_, err := t.exec(ctx, `INSERT INTO dns_released_records (route_id, provider, zone_id, name, type, address, proxied, server_id, original_ttl, record_id, comment, taken_on)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (route_id, provider, zone_id, name, type, address) DO UPDATE SET proxied = excluded.proxied,
		server_id = excluded.server_id, original_ttl = excluded.original_ttl, record_id = excluded.record_id, comment = excluded.comment, taken_on = excluded.taken_on`,
		routeID, r.Provider, r.ZoneID, r.Name, r.Type, r.Address, boolInt(r.Proxied), r.ServerID, r.OriginalTTL, r.RecordID, r.Comment, boolInt(r.TakenOn))
	return err
}

// ReleasedDNSRecordsOf lists the addresses a route has handed to the operator.
func (t *Tx) ReleasedDNSRecordsOf(ctx context.Context, routeID string) ([]ReleasedDNSRecord, error) {
	rows, err := t.query(ctx, `SELECT provider, zone_id, name, type, address, proxied, server_id, original_ttl, record_id, comment, taken_on
		FROM dns_released_records WHERE route_id = ? ORDER BY provider, zone_id, name, type, address`, routeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReleasedDNSRecord
	for rows.Next() {
		var r ReleasedDNSRecord
		var proxied, takenOn int
		if err := rows.Scan(&r.Provider, &r.ZoneID, &r.Name, &r.Type, &r.Address, &proxied, &r.ServerID, &r.OriginalTTL, &r.RecordID, &r.Comment, &takenOn); err != nil {
			return nil, err
		}
		r.Proxied, r.TakenOn = proxied != 0, takenOn != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteReleasedDNSRecord forgets one address a route handed to the operator, as
// the route takes it back.
func (t *Tx) DeleteReleasedDNSRecord(ctx context.Context, routeID string, r ReleasedDNSRecord) error {
	_, err := t.exec(ctx, `DELETE FROM dns_released_records
		WHERE route_id = ? AND provider = ? AND zone_id = ? AND name = ? AND type = ? AND address = ?`,
		routeID, r.Provider, r.ZoneID, r.Name, r.Type, r.Address)
	return err
}

// DeleteReleasedDNSRecordsOf forgets every address a route handed to the
// operator, as the route goes.
func (t *Tx) DeleteReleasedDNSRecordsOf(ctx context.Context, routeID string) error {
	_, err := t.exec(ctx, `DELETE FROM dns_released_records WHERE route_id = ?`, routeID)
	return err
}
