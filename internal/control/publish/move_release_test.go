// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDNSMoveReleaseEscapeAcrossAuditStates(t *testing.T) {
	for _, tc := range []struct{ name, phase, current string }{
		{"Start committed before its first receipt", "", "source"},
		{"destination held or missing", store.DNSMovePlanned, "source"},
		{"both providers live", store.DNSMoveDualPublished, "source"},
		{"delegation split, unreadable or returning", store.DNSMoveDualPublished, "source"},
		{"delegated but not authoritative", store.DNSMoveDelegated, "source"},
		{"verified with cache wait", store.DNSMoveVerified, "source"},
		{"retained import edited or missing", store.DNSMoveFinishing, "destination"},
		{"Finish delete, restore or release interrupted", store.DNSMoveFinishing, "destination"},
		{"Cancel delete, TTL restore, backup restore or release interrupted", store.DNSMoveCancelling, "source"},
		{"provider connection or zone changed", store.DNSMoveDualPublished, "source"},
		{"DNS value or ownership changed externally", store.DNSMoveFinishing, "destination"},
		{"some reviewed backups already restored", store.DNSMoveCancelling, "source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, _ := storetest.Open(t, store.SQLite)
			p := &Publisher{DB: db}
			ctx := t.Context()
			const domain, routeID, changeID = "manual.example.com", "rte_manual", "chg_release"
			move := store.DNSProviderMove{
				Domain: domain, RouteID: routeID, Phase: tc.phase, FromProvider: "source", ToProvider: "destination",
				StartChangeID: "chg_start", StartedAt: time.Now(),
			}
			if err := db.Update(ctx, func(tx *store.Tx) error {
				if tc.phase != "" {
					if err := tx.PutDNSProviderMove(ctx, move); err != nil {
						return err
					}
				}
				for _, provider := range []string{"source", "destination"} {
					if err := tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
						ID: provider, RouteID: routeID, Provider: provider, ZoneID: provider, Zone: "example.com", Name: domain,
						Type: "A", Content: "192.0.2.1", Replaced: `{"Type":"A","Name":"manual.example.com","Content":"192.0.2.2","TTL":300}`,
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			route := revision.PublishRoute{
				ID: routeID,
				Before: &resourcev1.Route{
					Domain: domain, Fleet: &resourcev1.RouteFleet{}, Tls: "off",
					Publish: &resourcev1.RoutePublish{Provider: tc.current, Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				},
				After: &resourcev1.Route{
					Domain: domain, Fleet: &resourcev1.RouteFleet{}, Tls: "off",
					Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true},
				},
			}
			if tc.phase == "" {
				route.Before.Publish.Move = &resourcev1.RouteDnsMove{Provider: "destination"}
			}
			steps, err := p.planReleaseDNSMove(ctx, changeID, route)
			if err != nil || len(steps) != 1 || steps[0].Provider.Action != resource.ProviderReleaseDNS || len(steps[0].HostAccess) != 1 {
				t.Fatalf("an interrupted move needs a passkey-reviewed release: %+v, %v", steps, err)
			}
			if tc.phase == "" {
				if row, err := p.readReleaseMove(ctx, domain); err != nil || row.Phase != "" {
					t.Fatalf("an abandoned release plan recorded a move: %+v, %v", row, err)
				}
			}
			if err := db.Update(ctx, func(tx *store.Tx) error { return p.PrepareDNSRelease(ctx, tx, changeID, route) }); err != nil {
				t.Fatal(err)
			}
			interrupted, cancel := context.WithCancel(ctx)
			cancel()
			step := *steps[0].Provider
			if _, err := p.releaseDNSManagement(interrupted, changeID, routeID, step); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted release: %v", err)
			}
			phase := tc.phase
			if phase == "" {
				phase = store.DNSMovePlanned
			}
			check := func(released bool) {
				t.Helper()
				if err := db.View(ctx, func(tx *store.Tx) error {
					got, err := tx.DNSProviderMoveOf(ctx, domain)
					if err != nil {
						return err
					}
					rows, err := tx.CloudflareRecordsOf(ctx, routeID)
					if err != nil {
						return err
					}
					pending, err := tx.CloudflarePendingAll(ctx)
					if err != nil {
						return err
					}
					if released {
						if len(rows) != 0 || len(pending) != 2 || pending[0].RouteID != "" || pending[1].RouteID != "" ||
							store.IsActiveDNSMovePhase(got.Phase) || got.EndChangeID != changeID {
							t.Fatalf("release must complete atomically: %+v, %+v, %+v", got, rows, pending)
						}
					} else if len(rows) != 2 || len(pending) != 0 || got.Phase != phase {
						t.Fatalf("interruption changed move state or receipts: %+v, %+v, %+v", got, rows, pending)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check(false)
			route.Before.Publish = &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT}
			renamed := proto.CloneOf(route.Before)
			renamed.Domain = "other.example.com"
			for _, after := range []*resourcev1.Route{nil, route.Before, renamed} {
				edit := revision.PublishRoute{
					ID: routeID, Before: route.Before, After: after,
					Servers: []string{"one"}, PreviousServers: []string{"one", "two"},
				}
				_, err := p.Plan(ctx, "chg_edit", []revision.PublishRoute{edit}, nil)
				var refusal *revision.DNSMoveRefusal
				if !errors.As(err, &refusal) || refusal.Problem.Code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_RELEASING {
					t.Fatalf("a route change during release may not delete receipts: %v", err)
				}
			}
			route.ResumingDNSMove = true
			if retry, err := p.planReleaseDNSMove(ctx, changeID, route); err != nil || len(retry) != 1 {
				t.Fatalf("release resume before commit: %+v, %v", retry, err)
			}
			for range 2 {
				if _, err := p.releaseDNSManagement(ctx, changeID, routeID, step); !errors.As(err, new(letGo)) {
					t.Fatalf("release retry: %v", err)
				}
				check(true)
			}
			if retry, err := p.planReleaseDNSMove(ctx, changeID, route); err != nil || len(retry) != 0 {
				t.Fatalf("release resume after commit: %+v, %v", retry, err)
			}
		})
	}
}
