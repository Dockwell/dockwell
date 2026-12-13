// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/store"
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
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT, false, WaitingDelegation},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER, false, WaitingDelegation},
		{store.DNSMoveDualPublished, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_ASSIGNED_NAMESERVERS, false, WaitingDestination},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_HELD, false, WaitingDestination},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE, false, WaitingDestination},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_WAITING_FOR_SERVING_SERVER, false, WaitingServing},
		{store.DNSMovePlanned, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, false, ""},
		{store.DNSMoveDelegated, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS, false, ""},
		{store.DNSMoveVerified, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_QUIET_WAIT, false, ""},
		{store.DNSMoveVerified, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, true, WaitingFinish},
		{store.DNSMoveFinishing, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, true, WaitingFinishCleanup},
		{store.DNSMoveCancelling, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, false, WaitingCancelCleanup},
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
}
