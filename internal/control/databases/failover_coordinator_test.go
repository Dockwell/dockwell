// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func setupArmedCoordinatorFixture(t *testing.T) (*replicaFixture, *time.Time) {
	t.Helper()
	f := setupFailoverFixture(t, false)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	f.failover.monoNow = func() time.Time { return now }
	f.failover.startedAt = now.Add(-120 * time.Second) // past 60 s startup hold by default

	// Save armed service + armed PostgreSQL replica (generation 1).
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
		WaitSeconds:   45,
		MaxLagSeconds: 30,
	}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")

	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.FailoverGeneration = 1
	rep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")

	// Seed healthy lease + streaming witness at t0.
	ctx := t.Context()
	if reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId:          "svc_database",
		Generation:          1,
		Nonce:               []byte{1, 2, 3, 4, 5, 6, 7, 8},
		PeerRenewedRecently: true,
		ContainerRunning:    true,
	}); !reply.GetGranted() {
		t.Fatalf("expected initial lease grant, got %+v", reply)
	}
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId:       "svc_database",
		Generation:       1,
		InRecovery:       true,
		ReplicationState: "streaming",
		LagSeconds:       proto.Int64(2),
		LagBytes:         proto.Int64(1024),
		LastGrantAgeMs:   1000,
		AgentUptimeMs:    120_000,
	})
	return f, &now
}

func TestFailoverCoordinatorCorroboratedPromotion(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	vetoCalled := false
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			if server == "srv_standby" && call.GetGeneration() == 1 {
				vetoCalled = true
			}
			return &agentv1.PostgresReplicaResult{
				VetoedGeneration: 1,
				LastGrantAgeMs:   46_000,
				AgentUptimeMs:    180_000,
			}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{
				State:      "disconnected",
				InRecovery: true,
				Address:    "10.112.1.2",
			}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}

	// Primary goes down; advance 12 s (past 10 s corroboration threshold).
	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId:       "svc_database",
		Generation:       1,
		InRecovery:       true,
		ReplicationState: "disconnected",
		LastGrantAgeMs:   12_000,
		AgentUptimeMs:    132_000,
	})

	f.stepFailoverCoordinator(ctx)

	// Should be counting down now (~33 s remaining out of 45 s wait).
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	st := listed.Msg.GetFailover()
	if st.GetState() != "counting_down" || !st.GetCanCancel() {
		t.Fatalf("expected counting_down with can_cancel, got state=%q can_cancel=%v", st.GetState(), st.GetCanCancel())
	}
	if st.GetCountdownRemainingMs() < 30_000 || st.GetCountdownRemainingMs() > 35_000 {
		t.Fatalf("expected ~33s remaining, got %d ms", st.GetCountdownRemainingMs())
	}
	if len(f.plans.started) != 0 {
		t.Fatalf("promotion started too early during countdown: %v", f.plans.started)
	}

	// Advance past 45 s total outage.
	*now = now.Add(35 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId:       "svc_database",
		Generation:       1,
		InRecovery:       true,
		ReplicationState: "disconnected",
		LastGrantAgeMs:   47_000,
		AgentUptimeMs:    167_000,
	})

	f.stepFailoverCoordinator(ctx)

	if !vetoCalled {
		t.Fatal("expected OPERATION_VETO_LEASE to be called on standby before promotion")
	}
	if len(f.plans.started) != 1 || f.plans.started[0] != "chg_replica" {
		t.Fatalf("expected automatic promotion change to be started, got %v", f.plans.started)
	}
	// Verify M3 exact imperative Activity summary.
	if f.plans.Summary != "Fail over db from srv_primary to srv_standby" {
		t.Fatalf("unexpected summary %q", f.plans.Summary)
	}
	if f.plans.SummaryMessage.GetKind() != v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_AUTOMATIC_FAILOVER {
		t.Fatalf("unexpected summary kind %v", f.plans.SummaryMessage.GetKind())
	}
	if f.plans.Actor != revision.SystemActor || f.plans.Via != revision.ViaAutomatic {
		t.Fatalf("expected system/automatic actor, got %q/%q", f.plans.Actor, f.plans.Via)
	}

	// Verify promoted replica spec and disarmed service spec in edits.
	repEdit := f.plans.Edits[0].Spec.(*spec.PostgresReplica)
	if !repEdit.GetPromoted() || !repEdit.GetPrimaryAway() || repEdit.GetAutomaticFailover() || repEdit.GetFailoverGeneration() != 2 || !repEdit.GetStaleConfirm() {
		t.Fatalf("unexpected promoted replica spec: %+v", repEdit)
	}
	var sawDisarmedService bool
	for _, ed := range f.plans.Edits {
		if svc, ok := ed.Spec.(*spec.Service); ok {
			if svc.GetDatabaseFailover().GetEnabled() {
				t.Fatal("expected Service.DatabaseFailover.Enabled to be false after automatic failover")
			}
			sawDisarmedService = true
		}
	}
	if !sawDisarmedService {
		t.Fatal("expected service edit disarming automatic failover")
	}

	// Verify outcome recorded in database_failover_state and critical alert opened.
	var stored store.DatabaseFailoverState
	var openAlerts []store.Alert
	if err := f.store.View(ctx, func(tx *store.Tx) error {
		var err error
		stored, err = tx.GetDatabaseFailoverState(ctx, "svc_database")
		if err != nil {
			return err
		}
		openAlerts, err = tx.OpenAlerts(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored.LastOutcome != "promoted" || stored.LastFromName != "srv_primary" || stored.LastToName != "srv_standby" || stored.LastLagSeconds != 2 {
		t.Fatalf("unexpected stored outcome: %+v", stored)
	}
	if len(openAlerts) != 1 || openAlerts[0].RuleID != store.DatabaseFailoverAlertRule {
		t.Fatalf("expected 1 open database-failover alert, got %+v", openAlerts)
	}
	var facts alerts.Facts
	_ = json.Unmarshal([]byte(openAlerts[0].Facts), &facts)
	if facts.Variant != "failover_completed" || facts.Change != "chg_replica" || facts.Value != 2 {
		t.Fatalf("unexpected alert facts: %+v", facts)
	}

	// Returning old primary trying to renew gen 1 must receive explicit Revoked=true.
	revoked := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database",
		Generation: 1,
		Nonce:      []byte{9, 9, 9, 9, 9, 9, 9, 9},
	})
	if revoked.GetGranted() || !revoked.GetRevoked() {
		t.Fatalf("expected gen 1 renewal to be explicitly revoked after failover, got %+v", revoked)
	}
}

func TestFailoverCoordinatorPartitionsNeverFailOver(t *testing.T) {
	t.Run("C-P broken alone keeps primary writable", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		// Standby still sees fresh peer renewals from primary (2 s ago).
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId:       "svc_database",
			Generation:       1,
			InRecovery:       true,
			ReplicationState: "streaming",
			LastGrantAgeMs:   2_000,
			AgentUptimeMs:    180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("C-P broken alone must never start automatic failover")
		}
		listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if err != nil {
			t.Fatal(err)
		}
		if listed.Msg.GetFailover().GetState() != "paused" || listed.Msg.GetFailover().GetReasonCode() != "failover_primary_renewing_via_standby" {
			t.Fatalf("expected paused(failover_primary_renewing_via_standby), got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("P-R broken alone keeps primary writable", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		*now = now.Add(60 * time.Second)
		// Primary renews with C, while standby reports stale peer grant.
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database",
			Generation: 1,
			Nonce:      []byte{1, 2, 3, 4, 5, 6, 7, 8},
		})
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId:       "svc_database",
			Generation:       1,
			InRecovery:       true,
			ReplicationState: "disconnected",
			LastGrantAgeMs:   60_000,
			AgentUptimeMs:    180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("P-R broken alone must never start automatic failover")
		}
		listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if err != nil {
			t.Fatal(err)
		}
		if listed.Msg.GetFailover().GetState() != "armed" {
			t.Fatalf("expected armed when P renews with C, got %+v", listed.Msg.GetFailover())
		}
	})
}

func TestFailoverCoordinatorSuppressions(t *testing.T) {
	t.Run("startup hold", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.failover.startedAt = *now // just booted
		f.up["srv_primary"] = false
		*now = now.Add(20 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "disconnected", LastGrantAgeMs: 20_000, AgentUptimeMs: 120_000,
		})
		f.stepFailoverCoordinator(ctx)
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_startup_hold" {
			t.Fatalf("expected startup hold, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("desired stopped", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		svc := fixturePrimary()
		svc.GetApp().DesiredRunState = spec.DesiredRunState_DESIRED_RUN_STATE_STOPPED
		svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, WaitSeconds: 45, MaxLagSeconds: 30}
		f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")

		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "disconnected", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("stopped database must not fail over")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_desired_stopped" {
			t.Fatalf("expected failover_desired_stopped, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("cordoned primary", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.save(t, "server.host", "srv_primary", "host", "hst_primary", &spec.ServerHost{Cordoned: true}, "srv_primary")

		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "disconnected", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("cordoned primary must not fail over")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_primary_cordoned" {
			t.Fatalf("expected failover_primary_cordoned, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("reboot maintenance and 60s grace", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{
				ID: "chg_reboot_1", Summary: "Reboot db-1", Actor: "usr_1", State: store.ChangeApplying,
				Fleet: store.FleetReboot, Fingerprint: "fp", Plan: []byte("{}"), CreatedAt: *now,
				Servers: []string{"srv_primary"},
			})
		}); err != nil {
			t.Fatal(err)
		}

		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "disconnected", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("rebooting primary must not fail over")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_primary_maintenance" || listed.Msg.GetFailover().GetBlockingChangeId() != "chg_reboot_1" {
			t.Fatalf("expected failover_primary_maintenance with blocking change, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("failed reboot stays paused and alerts", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{
				ID: "chg_reboot_fail", Summary: "Reboot db-1", Actor: "usr_1", State: store.ChangeFailed,
				Fleet: store.FleetReboot, Fingerprint: "fp", Plan: []byte("{}"), CreatedAt: *now,
				Error: "timed out waiting for server to boot", Servers: []string{"srv_primary"},
			})
		}); err != nil {
			t.Fatal(err)
		}

		f.up["srv_primary"] = false
		*now = now.Add(90 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "disconnected", LastGrantAgeMs: 90_000, AgentUptimeMs: 210_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("failed reboot must keep failover paused")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_reboot_failed" {
			t.Fatalf("expected failover_reboot_failed, got %+v", listed.Msg.GetFailover())
		}
		var openAlerts []store.Alert
		_ = f.store.View(ctx, func(tx *store.Tx) error {
			openAlerts, _ = tx.OpenAlerts(ctx)
			return nil
		})
		if len(openAlerts) != 1 || openAlerts[0].RuleID != store.DatabaseFailoverAlertRule {
			t.Fatalf("expected failed reboot alert, got %+v", openAlerts)
		}
	})
}

func TestFailoverCoordinatorLagBoundHoldBack(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	// Witness reports lag 48 s (> 30 s limit) while streaming before outage.
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "streaming", LagSeconds: proto.Int64(48), LagBytes: proto.Int64(4 << 20),
		LastGrantAgeMs: 1000, AgentUptimeMs: 120_000,
	})

	f.up["srv_primary"] = false
	*now = now.Add(60 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "disconnected", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
	})

	f.stepFailoverCoordinator(ctx)

	if len(f.plans.started) != 0 {
		t.Fatal("over-lagged standby must hold back automatic failover")
	}
	var stored store.DatabaseFailoverState
	var openAlerts []store.Alert
	_ = f.store.View(ctx, func(tx *store.Tx) error {
		stored, _ = tx.GetDatabaseFailoverState(ctx, "svc_database")
		openAlerts, _ = tx.OpenAlerts(ctx)
		return nil
	})
	if stored.LastOutcome != "held_back" || !strings.Contains(stored.LastReason, "48 s") {
		t.Fatalf("expected held_back outcome mentioning 48 s, got %+v", stored)
	}
	if len(openAlerts) != 1 || !strings.Contains(openAlerts[0].Title, "held back") {
		t.Fatalf("expected held_back alert, got %+v", openAlerts)
	}
}

func TestFailoverCoordinatorRestoreMismatchSuspends(t *testing.T) {
	ctx := t.Context()
	f, _ := setupArmedCoordinatorFixture(t)

	// Standby Hello reports a newer generation than restored control plane's gen 1.
	f.AdoptAgentHello(ctx, "srv_standby", []*agentv1.DatabaseFailoverAgentState{
		{DatabaseId: "svc_database", HighestGeneration: 5, VetoedGeneration: 4},
	})

	f.stepFailoverCoordinator(ctx)

	listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if listed.Msg.GetFailover().GetState() != "paused" || listed.Msg.GetFailover().GetReasonCode() != "failover_restore_mismatch" {
		t.Fatalf("expected restore mismatch pause, got %+v", listed.Msg.GetFailover())
	}
	var openAlerts []store.Alert
	_ = f.store.View(ctx, func(tx *store.Tx) error {
		openAlerts, _ = tx.OpenAlerts(ctx)
		return nil
	})
	if len(openAlerts) != 1 || !strings.Contains(openAlerts[0].Title, "control-plane restore") {
		t.Fatalf("expected restore mismatch alert, got %+v", openAlerts)
	}
}

func TestFailoverCoordinatorBarrierWaitsForStandby35s(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	standbyUptimeMs := int64(20_000) // < 35 s barrier!
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			return &agentv1.PostgresReplicaResult{
				VetoedGeneration: 1,
				LastGrantAgeMs:   -1,
				AgentUptimeMs:    standbyUptimeMs,
			}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "disconnected", InRecovery: true, Address: "10.112.1.2"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}

	f.up["srv_primary"] = false
	*now = now.Add(50 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "disconnected", LastGrantAgeMs: -1, AgentUptimeMs: 20_000,
	})

	f.stepFailoverCoordinator(ctx)
	if len(f.plans.started) != 0 {
		t.Fatal("promotion must wait until standby agent_uptime_ms >= 35000")
	}

	// Once standby clears 35 s uptime and countdown reaches new deadline, promotion runs.
	standbyUptimeMs = 40_000
	*now = now.Add(20 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "disconnected", LastGrantAgeMs: -1, AgentUptimeMs: 40_000,
	})
	f.stepFailoverCoordinator(ctx)
	if len(f.plans.started) != 1 {
		t.Fatalf("expected promotion to start after 35 s barrier cleared, got %v", f.plans.started)
	}
}

func TestCancelDatabaseFailover(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	f.up["srv_primary"] = false
	*now = now.Add(15 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "disconnected", LastGrantAgeMs: 15_000, AgentUptimeMs: 135_000,
	})
	f.stepFailoverCoordinator(ctx)

	res, err := f.CancelDatabaseFailover(ctx, connect.NewRequest(&v1.CancelDatabaseFailoverRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatalf("CancelDatabaseFailover failed: %v", err)
	}
	if res.Msg.GetFailover().GetState() != "paused" || res.Msg.GetFailover().GetReasonCode() != "failover_cancelled" {
		t.Fatalf("expected paused(failover_cancelled), got %+v", res.Msg.GetFailover())
	}

	// Even past 60 s outage, promotion stays cancelled until primary returns.
	*now = now.Add(60 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "disconnected", LastGrantAgeMs: 75_000, AgentUptimeMs: 195_000,
	})
	f.stepFailoverCoordinator(ctx)
	if len(f.plans.started) != 0 {
		t.Fatal("cancelled failover must not promote during the same outage")
	}

	// Verify audit event recorded.
	var sawCancelEvent bool
	_ = f.store.View(ctx, func(tx *store.Tx) error {
		events, err := tx.ListEvents(ctx, 20)
		if err != nil {
			return err
		}
		for _, e := range events {
			if e.Action == "database_failover.cancel" {
				sawCancelEvent = true
			}
		}
		return nil
	})
	if !sawCancelEvent {
		t.Fatal("expected database_failover.cancel audit event")
	}

	// Once primary reconnects and renews its lease, cancel clears and failover returns to armed.
	f.up["srv_primary"] = true
	if reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte{1, 2, 3, 4, 5, 6, 7, 8},
	}); !reply.GetGranted() {
		t.Fatalf("expected lease renewal after primary returned, got %+v", reply)
	}
	f.stepFailoverCoordinator(ctx)
	listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if listed.Msg.GetFailover().GetState() != "armed" {
		t.Fatalf("expected armed after primary reconnected, got %+v", listed.Msg.GetFailover())
	}
}

func TestRebuildDatabaseReplicaAndRearm(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }

	// Post-failover state: db now runs on srv_standby (db-2), and srv_primary (db-1) is retired & fenced.
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled:       false,
		Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
		WaitSeconds:   60,
		MaxLagSeconds: 20,
	}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_standby")

	retired := fixtureReplica()
	retired.Promoted = true
	retired.PrimaryAway = true
	retired.FailoverGeneration = 2
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", retired, "srv_standby")

	// Record failover outcome & recent outage on srv_primary within last 24 hours.
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		if err := tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
			DatabaseID: "svc_database", LastFailoverAt: now.Add(-2 * time.Hour), LastChangeID: "chg_fo_1",
			LastFromServer: "srv_primary", LastFromName: "db-1",
			LastToServer: "srv_standby", LastToName: "db-2",
			LastLagSeconds: 1, LastOutcome: "promoted", UpdatedAt: now.Add(-2 * time.Hour),
		}); err != nil {
			return err
		}
		_, err := tx.AdoptDatabaseFailoverGeneration(ctx, "svc_database", 2, now.Add(-2*time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Before fencing completes, RebuildDatabaseReplica must refuse.
	if _, err := f.RebuildDatabaseReplica(ctx, connect.NewRequest(&v1.RebuildDatabaseReplicaRequest{
		Id: "svc_database", Server: "srv_primary",
	})); err == nil || !strings.Contains(err.Error(), "fencing") {
		t.Fatalf("expected refusal before fencing completes, got %v", err)
	}

	// Mark old primary fenced.
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		return recordReplicaFence(ctx, tx, retired, replicaFenceOutcome{State: "fenced", ServerName: "db-1"})
	}); err != nil {
		t.Fatal(err)
	}

	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
			return &agentv1.PostgresReplicaResult{
				Address:             "10.112.1.2",
				Container:           "ctr_new_primary",
				Port:                5432,
				Major:               call.GetReplica().GetMajor(),
				Image:               fixturePrimary().GetApp().GetImage(),
				PrimaryVolume:       "dw_rep_slot",
				ReviewsWalRetention: true,
				WalLimitMib:         1024,
				CurrentRetention:    proto.Int64(1024),
			}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}

	// Rebuild WITH re-arm failover.
	res, err := f.RebuildDatabaseReplica(ctx, connect.NewRequest(&v1.RebuildDatabaseReplicaRequest{
		Id:            "svc_database",
		Server:        "srv_primary",
		RearmFailover: true,
	}))
	if err != nil {
		t.Fatalf("RebuildDatabaseReplica failed: %v", err)
	}
	if res.Msg.GetChange().GetId() == "" {
		t.Fatal("expected planned change ID")
	}
	if f.plans.Summary != "Rebuild db replica on srv_primary" {
		t.Fatalf("unexpected rebuild summary %q", f.plans.Summary)
	}
	if f.plans.SummaryMessage.GetKind() != v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_REBUILD_DATABASE_REPLICA {
		t.Fatalf("unexpected summary kind %v", f.plans.SummaryMessage.GetKind())
	}
	if len(f.plans.Edits) != 2 {
		t.Fatalf("expected 2 edits (new replica + service re-arm), got %d", len(f.plans.Edits))
	}
	newRep := f.plans.Edits[0].Spec.(*spec.PostgresReplica)
	if !newRep.GetAutomaticFailover() || newRep.GetFailoverGeneration() != 3 || len(newRep.GetFailoverLeaseKey()) != 32 {
		t.Fatalf("unexpected new replica failover spec: %+v", newRep)
	}
	if newRep.GetServer() != "srv_primary" || newRep.GetPrimaryServer() != "srv_standby" {
		t.Fatalf("expected new standby on srv_primary following srv_standby, got %+v", newRep)
	}
	svcEdit := f.plans.Edits[1]
	if !svcEdit.SetsDatabaseFailover {
		t.Fatal("expected SetsDatabaseFailover=true for passkey gate on rebuild+rearm")
	}
	svcPolicy := svcEdit.Spec.(*spec.Service).GetDatabaseFailover()
	if !svcPolicy.GetEnabled() || svcPolicy.GetWaitSeconds() != 60 || svcPolicy.GetMaxLagSeconds() != 20 {
		t.Fatalf("expected saved failover policy (60s/20s) to carry over on re-arm, got %+v", svcPolicy)
	}

	// Verify M4 agent-stop note and 24-hour recent-outage warning note are both present.
	reasons := map[string]bool{}
	for _, n := range f.plans.Notes {
		reasons[n.Reason] = true
	}
	for _, want := range []string{"database_failover_rebuild", "database_failover_agent_stop", "database_failover_recent_outage"} {
		if !reasons[want] {
			t.Errorf("missing expected plan note %q (got %v)", want, reasons)
		}
	}
}
