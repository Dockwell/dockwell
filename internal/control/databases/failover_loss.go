// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"fmt"
	"time"

	"github.com/dockwell/dockwell/internal/database"
)

// latestFailoverGrant returns an upper estimate on the control server's clock.
// A standby with no grant in memory could have granted just before it restarted.
func latestFailoverGrant(controlGrant, witnessAt time.Time, peerGrantAgeMS, peerUptimeMS int64) time.Time {
	ageMS := peerGrantAgeMS
	if ageMS < 0 {
		ageMS = max(0, peerUptimeMS)
	}
	peerGrant := witnessAt.Add(-time.Duration(ageMS) * time.Millisecond)
	if peerGrant.After(controlGrant) {
		return peerGrant
	}
	return controlGrant
}

func failoverLossBoundSeconds(lagSeconds int64, sampleAt, latestGrant time.Time) int64 {
	// Use the same clock allowance as the fencing barrier. The age on the
	// primary's last renewal excludes the time it took to reach control.
	latestExpiry := latestGrant.Add(failoverBarrierDuration + database.FailoverRenewTimeout)
	window := max(0, latestExpiry.Sub(sampleAt))
	return lagSeconds + int64((window+time.Second-1)/time.Second)
}

func asyncFailoverLossDetail(bound *int64) string {
	if bound == nil {
		return "Recent writes may have been lost. Dockwell could not bound the loss window."
	}
	return fmt.Sprintf("Up to %d s of recent writes may have been lost.", *bound)
}
