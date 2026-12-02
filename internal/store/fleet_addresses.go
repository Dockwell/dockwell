// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
)

// FleetAddressLease keeps a service slot from returning to the pool while a
// disconnected Caddy can still dial it.
type FleetAddressLease struct {
	Slot      uint32
	Protected bool
}

// FleetAddress reads a service's stable address lease, if it has one.
func (t *Tx) FleetAddress(ctx context.Context, environment, service string) (FleetAddressLease, error) {
	var out FleetAddressLease
	var protected int
	err := t.queryRow(ctx, "SELECT slot, protected FROM fleet_addresses WHERE environment = ? AND service = ?", environment, service).Scan(&out.Slot, &protected)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	out.Protected = protected != 0
	return out, err
}

// LeaseFleetAddress gives a service a slot for its lifetime, including after
// the last route is removed. Call it in a write transaction.
func (t *Tx) LeaseFleetAddress(ctx context.Context, environment, service string) (FleetAddressLease, error) {
	lease, err := t.FleetAddress(ctx, environment, service)
	if err != nil || lease.Slot != 0 {
		return lease, err
	}
	res, err := t.exec(ctx, `WITH RECURSIVE slots(n) AS (
		SELECT 1 UNION ALL SELECT n + 1 FROM slots WHERE n < 62
	) INSERT INTO fleet_addresses (environment, service, slot)
	  SELECT ?, ?, n FROM slots WHERE n NOT IN (SELECT slot FROM fleet_addresses)
	  ORDER BY n LIMIT 1`, environment, service)
	if err != nil {
		return lease, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return lease, err
	} else if n == 0 {
		return lease, errors.New("all 62 fleet address slots are reserved. Use a one-server route until another fleet range is available")
	}
	return t.FleetAddress(ctx, environment, service)
}

// PreviewFleetAddress finds a slot without writing a lease. Earlier proposals
// within the same plan can exclude slots they already show.
func (t *Tx) PreviewFleetAddress(ctx context.Context, environment, service string, proposed map[uint32]bool) (uint32, error) {
	existing, err := t.FleetAddress(ctx, environment, service)
	if err != nil || existing.Slot != 0 {
		return existing.Slot, err
	}
	rows, err := t.query(ctx, "SELECT slot FROM fleet_addresses")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var used [63]bool
	for rows.Next() {
		var slot uint32
		if err := rows.Scan(&slot); err != nil {
			return 0, err
		}
		used[slot] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for slot := uint32(1); slot <= 62; slot++ {
		if !used[slot] && !proposed[slot] {
			return slot, nil
		}
	}
	return 0, errors.New("all 62 fleet address slots are reserved. Use a one-server route until another fleet range is available")
}

// ErrFleetAddressSlot says a reviewed address slot has been reserved elsewhere.
var ErrFleetAddressSlot = errors.New("the reviewed fleet address slot is no longer available. Plan the change again")

// ReserveFleetAddress reserves the exact reviewed slot in the revision transaction.
func (t *Tx) ReserveFleetAddress(ctx context.Context, environment, service string, slot uint32) error {
	_, err := t.exec(ctx, "INSERT INTO fleet_addresses (environment, service, slot) VALUES (?, ?, ?) ON CONFLICT DO NOTHING", environment, service, slot)
	if err != nil {
		return err
	}
	got, err := t.FleetAddress(ctx, environment, service)
	if err != nil {
		return err
	}
	if got.Slot != slot {
		return ErrFleetAddressSlot
	}
	return nil
}

// ProtectFleetAddress records that every ingress has verified the direct paths.
// Once eligible, a service never falls back to a Docker address.
func (t *Tx) ProtectFleetAddress(ctx context.Context, environment, service string) error {
	_, err := t.exec(ctx, "UPDATE fleet_addresses SET protected = 1 WHERE environment = ? AND service = ?", environment, service)
	return err
}
