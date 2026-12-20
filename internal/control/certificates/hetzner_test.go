// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// DNS-01 wildcard + apex challenge through Hetzner DNS writes both TXT records
// at _acme-challenge.example.com and removes them cleanly on cleanup, and
// crash-noted TXT records are removed on startup.
func TestHetznerDNS01WildcardAndCleanup(t *testing.T) {
	t.Parallel()
	const tok = "hz-dns01-token-0123456789abcdefghijklmnopqrstuvwxyz"
	fake := hztest.New(tok, "example.com")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	m := newManager(t)
	api := &dnsproviders.Hetzner{Token: tok, Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	m.ProviderAPI = func(_ context.Context, _ string) (dnsproviders.API, error) { return api, nil }

	zones, err := api.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %v, %v", zones, err)
	}
	s := &solver{
		m:         m,
		providers: map[string]dnsproviders.API{"hetzner": api},
		zones:     map[string][]dnsproviders.Zone{"hetzner": zones},
	}

	// Write two TXT records for apex (example.com) and wildcard (*.example.com),
	// which both target _acme-challenge.example.com.
	if _, err := s.write(t.Context(), "hetzner", "example.com", "apex-challenge-value"); err != nil {
		t.Fatalf("write apex: %v", err)
	}
	if _, err := s.write(t.Context(), "hetzner", "example.com", "wild-challenge-value"); err != nil {
		t.Fatalf("write wildcard: %v", err)
	}
	txts, err := api.TXTAt(t.Context(), zones[0], "_acme-challenge.example.com")
	if err != nil || len(txts) != 2 {
		t.Fatalf("TXTAt during challenge = %v, %v, want 2", txts, err)
	}

	// Clean up both challenge records and confirm nothing remains at Hetzner or in the journal.
	s.cleanup(t.Context())
	if left := fake.RRSets("example.com"); len(left) != 0 {
		t.Fatalf("TXT records left behind after DNS-01 cleanup: %+v", left)
	}
	var list []noted
	_ = m.DB.View(t.Context(), func(tx *store.Tx) error {
		var err error
		list, err = journal(t.Context(), tx)
		return err
	})
	if len(list) != 0 {
		t.Fatalf("journal still holds %v", list)
	}

	// A confirmed ID survives a restart and authorizes cleanup.
	crashID, err := api.AppendTXT(t.Context(), zones[0], "_acme-challenge.example.com", "crash-leftover")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		return noteChallenge(t.Context(), tx, noted{
			Provider: "hetzner", ZoneID: zones[0].ID, Zone: zones[0].Name,
			Name: "_acme-challenge.example.com", Value: "crash-leftover", ID: crashID,
		})
	}); err != nil {
		t.Fatal(err)
	}
	m.cleanupNoted(t.Context())
	if left := fake.RRSets("example.com"); len(left) != 0 {
		t.Fatalf("crash-leftover TXT still present: %+v", left)
	}
}

// A Hetzner DNS provider configured with use_cloud_project resolves its token
// from the connected Hetzner Cloud project when issuing certificates by DNS-01.
func TestHetznerDNS01UsesCloudProjectToken(t *testing.T) {
	t.Parallel()
	const tok = "hz-cloud-token-0123456789abcdefghijklmnopqrstuvwxyz"
	fake := hztest.New(tok, "example.com")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	db, _ := storetest.Open(t, store.SQLite)
	logger := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	reg := resource.NewRegistry(dnsprovider.Type{}, cloud.Project{})
	keeper := secretstest.Keeper(db, reg)
	eng := revision.New(db, reg, nil, keeper, logger)

	var orgID string
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		org, err := tx.Organization(t.Context())
		orgID = org.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	apply := func(summary string, edits ...revision.Edit) {
		t.Helper()
		p, err := eng.Propose(t.Context(), revision.Proposal{Summary: summary, Actor: "usr_test", Edits: edits})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(t.Context(), p.Change); err != nil {
			t.Fatal(err)
		}
	}
	apply("Connect Hetzner Cloud", revision.Edit{
		Ref:  resource.Ref{Kind: cloud.ProjectKind, Scope: orgID, Name: "hetzner"},
		Spec: &resourcev1.CloudProject{Provider: "hetzner", ApiToken: tok},
	})
	apply("Connect Hetzner DNS using cloud project token", revision.Edit{
		Ref:  resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "hetzner"},
		Spec: &resourcev1.DnsProvider{Provider: "hetzner", Zones: []string{"example.com"}, UseCloudProject: true},
	})

	provs := dnsproviders.New(db, keeper)
	provs.Hetzner = func(token string) dnsproviders.API {
		return &dnsproviders.Hetzner{Token: token, Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	}
	m := &Manager{DB: db, Keeper: keeper, DNS: provs}
	api, err := m.apiOf(t.Context(), "hetzner")
	if err != nil {
		t.Fatalf("apiOf(hetzner with use_cloud_project) = %v", err)
	}
	zones, err := api.Zones(t.Context())
	if err != nil || len(zones) != 1 || zones[0].Name != "example.com" {
		t.Fatalf("Zones via cloud project token = %v, %v", zones, err)
	}
}

// H6: A newly held fleet route on an every-project Hetzner provider proves via
// Hetzner using its committed held receipt (never falling through to an
// overlapping Cloudflare provider), while an unapplied route with no committed
// receipt cannot prove via every-project credentials or fall back to another provider.
func TestDNS01FleetHeldReceiptUsesChosenProviderAndRefusesTie(t *testing.T) {
	t.Parallel()
	db, _ := storetest.Open(t, store.SQLite)
	providers := map[string]*resourcev1.DnsProvider{
		"cloudflare": {Provider: "cloudflare", Zones: []string{"example.com"}, Projects: []string{"prj_1"}},
		"hetzner":    {Provider: "hetzner", Zones: []string{"example.com"}, EveryProject: true},
	}
	fleetRoute := &resourcev1.Route{
		Domain:  "fleet.example.com",
		Fleet:   &resourcev1.RouteFleet{},
		Publish: &resourcev1.RoutePublish{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
	}

	// Before the publishing step commits its held receipt, RouteProof returns ""
	// so every-project credentials cannot prove an unowned/uncommitted name.
	proof := func() (string, string) {
		t.Helper()
		var got, zoneID string
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			held, err := revision.CertificateHeld(t.Context(), tx, "rte_fleet", fleetRoute)
			got, zoneID, _ = certificate.RouteProof(providers, fleetRoute, "prj_1", held)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got, zoneID
	}
	got, zoneID := proof()
	if got != "" || zoneID != "" {
		t.Fatalf("RouteProof before held receipt = (%q, %q), want empty", got, zoneID)
	}

	// Commit the held fleet receipt written by publish.Apply (holdRecord).
	now := time.Now()
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
			ID: "held:rte_fleet:hetzner:A:203.0.113.10", Provider: "hetzner", ZoneID: "1001", Zone: "example.com",
			Name: "fleet.example.com", Type: "A", Content: "203.0.113.10", TTL: 60,
			RouteID: "rte_fleet", State: store.CloudflareWithdrawn, Fleet: true, ServerID: "srv_1", CreatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	// Now RouteProof authorizes Hetzner (not Cloudflare!) AND carries pinned ZoneID "1001" (C12).
	got, zoneID = proof()
	if got != "hetzner" || zoneID != "1001" {
		t.Fatalf("RouteProof with committed held fleet receipt = (%q, %q), want (hetzner, 1001)", got, zoneID)
	}

	// And placeFleet places the fleet domain on Hetzner with pinned ZoneID "1001".
	m := &Manager{DB: db}
	out := map[Holder]*want{}
	m.placeFleet(out, nil, providers, "fleet.example.com", "prj_1", "srv_1", nil, got, false)
	pinZone(out, "fleet.example.com", got, zoneID)
	w := out[certificate.FleetHolder("fleet.example.com")]
	if w == nil || w.Provider["fleet.example.com"] != "hetzner" || w.ZoneID["fleet.example.com"] != "1001" {
		t.Fatalf("placeFleet chose %+v, want hetzner pinned to zone 1001", w)
	}

	// C12: If the provider now exposes a replacement example.com zone under a
	// different ZoneID ("9999"), solver.write MUST refuse without writing TXT!
	const tok = "hz-dns01-token-0123456789abcdefghijklmnopqrstuvwxyz"
	fake := hztest.New(tok, "example.com")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	hzAPI := &dnsproviders.Hetzner{Token: tok, Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	sMismatch := &solver{
		m:           m,
		providers:   map[string]dnsproviders.API{"hetzner": hzAPI},
		zones:       map[string][]dnsproviders.Zone{"hetzner": {{ID: "9999", Name: "example.com"}}},
		pinnedZones: w.ZoneID,
	}
	_, err := sMismatch.write(t.Context(), "hetzner", "fleet.example.com", "challenge-token")
	if err == nil || !strings.Contains(err.Error(), "pinned zone 1001") {
		t.Fatalf("solver.write with mismatched replacement zone ID = %v, want pinned zone refusal", err)
	}
	if len(fake.RRSets("example.com")) != 0 {
		t.Fatalf("solver.write wrote TXT into replacement zone despite pinned zone mismatch: %+v", fake.RRSets("example.com"))
	}

	// On a manual/FRONT route with two project-scoped overlapping providers, place
	// does NOT pick alphabetically.
	tied := map[string]*resourcev1.DnsProvider{
		"cloudflare": {Provider: "cloudflare", Zones: []string{"example.com"}, Projects: []string{"prj_1"}},
		"hetzner":    {Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{"prj_1"}},
	}
	tiedOut := map[Holder]*want{}
	m.place(tiedOut, nil, tied, "manual.example.com", "prj_1", "srv_1", nil, "")
	if len(tiedOut) != 0 {
		t.Fatalf("place on overlapping tie picked alphabetically: %+v", tiedOut)
	}
}
