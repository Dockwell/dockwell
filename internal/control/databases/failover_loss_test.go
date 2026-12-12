// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

func TestFailoverLossBoundUsesTheLatestPossibleGrant(t *testing.T) {
	sample := time.Now()
	for _, tc := range []struct {
		name         string
		controlGrant time.Time
		witnessAt    time.Time
		peerGrantAge int64
		peerUptime   int64
		want         int64
	}{
		{"control granted last", sample.Add(4 * time.Second), sample.Add(50 * time.Second), 49_000, 120_000, 44},
		{"standby renewed later", sample.Add(4 * time.Second), sample.Add(50 * time.Second), 39_501, 120_000, 51},
		{"peer grant unknown after restart", sample.Add(4 * time.Second), sample.Add(50 * time.Second), -1, 36_000, 54},
		{"peer grant and uptime unknown", sample.Add(4 * time.Second), sample.Add(50 * time.Second), -1, -1, 90},
		{"sample after the last grant", sample.Add(-2 * time.Second), sample.Add(50 * time.Second), 53_000, 120_000, 38},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := latestFailoverGrant(tc.controlGrant, tc.witnessAt, tc.peerGrantAge, tc.peerUptime)
			if got := failoverLossBoundSeconds(3, sample, grant); got != tc.want {
				t.Fatalf("write-loss bound = %d s, want %d s", got, tc.want)
			}
		})
	}
}

func TestCacheLossWindowRequiresACoveredPositionOnTheSameStream(t *testing.T) {
	first := time.Now()
	telemetry := engineLagTelemetry{caches: []failoverCacheSample{
		{at: first, reading: &agentv1.DatabaseLeaseRenew{CacheReplId: "before-restart", CachePrimaryOffset: new(int64(10))}},
		{at: first.Add(time.Second), reading: &agentv1.DatabaseLeaseRenew{CacheReplId: "current", CachePrimaryOffset: new(int64(25))}},
		{at: first.Add(2 * time.Second), reading: &agentv1.DatabaseLeaseRenew{CacheReplId: "current", CachePrimaryOffset: new(int64(50))}},
	}}
	if got := telemetry.coveredCacheSampleAt("30", "current"); !got.Equal(first.Add(time.Second)) {
		t.Fatalf("coverage was proved at %v, want %v", got, first.Add(time.Second))
	}
	if got := telemetry.coveredCacheSampleAt("20", "current"); !got.IsZero() {
		t.Fatalf("a different stream's offset cannot prove current coverage: %v", got)
	}
}
