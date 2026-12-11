// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A store at 0046 with records and a kept copy in it upgrades to 0047, keeps them,
// and then takes a second kept copy at the same name, while records written at
// Cloudflare stay one per name and type, refused in words that say what to do.
func TestUpgradeFrom46KeepsRecordsAndTakesTwoCopiesAtOneName(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		location := storetest.New(t, backend)
		old, err := store.OpenAt(ctx, location, 46)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Unix(1_794_000_000, 0)
		row := func(id, typ, content string) store.CloudflareRecord {
			return store.CloudflareRecord{
				ID: id, Provider: "cloudflare", ZoneID: "zone-example-com", Zone: "example.com", Name: "vpn.example.com", Type: typ, Content: content,
				TTL: 1, Comment: "dockwell ins_1 rte_1", RouteID: "rte_1", ChangeID: "chg_1", CreatedAt: at,
			}
		}
		written := row("rec-1", "CNAME", "tunnel.cfargotunnel.com")
		kept := row("pending:rec-hand-a", store.CloudflarePendingType, "203.0.113.9")
		kept.Replaced = `{"id":"rec-hand-a","type":"A","name":"vpn.example.com","content":"203.0.113.9"}`
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		// Written as 0046 had them, with its columns alone.
		for _, r := range []store.CloudflareRecord{written, kept} {
			storetest.Exec(t, location, fmt.Sprintf(`INSERT INTO cloudflare_records (id, provider, zone_id, zone, name, type, content, proxied, ttl, comment, route_id, change_id, replaced, state, created_at)
				VALUES ('%s', '%s', '%s', '%s', '%s', '%s', '%s', 0, %d, '%s', '%s', '%s', '%s', 'published', %d)`,
				r.ID, r.Provider, r.ZoneID, r.Zone, r.Name, r.Type, r.Content, r.TTL, r.Comment, r.RouteID, r.ChangeID, r.Replaced, at.UnixMilli()))
		}
		db, err := store.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		second := row("pending:rec-hand-aaaa", store.CloudflarePendingType, "2001:db8::9")
		second.Replaced = `{"id":"rec-hand-aaaa","type":"AAAA","name":"vpn.example.com","content":"2001:db8::9"}`
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRecord(ctx, second) }); err != nil {
			t.Fatalf("a second kept copy at the name: %v", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			pending, err := tx.CloudflarePendingOf(ctx, "rte_1")
			if err != nil {
				return err
			}
			if len(pending) != 2 {
				t.Errorf("kept copies after the upgrade: %+v", pending)
			}
			written, err := tx.CloudflareRecordsOf(ctx, "rte_1")
			if err != nil {
				return err
			}
			if len(written) != 1 || written[0].ID != "rec-1" {
				t.Errorf("records after the upgrade: %+v", written)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		twin := row("rec-2", "CNAME", "tunnel.cfargotunnel.com")
		err = db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRecord(ctx, twin) })
		if !errors.Is(err, store.ErrConflict) || err.Error() != "a CNAME record at vpn.example.com is kept already under another ID, so this one can't be kept beside it, and the change stops here. Plan it again, and if it stops the same way, report it: already exists" {
			t.Fatalf("a second written record of a type at a name: %v", err)
		}
	})
}

// Migration 0075 scopes record uniqueness by provider so two providers whose zone IDs
// happen to overlap keep their own records without colliding, while existing
// Cloudflare fleet and non-fleet rows stay intact.
func TestUpgradeFrom74ScopesRecordsByProvider(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		location := storetest.New(t, backend)
		old, err := store.OpenAt(ctx, location, 74)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Unix(1_795_000_000, 0)
		cfFleet := store.CloudflareRecord{
			ID: "cf-fleet-1", Provider: "cloudflare", ZoneID: "42", Zone: "example.com",
			Name: "app.example.com", Type: "A", Content: "203.0.113.10", TTL: 60,
			Comment: "dockwell ins_1 rte_1", RouteID: "rte_1", ChangeID: "chg_1",
			CreatedAt: at, Fleet: true, ServerID: "srv_1",
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		// Insert with 0074's columns alone (before 0075 adds provider_kind).
		storetest.Exec(t, location, fmt.Sprintf(`INSERT INTO cloudflare_records (id, provider, zone_id, zone, name, type, content, proxied, ttl, comment, route_id, change_id, replaced, state, created_at, fleet, server_id)
			VALUES ('%s', '%s', '%s', '%s', '%s', '%s', '%s', 0, %d, '%s', '%s', '%s', '', 'published', %d, 1, '%s')`,
			cfFleet.ID, cfFleet.Provider, cfFleet.ZoneID, cfFleet.Zone, cfFleet.Name, cfFleet.Type, cfFleet.Content, cfFleet.TTL, cfFleet.Comment, cfFleet.RouteID, cfFleet.ChangeID, at.UnixMilli(), cfFleet.ServerID))
		db, err := store.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		hzFleet := cfFleet
		hzFleet.ID = "hz:42:app:A:MjAzLjAuMTEzLjEw"
		hzFleet.Provider = "hetzner"
		hzFleet.ProviderKind = "hetzner"
		hzFleet.RouteID = "rte_2"
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRecord(ctx, hzFleet) }); err != nil {
			t.Fatalf("another provider with the same zone ID should not collide: %v", err)
		}
		dup := hzFleet
		dup.ID = "hz:42:app:A:duplicate"
		err = db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRecord(ctx, dup) })
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("duplicate fleet record in same provider should conflict, got: %v", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			cfRows, err := tx.CloudflareRecordsInProvider(ctx, "cloudflare", "42")
			if err != nil || len(cfRows) != 1 || cfRows[0].ID != cfFleet.ID || cfRows[0].ProviderKind != "" {
				t.Errorf("cloudflare rows after upgrade: %+v %v", cfRows, err)
			}
			hzRows, err := tx.CloudflareRecordsInProvider(ctx, "hetzner", "42")
			if err != nil || len(hzRows) != 1 || hzRows[0].ID != hzFleet.ID || hzRows[0].ProviderKind != "hetzner" {
				t.Errorf("hetzner rows after upgrade: %+v %v", hzRows, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
