// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/vishvananda/netlink"
	"google.golang.org/protobuf/proto"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

// Each kind of range conflict names what conflicts in fields of its own, and keeps
// the words the CLI and older panels show (#1041).
func TestARangeConflictNamesWhatConflicts(t *testing.T) {
	fleet := netip.MustParsePrefix("10.233.255.192/26")
	_, overlapping, _ := net.ParseCIDR("10.233.255.0/24")
	rule := netlink.NewRule()
	rule.Priority, rule.Table, rule.Dst = 100, 100, overlapping
	cases := []struct {
		name  string
		in    inventory
		want  *dockwellv1.FleetRangeConflict
		words string
	}{
		{
			name: "Docker network",
			in: inventory{networks: []docker.Network{{
				ID: "4f1c9a", Name: "shop", IPAM: docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.233.255.0/24"}}},
			}}},
			want: &dockwellv1.FleetRangeConflict{
				Range: "10.233.255.192/26", Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_DOCKER_NETWORK,
				Name: "shop", NetworkId: "4f1c9a",
			},
			words: "fleet range 10.233.255.192/26 conflicts with Docker network shop. Use a fleet range outside that policy or move the conflicting rule or route",
		},
		{
			name: "host route",
			in:   inventory{routes: []netlink.Route{{Dst: overlapping, Table: 254}}},
			want: &dockwellv1.FleetRangeConflict{
				Range: "10.233.255.192/26", Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_ROUTE,
				Name: "10.233.255.0/24", Table: 254,
			},
			words: "fleet range 10.233.255.192/26 conflicts with host route 10.233.255.0/24 in table 254. Use a fleet range outside that policy or move the conflicting rule or route",
		},
		{
			name: "a route in the fleet table",
			in:   inventory{routes: []netlink.Route{{Table: routeTable}}},
			want: &dockwellv1.FleetRangeConflict{
				Range: "10.233.255.192/26", Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_FLEET_TABLE_ROUTE,
				Table: routeTable,
			},
			words: "fleet range 10.233.255.192/26 conflicts with an unowned route in table 24629. Use a fleet range outside that policy or move the conflicting rule or route",
		},
		{
			name: "policy rule",
			in:   inventory{rules: []netlink.Rule{*rule}},
			want: &dockwellv1.FleetRangeConflict{
				Range: "10.233.255.192/26", Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_RULE,
				Name: "100", Table: 100,
			},
			words: "fleet range 10.233.255.192/26 conflicts with " + rule.String() + ". Use a fleet range outside that policy or move the conflicting rule or route",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := (&Kernel{}).checkRangeConflicts(c.in, fleet)
			if err == nil || err.Error() != c.words {
				t.Fatalf("the conflict said %v, want %q", err, c.words)
			}
			got := conflictsOf([]error{err})
			if len(got) != 1 || !proto.Equal(got[0], c.want) {
				t.Errorf("the conflict was %v, want %v", got, c.want)
			}
		})
	}
	if err := (&Kernel{}).checkRangeConflicts(inventory{}, fleet); err != nil {
		t.Errorf("an empty host conflicted: %v", err)
	}
}

// A range conflict reaches each target with its code and what conflicts: its own
// range's, or the first, as one conflict stops every range on the server. A
// failure to install the routes, with nothing that conflicts, keeps its words alone.
func TestARangeConflictReachesEachTargetWithItsCode(t *testing.T) {
	own := &dockwellv1.FleetRangeConflict{Range: "10.233.255.192/26", Name: "shop"}
	first := &dockwellv1.FleetRangeConflict{Range: "10.112.15.192/26", Name: "cache"}
	k := &Kernel{rangeProblem: "two ranges conflict", rangeConflicts: []*dockwellv1.FleetRangeConflict{first, own}}
	targets := []Target{{Address: "10.233.255.193", Service: "web"}, {Address: "10.120.0.1", Service: "api"}}
	got, err := k.Status(t.Context(), targets)
	if err != nil {
		t.Fatal(err)
	}
	conflict := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_RANGE_CONFLICT
	if len(got) != 2 || got[0].Reason != conflict || got[0].Conflict != own || got[1].Reason != conflict || got[1].Conflict != first ||
		got[0].Problem != k.rangeProblem || got[0].Stamped {
		t.Fatalf("a range conflict read as %+v", got)
	}

	// A drain on a server whose range conflicts says the conflict, not the fence.
	k.rangeConflicts = []*dockwellv1.FleetRangeConflict{own}
	got, err = k.Status(t.Context(), []Target{{Address: "10.233.255.193", Service: "web", Draining: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Reason != conflict || got[0].Conflict != own {
		t.Fatalf("a drain with a range conflict read as %+v", got)
	}

	k.rangeConflicts = nil
	k.rangeProblem = "the fleet range's routes could not be installed"
	got, err = k.Status(t.Context(), targets[:1])
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED || got[0].Conflict != nil || got[0].Problem != k.rangeProblem {
		t.Fatalf("a failed install read as %+v", got)
	}
}

// Conflicts join in any order and come out sorted by range, leaving other errors.
func TestConflictsOfSortsByRange(t *testing.T) {
	b := describeConflict(netip.MustParsePrefix("10.233.255.192/26"), "Docker network shop", &dockwellv1.FleetRangeConflict{Name: "shop"})
	a := describeConflict(netip.MustParsePrefix("10.112.15.192/26"), "Docker network cache", &dockwellv1.FleetRangeConflict{Name: "cache"})
	got := conflictsOf([]error{b, net.ErrClosed, a})
	if len(got) != 2 || got[0].GetName() != "cache" || got[1].GetName() != "shop" {
		t.Errorf("the conflicts came out as %v", got)
	}
	if conflictFor(nil, "10.233.255.193") != nil {
		t.Error("no conflicts gave one")
	}
}

// What sync finds of its ranges reaches Status: a conflict with its code and its
// parts, an install failure in words alone, and a clean sync clears both (#1041's
// review, M1).
func TestSyncNotesWhatItFoundOfItsRanges(t *testing.T) {
	target := Target{Address: "10.233.255.193", Service: "web"}
	statusOf := func(k *Kernel) Status {
		t.Helper()
		got, err := k.Status(t.Context(), []Target{target})
		if err != nil || len(got) != 1 {
			t.Fatalf("status: %v, %v", got, err)
		}
		return got[0]
	}
	shop := &dockwellv1.FleetRangeConflict{Kind: dockwellv1.FleetRangeConflictKind_FLEET_RANGE_CONFLICT_KIND_DOCKER_NETWORK, Name: "shop"}
	conflict := describeConflict(netip.MustParsePrefix("10.233.255.192/26"), "Docker network shop", shop)
	k := &Kernel{}

	k.noteRanges([]error{conflict}, nil)
	got := statusOf(k)
	if got.Problem != conflict.Error() || got.Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_RANGE_CONFLICT ||
		!proto.Equal(got.Conflict, shop) {
		t.Fatalf("a conflict read as %+v", got)
	}

	k.noteRanges(nil, nil)
	if got := statusOf(k); got.Problem != "" || got.Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED || got.Conflict != nil ||
		k.rangeConflicts != nil {
		t.Fatalf("a clean sync left %+v, with %v kept", got, k.rangeConflicts)
	}

	k.noteRanges([]error{conflict}, nil)
	k.noteRanges(nil, errors.New("the fleet range's route could not be added"))
	got = statusOf(k)
	if got.Problem != "the fleet range's route could not be added" || got.Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED || got.Conflict != nil ||
		k.rangeConflicts != nil {
		t.Fatalf("an install failure after a conflict read as %+v", got)
	}

	k.noteRanges(nil, nil)
	if got := statusOf(k); got.Problem != "" || got.Conflict != nil {
		t.Fatalf("a clean sync after an install failure left %+v", got)
	}
}
