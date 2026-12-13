// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"strings"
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
			if _, err := p.releaseDNSManagement(interrupted, changeID, revision.PublishRoute{ID: routeID}, step); !errors.Is(err, context.Canceled) {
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
				if _, err := p.releaseDNSManagement(ctx, changeID, revision.PublishRoute{ID: routeID}, step); !errors.As(err, new(letGo)) {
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

// Q5: a server that leaves, whether a change drops it or swaps it for another,
// gets the note that its released address may stay published.
func TestADepartingServersReleasedAddressIsNamedOnASwap(t *testing.T) {
	t.Parallel()
	released := []store.ReleasedDNSRecord{
		{Provider: "hetzner", ZoneID: "1001", Name: "app.example.com", Type: "A", Address: "198.51.100.20", ServerID: "srv_b"},
		{Provider: "cloudflare", ZoneID: "z1", Name: "app.example.com", Type: "A", Address: "198.51.100.20", ServerID: "srv_b"},
		{Provider: "hetzner", ZoneID: "1001", Name: "app.example.com", Type: "A", Address: "203.0.113.10", ServerID: "srv_a"},
	}
	for _, tc := range []struct {
		name           string
		before, after  []string
		wantDepartures int
	}{
		{"swap keeps the count", []string{"srv_a", "srv_b"}, []string{"srv_a", "srv_c"}, 2},
		{"drop", []string{"srv_a", "srv_b"}, []string{"srv_a"}, 2},
		{"no change", []string{"srv_a", "srv_b"}, []string{"srv_b", "srv_a"}, 0},
		{"addition", []string{"srv_a"}, []string{"srv_a", "srv_b"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := addressDepartureSteps(revision.PublishRoute{PreviousServers: tc.before, Servers: tc.after}, released)
			if len(steps) != tc.wantDepartures {
				t.Fatalf("departures = %+v, want %d", steps, tc.wantDepartures)
			}
			for _, st := range steps {
				if st.Provider.Action != resource.ProviderDNSAddressStays || st.Provider.Was != "A 198.51.100.20" {
					t.Fatalf("departure step = %+v", st.Provider)
				}
			}
		})
	}
}

// A pin nothing verified can't be set on a fleet route with HTTPS off, where
// it would go live once HTTPS is turned on with the publishing unchanged.
func TestACertificatePinNeedsHTTPS(t *testing.T) {
	t.Parallel()
	route := func(pin string) *resourcev1.Route {
		return &resourcev1.Route{Domain: "app.example.com", Tls: "off", Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{
			Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, CertificateDnsProvider: pin,
		}}
	}
	p := &Publisher{}
	err := p.checkManualCertificatePin(t.Context(), revision.PublishRoute{Before: route(""), After: route("hetzner")}, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTPS off") {
		t.Fatalf("a pin on a route with HTTPS off: %v", err)
	}
	if err := p.checkManualCertificatePin(t.Context(), revision.PublishRoute{Before: route("hetzner"), After: route("")}, nil); err != nil {
		t.Fatalf("clearing a pin with HTTPS off: %v", err)
	}
}
