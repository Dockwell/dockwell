// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"encoding/json"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestFailoverEvidenceAfterCoordinatorRestart(t *testing.T) {
	for _, tc := range []struct {
		name         string
		alter        func(*savedPrimaryEvidence)
		restartDelay time.Duration
	}{
		{name: "same boot"},
		{name: "forty seconds of possible unsaved grants", restartDelay: 40 * time.Second},
		{name: "different boot", alter: func(e *savedPrimaryEvidence) { e.Boot = "old-boot" }},
		{name: "too old", alter: func(e *savedPrimaryEvidence) { e.GrantAt = e.GrantAt.Add(-time.Minute) }},
		{name: "wrong revision", alter: func(e *savedPrimaryEvidence) { e.Key.CopyRevision-- }},
		{name: "future grant", alter: func(e *savedPrimaryEvidence) { e.GrantAt = e.GrantAt.Add(time.Minute) }},
		{name: "no timed coverage", alter: func(e *savedPrimaryEvidence) {
			for i := range e.Positions {
				e.Positions[i].Timed = false
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, backend store.Backend) {
				ctx := t.Context()
				f, now := setupArmedCoordinatorOnBackend(t, backend)
				f.failover.bootID = "test-boot"
				*now = now.Add(5 * time.Second)
				if reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
					DatabaseId: "svc_database", Generation: 1, Nonce: []byte("covered-renewal!"),
					SentBoottimeMs: new(int64(125_000)), AcknowledgedGrantNonce: []byte("initial-renewal!"),
					PrimaryFlushLsn: "0/3000148", WalSampleAgeMs: 1_000,
				}); !reply.GetGranted() {
					t.Fatal("timed renewal was refused")
				}
				f.flushPrimaryEvidence(ctx)
				grantAt := *now
				if err := f.store.Update(ctx, func(tx *store.Tx) error {
					raw, err := tx.DatabaseFailoverEvidence(ctx, "svc_database")
					if err != nil {
						return err
					}
					var e savedPrimaryEvidence
					if err := json.Unmarshal([]byte(raw), &e); err != nil {
						return err
					}
					if !e.GrantAt.Equal(grantAt) || len(e.Grants) != 2 || !e.Positions[len(e.Positions)-1].Timed {
						t.Fatalf("missing accepted evidence: %+v", e)
					}
					if tc.alter != nil {
						tc.alter(&e)
					}
					rawEvidence, err := json.Marshal(e)
					if err != nil {
						return err
					}
					return tx.SaveDatabaseFailoverEvidence(ctx, "svc_database", string(rawEvidence))
				}); err != nil {
					t.Fatal(err)
				}

				f.up["srv_primary"] = false
				restartDelay := tc.restartDelay
				if restartDelay == 0 {
					restartDelay = 12 * time.Second
				} else {
					// The old process kept granting while the writer was
					// stalled. The standby only saw an early peer grant.
					*now = grantAt.Add(restartDelay - 5*time.Second)
					f.up["srv_primary"] = true
					if !f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
						DatabaseId: "svc_database", Generation: 1, PrimaryFlushLsn: "0/3000300",
					}).GetGranted() {
						t.Fatal("the control server must still grant while the checkpoint writer is stalled")
					}
					f.up["srv_primary"] = false
				}
				*now = grantAt.Add(restartDelay)
				f.failover = newFailoverRuntime()
				f.failover.bootID = "test-boot"
				f.failover.monoNow = func() time.Time { return *now }
				f.failover.startedAt = *now
				f.FailoverWith(func() string { return "srv_other" }, nil)
				f.AdoptAgentHello(ctx, "srv_standby", []*agentv1.DatabaseFailoverAgentState{{
					DatabaseId: "svc_database", Role: "standby", LeaseArmed: true, HighestGeneration: 1,
				}})
				f.stepFailoverCoordinator(ctx)
				if st := f.failover.dbs["svc_database"]; st.pauseReasonCode != "failover_startup_hold" || len(f.plans.started) != 0 {
					t.Fatalf("restart skipped the startup hold: %+v", st)
				}

				*now = now.Add(failoverStartupMinHold + failoverCorroborateAfter + time.Second)
				f.stepFailoverCoordinator(ctx)
				*now = now.Add(failoverCorroborateAfter + time.Second)
				f.stepFailoverCoordinator(ctx)
				if st := f.failover.dbs["svc_database"]; st.pauseReasonCode != "failover_standby_offline" || len(f.plans.started) != 0 {
					t.Fatalf("restart skipped the live witness: %+v", st)
				}

				peerAge := now.Sub(grantAt.Add(4 * time.Second)).Milliseconds()
				f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
					DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
					ReceivedLsn: "0/3000148", LastGrantAgeMs: peerAge, AgentUptimeMs: 250_000, StatusAgeMs: new(int64(0)),
				})
				f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
					if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
						return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: peerAge, AgentUptimeMs: 250_000}, nil
					}
					return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
				}
				f.stepFailoverCoordinator(ctx)
				st := f.failover.dbs["svc_database"]
				if tc.restartDelay != 0 {
					if st.recoveredEvidence == nil || !st.lastGrantAt.Equal(grantAt) || len(f.plans.started) != 0 ||
						!st.heldBackOutage || st.pauseReasonCode != "failover_standby_unhealthy" {
						t.Fatalf("the 30 s policy must hold with a usable checkpoint 40 s behind startup: %+v", st)
					}
					return
				}
				if tc.alter == nil {
					if err := f.store.View(ctx, func(tx *store.Tx) error {
						record, err := tx.GetDatabaseFailoverState(ctx, "svc_database")
						if err == nil && (len(f.plans.started) == 0 || record.LastOutcome != "promoted" ||
							record.LastLossBoundSeconds == nil || *record.LastLossBoundSeconds != 52) {
							t.Fatalf("expected automatic promotion with a 52 s bound, got change=%q record=%+v pause=%q", f.plans.started, record, st.pauseReasonCode)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return
				}
				if len(f.plans.started) != 0 || st.pauseReasonCode != "failover_lag_unknown" || !st.heldBackOutage {
					t.Fatalf("unsafe evidence did not hold failover: change=%q pause=%q", f.plans.started, st.pauseReasonCode)
				}
				if err := f.store.View(ctx, func(tx *store.Tx) error {
					open, err := tx.OpenAlerts(ctx)
					if err == nil && (len(open) != 1 || open[0].Thing != "failover-held:svc_database") {
						t.Fatalf("missing held-back alert: %+v", open)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestFailoverEvidencePositionsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		engine   spec.ReplicaEngine
		renew    *agentv1.DatabaseLeaseRenew
		position string
		gtids    *string
		stream   string
	}{
		{
			engine: spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED, position: "0/52000",
			renew: &agentv1.DatabaseLeaseRenew{PrimaryFlushLsn: "0/51000"},
		},
		{
			engine: spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, gtids: new("b1a04134-1e21-11ef-beef-001122334455:1-8"),
			renew: &agentv1.DatabaseLeaseRenew{PrimaryGtids: new("b1a04134-1e21-11ef-beef-001122334455:1-5")},
		},
		{
			engine: spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, gtids: new("0-1-8"),
			renew: &agentv1.DatabaseLeaseRenew{PrimaryGtids: new("0-1-5")},
		},
		{
			engine: spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, position: "1200", stream: "valkey-stream",
			renew: &agentv1.DatabaseLeaseRenew{CacheReplId: "valkey-stream", CachePrimaryOffset: new(int64(1100)), CachePendingBytes: new(int64(100)), CacheAckAgeSeconds: new(int64(2)), CacheBacklogBytes: 5000},
		},
		{
			engine: spec.ReplicaEngine_REPLICA_ENGINE_REDIS, position: "1200", stream: "redis-stream",
			renew: &agentv1.DatabaseLeaseRenew{CacheReplId: "redis-stream", CachePrimaryOffset: new(int64(1100)), CachePendingBytes: new(int64(100)), CacheAckAgeSeconds: new(int64(2)), CacheBacklogBytes: 5000},
		},
	} {
		t.Run(tc.engine.String(), func(t *testing.T) {
			at := time.Unix(1234, 0)
			key := failoverEvidenceKey{Generation: 5, Engine: tc.engine}
			tc.renew.Generation = key.Generation
			active := failoverDBState{lastGrantAt: at, lastGrantGen: key.Generation}
			active.engineLag.capture(at, tc.engine, tc.renew, true)
			f := failoverRuntime{startedAt: at.Add(time.Second), bootID: "boot"}
			raw, err := f.encodePrimaryEvidence(key, &active, true)
			if err != nil {
				t.Fatal(err)
			}
			var restored failoverDBState
			f.restorePrimaryEvidenceLocked(&restored, key, raw)
			covered := restored.engineLag.timedCoverage(tc.engine, tc.position, tc.gtids, tc.stream)
			if !covered.Equal(at) {
				t.Fatalf("restored coverage=%s, want %s", covered, at)
			}
			if tc.stream != "" {
				r := restored.engineLag.cache
				if r.GetCachePendingBytes() != 100 || r.GetCacheBacklogBytes() != 5000 || r.GetCacheAckAgeSeconds() != 2 {
					t.Fatalf("missing restored cache evidence: %v", r)
				}
			}
		})
	}
}

func TestRecoveredSynchronousFailover(t *testing.T) {
	for _, tc := range []struct {
		name                string
		received            string
		reconnect           string
		wantSync            bool
		wantHold            bool
		invalidateByRenewal bool
		downtime            time.Duration
	}{
		{name: "first standby Hello preserves proof", received: "0/3000200", wantSync: true},
		{name: "latest possible grant outlasts sync proof", received: "0/3000200", downtime: 15 * time.Second, wantHold: true},
		{name: "standby lacks confirmed flush", received: "0/3000148"},
		{name: "primary Hello invalidates proof", received: "0/3000200", reconnect: "srv_primary"},
		{name: "second standby Hello invalidates proof", received: "0/3000200", reconnect: "srv_standby"},
		{name: "renewal invalidates proof at the next checkpoint tick", received: "0/3000200", invalidateByRenewal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, now := setupArmedCoordinatorFixture(t)
			ctx := t.Context()
			f.failover.bootID = "test-boot"
			svc := fixturePrimary()
			svc.DatabaseFailover = &spec.DatabaseFailover{
				Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45, MaxLagSeconds: 30,
			}
			rep := fixtureReplica()
			rep.FailoverGeneration, rep.AutomaticFailover, rep.Synchronous = 1, true, true
			f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
			f.save(t, "database.replica", replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")
			for i, lsn := range []string{"0/3000148", "0/3000200"} {
				*now = now.Add(5 * time.Second)
				nonce, ack := []byte("covered-renewal!"), []byte("initial-renewal!")
				if i != 0 {
					nonce, ack = []byte("head-wal-renewal"), nonce
				}
				lease := &agentv1.DatabaseLeaseRenew{
					DatabaseId: "svc_database", Generation: 1, Nonce: nonce, AcknowledgedGrantNonce: ack,
					SentBoottimeMs: new(int64(125_000 + i*5000)), PrimaryFlushLsn: lsn,
					ReplicaFlushLsn: lsn, WalSampleAgeMs: 1000, SyncState: "sync", ReplicaState: "streaming",
					LiveSyncStandbyNames: rep.GetSlot(), SyncSampled: true,
				}
				if !f.HandleLeaseRenew(ctx, "srv_primary", lease).GetGranted() {
					t.Fatal("timed renewal refused")
				}
			}
			f.flushPrimaryEvidence(ctx)
			if tc.invalidateByRenewal {
				*now = now.Add(failoverCoordinatorTick)
				if !f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
					DatabaseId: "svc_database", Generation: 1, PrimaryFlushLsn: "0/3000200", ReplicaFlushLsn: "0/3000200",
					SyncState: "async", ReplicaState: "streaming", SyncSampled: true,
				}).GetGranted() {
					t.Fatal("renewal with asynchronous replication was refused")
				}
				f.flushPrimaryEvidence(ctx)
			}
			grantAt := *now
			f.up["srv_primary"] = false
			*now = now.Add(12*time.Second + tc.downtime)
			f.failover = newFailoverRuntime()
			f.failover.bootID = "test-boot"
			f.failover.monoNow = func() time.Time { return *now }
			f.failover.startedAt = *now
			f.FailoverWith(func() string { return "srv_other" }, nil)
			hello := func(server, role string) {
				f.AdoptAgentHello(ctx, server, []*agentv1.DatabaseFailoverAgentState{{
					DatabaseId: "svc_database", Role: role, LeaseArmed: true, HighestGeneration: 1,
				}})
			}
			hello("srv_standby", "standby")
			if tc.reconnect != "" {
				role := "standby"
				if tc.reconnect == "srv_primary" {
					role = "primary"
				}
				hello(tc.reconnect, role)
			}
			if tc.reconnect != "" || tc.invalidateByRenewal {
				if err := f.store.View(ctx, func(tx *store.Tx) error {
					raw, err := tx.DatabaseFailoverEvidence(ctx, "svc_database")
					if err != nil {
						return err
					}
					var e savedPrimaryEvidence
					if err := json.Unmarshal([]byte(raw), &e); err != nil {
						return err
					}
					if !e.SyncAt.IsZero() || !e.SyncSince.IsZero() || e.SyncFlushLSN != "" {
						t.Fatalf("checkpoint kept stale synchronous proof: %+v", e)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.stepFailoverCoordinator(ctx)
			*now = now.Add(failoverStartupMinHold + time.Second)
			f.stepFailoverCoordinator(ctx)
			peerAge := now.Sub(grantAt).Milliseconds()
			f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
				DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
				ReceivedLsn: tc.received, LastGrantAgeMs: peerAge, AgentUptimeMs: 250_000, StatusAgeMs: new(int64),
			})
			f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: peerAge, AgentUptimeMs: 250_000}, nil
				}
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: tc.received}, nil
			}
			f.stepFailoverCoordinator(ctx)
			state, _ := testFailoverStoredAndAlerts(t, f)
			if tc.wantHold {
				if state.LastOutcome != "held_back" || len(f.plans.started) != 0 {
					t.Fatalf("stale synchronous evidence must hold back: %+v", state)
				}
				return
			}
			if state.LastOutcome != "promoted" || state.LastSyncMode != tc.wantSync ||
				(state.LastLossBoundSeconds == nil) != tc.wantSync {
				t.Fatalf("wrong recovered failover outcome: %+v", state)
			}
		})
	}
}

func TestFailoverRenewalDoesNotWaitForEvidenceWriter(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, now := setupArmedCoordinatorOnBackend(t, backend)
		f.failover.bootID = "test-boot"
		f.up["srv_standby"] = false
		ctx := t.Context()
		held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			done <- f.store.Update(ctx, func(*store.Tx) error {
				close(held)
				<-release
				return nil
			})
		}()
		select {
		case <-held:
		case err := <-done:
			t.Fatal(err)
		}
		defer func() {
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}()
		*now = now.Add(5 * time.Second)
		reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{DatabaseId: "svc_database", Generation: 1})
		if !reply.GetGranted() {
			t.Fatal("control refused a lease while the evidence writer was blocked and the standby was away")
		}
	})
}

func TestDisarmingRemovesFailoverEvidence(t *testing.T) {
	f, _ := setupArmedCoordinatorFixture(t)
	ctx := t.Context()
	f.failover.bootID = "test-boot"
	f.flushPrimaryEvidence(ctx)
	readEvidence := func() string {
		t.Helper()
		var raw string
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			var err error
			raw, err = tx.DatabaseFailoverEvidence(ctx, "svc_database")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if readEvidence() == "" {
		t.Fatal("expected evidence before disarming")
	}
	armed := fixtureReplica()
	armed.AutomaticFailover, armed.FailoverGeneration = true, 1
	if _, err := f.applyFailoverLease(ctx, replicaEnv, armed, fixtureReplica()); err != nil {
		t.Fatal(err)
	}
	f.flushPrimaryEvidence(ctx)
	if readEvidence() != "" {
		t.Fatal("disarm left evidence behind")
	}
}

func TestCheckpointRetainsWALPositionBeforeLagWindow(t *testing.T) {
	f, now := setupArmedCoordinatorFixture(t)
	f.failover.bootID = "test-boot"
	st := f.failover.dbs["svc_database"]
	if st.evidenceLimit != 50*time.Second {
		t.Fatalf("expected a 50 s checkpoint window, got %s", st.evidenceLimit)
	}
	samples := []failoverWALSample{
		{at: now.Add(-75 * time.Second), lsn: 0x80, timed: true},
		{at: now.Add(-65 * time.Second), lsn: 0x100, timed: true},
		{at: now.Add(-48 * time.Second), lsn: 0x200, timed: true},
		{at: now.Add(-38 * time.Second), lsn: 0x300, timed: true},
		{at: now.Add(-28 * time.Second), lsn: 0x400, timed: true},
		{at: now.Add(-18 * time.Second), lsn: 0x500, timed: true},
		{at: now.Add(-8 * time.Second), lsn: 0x600, timed: true},
	}
	st.engineLag = engineLagTelemetry{generation: 1, at: samples[len(samples)-1].at, wal: samples}
	// Use a 45 s cutoff to exercise predecessor retention independently of
	// the 50 s policy window set by the renewal.
	for _, tc := range []struct {
		limit time.Duration
		first int
	}{
		{limit: st.evidenceLimit, first: 1},
		{limit: 45 * time.Second, first: 2},
	} {
		st.evidenceLimit = tc.limit
		raw, err := f.failover.encodePrimaryEvidence(st.evidenceKey, st, true)
		if err != nil {
			t.Fatal(err)
		}
		restarted := failoverRuntime{bootID: f.failover.bootID, startedAt: *now}
		var restored failoverDBState
		restarted.restorePrimaryEvidenceLocked(&restored, st.evidenceKey, raw)
		if wal := restored.engineLag.wal; len(wal) != len(samples)-tc.first || !wal[0].at.Equal(samples[tc.first].at) || wal[0].lsn != samples[tc.first].lsn {
			t.Fatalf("window %s did not keep the covered sample: %+v", tc.limit, wal)
		}
		replica := &spec.PostgresReplica{FailoverGeneration: 1}
		lag, _, code, _, ok := evaluatePostgresFailoverLag(&armedFailoverTarget{replica: replica},
			committedLagInput{maxLagSec: 30, lastGrantAt: *now, lastAliveAt: *now}, restored.engineLag, "0/200")
		if !ok || lag != 30 {
			t.Fatalf("window %s lost passing WAL coverage: lag %d, code %s", tc.limit, lag, code)
		}
	}
}

func TestRecoveredPostgresLagIncludesUnsavedGrants(t *testing.T) {
	grantAt := time.Unix(100, 0)
	target := &armedFailoverTarget{replica: &spec.PostgresReplica{FailoverGeneration: 1}}
	telemetry := engineLagTelemetry{generation: 1, wal: []failoverWALSample{
		{at: grantAt.Add(-35 * time.Second), lsn: 0x100},
		{at: grantAt.Add(-25 * time.Second), lsn: 0x200},
		{at: grantAt.Add(-5 * time.Second), lsn: 0x300},
	}}
	original := committedLagInput{maxLagSec: 30, lastGrantAt: grantAt, lastAliveAt: grantAt}
	if lag, _, code, _, ok := evaluatePostgresFailoverLag(target, original, telemetry, "0/100"); !ok || lag != 20 {
		t.Fatalf("expected 20 s of sampled lag to pass: lag %d, code %s", lag, code)
	}
	recovered := original.throughRecoveredGrants(grantAt.Add(12*time.Second), grantAt.Add(time.Minute), 60_000, 120_000)
	if lag, _, code, _, ok := evaluatePostgresFailoverLag(target, recovered, telemetry, "0/100"); ok || lag != 32 || code != "failover_lag_exceeded" {
		t.Fatalf("expected 20 s of sampled lag plus 12 s of possible grants to hold: lag %d, code %s", lag, code)
	}
}
