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
			DSConfirmedAt:       &checked,
			DSClearedAt:         &delegated,
			ConfirmedState:      "destination",
			DSTTLSeconds:        86400,
			DSQuietSeconds:      172800,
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
			WaitingOn:           "nameservers",
			WaitingSince:        &delegated,
			Gaps: []store.DNSMoveGap{{
				Side: store.DNSMoveSource, Provider: "cloudflare", Code: "DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS",
				Nameserver: "ada.ns.cloudflare.com", RecordType: "A", Address: "203.0.113.10", ServerID: "srv_1", Full: true,
			}},
			DestinationSeen: true,
			CantTellSince:   &returned,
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
			if got.DSConfirmedAt == nil || !got.DSConfirmedAt.Equal(checked) || got.DSClearedAt == nil ||
				!got.DSClearedAt.Equal(delegated) || got.DSTTLSeconds != 86400 || got.DSQuietSeconds != 172800 || got.ConfirmedState != "destination" {
				t.Fatalf("DNSSEC wait didn't round-trip: %+v", got)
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
			// What it waits on and the gaps its alerts read (ADR 0138, slice 2).
			if got.WaitingOn != "nameservers" || got.WaitingSince == nil || !got.WaitingSince.Equal(delegated) || !slices.Equal(got.Gaps, move.Gaps) || !got.DestinationSeen || got.CantTellSince == nil || !got.CantTellSince.Equal(returned) {
				t.Errorf("waiting and gaps didn't round-trip: %q %v %+v cantTell=%v", got.WaitingOn, got.WaitingSince, got.Gaps, got.CantTellSince)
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

func TestDNSMoveBatchesRoundTrip(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		started := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)

		batch := store.DNSMoveBatch{
			ID:               "dmb_01TESTBATCH",
			Zone:             "Example.com",
			FromProvider:     "cloudflare",
			FromProviderKind: "cloudflare",
			FromZoneID:       "cf_zone_1",
			ToProvider:       "hetzner",
			ToProviderKind:   "hetzner",
			ToZoneID:         "hz_zone_1",
			ToZone:           "Example.com",
			Phase:            store.DNSMoveBatchActive,
			StartChangeID:    "chg_start_batch",
			StartedAt:        started,
			UpdatedAt:        started,
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutDNSMoveBatch(ctx, batch); err != nil {
				return err
			}
			for _, m := range []store.DNSProviderMove{
				{Domain: "app.example.com", RouteID: "rte_app", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", ToProvider: "hetzner", BatchID: batch.ID, StartedAt: started, UpdatedAt: started},
				{Domain: "shop.example.com", RouteID: "rte_shop", Phase: store.DNSMovePlanned, FromProvider: "cloudflare", ToProvider: "hetzner", BatchID: batch.ID, StartedAt: started, UpdatedAt: started},
				{Domain: "old.example.com", RouteID: "rte_old", Phase: store.DNSMoveCancelled, FromProvider: "cloudflare", ToProvider: "hetzner", BatchID: batch.ID, StartedAt: started, UpdatedAt: started},
				{Domain: "solo.other.com", RouteID: "rte_solo", Phase: store.DNSMovePlanned, FromProvider: "cloudflare", ToProvider: "hetzner", StartedAt: started, UpdatedAt: started},
			} {
				if err := tx.PutDNSProviderMove(ctx, m); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.DNSMoveBatchOf(ctx, batch.ID)
			if err != nil {
				return err
			}
			if got.Zone != "example.com" || got.ToZone != "example.com" || got.FromProvider != "cloudflare" || got.ToProvider != "hetzner" || got.Phase != store.DNSMoveBatchActive || !got.StartedAt.Equal(started) {
				t.Fatalf("unexpected batch: %+v", got)
			}
			byZone, err := tx.DNSMoveBatchActiveForZone(ctx, "cloudflare", "EXAMPLE.COM")
			if err != nil || byZone.ID != batch.ID {
				t.Fatalf("DNSMoveBatchActiveForZone = %+v, %v", byZone, err)
			}
			activeBatches, err := tx.DNSMoveBatchesActive(ctx)
			if err != nil || len(activeBatches) != 1 || activeBatches[0].ID != batch.ID {
				t.Fatalf("DNSMoveBatchesActive = %+v, %v", activeBatches, err)
			}
			allMembers, err := tx.DNSProviderMovesInBatch(ctx, batch.ID)
			if err != nil || len(allMembers) != 3 {
				t.Fatalf("DNSProviderMovesInBatch = %+v, %v", allMembers, err)
			}
			activeMembers, err := tx.DNSProviderMovesActiveInBatch(ctx, batch.ID)
			if err != nil || len(activeMembers) != 2 || activeMembers[0].Domain != "app.example.com" || activeMembers[1].Domain != "shop.example.com" {
				t.Fatalf("DNSProviderMovesActiveInBatch = %+v, %v", activeMembers, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		batch.Phase = store.DNSMoveBatchFinished
		batch.EndChangeID = "chg_finish_batch"
		batch.UpdatedAt = started.Add(time.Hour)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutDNSMoveBatch(ctx, batch)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			activeBatches, err := tx.DNSMoveBatchesActive(ctx)
			if err != nil || len(activeBatches) != 0 {
				t.Fatalf("finished batch must not be active: %+v, %v", activeBatches, err)
			}
			if _, err := tx.DNSMoveBatchActiveForZone(ctx, "cloudflare", "example.com"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("expected ErrNotFound for finished zone batch, got %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestReleasedDNSIdentityRoundTrip(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		record := store.ReleasedDNSRecord{Provider: "cloudflare", ZoneID: "zone", Name: "app.example.com", Type: "A", Address: "192.0.2.10", ServerID: "srv_one"}
		for _, id := range []string{"", "rec-import", "rec-own"} {
			record.RecordID, record.TakenOn = id, id == "rec-import"
			if id != "" {
				record.Comment = "dockwell inst_test rte_app"
			}
			if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutReleasedDNSRecord(ctx, "rte_app", record) }); err != nil {
				t.Fatal(err)
			}
			if err := db.View(ctx, func(tx *store.Tx) error {
				rows, err := tx.ReleasedDNSRecordsOf(ctx, "rte_app")
				if err == nil && (len(rows) != 1 || rows[0] != record) {
					t.Errorf("released records = %+v, want only %+v", rows, record)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
