// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func setupFailoverFixture(t *testing.T, relayThroughControl bool) *replicaFixture {
	t.Helper()
	return setupFailoverFixtureOnBackend(t, store.SQLite, relayThroughControl)
}

func setupFailoverFixtureOnBackend(t *testing.T, backend store.Backend, relayThroughControl bool) *replicaFixture {
	t.Helper()
	f := newReplicaFixture(t, backend)
	// srv_other acts as the third server (control server C), distinct from
	// srv_primary (P) and srv_standby (R).
	f.FailoverWith(func() string { return "srv_other" }, func() {})
	f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		relayID := ""
		peerRelay := ""
		peerPath := "direct"
		if relayThroughControl {
			relayID = "srv_other"
			peerRelay = "srv_other"
			peerPath = "relay"
		}
		return &v1.GetServerMeshResponse{
			RelayServerId: relayID,
			Servers: []*v1.ServerMesh{
				{ServerId: "srv_other", Name: "ctrl-1", Address: "10.111.255.1/32"},
				{
					ServerId: "srv_primary", Name: "db-1", Address: "10.111.255.2/32",
					Peers: []*v1.ServerMeshPeer{
						{ServerId: "srv_standby", Name: "db-2", Running: true, RelayServer: peerRelay, Path: peerPath},
					},
				},
				{
					ServerId: "srv_standby", Name: "db-2", Address: "10.111.255.3/32",
					Peers: []*v1.ServerMeshPeer{
						{ServerId: "srv_primary", Name: "db-1", Running: true, RelayServer: peerRelay, Path: peerPath},
					},
				},
			},
		}, nil
	}
	f.save(t, "project", "", "shop", "prj_shop", &spec.Project{DisplayName: "Shop"}, "")
	f.save(t, "environment", "prj_shop", "production", replicaEnv, &spec.Environment{DisplayName: "Production"}, "")
	f.save(t, "service", replicaEnv, "db", "svc_database", fixturePrimary(), "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", fixtureReplica(), "srv_standby")
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{
				State:      "streaming",
				InRecovery: true,
				Address:    "10.112.1.2",
			}, nil
		case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
			return &agentv1.PostgresReplicaResult{
				LagBytes:   proto.Int64(0),
				LagSeconds: proto.Int64(0),
			}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	return f
}

func TestConfigureDatabaseFailoverPlanAndNotes(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)

	// Record a recent server.down outage on the standby so the 24-hour warning note fires.
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: "evt_down_standby", At: f.now().Add(-2 * time.Hour),
			Actor: "system", Action: "server.down", Target: "srv_standby",
		})
	}); err != nil {
		t.Fatal(err)
	}

	res, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
		Id:      "svc_database",
		Enabled: true,
	}))
	if err != nil {
		t.Fatalf("ConfigureDatabaseFailover failed: %v", err)
	}
	if res.Msg.GetChange().GetId() == "" {
		t.Fatal("expected planned change ID")
	}
	if f.plans.Summary != "Turn on automatic failover for db" {
		t.Fatalf("unexpected summary %q", f.plans.Summary)
	}
	if len(f.plans.Edits) != 2 {
		t.Fatalf("expected 2 edits (service + replica), got %d", len(f.plans.Edits))
	}
	svcEdit := f.plans.Edits[0]
	if !svcEdit.SetsDatabaseFailover {
		t.Fatal("expected SetsDatabaseFailover on service edit")
	}
	svcSpec := svcEdit.Spec.(*spec.Service).GetDatabaseFailover()
	if !svcSpec.GetEnabled() || svcSpec.GetWaitSeconds() != 45 || svcSpec.GetMaxLagSeconds() != 30 {
		t.Fatalf("unexpected service failover spec: %+v", svcSpec)
	}
	repSpec := f.plans.Edits[1].Spec.(*spec.PostgresReplica)
	if !repSpec.GetAutomaticFailover() || repSpec.GetFailoverGeneration() != 1 || len(repSpec.GetFailoverLeaseKey()) != 32 {
		t.Fatalf("unexpected replica failover spec: armed=%v gen=%d keylen=%d", repSpec.GetAutomaticFailover(), repSpec.GetFailoverGeneration(), len(repSpec.GetFailoverLeaseKey()))
	}

	var hasAgentStopNote, hasRecentOutageNote, hasAsyncNote bool
	for _, n := range f.plans.Notes {
		switch n.Reason {
		case "database_failover_agent_stop":
			hasAgentStopNote = strings.Contains(n.Message, "30 s")
		case "database_failover_recent_outage":
			hasRecentOutageNote = true
		case "database_failover_async":
			hasAsyncNote = strings.Contains(n.Message, "30 s limit on sampled replication lag") && strings.Contains(n.Message, "30 s lease expires")
		}
	}
	if !hasAgentStopNote || !hasRecentOutageNote || !hasAsyncNote {
		t.Fatalf("missing expected plan notes: agentStop=%v recentOutage=%v async=%v notes=%+v",
			hasAgentStopNote, hasRecentOutageNote, hasAsyncNote, f.plans.Notes)
	}
}

func TestConfigureDatabaseFailoverRefusals(t *testing.T) {
	ctx := t.Context()

	t.Run("rejects primary-standby relayed through control server", func(t *testing.T) {
		f := setupFailoverFixture(t, true)
		_, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true,
		}))
		if reasonCodeOf(err) != "failover_relayed_through_control" {
			t.Fatalf("got reason %q (%v), want failover_relayed_through_control", reasonCodeOf(err), err)
		}
	})

	t.Run("rejects control server sharing primary or standby", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.FailoverWith(func() string { return "srv_standby" }, func() {})
		_, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true,
		}))
		if reasonCodeOf(err) != "failover_needs_three_servers" {
			t.Fatalf("got reason %q (%v), want failover_needs_three_servers", reasonCodeOf(err), err)
		}
	})

	t.Run("rejects sync mode when primary or standby agent is offline", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.up["srv_standby"] = false
		_, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		}))
		if reasonCodeOf(err) != "failover_agent_offline" {
			t.Fatalf("got reason %q (%v), want failover_agent_offline", reasonCodeOf(err), err)
		}
	})

	t.Run("rejects M1 locally fenced primary after restore", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.AdoptAgentHello(ctx, "srv_primary", []*agentv1.DatabaseFailoverAgentState{{
			DatabaseId:        "svc_database",
			HighestGeneration: 4,
			LocallyFenced:     true,
		}})
		_, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true,
		}))
		if reasonCodeOf(err) != "failover_restore_mismatch" {
			t.Fatalf("got reason %q (%v), want failover_restore_mismatch", reasonCodeOf(err), err)
		}
	})
}

func TestHandleLeaseRenewAndDesiredLeases(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)

	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.FailoverGeneration = 2
	rep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")

	// Valid renewal grants 30 s lease.
	reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 2, Nonce: []byte("1234567890123456"), PeerRenewedRecently: true, ContainerRunning: true,
	})
	if !reply.GetGranted() || reply.GetRevoked() || reply.GetDurationMs() != 30_000 {
		t.Fatalf("unexpected valid lease reply: %+v", reply)
	}

	// Older generation gets revoked.
	oldReply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"),
	})
	if oldReply.GetGranted() || !oldReply.GetRevoked() || oldReply.GetCurrentGeneration() != 2 {
		t.Fatalf("expected revocation for stale gen 1, got %+v", oldReply)
	}

	// M1: agent Hello reports higher generation 5 -> restored control plane adopts 5 and revokes gen 2!
	f.AdoptAgentHello(ctx, "srv_standby", []*agentv1.DatabaseFailoverAgentState{{
		DatabaseId:        "svc_database",
		HighestGeneration: 5,
		VetoedGeneration:  4,
	}})
	mismatchReply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 2, Nonce: []byte("1234567890123456"),
	})
	if mismatchReply.GetGranted() || !mismatchReply.GetRevoked() || mismatchReply.GetCurrentGeneration() != 5 {
		t.Fatalf("expected M1 revocation after higher agent generation, got %+v", mismatchReply)
	}

	// DesiredDatabaseLeases opens UDP 51827 between P and R.
	desired := f.DesiredDatabaseLeases(ctx, map[string]string{
		"srv_primary": "10.111.255.2",
		"srv_standby": "10.111.255.3",
	})
	if len(desired["srv_primary"]) != 1 || desired["srv_primary"][0].GetRole() != "primary" || desired["srv_primary"][0].GetPeerMeshIp() != "10.111.255.3" {
		t.Fatalf("unexpected primary desired leases: %+v", desired["srv_primary"])
	}
	if len(desired["srv_standby"]) != 1 || desired["srv_standby"][0].GetRole() != "standby" || desired["srv_standby"][0].GetPeerMeshIp() != "10.111.255.2" {
		t.Fatalf("unexpected standby desired leases: %+v", desired["srv_standby"])
	}
}

func TestApplyFailoverLeaseOrder(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	was := fixtureReplica()
	next := fixtureReplica()
	next.AutomaticFailover = true
	next.FailoverGeneration = 1
	next.FailoverLeaseKey = make([]byte, 32)

	var order []string
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		order = append(order, server+":"+call.GetOperation().String()+":"+call.GetReplicaAddress())
		return &agentv1.PostgresReplicaResult{}, nil
	}
	if _, err := f.applyReplica(ctx, replicaEnv, was, next); err != nil {
		t.Fatalf("arm applyReplica failed: %v", err)
	}
	wantArm := []string{
		"srv_standby:OPERATION_ARM_LEASE:standby",
		"srv_primary:OPERATION_ARM_LEASE:primary",
	}
	if strings.Join(order, ",") != strings.Join(wantArm, ",") {
		t.Fatalf("arm order = %v, want %v", order, wantArm)
	}

	order = nil
	disarmed := fixtureReplica()
	disarmed.FailoverGeneration = 1
	if _, err := f.applyReplica(ctx, replicaEnv, next, disarmed); err != nil {
		t.Fatalf("disarm applyReplica failed: %v", err)
	}
	wantDisarm := []string{
		"srv_primary:OPERATION_DISARM_LEASE:",
		"srv_standby:OPERATION_DISARM_LEASE:",
	}
	if strings.Join(order, ",") != strings.Join(wantDisarm, ",") {
		t.Fatalf("disarm order = %v, want %v", order, wantDisarm)
	}
}

// TestHandleLeaseRenewAndVetoAtomicInterleaving verifies H6: under concurrent
// HandleLeaseRenew and vetoLocalFailoverLease calls, a lease renewal can NEVER
// return Granted without vetoLocalFailoverLease observing its new grant time.
// Uses a hook right between the veto check and the grant write so splitting the
// lock into two critical sections fails deterministically (C5).
func TestHandleLeaseRenewAndVetoAtomicInterleaving(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.FailoverGeneration = 2
	rep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")

	// Deterministic lock-split detector: launch vetoLocalFailoverLease while
	// HandleLeaseRenew is parked between checking inMemVeto and writing
	// lastGrantAt. While one lock covers both halves, vetoLocalFailoverLease
	// blocks until HandleLeaseRenew finishes writing lastGrantAt and unlocks.
	// If the lock is split, vetoLocalFailoverLease slips in immediately, reads
	// oldGrant, and HandleLeaseRenew still returns Granted.
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	oldGrant := base.Add(-40 * time.Second)
	var vetoSawGrant time.Time
	vetoDone := make(chan struct{})
	f.failover.mu.Lock()
	f.failover.nowFn = func() time.Time { return base }
	st := f.failover.dbLocked("svc_database")
	st.vetoedGen = 0
	st.lastGrantAt = oldGrant
	st.lastGrantGen = 2
	f.failover.onRenewAfterVetoCheck = func() {
		started := make(chan struct{})
		go func() {
			close(started)
			vetoSawGrant, _ = f.vetoLocalFailoverLease("svc_database", 2)
			close(vetoDone)
		}()
		<-started
		select {
		case <-vetoDone:
			// Lock was NOT held across check and write!
		case <-time.After(40 * time.Millisecond):
			// Expected: vetoLocalFailoverLease is blocked on h.failover.mu.
		}
	}
	f.failover.mu.Unlock()

	reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 2, Nonce: []byte("0123456789abcdef"),
	})
	<-vetoDone
	f.failover.mu.Lock()
	f.failover.onRenewAfterVetoCheck = nil
	f.failover.mu.Unlock()

	if !reply.GetGranted() {
		t.Fatalf("expected renewal to succeed before blocked veto, got %+v", reply)
	}
	if !vetoSawGrant.Equal(base) {
		t.Fatalf("H6 lock-split race violated! renew granted at %v while veto saw %v (want %v)", base, vetoSawGrant, base)
	}

	// Also stress concurrent unhooked interleavings.
	for i := range 40 {
		tNow := base.Add(time.Duration(i+1) * time.Second)
		tOld := tNow.Add(-40 * time.Second)
		f.failover.mu.Lock()
		f.failover.nowFn = func() time.Time { return tNow }
		cur := f.failover.dbLocked("svc_database")
		cur.vetoedGen = 0
		cur.lastGrantAt = tOld
		cur.lastGrantGen = 2
		f.failover.mu.Unlock()

		var wg sync.WaitGroup
		var r *agentv1.DatabaseLeaseReply
		var saw time.Time
		wg.Add(2)
		go func() {
			defer wg.Done()
			r = f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
				DatabaseId: "svc_database", Generation: 2, Nonce: []byte("0123456789abcdef"),
			})
		}()
		go func() {
			defer wg.Done()
			saw, _ = f.vetoLocalFailoverLease("svc_database", 2)
		}()
		wg.Wait()

		if r.GetGranted() && saw.Equal(tOld) {
			t.Fatalf("iteration %d: H6 race violated! renew granted at %v while veto saw stale grant %v", i, tNow, saw)
		}
		if !r.GetGranted() && !r.GetRevoked() {
			t.Fatalf("iteration %d: expected either Granted or Revoked, got %+v", i, r)
		}
	}
}

// TestFailoverHighWaterInMemVetoHelloAndUnauthorizedServers kills M9 mutations
// (C high-water check, C in-memory veto, Hello veto adoption) and proves M5
// (unrelated servers cannot inject Hello or witness claims).
func TestFailoverHighWaterInMemVetoHelloAndUnauthorizedServers(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.FailoverGeneration = 2
	rep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")

	// M5: unrelated server sending Hello or witness report MUST be ignored.
	f.AdoptAgentHello(ctx, "srv_stranger", []*agentv1.DatabaseFailoverAgentState{{
		DatabaseId: "svc_database", HighestGeneration: 99, VetoedGeneration: 99, LocallyFenced: true,
	}})
	f.HandleWitnessReport(ctx, "srv_stranger", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 2, VetoedGeneration: 99, LastGrantAgeMs: 90_000, AgentUptimeMs: 600_000,
	})
	if r := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 2, Nonce: []byte("1111111111111111"),
	}); !r.GetGranted() || r.GetRevoked() {
		t.Fatalf("unrelated server poisoned failover lease: %+v", r)
	}

	// C in-memory veto revokes gen 2 even when stored high-water mark is 0.
	f.vetoLocalFailoverLease("svc_database", 2)
	if r := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 2, Nonce: []byte("2222222222222222"),
	}); r.GetGranted() || !r.GetRevoked() {
		t.Fatalf("C in-memory veto failed to revoke gen 2: %+v", r)
	}
	f.releaseLocalFailoverVeto("svc_database", 2)

	// Hello veto adoption from authorized standby revokes gen 2 even when HighestGeneration == activeGen.
	f.AdoptAgentHello(ctx, "srv_standby", []*agentv1.DatabaseFailoverAgentState{{
		DatabaseId: "svc_database", HighestGeneration: 2, VetoedGeneration: 2,
	}})
	if r := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 2, Nonce: []byte("3333333333333333"),
	}); r.GetGranted() || !r.GetRevoked() {
		t.Fatalf("Hello veto adoption failed to revoke gen 2: %+v", r)
	}

	// Stored high-water mark > activeGen revokes gen 2 even with cleared in-memory veto.
	f.failover.mu.Lock()
	f.failover.dbLocked("svc_database").vetoedGen = 0
	f.failover.mu.Unlock()
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.AdoptDatabaseFailoverGeneration(ctx, "svc_database", 3, f.now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if r := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 2, Nonce: []byte("4444444444444444"),
	}); r.GetGranted() || !r.GetRevoked() {
		t.Fatalf("stored high-water mark 3 failed to revoke gen 2: %+v", r)
	}
}

// TestOfflinePrimaryDisarmKeepsStandbyGrantingUntilPrimaryDisarms verifies M2:
// turning failover off while P is offline to C queues P's disarm and keeps R
// armed and UDP 51827 open until P reconnects and completes its disarm job.
func TestOfflinePrimaryDisarmKeepsStandbyGrantingUntilPrimaryDisarms(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	armed := fixtureReplica()
	armed.AutomaticFailover = true
	armed.FailoverGeneration = 2
	armed.FailoverLeaseKey = make([]byte, 32)
	disarmed := fixtureReplica()
	disarmed.FailoverGeneration = 2

	var calls []string
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		calls = append(calls, server+":"+call.GetOperation().String())
		return &agentv1.PostgresReplicaResult{}, nil
	}

	// P is offline to C, R is online.
	f.up["srv_primary"] = false
	if _, err := f.applyFailoverLease(ctx, replicaEnv, armed, disarmed); err != nil {
		t.Fatalf("applyFailoverLease while P offline: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("expected R to stay armed while P is offline, got immediate calls %v", calls)
	}
	// DesiredDatabaseLeases MUST keep UDP 51827 open between P and R while deferred disarm is queued.
	desired := f.DesiredDatabaseLeases(ctx, map[string]string{
		"srv_primary": "10.111.255.2",
		"srv_standby": "10.111.255.3",
	})
	if len(desired["srv_standby"]) != 1 || len(desired["srv_primary"]) != 1 {
		t.Fatalf("expected UDP 51827 kept open during deferred disarm, got %+v", desired)
	}

	// Now P reconnects: retryReplicaJobs disarms P FIRST, then disarms R, then closes UDP 51827.
	f.up["srv_primary"] = true
	f.retryReplicaJobs(ctx)
	want := "srv_primary:OPERATION_DISARM_LEASE,srv_standby:OPERATION_DISARM_LEASE"
	if strings.Join(calls, ",") != want {
		t.Fatalf("deferred disarm sequence = %v, want %s", calls, want)
	}
	desiredAfter := f.DesiredDatabaseLeases(ctx, map[string]string{
		"srv_primary": "10.111.255.2",
		"srv_standby": "10.111.255.3",
	})
	if len(desiredAfter["srv_standby"]) != 0 {
		t.Fatalf("expected UDP 51827 removed after deferred disarm finished, got %+v", desiredAfter)
	}
}

// TestConfigureDatabaseFailoverChecksAndUpgradesLinks verifies M11:
// arming refuses an un-repointable link up front, upgrades legacy short-name
// links to Link.private_name in the arming plan, and notes reach warnings.
func TestConfigureDatabaseFailoverChecksAndUpgradesLinks(t *testing.T) {
	ctx := t.Context()

	t.Run("refuses un-repointable link at arming time", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		// Link with URL variable missing a managed template (cannot be repointed).
		f.save(t, "variable", replicaEnv, "DATABASE_URL", "var_bad", &spec.Variable{Value: "postgres://static-host/app"}, "")
		f.save(t, "link", replicaEnv, "api-db", "lnk_bad", &spec.Link{
			Service: "db",
			Engine:  spec.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Sets: []*spec.LinkSet{{
				Name: "DATABASE_URL",
				Part: spec.LinkPart_LINK_PART_URL,
			}},
		}, "")
		_, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true,
		}))
		if reasonCodeOf(err) != "replica_link_cutover" || !strings.Contains(err.Error(), "api-db") {
			t.Fatalf("expected replica_link_cutover naming api-db, got reason=%q err=%v", reasonCodeOf(err), err)
		}
	})

	t.Run("refuses un-repointable standby read link at arming time", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		// Read-only link pointing at srv_standby (so UpgradeServiceLinksToPrivateName
		// leaves it alone), whose URL variable has no managed template so
		// repointReplicaLinks (failover.go dry-run) MUST refuse it (C5).
		f.save(t, "variable", replicaEnv, "REPLICA_DATABASE_URL", "var_bad_rep", &spec.Variable{Value: "postgres://static-host/app"}, "")
		f.save(t, "link", replicaEnv, "reader-db", "lnk_bad_rep", &spec.Link{
			Service:       "db",
			ReplicaServer: "srv_standby",
			Engine:        spec.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Sets: []*spec.LinkSet{{
				Name: "REPLICA_DATABASE_URL",
				Part: spec.LinkPart_LINK_PART_URL,
			}},
		}, "")
		_, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true,
		}))
		if reasonCodeOf(err) != "replica_link_cutover" || !strings.Contains(err.Error(), "reader-db") {
			t.Fatalf("expected replica_link_cutover naming reader-db, got reason=%q err=%v", reasonCodeOf(err), err)
		}
	})

	t.Run("upgrades legacy link to private_name and notes missing reach to standby", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		// Add a 4th app server srv_app with no mesh peer path to srv_standby, running app "web" using short name "db".
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			return tx.CreateServer(ctx, store.Server{ID: "srv_app", Name: "app-1", CreatedAt: f.now(), CertSerial: "app1", CertNotAfter: f.now().Add(time.Hour)})
		}); err != nil {
			t.Fatal(err)
		}
		f.save(t, "variable", replicaEnv, "DB_HOST", "var_host", &spec.Variable{Value: "db"}, "")
		f.save(t, "link", replicaEnv, "web-db", "lnk_web", &spec.Link{
			Service: "db",
			Engine:  spec.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Sets: []*spec.LinkSet{{
				Name: "DB_HOST",
				Part: spec.LinkPart_LINK_PART_HOST,
			}},
		}, "")
		f.save(t, "service", replicaEnv, "web", "svc_web", &spec.Service{
			Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.27"}},
		}, "srv_app", store.Use{Kind: "variable", Name: "DB_HOST"})

		if _, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true,
		})); err != nil {
			t.Fatalf("ConfigureDatabaseFailover failed: %v", err)
		}
		var sawPrivateNameEdit, sawUpgradeNote, sawNoPathNote bool
		for _, ed := range f.plans.Edits {
			if lnk, ok := ed.Spec.(*spec.Link); ok && strings.HasPrefix(lnk.GetPrivateName(), "db.") {
				sawPrivateNameEdit = true
			}
		}
		for _, n := range f.plans.Notes {
			if n.Reason == "database_failover_links_upgraded" {
				sawUpgradeNote = true
			}
			if n.Reason == "promotion_no_path" && strings.Contains(n.Message, "web") {
				sawNoPathNote = true
			}
		}
		if !sawPrivateNameEdit || !sawUpgradeNote || !sawNoPathNote {
			t.Fatalf("missing M11 arming link upgrade/reach outputs: edit=%v upgradeNote=%v noPathNote=%v notes=%+v",
				sawPrivateNameEdit, sawUpgradeNote, sawNoPathNote, f.plans.Notes)
		}
	})
}

// TestManualPromoteArmedPrimaryAwayWaits35sBarrier verifies M12 & C7: manual
// Promote replica on an armed database when P is away waits until 35 s have
// passed since R's last lease grant, then re-vetoes on C and R and verifies
// their grant ages before calling OPERATION_PROMOTE.
func TestManualPromoteArmedPrimaryAwayWaits35sBarrier(t *testing.T) {
	ctx := t.Context()

	t.Run("waits 35s barrier and re-vetoes before promote", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.failover.startedAt = f.failover.nowMono().Add(-time.Minute)
		was := fixtureReplica()
		was.AutomaticFailover = true
		was.FailoverGeneration = 1
		next := proto.CloneOf(was)
		next.Promoted = true
		next.PrimaryAway = true
		next.AutomaticFailover = false
		next.FailoverGeneration = 2

		f.up["srv_primary"] = false
		var waits []time.Duration
		var order []string
		vetoCalls := 0
		f.failover.barrierWait = func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			order = append(order, "WAIT")
			return nil
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			order = append(order, call.GetOperation().String())
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
				vetoCalls++
				if vetoCalls == 1 {
					// R granted a lease 10 s ago, so 25 s remain until the 35 s barrier.
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 10_000, AgentUptimeMs: 600_000}, nil
				}
				// After waiting 25 s, re-veto confirms 35 s have elapsed.
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 36_000, AgentUptimeMs: 625_000}, nil
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}

		if _, err := f.promoteReplicaFrom(ctx, replicaEnv, was, next); err != nil {
			t.Fatalf("promoteReplicaFrom failed: %v", err)
		}
		if len(waits) != 1 || waits[0] != 25*time.Second {
			t.Fatalf("manual promote waits = %v, want [25s]", waits)
		}
		wantOrder := "OPERATION_VETO_LEASE,WAIT,OPERATION_VETO_LEASE,OPERATION_PROMOTE,OPERATION_DISARM_LEASE"
		if strings.Join(order, ",") != wantOrder {
			t.Fatalf("manual promote order = %v, want %s", order, wantOrder)
		}
	})

	t.Run("re-waits if primary sneaked in a grant during barrier wait (C7)", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.failover.startedAt = f.failover.nowMono().Add(-time.Minute)
		was := fixtureReplica()
		was.AutomaticFailover = true
		was.FailoverGeneration = 1
		next := proto.CloneOf(was)
		next.Promoted = true
		next.PrimaryAway = true
		next.AutomaticFailover = false
		next.FailoverGeneration = 2

		f.up["srv_primary"] = false
		var waits []time.Duration
		vetoCalls := 0
		f.failover.barrierWait = func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
				vetoCalls++
				switch vetoCalls {
				case 1:
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 15_000, AgentUptimeMs: 600_000}, nil
				case 2:
					// Simulate C7 race: a renewal slipped in during the first wait (5 s ago).
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 5_000, AgentUptimeMs: 620_000}, nil
				default:
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 36_000, AgentUptimeMs: 650_000}, nil
				}
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}

		if _, err := f.promoteReplicaFrom(ctx, replicaEnv, was, next); err != nil {
			t.Fatalf("promoteReplicaFrom failed: %v", err)
		}
		if len(waits) != 2 || waits[0] != 20*time.Second || waits[1] != 30*time.Second {
			t.Fatalf("expected second wait after sneaky grant, got waits=%v", waits)
		}
		if vetoCalls != 3 {
			t.Fatalf("vetoCalls = %d, want 3", vetoCalls)
		}
	})
	t.Run("waits for a live grant below the vetoed generation", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		now := time.Unix(600, 0)
		f.failover.monoNow = func() time.Time { return now }
		f.failover.startedAt = now.Add(-10 * time.Minute)
		was := fixtureReplica()
		was.AutomaticFailover, was.FailoverGeneration = true, 1
		next := proto.CloneOf(was)
		next.Promoted, next.PrimaryAway = true, true
		next.AutomaticFailover, next.FailoverGeneration = false, was.GetFailoverGeneration()+3
		f.up["srv_primary"] = false

		f.failover.mu.Lock()
		st := f.failover.dbLocked(was.GetDatabaseId())
		st.lastGrantAt, st.lastGrantGen = now.Add(-time.Second), was.GetFailoverGeneration()
		f.failover.mu.Unlock()

		var waits []time.Duration
		f.failover.barrierWait = func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			now = now.Add(d)
			return nil
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
				if call.GetGeneration() != next.GetFailoverGeneration()-1 {
					t.Fatalf("unexpected veto generation %d", call.GetGeneration())
				}
				return &agentv1.PostgresReplicaResult{VetoedGeneration: call.GetGeneration(), LastGrantAgeMs: 90_000, AgentUptimeMs: 600_000}, nil
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}
		if _, err := f.promoteReplicaFrom(ctx, replicaEnv, was, next); err != nil {
			t.Fatal(err)
		}
		if len(waits) != 1 || waits[0] != 34*time.Second {
			t.Fatalf("manual promotion waits = %v, want [34s]", waits)
		}
	})
	t.Run("waits for the control server's own startup barrier", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		now := time.Unix(100, 0)
		f.failover.monoNow = func() time.Time { return now }
		f.failover.startedAt = now.Add(-5 * time.Second)
		was := fixtureReplica()
		was.AutomaticFailover, was.FailoverGeneration = true, 1
		next := proto.CloneOf(was)
		next.Promoted, next.PrimaryAway = true, true
		next.AutomaticFailover, next.FailoverGeneration = false, 2
		f.up["srv_primary"] = false
		var waits []time.Duration
		f.failover.barrierWait = func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			now = now.Add(d)
			return nil
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 90_000, AgentUptimeMs: 600_000}, nil
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}
		if _, err := f.promoteReplicaFrom(ctx, replicaEnv, was, next); err != nil {
			t.Fatal(err)
		}
		if len(waits) != 1 || waits[0] != 30*time.Second {
			t.Fatalf("manual promotion waits = %v, want [30s]", waits)
		}
	})
}

// TestApplyFailoverLeaseDisarmsStandbyDirectlyWhenPrimaryRevoked verifies C4:
// if a compromised/revoked primary server is removed, applyFailoverLease does
// not contact the revoked primary and disarms the standby directly.
func TestApplyFailoverLeaseDisarmsStandbyDirectlyWhenPrimaryRevoked(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		return tx.RevokeServer(ctx, "srv_primary", f.now())
	}); err != nil {
		t.Fatal(err)
	}
	armed := fixtureReplica()
	armed.AutomaticFailover = true
	armed.FailoverGeneration = 2
	armed.FailoverLeaseKey = make([]byte, 32)
	disarmed := fixtureReplica()
	disarmed.FailoverGeneration = 2

	var calls []string
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		calls = append(calls, server+":"+call.GetOperation().String())
		return &agentv1.PostgresReplicaResult{}, nil
	}
	if _, err := f.applyFailoverLease(ctx, replicaEnv, armed, disarmed); err != nil {
		t.Fatalf("applyFailoverLease failed: %v", err)
	}
	if strings.Join(calls, ",") != "srv_standby:OPERATION_DISARM_LEASE" {
		t.Fatalf("calls = %v, want only standby disarm", calls)
	}
}

type fakeFailoverAgent struct {
	mu    sync.Mutex
	state map[resource.Ref]proto.Message
}

func (a *fakeFailoverAgent) Plan(_ context.Context, desired []resource.Desired) ([]resource.Step, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	steps := make([]resource.Step, 0, len(desired))
	for i := range desired {
		d := &desired[i]
		cur := a.state[d.Ref]
		switch {
		case cur == nil && d.Spec != nil:
			steps = append(steps, resource.Step{Ref: d.Ref, Action: resource.ActionCreate})
		case cur != nil && d.Spec == nil:
			steps = append(steps, resource.Step{Ref: d.Ref, Action: resource.ActionDelete})
		case cur != nil && d.Spec != nil && !proto.Equal(cur, d.Spec):
			steps = append(steps, resource.Step{Ref: d.Ref, Action: resource.ActionUpdate})
		}
	}
	return steps, nil
}

func (a *fakeFailoverAgent) Apply(_ context.Context, step resource.Step, desired proto.Message) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if desired == nil || step.Action == resource.ActionDelete {
		delete(a.state, step.Ref)
		return nil
	}
	a.state[step.Ref] = proto.Clone(desired)
	return nil
}

func (a *fakeFailoverAgent) Observe(_ context.Context, refs []resource.Ref) ([]proto.Message, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]proto.Message, len(refs))
	for i, ref := range refs {
		if cur := a.state[ref]; cur != nil {
			out[i] = proto.Clone(cur)
		}
	}
	return out, nil
}

type fakeFailoverAgents struct {
	mu     sync.Mutex
	agents map[string]*fakeFailoverAgent
	online map[string]bool
}

func (a *fakeFailoverAgents) Agent(server string) (resource.Agent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.online[server] {
		return nil, false
	}
	return a.agents[server], a.agents[server] != nil
}

type noopBackups struct{}

func (noopBackups) ListBackups(context.Context, *connect.Request[v1.ListBackupsRequest]) (*connect.Response[v1.ListBackupsResponse], error) {
	return connect.NewResponse(&v1.ListBackupsResponse{}), nil
}

// TestRemovePrimaryServerThenPromoteAndRemoveReplica verifies D1 end-to-end:
// for every removal mode (move, leave, stop, compromised_leave, compromised_move),
// removing an armed failover primary's server disarms failover while keeping the
// database on the panel and leaving the standby intact so PromoteDatabaseReplica
// (and RemoveDatabaseReplica) succeed cleanly afterwards.
func TestRemovePrimaryServerThenPromoteAndRemoveReplica(t *testing.T) {
	modes := []struct {
		name      string
		req       revision.RemoveServer
		wantFence string
	}{
		{name: "move", req: revision.RemoveServer{Server: "srv_primary", Apps: revision.AppsMove, MoveTo: "srv_other"}, wantFence: "fence_removed"},
		{name: "leave", req: revision.RemoveServer{Server: "srv_primary", Apps: revision.AppsLeave}, wantFence: "fence_removed"},
		{name: "stop", req: revision.RemoveServer{Server: "srv_primary", Apps: revision.AppsStop}, wantFence: "fence_removed"},
		{name: "compromised_leave", req: revision.RemoveServer{Server: "srv_primary", Apps: revision.AppsLeave, Compromised: true}, wantFence: "fence_revoked"},
		{name: "compromised_move", req: revision.RemoveServer{Server: "srv_primary", Apps: revision.AppsMove, MoveTo: "srv_other", Compromised: true}, wantFence: "fence_revoked"},
	}

	setupReal := func(t *testing.T) (*Handler, *revision.Engine, *fakeFailoverAgents, map[string]bool, *[]string) {
		t.Helper()
		ctx := t.Context()
		db, _ := storetest.Open(t, store.SQLite)
		kinds := resource.NewRegistry(
			scope.ProjectType{},
			scope.EnvironmentType{},
			&service.Driver{},
			&volume.Driver{},
			&database.UserDriver{},
			&database.LogicalDriver{},
			backuppolicy.Type{},
			pgreplica.Type{},
			variable.Type{},
			variable.SecretType{},
		)
		keeper := secretstest.Keeper(db, kinds)
		agents := &fakeFailoverAgents{
			agents: map[string]*fakeFailoverAgent{
				"srv_primary": {state: map[resource.Ref]proto.Message{}},
				"srv_standby": {state: map[resource.Ref]proto.Message{}},
				"srv_other":   {state: map[resource.Ref]proto.Message{}},
			},
			online: map[string]bool{"srv_primary": true, "srv_standby": true, "srv_other": true},
		}
		var nowMu sync.Mutex
		now := time.Unix(1770000000, 0)
		getNow := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}
		eng := revision.New(db, kinds, agents, keeper, slog.New(slog.DiscardHandler))
		h := New(replicaChangeAPI{}, agentapi.NewAgents(kinds, slog.New(slog.DiscardHandler)), noopBackups{}, db, keeper, slog.New(slog.DiscardHandler))
		h.now = getNow
		h.FailoverWith(func() string { return "srv_other" }, func() {})
		h.failover.nowFn = getNow
		h.failover.barrierWait = func(_ context.Context, d time.Duration) error {
			nowMu.Lock()
			now = now.Add(d)
			nowMu.Unlock()
			return nil
		}
		h.ReplicasWith(eng, func(context.Context) (*v1.GetServerMeshResponse, error) {
			return &v1.GetServerMeshResponse{
				Servers: []*v1.ServerMesh{
					{ServerId: "srv_other", Name: "ctrl-1", Address: "10.111.255.1/32"},
					{ServerId: "srv_primary", Name: "db-1", Address: "10.111.255.2/32", Peers: []*v1.ServerMeshPeer{{ServerId: "srv_standby", Name: "db-2", Running: true, Path: "direct"}}},
					{ServerId: "srv_standby", Name: "db-2", Address: "10.111.255.3/32", Peers: []*v1.ServerMeshPeer{{ServerId: "srv_primary", Name: "db-1", Running: true, Path: "direct"}}},
				},
			}, nil
		})
		up := map[string]bool{"srv_primary": true, "srv_standby": true, "srv_other": true}
		h.replicaConnected = func(server string) bool { return up[server] }
		var rpcLog []string
		h.replicaRPC = func(_ context.Context, server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			rpcLog = append(rpcLog, server+":"+call.GetOperation().String())
			if !up[server] {
				return nil, resource.ErrNotConnected
			}
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
				return &agentv1.PostgresReplicaResult{
					Address:             "10.112.0.2",
					Port:                5432,
					Major:               17,
					Image:               replicaImage,
					PrimaryVolume:       "primary-volume",
					Container:           "primary-container",
					WalLimitMib:         128,
					CurrentRetention:    proto.Int64(128),
					ReviewsWalRetention: true,
				}, nil
			case agentv1.PostgresReplicaCall_OPERATION_PREPARE:
				return &agentv1.PostgresReplicaResult{Address: "10.112.1.2"}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				st := "catching_up"
				if up["srv_primary"] {
					st = "streaming"
				}
				return &agentv1.PostgresReplicaResult{
					State:       st,
					InRecovery:  true,
					Address:     "10.112.1.2",
					ReceivedLsn: "0/5000000",
					ReplayUnix:  getNow().Add(-5 * time.Second).Unix(),
				}, nil
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				return &agentv1.PostgresReplicaResult{VetoedGeneration: call.GetGeneration(), LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateOrganization(ctx, store.Organization{ID: "org_1", Name: "default", CreatedAt: now})
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, s := range []struct{ id, name string }{{"srv_primary", "db-1"}, {"srv_standby", "db-2"}, {"srv_other", "ctrl-1"}} {
				if err := tx.CreateServer(ctx, store.Server{ID: s.id, Name: s.name, CertSerial: s.id, CreatedAt: now, CertNotAfter: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		applyPlan := func(p *revision.Plan) {
			t.Helper()
			if err := eng.Apply(ctx, p.Change); err != nil {
				t.Fatalf("Apply(%s) failed: %v", p.Summary, err)
			}
		}

		// Create project + environment + managed volume + armed PostgreSQL service + user + armed standby.
		projPlan, err := eng.Propose(ctx, revision.Proposal{
			Summary: "Create shop", Actor: "usr_test",
			Edits: []revision.Edit{
				{Ref: resource.Ref{Kind: scope.ProjectKind, Scope: "org_1", Name: "shop"}, Spec: &spec.Project{DisplayName: "Shop"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		applyPlan(projPlan)
		var envID string
		if err := db.View(ctx, func(tx *store.Tx) error {
			rows, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
			if err != nil {
				return err
			}
			envID = rows[0].ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		svcSpec := fixturePrimary()
		svcSpec.DatabaseFailover = &spec.DatabaseFailover{
			Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
			WaitSeconds: 45, MaxLagSeconds: 30,
		}
		dbPlan, err := eng.Propose(ctx, revision.Proposal{
			Summary: "Deploy armed db", Actor: "usr_test",
			Edits: []revision.Edit{
				{Ref: resource.Ref{Kind: "volume", Scope: envID, Name: "data"}, Spec: &spec.Volume{Driver: "local"}, Servers: []string{"srv_primary"}},
				{Ref: resource.Ref{Kind: "service", Scope: envID, Name: "db"}, Spec: svcSpec, Servers: []string{"srv_primary"}, SetsDatabaseFailover: true},
				{Ref: resource.Ref{Kind: variable.SecretKind, Scope: envID, Name: "APP_PW"}, Spec: &spec.Secret{Value: "supersecretpassword123456"}},
				{Ref: resource.Ref{Kind: database.UserKind, Scope: envID, Name: "app"}, Spec: &spec.DatabaseUser{Service: "db", Password: "APP_PW"}, Servers: []string{"srv_primary"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		applyPlan(dbPlan)
		var dbID string
		for _, r := range dbPlan.Resources {
			if r.Ref.Kind == "service" && r.Ref.Name == "db" {
				dbID = r.ID
			}
		}

		repSpec := fixtureReplica()
		repSpec.DatabaseId = dbID
		repSpec.AutomaticFailover = true
		repSpec.FailoverGeneration = 2
		repSpec.FailoverLeaseKey = make([]byte, 32)
		repPlan, err := eng.Propose(ctx, revision.Proposal{
			Summary: "Add armed standby", Actor: "usr_test",
			Edits: []revision.Edit{
				{Ref: resource.Ref{Kind: pgreplica.Kind, Scope: envID, Name: "dbr_1"}, Spec: repSpec, Servers: []string{"srv_standby"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		applyPlan(repPlan)
		rpcLog = nil
		return h, eng, agents, up, &rpcLog
	}

	for _, tc := range modes {
		t.Run("promote_after_"+tc.name, func(t *testing.T) {
			ctx := t.Context()
			h, eng, agents, up, rpcLog := setupReal(t)
			if tc.req.Compromised {
				agents.mu.Lock()
				agents.online["srv_primary"] = false
				agents.mu.Unlock()
				up["srv_primary"] = false
			}

			remPlan, err := eng.RemoveServer(ctx, tc.req, revision.By{Actor: "usr_test"})
			if err != nil {
				t.Fatalf("RemoveServer(%s) failed: %v", tc.name, err)
			}
			if err := eng.Apply(ctx, remPlan.Change); err != nil {
				t.Fatalf("Apply RemoveServer(%s) failed: %v", tc.name, err)
			}
			agents.mu.Lock()
			agents.online["srv_primary"] = false
			agents.mu.Unlock()
			up["srv_primary"] = false

			// Database must stay visible on the panel in EVERY removal mode.
			listRes, err := h.ListDatabases(ctx, connect.NewRequest(&v1.ListDatabasesRequest{}))
			if err != nil {
				t.Fatalf("ListDatabases failed: %v", err)
			}
			if len(listRes.Msg.GetDatabases()) != 1 {
				t.Fatalf("%s: expected database to stay on panel, got %d databases", tc.name, len(listRes.Msg.GetDatabases()))
			}
			dbID := listRes.Msg.GetDatabases()[0].GetId()

			repRes, err := h.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: dbID}))
			if err != nil {
				t.Fatalf("ListDatabaseReplicas failed: %v", err)
			}
			if len(repRes.Msg.GetReplicas()) != 1 || !repRes.Msg.GetReplicas()[0].GetCanPromote() {
				t.Fatalf("%s: expected promotable standby after primary server removal, got %+v", tc.name, repRes.Msg.GetReplicas())
			}
			if got := repRes.Msg.GetFailover().GetReasonCode(); got != "failover_primary_removed" {
				t.Fatalf("%s: failover reason_code = %q, want failover_primary_removed", tc.name, got)
			}
			if reason := repRes.Msg.GetFailover().GetReason(); strings.Contains(reason, "remove the standby") {
				t.Fatalf("%s: failover reason must not suggest removing the standby: %q", tc.name, reason)
			}
			// E5: in move mode, removing srv_primary must NEVER start an empty
			// primary database, volume, or user on srv_other while the replica
			// holds the data on srv_standby.
			if tc.req.Apps == revision.AppsMove {
				agents.agents["srv_other"].mu.Lock()
				for ref := range agents.agents["srv_other"].state {
					if ref.Kind == "service" || ref.Kind == "volume" || ref.Kind == database.UserKind {
						agents.agents["srv_other"].mu.Unlock()
						t.Fatalf("%s: move removal started empty resource %v on srv_other while standby holds data", tc.name, ref)
					}
				}
				agents.agents["srv_other"].mu.Unlock()
			}

			// Promote replica must succeed and move the database onto srv_standby!
			*rpcLog = nil
			promRes, err := h.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{
				Id: dbID, Server: "srv_standby",
			}))
			if err != nil {
				t.Fatalf("%s: PromoteDatabaseReplica failed: %v", tc.name, err)
			}
			if err := eng.Apply(ctx, promRes.Msg.GetChange().GetId()); err != nil {
				t.Fatalf("%s: Apply PromoteDatabaseReplica failed: %v", tc.name, err)
			}
			if !strings.Contains(strings.Join(*rpcLog, ","), "srv_standby:OPERATION_PROMOTE") {
				t.Fatalf("%s: expected OPERATION_PROMOTE on srv_standby, got %v", tc.name, *rpcLog)
			}

			afterRep, err := h.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: dbID}))
			if err != nil {
				t.Fatalf("ListDatabaseReplicas after promote: %v", err)
			}
			if len(afterRep.Msg.GetReplicas()) != 1 || afterRep.Msg.GetReplicas()[0].GetState() != tc.wantFence {
				t.Fatalf("%s: retired replica state after promote = %+v, want %q", tc.name, afterRep.Msg.GetReplicas(), tc.wantFence)
			}
		})
	}

	t.Run("remove_standby_after_primary_removal", func(t *testing.T) {
		ctx := t.Context()
		h, eng, agents, up, rpcLog := setupReal(t)
		remPlan, err := eng.RemoveServer(ctx, revision.RemoveServer{Server: "srv_primary", Apps: revision.AppsLeave}, revision.By{Actor: "usr_test"})
		if err != nil {
			t.Fatalf("RemoveServer(leave) failed: %v", err)
		}
		if err := eng.Apply(ctx, remPlan.Change); err != nil {
			t.Fatalf("Apply RemoveServer(leave) failed: %v", err)
		}
		agents.mu.Lock()
		agents.online["srv_primary"] = false
		agents.mu.Unlock()
		up["srv_primary"] = false

		listRes, err := h.ListDatabases(ctx, connect.NewRequest(&v1.ListDatabasesRequest{}))
		if err != nil || len(listRes.Msg.GetDatabases()) != 1 {
			t.Fatalf("ListDatabases = %+v, %v", listRes, err)
		}
		dbID := listRes.Msg.GetDatabases()[0].GetId()
		*rpcLog = nil
		delRes, err := h.RemoveDatabaseReplica(ctx, connect.NewRequest(&v1.RemoveDatabaseReplicaRequest{
			Id: dbID, Server: "srv_standby",
		}))
		if err != nil {
			t.Fatalf("RemoveDatabaseReplica after primary server removal failed: %v", err)
		}
		// E4: removing the last reachable replica after primary removal must
		// carry the last-copy warning note and require a passkey.
		delRec, err := eng.Change(ctx, delRes.Msg.GetChange().GetId())
		if err != nil {
			t.Fatalf("read remove-replica change: %v", err)
		}
		if !delRec.Plan.HasLastCopyReplicaRemoval() {
			t.Fatalf("expected HasLastCopyReplicaRemoval() on last-copy removal plan, notes=%+v", delRec.Plan.Notes)
		}
		if !slices.ContainsFunc(delRec.Plan.Notes, func(n revision.Note) bool {
			return n.Reason == "database_replica_remove_last_copy" && strings.Contains(n.Message, "only reachable copy") && strings.Contains(n.Message, "passkey")
		}) {
			t.Fatalf("expected clear last-copy warning note with passkey requirement, got %+v", delRec.Plan.Notes)
		}
		if err := eng.Apply(ctx, delRes.Msg.GetChange().GetId()); err != nil {
			t.Fatalf("Apply RemoveDatabaseReplica failed: %v", err)
		}
		joined := strings.Join(*rpcLog, ",")
		if !strings.Contains(joined, "srv_standby:OPERATION_REMOVE") {
			t.Fatalf("expected OPERATION_REMOVE on srv_standby, got %v", *rpcLog)
		}
		if strings.Contains(joined, "srv_primary:") {
			t.Fatalf("must not contact revoked primary during standby removal, got %v", *rpcLog)
		}
	})

	t.Run("unplaced_database_later_edit_has_clean_placement_error", func(t *testing.T) {
		ctx := t.Context()
		h, eng, agents, up, _ := setupReal(t)
		remPlan, err := eng.RemoveServer(ctx, revision.RemoveServer{Server: "srv_primary", Apps: revision.AppsLeave}, revision.By{Actor: "usr_test"})
		if err != nil {
			t.Fatalf("RemoveServer(leave) failed: %v", err)
		}
		if err := eng.Apply(ctx, remPlan.Change); err != nil {
			t.Fatalf("Apply RemoveServer(leave) failed: %v", err)
		}
		agents.mu.Lock()
		agents.online["srv_primary"] = false
		agents.mu.Unlock()
		up["srv_primary"] = false

		var svcRef resource.Ref
		var svcBase int
		for _, r := range remPlan.Resources {
			if r.Ref.Kind == "service" && r.Ref.Name == "db" {
				svcRef = r.Ref
			}
		}
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			row, err := tx.GetResource(ctx, string(svcRef.Kind), svcRef.Scope, svcRef.Name)
			if err != nil {
				return err
			}
			svcBase = row.Revision
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		edited := fixturePrimary()
		edited.GetApp().Env = map[string]string{"X": "1"}
		_, err = eng.Propose(ctx, revision.Proposal{
			Summary: "Edit unplaced db",
			Actor:   "usr_test",
			Edits:   []revision.Edit{{Ref: svcRef, Spec: edited, Base: svcBase}},
		})
		if err == nil {
			t.Fatal("expected placement refusal when editing unplaced database without servers")
		}
		if strings.Contains(err.Error(), "ran on ,") {
			t.Fatalf("E4: placement error had blank server list: %v", err)
		}
		if !strings.Contains(err.Error(), "has no server in the fleet") {
			t.Fatalf("unexpected placement error: %v", err)
		}
	})
}

// TestCheck3StaleLocallyFencedSkipsDrain verifies E3: a running healthy primary
// whose agent still reports a stale LocallyFenced flag from an older generation
// (after rebuild without re-arming and failback) must NOT be treated as away;
// TestCheck3StaleLocallyFencedSkipsDrain verifies E3 (and F4): both guards
// preventing a stale LocallyFenced flag from skipping a planned switchover's
// drain are pinned independently:
//  1. AutomaticFailover gate: when failover is off, even a same-generation
//     LocallyFenced flag on a healthy primary drains normally.
//  2. Generation gate: when failover is armed at generation 3, an older
//     LocallyFenced flag from generation 2 on a healthy primary drains normally.
func TestCheck3StaleLocallyFencedSkipsDrain(t *testing.T) {
	for _, tc := range []struct {
		name              string
		automaticFailover bool
		replicaGen        uint64
		agentGen          uint64
	}{
		{
			name:              "AutomaticFailover gate ignores same-gen flag when failover is off",
			automaticFailover: false,
			replicaGen:        2,
			agentGen:          2,
		},
		{
			name:              "generation gate ignores older-gen flag while failover is armed",
			automaticFailover: true,
			replicaGen:        3,
			agentGen:          2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := setupFailoverFixture(t, false)
			svc := fixturePrimary()
			svc.DatabaseFailover = &spec.DatabaseFailover{
				Enabled: tc.automaticFailover, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
				WaitSeconds: 45, MaxLagSeconds: 30,
			}
			f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
			rep := fixtureReplica()
			rep.AutomaticFailover = tc.automaticFailover
			rep.FailoverGeneration = tc.replicaGen
			if tc.automaticFailover {
				rep.FailoverLeaseKey = make([]byte, 32)
			}
			f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")
			f.AdoptAgentHello(ctx, "srv_primary", []*agentv1.DatabaseFailoverAgentState{{
				DatabaseId: "svc_database", HighestGeneration: tc.agentGen, LocallyFenced: true, LeaseArmed: false,
			}})

			var primaryCalls []string
			inner := f.ask
			f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				if server == "srv_primary" {
					primaryCalls = append(primaryCalls, call.GetOperation().String())
					switch call.GetOperation() {
					case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
						return &agentv1.PostgresReplicaResult{State: "streaming", Address: "10.112.1.2", LagBytes: proto.Int64(0)}, nil
					case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
						return &agentv1.PostgresReplicaResult{
							Address:       "10.112.0.2",
							Port:          5432,
							Major:         rep.GetMajor(),
							Image:         rep.GetImage(),
							PrimaryVolume: rep.GetPrimaryVolume(),
							Container:     "primary-container",
						}, nil
					default:
					}
				}
				return inner(server, call)
			}
			if _, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{
				Id: "svc_database", Server: "srv_standby",
			})); err != nil {
				t.Fatalf("PromoteDatabaseReplica failed: %v", err)
			}
			var away bool
			for _, ed := range f.plans.Edits {
				if r, ok := ed.Spec.(*spec.PostgresReplica); ok {
					away = r.GetPrimaryAway()
				}
			}
			if away {
				t.Fatal("a running primary with a stale LocallyFenced flag was planned as away (drain skipped)")
			}
			if !slices.Contains(primaryCalls, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS.String()) ||
				!slices.Contains(primaryCalls, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY.String()) {
				t.Fatalf("expected planned switchover to inspect running primary, calls=%v", primaryCalls)
			}
			for _, n := range f.plans.Notes {
				if strings.Contains(n.Message, "locally disarmed") {
					t.Fatalf("planned switchover wrongly claimed primary was locally disarmed: %+v", n)
				}
			}
		})
	}
}

// TestCheck3StaleLocallyFencedAllowsArming verifies P1: a stale LocallyFenced
// flag from an older generation (gen < replica.FailoverGeneration) must NOT
// block ListDatabaseReplicas or ConfigureDatabaseFailover from turning failover
// back on.
func TestCheck3StaleLocallyFencedAllowsArming(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	rep := fixtureReplica()
	rep.FailoverGeneration = 3
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")
	f.AdoptAgentHello(ctx, "srv_primary", []*agentv1.DatabaseFailoverAgentState{{
		DatabaseId: "svc_database", HighestGeneration: 2, LocallyFenced: true, LeaseArmed: false,
	}})

	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	if fo.GetState() != "off" || !fo.GetCanEnable() || fo.GetReasonCode() != "" {
		t.Fatalf("stale LocallyFenced blocked panel status: state=%q canEnable=%v code=%q reason=%q", fo.GetState(), fo.GetCanEnable(), fo.GetReasonCode(), fo.GetReason())
	}
	if _, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
		Id: "svc_database", Enabled: true, WaitSeconds: 45, MaxLagSeconds: 30,
	})); err != nil {
		t.Fatalf("ConfigureDatabaseFailover refused despite stale LocallyFenced flag from older generation: %v", err)
	}
}

// TestPromoteReplicaAfterPrimaryLocalDisarm verifies D2 on the control plane:
// when P reports LocallyFenced=true after `dockwell agent disarm-failover
// --stop-primary` and reconnects, ListDatabaseReplicas explains what happened
// (failover_primary_locally_fenced) with CanPromote=true, and
// PromoteDatabaseReplica succeeds without blocking on replica_not_streaming.
func TestPromoteReplicaAfterPrimaryLocalDisarm(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	armedSvc := fixturePrimary()
	armedSvc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
		WaitSeconds: 45, MaxLagSeconds: 30,
	}
	f.save(t, "service", replicaEnv, "db", "svc_database", armedSvc, "srv_primary")
	armedRep := fixtureReplica()
	armedRep.AutomaticFailover = true
	armedRep.FailoverGeneration = 2
	armedRep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", armedRep, "srv_standby")

	// Primary reconnects after running `dockwell agent disarm-failover --stop-primary`.
	f.AdoptAgentHello(ctx, "srv_primary", []*agentv1.DatabaseFailoverAgentState{{
		DatabaseId:        "svc_database",
		HighestGeneration: 2,
		LocallyFenced:     true,
		LeaseArmed:        false,
	}})

	// Standby is in recovery (disconnected because primary stopped).
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{
				State:       "catching_up",
				InRecovery:  true,
				Address:     "10.112.1.2",
				ReceivedLsn: "0/5000000",
				ReplayUnix:  f.now().Add(-5 * time.Second).Unix(),
			}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}

	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatalf("ListDatabaseReplicas failed: %v", err)
	}
	if got := listed.Msg.GetFailover().GetReasonCode(); got != "failover_primary_locally_fenced" {
		t.Fatalf("failover reason_code = %q, want failover_primary_locally_fenced (reason=%q)", got, listed.Msg.GetFailover().GetReason())
	}
	if len(listed.Msg.GetReplicas()) != 1 || !listed.Msg.GetReplicas()[0].GetCanPromote() {
		t.Fatalf("expected CanPromote=true after primary local disarm, got %+v", listed.Msg.GetReplicas())
	}

	// PromoteDatabaseReplica must succeed even though P is online and R is not streaming.
	if _, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{
		Id: "svc_database", Server: "srv_standby",
	})); err != nil {
		t.Fatalf("PromoteDatabaseReplica failed after primary local disarm: %v", err)
	}
}

// TestCheck4TurnOffAfterLocalDisarmKeepsAWayForward verifies F2: after
// `dockwell agent disarm-failover --stop-primary` fences the old primary via
// Layer 3, turning automatic failover off leaves the primary stopped and
// fenced; because OPERATION_PRIMARY_STATUS reports PrimaryFencedState, the
// panel keeps CanPromote=true, PromoteDatabaseReplica plans with
// PrimaryAway=true, checkPromotion passes for apply, and RemoveDatabaseReplica
// refuses so the last usable copy is not deleted.
func TestCheck4TurnOffAfterLocalDisarmKeepsAWayForward(t *testing.T) {
	for _, tc := range []struct {
		name          string
		locallyFenced bool
	}{
		{"agent cleared the flag on disarm", false},
		{"agent still reports the flag", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := setupFailoverFixture(t, false)
			svc := fixturePrimary()
			svc.DatabaseFailover = &spec.DatabaseFailover{
				Enabled: false, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
				WaitSeconds: 45, MaxLagSeconds: 30,
			}
			f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
			rep := fixtureReplica()
			rep.AutomaticFailover = false
			rep.FailoverGeneration = 2
			f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")
			f.AdoptAgentHello(ctx, "srv_primary", []*agentv1.DatabaseFailoverAgentState{{
				DatabaseId: "svc_database", HighestGeneration: 2, LocallyFenced: tc.locallyFenced, LeaseArmed: false,
			}})
			f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				if server == "srv_primary" && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
					if !call.GetReportPrimaryFenced() {
						t.Error("control server did not opt in to the fenced-primary state")
					}
					return &agentv1.PostgresReplicaResult{State: database.PrimaryFencedState}, nil
				}
				if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_STATUS {
					return &agentv1.PostgresReplicaResult{
						State: "catching_up", InRecovery: true, Address: "10.112.1.2",
						ReceivedLsn: "0/5000000", ReplayUnix: f.now().Add(-5 * time.Second).Unix(),
					}, nil
				}
				return &agentv1.PostgresReplicaResult{}, nil
			}
			listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
			if err != nil {
				t.Fatal(err)
			}
			fo := listed.Msg.GetFailover()
			if fo.GetReasonCode() != "failover_primary_locally_fenced" {
				t.Fatalf("F2: expected failover_primary_locally_fenced status after turn-off, got state=%q code=%q reason=%q", fo.GetState(), fo.GetReasonCode(), fo.GetReason())
			}
			if rs := listed.Msg.GetReplicas(); len(rs) != 1 || !rs[0].GetCanPromote() {
				t.Fatalf("F2: expected CanPromote=true after turning failover off on a Layer-3 fenced primary, got %+v", rs)
			}
			if _, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{
				Id: "svc_database", Server: "srv_standby",
			})); err != nil {
				t.Fatalf("F2: Promote replica refused after turning failover off on a locally disarmed primary: %v", err)
			}
			var promoted *spec.PostgresReplica
			for _, ed := range f.plans.Edits {
				if r, ok := ed.Spec.(*spec.PostgresReplica); ok {
					promoted = r
				}
			}
			if promoted == nil || !promoted.GetPrimaryAway() {
				t.Fatalf("F2: expected promotion plan with PrimaryAway=true, got %+v", promoted)
			}
			if err := f.checkPromotion(ctx, replicaEnv, promoted); err != nil {
				t.Fatalf("F2: checkPromotion failed at apply time for Layer-3 fenced primary: %v", err)
			}
			if _, err := f.RemoveDatabaseReplica(ctx, connect.NewRequest(&v1.RemoveDatabaseReplicaRequest{
				Id: "svc_database", Server: "srv_standby",
			})); err == nil {
				t.Fatal("F2: RemoveDatabaseReplica must refuse when the primary is Layer-3 fenced so the last usable copy is not deleted")
			}
			if _, err := f.applyReplica(ctx, replicaEnv, rep, nil); reasonCodeOf(err) != "replica_primary_unhealthy" {
				t.Fatalf("apply a removal reviewed before fencing = %v, want a stopped-and-fenced refusal", err)
			}
			if _, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
				Id: "svc_database", Enabled: true, WaitSeconds: 45, MaxLagSeconds: 30,
			})); reasonCodeOf(err) != "failover_primary_locally_fenced" {
				t.Fatalf("F2: turning failover back on while Layer-3 fenced = %v (code=%q), want failover_primary_locally_fenced", err, reasonCodeOf(err))
			}
		})
	}
}

// TestCheck4OrdinaryReplicaRemovalHasNoLastCopyNote verifies F4 / E4: removing
// the sole replica of a database whose primary is healthy must NOT raise the
// database_replica_remove_last_copy note or trigger a passkey requirement.
func TestCheck4OrdinaryReplicaRemovalHasNoLastCopyNote(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	if _, err := f.RemoveDatabaseReplica(ctx, connect.NewRequest(&v1.RemoveDatabaseReplicaRequest{
		Id: "svc_database", Server: "srv_standby",
	})); err != nil {
		t.Fatalf("RemoveDatabaseReplica on healthy primary failed: %v", err)
	}
	plan := &revision.Plan{Notes: f.plans.Notes}
	if plan.HasLastCopyReplicaRemoval() {
		t.Fatalf("F4/E4: ordinary replica removal on a healthy primary must not raise database_replica_remove_last_copy, notes=%+v", f.plans.Notes)
	}
}

func TestConfigureDatabaseFailoverSyncModeRTTAndLiveToggle(t *testing.T) {
	ctx := t.Context()

	t.Run("plans sync mode with RTT >= 10 ms warning and omits warning under 10 ms", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		var rtt uint32 = 18_400 // 18.4 ms -> rounds to 18 ms
		f.portMesh = &PortPathMesh{RTT: func(_, _ string) (uint32, bool) { return rtt, true }}

		if _, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		})); err != nil {
			t.Fatalf("ConfigureDatabaseFailover sync failed: %v", err)
		}
		svcSpec := f.plans.Edits[0].Spec.(*spec.Service).GetDatabaseFailover()
		repSpec := f.plans.Edits[1].Spec.(*spec.PostgresReplica)
		if svcSpec.GetMode() != spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC || !repSpec.GetSynchronous() {
			t.Fatalf("expected sync mode on service and replica, got svc=%v repSync=%v", svcSpec.GetMode(), repSpec.GetSynchronous())
		}
		var hasSyncNote, hasRTTNote bool
		for _, n := range f.plans.Notes {
			if n.Reason == "database_failover_sync" && strings.Contains(n.Message, "confirms synchronous replication") {
				hasSyncNote = true
			}
			if n.Reason == "database_failover_sync_rtt" && strings.Contains(n.Message, "18 ms") {
				hasRTTNote = true
			}
		}
		if !hasSyncNote || !hasRTTNote {
			t.Fatalf("missing sync/RTT notes: sync=%v rtt=%v notes=%+v", hasSyncNote, hasRTTNote, f.plans.Notes)
		}

		// Under 10 ms -> no RTT warning note.
		rtt = 4_200
		if _, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		})); err != nil {
			t.Fatalf("ConfigureDatabaseFailover sync low RTT failed: %v", err)
		}
		for _, n := range f.plans.Notes {
			if n.Reason == "database_failover_sync_rtt" {
				t.Fatalf("unexpected RTT warning note below 10 ms: %+v", n)
			}
		}
	})

	t.Run("apply arms sync live, toggles async <-> sync, rolls back on SET_SYNC failure, and disarms before lease", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		type callRec struct {
			server string
			op     agentv1.PostgresReplicaCall_Operation
			sync   bool
		}
		var calls []callRec
		failSetSync := false
		f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			calls = append(calls, callRec{server: server, op: call.GetOperation(), sync: call.GetSynchronous()})
			if failSetSync && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_SET_SYNC {
				return nil, connect.NewError(connect.CodeInternal, nil)
			}
			return &agentv1.PostgresReplicaResult{State: "streaming", InRecovery: true}, nil
		}

		base := fixtureReplica()
		syncArmed := proto.CloneOf(base)
		syncArmed.AutomaticFailover = true
		syncArmed.Synchronous = true
		syncArmed.FailoverGeneration = 1
		syncArmed.FailoverLeaseKey = make([]byte, 32)

		// Arm in sync mode: ARM_LEASE standby -> ARM_LEASE primary -> SET_SYNC(true) on primary.
		if _, err := f.applyFailoverLease(ctx, replicaEnv, base, syncArmed); err != nil {
			t.Fatalf("applyFailoverLease sync arm: %v", err)
		}
		if len(calls) != 3 ||
			calls[0].op != agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE || calls[0].server != "srv_standby" ||
			calls[1].op != agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE || calls[1].server != "srv_primary" ||
			calls[2].op != agentv1.PostgresReplicaCall_OPERATION_SET_SYNC || calls[2].server != "srv_primary" || !calls[2].sync {
			t.Fatalf("unexpected sync arm RPC order: %+v", calls)
		}

		// Live toggle sync -> async at same generation: calls SET_SYNC(false) only.
		asyncArmed := proto.CloneOf(syncArmed)
		asyncArmed.Synchronous = false
		calls = nil
		if _, err := f.applyFailoverLease(ctx, replicaEnv, syncArmed, asyncArmed); err != nil {
			t.Fatalf("applyFailoverLease sync->async: %v", err)
		}
		if len(calls) != 1 || calls[0].op != agentv1.PostgresReplicaCall_OPERATION_SET_SYNC || calls[0].sync {
			t.Fatalf("expected single SET_SYNC(false) on sync->async toggle, got %+v", calls)
		}

		// Live toggle async -> sync at same generation: calls SET_SYNC(true) only.
		calls = nil
		if _, err := f.applyFailoverLease(ctx, replicaEnv, asyncArmed, syncArmed); err != nil {
			t.Fatalf("applyFailoverLease async->sync: %v", err)
		}
		if len(calls) != 1 || calls[0].op != agentv1.PostgresReplicaCall_OPERATION_SET_SYNC || !calls[0].sync {
			t.Fatalf("expected single SET_SYNC(true) on async->sync toggle, got %+v", calls)
		}

		// Disarm from sync mode: calls SET_SYNC(false) BEFORE DISARM_LEASE.
		disarmed := proto.CloneOf(syncArmed)
		disarmed.AutomaticFailover = false
		disarmed.Synchronous = false
		calls = nil
		if _, err := f.applyFailoverLease(ctx, replicaEnv, syncArmed, disarmed); err != nil {
			t.Fatalf("applyFailoverLease sync disarm: %v", err)
		}
		if len(calls) != 3 ||
			calls[0].op != agentv1.PostgresReplicaCall_OPERATION_SET_SYNC || calls[0].sync || calls[0].server != "srv_primary" ||
			calls[1].op != agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE || calls[1].server != "srv_primary" ||
			calls[2].op != agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE || calls[2].server != "srv_standby" {
			t.Fatalf("expected SET_SYNC(false) before DISARM_LEASE on sync disarm, got %+v", calls)
		}

		// Failure in SET_SYNC(true) during arm rolls back both leases.
		failSetSync = true
		calls = nil
		if _, err := f.applyFailoverLease(ctx, replicaEnv, base, syncArmed); err == nil {
			t.Fatal("expected error when SET_SYNC fails during arm")
		}
		var disarms int
		for _, c := range calls {
			if c.op == agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE {
				disarms++
			}
		}
		if disarms != 2 {
			t.Fatalf("expected rollback to disarm both primary and standby leases on SET_SYNC failure, got %+v", calls)
		}
	})

	t.Run("rebuild preserves saved sync mode and includes RTT warning", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.portMesh = &PortPathMesh{RTT: func(_, _ string) (uint32, bool) { return 15_000, true }}
		now := f.now()

		// Simulate post-sync-failover state where db-2 is now primary and db-1 is retired + fenced.
		svc := fixturePrimary()
		svc.DatabaseFailover = &spec.DatabaseFailover{
			Enabled:       false,
			Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
			WaitSeconds:   45,
			MaxLagSeconds: 30,
		}
		f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_standby")
		retired := fixtureReplica()
		retired.Promoted = true
		retired.PrimaryAway = true
		retired.FailoverGeneration = 2
		f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", retired, "srv_standby")
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutSetting(ctx, replicaFenceKey(retired), []byte("fenced")); err != nil {
				return err
			}
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID: "svc_database", LastFailoverAt: now.Add(-time.Minute),
				LastChangeID: "chg_prev", LastFromServer: "srv_primary", LastToServer: "srv_standby",
				LastSyncMode: true, LastOutcome: "promoted", UpdatedAt: now,
			})
		}); err != nil {
			t.Fatal(err)
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
				return &agentv1.PostgresReplicaResult{
					Address: "10.112.0.3", Port: 5432, Major: 17, Image: replicaImage,
					PrimaryVolume: "standby-vol", Container: "standby-primary",
					WalLimitMib: 128, CurrentRetention: proto.Int64(128), ReviewsWalRetention: true,
				}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}

		// Mode UNSPECIFIED defaults to saved SYNC mode when rearming.
		if _, err := f.RebuildDatabaseReplica(ctx, connect.NewRequest(&v1.RebuildDatabaseReplicaRequest{
			Id: "svc_database", Server: "srv_primary", RearmFailover: true,
		})); err != nil {
			t.Fatalf("RebuildDatabaseReplica sync failed: %v", err)
		}
		var gotSyncSvc, gotSyncRep, gotRTTNote bool
		for _, ed := range f.plans.Edits {
			if s, ok := ed.Spec.(*spec.Service); ok && s.GetDatabaseFailover().GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC {
				gotSyncSvc = true
			}
			if r, ok := ed.Spec.(*spec.PostgresReplica); ok && !r.GetPromoted() && r.GetSynchronous() {
				gotSyncRep = true
			}
		}
		for _, n := range f.plans.Notes {
			if n.Reason == "database_failover_sync_rtt" {
				gotRTTNote = true
			}
		}
		if !gotSyncSvc || !gotSyncRep || !gotRTTNote {
			t.Fatalf("rebuild sync mismatch: svc=%v rep=%v rtt=%v notes=%+v", gotSyncSvc, gotSyncRep, gotRTTNote, f.plans.Notes)
		}
	})

	t.Run("S5 sync arm flags pg_db_role_setting overrides and refuses user/password writes while stalled", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "streaming", InRecovery: true, Address: "10.112.0.3"}, nil
			case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
				if !call.GetSynchronous() {
					t.Fatal("expected Synchronous=true on OPERATION_PRIMARY_STATUS when planning sync mode")
				}
				return &agentv1.PostgresReplicaResult{
					LagBytes:            proto.Int64(0),
					LagSeconds:          proto.Int64(0),
					WalStatus:           "reserved",
					SyncCommitOverrides: []string{"db|analytics|off", "role_db|reporting|shop|local"},
				}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		if _, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		})); err != nil {
			t.Fatalf("ConfigureDatabaseFailover sync with override: %v", err)
		}
		var gotOverrideNote bool
		for _, n := range f.plans.Notes {
			if n.Reason == "database_failover_sync_commit_override" &&
				strings.Contains(n.Message, "analytics (off)") &&
				strings.Contains(n.Message, "reporting on shop (local)") {
				gotOverrideNote = true
			}
		}
		if !gotOverrideNote {
			t.Fatalf("S5/T6: expected formatted database_failover_sync_commit_override plan note, got %+v", f.plans.Notes)
		}

		// While sync stall is open, refuse PostgreSQL user, logical DB, and password writes with fact, consequence, fix.
		f.setFailoverPause("svc_database", "failover_sync_stalled", "db-2 disconnected", "", "srv_standby", "db-2")
		if _, err := f.CreateDatabaseUser(ctx, connect.NewRequest(&v1.CreateDatabaseUserRequest{
			Id: "svc_database", User: "appuser",
		})); err == nil || reasonCodeOf(err) != "failover_sync_stalled" || !strings.Contains(err.Error(), "so this change can't be planned. Resume writes without standby, or bring db-2 back.") {
			t.Fatalf("S5/T4: CreateDatabaseUser during stall = %v, want failover_sync_stalled with fact/consequence/fix", err)
		}
		if _, err := f.CreateLogicalDatabase(ctx, connect.NewRequest(&v1.CreateLogicalDatabaseRequest{
			Id: "svc_database", Database: "reporting",
		})); err == nil || reasonCodeOf(err) != "failover_sync_stalled" {
			t.Fatalf("S5/T4: CreateLogicalDatabase during stall = %v, want failover_sync_stalled", err)
		}
		if _, err := f.DeleteLogicalDatabase(ctx, connect.NewRequest(&v1.DeleteLogicalDatabaseRequest{
			Id: "svc_database", Database: "reporting",
		})); err == nil || reasonCodeOf(err) != "failover_sync_stalled" {
			t.Fatalf("S5/T4: DeleteLogicalDatabase during stall = %v, want failover_sync_stalled", err)
		}
		if _, err := f.ChangeDatabasePassword(ctx, connect.NewRequest(&v1.ChangeDatabasePasswordRequest{
			Id: "svc_database",
		})); err == nil || reasonCodeOf(err) != "failover_sync_stalled" || !strings.Contains(err.Error(), "Resume writes without standby, or bring db-2 back.") {
			t.Fatalf("S5/T4: ChangeDatabasePassword during stall = %v, want failover_sync_stalled with fact/consequence/fix", err)
		}
	})

	t.Run("S9 fenced primary removal refusal does not say bring primary back, S10 sync gate copy", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
				return &agentv1.PostgresReplicaResult{State: database.PrimaryFencedState}, nil
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}
		_, err := f.RemoveDatabaseReplica(ctx, connect.NewRequest(&v1.RemoveDatabaseReplicaRequest{
			Id: "svc_database", Server: "srv_standby",
		}))
		if err == nil || !strings.Contains(err.Error(), "is stopped and fenced. Promote the replica.") || strings.Contains(err.Error(), "bring the primary back") {
			t.Fatalf("S9: RemoveDatabaseReplica on fenced primary = %v, want stopped-and-fenced refusal", err)
		}

		// S10: sync agent gate refusal says "before synchronous failover can be turned on".
		f.failoverAgentCaps = func(serverID string) (bool, bool, bool, bool) {
			if !f.up[serverID] {
				return false, false, false, false
			}
			return true, serverID != "srv_primary", true, true
		}
		_, err = f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		}))
		if err == nil || !strings.Contains(err.Error(), "before synchronous failover can be turned on") {
			t.Fatalf("S10: sync agent gate refusal = %v, want 'before synchronous failover can be turned on'", err)
		}
	})
}
