// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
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
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING, false, WaitingPropagation},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED, false, WaitingDelegation},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER, false, WaitingDelegation},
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

// A1: a public DNS reading that can't tell keeps the wait it interrupts, its
// start and its kind; a move that waited on nothing waits on it once it has
// lasted ten minutes, from the last conclusive reading; and an answer that
// shows how the move stands takes over.
func TestAReadingThatCantTellKeepsTheWait(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	view := func(row store.DNSProviderMove, code dockwellv1.DnsMoveDetailCode) *MoveView {
		return &MoveView{Move: row, DetailCode: code}
	}
	noReply := dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY
	row := store.DNSProviderMove{Phase: store.DNSMoveDualPublished}
	waitNext(&row, view(row, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED), t0)
	for _, code := range []dockwellv1.DnsMoveDetailCode{
		noReply,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE,
	} {
		waitNext(&row, view(row, code), t0.Add(time.Hour))
		if row.WaitingOn != WaitingNameservers || !row.WaitingSince.Equal(t0) {
			t.Fatalf("%s interrupted the wait: %q since %v", code, row.WaitingOn, row.WaitingSince)
		}
	}
	waitNext(&row, view(row, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED), t0.Add(2*time.Hour))
	if row.WaitingOn != WaitingNameservers || !row.WaitingSince.Equal(t0) {
		t.Fatalf("the wait came back changed: %q since %v", row.WaitingOn, row.WaitingSince)
	}

	quiet := store.DNSProviderMove{Phase: store.DNSMoveVerified, DelegationConfirmedAt: &t0}
	waitNext(&quiet, view(quiet, noReply), t0.Add(5*time.Minute))
	if quiet.WaitingOn != "" {
		t.Fatalf("five minutes without a reading = %q", quiet.WaitingOn)
	}
	waitNext(&quiet, view(quiet, noReply), t0.Add(11*time.Minute))
	if quiet.WaitingOn != WaitingDelegation || !quiet.WaitingSince.Equal(t0) {
		t.Fatalf("eleven minutes without a reading = %q since %v", quiet.WaitingOn, quiet.WaitingSince)
	}
}

// A2: propagation counts toward a stall only once the quiet period it is ran
// out, the cancel quiet period after a return.
func TestPropagationStallsAfterItsQuietPeriod(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	row := store.DNSProviderMove{WaitingOn: WaitingPropagation, WaitingSince: &t0, QuietSeconds: 3600, CancelQuietSeconds: 7200}
	if got := StallClock(row); !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("after a switch = %v", got)
	}
	row.DelegationState = delegationStateReturning
	if got := StallClock(row); !got.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("after a return = %v", got)
	}
	row.WaitingOn = WaitingNameservers
	if got := StallClock(row); !got.Equal(t0) {
		t.Fatalf("waiting on the registrar = %v", got)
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
