// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Excluded tables are still snapshotted unless the snapshot itself omits them.
var noBackupTrigger = map[string]string{
	"dns_rrset_leases":           "transient DNS writer leases are omitted from snapshots",
	"dns_scope_checks":           "observations of credential scope, refreshed by connection checks",
	"dns_quota_windows":          "request counts change with every provider request; snapshotted with the receipts, and a restore adds what could have been spent since",
	"owner_dns_readings":         "public DNS observations, included in the snapshot without scheduling backups on every check",
	"owner_dns_addresses":        "per-address clocks snapshotted with public DNS readings",
	"dns_create_markers":         "short-lived recovery information written with the receipt that triggers a backup",
	"drain_sender":               "sender lease and sequence counters change with delivery and activity",
	"drain_streams":              "source counters advance with activity history",
	"drain_runs":                 "subscription boundaries are written with a revision that schedules a backup",
	"drain_progress":             "pending progress samples of applying changes",
	"drain_owner_events":         "visibility of audit history, snapshotted with the events",
	"drain_exports":              "pending delivery of activity history",
	"drain_positions":            "delivery checkpoints and sender health",
	"preview_seeds":              "preview deployment outcomes recorded beside the change",
	"preview_seed_reservations":  "transient restore admission, reconciled against applying changes",
	"schema_migrations":          "schema bookkeeping",
	"control_backup":             "the schedule explicitly records managed configuration edits",
	"control_backup_places":      "delivery status would schedule another backup after every delivery",
	"api_token_addresses":        "token last-used IP observations",
	"audit_events":               "activity history",
	"git_hook_deliveries":        "webhook delivery history",
	"git_hook_registrations":     "GitLab webhook delivery outbox, whose intent is kept with a hook edit that schedules a backup",
	"git_hook_revisions":         "hook lifecycle metadata recorded with a change that schedules a backup",
	"task_runs":                  "scheduled job execution history",
	"builds":                     "build execution and runtime status",
	"build_lines":                "build logs",
	"alerts":                     "live alert state from the evaluator",
	"server_outages":             "live outage state, which the audit log records as history (ADR 0130)",
	"alert_deliveries":           "notification outbox",
	"alert_sends":                "notification attempts",
	"ci_status_outbox":           "CI deploy status delivery outbox",
	"history_series":             "metric history omitted from bundles",
	"history_chunks":             "metric history omitted from bundles",
	"server_history":             "metric history omitted from bundles",
	"file_access_undo":           "short-lived undo records for filesystem operations",
	"mesh_networks":              "runtime advertisements and acknowledgments rebuild from connected agents",
	"control_moves":              "a move's own record, written through the fence while the store takes no other writes (ADR 0126)",
	"control_undo":               "the receiver's local fence and return proof, written after it stops taking backups (ADR 0126)",
	"database_failover_evidence": "boot-scoped lease and replication observations omitted from control snapshots (ADR 0137)",
	"database_failover_state":    "generation high-water mark and outcome; arming and promotion commit revisions that schedule backups, and agents adopt higher generations on connect after a restore (ADR 0137)",
	"database_retired_copies":    "promotion, server removal and fresh volume revisions schedule backups in the same transaction (ADR 0137)",
	"dns_provider_moves":         "live delegation and authoritative probe state refreshed periodically; starting, cancelling and finishing a move commit route revisions that schedule backups (ADR 0138)",
	"dns_move_batches":           "zone batch metadata whose lifecycle commits route revisions that schedule backups (ADR 0138, section 8, part c)",
}

func TestEveryTableHasAControlBackupTriggerOrExclusion(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		_, location := storetest.Open(t, backend)
		driver := "sqlite"
		query := `SELECT t.name, COALESCE(tr.name, '') FROM sqlite_schema t
			LEFT JOIN sqlite_schema tr ON tr.type = 'trigger' AND tr.tbl_name = t.name AND tr.name LIKE 'control_backup_%'
			WHERE t.type = 'table' AND t.name NOT LIKE 'sqlite_%'`
		if backend == store.Postgres {
			driver = "pgx"
			query = `SELECT t.table_name, COALESCE(tr.event_manipulation, '') FROM information_schema.tables t
				LEFT JOIN information_schema.triggers tr ON tr.event_object_schema = t.table_schema
				AND tr.event_object_table = t.table_name AND tr.trigger_name LIKE 'control_backup_%'
				WHERE t.table_schema = current_schema() AND t.table_type = 'BASE TABLE'`
		}
		db, err := sql.Open(driver, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.QueryContext(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		triggers := make(map[string]map[string]bool)
		for rows.Next() {
			var table, trigger string
			if err := rows.Scan(&table, &trigger); err != nil {
				t.Fatal(err)
			}
			if triggers[table] == nil {
				triggers[table] = make(map[string]bool)
			}
			if trigger != "" {
				triggers[table][trigger] = true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for table, events := range triggers {
			if noBackupTrigger[table] != "" {
				if len(events) != 0 {
					t.Errorf("excluded table %s has a backup trigger", table)
				}
				continue
			}
			// Session issuance, cleanup and last-seen writes are routine. Only revocation is managed.
			if table == "sessions" && len(events) == 1 && (events["UPDATE"] || events["control_backup_sessions_update"]) {
				continue
			}
			for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
				if !events[event] && !events["control_backup_"+table+"_"+strings.ToLower(event)] {
					t.Errorf("%s needs a backup trigger for %s or a documented exclusion", table, event)
				}
			}
		}
	})
}

func TestOwnerDNSInControlBackup(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		const domain = "shop.example.com"
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		want := store.OwnerDNS{Checked: 1800000000000, Conclusive: 1799999990000, Blind: 1800000000000, Since: 1799999900000, State: 5, Ever: true, Addresses: map[string]store.OwnerAddress{
			"192.0.2.1":   {Family: 4, First: 1799999800000, Last: 1799999990000, TTL: 300, InReading: true},
			"2001:db8::1": {Family: 6, First: 1799999700000, Last: 1799999800000, TTL: 86400, Absent: 1799999990000},
		}}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutOwnerDNS(ctx, domain, want) }); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "snapshot.db")
		if _, err := db.SnapshotControl(ctx, path); err != nil {
			t.Fatal(err)
		}
		copyDB, err := store.OpenExisting(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer copyDB.Close()
		var got store.OwnerDNS
		if err = copyDB.View(ctx, func(tx *store.Tx) error { var err error; got, err = tx.OwnerDNS(ctx, domain); return err }); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("DNS clocks in backup: %+v", got)
		}
	})
}
