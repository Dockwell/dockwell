// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"slices"
	"testing"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
)

// P1: among several connections public DNS points at, renewal picks the pin,
// else, when they hold one zone, the one holding the released records, else the
// first by name. Different zones behind shared nameservers stay ambiguous,
// naming every match.
func TestPickDelegated(t *testing.T) {
	hz := func(name, zoneID string) dnsproviders.ProviderZoneCandidate {
		return dnsproviders.ProviderZoneCandidate{Provider: name, Kind: "hetzner", Zone: "example.com", ZoneID: zoneID}
	}
	other := dnsproviders.ProviderZoneCandidate{Provider: "a-other", Kind: "other", Zone: "example.com", ZoneID: "1001"}
	for _, tc := range []struct {
		name          string
		in            []dnsproviders.ProviderZoneCandidate
		pinned        string
		holding       []string
		want, kind    string
		wantAmbiguous []string
	}{
		{name: "one zone, the first by name", in: []dnsproviders.ProviderZoneCandidate{hz("zeta", "1001"), hz("alpha", "1001")}, want: "alpha", kind: "hetzner"},
		{name: "one zone, the one holding the records", in: []dnsproviders.ProviderZoneCandidate{hz("zeta", "1001"), hz("alpha", "1001")}, holding: []string{"zeta"}, want: "zeta", kind: "hetzner"},
		{name: "one zone, the pin", in: []dnsproviders.ProviderZoneCandidate{hz("zeta", "1001"), hz("alpha", "1001")}, pinned: "zeta", holding: []string{"alpha"}, want: "zeta", kind: "hetzner"},
		{name: "two zones, the pin", in: []dnsproviders.ProviderZoneCandidate{hz("zeta", "1001"), hz("alpha", "5001")}, pinned: "alpha", want: "alpha", kind: "hetzner"},
		{
			name: "two zones", in: []dnsproviders.ProviderZoneCandidate{hz("zeta", "1001"), hz("alpha", "5001"), hz("beta", "1001")}, holding: []string{"zeta"},
			kind: "hetzner", wantAmbiguous: []string{"alpha", "beta", "zeta"},
		},
		{name: "one zone ID at two kinds", in: []dnsproviders.ProviderZoneCandidate{hz("zeta", "1001"), other}, wantAmbiguous: []string{"a-other", "zeta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pickDelegated(slices.Clone(tc.in), tc.pinned, tc.holding)
			if got.provider != tc.want || got.ambiguous != (tc.wantAmbiguous != nil) || !slices.Equal(got.matches, tc.wantAmbiguous) || got.kind != tc.kind {
				t.Fatalf("pickDelegated = %+v", got)
			}
		})
	}
}
