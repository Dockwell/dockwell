// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// ADR 0138, section 8: a move waits on a person or a failure, never on a cache
// timer, and the delegated phase is the coverage alert's.
func TestWhatAMoveWaitsOn(t *testing.T) {
	for _, tc := range []struct {
		phase     string
		code      dockwellv1.DnsMoveDetailCode
		canFinish bool
		want      string
	}{
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, false, WaitingNameservers},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE, false, WaitingDNSSEC},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE, false, WaitingDNSSEC},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT, false, ""},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT, false, ""},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT, false, WaitingPropagation},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING, false, WaitingReturn},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED, false, WaitingDelegation},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER, false, WaitingDelegation},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY, false, WaitingCantRead},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED, false, WaitingCantRead},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_ASSIGNED_NAMESERVERS, false, WaitingDestination},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_HELD, false, WaitingDestination},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE, false, WaitingDestination},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_WAITING_FOR_SERVING_SERVER, false, WaitingServing},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, false, ""},
		{store.DNSMoveDelegated, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS, false, ""},
		{store.DNSMoveDelegated, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE, false, WaitingDestination},
		{store.DNSMoveDelegated, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PROXIED_RECORD_MISSING, false, WaitingDestination},
		{store.DNSMoveVerified, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_QUIET_WAIT, false, ""},
		{store.DNSMoveVerified, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, true, WaitingFinish},
		{store.DNSMoveFinishing, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, true, WaitingFinishCleanup},
		{store.DNSMoveCancelling, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, false, WaitingCancelCleanup},
		{store.DNSMoveReleasing, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, false, WaitingRelease},
	} {
		v := &MoveView{Move: store.DNSProviderMove{Phase: tc.phase}, DetailCode: tc.code, CanFinish: tc.canFinish}
		if got := moveWaitingOn(v); got != tc.want {
			t.Errorf("%s with %s waits on %q, want %q", tc.phase, tc.code, got, tc.want)
		}
	}
}

// What a move waits on keeps when it began while it stays the same, and starts
// again when it changes; waiting on nothing keeps no time.
func TestAWaitKeepsItsStart(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var row store.DNSProviderMove
	waitFrom(&row, WaitingNameservers, t0)
	waitFrom(&row, WaitingNameservers, t0.Add(time.Hour))
	if row.WaitingOn != WaitingNameservers || row.WaitingSince == nil || !row.WaitingSince.Equal(t0) {
		t.Fatalf("the same wait = %q since %v", row.WaitingOn, row.WaitingSince)
	}
	waitFrom(&row, WaitingFinish, t0.Add(2*time.Hour))
	if row.WaitingOn != WaitingFinish || !row.WaitingSince.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("a new wait = %q since %v", row.WaitingOn, row.WaitingSince)
	}
	waitFrom(&row, "", t0.Add(3*time.Hour))
	if row.WaitingOn != "" || row.WaitingSince != nil {
		t.Fatalf("no wait = %q since %v", row.WaitingOn, row.WaitingSince)
	}
	// A6: a start saved while the clock ran ahead counts from now.
	ahead := t0.Add(48 * time.Hour)
	row.WaitingOn, row.WaitingSince = WaitingFinish, &ahead
	waitFrom(&row, WaitingFinish, t0.Add(4*time.Hour))
	if !row.WaitingSince.Equal(t0.Add(4 * time.Hour)) {
		t.Fatalf("a start ahead of the clock = %v", row.WaitingSince)
	}
}

// A1, N1, N6: a reading that can't tell keeps the wait it interrupts for the
// first ten minutes of the stretch, timed from cant_tell_since (never backdated
// across a stop); after ten uninterrupted minutes, the unreadable reading's own
// wait takes over from cant_tell_since whatever the earlier wait was; a
// conclusive reading clears cant_tell_since; cleanup phases always take priority.
func TestAReadingThatCantTellKeepsTheWait(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	view := func(row store.DNSProviderMove, code dockwellv1.DnsMoveDetailCode) *MoveView {
		return &MoveView{Move: row, DetailCode: code}
	}
	noReply := dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY
	dsUnchecked := dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED
	destUnreadable := dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE

	// Brief unreadable blips (< 10 m) keep the interrupted wait and its start.
	row := store.DNSProviderMove{Phase: store.DNSMoveDualPublished}
	waitNext(&row, view(row, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED), t0)
	for _, code := range []dockwellv1.DnsMoveDetailCode{
		noReply,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE,
		dsUnchecked,
		destUnreadable,
	} {
		waitNext(&row, view(row, code), t0.Add(time.Hour))
		if row.WaitingOn != WaitingNameservers || !row.WaitingSince.Equal(t0) || row.CantTellSince == nil || !row.CantTellSince.Equal(t0.Add(time.Hour)) {
			t.Fatalf("%s interrupted the wait: %q since %v (cantTell %v)", code, row.WaitingOn, row.WaitingSince, row.CantTellSince)
		}
	}
	waitNext(&row, view(row, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED), t0.Add(2*time.Hour))
	if row.WaitingOn != WaitingNameservers || !row.WaitingSince.Equal(t0) || row.CantTellSince != nil {
		t.Fatalf("the wait came back changed: %q since %v (cantTell %v)", row.WaitingOn, row.WaitingSince, row.CantTellSince)
	}

	// N1 (b): a destination token revoked for 11 m after a nameservers wait takes
	// over as WaitingDestination counted from when the revocation began.
	revokedAt := t0.Add(3 * time.Hour)
	waitNext(&row, view(row, destUnreadable), revokedAt)
	if row.WaitingOn != WaitingNameservers || !row.WaitingSince.Equal(t0) {
		t.Fatalf("first revoked check took over early: %q since %v", row.WaitingOn, row.WaitingSince)
	}
	waitNext(&row, view(row, destUnreadable), revokedAt.Add(11*time.Minute))
	if row.WaitingOn != WaitingDestination || row.WaitingSince == nil || !row.WaitingSince.Equal(revokedAt) {
		t.Fatalf("revoked token after 11 m = %q since %v, want %q since %v", row.WaitingOn, row.WaitingSince, WaitingDestination, revokedAt)
	}

	// N1 (a) & (d): DS unchecked or SERVFAIL from the very first check (even with
	// DelegationConfirmedAt == nil) takes over as WaitingCantRead after 10 m.
	fresh := store.DNSProviderMove{Phase: store.DNSMoveDualPublished}
	waitNext(&fresh, view(fresh, dsUnchecked), t0)
	if fresh.WaitingOn != "" || fresh.CantTellSince == nil || !fresh.CantTellSince.Equal(t0) {
		t.Fatalf("first DS unchecked = %q (cantTell %v)", fresh.WaitingOn, fresh.CantTellSince)
	}
	waitNext(&fresh, view(fresh, dsUnchecked), t0.Add(5*time.Minute))
	if fresh.WaitingOn != "" {
		t.Fatalf("five minutes DS unchecked = %q", fresh.WaitingOn)
	}
	waitNext(&fresh, view(fresh, dsUnchecked), t0.Add(11*time.Minute))
	if fresh.WaitingOn != WaitingCantRead || fresh.WaitingSince == nil || !fresh.WaitingSince.Equal(t0) {
		t.Fatalf("eleven minutes DS unchecked = %q since %v, want %q since %v", fresh.WaitingOn, fresh.WaitingSince, WaitingCantRead, t0)
	}

	// N1 (c): a first NO_REPLY after a 30 h stop during a quiet period does not
	// backdate the start to DelegationConfirmedAt.
	confirmedLongAgo := t0.Add(-30 * time.Hour)
	quiet := store.DNSProviderMove{Phase: store.DNSMoveVerified, DelegationConfirmedAt: &confirmedLongAgo}
	waitNext(&quiet, view(quiet, noReply), t0)
	if quiet.WaitingOn != "" || quiet.WaitingSince != nil || quiet.CantTellSince == nil || !quiet.CantTellSince.Equal(t0) {
		t.Fatalf("first NO_REPLY after 30 h stop = %q since %v (cantTell %v)", quiet.WaitingOn, quiet.WaitingSince, quiet.CantTellSince)
	}
	waitNext(&quiet, view(quiet, noReply), t0.Add(11*time.Minute))
	if quiet.WaitingOn != WaitingCantRead || quiet.WaitingSince == nil || !quiet.WaitingSince.Equal(t0) {
		t.Fatalf("eleven minutes after boot NO_REPLY = %q since %v, want %q since %v", quiet.WaitingOn, quiet.WaitingSince, WaitingCantRead, t0)
	}

	// N6: cleanup phases always take priority over unreadable delegation readings.
	for _, tc := range []struct {
		phase string
		want  string
	}{
		{store.DNSMoveFinishing, WaitingFinishCleanup},
		{store.DNSMoveCancelling, WaitingCancelCleanup},
		{store.DNSMoveReleasing, WaitingRelease},
	} {
		cleanup := store.DNSProviderMove{Phase: tc.phase, WaitingOn: WaitingFinish, WaitingSince: &t0}
		waitNext(&cleanup, view(cleanup, noReply), t0.Add(time.Minute))
		if cleanup.WaitingOn != tc.want || cleanup.CantTellSince != nil {
			t.Fatalf("cleanup phase %s with NO_REPLY = %q (cantTell %v), want %q", tc.phase, cleanup.WaitingOn, cleanup.CantTellSince, tc.want)
		}
	}
}

// A2, N5: propagation counts toward a stall only once its quiet period ran out,
// and a return wait keeps using the cancel quiet period even across a NO_REPLY
// blip that changes DelegationState to unavailable.
func TestPropagationStallsAfterItsQuietPeriod(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	row := store.DNSProviderMove{WaitingOn: WaitingPropagation, WaitingSince: &t0, QuietSeconds: 3600, CancelQuietSeconds: 7200}
	if got := StallClock(row); !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("after a switch = %v", got)
	}
	row.WaitingOn = WaitingReturn
	row.DelegationState = delegationStateUnavailable
	if got := StallClock(row); !got.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("after a return across an unavailable reading = %v, want +2h", got)
	}
	row.WaitingOn = WaitingNameservers
	if got := StallClock(row); !got.Equal(t0) {
		t.Fatalf("waiting on the registrar = %v", got)
	}
}

// N7: when a nameserver's own host cannot be resolved through public resolvers,
// sideGap treats that as can't tell (known=false) rather than blaming the provider.
func TestSideGapTreatsUnresolvedNameserverAsCantTell(t *testing.T) {
	del := dnsproviders.NewFakeDelegationReader()
	del.AuthFunc = func(ns, name, rrType string) (dnsproviders.AuthoritativeAnswer, error) {
		return dnsproviders.AuthoritativeAnswer{}, fmt.Errorf("%w %s: no address records", dnsproviders.ErrNameserverUnresolved, ns)
	}
	p := &Publisher{Delegation: del}
	expected := []expectedAddr{{server: "srv_1", typ: "A", addr: netip.MustParseAddr("203.0.113.10")}}
	gap, hasGap, known := p.sideGap(t.Context(), "app.example.com", store.DNSMoveSource, "cloudflare", []string{"ada.ns.cloudflare.com"}, expected, false)
	if known || hasGap {
		t.Fatalf("unresolved nameserver = (gap=%+v, hasGap=%v, known=%v), want known=false", gap, hasGap, known)
	}
}

// B5: after delegation returns from a proxied destination to the source,
// moveGaps keeps checking the destination through CancelQuietSeconds + 300 s
// (the proxied record TTL) before stopping destination checks.
func TestMoveGapsChecksProxiedDestinationThroughProxiedTTL(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := t0.Add(2 * time.Minute) // past 60s CancelQuietSeconds, inside 60s + 300s
	del := dnsproviders.NewFakeDelegationReader()
	del.SetAuthoritative("ns1.hetzner.com", "app.example.com", "A", dnsproviders.AuthoritativeAnswer{
		Authoritative: true,
		Addresses:     []string{"203.0.113.10"},
	})
	// Destination (Cloudflare proxied) has stopped answering.
	del.SetAuthoritative("ada.ns.cloudflare.com", "app.example.com", "A", dnsproviders.AuthoritativeAnswer{
		Authoritative: true,
		Addresses:     nil,
	})
	p := &Publisher{
		Delegation: del,
		Now:        func() time.Time { return now },
	}
	ev := &moveEval{
		moveDelegation: moveDelegation{
			delegationState: delegationStateSource,
			observedAt:      now,
		},
		fromNS:       []string{"ns1.hetzner.com"},
		expectedNS:   []string{"ada.ns.cloudflare.com"},
		expected:     []expectedAddr{{server: "srv_1", typ: "A", addr: netip.MustParseAddr("203.0.113.10")}},
		expectedRead: true,
	}
	mc := &moveContext{
		existing: store.DNSProviderMove{
			Domain:             "app.example.com",
			FromProvider:       "hetzner",
			ToProvider:         "cloudflare",
			FromWay:            int32(resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS),
			ToWay:              int32(resourcev1.RouteWay_ROUTE_WAY_PROXY),
			CancelQuietSeconds: 60,
			EverDelegated:      true,
			DestinationSeen:    true,
			SourceReturnedAt:   &t0,
		},
	}
	gaps, known := p.moveGaps(t.Context(), "app.example.com", ev, mc, "hetzner", "cloudflare",
		resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, resourcev1.RouteWay_ROUTE_WAY_PROXY)
	if !known || len(gaps) != 1 || gaps[0].Side != store.DNSMoveDestination {
		t.Fatalf("within proxied cancel TTL: gaps=%+v known=%v, want destination gap", gaps, known)
	}
	// Past 60s + 300s, destination is no longer probed.
	now = t0.Add(7 * time.Minute)
	gaps, known = p.moveGaps(t.Context(), "app.example.com", ev, mc, "hetzner", "cloudflare",
		resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, resourcev1.RouteWay_ROUTE_WAY_PROXY)
	if !known || len(gaps) != 0 {
		t.Fatalf("after proxied cancel TTL: gaps=%+v known=%v, want no gaps", gaps, known)
	}
}

// A move whose route Release DNS management switched to manual DNS before its
// receipts were detached waits on that release, from the first check that saw
// it, so a stuck release raises the stall alert; a release that completed
// meanwhile is left as it is.
func TestAStuckReleaseWaitsOnRelease(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		const domain, routeID = "released.example.com", "rte_released"
		at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		p := &Publisher{
			DB:  db,
			Now: func() time.Time { return at },
			Routes: func(context.Context, *store.Tx) (map[string]*resourcev1.Route, error) {
				return map[string]*resourcev1.Route{routeID: {
					Domain: domain, Fleet: &resourcev1.RouteFleet{},
					Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT},
				}}, nil
			},
		}
		move := store.DNSProviderMove{
			Domain: domain, RouteID: routeID, Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", ToProvider: "hetzner",
			StartChangeID: "chg_start", StartedAt: at.Add(-time.Hour), WaitingOn: WaitingNameservers, WaitingSince: &at,
			Gaps: []store.DNSMoveGap{{Side: store.DNSMoveSource, Provider: "cloudflare", Code: "DNS_MOVE_DETAIL_CODE_AUTH_UNREACHABLE"}},
		}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutDNSProviderMove(ctx, move) }); err != nil {
			t.Fatal(err)
		}
		read := func() store.DNSProviderMove {
			t.Helper()
			var row store.DNSProviderMove
			if err := db.View(ctx, func(tx *store.Tx) error {
				var err error
				row, err = tx.DNSProviderMoveOf(ctx, domain)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return row
		}
		got, err := p.evaluateAndSaveMove(ctx, domain)
		if err != nil || got.Phase != store.DNSMoveReleasing {
			t.Fatalf("a stuck release reads %+v, %v", got, err)
		}
		first := at
		if row := read(); row.WaitingOn != WaitingRelease || !row.WaitingSince.Equal(first) || len(row.Gaps) != 0 || row.Phase != store.DNSMoveDualPublished {
			t.Fatalf("a stuck release saved %q since %v, gaps %+v, phase %s", row.WaitingOn, row.WaitingSince, row.Gaps, row.Phase)
		}
		at = at.Add(25 * time.Hour)
		if _, err := p.evaluateAndSaveMove(ctx, domain); err != nil {
			t.Fatal(err)
		}
		if row := read(); !row.WaitingSince.Equal(first) {
			t.Fatalf("a day on, the release waits since %v", row.WaitingSince)
		}
		// The release completes: the row is left as the release left it.
		done := read()
		done.Phase, done.EndChangeID = store.DNSMoveCancelled, "chg_release"
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutDNSProviderMove(ctx, done) }); err != nil {
			t.Fatal(err)
		}
		if got, err := p.evaluateAndSaveMove(ctx, domain); err != nil || got.Phase != store.DNSMoveCancelled {
			t.Fatalf("a completed release reads %+v, %v", got, err)
		}
	})
}
