// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"slices"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/store"
)

type stubZoneRecordReader struct {
	byRoute map[string][]store.CloudflareRecord
	errFor  map[string]error
}

func (s stubZoneRecordReader) CloudflareRecordsOf(_ context.Context, routeID string) ([]store.CloudflareRecord, error) {
	if err, ok := s.errFor[routeID]; ok {
		return nil, err
	}
	return s.byRoute[routeID], nil
}

func TestClassifyZoneRoutesSecondConnectionAndFailClosed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	direct := resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
	reader := stubZoneRecordReader{
		byRoute: map[string][]store.CloudflareRecord{
			"rt_app":      {{RouteID: "rt_app", Provider: "cloudflare", ProviderKind: "cloudflare", Zone: "example.com", ZoneID: "z_live"}},
			"rt_same":     {{RouteID: "rt_same", Provider: "cloudflare-b", ProviderKind: "cloudflare", Zone: "example.com", ZoneID: "z_live"}},
			"rt_otheracc": {{RouteID: "rt_otheracc", Provider: "cloudflare-other", ProviderKind: "cloudflare", Zone: "example.com", ZoneID: "z_separate"}},
			"rt_norec":    nil,
			"rt_hz2":      nil,
		},
	}

	baseQuery := ZoneHoldQuery{
		Zone:             "example.com",
		FromProvider:     "cloudflare",
		FromProviderKind: "cloudflare",
		FromZoneID:       "z_live",
		ToProvider:       "hetzner",
		FromZones:        []string{"example.com"},
		Excluded:         map[string]bool{"app.example.com": true},
		ProviderZones: map[string][]string{
			"cloudflare":       {"example.com"},
			"cloudflare-b":     {"example.com"},
			"cloudflare-other": {"example.com"},
			"hetzner":          {"example.com"},
			"hetzner-b":        {"example.com"},
		},
		ProviderKinds: map[string]string{
			"cloudflare":       "cloudflare",
			"cloudflare-b":     "cloudflare",
			"cloudflare-other": "cloudflare",
			"hetzner":          "hetzner",
			"hetzner-b":        "hetzner",
		},
	}

	candidates := []ZoneCandidateRoute{
		{RouteID: "rt_app", Domain: "app.example.com", Provider: "cloudflare", Way: direct},
		// Same Cloudflare zone ID via second connection -> must hold.
		{RouteID: "rt_same", Domain: "blog.example.com", Provider: "cloudflare-b", Way: direct},
		// Separate Cloudflare account's copy of example.com (different zone ID) -> must NOT hold.
		{RouteID: "rt_otheracc", Domain: "copy.example.com", Provider: "cloudflare-other", Way: direct},
		// Same provider kind without receipts yet -> fail closed and hold.
		{RouteID: "rt_norec", Domain: "new.example.com", Provider: "cloudflare-b", Way: direct},
		// Unrelated provider kind (Hetzner) without receipts yet -> must NOT hold.
		{RouteID: "rt_hz2", Domain: "hz2.example.com", Provider: "hetzner-b", Way: direct},
		// Destination provider -> must NOT hold.
		{RouteID: "rt_dst", Domain: "moved.example.com", Provider: "hetzner", Way: direct},
	}

	res := ClassifyZoneRoutes(ctx, reader, baseQuery, candidates)
	if res.RecordsUnreadable {
		t.Fatalf("unexpected RecordsUnreadable: %+v", res)
	}
	var got []string
	for _, r := range res.BlockedOtherConn {
		got = append(got, r.Domain)
	}
	want := []string{"blog.example.com", "new.example.com"}
	if !slices.Equal(got, want) {
		t.Fatalf("BlockedOtherConn = %v, want %v", got, want)
	}
	if SingleOtherConnection(res.BlockedOtherConn) != "cloudflare-b" {
		t.Fatalf("SingleOtherConnection = %q, want cloudflare-b", SingleOtherConnection(res.BlockedOtherConn))
	}

	// Empty FromZoneID resolves from AnchorRouteIDs; when anchor has no receipts either, fails closed.
	qAnchor := baseQuery
	qAnchor.FromZoneID = ""
	qAnchor.AnchorRouteIDs = []string{"rt_app"}
	resAnchor := ClassifyZoneRoutes(ctx, reader, qAnchor, candidates)
	var gotAnchor []string
	for _, r := range resAnchor.BlockedOtherConn {
		gotAnchor = append(gotAnchor, r.Domain)
	}
	if !slices.Equal(gotAnchor, want) {
		t.Fatalf("anchor-resolved BlockedOtherConn = %v, want %v", gotAnchor, want)
	}

	qUnknown := baseQuery
	qUnknown.FromZoneID = ""
	qUnknown.AnchorRouteIDs = []string{"rt_norec"}
	resUnknown := ClassifyZoneRoutes(ctx, reader, qUnknown, []ZoneCandidateRoute{
		{RouteID: "rt_otheracc", Domain: "copy.example.com", Provider: "cloudflare-other", Way: direct},
	})
	if len(resUnknown.BlockedOtherConn) != 1 || resUnknown.BlockedOtherConn[0].Domain != "copy.example.com" {
		t.Fatalf("empty FromZoneID must fail closed: %+v", resUnknown)
	}

	// Receipt storage read failure sets RecordsUnreadable and holds.
	errReader := stubZoneRecordReader{
		byRoute: reader.byRoute,
		errFor:  map[string]error{"rt_same": errors.New("db unavailable")},
	}
	resErr := ClassifyZoneRoutes(ctx, errReader, baseQuery, []ZoneCandidateRoute{
		{RouteID: "rt_same", Domain: "blog.example.com", Provider: "cloudflare-b", Way: direct},
	})
	if !resErr.RecordsUnreadable || !resErr.HasHold() {
		t.Fatalf("receipt read error must set RecordsUnreadable and hold: %+v", resErr)
	}
}
