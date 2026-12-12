// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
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
			points.capture(now.Add(-9*time.Second), tc.engine, &agentv1.DatabaseLeaseRenew{Generation: 4, PrimaryGtids: &tc.before})
			points.capture(now, tc.engine, &agentv1.DatabaseLeaseRenew{Generation: 4, PrimaryGtids: &tc.after})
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
				})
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
