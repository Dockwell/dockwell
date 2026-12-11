// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

func setupFailoverFixture(t *testing.T, relayThroughControl bool) *replicaFixture {
	t.Helper()
	f := newReplicaFixture(t, store.SQLite)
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
			hasAsyncNote = strings.Contains(n.Message, "committed writes") && strings.Contains(n.Message, "45 s")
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

	t.Run("rejects sync mode in slice 1", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		_, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
			Id: "svc_database", Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		}))
		if reasonCodeOf(err) != "failover_mode_unsupported" {
			t.Fatalf("got reason %q (%v), want failover_mode_unsupported", reasonCodeOf(err), err)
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
