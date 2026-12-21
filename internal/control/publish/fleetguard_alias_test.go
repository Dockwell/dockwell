// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"testing"

	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Two Cloudflare connections to one zone share the one lease their writers key
// by Cloudflare and the zone: the guard takes it once, not twice, which would
// conflict with itself on every try, an accepted outage included (the review's
// alias finding).
func TestAliasedConnectionsTakeTheLeaseOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		dns := FleetDNS{P: &Publisher{DB: db}}
		scopes := []fleetguard.DNSScope{{Provider: "cf", Kind: "cloudflare", ZoneID: "zone-1"}, {Provider: "cf2", Kind: "cloudflare", ZoneID: "zone-1"}}
		if err := dns.Hold(store.SkipBusyDNSLeases(t.Context()), "app.example.com", scopes, func(ctx context.Context, fence func(context.Context, *store.Tx) error) error {
			return db.Update(ctx, func(tx *store.Tx) error { return fence(ctx, tx) })
		}); err != nil {
			t.Fatal(err)
		}
	})
}
