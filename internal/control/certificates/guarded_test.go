// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"slices"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/rfc2136test"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Any legacy method dispatched through this nil embedded API panics.
type forbiddenLegacy struct{ dnsproviders.RecordAPI }

func TestGuardedDNS01LeavesOwnerAndConcurrentChallenges(t *testing.T) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	const zone = "example.org"
	const name = "_acme-challenge." + zone
	primary, err := rfc2136test.Start("127.0.0.1:0", zone)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	if err := primary.Seed(name + `. 120 IN TXT "owner"`); err != nil {
		t.Fatal(err)
	}
	if err := primary.Seed(name + `. 120 IN TXT "multi" "part"`); err != nil {
		t.Fatal(err)
	}
	api, err := dnsproviders.NewRFC2136(dnsproviders.Credentials{ID: "dns_one", Spec: &resourcev1.DnsProvider{Provider: "rfc2136", Zones: []string{zone}, Rfc2136: &resourcev1.DnsProviderRfc2136{KeyName: "dockwell", Secret: rfc2136test.Secret, Server: primary.Addr}}})
	if err != nil {
		t.Fatal(err)
	}
	zones, err := api.Zones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newSolver := func() *solver {
		return &solver{m: &Manager{DB: db}, providers: map[string]dnsproviders.API{"primary": forbiddenLegacy{}}, guarded: map[string]dnsproviders.Guarded{"primary": api}, zones: map[string][]dnsproviders.Zone{"primary": zones}}
	}
	one, two := newSolver(), newSolver()
	if _, err := one.write(ctx, "primary", zone, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := two.write(ctx, "primary", "*."+zone, "second"); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		live, err := api.Read(ctx, zones[0], name, "TXT")
		want = append([]string{"\x00" + `["multi","part"]`}, want...)
		if err != nil || live.TTL != 120 || !slices.Equal(live.Values, want) {
			t.Fatalf("TXT set: %+v %v", live, err)
		}
	}
	check("first", "owner", "second")
	one.cleanup(ctx)
	check("owner", "second")
	two.cleanup(ctx)
	check("owner")
}
