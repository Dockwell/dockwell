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
		checked := started.Add(15 * time.Minute)

		move := store.DNSProviderMove{
			Domain:              "App.Example.com",
			RouteID:             "rte_app",
			Phase:               store.DNSMoveDualPublished,
			FromProvider:        "cloudflare",
			FromProviderKind:    "cloudflare",
			FromZoneID:          "cf_zone_1",
			FromZone:            "example.com",
			ToProvider:          "hetzner",
			ToProviderKind:      "hetzner",
			ToZoneID:            "hz_zone_1",
			ToZone:              "example.com",
			ToWay:               4,
			ExpectedNameservers: []string{"helium.ns.hetzner.de", "hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"},
			ObservedNameservers: []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"},
			DelegationSplit:     true,
			FromUnreadable:      false,
			Detail:              "public resolvers disagree while delegation propagates",
			StartChangeID:       "chg_start",
			StartedAt:           started,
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
			if got.Domain != "app.example.com" || got.Phase != store.DNSMoveDualPublished || !got.DelegationSplit || got.FromUnreadable {
				t.Errorf("unexpected move: %+v", got)
			}
			if !slices.Equal(got.ExpectedNameservers, move.ExpectedNameservers) || !slices.Equal(got.ObservedNameservers, move.ObservedNameservers) {
				t.Errorf("nameservers mismatch: expected=%v observed=%v", got.ExpectedNameservers, got.ObservedNameservers)
			}
			if !got.StartedAt.Equal(started) || got.DelegatedAt != nil || got.CheckedAt == nil || !got.CheckedAt.Equal(checked) {
				t.Errorf("timestamps mismatch: started=%v delegated=%v checked=%v", got.StartedAt, got.DelegatedAt, got.CheckedAt)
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
