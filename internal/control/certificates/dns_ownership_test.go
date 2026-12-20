// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/store"
)

func ownershipSolver(t *testing.T, api dnsproviders.API) *solver {
	t.Helper()
	zones, err := api.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("zones: %+v, %v", zones, err)
	}
	m := newManager(t)
	m.ProviderAPI = func(context.Context, string) (dnsproviders.API, error) { return api, nil }
	return &solver{m: m, providers: map[string]dnsproviders.API{"dns": api}, zones: map[string][]dnsproviders.Zone{"dns": zones}}
}

func TestDNSOwnershipCloudflareDNS01(t *testing.T) {
	const zone = "example.com"
	for _, path := range []string{"append", "cleanup", "restart-without-id"} {
		t.Run(path, func(t *testing.T) {
			cf := cftest.New("token", zone)
			srv := httptest.NewServer(cf)
			t.Cleanup(srv.Close)
			s := ownershipSolver(t, &dnsproviders.Cloudflare{Token: "token", Base: srv.URL + "/client/v4", Client: srv.Client()})
			owner := cftest.Record{Name: "_acme-challenge." + zone, Type: "TXT", Content: `"another-proof"`, TTL: 300, Comment: "owner"}
			ctx := t.Context()
			switch path {
			case "append":
				owner.ID = cf.Put(zone, owner)
				if _, err := s.write(ctx, "dns", zone, "proof"); err != nil {
					t.Fatal(err)
				}
				if len(cf.Records(zone)) != 2 {
					t.Fatal("did not append beside the existing TXT")
				}
				s.cleanup(ctx)
			case "cleanup":
				if _, err := s.write(ctx, "dns", zone, "proof"); err != nil {
					t.Fatal(err)
				}
				owner.ID = s.written[0].ID
				cf.EditInPlace(zone, owner.ID, func(r *cftest.Record) { *r = owner })
				s.cleanup(ctx)
			case "restart-without-id":
				// The create landed but the response was lost. The operator
				// replaced it with a different record for the same proof.
				cf.LoseWrites = true
				if _, err := s.write(ctx, "dns", zone, "proof"); err == nil {
					t.Fatal("expected a lost response")
				}
				records := cf.Records(zone)
				if len(records) != 1 {
					t.Fatalf("lost create: %+v", records)
				}
				cf.Remove(zone, records[0].ID)
				owner.Content = records[0].Content
				owner.ID = cf.Put(zone, owner)
				s.m.cleanupNoted(ctx)
			}
			if got := cf.Records(zone); !slices.Equal(got, []cftest.Record{owner}) {
				t.Fatalf("expected only %+v, got %+v", owner, got)
			}
		})
	}
}

func TestDNSOwnershipHetznerDNS01(t *testing.T) {
	const zone = "example.com"
	for _, path := range []string{"append", "append-same-value", "append-split-value", "cleanup"} {
		t.Run(path, func(t *testing.T) {
			hz := hztest.New("token", zone)
			srv := httptest.NewServer(hz)
			t.Cleanup(srv.Close)
			s := ownershipSolver(t, &dnsproviders.Hetzner{Token: "token", Base: srv.URL + "/v1", Client: srv.Client()})
			owner := hztest.Record{Value: `"another-proof"`, Comment: "owner"}
			ttl := 300
			if path == "append-same-value" {
				owner = hztest.Record{Value: `"proof"`}
			}
			if path == "append-split-value" {
				owner = hztest.Record{Value: `"pr" "oof"`}
			}
			if path != "cleanup" {
				hz.AddRecord(zone, "_acme-challenge", "TXT", owner.Value, owner.Comment, ttl)
			}
			if _, err := s.write(t.Context(), "dns", zone, "proof"); err != nil {
				t.Fatal(err)
			}
			if path == "cleanup" {
				owner.Value = `"proof"`
				ttl = 60
				hz.ReplaceRecordComment(zone, "_acme-challenge", "TXT", owner.Value, owner.Comment)
			}
			s.cleanup(t.Context())
			if got := hz.RRSets(zone); len(got) != 1 || got[0].TTL != ttl || !slices.Equal(got[0].Records, []hztest.Record{owner}) {
				t.Fatalf("expected only %+v at TTL %d, got %+v", owner, ttl, got)
			}
		})
	}
}

func TestRestoreHoldsChallengeWritesAndCleanup(t *testing.T) {
	ctx := t.Context()
	const zone = "example.com"
	cf := cftest.New("token", zone)
	srv := httptest.NewServer(cf)
	t.Cleanup(srv.Close)
	s := ownershipSolver(t, &dnsproviders.Cloudflare{Token: "token", Base: srv.URL + "/client/v4", Client: srv.Client()})
	if _, err := s.write(ctx, "dns", zone, "proof"); err != nil {
		t.Fatal(err)
	}
	if err := s.m.DB.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "dns_guarded_held", []byte("1")) }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write(ctx, "dns", zone, "another"); !errors.Is(err, store.ErrDNSHeld) {
		t.Fatalf("write under hold: %v", err)
	}
	s.cleanup(ctx)
	s.m.cleanupNoted(ctx)
	if len(cf.Records(zone)) != 1 {
		t.Fatal("held cleanup mutated DNS")
	}
	if err := s.m.DB.Update(ctx, func(tx *store.Tx) error { return tx.ResumeDNSWork(ctx) }); err != nil {
		t.Fatal(err)
	}
	s.m.cleanupNoted(ctx)
	if len(cf.Records(zone)) != 0 {
		t.Fatal("confirmed proof still present after resume")
	}
}

func TestRetiredChallengeCannotDeleteIdenticalReplacement(t *testing.T) {
	const zone = "example.com"
	hz := hztest.New("token", zone)
	srv := httptest.NewServer(hz)
	t.Cleanup(srv.Close)
	s := ownershipSolver(t, &dnsproviders.Hetzner{Token: "token", Base: srv.URL + "/v1", Client: srv.Client()})
	if _, err := s.write(t.Context(), "dns", zone, "proof"); err != nil {
		t.Fatal(err)
	}
	s.cleanup(t.Context())
	if len(hz.RRSets(zone)) != 0 {
		t.Fatal("challenge was not removed")
	}
	hz.AddRecord(zone, "_acme-challenge", "TXT", `"proof"`, "", 60)
	s.cleanup(t.Context())
	if len(hz.RRSets(zone)) != 1 {
		t.Fatal("stale cleanup deleted the replacement")
	}
}

func TestCloudflareChallengeCleanupAcceptsNormalizedTXT(t *testing.T) {
	const zone = "example.com"
	cf := cftest.New("token", zone)
	srv := httptest.NewServer(cf)
	t.Cleanup(srv.Close)
	s := ownershipSolver(t, &dnsproviders.Cloudflare{Token: "token", Base: srv.URL + "/client/v4", Client: srv.Client()})
	if _, err := s.write(t.Context(), "dns", zone, "proof"); err != nil {
		t.Fatal(err)
	}
	cf.EditInPlace(zone, s.written[0].ID, func(r *cftest.Record) { r.Content = "proof"; r.TTL = 300 })
	s.cleanup(t.Context())
	if got := cf.Records(zone); len(got) != 0 {
		t.Fatalf("left normalized proof: %+v", got)
	}
}

func TestLostChallengeRetryKeepsConfirmedReceipt(t *testing.T) {
	const zone = "example.com"
	cf := cftest.New("token", zone)
	srv := httptest.NewServer(cf)
	t.Cleanup(srv.Close)
	s := ownershipSolver(t, &dnsproviders.Cloudflare{Token: "token", Base: srv.URL + "/client/v4", Client: srv.Client()})
	if _, err := s.write(t.Context(), "dns", zone, "proof"); err != nil {
		t.Fatal(err)
	}
	first := s.written[0].ID
	cf.LoseWrites = true
	if _, err := s.write(t.Context(), "dns", zone, "proof"); err == nil {
		t.Fatal("expected a lost response")
	}
	cf.LoseWrites = false
	s.m.cleanupNoted(t.Context())
	if got := cf.Records(zone); len(got) != 1 || got[0].ID == first {
		t.Fatalf("expected only the unconfirmed proof: %+v", got)
	}
}
