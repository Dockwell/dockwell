// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/resource"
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
	if err := s.write(t.Context(), "hetzner", "example.com", "apex-challenge-value"); err != nil {
		t.Fatalf("write apex: %v", err)
	}
	if err := s.write(t.Context(), "hetzner", "example.com", "wild-challenge-value"); err != nil {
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

	// Crash mid-order leaves a noted TXT record that cleanupNoted deletes by name/value.
	if _, err := api.AppendTXT(t.Context(), zones[0], "_acme-challenge.example.com", "crash-leftover"); err != nil {
		t.Fatal(err)
	}
	if err := m.note(t.Context(), noted{
		Provider: "hetzner", ZoneID: zones[0].ID, Zone: zones[0].Name,
		Name: "_acme-challenge.example.com", Value: "crash-leftover",
	}, ""); err != nil {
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
