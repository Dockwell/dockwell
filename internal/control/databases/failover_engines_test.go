// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func TestSQLFailoverLagUsesCommittedCoverage(t *testing.T) {
	const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	for _, tc := range []struct {
		name     string
		engine   spec.ReplicaEngine
		before   string
		after    string
		received string
	}{
		{"mysql", spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, uuid + ":1-41", uuid + ":1-43", uuid + ":1-41|" + uuid + ":42-43"},
		{"mariadb", spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, "0-19-41", "0-19-43", "0-19-41|0-19-43"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			target := &armedFailoverTarget{replica: &spec.PostgresReplica{Engine: tc.engine, FailoverGeneration: 4}}
			input := committedLagInput{maxLagSec: 5, lastAliveAt: now}
			var points engineLagTelemetry
			points.capture(now.Add(-9*time.Second), tc.engine, &agentv1.DatabaseLeaseRenew{Generation: 4, PrimaryGtids: &tc.before}, true)
			points.capture(now, tc.engine, &agentv1.DatabaseLeaseRenew{Generation: 4, PrimaryGtids: &tc.after}, true)
			if _, _, code, _, ok := evaluateAsyncFailoverLag(target, input, points, &tc.before, "", ""); ok || code != "failover_lag_exceeded" {
				t.Fatalf("over-lagged standby was accepted: %v, %q", ok, code)
			}
			if sec, _, code, _, ok := evaluateAsyncFailoverLag(target, input, points, &tc.received, "", ""); !ok || sec != 0 {
				t.Fatalf("received relay logs should cover the idle head, got %d s and %q", sec, code)
			}
			input.lastAliveAt = now.Add(16 * time.Second)
			if _, _, code, _, ok := evaluateAsyncFailoverLag(target, input, points, &tc.received, "", ""); ok || code != "failover_lag_unknown" {
				t.Fatalf("stale source sample was accepted: %v, %q", ok, code)
			}
		})
	}
}

func TestTimedFailoverSamplesFollowTheReadingTime(t *testing.T) {
	const gtid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-7"
	for _, tc := range []struct {
		name   string
		engine spec.ReplicaEngine
		lsn    string
		gtids  *string
		stream string
	}{
		{"postgres", 0, "0/20", nil, ""},
		{"mysql", spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, "", new(gtid), ""},
		{"valkey", spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, "20", nil, "stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			point := &agentv1.DatabaseLeaseRenew{
				Generation: 1, PrimaryFlushLsn: "0/20", PrimaryGtids: new(gtid),
				CacheBacklogBytes: 1024, CachePrimaryOffset: new(int64(20)), CacheReplId: "stream",
			}
			var telemetry engineLagTelemetry
			telemetry.capture(now.Add(12*time.Second), tc.engine, point, false)
			telemetry.capture(now.Add(5*time.Second), tc.engine, point, true)
			if got := telemetry.at; !got.Equal(now.Add(12 * time.Second)) {
				t.Fatalf("newest timestamp = %v", got)
			}
			paired := telemetry.through(now.Add(6 * time.Second))
			if got := paired.timedCoverage(tc.engine, tc.lsn, tc.gtids, tc.stream); !got.Equal(now.Add(5 * time.Second)) {
				t.Fatalf("a late untimed renewal hid the timed position at 5 s: got %v", got)
			}
		})
	}
}

func TestCacheFailoverRequiresCurrentStreamAndFreshACK(t *testing.T) {
	now := time.Now()
	for _, engine := range []spec.ReplicaEngine{spec.ReplicaEngine_REPLICA_ENGINE_REDIS, spec.ReplicaEngine_REPLICA_ENGINE_VALKEY} {
		target := &armedFailoverTarget{
			replica: &spec.PostgresReplica{Engine: engine, FailoverGeneration: 7},
			service: &spec.Service{DatabaseFailover: &spec.DatabaseFailover{MaxLagBytes: 4 << 20}},
		}
		for _, tc := range []struct {
			name, offset, stream, wantCode string
			bytes, ack, backlog            int64
		}{
			{"caught up without ACK age", "8388608", "stream", "", 0, -1, 4 << 20},
			{"within bound", "7340032", "stream", "", 1 << 20, 10, 4 << 20},
			{"outstanding with stale ACK", "7340032", "stream", "failover_cache_ack_stale", 1 << 20, 11, 4 << 20},
			{"configured limit capped by backlog", "6291456", "stream", "failover_lag_exceeded", 2 << 20, 0, 1 << 20},
			{"standby fell back after ACK", "2097152", "stream", "failover_lag_exceeded", 0, 0, 4 << 20},
			{"wrong replication history", "8388608", "old", "failover_lag_unknown", 0, 0, 4 << 20},
		} {
			t.Run(engine.String()+"/"+tc.name, func(t *testing.T) {
				var telemetry engineLagTelemetry
				telemetry.capture(now, engine, &agentv1.DatabaseLeaseRenew{
					Generation: 7, CachePendingBytes: &tc.bytes, CacheBacklogBytes: tc.backlog,
					CacheAckAgeSeconds: &tc.ack, CacheReplId: "stream", CachePrimaryOffset: new(int64(8 << 20)),
				}, true)
				_, _, code, _, ok := evaluateAsyncFailoverLag(target, committedLagInput{lastAliveAt: now}, telemetry, nil, tc.offset, tc.stream)
				if code != tc.wantCode || ok != (tc.wantCode == "") {
					t.Fatalf("got code %q and allowed %v, want %q", code, ok, tc.wantCode)
				}
			})
		}
	}
	if limit, err := cacheFailoverBounds(0, 2<<20); err != nil || limit != 2<<20 {
		t.Fatalf("default lag should fit in 2 MiB backlog, got %d with %v", limit, err)
	}
	if _, err := cacheFailoverBounds(3<<20, 2<<20); err == nil {
		t.Fatal("an explicit limit above the backlog was accepted")
	}
}

func TestMySQLFailoverGTIDCoveragePreservesHolesAndTags(t *testing.T) {
	const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	have, ok := parseFailoverGTIDs(uuid+":1-2:4-10:_job:4-7|"+uuid+":_job:8", false)
	want, valid := parseFailoverGTIDs(uuid+":1-10:_job:4-8", false)
	tag, tagOK := parseFailoverGTIDs(uuid+":_job:4-8", false)
	if !ok || !valid || !tagOK || have.covers(want, false) || !have.covers(tag, false) {
		t.Fatal("GTID interval coverage lost a hole or failed to join tagged transactions")
	}
}

func TestConfigureFailoverUsesTheEnginesLagUnit(t *testing.T) {
	for _, tc := range []struct {
		engine       spec.ReplicaEngine
		image, mount string
	}{
		{spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, failoverMySQLImage, "/var/lib/mysql"},
		{spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, failoverMariaDBImage, "/var/lib/mysql"},
		{spec.ReplicaEngine_REPLICA_ENGINE_REDIS, failoverRedisImage, "/data"},
		{spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, failoverValkeyImage, "/data"},
	} {
		t.Run(tc.engine.String(), func(t *testing.T) {
			f := setupFailoverFixture(t, false)
			replica := fixtureReplica()
			replica.Engine, replica.Image = tc.engine, tc.image
			replica.Major = uint32(database.Major(tc.image))
			replica.Retention = 2 << 20
			svc := fixturePrimary()
			svc.GetApp().Image, svc.GetApp().Mounts[0].Target = tc.image, tc.mount
			svc.GetApp().PostgresPrimaryAddress = replica.GetPrimaryAddress()
			f.save(t, "service", replicaEnv, "db", replica.GetDatabaseId(), svc, "srv_primary")
			f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", replica, "srv_standby")
			original := f.ask
			f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				res, err := original(server, call)
				if err != nil {
					return nil, err
				}
				switch call.GetOperation() {
				case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
					res.CacheAppendonly, res.CachePersistent, res.CurrentRetention = new(true), new(true), new(replica.GetRetention())
				case agentv1.PostgresReplicaCall_OPERATION_STATUS:
					res.LagSeconds = new(int64)
				default:
				}
				return res, nil
			}
			request := &v1.ConfigureDatabaseFailoverRequest{Id: replica.GetDatabaseId(), Enabled: true}
			if _, err := f.ConfigureDatabaseFailover(t.Context(), connect.NewRequest(request)); err != nil {
				t.Fatal(err)
			}
			var policy *spec.DatabaseFailover
			for i := range f.plans.Edits {
				if next, ok := f.plans.Edits[i].Spec.(*spec.Service); ok {
					policy = next.GetDatabaseFailover()
					break
				}
			}
			if database.ReplicaCache(tc.engine) {
				if policy.GetMaxLagSeconds() != 0 || policy.GetMaxLagBytes() != 2<<20 {
					t.Fatalf("cache failover did not use its capped byte bound: %v", policy)
				}
			} else if policy.GetMaxLagSeconds() != 30 || policy.GetMaxLagBytes() != 0 {
				t.Fatalf("SQL failover did not use its default time bound: %v", policy)
			}
			request.Mode = spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC
			if _, err := f.ConfigureDatabaseFailover(t.Context(), connect.NewRequest(request)); reasonCodeOf(err) != "failover_mode_unsupported" {
				t.Fatalf("synchronous failover was not explicitly refused: %v", err)
			}
			const refusal = "upgrade the primary to a supported version before adding a replica"
			f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
					return nil, errors.New(refusal)
				}
				return original(server, call)
			}
			request.Mode = spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC
			if _, err := f.ConfigureDatabaseFailover(t.Context(), connect.NewRequest(request)); err == nil || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("arming hid the primary's version refusal: %v", err)
			}
		})
	}
}

func TestEngineFailoverRequiresEngineCapability(t *testing.T) {
	f := setupFailoverFixture(t, false)
	f.failoverAgentCaps = func(string) (bool, bool, bool, bool) { return true, true, false, true }
	if err := f.checkFailoverAgent("srv_standby", "standby", spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED); err != nil {
		t.Fatalf("the older agent can arm PostgreSQL: %v", err)
	}
	if err := f.checkFailoverAgent("srv_standby", "standby", spec.ReplicaEngine_REPLICA_ENGINE_REDIS); reasonCodeOf(err) != "failover_agent_outdated" {
		t.Fatalf("engine lease was accepted without its capability: %v", err)
	}
}

func TestOldWitnessCannotReplaceCurrentGeneration(t *testing.T) {
	f, _ := setupArmedCoordinatorFixture(t)
	f.HandleWitnessReport(t.Context(), "srv_standby", &agentv1.DatabaseWitnessReport{DatabaseId: "svc_database", Generation: 2})
	if got := f.failover.dbs["svc_database"].lastWitness.GetGeneration(); got != 1 {
		t.Fatalf("witness from another generation replaced the current one: %d", got)
	}
}

func TestBusyFailoverPairsSamplesAndWaitsForPostOutageWitness(t *testing.T) {
	for _, engine := range []spec.ReplicaEngine{spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, spec.ReplicaEngine_REPLICA_ENGINE_REDIS} {
		t.Run(engine.String(), func(t *testing.T) {
			ctx := t.Context()
			f, now := setupArmedCoordinatorFixture(t)
			r := fixtureReplica()
			r.Engine, r.AutomaticFailover, r.FailoverGeneration, r.FailoverLeaseKey = engine, true, 1, make([]byte, 32)
			cache := database.ReplicaCache(engine)
			svc := fixturePrimary()
			svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, MaxLagSeconds: 5, MaxLagBytes: 4 << 20, WaitSeconds: 45}
			f.save(t, "service", replicaEnv, r.GetService(), r.GetDatabaseId(), svc, "srv_primary")
			f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", r, "srv_standby")
			const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			renew := func(gtid string, offset int64) {
				msg := &agentv1.DatabaseLeaseRenew{DatabaseId: r.GetDatabaseId(), Generation: 1, ContainerRunning: true, PrimaryGtids: &gtid}
				if cache {
					msg.CacheBacklogBytes, msg.CachePendingBytes, msg.CachePrimaryOffset, msg.CacheReplId = 16<<20, new(int64), &offset, "stream"
				}
				if !f.HandleLeaseRenew(ctx, "srv_primary", msg).GetGranted() {
					t.Fatal("primary did not get a test lease")
				}
			}
			witness := func(gtid, offset, state string, age int64) {
				f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
					DatabaseId: r.GetDatabaseId(), Generation: 1, InRecovery: true, ReplicationState: state,
					StatusAgeMs: &age, ReceivedGtids: &gtid, ReceivedLsn: offset, CacheReplId: "stream",
					AgentUptimeMs: 150_000, LastGrantAgeMs: -1,
				})
			}
			renew(uuid+":1-10", 1<<20)
			*now = now.Add(10 * time.Second)
			renew(uuid+":1-20", 8<<20)
			witness(uuid+":1-10", "1048576", "streaming", 2000)
			if got := f.failover.dbs[r.GetDatabaseId()].lastStreamingAt; !got.Equal(now.Add(-2 * time.Second)) {
				t.Fatalf("last streaming time = %v, want standby sample time", got)
			}
			f.stepFailoverCoordinator(ctx)
			if code := f.failover.dbs[r.GetDatabaseId()].pauseReasonCode; code != "" {
				t.Fatalf("healthy but staggered readings paused failover: %s", code)
			}
			f.up["srv_primary"] = false
			*now = now.Add(11 * time.Second)
			// The standby read after the last lease grant, but before the
			// control plane observed the outage mid-cycle.
			witness(uuid+":1-10", "1048576", "broken", 9000)
			f.stepFailoverCoordinator(ctx)
			state := f.failover.dbs[r.GetDatabaseId()]
			if state.heldBackOutage || !state.countdownStartedAt.IsZero() {
				t.Fatal("the coordinator judged an outage from a pre-outage reading")
			}
			*now = now.Add(time.Second)
			witness(uuid+":1-20", "8388608", "broken", 0)
			f.stepFailoverCoordinator(ctx)
			if state.countdownStartedAt.IsZero() || state.heldBackOutage {
				t.Fatal("fresh post-outage coverage did not start the countdown")
			}
		})
	}
}

func TestFailoverHoldsBackWithoutReadableStandbyStatus(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	r := fixtureReplica()
	r.Engine, r.AutomaticFailover, r.FailoverGeneration, r.FailoverLeaseKey = spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, true, 1, make([]byte, 32)
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", r, r.GetServer())
	f.up[r.GetPrimaryServer()] = false
	witness := func() {
		f.HandleWitnessReport(ctx, r.GetServer(), &agentv1.DatabaseWitnessReport{
			DatabaseId: r.GetDatabaseId(), Generation: 1, LastGrantAgeMs: -1, AgentUptimeMs: 120_000,
		})
		f.stepFailoverCoordinator(ctx)
	}
	*now = now.Add(12 * time.Second)
	witness()
	state := f.failover.dbs[r.GetDatabaseId()]
	if state.pauseReasonCode != "failover_standby_status_wait" || state.heldBackOutage {
		t.Fatalf("first missing status: %s, held back %t", state.pauseReasonCode, state.heldBackOutage)
	}
	*now = now.Add(failoverWitnessFreshWindow)
	witness()
	if state.heldBackOutage || hasFailoverTestAlert(t, f, "failover-held:"+r.GetDatabaseId()) {
		t.Fatal("held back before a normal standby read could have arrived")
	}
	*now = now.Add(database.FailoverWitnessStatusDeadline - failoverWitnessFreshWindow)
	witness()
	if state.pauseReasonCode != "failover_standby_unhealthy" || !state.heldBackOutage || len(f.plans.started) != 0 {
		t.Fatalf("unreadable standby: %s, held back %t, promotions %d", state.pauseReasonCode, state.heldBackOutage, len(f.plans.started))
	}
	if !hasFailoverTestAlert(t, f, "failover-held:"+r.GetDatabaseId()) {
		t.Fatal("no critical hold-back alert for unreadable standby")
	}
}

func TestFailoverDegradesWhilePrimaryStopIsPending(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	const db = "svc_database"
	update := func(pending bool) {
		t.Helper()
		if !f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: db, Generation: 1, PrimaryStopPending: pending,
		}).GetGranted() {
			t.Fatal("primary did not get a recovery lease")
		}
		f.stepFailoverCoordinator(ctx)
	}
	update(true)
	state := f.failover.dbs[db]
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: db}))
	if err != nil || listed.Msg.GetFailover().GetState() != "degraded" || state.pauseReasonCode != "failover_primary_stop_pending" {
		t.Fatalf("fenced primary does not show as degraded: %v, %v, %q", listed, err, state.pauseReasonCode)
	}
	*now = now.Add(failoverWitnessFreshWindow)
	update(true)
	if !hasFailoverTestAlert(t, f, "failover-stop-pending:"+db) || len(f.plans.started) != 0 {
		t.Fatal("stop pending did not alert without starting another primary")
	}
	update(false)
	if state.pauseReasonCode != "" || hasFailoverTestAlert(t, f, "failover-stop-pending:"+db) {
		t.Fatal("recovered primary still shows a pending stop")
	}
}

func TestFailoverStopPendingPeerWitnessAndDisarm(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	const db = "svc_database"
	f.up["srv_primary"] = false
	witness := func() {
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: db, Generation: 1, LastGrantAgeMs: 1000, AgentUptimeMs: 120_000, PrimaryStopPending: true,
		})
		f.stepFailoverCoordinator(ctx)
	}
	*now = now.Add(12 * time.Second)
	witness()
	*now = now.Add(failoverWitnessFreshWindow)
	witness()
	if state := f.failover.dbs[db]; state.pauseReasonCode != "failover_primary_stop_pending" || !state.countdownStartedAt.IsZero() {
		t.Fatalf("peer-only stop pending did not surface: %q", state.pauseReasonCode)
	}
	if !hasFailoverTestAlert(t, f, "failover-stop-pending:"+db) {
		t.Fatal("peer-only stop pending did not alert")
	}
	f.save(t, "service", replicaEnv, "db", db, fixturePrimary(), "srv_primary")
	f.stepFailoverCoordinator(ctx)
	if hasFailoverTestAlert(t, f, "failover-stop-pending:"+db) {
		t.Fatal("stop-pending alert stayed open after disarm")
	}
}

func TestFailoverShowsAndAlertsForLongRelayDrain(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	r := fixtureReplica()
	r.Engine, r.Major, r.Port, r.Image = spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, 8, 3306, failoverMySQLImage
	r.Promoted, r.PrimaryAway, r.FailoverGeneration = true, true, 2
	svc := fixturePrimary()
	svc.GetApp().Image = r.GetImage()
	f.save(t, "service", replicaEnv, "db", r.GetDatabaseId(), svc, r.GetServer())
	const changeID = "chg_long_relay"
	testAutoFailoverChange(t, f, changeID, store.ChangeApplying, r.GetPrimaryServer(), r.GetServer(), *now)
	testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", r, changeID, *now)
	step := revision.StepProgress{Ref: resource.Ref{Kind: pgreplica.Kind}, State: revision.StepWaiting, Message: "Applying received relay logs"}
	state := store.ChangeApplying
	f.plans.onChange = func(_ context.Context, id string) (*revision.Record, error) {
		return &revision.Record{Change: store.Change{ID: id, State: state}, Progress: revision.Progress{Steps: []revision.StepProgress{step}}}, nil
	}
	list := func() *v1.DatabaseFailoverStatus {
		t.Helper()
		result, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: r.GetDatabaseId()}))
		if err != nil {
			t.Fatal(err)
		}
		return result.Msg.GetFailover()
	}
	if got := list(); got.GetState() != "promoting" || got.GetReasonCode() != "failover_relay_draining" || got.GetActiveChangeId() != changeID {
		t.Fatalf("relay drain is not shown: %v", got)
	}
	thing := "failover-relay-draining:" + r.GetDatabaseId()
	*now = now.Add(longRelayDrain - time.Second)
	f.stepFailoverCoordinator(ctx)
	if hasFailoverTestAlert(t, f, thing) {
		t.Fatal("ordinary drain opened a critical alert")
	}
	*now = now.Add(time.Second)
	f.stepFailoverCoordinator(ctx)
	if !hasFailoverTestAlert(t, f, thing) {
		t.Fatal("long relay drain did not alert")
	}
	step.State = revision.StepRunning
	f.stepFailoverCoordinator(ctx)
	if !hasFailoverTestAlert(t, f, thing) {
		t.Fatal("long relay drain alert resolved while the retry was running")
	}
	step.State, step.Reason, state = revision.StepFailed, resource.ReasonReplicaApplierFailed, store.ChangeFailed
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		return tx.SetChangeState(ctx, changeID, state, "duplicate key", *now)
	}); err != nil {
		t.Fatal(err)
	}
	f.stepFailoverCoordinator(ctx)
	if hasFailoverTestAlert(t, f, thing) || !hasFailoverTestAlert(t, f, "failover-held:"+r.GetDatabaseId()) {
		t.Fatal("failed applier did not replace the long relay drain alert")
	}
	if got := list(); got.GetFailureReason() != resource.ReasonReplicaApplierFailed {
		t.Fatalf("database did not report the structured applier failure: %v", got)
	}
}

func hasFailoverTestAlert(t *testing.T, f *replicaFixture, thing string) bool {
	t.Helper()
	var found bool
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		alerts, err := tx.OpenAlerts(t.Context())
		for i := range alerts {
			alert := &alerts[i]
			if alert.Thing == thing && alert.Severity == int32(spec.AlertRule_SEVERITY_CRITICAL) {
				found = true
				break
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return found
}
