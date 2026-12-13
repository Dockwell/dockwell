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
		name  string
		alter func(*savedPrimaryEvidence)
	}{
		{name: "same boot"},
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
				*now = now.Add(12 * time.Second)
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
		name      string
		received  string
		reconnect string
		wantSync  bool
		downtime  time.Duration
	}{
		{name: "first standby Hello preserves proof", received: "0/3000200", wantSync: true},
		{name: "latest possible grant outlasts sync proof", received: "0/3000200", downtime: 15 * time.Second},
		{name: "standby lacks confirmed flush", received: "0/3000148"},
		{name: "primary Hello invalidates proof", received: "0/3000200", reconnect: "srv_primary"},
		{name: "second standby Hello invalidates proof", received: "0/3000200", reconnect: "srv_standby"},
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
						t.Fatalf("Hello kept stale synchronous proof: %+v", e)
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
