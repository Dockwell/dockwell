// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

type countingZonesAPI struct {
	dnsproviders.RecordAPI
	calls *atomic.Int32
	fail  *atomic.Bool
}

func (a countingZonesAPI) Zones(ctx context.Context) ([]dnsproviders.Zone, error) {
	a.calls.Add(1)
	if a.fail.Load() {
		return nil, errors.New("token revoked")
	}
	return a.RecordAPI.Zones(ctx)
}

// W5: Publisher.ZoneIDOf caches failed provider zone lookups briefly per token
// fingerprint so repeated polls do not hammer a dead token, and invalidates
// immediately when the operator replaces the token in DNS connections.
func TestPublisherZoneIDOfNegativeCache(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, nil)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	s.pub.Now = func() time.Time { return now }

	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	origCF := s.provs.Cloudflare
	s.provs.Cloudflare = func(token string) dnsproviders.API {
		return countingZonesAPI{
			RecordAPI: origCF(token).(dnsproviders.RecordAPI),
			calls:     &calls,
			fail:      &fail,
		}
	}

	s.saveProvider(t, "", "cloudflare-b", dnsprovider.Cloudflare, "dead-token-1", []string{"example.com"})

	// First failed lookup calls Zones() once; immediate repeat hits negative cache.
	if _, err := s.pub.ZoneIDOf(t.Context(), "cloudflare-b", "example.com"); err == nil {
		t.Fatal("first ZoneIDOf succeeded on failing API, want error")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Zones() calls after first error = %d, want 1", got)
	}
	if _, err := s.pub.ZoneIDOf(t.Context(), "cloudflare-b", "example.com"); err == nil {
		t.Fatal("second ZoneIDOf succeeded on cached error, want error")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Zones() calls after cached error = %d, want 1 (negative cache hit)", got)
	}

	// Replacing the token invalidates the negative cache immediately without waiting 30 s.
	fail.Store(false)
	s.saveProvider(t, "", "cloudflare-b", dnsprovider.Cloudflare, testCFToken, []string{"example.com"})
	zid, err := s.pub.ZoneIDOf(t.Context(), "cloudflare-b", "example.com")
	if err != nil || zid == "" {
		t.Fatalf("ZoneIDOf after replacing token = (%q, %v), want live zone ID", zid, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("Zones() calls after token replacement = %d, want 2", got)
	}

	// After a failure, advancing past the 30 s negative TTL retries live.
	fail.Store(true)
	s.saveProvider(t, "", "cloudflare-b", dnsprovider.Cloudflare, "dead-token-2", []string{"example.com"})
	if _, err := s.pub.ZoneIDOf(t.Context(), "cloudflare-b", "example.com"); err == nil {
		t.Fatal("expected error with dead-token-2")
	}
	beforeRetry := calls.Load()
	now = now.Add(31 * time.Second)
	if _, err := s.pub.ZoneIDOf(t.Context(), "cloudflare-b", "example.com"); err == nil {
		t.Fatal("expected error after TTL expiry")
	}
	if got := calls.Load(); got != beforeRetry+1 {
		t.Fatalf("Zones() calls after TTL expiry = %d, want %d", got, beforeRetry+1)
	}
}

// W6: when to_provider does not hold the certificate's zone, FollowSharedCertificateProof
// falls back to proving at the certificate's source provider, so BatchCertificateRenewal
// reports certSrc (not toProvider) alongside DESTINATION_UNAVAILABLE and HandedOff=false.
func TestBatchCertificateRenewalDestinationUnavailableNamesSourceProvider(t *testing.T) {
	t.Parallel()
	s := newHetznerStand(t, nil)
	s.saveProvider(t, "", "cloudflare", dnsprovider.Cloudflare, testCFToken, []string{"example.com"})
	s.saveProvider(t, "", "hetzner", dnsprovider.Hetzner, testHZToken, []string{"example.org"})

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cert := publish.ZoneCertificate{
		ID:   "crt_wild",
		Name: "example-wild",
		Spec: &resourcev1.DnsCertificate{
			Domains:     []string{"*.example.com"},
			DnsProvider: "cloudflare",
		},
	}
	bv := &publish.BatchView{
		Batch: store.DNSMoveBatch{
			ID:               "dmb_1",
			Zone:             "example.com",
			FromProvider:     "cloudflare",
			FromProviderKind: dnsprovider.Cloudflare,
			ToProvider:       "hetzner",
			ToProviderKind:   dnsprovider.Hetzner,
		},
		Phase: store.DNSMoveVerified,
		Members: []*publish.MoveView{{
			Move: store.DNSProviderMove{
				Domain:                "app.example.com",
				Phase:                 store.DNSMoveVerified,
				DelegationState:       "destination",
				ConfirmedState:        "destination",
				DelegationConfirmedAt: &now,
				CheckedAt:             &now,
			},
		}},
	}
	mr, err := s.pub.BatchCertificateRenewal(t.Context(), bv, cert)
	if err != nil || mr == nil {
		t.Fatalf("BatchCertificateRenewal = (%+v, %v)", mr, err)
	}
	if mr.Provider != "cloudflare" || mr.ProviderKind != dnsprovider.Cloudflare || mr.HandedOff ||
		mr.Reason != dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE {
		t.Fatalf("BatchCertificateRenewal = %+v, want Provider=cloudflare HandedOff=false Reason=DESTINATION_UNAVAILABLE", mr)
	}
}
