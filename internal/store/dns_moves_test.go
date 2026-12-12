// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDNSProviderMovesRoundTrip(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		started := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		delegated := started.Add(12 * time.Minute)
		returned := started.Add(20 * time.Minute)
		checked := started.Add(15 * time.Minute)

		move := store.DNSProviderMove{
			Domain:              "App.Example.com",
			RouteID:             "rte_app",
			Phase:               store.DNSMoveDualPublished,
			FromProvider:        "cloudflare",
			FromProviderKind:    "cloudflare",
			FromZoneID:          "cf_zone_1",
			FromZone:            "example.com",
			FromNameservers:     []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"},
			ToProvider:          "hetzner",
			ToProviderKind:      "hetzner",
			ToZoneID:            "hz_zone_1",
			ToZone:              "example.com",
			ToWay:               4,
			ExpectedNameservers: []string{"helium.ns.hetzner.de", "hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"},
			ObservedNameservers: []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"},
			DelegationState:     "split",
			DelegationSplit:     true,
			EverDelegated:       true,
			DNSSECActive:        true,
			FromUnreadable:      false,
			ToUnreadable:        true,
			QuietSeconds:        86400,
			CancelQuietSeconds:  172800,
			DetailCode:          "delegation_split",
			DetailNameserver:    "helium.ns.hetzner.de",
			DetailRecordType:    "A",
			DetailAddress:       "203.0.113.10",
			DetailProvider:      "hetzner",
			StartChangeID:       "chg_start",
			StartedAt:           started,
			SourceReturnedAt:    &returned,
			CheckedAt:           &checked,
			UpdatedAt:           checked,
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(ctx, move)
		}); err != nil {
			t.Fatal(err)
		}

		// Read back case-insensitively and check active list.
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.DNSProviderMoveOf(ctx, "app.example.com")
			if err != nil {
				return err
			}
			if got.Domain != "app.example.com" || got.Phase != store.DNSMoveDualPublished ||
				!got.DelegationSplit || !got.EverDelegated || !got.DNSSECActive ||
				got.FromUnreadable || !got.ToUnreadable || got.QuietSeconds != 86400 || got.CancelQuietSeconds != 172800 ||
				got.DelegationState != "split" || got.DetailCode != "delegation_split" ||
				got.DetailNameserver != "helium.ns.hetzner.de" || got.DetailRecordType != "A" ||
				got.DetailAddress != "203.0.113.10" || got.DetailProvider != "hetzner" {
				t.Errorf("unexpected move: %+v", got)
			}
			if !slices.Equal(got.FromNameservers, move.FromNameservers) ||
				!slices.Equal(got.ExpectedNameservers, move.ExpectedNameservers) ||
				!slices.Equal(got.ObservedNameservers, move.ObservedNameservers) {
				t.Errorf("nameservers mismatch: from=%v expected=%v observed=%v", got.FromNameservers, got.ExpectedNameservers, got.ObservedNameservers)
			}
			if !got.StartedAt.Equal(started) || got.DelegatedAt != nil ||
				got.SourceReturnedAt == nil || !got.SourceReturnedAt.Equal(returned) ||
				got.CheckedAt == nil || !got.CheckedAt.Equal(checked) {
				t.Errorf("timestamps mismatch: started=%v delegated=%v returned=%v checked=%v", got.StartedAt, got.DelegatedAt, got.SourceReturnedAt, got.CheckedAt)
			}
			active, err := tx.DNSProviderMovesActive(ctx)
			if err != nil || len(active) != 1 || active[0].Domain != "app.example.com" {
				t.Errorf("active moves: %+v %v", active, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Transition to verified, then finished, and check active filtering.
		move.Phase = store.DNSMoveVerified
		move.DelegationSplit = false
		move.FromUnreadable = true
		move.ObservedNameservers = move.ExpectedNameservers
		move.DelegatedAt = &delegated
		move.UpdatedAt = checked.Add(time.Minute)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(ctx, move)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.DNSProviderMoveOf(ctx, "app.example.com")
			if err != nil {
				return err
			}
			if got.Phase != store.DNSMoveVerified || !got.FromUnreadable || got.DelegationSplit || got.DelegatedAt == nil || !got.DelegatedAt.Equal(delegated) {
				t.Errorf("verified move mismatch: %+v", got)
			}
			active, err := tx.DNSProviderMovesActive(ctx)
			if err != nil || len(active) != 1 {
				t.Errorf("verified should still be active: %+v %v", active, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		move.Phase = store.DNSMoveFinished
		move.EndChangeID = "chg_finish"
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(ctx, move)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			active, err := tx.DNSProviderMovesActive(ctx)
			if err != nil || len(active) != 0 {
				t.Errorf("finished move must not be active: %+v %v", active, err)
			}
			all, err := tx.DNSProviderMovesAll(ctx)
			if err != nil || len(all) != 1 || all[0].EndChangeID != "chg_finish" {
				t.Errorf("all moves: %+v %v", all, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.DeleteDNSProviderMove(ctx, "app.example.com")
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			_, err := tx.DNSProviderMoveOf(ctx, "app.example.com")
			if !errors.Is(err, store.ErrNotFound) {
				t.Errorf("expected ErrNotFound after delete, got %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDNSMoveRecoveryUpgradesPreviewSchema(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, location := storetest.Open(t, backend)
		ctx := t.Context()
		started := time.Now().Truncate(time.Millisecond)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
				Domain: "preview.example.com", RouteID: "rte_preview", Phase: store.DNSMoveVerified,
				FromProvider: "cloudflare", ToProvider: "hetzner", StartedAt: started, DelegatedAt: &started,
				DelegationState: "destination", CheckedAt: &started,
			})
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		for _, column := range []string{"delegation_confirmed_at", "blind_ended_at", "last_source_seen_at", "delegation_observed_at", "from_nameservers", "quiet_seconds"} {
			storetest.Exec(t, location, "ALTER TABLE dns_provider_moves DROP COLUMN "+column)
		}
		storetest.Exec(t, location, "ALTER TABLE cloudflare_records DROP COLUMN move_imported_at")
		storetest.Exec(t, location, "ALTER TABLE cloudflare_records DROP COLUMN move_import_ttl")
		storetest.Exec(t, location, "DELETE FROM schema_migrations WHERE version = 78")
		reopened, err := store.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		if err := reopened.View(ctx, func(tx *store.Tx) error {
			move, err := tx.DNSProviderMoveOf(ctx, "preview.example.com")
			if err == nil && (move.Phase != store.DNSMoveVerified || move.DelegatedAt == nil || !move.DelegatedAt.Equal(started) ||
				move.DelegationConfirmedAt == nil || !move.DelegationConfirmedAt.Equal(started)) {
				t.Fatalf("preview observation after upgrade = %+v", move)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
