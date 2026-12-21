// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"testing"

	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The fleet guard holds the same leases the record writers take: while it holds
// them no writer can take the domain's record sets, and its fence passes in the
// commit's transaction and releases them as that commits (ADR 0147).
func TestTheFleetGuardHoldsTheWritersLeases(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		dns := FleetDNS{P: &Publisher{DB: db}}
		ctx := t.Context()
		scopes := []fleetguard.DNSScope{{Provider: "cf", Kind: "cloudflare", ZoneID: "zone-1"}}
		take := func() error {
			return db.Update(ctx, func(tx *store.Tx) error {
				l := store.DNSLease{Provider: "cloudflare", ZoneID: "zone-1", Name: "app.example.com", Type: "AAAA", Holder: "writer"}
				return tx.TakeDNSLease(ctx, &l)
			})
		}
		err := dns.Hold(ctx, "App.example.com", scopes, func(ctx context.Context, fence func(context.Context, *store.Tx) error) error {
			if err := take(); !errors.Is(err, store.ErrDNSLease) {
				t.Errorf("a writer took the AAAA set while the guard held it: %v", err)
			}
			return db.Update(ctx, func(tx *store.Tx) error { return fence(ctx, tx) })
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := take(); err != nil {
			t.Errorf("the guard's fence didn't release its lease as the commit went through: %v", err)
		}
	})
}
