// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"fmt"
)

// MeshNetworks reads the last public network advertisements of active servers.
func (t *Tx) MeshNetworks(ctx context.Context) (map[string]string, error) {
	rows, err := t.query(ctx, `SELECT m.server_id, m.report FROM mesh_networks m
		JOIN servers s ON s.id = m.server_id WHERE s.revoked_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("read the fleet's advertised networks: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, report string
		if err := rows.Scan(&id, &report); err != nil {
			return nil, err
		}
		out[id] = report
	}
	return out, rows.Err()
}

// RecordMeshNetworks stores public bridge subnets so reconnecting agents keep
// reachability to members whose control streams are still disconnected.
func (t *Tx) RecordMeshNetworks(ctx context.Context, server, report string) error {
	_, err := t.exec(ctx, `INSERT INTO mesh_networks (server_id, report)
		SELECT id, ? FROM servers WHERE id = ? AND revoked_at IS NULL
		ON CONFLICT (server_id) DO UPDATE SET report = excluded.report`, report, server)
	if err != nil {
		return fmt.Errorf("record the server's advertised networks: %w", err)
	}
	return nil
}

// MeshScopes identifies the environments a server may advertise and the
// environments with live or pending deployments that still need their leases.
func (t *Tx) MeshScopes(ctx context.Context) (live, placed map[string]map[string]bool, err error) {
	rows, err := t.query(ctx, `SELECT DISTINCT d.server_id, r.scope, d.state
		FROM deployments d JOIN resources r ON r.id = d.resource_id
		JOIN servers s ON s.id = d.server_id
		WHERE s.revoked_at IS NULL AND d.state IN (?, ?) AND r.kind IN ('service', 'network', 'database.replica')`, DeploymentLive, DeploymentPending)
	if err != nil {
		return nil, nil, fmt.Errorf("read environments placed on mesh servers: %w", err)
	}
	defer rows.Close()
	live, placed = map[string]map[string]bool{}, map[string]map[string]bool{}
	for rows.Next() {
		var server, scope, state string
		if err := rows.Scan(&server, &scope, &state); err != nil {
			return nil, nil, err
		}
		if placed[server] == nil {
			placed[server] = map[string]bool{}
		}
		placed[server][scope] = true
		if state == DeploymentLive {
			if live[server] == nil {
				live[server] = map[string]bool{}
			}
			live[server][scope] = true
		}
	}
	return live, placed, rows.Err()
}

// MeshProposal is a previous automatic proposal for the same mesh revision.
type MeshProposal struct {
	ID, State string
	Spec      []byte
}

// MeshProposals finds pending or discarded system proposals for one mesh base.
func (t *Tx) MeshProposals(ctx context.Context, scope string, base int, actor, summary string) ([]MeshProposal, error) {
	rows, err := t.query(ctx, `SELECT c.id, c.state, i.spec FROM change_items i
		JOIN changes c ON c.id = i.change_id
		WHERE i.scope = ? AND i.kind = 'fleet.mesh' AND i.base_revision = ? AND c.actor = ? AND c.summary = ?
		AND c.state IN (?, ?) ORDER BY c.created_at DESC, c.id DESC`, scope, base, actor, summary, ChangePlanned, ChangeDiscarded)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MeshProposal
	for rows.Next() {
		var p MeshProposal
		if err := rows.Scan(&p.ID, &p.State, &p.Spec); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MeshServices identifies current live service placements, including an old
// placement while its replacement is being brought up.
func (t *Tx) MeshServices(ctx context.Context) ([]MeshService, error) {
	rows, err := t.query(ctx, `SELECT DISTINCT d.server_id, r.scope, r.name
		FROM deployments d JOIN resources r ON r.id = d.resource_id
		JOIN servers s ON s.id = d.server_id
		WHERE s.revoked_at IS NULL AND d.state = ? AND r.kind = 'service'
		ORDER BY d.server_id, r.scope, r.name`, DeploymentLive)
	if err != nil {
		return nil, fmt.Errorf("read services placed on mesh servers: %w", err)
	}
	defer rows.Close()
	var out []MeshService
	for rows.Next() {
		var item MeshService
		if err := rows.Scan(&item.Server, &item.Scope, &item.Name); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// MeshService is one live placement of a service on an active server.
type MeshService struct {
	Server, Scope, Name string
}
