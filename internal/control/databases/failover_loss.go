// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"fmt"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/database"
)

const recentFailoverGrants = 16

type failoverGrantTiming struct {
	nonce [16]byte
	sent  int64
	at    time.Time
}

type failoverRenewalTiming struct {
	generation uint64
	grants     []failoverGrantTiming
}

// record dates a renewal against an earlier grant the primary confirms it
// received within FailoverRenewTimeout. The earlier control timestamp plus the
// primary's elapsed send time bounds even a delayed request. The loss formula
// allows for the earlier round trip and never depends on either wall clock.
func (r *failoverRenewalTiming) record(now time.Time, renew *agentv1.DatabaseLeaseRenew) (sentAt time.Time, timed bool) {
	if r.generation != renew.GetGeneration() {
		*r = failoverRenewalTiming{generation: renew.GetGeneration()}
	}
	sent := renew.GetSentBoottimeMs()
	if renew.SentBoottimeMs == nil || sent < 0 || len(renew.GetNonce()) != 16 {
		return now, false
	}
	sentAt = now
	if ack := renew.GetAcknowledgedGrantNonce(); len(ack) == 16 {
		for i := len(r.grants) - 1; i >= 0; i-- {
			prior := r.grants[i]
			if prior.nonce != [16]byte(ack) {
				continue
			}
			// Stay within a lease window of the anchor. Later samples can
			// only get a numeric bound once a fresh grant is acknowledged.
			if delta := sent - prior.sent; delta > 0 && delta <= database.FailoverLeaseDuration.Milliseconds() {
				if estimate := prior.at.Add(time.Duration(delta)*time.Millisecond + time.Millisecond); estimate.Before(now) {
					sentAt = estimate
				}
				timed = true
			}
			break
		}
	}
	if len(r.grants) == recentFailoverGrants {
		copy(r.grants, r.grants[1:])
		r.grants = r.grants[:recentFailoverGrants-1]
	}
	r.grants = append(r.grants, failoverGrantTiming{nonce: [16]byte(renew.GetNonce()), sent: sent, at: now})
	return sentAt, timed
}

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

func failoverLossBoundSeconds(sampleAt, latestGrant time.Time) int64 {
	// The fencing barrier includes the lease's clock margin. Allow one
	// renewal round trip for uncertainty in the covered sample's time.
	latestExpiry := latestGrant.Add(failoverBarrierDuration + database.FailoverRenewTimeout)
	window := max(0, latestExpiry.Sub(sampleAt))
	return int64((window + time.Second - 1) / time.Second)
}

func asyncFailoverLossDetail(bound *int64) string {
	if bound == nil {
		return "Recent writes may have been lost. Dockwell could not bound the loss window."
	}
	return fmt.Sprintf("Up to %d s of recent writes may have been lost.", *bound)
}
