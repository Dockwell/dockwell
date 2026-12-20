// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDNSWriteIntentScope(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		first := store.DNSWriteIntent{RouteID: "rte_site", ChangeID: "chg_first", Operation: "create", IdentityJSON: "{}"}
		next, removal := first, first
		next.ChangeID = "chg_next"
		removal.Operation = "replace"
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, w := range []store.DNSWriteIntent{first, removal, next} {
				if err := tx.PutDNSWriteIntent(ctx, w); err != nil {
					return err
				}
			}
			return tx.DeleteDNSWriteIntent(ctx, first)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			for _, w := range []store.DNSWriteIntent{first, removal, next} {
				found, err := tx.HasDNSWriteIntent(ctx, w)
				if err != nil {
					return err
				}
				if found != (w != first) {
					t.Errorf("intent %+v found = %v", w, found)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDNSWriteIntentPruned(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		w := store.DNSWriteIntent{RouteID: "rte_site", ChangeID: "chg_abandoned", Operation: "create", IdentityJSON: "{}"}
		revise(t, db, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{ID: w.ChangeID, Summary: "publish", Actor: "user:usr_mira", State: store.ChangePlanned, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: time.Now()})
		})
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutDNSWriteIntent(ctx, w) }); err != nil {
			t.Fatal(err)
		}
		revise(t, db, func(tx *store.RevisionTx) error {
			return tx.SetChangeState(ctx, w.ChangeID, store.ChangeDiscarded, "", time.Time{})
		})
		assertGone := func() {
			t.Helper()
			if err := db.View(ctx, func(tx *store.Tx) error {
				found, err := tx.HasDNSWriteIntent(ctx, w)
				if found {
					t.Error("abandoned intent survived")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		assertGone()
		w.ChangeID = "chg_next"
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutDNSWriteIntent(ctx, w); err != nil {
				return err
			}
			if err := tx.PutCloudflareRecord(ctx, store.CloudflareRecord{ID: "rec", RouteID: w.RouteID, ChangeID: w.ChangeID, Name: "app.example.com", Type: "A", Content: "192.0.2.1", CreatedAt: time.Now()}); err != nil {
				return err
			}
			return tx.DeleteCloudflareRecord(ctx, "rec")
		}); err != nil {
			t.Fatal(err)
		}
		assertGone()
	})
}

func TestResumeKeepsEmergencyWithdrawalFenced(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		row := store.DNSLease{Provider: "cloudflare", ZoneID: "zone", Name: "web.example.com", Type: "A", Holder: "withdraw"}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutSetting(ctx, "dns_guarded_held", []byte("1")); err != nil {
				return err
			}
			if err := tx.TakeEmergencyDNSLease(ctx, &row); err != nil {
				return err
			}
			return tx.ResumeDNSWork(ctx)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			other := row
			other.Holder = "release"
			if err := tx.TakeDNSLease(ctx, &other); !errors.Is(err, store.ErrDNSLease) {
				t.Errorf("release bypassed an emergency lease: %v", err)
			}
			return tx.FenceDNSLease(ctx, row, false)
		}); err != nil {
			t.Fatal(err)
		}
	})
}
