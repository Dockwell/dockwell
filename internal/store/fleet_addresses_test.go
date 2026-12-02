// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"testing"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestFleetAddressReservations(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			first, err := tx.LeaseFleetAddress(t.Context(), "env_example", "web")
			if err != nil {
				return err
			}
			second, err := tx.LeaseFleetAddress(t.Context(), "env_example", "api")
			if err != nil {
				return err
			}
			if first.Slot == 0 || second.Slot == first.Slot || first.Protected {
				t.Fatalf("got leases %+v and %+v", first, second)
			}
			if err := tx.ProtectFleetAddress(t.Context(), "env_example", "web"); err != nil {
				return err
			}
			again, err := tx.LeaseFleetAddress(t.Context(), "env_example", "web")
			if err == nil && (again.Slot != first.Slot || !again.Protected) {
				t.Fatalf("got %+v on reconnect, want slot %d and protection", again, first.Slot)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFleetPreviewDoesNotReserveAndStaleSlotRefuses(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		var slot uint32
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			var err error
			slot, err = tx.PreviewFleetAddress(t.Context(), "env_fleet", "first", nil)
			if err != nil {
				return err
			}
			lease, err := tx.FleetAddress(t.Context(), "env_fleet", "first")
			if slot != 1 || lease.Slot != 0 {
				t.Fatalf("preview returned %d and left a lease of %+v", slot, lease)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.ReserveFleetAddress(t.Context(), "env_fleet", "winner", slot)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.ReserveFleetAddress(t.Context(), "env_fleet", "first", slot)
		}); err == nil {
			t.Fatal("a stale draft claimed another service's reviewed slot")
		}
	})
}
