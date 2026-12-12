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
