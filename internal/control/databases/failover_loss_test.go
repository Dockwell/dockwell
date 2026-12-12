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
		{"control granted last", sample.Add(4 * time.Second), sample.Add(50 * time.Second), 49_000, 120_000, 41},
		{"standby renewed later", sample.Add(4 * time.Second), sample.Add(50 * time.Second), 39_501, 120_000, 48},
		{"peer grant unknown after restart", sample.Add(4 * time.Second), sample.Add(50 * time.Second), -1, 36_000, 51},
		{"peer grant and uptime unknown", sample.Add(4 * time.Second), sample.Add(50 * time.Second), -1, -1, 87},
		{"sample after the last grant", sample.Add(-2 * time.Second), sample.Add(50 * time.Second), 53_000, 120_000, 35},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := latestFailoverGrant(tc.controlGrant, tc.witnessAt, tc.peerGrantAge, tc.peerUptime)
			if got := failoverLossBoundSeconds(sample, grant); got != tc.want {
				t.Fatalf("write-loss bound = %d s, want %d s", got, tc.want)
			}
		})
	}
}

func TestPostgresLossWindowRequiresTimedCoveredWAL(t *testing.T) {
	at := time.Now()
	var samples engineLagTelemetry
	for i, sample := range []struct {
		lsn   string
		timed bool
	}{
		{"0/10", true},
		{"0/20", false},
		{"0/30", true},
	} {
		samples.capture(at.Add(time.Duration(i)*time.Second), 0, &agentv1.DatabaseLeaseRenew{
			Generation: 1, PrimaryFlushLsn: sample.lsn,
		}, sample.timed)
	}
	if got := samples.coveredWALSampleAt(0x20, false); !got.Equal(at.Add(time.Second)) {
		t.Fatalf("lag check did not use the covered WAL position: %v", got)
	}
	if got := samples.coveredWALSampleAt(0x20, true); !got.Equal(at) {
		t.Fatalf("loss window did not use the earlier timed position: %v", got)
	}
	if got := samples.coveredWALSampleAt(0x0F, true); !got.IsZero() {
		t.Fatalf("uncovered WAL cannot date the loss window: %v", got)
	}
}

func TestCacheLossWindowRequiresACoveredPositionOnTheSameStream(t *testing.T) {
	first := time.Now()
	telemetry := engineLagTelemetry{caches: []failoverCacheSample{
		{at: first, timed: true, reading: &agentv1.DatabaseLeaseRenew{CacheReplId: "before-restart", CachePrimaryOffset: new(int64(10))}},
		{at: first.Add(time.Second), timed: true, reading: &agentv1.DatabaseLeaseRenew{CacheReplId: "current", CachePrimaryOffset: new(int64(25))}},
		{at: first.Add(2 * time.Second), timed: true, reading: &agentv1.DatabaseLeaseRenew{CacheReplId: "current", CachePrimaryOffset: new(int64(50))}},
	}}
	if got := telemetry.coveredCacheSampleAt("30", "current"); !got.Equal(first.Add(time.Second)) {
		t.Fatalf("coverage was proved at %v, want %v", got, first.Add(time.Second))
	}
	if got := telemetry.coveredCacheSampleAt("20", "current"); !got.IsZero() {
		t.Fatalf("a different stream's offset cannot prove current coverage: %v", got)
	}
}

func TestFailoverRenewalTimingDiscountsLateDelivery(t *testing.T) {
	at := time.Now()
	var timing failoverRenewalTiming
	first := &agentv1.DatabaseLeaseRenew{
		Generation: 1, Nonce: []byte("first-renewal---"), SentBoottimeMs: new(int64(50_000)),
	}
	if _, ok := timing.record(at, first); ok {
		t.Fatal("the first renewal has no proven timing anchor")
	}
	late := &agentv1.DatabaseLeaseRenew{
		Generation: 1, Nonce: []byte("second-renewal--"), SentBoottimeMs: new(int64(55_000)),
		AcknowledgedGrantNonce: first.Nonce, PrimaryFlushLsn: "0/ABC", WalSampleAgeMs: 2_000,
	}
	sentAt, ok := timing.record(at.Add(20*time.Second), late)
	if want := at.Add(5*time.Second + time.Millisecond); !ok || !sentAt.Equal(want) {
		t.Fatalf("late renewal attributed to %v, timed=%v, want %v", sentAt, ok, want)
	}
	var samples engineLagTelemetry
	samples.capture(sentAt, 0, late, ok)
	coveredAt := samples.coveredWALSampleAt(0xABC, true)
	// Standby renewed after the delayed request and control is now unreachable.
	if got := failoverLossBoundSeconds(coveredAt, at.Add(24*time.Second)); got != 58 {
		t.Fatalf("bound using the late sample = %d s, want 58 s", got)
	}
}

func TestFailoverRenewalTimingRequiresARecentAcknowledgedGrant(t *testing.T) {
	at := time.Now()
	for _, tc := range []struct {
		name       string
		generation uint64
		send       *int64
		ack        string
	}{
		{"legacy agent", 1, nil, ""},
		{"unacknowledged grant", 1, new(int64(55_000)), ""},
		{"unknown acknowledgment", 1, new(int64(55_000)), "unknown-renewal!"},
		{"stale anchor", 1, new(int64(85_000)), "first-renewal---"},
		{"old generation", 2, new(int64(55_000)), "first-renewal---"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var timing failoverRenewalTiming
			timing.record(at, &agentv1.DatabaseLeaseRenew{
				Generation: 1, Nonce: []byte("first-renewal---"), SentBoottimeMs: new(int64(50_000)),
			})
			arrived := at.Add(40 * time.Second)
			sentAt, ok := timing.record(arrived, &agentv1.DatabaseLeaseRenew{
				Generation: tc.generation, Nonce: []byte("second-renewal--"), SentBoottimeMs: tc.send,
				AcknowledgedGrantNonce: []byte(tc.ack),
			})
			if ok || !sentAt.Equal(arrived) {
				t.Fatalf("unproven renewal dated to %v, timed=%v", sentAt, ok)
			}
		})
	}
}
