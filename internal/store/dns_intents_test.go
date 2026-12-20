// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"testing"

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
