// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"slices"
	"strings"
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

	// X6: when a more specific child zone (blog.example.com) is later added to
	// from_provider or cloudflare-b, receipts still sitting in z_live must hold,
	// while empty receipts or receipts in the child zone must not fail closed.
	qChild := baseQuery
	qChild.FromZones = []string{"example.com", "blog.example.com"}
	qChild.ProviderZones = map[string][]string{
		"cloudflare":   {"example.com", "blog.example.com"},
		"cloudflare-b": {"example.com", "sub.example.com"},
	}
	childReader := stubZoneRecordReader{
		byRoute: map[string][]store.CloudflareRecord{
			"rt_src_live":  {{RouteID: "rt_src_live", Provider: "cloudflare", ProviderKind: "cloudflare", Zone: "example.com", ZoneID: "z_live"}},
			"rt_src_child": {{RouteID: "rt_src_child", Provider: "cloudflare", ProviderKind: "cloudflare", Zone: "blog.example.com", ZoneID: "z_child"}},
			"rt_src_empty": nil,
			"rt_oth_live":  {{RouteID: "rt_oth_live", Provider: "cloudflare-b", ProviderKind: "cloudflare", Zone: "example.com", ZoneID: "z_live"}},
			"rt_oth_empty": nil,
		},
	}
	resChild := ClassifyZoneRoutes(ctx, childReader, qChild, []ZoneCandidateRoute{
		{RouteID: "rt_src_live", Domain: "blog.example.com", Provider: "cloudflare", Way: direct},
		{RouteID: "rt_src_child", Domain: "a.blog.example.com", Provider: "cloudflare", Way: direct},
		{RouteID: "rt_src_empty", Domain: "b.blog.example.com", Provider: "cloudflare", Way: direct},
		{RouteID: "rt_oth_live", Domain: "sub.example.com", Provider: "cloudflare-b", Way: direct},
		{RouteID: "rt_oth_empty", Domain: "x.sub.example.com", Provider: "cloudflare-b", Way: direct},
	})
	if len(resChild.Unjoined) != 1 || resChild.Unjoined[0].Domain != "blog.example.com" {
		t.Fatalf("X6 from_provider child zone receipt match Unjoined = %+v, want [blog.example.com]", resChild.Unjoined)
	}
	if len(resChild.BlockedOtherConn) != 1 || resChild.BlockedOtherConn[0].Domain != "sub.example.com" {
		t.Fatalf("X6 other-conn child zone receipt match BlockedOtherConn = %+v, want [sub.example.com]", resChild.BlockedOtherConn)
	}
}

func TestMoveDelegationReachedDestinationAndPostSwitchWords(t *testing.T) {
	t.Parallel()
	// X3: unswitched dual_published is false; split, propagation, mixed destination NS, delegated and verified are true.
	base := store.DNSProviderMove{
		Phase:               store.DNSMoveDualPublished,
		DelegationState:     delegationStateSource,
		ExpectedNameservers: []string{"helium.ns.hetzner.de", "hydrogen.ns.hetzner.com"},
		ObservedNameservers: []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"},
	}
	if MoveDelegationReachedDestination(base) {
		t.Fatal("unswitched source delegation should be false")
	}
	for _, tc := range []struct {
		name string
		mod  func(*store.DNSProviderMove)
	}{
		{"split state", func(m *store.DNSProviderMove) { m.DelegationState = delegationStateSplit }},
		{"propagation wait", func(m *store.DNSProviderMove) { m.WaitingOn = WaitingPropagation }},
		{"mixed includes destination NS", func(m *store.DNSProviderMove) {
			m.DelegationState = delegationStateMixed
			m.ObservedNameservers = []string{"ada.ns.cloudflare.com", "HELIUM.NS.HETZNER.DE."}
		}},
		{"delegated phase", func(m *store.DNSProviderMove) { m.Phase = store.DNSMoveDelegated }},
		{"verified phase", func(m *store.DNSProviderMove) { m.Phase = store.DNSMoveVerified }},
	} {
		m := base
		tc.mod(&m)
		if !MoveDelegationReachedDestination(m) {
			t.Fatalf("X3 %s should report delegation reached destination", tc.name)
		}
	}

	// X5: non-joinable post-switch fixes never say "Add it to ... move".
	tunFix := PostSwitchFixSentence(ZoneHoldResult{BlockedTunnel: []ZoneCandidateRoute{{Domain: "t.example.com"}}}, "example.com", "cloudflare", "Hetzner", true, false)
	if !strings.Contains(tunFix, "tunnel") || strings.Contains(tunFix, "Add it to") {
		t.Fatalf("X5 tunnel fix = %q", tunFix)
	}
	otherFix := PostSwitchFixSentence(ZoneHoldResult{BlockedOtherConn: []ZoneCandidateRoute{{Domain: "b.example.com", Provider: "cloudflare-b"}}}, "example.com", "cloudflare", "Hetzner", true, false)
	if !strings.Contains(otherFix, "Publish it through Hetzner") || strings.Contains(otherFix, "Add it to") {
		t.Fatalf("X5 other-conn fix = %q", otherFix)
	}
	cloudFix := PostSwitchFixSentence(ZoneHoldResult{BlockedCloudEntry: []ZoneCandidateRoute{{Domain: "c.example.com"}}}, "example.com", "cloudflare", "Hetzner", true, false)
	if !strings.Contains(cloudFix, "Hetzner Cloud entry") || strings.Contains(cloudFix, "Add it to") {
		t.Fatalf("X5 cloud-entry fix = %q", cloudFix)
	}
	cleanupFix := PostSwitchFixSentence(ZoneHoldResult{BlockedCloudEntry: []ZoneCandidateRoute{{Domain: "c.example.com", CloudEntryCleanup: true}}}, "example.com", "cloudflare", "Hetzner", true, false)
	if !strings.Contains(cleanupFix, "Review its Hetzner Cloud entry cleanup") || strings.Contains(cleanupFix, "Wait") {
		t.Fatalf("E4 cloud-entry cleanup fix = %q", cleanupFix)
	}
	soloFix := PostSwitchFixSentence(ZoneHoldResult{Unjoined: []ZoneCandidateRoute{{Domain: "s.example.com"}}}, "example.com", "cloudflare", "Hetzner", false, false)
	if !strings.Contains(soloFix, "Publish it through Hetzner") || strings.Contains(soloFix, "Add it to") {
		t.Fatalf("X5 standalone fix = %q", soloFix)
	}
}
