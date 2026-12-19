// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
)

// OwnerDNS stores observation times in Unix milliseconds. Zero means never.
type OwnerDNS struct {
	Checked, Conclusive, Blind, Since int64
	Ever                              bool
	State                             int32
	Addresses                         map[string]OwnerAddress
}

// OwnerAddress keeps sightings and the continuous absence clock for one address.
type OwnerAddress struct {
	// ServerID is the last known assignment. A missing live address at
	// reconnect must not discard the DNS history of a departing ingress.
	ServerID            string
	Family              int
	First, Last, Absent int64
	InReading           bool
	TTL                 uint32
}

// OwnerDNS loads one domain’s last conclusive answer and observation clocks.
func (t *Tx) OwnerDNS(ctx context.Context, domain string) (OwnerDNS, error) {
	d := OwnerDNS{Addresses: map[string]OwnerAddress{}}
	var ever int
	err := t.queryRow(ctx, "SELECT checked_at,conclusive_at,blind_since,ever_seen,state,state_since FROM owner_dns_readings WHERE domain=?", domain).Scan(&d.Checked, &d.Conclusive, &d.Blind, &ever, &d.State, &d.Since)
	if errors.Is(err, sql.ErrNoRows) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	d.Ever = ever != 0
	rows, err := t.query(ctx, "SELECT address,family,server_id,first_seen,last_seen,max_ttl,absent_since,in_reading FROM owner_dns_addresses WHERE domain=?", domain)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	for rows.Next() {
		var a OwnerAddress
		var present int
		var ip string
		if err := rows.Scan(&ip, &a.Family, &a.ServerID, &a.First, &a.Last, &a.TTL, &a.Absent, &present); err != nil {
			return d, err
		}
		a.InReading = present != 0
		d.Addresses[ip] = a
	}
	return d, rows.Err()
}

// PutOwnerDNS saves a reading and the address clocks in the same transaction.
func (t *Tx) PutOwnerDNS(ctx context.Context, domain string, d OwnerDNS) error {
	ever := 0
	if d.Ever {
		ever = 1
	}
	_, err := t.exec(ctx, `INSERT INTO owner_dns_readings(domain,checked_at,conclusive_at,blind_since,ever_seen,state,state_since) VALUES (?,?,?,?,?,?,?)
 ON CONFLICT(domain) DO UPDATE SET checked_at=excluded.checked_at,conclusive_at=excluded.conclusive_at,blind_since=excluded.blind_since,ever_seen=excluded.ever_seen,state=excluded.state,state_since=excluded.state_since`, domain, d.Checked, d.Conclusive, d.Blind, ever, d.State, d.Since)
	if err != nil {
		return err
	}
	for ip, a := range d.Addresses {
		present := 0
		if a.InReading {
			present = 1
		}
		_, err = t.exec(ctx, `INSERT INTO owner_dns_addresses(domain,address,family,server_id,first_seen,last_seen,max_ttl,absent_since,in_reading) VALUES (?,?,?,?,?,?,?,?,?)
 ON CONFLICT(domain,address) DO UPDATE SET server_id=excluded.server_id,first_seen=excluded.first_seen,last_seen=excluded.last_seen,max_ttl=excluded.max_ttl,absent_since=excluded.absent_since,in_reading=excluded.in_reading`, domain, ip, a.Family, a.ServerID, a.First, a.Last, a.TTL, a.Absent, present)
		if err != nil {
			return err
		}
	}
	return nil
}

// OwnerDNSReadings lists the observation versions to reconcile against the
// next route snapshot, so cleanup cannot erase a more recent reading.
func (t *Tx) OwnerDNSReadings(ctx context.Context) (map[string]int64, error) {
	rows, err := t.query(ctx, "SELECT domain, checked_at FROM owner_dns_readings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var domain string
		var checked int64
		if err := rows.Scan(&domain, &checked); err != nil {
			return nil, err
		}
		out[domain] = checked
	}
	return out, rows.Err()
}

// DeleteOwnerDNS removes an unused reading. The foreign key cascades to its addresses.
func (t *Tx) DeleteOwnerDNS(ctx context.Context, domain string, checked int64) error {
	_, err := t.exec(ctx, "DELETE FROM owner_dns_readings WHERE domain=? AND checked_at=?", domain, checked)
	return err
}

// DeleteOwnerAddress forgets an expired address outside the route.
func (t *Tx) DeleteOwnerAddress(ctx context.Context, domain, ip string) error {
	_, err := t.exec(ctx, "DELETE FROM owner_dns_addresses WHERE domain=? AND address=?", domain, ip)
	return err
}

// RouteHistory includes revisions of deleted routes. The domain and its
// publisher are inside the spec, so matching them is the caller's job.
func (t *Tx) RouteHistory(ctx context.Context, afterID string, afterNumber, limit int) ([]Revision, error) {
	rows, err := t.query(ctx, `SELECT `+revisionColumns+`
 FROM revisions v JOIN resources r ON r.id=v.resource_id
 WHERE r.kind='route' AND v.spec IS NOT NULL AND (v.resource_id,v.number)>(?,?)
 ORDER BY v.resource_id,v.number LIMIT ?`, afterID, afterNumber, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		r, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
