// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/store"
)

func TestDNSSECWaitSurvivesAnUnreadableDSProbeAndRestartsAfterAGap(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	row := store.DNSProviderMove{StartedAt: start}
	probe := moveDelegation{
		observedAt: start, delegationState: delegationStateSource,
		ds: dnsproviders.DelegationResult{ParentState: dnsproviders.DelegationAgreed, ParentTTL: 15, DSPresent: true, ParentDSTTL: 60},
	}
	saveDSObservation(&row, probe)
	step := func(at time.Duration, unchecked bool) {
		probe.observedAt = start.Add(at)
		probe.ds.DSPresent, probe.ds.ParentDSTTL, probe.ds.DSRecursiveUnchecked = false, 0, unchecked
		saveDSObservation(&row, probe)
	}
	step(time.Second, false)
	step(30*time.Second, true)
	code, _ := dnssecStatus(row, probe, 0)
	if code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED {
		t.Fatalf("unreadable DS code = %s", code)
	}
	step(61*time.Second, false)
	code, _ = dnssecStatus(row, probe, 0)
	if code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE {
		t.Fatalf("a short DS outage held the deadline: %s", code)
	}

	// NS observations kept succeeding during the DS outage.
	step(3*time.Minute, true)
	step(4*time.Minute, false)
	code, deadline := dnssecStatus(row, probe, 0)
	if code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT || deadline == nil ||
		!deadline.Equal(start.Add(4*time.Minute+defaultQuietPeriod)) {
		t.Fatalf("deadline after a blind DS stretch: %s, %v", code, deadline)
	}
}

func TestNameserverInstructionsWaitForDSCacheExpiry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unreadable bool
		signed     bool
		dsTTL      uint32
		wait       time.Duration
	}{
		{name: "confirmed unsigned"},
		{name: "unknown signing with continuous DS absence"},
		{name: "unreadable DS without a positive answer", unreadable: true, wait: defaultQuietPeriod},
		{name: "unknown signing with a previous DS answer", dsTTL: 360, wait: 6 * time.Minute},
		{name: "known signing off with a previous DS answer", dsTTL: 360, wait: 6 * time.Minute},
		{name: "signed", signed: true, dsTTL: 360, wait: 6 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			at := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
			row := store.DNSProviderMove{StartedAt: at}
			check := moveDelegation{
				observedAt: at, delegationState: delegationStateSource,
				ds: dnsproviders.DelegationResult{ParentState: dnsproviders.DelegationAgreed, ParentTTL: 300},
			}
			if tc.dsTTL != 0 {
				positive := check
				positive.ds.DSPresent, positive.ds.DSTTL, positive.ds.ParentDSTTL = true, tc.dsTTL, tc.dsTTL
				if got := nameserverDNSSECStatus(row, positive, 0, tc.signed); got != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE {
					t.Fatalf("positive DS: %s", got)
				}
				saveDSObservation(&row, positive)
			}
			unreadable := check
			unreadable.ds.DSRecursiveUnchecked = true
			if got := nameserverDNSSECStatus(row, unreadable, 0, tc.signed); got != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED {
				t.Fatalf("unreadable DS: %s", got)
			}
			if tc.unreadable {
				saveDSObservation(&row, unreadable)
			}
			want := dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
			if tc.wait > 0 {
				want = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT
			}
			if tc.signed {
				want = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT
			}
			if got := nameserverDNSSECStatus(row, check, 0, tc.signed); got != want {
				t.Fatalf("first confirmed absence: got %s, want %s", got, want)
			}
			saveDSObservation(&row, check)
			at = at.Add(tc.wait)
			// Periodic checks keep the cache wait anchored to the initial absence.
			last := at.Add(-time.Minute)
			row.DSConfirmedAt = &last
			check.observedAt = at
			ready := dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
			if tc.signed {
				ready = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE
			}
			if got := nameserverDNSSECStatus(row, check, 0, tc.signed); got != ready {
				t.Fatalf("at deadline: got %s, want %s", got, ready)
			}
		})
	}
}

func TestNameserverInstructionsWaitAfterADSGapWithSigningOff(t *testing.T) {
	t.Parallel()
	const unchecked = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED
	const waiting = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT
	start := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	now := start.Add(moveObservationGap + time.Second)
	p := &Publisher{}
	row := store.DNSProviderMove{
		Phase: store.DNSMoveDualPublished, StartedAt: start, DelegationState: delegationStateSource,
		DelegationConfirmedAt: &now, DSConfirmedAt: &start, DSClearedAt: &start,
	}
	if got := p.moveViewFromRow(now, row).DetailCode; got != unchecked {
		t.Fatalf("a stale DS observation exposed nameserver instructions: %s", got)
	}
	check := moveDelegation{
		observedAt: now, delegationState: delegationStateSource,
		ds: dnsproviders.DelegationResult{ParentState: dnsproviders.DelegationAgreed, ParentTTL: 300},
	}
	if got := nameserverDNSSECStatus(row, check, 0, false); got != waiting {
		t.Fatalf("first conclusive absence after the gap: %s", got)
	}
	saveDSObservation(&row, check)
	row.DetailCode = DetailCodeToString(waiting)
	view := p.moveViewFromRow(now, row)
	if view.DNSSECReadyAt == nil || !view.DNSSECReadyAt.Equal(now.Add(defaultQuietPeriod)) {
		t.Fatalf("DS wait after a gap: %v", view.DNSSECReadyAt)
	}
}
