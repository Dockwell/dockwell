// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"strings"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestHistoricalEntryPermitsRouteAndDNSMove(t *testing.T) {
	const domain = "shop.example.com"
	if err := guardedCloudRefusal(dnsprovider.DigitalOcean, domain); !strings.Contains(err.Error(), "DigitalOcean DNS can't hold a cloud entry's records for "+domain+". Its reserved IP can't be published there.") {
		t.Fatal(err)
	}
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		p := Publisher{DB: db}
		for _, state := range []string{"review", "closed", "released", "retired"} {
			a := store.CloudAsset{Kind: "fleet.entry", Provider: "digitalocean", ResourceID: "fen_ip/3", Name: domain, State: state, IPv4: "203.0.113.10", ProviderClaim: "203.0.113.10"}
			if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudAsset(ctx, a) }); err != nil {
				t.Fatal(err)
			}
			active := state == "review"
			if err := db.View(ctx, func(tx *store.Tx) error {
				route := &spec.Route{Domain: domain}
				err := checkEntryRoute(ctx, tx, revision.PublishRoute{Before: route, After: route, PreviousServers: []string{"old"}, Servers: []string{"new"}})
				if (err != nil) != active || active && !strings.Contains(err.Error(), "Servers page") {
					t.Fatalf("%s route: %v", state, err)
				}
				blocks, err := BlockingCloudEntryStates(ctx, tx)
				if err != nil || (blocks[domain] != CloudEntryNotBlocked) != active {
					t.Fatal(state, blocks, err)
				}
				_, v4, _, err := CloudEntryOwnsDNS(ctx, tx, domain)
				if v4 != active {
					t.Fatal(state, v4)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := p.checkCloudEntryForMove(ctx, domain, "cf", "cloudflare", "hz", "hetzner", 0); (err != nil) != active {
				t.Fatal(state, err)
			}
		}
	})
}
