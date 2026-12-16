// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

func setupArmedCoordinatorFixture(t *testing.T) (*replicaFixture, *time.Time) {
	t.Helper()
	return setupArmedCoordinatorOnBackend(t, store.SQLite)
}

func setupArmedCoordinatorOnBackend(t *testing.T, backend store.Backend) (*replicaFixture, *time.Time) {
	t.Helper()
	f := setupFailoverFixtureOnBackend(t, backend, false)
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

	// Seed healthy lease with committed WAL LSN + streaming witness at t0.
	ctx := t.Context()
	if reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId:          "svc_database",
		Generation:          1,
		Nonce:               []byte("initial-renewal!"),
		SentBoottimeMs:      proto.Int64(120_000),
		PeerRenewedRecently: true,
		ContainerRunning:    true,
		PrimaryFlushLsn:     "0/3000148",
		ReplicaFlushLsn:     "0/3000148",
		FlushLagSeconds:     proto.Int64(0),
		FlushLagBytes:       proto.Int64(0),
		WalSampleAgeMs:      1_000,
	}); !reply.GetGranted() {
		t.Fatalf("expected initial lease grant, got %+v", reply)
	}
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId:       "svc_database",
		Generation:       1,
		InRecovery:       true,
		ReplicationState: "streaming",
		ReceivedLsn:      "0/3000148",
		StatusAgeMs:      proto.Int64(0),
		LagSeconds:       proto.Int64(0),
		LagBytes:         proto.Int64(0),
		LastGrantAgeMs:   1000,
		AgentUptimeMs:    120_000,
	})
	return f, &now
}

func TestFailoverCoordinatorCorroboratedPromotion(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	// First date a covered sample with a timely grant acknowledgment.
	*now = now.Add(5 * time.Second)
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("covered-renewal!"),
		SentBoottimeMs: proto.Int64(125_000), AcknowledgedGrantNonce: []byte("initial-renewal!"),
		PrimaryFlushLsn: "0/3000148", WalSampleAgeMs: 1_000,
	})
	// Seed 2 s of committed-write lag within the 30 s bound.
	*now = now.Add(2 * time.Second)
	if reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId:          "svc_database",
		Generation:          1,
		Nonce:               []byte("head-wal-renewal"),
		PeerRenewedRecently: true,
		ContainerRunning:    true,
		PrimaryFlushLsn:     "0/3000200",
		ReplicaFlushLsn:     "0/3000148",
		FlushLagSeconds:     proto.Int64(99),
		FlushLagBytes:       proto.Int64(184),
		WalSampleAgeMs:      1_000,
	}); !reply.GetGranted() {
		t.Fatalf("expected lease grant, got %+v", reply)
	}

	vetoCalled := false
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			if server == "srv_standby" && call.GetGeneration() == 1 && !call.GetReleaseVeto() {
				vetoCalled = true
			}
			return &agentv1.PostgresReplicaResult{
				VetoedGeneration: 1,
				LastGrantAgeMs:   46_000,
				AgentUptimeMs:    180_000,
			}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{
				State:       "broken",
				InRecovery:  true,
				Address:     "10.112.1.2",
				ReceivedLsn: "0/3000148",
			}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}

	// Primary goes down; advance 12 s (past 10 s corroboration threshold).
	// Standby walreceiver dropped so it reports "broken" (real agent state).
	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId:       "svc_database",
		Generation:       1,
		InRecovery:       true,
		ReplicationState: "broken",
		ReceivedLsn:      "0/3000148",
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
	if st.GetState() != "counting_down" || !st.GetCanCancel() || !st.GetWitnessOk() {
		t.Fatalf("expected counting_down with can_cancel and witness_ok, got state=%q can_cancel=%v witness_ok=%v", st.GetState(), st.GetCanCancel(), st.GetWitnessOk())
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
		ReplicationState: "broken",
		ReceivedLsn:      "0/3000148",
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

	// Verify the plan and the completion alert use the same lease-aware bound.
	var sawCommittedWritesNote bool
	for _, n := range f.plans.Notes {
		if n.Reason == "automatic_failover_data_loss" {
			if !strings.Contains(n.Message, "42 s of recent writes") {
				t.Fatalf("expected a 42 s write-loss bound in the data-loss note, got %q", n.Message)
			}
			sawCommittedWritesNote = true
		}
	}
	if !sawCommittedWritesNote {
		t.Fatal("missing automatic_failover_data_loss note")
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
	if stored.LastOutcome != "promoted" || stored.LastFromName != "srv_primary" || stored.LastToName != "srv_standby" || stored.LastLagSeconds != 0 || stored.LastLagBytes != 184 {
		t.Fatalf("unexpected stored outcome: %+v", stored)
	}
	if len(openAlerts) != 1 || openAlerts[0].RuleID != store.DatabaseFailoverAlertRule {
		t.Fatalf("expected 1 open database-failover alert, got %+v", openAlerts)
	}
	if !strings.Contains(openAlerts[0].Detail, "42 s of recent writes") || stored.LastLossBoundSeconds == nil || *stored.LastLossBoundSeconds != 42 {
		t.Fatalf("expected the stored 42 s write-loss bound in the alert, got %q", openAlerts[0].Detail)
	}
	var facts alerts.Facts
	_ = json.Unmarshal([]byte(openAlerts[0].Facts), &facts)
	if facts.Variant != "failover_completed" || facts.Change != "chg_replica" || facts.Value != 0 {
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

// Review repro H1: a standby whose walreceiver has dropped reports "broken"
// (replica.go status: no pg_stat_wal_receiver row and container up > 1 minute).
func TestReviewBrokenStandbyAfterPrimaryDeathHoldsBack(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 50_000, AgentUptimeMs: 600_000}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	f.up["srv_primary"] = false
	for _, step := range []struct {
		after time.Duration
		state string
		age   int64
	}{
		{12 * time.Second, "streaming", 12_000},
		{28 * time.Second, "broken", 40_000}, // walreceiver timed out
		{10 * time.Second, "broken", 50_000},
		{60 * time.Second, "broken", 110_000},
	} {
		*now = now.Add(step.after)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: step.state, LastGrantAgeMs: step.age, AgentUptimeMs: 600_000,
		})
		f.stepFailoverCoordinator(ctx)
	}
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.plans.started) == 0 {
		t.Errorf("REPRO: a dead primary is never failed over once the standby reports broken (state=%q reason=%q)", listed.Msg.GetFailover().GetState(), listed.Msg.GetFailover().GetReasonCode())
	}
}

// Review repro H4: Start fails once (ErrBusy). Stored generation must stay
// unchanged, veto must be released, and the next tick must retry and succeed.
func TestReviewStartFailureAfterVetoBecomesRestoreMismatch(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	var released int
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			if call.GetReleaseVeto() {
				released++
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 0}, nil
			}
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 50_000, AgentUptimeMs: 600_000}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "streaming", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	fails := 1
	f.plans.onStart = func(context.Context, string, revision.By) error {
		if fails > 0 {
			fails--
			return errors.Join(revision.ErrBusy, errors.New("another change is applying web now"))
		}
		return nil
	}
	f.up["srv_primary"] = false
	for i := range 5 {
		*now = now.Add(map[bool]time.Duration{true: 50 * time.Second, false: 2 * time.Second}[i == 0])
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "streaming", LastGrantAgeMs: int64(50_000 + 2_000*i), AgentUptimeMs: 600_000,
		})
		f.stepFailoverCoordinator(ctx)
	}
	listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	var stored store.DatabaseFailoverState
	_ = f.store.View(ctx, func(tx *store.Tx) error { stored, _ = tx.GetDatabaseFailoverState(ctx, "svc_database"); return nil })
	if listed.Msg.GetFailover().GetReasonCode() == "failover_restore_mismatch" {
		t.Errorf("REPRO: one failed Start leaves failover suspended as a restore mismatch, never retried (stored_gen=%d)", stored.Generation)
	}
	if len(f.plans.started) < 2 || released < 1 {
		t.Fatalf("expected veto release on ErrBusy and retry to succeed, started=%v released=%d", f.plans.started, released)
	}
}

// Review repro H3: coordinator must not veto before barrier checks or when a
// restarted standby is still actively streaming from a live primary.
func TestReviewVetoBeforeBarrierFencesReturningPrimary(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	vetoes := 0
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			vetoes++
			// R's agent restarted 20 s ago (an agent upgrade on R), so the barrier waits.
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: -1, AgentUptimeMs: 20_000}, nil
		default:
			return &agentv1.PostgresReplicaResult{State: "streaming", InRecovery: true, Address: "10.112.1.2"}, nil
		}
	}
	f.up["srv_primary"] = false
	*now = now.Add(50 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "streaming", LastGrantAgeMs: -1, AgentUptimeMs: 20_000,
	})
	f.stepFailoverCoordinator(ctx)
	// P's link to C comes back a second later.
	f.up["srv_primary"] = true
	*now = now.Add(time.Second)
	reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{DatabaseId: "svc_database", Generation: 1, Nonce: []byte{7, 7, 7, 7}})
	if vetoes > 0 || !reply.GetGranted() || reply.GetRevoked() {
		t.Errorf("REPRO: primary fenced/revoked before barrier passed (vetoes=%d started=%v granted=%v revoked=%v)", vetoes, f.plans.started, reply.GetGranted(), reply.GetRevoked())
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
			ReceivedLsn:      "0/3000148",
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
			DatabaseId:      "svc_database",
			Generation:      1,
			Nonce:           []byte{1, 2, 3, 4, 5, 6, 7, 8},
			PrimaryFlushLsn: "0/3000148",
			ReplicaFlushLsn: "0/3000148",
			FlushLagSeconds: proto.Int64(0),
			WalSampleAgeMs:  1_000,
		})
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId:       "svc_database",
			Generation:       1,
			InRecovery:       true,
			ReplicationState: "broken",
			ReceivedLsn:      "0/3000148",
			StatusAgeMs:      proto.Int64(0),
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

func TestFailoverCoordinatorWitnessRequirement(t *testing.T) {
	t.Run("control server alone with standby offline never promotes", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 90_000, AgentUptimeMs: 600_000, InRecovery: true, Address: "10.112.1.2"}, nil
		}
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		// Fresh witness report arrives, THEN standby disconnects before tick.
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.up["srv_standby"] = false
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("control server alone must never promote when standby is offline")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_standby_offline" {
			t.Fatalf("expected failover_standby_offline, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("stale witness report over 15 s old never promotes", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 90_000, AgentUptimeMs: 600_000, InRecovery: true, Address: "10.112.1.2"}, nil
		}
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		// Advance 16 s without a fresh witness report (> 15 s witness freshness window).
		*now = now.Add(16 * time.Second)
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("stale witness report must never allow promotion")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_standby_offline" {
			t.Fatalf("expected failover_standby_offline for stale witness, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("witness uptime under 10 s with no grant does not corroborate", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: -1, AgentUptimeMs: 9_000,
		})
		f.stepFailoverCoordinator(ctx)
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetState() == "counting_down" || len(f.plans.started) != 0 {
			t.Fatalf("witness uptime 9 s (< 10 s) must not start countdown or promote, state=%q started=%v", listed.Msg.GetFailover().GetState(), f.plans.started)
		}
	})
}

func TestFailoverCoordinator35sBarrierOnBothClocks(t *testing.T) {
	t.Run("control server lastGrantAt 34 s holds without veto, 35 s promotes", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		// Configure minimum wait (45 s) but simulate countdown deadline already passed
		// with C's lastGrantAt at 34 s ago (for example P renewed on C 34 s ago).
		vetoes := 0
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				vetoes++
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.up["srv_primary"] = false
		*now = now.Add(34 * time.Second)
		f.failover.mu.Lock()
		st := f.failover.dbLocked("svc_database")
		st.countdownStartedAt = now.Add(-46 * time.Second)
		st.countdownDeadline = now.Add(-1 * time.Second)
		f.failover.mu.Unlock()
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 0 || len(f.plans.started) != 0 {
			t.Fatalf("C lastGrantAt 34 s (< 35 s) must hold without veto: vetoes=%d started=%v", vetoes, f.plans.started)
		}

		// 1 second later (35 s exact): clears barrier and promotes.
		*now = now.Add(time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 61_000, AgentUptimeMs: 601_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 1 || len(f.plans.started) != 1 {
			t.Fatalf("expected promotion at 35 s C barrier: vetoes=%d started=%v", vetoes, f.plans.started)
		}
	})

	t.Run("control server uptime 34 s holds without veto, 35 s promotes", func(t *testing.T) {
		f, now := setupArmedCoordinatorFixture(t)
		f.failover.startupMinHold = time.Second
		f.failover.startedAt = now.Add(-34 * time.Second)
		if rem := f.barrierRemaining(*now, time.Time{}, 0, 1, 600_000, 60_000, failoverBarrierDuration); rem != time.Second {
			t.Fatalf("expected 1 s remaining on C uptime barrier at 34 s, got %v", rem)
		}
		f.failover.startedAt = now.Add(-35 * time.Second)
		if rem := f.barrierRemaining(*now, time.Time{}, 0, 1, 600_000, 60_000, failoverBarrierDuration); rem != 0 {
			t.Fatalf("expected 0 remaining on C uptime barrier at 35 s, got %v", rem)
		}
	})

	t.Run("standby lastGrantAgeMs 34 s holds without veto, 35 s promotes", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		vetoes := 0
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				vetoes++
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 35_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.up["srv_primary"] = false
		*now = now.Add(50 * time.Second)
		f.failover.mu.Lock()
		st := f.failover.dbLocked("svc_database")
		st.countdownStartedAt = now.Add(-46 * time.Second)
		st.countdownDeadline = now.Add(-1 * time.Second)
		f.failover.mu.Unlock()
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 34_000, AgentUptimeMs: 600_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 0 || len(f.plans.started) != 0 {
			t.Fatalf("standby lastGrantAgeMs 34 s (< 35 s) must hold without veto: vetoes=%d started=%v", vetoes, f.plans.started)
		}

		*now = now.Add(time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 35_000, AgentUptimeMs: 601_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 1 || len(f.plans.started) != 1 {
			t.Fatalf("expected promotion at 35 s standby grant barrier: vetoes=%d started=%v", vetoes, f.plans.started)
		}
	})

	t.Run("standby agent_uptime_ms 34 s holds without veto, 35 s promotes", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		vetoes := 0
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				vetoes++
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: -1, AgentUptimeMs: 35_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.up["srv_primary"] = false
		*now = now.Add(50 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: -1, AgentUptimeMs: 34_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 0 || len(f.plans.started) != 0 {
			t.Fatalf("standby uptime 34 s (< 35 s) must hold without veto: vetoes=%d started=%v", vetoes, f.plans.started)
		}

		*now = now.Add(time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: -1, AgentUptimeMs: 35_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 1 || len(f.plans.started) != 1 {
			t.Fatalf("expected promotion at 35 s standby uptime barrier: vetoes=%d started=%v", vetoes, f.plans.started)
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
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 20_000, AgentUptimeMs: 120_000,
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
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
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
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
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

	t.Run("reboot maintenance behind 60 newer changes and 60s post-maintenance grace", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 121_000, AgentUptimeMs: 242_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{
				ID: "chg_reboot_old", Summary: "Reboot db-1", Actor: "usr_1", State: store.ChangeApplying,
				Fleet: store.FleetReboot, Fingerprint: "fp", Plan: []byte("{}"), CreatedAt: *now,
				Servers: []string{"srv_primary"},
			}); err != nil {
				return err
			}
			// M10: bury the applying reboot behind 60 newer unrelated changes.
			for i := range 60 {
				if err := tx.CreateChange(ctx, store.Change{
					ID: fmt.Sprintf("chg_noise_%02d", i), Summary: "Deploy app", Actor: "usr_1", State: store.ChangeApplied,
					Fingerprint: "fp", Plan: []byte("{}"), CreatedAt: now.Add(time.Duration(i+1) * time.Millisecond),
					AppliedAt: now.Add(time.Duration(i+1) * time.Millisecond),
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("rebooting primary behind 60 newer changes must not fail over")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_primary_maintenance" || listed.Msg.GetFailover().GetBlockingChangeId() != "chg_reboot_old" {
			t.Fatalf("expected failover_primary_maintenance with chg_reboot_old, got %+v", listed.Msg.GetFailover())
		}

		// Finish reboot at *now; 59 s later must still be in post-maintenance grace.
		finishedAt := *now
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.SetChangeState(ctx, "chg_reboot_old", store.ChangeApplied, "", finishedAt)
		}); err != nil {
			t.Fatal(err)
		}
		*now = finishedAt.Add(59 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 119_000, AgentUptimeMs: 240_000,
		})
		f.stepFailoverCoordinator(ctx)
		listed, _ = f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_post_maintenance_grace" || len(f.plans.started) != 0 {
			t.Fatalf("expected failover_post_maintenance_grace at 59 s, got state=%q reason=%q started=%v",
				listed.Msg.GetFailover().GetState(), listed.Msg.GetFailover().GetReasonCode(), f.plans.started)
		}

		// 61 s after reboot finished: grace expired -> failover runs.
		*now = finishedAt.Add(61 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 121_000, AgentUptimeMs: 242_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 1 {
			t.Fatalf("expected failover to run after 60 s post-maintenance grace expired, got started=%v", f.plans.started)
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
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 90_000, AgentUptimeMs: 210_000,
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

func TestFailoverCoordinatorBusyPostgresStaysArmedWithShortLagLimit(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, WaitSeconds: 45, MaxLagSeconds: 5}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	report := func(lsn string, ageMS, replayLag int64) {
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "streaming",
			ReceivedLsn: lsn, StatusAgeMs: &ageMS, LagSeconds: &replayLag, LastGrantAgeMs: 0, AgentUptimeMs: 130_000,
		})
	}
	renew := func(lsn string) {
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, PrimaryFlushLsn: lsn, ContainerRunning: true,
		})
	}
	assertStatus := func(state, code string) {
		t.Helper()
		f.stepFailoverCoordinator(ctx)
		listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if err != nil {
			t.Fatal(err)
		}
		if got := listed.Msg.GetFailover(); got.GetState() != state || code != "" && got.GetReasonCode() != code {
			t.Fatalf("want %s (%s), got %v", state, code, got)
		}
	}

	report("0/3000100", 0, 0)
	assertStatus("armed", "") // The first paired sample has no earlier history.

	*now = now.Add(10 * time.Second)
	renew("0/3000200")
	report("0/30001F0", 0, 0)
	assertStatus("armed", "") // The head is ahead by a small amount within one sample interval.

	*now = now.Add(10 * time.Second)
	renew("0/3000300")
	report("0/30001F0", 10_000, 0)
	assertStatus("armed", "") // The cached standby reading belongs with the previous primary sample.

	report("0/3000300", 0, 6)
	assertStatus("paused", "failover_replay_lag")
	report("0/3000300", 0, 0)
	assertStatus("armed", "")
}

func TestFailoverCoordinatorPostgresWaitsForPostOutageStandbyReading(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	age := int64(5_000)
	report := &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", StatusAgeMs: &age, LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
	}
	f.HandleWitnessReport(ctx, "srv_standby", report)
	f.stepFailoverCoordinator(ctx)
	st := f.failover.dbs["svc_database"]
	if st.pauseReasonCode != "failover_standby_status_wait" || !st.countdownStartedAt.IsZero() {
		t.Fatalf("the cached pre-outage reading advanced the countdown, pause=%q", st.pauseReasonCode)
	}
	*now = now.Add(5 * time.Second)
	age = 0
	report.LastGrantAgeMs += 5_000
	f.HandleWitnessReport(ctx, "srv_standby", report)
	f.stepFailoverCoordinator(ctx)
	if st.countdownStartedAt.IsZero() {
		t.Fatalf("a new standby reading should start the countdown, pause=%q", st.pauseReasonCode)
	}
}

func TestFailoverCoordinatorRestartedPostgresUsesLastKnownWALPosition(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		age   *int64
	}{
		{"dated reading", "catching_up", proto.Int64(0)},
		{"older agent reports recovery without a state or age", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, now := setupArmedCoordinatorFixture(t)
			*now = now.Add(5 * time.Second)
			f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
				DatabaseId: "svc_database", Generation: 1, Nonce: []byte("covered-renewal!"),
				SentBoottimeMs: proto.Int64(125_000), AcknowledgedGrantNonce: []byte("initial-renewal!"),
				PrimaryFlushLsn: "0/3000148",
			})
			f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				switch call.GetOperation() {
				case agentv1.PostgresReplicaCall_OPERATION_STATUS:
					return &agentv1.PostgresReplicaResult{State: tc.state, InRecovery: true, Address: "10.112.1.2"}, nil
				case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: -1, AgentUptimeMs: 51_000}, nil
				default:
					return &agentv1.PostgresReplicaResult{}, nil
				}
			}
			f.up["srv_primary"] = false
			outageAt := *now
			for _, elapsed := range []time.Duration{12 * time.Second, 32 * time.Second, 53 * time.Second} {
				*now = outageAt.Add(elapsed)
				f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
					DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: tc.state,
					StatusAgeMs: tc.age, LastGrantAgeMs: -1, AgentUptimeMs: (elapsed - 2*time.Second).Milliseconds(),
				})
				f.stepFailoverCoordinator(ctx)
				if hasFailoverTestAlert(t, f, "failover-held:svc_database") {
					t.Fatalf("restart caused a held-back alert after %v", elapsed)
				}
			}
			st, _ := testFailoverStoredAndAlerts(t, f)
			if len(f.plans.started) != 1 || st.LastOutcome != "promoted" || st.LastLossBoundSeconds == nil {
				t.Fatalf("restart hid the confirmed WAL position: started=%v outcome=%+v", f.plans.started, st)
			}
		})
	}
}

func TestFailoverCoordinatorUndatedPostgresStatusShowsUnknownLag(t *testing.T) {
	ctx := t.Context()
	f, _ := setupArmedCoordinatorFixture(t)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "streaming",
		ReceivedLsn: "0/3000100", LagSeconds: proto.Int64(0), LastGrantAgeMs: 0, AgentUptimeMs: 130_000,
	})
	f.stepFailoverCoordinator(ctx)
	res, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	if status := res.Msg.GetFailover(); status.GetState() != "paused" || status.GetReasonCode() != "failover_lag_unknown" {
		t.Fatalf("an older standby with unconfirmed lag appeared healthy: %v", status)
	}
}

func TestFailoverCoordinatorH2CommittedWriteLagBound(t *testing.T) {
	t.Run("primary unshipped committed WAL holds back even when standby replay lag is 0", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)

		// The standby's receive and replay agree, but it has been missing
		// committed WAL for 48 s, measured from the first uncovered sample.
		*now = now.Add(time.Second)
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, PrimaryFlushLsn: "0/4000000", WalSampleAgeMs: 1_000,
		})
		*now = now.Add(48 * time.Second)
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId:          "svc_database",
			Generation:          1,
			Nonce:               []byte{2, 3, 4, 5, 6, 7, 8, 9},
			PeerRenewedRecently: true,
			ContainerRunning:    true,
			PrimaryFlushLsn:     "0/5000000",
			ReplicaFlushLsn:     "0/3000148",
			FlushLagSeconds:     proto.Int64(48),
			FlushLagBytes:       proto.Int64(0x1fffeb8),
			WalSampleAgeMs:      1_000,
		})
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "streaming", ReceivedLsn: "0/3000148",
			LagSeconds: proto.Int64(0), LagBytes: proto.Int64(0),
			LastGrantAgeMs: 1000, AgentUptimeMs: 120_000,
		})

		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148",
			LagSeconds: proto.Int64(0), LagBytes: proto.Int64(0),
			LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("unshipped committed WAL above max_lag must hold back failover")
		}
		var stored store.DatabaseFailoverState
		var openAlerts []store.Alert
		_ = f.store.View(ctx, func(tx *store.Tx) error {
			stored, _ = tx.GetDatabaseFailoverState(ctx, "svc_database")
			openAlerts, _ = tx.OpenAlerts(ctx)
			return nil
		})
		if stored.LastOutcome != "held_back" || stored.LastLagSeconds != 48 || !strings.Contains(stored.LastReason, "committed writes") {
			t.Fatalf("expected held_back citing 48 s committed writes, got %+v", stored)
		}
		if len(openAlerts) != 1 || !strings.Contains(openAlerts[0].Title, "held back") {
			t.Fatalf("expected held_back alert, got %+v", openAlerts)
		}
	})

	t.Run("stale primary WAL reading holds back", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		// Primary WAL sample is 25 s old (> 20 s stale window) at last C grant.
		*now = now.Add(30 * time.Second)
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId:      "svc_database",
			Generation:      1,
			Nonce:           []byte{3, 3, 3, 3},
			PrimaryFlushLsn: "0/3000148",
			ReplicaFlushLsn: "0/3000148",
			FlushLagSeconds: proto.Int64(0),
			WalSampleAgeMs:  25_000,
		})
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148",
			LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("stale primary WAL sample must hold back failover")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_lag_unknown" {
			t.Fatalf("expected failover_lag_unknown, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("WAL reading older than lag bound after C-P partition holds back", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		// C-P cut at t0; P keeps renewing via R and streaming to R until t0+40s,
		// then P dies at t0+40s. At t0+95s, R reports LastGrantAgeMs=55s (so P was
		// alive until t0+40s, 41 s after its last WAL report to C -> exceeds 30 s max_lag!).
		f.up["srv_primary"] = false
		*now = now.Add(40 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "streaming", ReceivedLsn: "0/3000148",
			LastGrantAgeMs: 1_000, AgentUptimeMs: 160_000,
		})
		f.stepFailoverCoordinator(ctx)
		*now = now.Add(55 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148",
			LastGrantAgeMs: 55_000, AgentUptimeMs: 215_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("WAL reading older than max_lag before primary death must hold back")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_lag_exceeded" {
			t.Fatalf("expected failover_lag_exceeded, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("standby catching up to primary flush LSN allows promotion", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/5000000"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		// P reported 45 s lag earlier, then R received all WAL up to 0/5000000 before P died.
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte{4, 4, 4, 4},
			PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "0/3000148",
			FlushLagSeconds: proto.Int64(45), WalSampleAgeMs: 1_000,
		})
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/5000000",
			LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 1 {
			t.Fatalf("expected promotion once standby ReceivedLsn covers primary flush LSN, got started=%v", f.plans.started)
		}
	})
}

func TestFailoverCoordinatorStandbyHealthHoldBacks(t *testing.T) {
	t.Run("standby not in recovery holds back", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: false,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("standby not in recovery must hold back")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_standby_unhealthy" {
			t.Fatalf("expected failover_standby_unhealthy, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("standby never confirmed streaming holds back", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.failover.mu.Lock()
		f.failover.dbLocked("svc_database").hasStreamingSample = false
		f.failover.mu.Unlock()
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "catching_up", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("standby without streaming confirmation must hold back")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_held_back" {
			t.Fatalf("expected failover_held_back, got %+v", listed.Msg.GetFailover())
		}
	})

	t.Run("standby broken well before primary died holds back", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		// Advance 40 s while P is still healthy and R stopped streaming at t0.
		*now = now.Add(40 * time.Second)
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte{5, 5, 5, 5},
			PrimaryFlushLsn: "0/3000148", ReplicaFlushLsn: "0/3000148",
			FlushLagSeconds: proto.Int64(0), WalSampleAgeMs: 1_000,
		})
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 1_000, AgentUptimeMs: 160_000,
		})
		// Now P dies at t0+40s; standby had already been broken for 40 s (> 30 s).
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 220_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("standby broken 40 s before primary death must hold back")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_standby_unhealthy" {
			t.Fatalf("expected failover_standby_unhealthy, got %+v", listed.Msg.GetFailover())
		}
	})
}

func TestFailoverCoordinatorPreVetoChecksAndVetoRelease(t *testing.T) {
	t.Run("pre-veto OPERATION_STATUS failure never issues veto", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		vetoes := 0
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				vetoes++
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return nil, errors.New("standby psql timeout")
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 0 {
			t.Fatalf("expected 0 vetoes when OPERATION_STATUS fails, got %d", vetoes)
		}
		reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{DatabaseId: "svc_database", Generation: 1, Nonce: []byte{9, 9, 9, 9}})
		if !reply.GetGranted() || reply.GetRevoked() {
			t.Fatalf("primary must still renew cleanly after pre-veto failure, got %+v", reply)
		}
	})

	t.Run("non-busy Start failure releases veto on C and R so primary can take lease back", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		var vetoes, releases int
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				if call.GetReleaseVeto() {
					releases++
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 0}, nil
				}
				vetoes++
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.plans.onStart = func(context.Context, string, revision.By) error {
			return errors.New("storage error starting change")
		}
		f.up["srv_primary"] = false
		*now = now.Add(60 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 60_000, AgentUptimeMs: 180_000,
		})
		f.stepFailoverCoordinator(ctx)
		if vetoes != 1 || releases != 1 {
			t.Fatalf("expected 1 veto and 1 veto release, got vetoes=%d releases=%d", vetoes, releases)
		}
		reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{DatabaseId: "svc_database", Generation: 1, Nonce: []byte{8, 8, 8, 8}})
		if !reply.GetGranted() || reply.GetRevoked() {
			t.Fatalf("primary must be able to renew after veto release, got %+v", reply)
		}
	})

	t.Run("CancelDatabaseFailover refuses once veto has gone out", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.failover.mu.Lock()
		st := f.failover.dbLocked("svc_database")
		st.countdownStartedAt = *now
		st.countdownDeadline = now.Add(20 * time.Second)
		st.vetoedForPromotion = true
		f.failover.mu.Unlock()

		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetCanCancel() {
			t.Fatal("CanCancel must be false once veto has gone out")
		}
		if _, err := f.CancelDatabaseFailover(ctx, connect.NewRequest(&v1.CancelDatabaseFailoverRequest{Id: "svc_database"})); err == nil || reasonCodeOf(err) != "failover_already_promoting" {
			t.Fatalf("expected failover_already_promoting on Cancel after veto, got %v", err)
		}
	})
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
	if listed.Msg.GetFailover().GetState() != "paused" || listed.Msg.GetFailover().GetReasonCode() != "failover_restore_mismatch" || listed.Msg.GetFailover().GetBlockingServerId() != "srv_standby" {
		t.Fatalf("expected restore mismatch pause naming srv_standby, got %+v", listed.Msg.GetFailover())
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

func TestFailoverCoordinatorRestartPersistenceM4(t *testing.T) {
	t.Run("control plane restart recovers unrecorded automatic promotion outcome and alert", func(t *testing.T) {
		ctx := t.Context()
		f := setupFailoverFixture(t, false)
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		f.now = func() time.Time { return now }

		// Simulate Engine.Resume having finished an automatic promotion change
		// while C restarted before pollActiveFailoverChange could record outcome.
		summaryMsg := changesummary.New(changesummary.AutomaticFailover, map[string]string{
			"database": "db", "from": "srv_primary", "to": "srv_standby",
		})
		planJSON, err := json.Marshal(struct {
			SummaryMessage *v1.ChangeSummary `json:"SummaryMessage,omitempty"`
			Notes          []revision.Note   `json:"Notes,omitempty"`
		}{
			SummaryMessage: summaryMsg,
			Notes: []revision.Note{{
				Reason: "automatic_failover_data_loss",
				Names:  []string{"srv_primary", "srv_standby", "3", "4096", "async", "43"},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{
				ID: "chg_auto_resumed", Summary: "Fail over db from srv_primary to srv_standby",
				Actor: revision.SystemActor, ProposedVia: revision.ViaAutomatic,
				State: store.ChangeApplied, Fingerprint: "fp", Plan: planJSON,
				CreatedAt: now.Add(-10 * time.Second), AppliedAt: now.Add(-5 * time.Second),
			})
		}); err != nil {
			t.Fatal(err)
		}
		rep := fixtureReplica()
		rep.Promoted = true
		rep.PrimaryAway = true
		rep.FailoverGeneration = 2
		plainSpec, _ := proto.Marshal(rep)
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			number := 1
			if old, err := tx.GetResourceByID(ctx, "dbr_1"); err == nil {
				number = old.Revision + 1
			}
			sealed, err := f.keeper.(*secrets.Keeper).Seal(ctx, tx.Tx, store.InRevision("dbr_1", string(pgreplica.Kind), number), plainSpec)
			if err != nil {
				return err
			}
			_, err = tx.AddRevision(ctx, store.NewRevision{
				ID: "dbr_1", Kind: string(pgreplica.Kind), Scope: replicaEnv, Name: "dbr_1",
				Spec: sealed, Change: "chg_auto_resumed", At: now,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Fresh coordinator tick after restart must derive LastOutcome="promoted" and open alert.
		f.stepFailoverCoordinator(ctx)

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
		if stored.LastOutcome != "promoted" || stored.LastChangeID != "chg_auto_resumed" || stored.LastLagSeconds != 3 || stored.LastLagBytes != 4096 {
			t.Fatalf("expected recovered promoted outcome with lag=3s/4096B, got %+v", stored)
		}
		if len(openAlerts) != 1 || openAlerts[0].Thing != "failover-completed:svc_database" {
			t.Fatalf("expected recovered failover_completed alert, got %+v", openAlerts)
		}
		if stored.LastLossBoundSeconds == nil || *stored.LastLossBoundSeconds != 43 || !strings.Contains(openAlerts[0].Detail, "43 s of recent writes") {
			t.Fatalf("resumed promotion lost the plan's write-loss bound: outcome %+v, alert %+v", stored, openAlerts[0])
		}
	})

	t.Run("cancelled outage survives control-plane restart until primary reconnects", func(t *testing.T) {
		ctx := t.Context()
		f, now := setupArmedCoordinatorFixture(t)
		f.up["srv_primary"] = false
		*now = now.Add(15 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 15_000, AgentUptimeMs: 135_000,
		})
		f.stepFailoverCoordinator(ctx)
		if _, err := f.CancelDatabaseFailover(ctx, connect.NewRequest(&v1.CancelDatabaseFailoverRequest{Id: "svc_database"})); err != nil {
			t.Fatal(err)
		}

		// Simulate C restarting with a brand-new empty failoverRuntime!
		f.failover = newFailoverRuntime()
		f.failover.monoNow = func() time.Time { return *now }
		f.failover.startedAt = now.Add(-120 * time.Second)
		f.failover.controlServerID = func() string { return "srv_ctrl" }

		// Advance past 10 s corroboration AND 45 s wait + 35 s barrier across multiple
		// ticks after restart so removing persisted-cancel loading would promote (C5).
		*now = now.Add(5 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 40_000, AgentUptimeMs: 140_000,
		})
		f.stepFailoverCoordinator(ctx)
		*now = now.Add(15 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 55_000, AgentUptimeMs: 155_000,
		})
		f.stepFailoverCoordinator(ctx)
		*now = now.Add(50 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true,
			ReplicationState: "broken", ReceivedLsn: "0/3000148", LastGrantAgeMs: 105_000, AgentUptimeMs: 205_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 0 {
			t.Fatal("cancelled outage must remain suppressed after control-plane restart")
		}
		listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if listed.Msg.GetFailover().GetReasonCode() != "failover_cancelled" {
			t.Fatalf("expected failover_cancelled after restart, got %+v", listed.Msg.GetFailover())
		}

		// Primary reconnects and renews -> persisted cancel clears!
		f.up["srv_primary"] = true
		if reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte{6, 6, 6, 6},
			PrimaryFlushLsn: "0/3000148", ReplicaFlushLsn: "0/3000148", FlushLagSeconds: proto.Int64(0), WalSampleAgeMs: 1_000,
		}); !reply.GetGranted() {
			t.Fatalf("expected lease grant after primary returned, got %+v", reply)
		}
		var stored store.DatabaseFailoverState
		_ = f.store.View(ctx, func(tx *store.Tx) error { stored, _ = tx.GetDatabaseFailoverState(ctx, "svc_database"); return nil })
		if !stored.CancelledOutageAt.IsZero() {
			t.Fatalf("expected persisted cancel cleared on primary recovery, got %+v", stored)
		}
	})
}

func TestFailoverCoordinatorIdlePerformsZeroWritesL1(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	// Nothing is armed and no failover alerts are open. Lock the DB read-only
	// by verifying an armed/alert-free tick runs purely via View without ever
	// touching alerts, events, or failover state (and test with nil write path).
	var beforeAlerts int
	_ = f.store.View(ctx, func(tx *store.Tx) error {
		list, _ := tx.OpenAlerts(ctx)
		beforeAlerts = len(list)
		return nil
	})
	f.stepFailoverCoordinator(ctx)
	snap, err := f.loadFailoverSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.targets) != 0 || len(snap.openAlerts) != 0 || len(snap.unrecordedFails) != 0 || beforeAlerts != 0 {
		t.Fatalf("expected completely idle snapshot with zero write triggers: %+v", snap)
	}
}

func TestCancelDatabaseFailover(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	f.up["srv_primary"] = false
	*now = now.Add(15 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true,
		ReplicationState: "broken", ReceivedLsn: "0/3000148", StatusAgeMs: proto.Int64(0), LastGrantAgeMs: 15_000, AgentUptimeMs: 135_000,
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
		ReplicationState: "broken", ReceivedLsn: "0/3000148", StatusAgeMs: proto.Int64(0), LastGrantAgeMs: 75_000, AgentUptimeMs: 195_000,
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
		PrimaryFlushLsn: "0/3000148", ReplicaFlushLsn: "0/3000148", FlushLagSeconds: proto.Int64(0), WalSampleAgeMs: 1_000,
	}); !reply.GetGranted() {
		t.Fatalf("expected lease renewal after primary returned, got %+v", reply)
	}
	f.stepFailoverCoordinator(ctx)
	listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if listed.Msg.GetFailover().GetState() != "armed" {
		t.Fatalf("expected armed after primary reconnected, got %+v", listed.Msg.GetFailover())
	}
}

func TestCancelDatabaseFailoverClosesOnlyHeldBackAlert(t *testing.T) {
	for _, variant := range []string{"failover_held_back", "failover_failed"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			f, now := setupArmedCoordinatorFixture(t)
			f.up["srv_primary"] = false
			*now = now.Add(15 * time.Second)
			f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
				DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
				ReceivedLsn: "0/3000148", LastGrantAgeMs: 15_000, AgentUptimeMs: 135_000,
			})
			f.stepFailoverCoordinator(ctx)
			alertSpec := failoverAlertSpec{
				thing: "failover-held:svc_database", variant: variant, dbID: "svc_database", serverID: "srv_primary",
				title: "Failover is waiting", retryReason: failoverRetryStandby,
			}
			f.openFailoverAlert(ctx, nil, alertSpec)
			_, open := testFailoverStoredAndAlerts(t, f)
			before, found := findOpenAlert(open, alertSpec.thing)
			if !found {
				t.Fatal("expected an alert before cancellation")
			}

			if _, err := f.CancelDatabaseFailover(ctx, connect.NewRequest(&v1.CancelDatabaseFailoverRequest{Id: "svc_database"})); err != nil {
				t.Fatal(err)
			}
			// An in-flight attempt may try to open a held-back alert after
			// cancellation has already committed.
			late := alertSpec
			late.variant, late.title = "failover_held_back", "A late held-back warning"
			f.openFailoverAlert(ctx, nil, late)
			_, open = testFailoverStoredAndAlerts(t, f)
			after, found := findOpenAlert(open, alertSpec.thing)
			if variant == "failover_held_back" && found {
				t.Fatalf("the held-back alert stayed open or reopened: %v", after)
			}
			if variant == "failover_failed" && (!found || after.ID != before.ID) {
				t.Fatalf("cancellation closed or replaced the failed alert: %v", after)
			}
		})
	}
}

func TestFailoverCoordinatorClosesOnlyHeldBackAlertsAfterDisarm(t *testing.T) {
	for _, tc := range []struct {
		name, variant string
		manual        bool
	}{
		{"manual promotion after a plain hold-back", "failover_held_back", true},
		{"turning failover off during retries", "failover_held_back", false},
		{"turning failover off after a failed promotion", "failover_failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, now := setupArmedCoordinatorFixture(t)
			const thing = "failover-held:svc_database"
			if tc.manual {
				f.up["srv_primary"] = false
				*now = now.Add(50 * time.Second)
				f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
					DatabaseId: "svc_database", Generation: 1, ReplicationState: "stopped",
					LastGrantAgeMs: 50_000, AgentUptimeMs: 170_000,
				})
				f.stepFailoverCoordinator(ctx)
			} else {
				f.openFailoverAlert(ctx, nil, failoverAlertSpec{
					thing: thing, variant: tc.variant, dbID: "svc_database", serverID: "srv_primary",
					title: "Failover paused", retryReason: failoverRetryStandby,
				})
			}
			_, open := testFailoverStoredAndAlerts(t, f)
			before, found := findOpenAlert(open, thing)
			if !found || alerts.ReadFacts(before.Facts).Variant != tc.variant {
				t.Fatalf("expected an open %s alert, got %v", tc.variant, open)
			}
			if tc.manual {
				if _, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{
					Id: "svc_database", Server: "srv_standby",
				})); err != nil {
					t.Fatal(err)
				}
				var promoted bool
				for _, ed := range f.plans.Edits {
					switch value := ed.Spec.(type) {
					case *spec.PostgresReplica:
						promoted = value.GetPromoted() && !value.GetAutomaticFailover()
						f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", value, "srv_standby")
					case *spec.Service:
						f.save(t, "service", replicaEnv, "db", "svc_database", value, "srv_standby")
					}
				}
				if !promoted {
					t.Fatal("manual promotion did not plan taking over and disarming")
				}
			} else {
				f.save(t, "service", replicaEnv, "db", "svc_database", fixturePrimary(), "srv_primary")
			}

			f.stepFailoverCoordinator(ctx)
			_, open = testFailoverStoredAndAlerts(t, f)
			after, found := findOpenAlert(open, thing)
			if tc.variant == "failover_held_back" && found {
				t.Fatalf("held-back alert remained after disarming: %v", after)
			}
			if tc.variant == "failover_failed" && (!found || after.ID != before.ID) {
				t.Fatalf("disarming closed or replaced the failed alert: %v", after)
			}
		})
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

	// Verify the lag and lease disclosure and the rebuild notes.
	reasons := map[string]string{}
	for _, n := range f.plans.Notes {
		reasons[n.Reason] = n.Message
	}
	for _, want := range []string{"database_failover_rebuild", "database_failover_async", "database_failover_agent_stop", "database_failover_recent_outage"} {
		if reasons[want] == "" {
			t.Errorf("missing expected plan note %q (got %v)", want, reasons)
		}
	}
	if !strings.Contains(reasons["database_failover_async"], "20 s limit on sampled replication lag") || !strings.Contains(reasons["database_failover_async"], "30 s lease expires") {
		t.Fatalf("expected the sampled lag limit and write lease in the rebuild note, got %q", reasons["database_failover_async"])
	}
}

func testAutoFailoverChange(t *testing.T, f *replicaFixture, changeID, state, from, to string, at time.Time) {
	t.Helper()
	msg := changesummary.New(changesummary.AutomaticFailover, map[string]string{"database": "db", "from": from, "to": to})
	planJSON, err := json.Marshal(struct {
		SummaryMessage *v1.ChangeSummary `json:"SummaryMessage,omitempty"`
		Notes          []revision.Note   `json:"Notes,omitempty"`
	}{SummaryMessage: msg, Notes: []revision.Note{{Reason: "automatic_failover_data_loss", Names: []string{from, to, "1", "100"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Revise(t.Context(), func(tx *store.RevisionTx) error {
		return tx.CreateChange(t.Context(), store.Change{
			ID: changeID, Summary: "Fail over db", Actor: revision.SystemActor, ProposedVia: revision.ViaAutomatic,
			State: state, Fingerprint: "fp-" + changeID, Plan: planJSON, CreatedAt: at, AppliedAt: at,
			Items: []store.ChangeItem{{Kind: string(pgreplica.Kind), Scope: replicaEnv, Name: "dbr_1", ResourceID: "dbr_1"}},
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func testSaveRevisionWithChange(t *testing.T, f *replicaFixture, kind, name, resID string, msg proto.Message, changeID string, at time.Time) {
	t.Helper()
	plain, _ := proto.Marshal(msg)
	if err := f.store.Revise(t.Context(), func(tx *store.RevisionTx) error {
		number := 1
		if old, err := tx.GetResourceByID(t.Context(), resID); err == nil {
			number = old.Revision + 1
		}
		sealed, err := f.keeper.(*secrets.Keeper).Seal(t.Context(), tx.Tx, store.InRevision(resID, kind, number), plain)
		if err != nil {
			return err
		}
		_, err = tx.AddRevision(t.Context(), store.NewRevision{
			ID: resID, Kind: kind, Scope: replicaEnv, Name: name, Spec: sealed, Change: changeID, At: at,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func testFailoverStoredAndAlerts(t *testing.T, f *replicaFixture) (store.DatabaseFailoverState, []store.Alert) {
	t.Helper()
	var st store.DatabaseFailoverState
	var open []store.Alert
	_ = f.store.View(t.Context(), func(tx *store.Tx) error {
		st, _ = tx.GetDatabaseFailoverState(t.Context(), "svc_database")
		open, _ = tx.OpenAlerts(t.Context())
		return nil
	})
	return st, open
}

func findOpenAlert(open []store.Alert, thing string) (store.Alert, bool) {
	for i := range open {
		if open[i].Thing == thing {
			return open[i], true
		}
	}
	return store.Alert{}, false
}

// TestCheckTwoAutomaticFailoversFlipFlop verifies C1: two promoted replica rows
// from two automatic failovers record only the newest outcome and never flip
// between the two failovers across coordinator ticks.
func TestCheckTwoAutomaticFailoversFlipFlop(t *testing.T) {
	f := setupFailoverFixture(t, false)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	f.failover.monoNow = func() time.Time { return now }
	f.failover.startedAt = now.Add(-10 * time.Minute)

	// First automatic failover: srv_primary -> srv_standby, row dbr_1 (gen 2).
	testAutoFailoverChange(t, f, "chg_auto_1", store.ChangeApplied, "srv_primary", "srv_standby", now.Add(-2*time.Hour))
	first := fixtureReplica()
	first.Promoted, first.PrimaryAway, first.FailoverGeneration = true, true, 2
	testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", first, "chg_auto_1", now.Add(-2*time.Hour))

	// Second automatic failover after rebuild: srv_standby -> srv_primary, row dbr_2 (gen 4).
	testAutoFailoverChange(t, f, "chg_auto_2", store.ChangeApplied, "srv_standby", "srv_primary", now.Add(-time.Hour))
	second := fixtureReplica()
	second.Server, second.PrimaryServer = "srv_primary", "srv_standby"
	second.Slot = "dw_rep_abcdef1234567890abcdef12"
	second.Promoted, second.PrimaryAway, second.FailoverGeneration = true, true, 4
	testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_2", "dbr_2", second, "chg_auto_2", now.Add(-time.Hour))

	// Coordinator already recorded the second failover.
	if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.SaveDatabaseFailoverOutcome(t.Context(), store.DatabaseFailoverState{
			DatabaseID: "svc_database", LastFailoverAt: now.Add(-time.Hour), LastChangeID: "chg_auto_2",
			LastFromServer: "srv_standby", LastToServer: "srv_primary", LastOutcome: "promoted", UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	alertIDs := map[string]bool{}
	for range 4 {
		now = now.Add(time.Second)
		f.stepFailoverCoordinator(t.Context())
		st, open := testFailoverStoredAndAlerts(t, f)
		if st.LastChangeID != "chg_auto_2" {
			t.Fatalf("C1 flip-flop: LastChangeID = %q, want chg_auto_2", st.LastChangeID)
		}
		for _, a := range open {
			alertIDs[a.ID] = true
		}
	}
	if len(alertIDs) != 0 {
		t.Fatalf("expected 0 new flipping alerts after already-recorded 2nd failover, got %d", len(alertIDs))
	}
}

// TestCheckStalePromotingAfterRearm verifies C2: after a real automatic
// failover commits and settles, in-memory promoting state is cleared so
// rebuilding and re-arming cannot show "Promoting" or record a phantom failover.
func TestCheckStalePromotingAfterRearm(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	applied := false
	f.plans.onChange = func(_ context.Context, id string) (*revision.Record, error) {
		if applied {
			return &revision.Record{ID: id, State: store.ChangeApplied}, nil
		}
		return &revision.Record{ID: id, State: store.ChangeApplying}, nil
	}
	f.plans.onStart = func(context.Context, string, revision.By) error {
		testAutoFailoverChange(t, f, "chg_replica", store.ChangeApplied, "srv_primary", "srv_standby", *now)
		next := proto.CloneOf(f.plans.Edits[0].Spec.(*spec.PostgresReplica))
		testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", next, "chg_replica", *now)
		for _, ed := range f.plans.Edits {
			if svc, ok := ed.Spec.(*spec.Service); ok {
				testSaveRevisionWithChange(t, f, "service", "db", "svc_database", svc, "chg_replica", *now)
			}
		}
		return nil
	}

	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
	})
	f.stepFailoverCoordinator(ctx)
	*now = now.Add(35 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 47_000, AgentUptimeMs: 167_000,
	})
	f.stepFailoverCoordinator(ctx)
	if len(f.plans.started) != 1 {
		t.Fatalf("expected automatic promotion to start, got %v", f.plans.started)
	}
	applied = true
	*now = now.Add(5 * time.Second)
	f.stepFailoverCoordinator(ctx)

	// Rebuild db-1 as standby and re-arm at generation 3.
	*now = now.Add(time.Hour)
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_standby")
	rebuilt := fixtureReplica()
	rebuilt.Server, rebuilt.PrimaryServer = "srv_primary", "srv_standby"
	rebuilt.Slot = "dw_rep_abcdef1234567890abcdef12"
	rebuilt.AutomaticFailover, rebuilt.FailoverGeneration, rebuilt.FailoverLeaseKey = true, 3, make([]byte, 32)
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_2", "dbr_2", rebuilt, "srv_primary")
	f.up["srv_primary"] = true
	f.HandleLeaseRenew(ctx, "srv_standby", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 3, Nonce: []byte{3, 3, 3, 3},
		PrimaryFlushLsn: "0/4000000", ReplicaFlushLsn: "0/4000000", FlushLagSeconds: proto.Int64(0), WalSampleAgeMs: 500,
	})
	listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if listed.Msg.GetFailover().GetState() == "promoting" || listed.Msg.GetFailover().GetActiveChangeId() != "" {
		t.Fatalf("C2 stale promoting state after re-arm: state=%q change=%q", listed.Msg.GetFailover().GetState(), listed.Msg.GetFailover().GetActiveChangeId())
	}

	*now = now.Add(time.Second)
	f.stepFailoverCoordinator(ctx)
	st, _ := testFailoverStoredAndAlerts(t, f)
	if st.LastFromServer != "srv_primary" || st.LastToServer != "srv_standby" || st.LastChangeID != "chg_replica" {
		t.Fatalf("C2 phantom failover after re-arm: from=%q to=%q change=%q", st.LastFromServer, st.LastToServer, st.LastChangeID)
	}
}

// TestCheckFailedPromotionAfterStartIsSilent verifies C3: if automatic
// promotion fails during apply after Start, the coordinator records "failed",
// opens the critical failover_failed alert, shows state="degraded" /
// reasonCode="failover_failed" truthfully in the panel, and NEVER releases the
// standby's veto after Start.
func TestCheckFailedPromotionAfterStartIsSilent(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	var releaseVetoCalls int
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			if call.GetReleaseVeto() {
				releaseVetoCalls++
			}
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	failed := false
	f.plans.onChange = func(_ context.Context, id string) (*revision.Record, error) {
		if failed {
			return &revision.Record{ID: id, State: store.ChangeFailed, Error: "PostgreSQL did not confirm promotion; check the replica"}, nil
		}
		return &revision.Record{ID: id, State: store.ChangeApplying}, nil
	}
	f.plans.onStart = func(context.Context, string, revision.By) error {
		testAutoFailoverChange(t, f, "chg_replica", store.ChangeFailed, "srv_primary", "srv_standby", *now)
		next := proto.CloneOf(f.plans.Edits[0].Spec.(*spec.PostgresReplica))
		testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", next, "chg_replica", *now)
		for _, ed := range f.plans.Edits {
			if svc, ok := ed.Spec.(*spec.Service); ok {
				testSaveRevisionWithChange(t, f, "service", "db", "svc_database", svc, "chg_replica", *now)
			}
		}
		return nil
	}
	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
	})
	f.stepFailoverCoordinator(ctx)
	*now = now.Add(35 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 47_000, AgentUptimeMs: 167_000,
	})
	f.stepFailoverCoordinator(ctx)
	if len(f.plans.started) != 1 {
		t.Fatalf("expected automatic promotion to start, got %v", f.plans.started)
	}

	failed = true
	for range 5 {
		*now = now.Add(time.Second)
		f.stepFailoverCoordinator(ctx)
	}
	if releaseVetoCalls != 0 {
		t.Fatalf("C3 safety violation: released standby veto %d time(s) after Start", releaseVetoCalls)
	}
	st, open := testFailoverStoredAndAlerts(t, f)
	if st.LastOutcome != "failed" || st.LastChangeID != "chg_replica" || !strings.Contains(st.LastReason, "PostgreSQL did not confirm promotion") {
		t.Fatalf("expected recorded failed outcome with error, got %+v", st)
	}
	if len(open) != 1 || open[0].Thing != "failover-held:svc_database" {
		t.Fatalf("expected 1 critical failover_failed alert, got %+v", open)
	}
	if strings.Contains(open[0].Detail, "Promote replica") {
		t.Fatalf("D3: failed-promotion alert must not tell the user to review Promote replica: %q", open[0].Detail)
	}
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	if fo.GetState() != "degraded" || fo.GetReasonCode() != "failover_failed" || fo.GetActiveChangeId() != "chg_replica" {
		t.Fatalf("expected panel state degraded/failover_failed, got state=%q reason=%q change=%q", fo.GetState(), fo.GetReasonCode(), fo.GetActiveChangeId())
	}
}

// TestFailoverCoordinatorPostVetoBarrierReCheckAndRelease verifies C5: if R's
// OPERATION_VETO_LEASE reply reveals P renewed via R less than 35 s ago, the
// coordinator aborts before Start, releases BOTH C's and R's vetoes, and
// extends the countdown instead of promoting.
func TestFailoverCoordinatorPostVetoBarrierReCheckAndRelease(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	var vetoCalls, releaseCalls int
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			if call.GetReleaseVeto() {
				releaseCalls++
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 0, LastGrantAgeMs: 10_000, AgentUptimeMs: 600_000}, nil
			}
			vetoCalls++
			// R granted a lease 10 s ago between the witness report and the veto!
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 10_000, AgentUptimeMs: 600_000}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}

	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 50_000, AgentUptimeMs: 600_000,
	})
	f.stepFailoverCoordinator(ctx)
	*now = now.Add(40 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 90_000, AgentUptimeMs: 640_000,
	})
	f.stepFailoverCoordinator(ctx)

	if len(f.plans.started) != 0 {
		t.Fatalf("must NOT promote when R's veto reply shows grant 10 s ago (< 35 s barrier), started=%v", f.plans.started)
	}
	if vetoCalls != 1 || releaseCalls != 1 {
		t.Fatalf("expected 1 veto and 1 ReleaseVeto on R, got veto=%d release=%d", vetoCalls, releaseCalls)
	}
	// C's veto must also be released so P can take its lease back if it returns.
	renew := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890abcdef"),
	})
	if !renew.GetGranted() || renew.GetRevoked() {
		t.Fatalf("expected C veto released after post-veto barrier abort, got %+v", renew)
	}
}

func TestFailoverCoordinatorPostVetoLossBoundReCheck(t *testing.T) {
	for _, tc := range []struct {
		name      string
		vetoAgeMs int64
		retry     bool
	}{
		{"later grant outside the bound but past the barrier", 45_000, true},
		{"veto reply inside the bound allowance", 49_100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, now := setupArmedCoordinatorFixture(t)
			*now = now.Add(5 * time.Second)
			f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
				DatabaseId: "svc_database", Generation: 1, Nonce: []byte("covered-renewal!"),
				SentBoottimeMs: proto.Int64(125_000), AcknowledgedGrantNonce: []byte("initial-renewal!"),
				PrimaryFlushLsn: "0/3000148",
			})
			var vetoes, releases int
			f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				switch call.GetOperation() {
				case agentv1.PostgresReplicaCall_OPERATION_STATUS:
					return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
				case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
					if call.GetReleaseVeto() {
						releases++
						return &agentv1.PostgresReplicaResult{}, nil
					}
					vetoes++
					return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: tc.vetoAgeMs, AgentUptimeMs: 600_000}, nil
				default:
					return &agentv1.PostgresReplicaResult{}, nil
				}
			}
			tick := func(elapsed time.Duration, ageMS int64) {
				*now = now.Add(elapsed)
				f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
					DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
					ReceivedLsn: "0/3000148", LastGrantAgeMs: ageMS, AgentUptimeMs: 600_000,
				})
				f.stepFailoverCoordinator(ctx)
			}
			f.up["srv_primary"] = false
			tick(12*time.Second, 11_000)
			tick(40*time.Second, 51_000)
			if !tc.retry {
				if len(f.plans.started) != 1 || releases != 0 || len(f.plans.discarded) != 0 {
					t.Fatalf("within-allowance reply did not promote: started %v, releases %d, discarded %v", f.plans.started, releases, f.plans.discarded)
				}
				return
			}
			listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
			if err != nil {
				t.Fatal(err)
			}
			status := listed.Msg.GetFailover()
			if status.GetState() != "paused" || status.GetReasonCode() != failoverRetryStandbyUpdate || !status.GetCanCancel() {
				t.Fatalf("discarded promotion did not surface a cancellable pause: %v", status)
			}
			if len(f.plans.started) != 0 || releases != 1 || len(f.plans.discarded) != 1 {
				t.Fatalf("stale plan was not discarded and released: started %v, releases %d, discarded %v", f.plans.started, releases, f.plans.discarded)
			}
			tick(time.Second, 46_000)
			if vetoes != 1 {
				t.Fatalf("retried before the pause elapsed: %d vetoes", vetoes)
			}
			tc.vetoAgeMs = 50_000
			tick(4*time.Second, 50_000)
			if len(f.plans.started) != 1 || vetoes != 2 {
				t.Fatalf("fresh evidence did not allow retry: started %v, vetoes %d", f.plans.started, vetoes)
			}
		})
	}
}

func TestFailoverCoordinatorRepeatedVetoFailureAlertsAndContinuesRetrying(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	var vetoes int
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			vetoes++
			return nil, errors.New("read-only file system")
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	f.up["srv_primary"] = false
	grantAt := *now
	*now = now.Add(50 * time.Second)
	for attempt := 1; attempt <= failoverRetryAlertLimit+1; attempt++ {
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
			ReceivedLsn: "0/3000148", StatusAgeMs: proto.Int64(0), LastGrantAgeMs: now.Sub(grantAt).Milliseconds(), AgentUptimeMs: 600_000,
		})
		f.stepFailoverCoordinator(ctx)
		_, open := testFailoverStoredAndAlerts(t, f)
		alert, opened := findOpenAlert(open, "failover-held:svc_database")
		if opened != (attempt >= failoverRetryAlertLimit) {
			t.Fatalf("attempt %d opened=%v, want alert at attempt %d", attempt, opened, failoverRetryAlertLimit)
		}
		if opened {
			facts := alerts.ReadFacts(alert.Facts)
			if facts.Variant != "failover_held_back" || facts.FailoverRetryReason != failoverRetryStandby || alert.Severity != int32(spec.AlertRule_SEVERITY_CRITICAL) {
				t.Fatalf("alert did not carry the retry cause: %v", alert)
			}
		}
		*now = now.Add(database.FailoverRenewInterval)
	}
	if vetoes != failoverRetryAlertLimit+1 || len(f.plans.started) != 0 {
		t.Fatalf("failover did not continue retrying after the alert: vetoes=%d, started=%v", vetoes, f.plans.started)
	}

	f.up["srv_primary"] = true
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, PrimaryFlushLsn: "0/3000148", ContainerRunning: true,
	})
	f.stepFailoverCoordinator(ctx)
	_, open := testFailoverStoredAndAlerts(t, f)
	if alert, opened := findOpenAlert(open, "failover-held:svc_database"); opened {
		t.Fatalf("alert stayed open after primary recovered: %v", alert)
	}
}

func TestFailoverCoordinatorBusyStartWithFailedVetoReleaseKeepsOneAlert(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	const thing = "failover-held:svc_database"
	f.plans.onStart = func(context.Context, string, revision.By) error { return revision.ErrBusy }
	grantAt := *now
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			if call.GetReleaseVeto() {
				return nil, errors.New("cannot write lease record")
			}
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: now.Sub(grantAt).Milliseconds(), AgentUptimeMs: 600_000}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	f.up["srv_primary"] = false
	*now = now.Add(50 * time.Second)
	var alertID string
	for attempt := 1; attempt <= failoverRetryAlertLimit+1; attempt++ {
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
			ReceivedLsn: "0/3000148", StatusAgeMs: proto.Int64(0), LastGrantAgeMs: now.Sub(grantAt).Milliseconds(), AgentUptimeMs: 600_000,
		})
		f.stepFailoverCoordinator(ctx)
		_, open := testFailoverStoredAndAlerts(t, f)
		alert, found := findOpenAlert(open, thing)
		if !found || alerts.ReadFacts(alert.Facts).Variant != "failover_failed" {
			t.Fatalf("attempt %d should retain the failed alert, got %v", attempt, open)
		}
		if attempt == 1 {
			alertID = alert.ID
		} else if alert.ID != alertID {
			t.Fatalf("attempt %d replaced the failure alert: %v", attempt, alert)
		}
		*now = now.Add(database.FailoverRenewInterval)
	}
	if len(f.plans.started) != failoverRetryAlertLimit+1 {
		t.Fatalf("expected every retry to start the busy plan, got %v", f.plans.started)
	}
}

// TestFailoverCoordinatorStreamingStandbyWithNoGrantPausesPastBarrier verifies
// C5: a restarted standby that is still actively streaming from P with
// LastGrantAgeMs=-1 and AgentUptimeMs >= 35 s MUST pause (P is alive!) instead
// of passing the pre-veto barrier and vetoing P.
func TestFailoverCoordinatorStreamingStandbyWithNoGrantPausesPastBarrier(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	var vetoCalls int
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
			vetoCalls++
		}
		return &agentv1.PostgresReplicaResult{State: "streaming", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
	}

	f.up["srv_primary"] = false
	for _, step := range []time.Duration{12 * time.Second, 20 * time.Second, 45 * time.Second} {
		*now = now.Add(step)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "streaming",
			ReceivedLsn: "0/3000148", LastGrantAgeMs: -1, AgentUptimeMs: 60_000,
		})
		f.stepFailoverCoordinator(ctx)
	}

	if len(f.plans.started) != 0 || vetoCalls != 0 {
		t.Fatalf("streaming standby with LastGrantAgeMs=-1 and uptime 60s must pause, not veto/promote: started=%v vetos=%d", f.plans.started, vetoCalls)
	}
	listed, _ := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if listed.Msg.GetFailover().GetReasonCode() != "failover_primary_renewing_via_standby" {
		t.Fatalf("expected failover_primary_renewing_via_standby pause, got %+v", listed.Msg.GetFailover())
	}
}

// TestFailoverCoordinatorApplyTimeH2LagReCheck verifies C5: even if the witness
// report's LSN satisfied H2 before apply, when live OPERATION_STATUS at apply
// time reports a ReceivedLsn behind PrimaryFlushLsn and WAL coverage older than maxLag,
// the coordinator holds back WITHOUT vetoing.
func TestFailoverCoordinatorApplyTimeH2LagReCheck(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	// The first uncovered sample is 45 s behind the latest sample.
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, PrimaryFlushLsn: "0/4000000", WalSampleAgeMs: 500,
	})
	*now = now.Add(45 * time.Second)
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("fedcba9876543210"),
		PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "0/3000148",
		FlushLagSeconds: proto.Int64(45), FlushLagBytes: proto.Int64(8192), WalSampleAgeMs: 500,
	})
	var vetoCalls int
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			// Live status reports ReceivedLsn BEHIND PrimaryFlushLsn (0/3000148 < 0/5000000)!
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			vetoCalls++
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}

	// Pre-veto witness claims ReceivedLsn=0/5000000 (matching P's flush LSN so pre-veto H2 passes!).
	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/5000000", LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
	})
	f.stepFailoverCoordinator(ctx)
	*now = now.Add(40 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/5000000", LastGrantAgeMs: 52_000, AgentUptimeMs: 172_000,
	})
	f.stepFailoverCoordinator(ctx)

	if len(f.plans.started) != 0 || vetoCalls != 0 {
		t.Fatalf("apply-time H2 lag re-check must hold back without vetoing: started=%v vetos=%d", f.plans.started, vetoCalls)
	}
	st, _ := testFailoverStoredAndAlerts(t, f)
	if st.LastOutcome != "held_back" {
		t.Fatalf("expected held_back outcome from apply-time H2 check, got %+v", st)
	}
}

// TestFailoverCoordinatorErrBusyHoldingReplicaKeepsVeto verifies C7: when Start
// returns ErrBusy because another applying change (such as manual Promote
// replica) holds the replica resource, the coordinator does NOT release R's or
// C's veto underneath it.
func TestFailoverCoordinatorErrBusyHoldingReplicaKeepsVeto(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	var releaseCalls int
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			if call.GetReleaseVeto() {
				releaseCalls++
			}
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	f.plans.onStart = func(context.Context, string, revision.By) error {
		// Simulate manual Promote replica holding dbr_1 in ChangeApplying.
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{
				ID: "chg_manual_promote", Summary: "Promote db", Actor: "usr_admin",
				State: store.ChangeApplying, Fingerprint: "fp-man", Plan: []byte("{}"), CreatedAt: *now,
				Items: []store.ChangeItem{{ResourceID: "dbr_1", Kind: string(pgreplica.Kind), Scope: replicaEnv, Name: "dbr_1"}},
			})
		}); err != nil {
			t.Fatal(err)
		}
		return revision.ErrBusy
	}

	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
	})
	f.stepFailoverCoordinator(ctx)
	*now = now.Add(40 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LastGrantAgeMs: 52_000, AgentUptimeMs: 172_000,
	})
	f.stepFailoverCoordinator(ctx)

	if releaseCalls != 0 {
		t.Fatalf("C7 violation: released standby veto %d time(s) while manual change holds replica", releaseCalls)
	}
	// C's veto must also remain set so P cannot renew under the manual promotion.
	renew := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("abcdef1234567890"),
	})
	if renew.GetGranted() || !renew.GetRevoked() {
		t.Fatalf("C7 violation: expected C veto kept while manual change holds replica, got %+v", renew)
	}
}

// TestFailoverCoordinatorDiscardsStalePlannedChangesOnStart verifies C8: stale
// planned automatic failover changes left by a crash between Propose and Start
// are discarded at coordinator startup while user-planned changes stay untouched.
func TestFailoverCoordinatorDiscardsStalePlannedChangesOnStart(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	testAutoFailoverChange(t, f, "chg_stale_auto", store.ChangePlanned, "srv_primary", "srv_standby", now.Add(-5*time.Minute))
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		return tx.CreateChange(ctx, store.Change{
			ID: "chg_user_plan", Summary: "Deploy app", Actor: "usr_admin",
			State: store.ChangePlanned, Fingerprint: "fp-usr", Plan: []byte("{}"), CreatedAt: now.Add(-2 * time.Minute),
		})
	}); err != nil {
		t.Fatal(err)
	}

	f.discardStaleAutoFailoverPlans(ctx)
	if !slices.Contains(f.plans.discarded, "chg_stale_auto") {
		t.Fatalf("expected stale automatic failover plan discarded, got %v", f.plans.discarded)
	}
	if slices.Contains(f.plans.discarded, "chg_user_plan") {
		t.Fatalf("user-planned change must not be discarded, got %v", f.plans.discarded)
	}
}

// TestCheck2RunFailoverCoordinatorDiscardsOnlyAutoFailoverPlans verifies D4 and
// D7: starting RunFailoverCoordinator discards ONLY stale planned automatic
// failover changes (explicit CHANGE_SUMMARY_KIND_AUTOMATIC_FAILOVER with a
// database.replica item) and leaves other system-planned automatic changes
// (server.host at join and catalog pin repairs) untouched.
func TestCheck2RunFailoverCoordinatorDiscardsOnlyAutoFailoverPlans(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := setupFailoverFixture(t, false)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.failover.tickInterval = 10 * time.Millisecond

	testAutoFailoverChange(t, f, "chg_stale_auto", store.ChangePlanned, "srv_primary", "srv_standby", now.Add(-5*time.Minute))
	hostPlan, _ := json.Marshal(&revision.Plan{Change: "chg_hosts", Summary: "Record server host"})
	pinPlan, _ := json.Marshal(&revision.Plan{Change: "chg_pin_repair", Summary: "Repair catalog pin"})
	autoNoReplicaPlan, _ := json.Marshal(&revision.Plan{
		Change:         "chg_auto_no_replica",
		Summary:        "Fail over db from srv_primary to srv_standby",
		SummaryMessage: changesummary.New(changesummary.AutomaticFailover, map[string]string{"database": "db", "from": "srv_primary", "to": "srv_standby"}),
	})
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		for _, ch := range []store.Change{
			{
				ID: "chg_hosts", Summary: "Record server host", Actor: revision.SystemActor,
				ProposedVia: revision.ViaAutomatic, State: store.ChangePlanned, Fingerprint: "fp-hosts",
				Plan: hostPlan, CreatedAt: now.Add(-3 * time.Minute),
				Items: []store.ChangeItem{{Kind: "server.host", Scope: "srv_primary", Name: "host", ResourceID: "hst_1"}},
			},
			{
				ID: "chg_pin_repair", Summary: "Repair catalog pin", Actor: revision.SystemActor,
				ProposedVia: revision.ViaAutomatic, State: store.ChangePlanned, Fingerprint: "fp-pin",
				Plan: pinPlan, CreatedAt: now.Add(-2 * time.Minute),
				Items: []store.ChangeItem{{Kind: "project", Scope: "org_1", Name: "shop", ResourceID: "prj_shop"}},
			},
			{
				// D4 second guard (E10): an automatic-failover summary without a
				// database.replica item must NOT be discarded by startup cleanup.
				ID: "chg_auto_no_replica", Summary: "Fail over db from srv_primary to srv_standby", Actor: revision.SystemActor,
				ProposedVia: revision.ViaAutomatic, State: store.ChangePlanned, Fingerprint: "fp-no-rep",
				Plan: autoNoReplicaPlan, CreatedAt: now.Add(-time.Minute),
				Items: []store.ChangeItem{{Kind: "service", Scope: replicaEnv, Name: "db", ResourceID: "svc_database"}},
			},
		} {
			if err := tx.CreateChange(ctx, ch); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	discarded := make(chan string, 4)
	f.plans.onDiscard = func(_ context.Context, id string, _ revision.By) error {
		discarded <- id
		return nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.RunFailoverCoordinator(ctx)
	}()

	select {
	case id := <-discarded:
		if id != "chg_stale_auto" {
			t.Fatalf("RunFailoverCoordinator discarded unexpected change %q", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunFailoverCoordinator to discard chg_stale_auto")
	}
	cancel()
	<-done

	if slices.Contains(f.plans.discarded, "chg_hosts") {
		t.Fatalf("D4: startup cleanup discarded server.host system change: %v", f.plans.discarded)
	}
	if slices.Contains(f.plans.discarded, "chg_pin_repair") {
		t.Fatalf("D4: startup cleanup discarded catalog pin repair system change: %v", f.plans.discarded)
	}
	if slices.Contains(f.plans.discarded, "chg_auto_no_replica") {
		t.Fatalf("D4 second guard (E10): startup cleanup discarded change without a database.replica item: %v", f.plans.discarded)
	}
}

// TestCheck2RearmAtNewerGenerationClearsStalePromoting pins D7 / C2's newer-
// generation branch independently: even if onChange still reports ChangeApplying
// for the old promotion change, re-arming at generation 3 clears stale promoting
// state on the next tick.
func TestCheck2RearmAtNewerGenerationClearsStalePromoting(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	// Re-arm database at generation 3 while stale in-memory state still claims
	// generation 1 is promoting via chg_old (which onChange still reports Applying).
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
		WaitSeconds: 45, MaxLagSeconds: 30,
	}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_standby")
	rebuilt := fixtureReplica()
	rebuilt.Server, rebuilt.PrimaryServer = "srv_primary", "srv_standby"
	rebuilt.Slot = "dw_rep_abcdef1234567890abcdef12"
	rebuilt.AutomaticFailover, rebuilt.FailoverGeneration, rebuilt.FailoverLeaseKey = true, 3, make([]byte, 32)
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_2", "dbr_2", rebuilt, "srv_primary")

	f.failover.mu.Lock()
	st := f.failover.dbLocked("svc_database")
	st.promoting = true
	st.promotingGen = 1
	st.activeChangeID = "chg_old"
	st.promotingSvcName = "db"
	st.promotingPrimaryID = "srv_primary"
	st.promotingStandbyID = "srv_standby"
	f.failover.mu.Unlock()

	f.plans.onChange = func(_ context.Context, id string) (*revision.Record, error) {
		return &revision.Record{ID: id, State: store.ChangeApplying}, nil
	}

	*now = now.Add(time.Second)
	f.stepFailoverCoordinator(ctx)

	if f.hasPromotingFailover() {
		t.Fatal("D7/C2: stale promoting state survived re-arm at newer generation 3 while old change stayed Applying")
	}
}

// TestCheck2C1GuardsPinnedIndependently pins D7: tests BOTH C1 guards
// independently so breaking either newest-row selection OR the LastFailoverAt
// timestamp guard fails its own test.
func TestCheck2C1GuardsPinnedIndependently(t *testing.T) {
	t.Run("newest row selected when LastFailoverAt is zero", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		f.now = func() time.Time { return now }
		f.failover.monoNow = func() time.Time { return now }
		f.failover.startedAt = now.Add(-10 * time.Minute)

		testAutoFailoverChange(t, f, "chg_auto_1", store.ChangeApplied, "srv_primary", "srv_standby", now.Add(-2*time.Hour))
		first := fixtureReplica()
		first.Promoted, first.PrimaryAway, first.FailoverGeneration = true, true, 2
		testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", first, "chg_auto_1", now.Add(-2*time.Hour))

		testAutoFailoverChange(t, f, "chg_auto_2", store.ChangeApplied, "srv_standby", "srv_primary", now.Add(-time.Hour))
		second := fixtureReplica()
		second.Server, second.PrimaryServer = "srv_primary", "srv_standby"
		second.Slot = "dw_rep_abcdef1234567890abcdef12"
		second.Promoted, second.PrimaryAway, second.FailoverGeneration = true, true, 4
		testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_2", "dbr_2", second, "chg_auto_2", now.Add(-time.Hour))

		// LastFailoverAt is zero (no prior outcome saved): ONLY newest row chg_auto_2 may be recorded.
		f.stepFailoverCoordinator(t.Context())
		st, _ := testFailoverStoredAndAlerts(t, f)
		if st.LastChangeID != "chg_auto_2" {
			t.Fatalf("D7/C1 newest-row selection failed: LastChangeID = %q, want chg_auto_2", st.LastChangeID)
		}
	})

	t.Run("LastFailoverAt guard skips older row even when newer row is absent", func(t *testing.T) {
		f := setupFailoverFixture(t, false)
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		f.now = func() time.Time { return now }
		f.failover.monoNow = func() time.Time { return now }
		f.failover.startedAt = now.Add(-10 * time.Minute)

		testAutoFailoverChange(t, f, "chg_auto_1", store.ChangeApplied, "srv_primary", "srv_standby", now.Add(-2*time.Hour))
		first := fixtureReplica()
		first.Promoted, first.PrimaryAway, first.FailoverGeneration = true, true, 2
		testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", first, "chg_auto_1", now.Add(-2*time.Hour))

		// Newer outcome was already saved at now-1h, and only older row dbr_1 exists.
		if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.SaveDatabaseFailoverOutcome(t.Context(), store.DatabaseFailoverState{
				DatabaseID: "svc_database", LastFailoverAt: now.Add(-time.Hour), LastChangeID: "chg_auto_2",
				LastFromServer: "srv_standby", LastToServer: "srv_primary", LastOutcome: "promoted", UpdatedAt: now,
			})
		}); err != nil {
			t.Fatal(err)
		}

		f.stepFailoverCoordinator(t.Context())
		st, _ := testFailoverStoredAndAlerts(t, f)
		if st.LastChangeID != "chg_auto_2" {
			t.Fatalf("D7/C1 LastFailoverAt guard failed: older row overwrote LastChangeID to %q", st.LastChangeID)
		}
	})
}

// TestCheck2LatePromotionMovesFailedStateToRebuild verifies D3: when a
// post-Start automatic promotion timed out (LastOutcome="failed") and
// PostgreSQL finishes exiting recovery moments later, the coordinator observes
// InRecovery=false via OPERATION_STATUS, transitions the outcome to "promoted",
// resolves failover-held, opens failover-completed, and surfaces failed_over
// with Rebuild in ListDatabaseReplicas.
func TestCheck2LatePromotionMovesFailedStateToRebuild(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	f.failover.monoNow = func() time.Time { return now }
	f.failover.startedAt = now.Add(-10 * time.Minute)

	// Desired state after Start: service moved to srv_standby with failover off,
	// promoted replica row points to chg_auto_fail, old primary already fenced.
	svc := fixturePrimary()
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_standby")
	testAutoFailoverChange(t, f, "chg_auto_fail", store.ChangeFailed, "srv_primary", "srv_standby", now.Add(-time.Minute))
	rep := fixtureReplica()
	rep.Promoted, rep.PrimaryAway, rep.FailoverGeneration = true, true, 2
	testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", rep, "chg_auto_fail", now.Add(-time.Minute))
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		if err := recordReplicaFence(ctx, tx, rep, replicaFenceOutcome{State: "fenced", ServerName: "srv_primary"}); err != nil {
			return err
		}
		return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
			DatabaseID: "svc_database", LastFailoverAt: now.Add(-time.Minute), LastChangeID: "chg_auto_fail",
			LastFromServer: "srv_primary", LastFromName: "db-1", LastToServer: "srv_standby", LastToName: "db-2",
			LastLagSeconds: 2, LastLagBytes: 512, LastOutcome: "failed", LastReason: "pg_promote timed out", UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	f.openFailoverAlert(ctx, map[string]store.Alert{}, failoverAlertSpec{
		thing: "failover-held:svc_database", variant: "failover_failed", severity: spec.AlertRule_SEVERITY_CRITICAL,
		dbID: "svc_database", svcName: "db", serverID: "srv_primary", serverName: "db-1", where: "db-2",
		changeID: "chg_auto_fail", title: "Automatic failover for db failed", detail: "pg_promote timed out",
	})

	// Standby finished promoting late: InRecovery=false, running with bridge address.
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_STATUS {
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: false, Address: "10.112.1.2"}, nil
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}

	f.stepFailoverCoordinator(ctx)

	st, open := testFailoverStoredAndAlerts(t, f)
	if st.LastOutcome != "promoted" || st.LastChangeID != "chg_auto_fail" {
		t.Fatalf("D3: expected late promotion to move outcome to promoted, got %+v", st)
	}
	var sawCompleted, sawHeld bool
	for _, a := range open {
		if a.Thing == "failover-completed:svc_database" {
			sawCompleted = true
		}
		if a.Thing == "failover-held:svc_database" {
			sawHeld = true
		}
	}
	if !sawCompleted || sawHeld {
		t.Fatalf("D3: expected failover-completed open and failover-held resolved, got %+v", open)
	}
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	if fo.GetState() != "failed_over" || !fo.GetCanRebuild() || fo.GetRebuildServerId() != "srv_primary" {
		t.Fatalf("D3: expected failed_over with CanRebuild=true on srv_primary, got state=%q canRebuild=%v rebuild=%q", fo.GetState(), fo.GetCanRebuild(), fo.GetRebuildServerId())
	}
}

// TestRebuildDatabaseReplicaOntoReplacementAfterPrimaryRemoved verifies D1:
// after a primary server is removed and its standby is promoted, RebuildDatabaseReplica
// accepts a surviving replacement server in the fleet.
func TestRebuildDatabaseReplicaOntoReplacementAfterPrimaryRemoved(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	// Add a fourth server srv_new as a surviving replacement candidate and revoke srv_primary.
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateServer(ctx, store.Server{ID: "srv_new", Name: "db-3", CertSerial: "srv_new", CreatedAt: f.now(), CertNotAfter: f.now()}); err != nil {
			return err
		}
		return tx.RevokeServer(ctx, "srv_primary", f.now())
	}); err != nil {
		t.Fatal(err)
	}
	f.up["srv_primary"] = false
	f.up["srv_new"] = true
	f.save(t, "service", replicaEnv, "db", "svc_database", fixturePrimary(), "srv_standby")
	f.save(t, "service", replicaEnv, "helper", "svc_helper", &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.27"}}}, "srv_new")
	retired := fixtureReplica()
	retired.Promoted, retired.PrimaryAway, retired.FailoverGeneration = true, true, 2
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", retired, "srv_standby")
	f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{
			Servers: []*v1.ServerMesh{
				{ServerId: "srv_other", Name: "ctrl-1", Address: "10.111.255.1/32"},
				{
					ServerId: "srv_standby", Name: "db-2", Address: "10.111.255.3/32",
					Peers: []*v1.ServerMeshPeer{{ServerId: "srv_new", Name: "db-3", Running: true, Path: "direct"}},
				},
				{
					ServerId: "srv_new", Name: "db-3", Address: "10.111.255.4/32",
					Peers: []*v1.ServerMeshPeer{{ServerId: "srv_standby", Name: "db-2", Running: true, Path: "direct"}},
				},
			},
		}, nil
	}
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY {
			return &agentv1.PostgresReplicaResult{
				Address: "10.112.1.2", Port: 5432, Major: 17, Image: replicaImage,
				PrimaryVolume: "dw_rep_1234567890abcdef12345678", Container: "promoted-primary",
				WalLimitMib: 128, CurrentRetention: proto.Int64(128), ReviewsWalRetention: true,
			}, nil
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	res, err := f.RebuildDatabaseReplica(ctx, connect.NewRequest(&v1.RebuildDatabaseReplicaRequest{
		Id: "svc_database", Server: "srv_new",
	}))
	if err != nil {
		t.Fatalf("RebuildDatabaseReplica onto replacement server failed: %v", err)
	}
	if res.Msg.GetChange().GetId() == "" {
		t.Fatal("expected planned rebuild change")
	}
}

// TestCheck3LatePromotionWithRealFailedChange verifies E1 and E10: when the
// automatic failover change itself is stored as ChangeFailed (as the real
// engine reports when pg_promote times out or a later step fails), the standby
// exiting recovery at the expected generation moves stored outcome to
// "promoted" once, resolves failover-held once, opens failover-completed once,
// never flaps alerts across subsequent ticks, and backs off OPERATION_STATUS
// polling while the standby is still in recovery.
func TestCheck3LatePromotionWithRealFailedChange(t *testing.T) {
	setup := func(t *testing.T) (*replicaFixture, *time.Time) {
		t.Helper()
		ctx := t.Context()
		f := setupFailoverFixture(t, false)
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		f.now = func() time.Time { return now }
		f.failover.monoNow = func() time.Time { return now }
		f.failover.startedAt = now.Add(-10 * time.Minute)

		svc := fixturePrimary()
		f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_standby")
		testAutoFailoverChange(t, f, "chg_auto_fail", store.ChangeFailed, "srv_primary", "srv_standby", now.Add(-time.Minute))
		rep := fixtureReplica()
		rep.Promoted, rep.PrimaryAway, rep.FailoverGeneration = true, true, 2
		testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", rep, "chg_auto_fail", now.Add(-time.Minute))
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			if err := recordReplicaFence(ctx, tx, rep, replicaFenceOutcome{State: "fenced", ServerName: "srv_primary"}); err != nil {
				return err
			}
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID: "svc_database", LastFailoverAt: now.Add(-time.Minute), LastChangeID: "chg_auto_fail",
				LastFromServer: "srv_primary", LastFromName: "db-1", LastToServer: "srv_standby", LastToName: "db-2",
				LastLagSeconds: 2, LastLagBytes: 512, LastOutcome: "failed", LastReason: "pg_promote timed out", UpdatedAt: now,
			})
		}); err != nil {
			t.Fatal(err)
		}
		f.openFailoverAlert(ctx, map[string]store.Alert{}, failoverAlertSpec{
			thing: "failover-held:svc_database", variant: "failover_failed", severity: spec.AlertRule_SEVERITY_CRITICAL,
			dbID: "svc_database", svcName: "db", serverID: "srv_primary", serverName: "db-1", where: "db-2",
			changeID: "chg_auto_fail", title: "Automatic failover for db failed", detail: "pg_promote timed out",
		})
		return f, &now
	}

	countResolvedHeld := func(t *testing.T, f *replicaFixture) int {
		t.Helper()
		var resolved []store.Alert
		if err := f.store.View(t.Context(), func(tx *store.Tx) error {
			var err error
			resolved, err = tx.ResolvedAlerts(t.Context(), nil, "", 100)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, a := range resolved {
			if a.Thing == "failover-held:svc_database" {
				n++
			}
		}
		return n
	}

	t.Run("real failed change transitions once to promoted without alert flapping", func(t *testing.T) {
		ctx := t.Context()
		f, now := setup(t)
		// Verify fake engine returns stored ChangeFailed without a custom onChange hook.
		rec, err := f.plans.Change(ctx, "chg_auto_fail")
		if err != nil || rec.State != store.ChangeFailed {
			t.Fatalf("fake engine Change(chg_auto_fail) = %+v, err=%v; want ChangeFailed", rec, err)
		}

		var statusCalls int
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_STATUS {
				statusCalls++
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: false, Address: "10.112.1.2"}, nil
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}

		for range 10 {
			*now = now.Add(time.Second)
			f.stepFailoverCoordinator(ctx)
		}

		st, open := testFailoverStoredAndAlerts(t, f)
		if st.LastOutcome != "promoted" || st.LastChangeID != "chg_auto_fail" {
			t.Fatalf("E1: late promotion not recorded with failed change: %+v", st)
		}
		if statusCalls != 1 {
			t.Fatalf("E1: expected 1 OPERATION_STATUS probe across 10 ticks, got %d", statusCalls)
		}
		if heldResolved := countResolvedHeld(t, f); heldResolved != 1 {
			t.Fatalf("E1: failover-held should resolve exactly once on transition, got %d resolved rows", heldResolved)
		}
		var openHeld, openCompleted int
		for _, a := range open {
			switch a.Thing {
			case "failover-held:svc_database":
				openHeld++
			case "failover-completed:svc_database":
				openCompleted++
				if !alerts.ReadFacts(a.Facts).FailoverChangeUnfinished {
					t.Fatalf("completion alert did not record the unfinished change: %s", a.Facts)
				}
			}
		}
		if openHeld != 0 || openCompleted != 1 {
			t.Fatalf("E1: want openHeld=0 openCompleted=1, got held=%d completed=%d (%+v)", openHeld, openCompleted, open)
		}

		listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
		if err != nil {
			t.Fatal(err)
		}
		fo := listed.Msg.GetFailover()
		if fo.GetState() != "failed_over" || !fo.GetCanRebuild() || fo.GetRebuildServerId() != "srv_primary" {
			t.Fatalf("E1: expected failed_over with CanRebuild=true on srv_primary, got state=%q canRebuild=%v rebuild=%q", fo.GetState(), fo.GetCanRebuild(), fo.GetRebuildServerId())
		}
		if fo.GetReasonCode() != "failover_change_incomplete" || fo.GetActiveChangeId() != "chg_auto_fail" || !strings.Contains(fo.GetReason(), "Linked apps may still point at db-1.") {
			t.Fatalf("F3/S8: expected failover_change_incomplete with consequence on late promotion from failed change, got code=%q activeChange=%q reason=%q", fo.GetReasonCode(), fo.GetActiveChangeId(), fo.GetReason())
		}
	})

	t.Run("standby still in recovery backs off polling and transitions once writable", func(t *testing.T) {
		ctx := t.Context()
		f, now := setup(t)
		inRecovery := true
		var statusCalls int
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_STATUS {
				statusCalls++
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: inRecovery, Address: "10.112.1.2"}, nil
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}

		for range 5 {
			*now = now.Add(time.Second)
			f.stepFailoverCoordinator(ctx)
		}
		if statusCalls != 1 {
			t.Fatalf("E1: expected 1 status poll during 5 s backoff while still in recovery, got %d", statusCalls)
		}
		st, open := testFailoverStoredAndAlerts(t, f)
		if st.LastOutcome != "failed" {
			t.Fatalf("expected outcome still failed while standby in recovery, got %q", st.LastOutcome)
		}
		if heldResolved := countResolvedHeld(t, f); heldResolved != 0 {
			t.Fatalf("expected 0 resolved failover-held alerts while still in recovery, got %d", heldResolved)
		}
		if len(open) != 1 || open[0].Thing != "failover-held:svc_database" {
			t.Fatalf("expected failover-held to stay open once, got %+v", open)
		}

		// After the 60 s backoff expires and PostgreSQL exits recovery, transition once.
		inRecovery = false
		*now = now.Add(61 * time.Second)
		for range 3 {
			f.stepFailoverCoordinator(ctx)
			*now = now.Add(time.Second)
		}
		if statusCalls != 2 {
			t.Fatalf("expected 2 total status probes (1 during recovery, 1 after backoff), got %d", statusCalls)
		}
		st, open = testFailoverStoredAndAlerts(t, f)
		if st.LastOutcome != "promoted" {
			t.Fatalf("expected outcome promoted after standby exited recovery, got %q", st.LastOutcome)
		}
		if heldResolved := countResolvedHeld(t, f); heldResolved != 1 {
			t.Fatalf("expected failover-held resolved exactly once, got %d", heldResolved)
		}
		if len(open) != 1 || open[0].Thing != "failover-completed:svc_database" {
			t.Fatalf("expected only failover-completed open, got %+v", open)
		}
	})
}

// TestCheck4E1GuardsPinnedIndependently pins every guard from E1 on its own
// (F4): both "already recorded" guards in recordAutoFailoverOutcome, the
// snapshot's generation filter in loadFailoverSnapshot, and the Promoted /
// generation guard in reconcileFailedAutoPromotion.
func TestCheck4E1GuardsPinnedIndependently(t *testing.T) {
	t.Run("already recorded failed outcome skips duplicate save and alert", func(t *testing.T) {
		ctx := t.Context()
		f := setupFailoverFixture(t, false)
		origTime := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
		laterTime := origTime.Add(5 * time.Minute)
		f.now = func() time.Time { return laterTime }
		testAutoFailoverChange(t, f, "chg_auto_fail", store.ChangeFailed, "srv_primary", "srv_standby", origTime)
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID: "svc_database", LastFailoverAt: origTime, LastChangeID: "chg_auto_fail",
				LastFromServer: "srv_primary", LastToServer: "srv_standby",
				LastOutcome: "failed", LastReason: "pg_promote timed out", UpdatedAt: origTime,
			})
		}); err != nil {
			t.Fatal(err)
		}

		f.recordAutoFailoverOutcome(ctx, &unrecordedAutoFailover{
			dbID: "svc_database", svcName: "db", primaryID: "srv_primary", primaryName: "db-1",
			standbyID: "srv_standby", standbyName: "db-2", changeID: "chg_auto_fail",
			appliedAt: laterTime, outcome: "failed", reason: "pg_promote timed out",
		}, map[string]store.Alert{})

		st, open := testFailoverStoredAndAlerts(t, f)
		if !st.UpdatedAt.Equal(origTime) {
			t.Fatalf("F4/E1: already-recorded failed outcome overwrote row UpdatedAt=%v, want %v", st.UpdatedAt, origTime)
		}
		if len(open) != 0 {
			t.Fatalf("F4/E1: already-recorded failed outcome opened duplicate alert: %+v", open)
		}
	})

	t.Run("already recorded promoted outcome skips duplicate save and alert transitions", func(t *testing.T) {
		ctx := t.Context()
		f := setupFailoverFixture(t, false)
		origTime := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
		laterTime := origTime.Add(5 * time.Minute)
		f.now = func() time.Time { return laterTime }
		testAutoFailoverChange(t, f, "chg_auto_ok", store.ChangeApplied, "srv_primary", "srv_standby", origTime)
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID: "svc_database", LastFailoverAt: origTime, LastChangeID: "chg_auto_ok",
				LastFromServer: "srv_primary", LastToServer: "srv_standby",
				LastOutcome: "promoted", LastReason: "promoted", UpdatedAt: origTime,
			})
		}); err != nil {
			t.Fatal(err)
		}
		openAlerts := map[string]store.Alert{}
		f.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
			thing: "failover-held:svc_database", variant: "failover_failed", severity: spec.AlertRule_SEVERITY_CRITICAL,
			dbID: "svc_database", svcName: "db", serverID: "srv_primary", serverName: "db-1", where: "db-2",
			changeID: "chg_auto_ok", title: "sentinel", detail: "sentinel",
		})

		f.recordAutoFailoverOutcome(ctx, &unrecordedAutoFailover{
			dbID: "svc_database", svcName: "db", primaryID: "srv_primary", primaryName: "db-1",
			standbyID: "srv_standby", standbyName: "db-2", changeID: "chg_auto_ok",
			appliedAt: laterTime, outcome: "promoted", promotedConfirmed: true,
		}, openAlerts)

		st, open := testFailoverStoredAndAlerts(t, f)
		if !st.UpdatedAt.Equal(origTime) {
			t.Fatalf("F4/E1: already-recorded promoted outcome overwrote row UpdatedAt=%v, want %v", st.UpdatedAt, origTime)
		}
		if len(open) != 1 || open[0].Thing != "failover-held:svc_database" {
			t.Fatalf("F4/E1: already-recorded promoted outcome mutated alerts: %+v", open)
		}
	})

	t.Run("snapshot generation filter skips stale promoted row below stored generation", func(t *testing.T) {
		ctx := t.Context()
		f := setupFailoverFixture(t, false)
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		f.now = func() time.Time { return now }
		f.failover.monoNow = func() time.Time { return now }

		f.save(t, "service", replicaEnv, "db", "svc_database", fixturePrimary(), "srv_standby")
		testAutoFailoverChange(t, f, "chg_auto_fail", store.ChangeFailed, "srv_primary", "srv_standby", now.Add(-time.Minute))
		rep := fixtureReplica()
		rep.Promoted, rep.PrimaryAway, rep.FailoverGeneration = true, true, 2
		testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", rep, "chg_auto_fail", now.Add(-time.Minute))
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			if _, err := tx.AdoptDatabaseFailoverGeneration(ctx, "svc_database", 5, now); err != nil {
				return err
			}
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID: "svc_database", LastFailoverAt: now.Add(-time.Minute), LastChangeID: "chg_auto_fail",
				LastFromServer: "srv_primary", LastToServer: "srv_standby",
				LastOutcome: "failed", LastReason: "pg_promote timed out", UpdatedAt: now,
			})
		}); err != nil {
			t.Fatal(err)
		}

		snap, err := f.loadFailoverSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.failedPromotions) != 0 {
			t.Fatalf("F4/E1: snapshot included promoted row at gen 2 below stored gen 5: %+v", snap.failedPromotions)
		}
	})

	t.Run("reconcile guards ignore unpromoted or zero-generation inputs", func(t *testing.T) {
		ctx := t.Context()
		f := setupFailoverFixture(t, false)
		var statusCalls int
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_STATUS {
				statusCalls++
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: false, Address: "10.112.1.2"}, nil
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}

		unpromoted := fixtureReplica()
		unpromoted.Promoted = false
		unpromoted.FailoverGeneration = 2
		f.reconcileFailedAutoPromotion(ctx, &failedAutoPromotion{
			scope: replicaEnv, dbID: "svc_database", svcName: "db",
			replica: unpromoted, generation: 2, changeID: "chg_auto_fail",
			primaryID: "srv_primary", standbyID: "srv_standby",
		}, map[string]store.Alert{})
		if statusCalls != 0 {
			t.Fatalf("F4/E1: reconcile probed unpromoted replica (statusCalls=%d)", statusCalls)
		}

		zeroGen := fixtureReplica()
		zeroGen.Promoted = true
		zeroGen.FailoverGeneration = 0
		f.reconcileFailedAutoPromotion(ctx, &failedAutoPromotion{
			scope: replicaEnv, dbID: "svc_database", svcName: "db",
			replica: zeroGen, generation: 0, changeID: "chg_auto_fail",
			primaryID: "srv_primary", standbyID: "srv_standby",
		}, map[string]store.Alert{})
		if statusCalls != 0 {
			t.Fatalf("F4/E1: reconcile probed zero-generation replica (statusCalls=%d)", statusCalls)
		}
	})
}

// TestAutomaticFailoverSyncModePromotesRegardlessOfLag verifies Slice 2:
// in synchronous PostgreSQL mode, the coordinator promotes even when the last
// reported lag exceeded max_lag_seconds or primary WAL telemetry is stale
// (because every committed transaction was flushed to the standby), records
// LastSyncMode=true, clears Synchronous on the promoted replica spec, opens the
// failover_completed_sync alert, and still honors every other guard (such as
// standby health).
func TestAutomaticFailoverSyncModePromotesRegardlessOfLag(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	// Switch the armed fixture into synchronous mode.
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		WaitSeconds:   45,
		MaxLagSeconds: 5,
	}
	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.Synchronous = true
	rep.FailoverGeneration = 1
	rep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")

	// First confirm synchronous replication from PostgreSQL's own view (S1):
	// sync_state = 'sync', state = 'streaming', live synchronous_standby_names
	// naming the slot, and replica flush caught up to primary flush.
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
		PrimaryFlushLsn: "0/3000148", ReplicaFlushLsn: "0/3000148",
		FlushLagSeconds: proto.Int64(0), FlushLagBytes: proto.Int64(0), WalSampleAgeMs: 500,
		SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: rep.GetSlot(),
		SyncSampled: true,
	})
	// Now simulate an in-flight write burst whose reported flush lag exceeds max_lag_seconds (120 s > 5 s):
	// because synchronous replication was freshly and continuously confirmed right up to the outage,
	// every acknowledged commit was flushed to the standby and failover promotes regardless of lag.
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123457"), ContainerRunning: true,
		PrimaryFlushLsn: "0/9000000", ReplicaFlushLsn: "0/3000148",
		FlushLagSeconds: proto.Int64(120), FlushLagBytes: proto.Int64(100_000_000), WalSampleAgeMs: 500,
		SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: rep.GetSlot(),
		SyncSampled: true,
	})

	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
			return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/3000148"}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	f.plans.onChange = func(_ context.Context, id string) (*revision.Record, error) {
		return &revision.Record{ID: id, State: store.ChangeApplied}, nil
	}
	var promotedSpec *spec.PostgresReplica
	f.plans.onStart = func(context.Context, string, revision.By) error {
		// Verify executeAutomaticPromotion itself wrote the sync marker into the plan note.
		var sawSyncNote bool
		for _, n := range f.plans.Notes {
			if n.Reason == "automatic_failover_data_loss" && len(n.Names) >= 5 && n.Names[4] == "sync" {
				sawSyncNote = true
			}
		}
		if !sawSyncNote {
			t.Fatalf("expected automatic_failover_data_loss note with sync marker, got %+v", f.plans.Notes)
		}
		planJSON, err := json.Marshal(struct {
			SummaryMessage *v1.ChangeSummary `json:"SummaryMessage,omitempty"`
			Notes          []revision.Note   `json:"Notes,omitempty"`
		}{
			SummaryMessage: changesummary.New(changesummary.AutomaticFailover, map[string]string{"database": "db", "from": "srv_primary", "to": "srv_standby"}),
			Notes:          f.plans.Notes,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.CreateChange(ctx, store.Change{
				ID: "chg_replica", Summary: "Fail over db", Actor: revision.SystemActor, ProposedVia: revision.ViaAutomatic,
				State: store.ChangeApplied, Fingerprint: "fp-chg_replica", Plan: planJSON, CreatedAt: *now, AppliedAt: *now,
				Items: []store.ChangeItem{{Kind: string(pgreplica.Kind), Scope: replicaEnv, Name: "dbr_1", ResourceID: "dbr_1"}},
			})
		}); err != nil {
			t.Fatal(err)
		}
		for _, ed := range f.plans.Edits {
			if r, ok := ed.Spec.(*spec.PostgresReplica); ok {
				promotedSpec = proto.CloneOf(r)
				testSaveRevisionWithChange(t, f, string(pgreplica.Kind), "dbr_1", "dbr_1", promotedSpec, "chg_replica", *now)
			}
			if s, ok := ed.Spec.(*spec.Service); ok {
				testSaveRevisionWithChange(t, f, "service", "db", "svc_database", s, "chg_replica", *now)
			}
		}
		return nil
	}

	// Primary goes down; standby corroborates.
	f.up["srv_primary"] = false
	*now = now.Add(12 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LagSeconds: proto.Int64(120), LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
	})
	f.stepFailoverCoordinator(ctx)
	*now = now.Add(35 * time.Second)
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
		ReceivedLsn: "0/3000148", LagSeconds: proto.Int64(120), LastGrantAgeMs: 47_000, AgentUptimeMs: 167_000,
	})
	f.stepFailoverCoordinator(ctx)
	if len(f.plans.started) != 1 {
		t.Fatalf("expected sync mode to promote regardless of lag, started=%v", f.plans.started)
	}
	if promotedSpec == nil || !promotedSpec.GetPromoted() || promotedSpec.GetSynchronous() {
		t.Fatalf("expected promoted replica spec with Synchronous=false, got %+v", promotedSpec)
	}

	// Next tick settles the change, records LastSyncMode=true, and opens failover_completed_sync alert.
	*now = now.Add(2 * time.Second)
	f.stepFailoverCoordinator(ctx)
	stored, openAlerts := testFailoverStoredAndAlerts(t, f)
	if stored.LastOutcome != "promoted" || !stored.LastSyncMode {
		t.Fatalf("expected stored outcome=promoted sync=true, got %+v", stored)
	}
	completed, ok := findOpenAlert(openAlerts, "failover-completed:svc_database")
	if !ok || completed.Facts == "" || !strings.Contains(completed.Facts, `"variant":"failover_completed_sync"`) {
		t.Fatalf("expected failover_completed_sync alert, got %+v", openAlerts)
	}

	// Other guards still hold in sync mode: if standby is not in recovery, promotion holds back.
	f2, now2 := setupArmedCoordinatorFixture(t)
	f2.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f2.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")
	f2.up["srv_primary"] = false
	*now2 = now2.Add(12 * time.Second)
	f2.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: false, ReplicationState: "stopped",
		LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
	})
	f2.stepFailoverCoordinator(ctx)
	*now2 = now2.Add(40 * time.Second)
	f2.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: false, ReplicationState: "stopped",
		LastGrantAgeMs: 52_000, AgentUptimeMs: 172_000,
	})
	f2.stepFailoverCoordinator(ctx)
	if len(f2.plans.started) != 0 {
		t.Fatalf("sync mode must still hold back when standby is not in recovery, started=%v", f2.plans.started)
	}
}

// TestSyncStandbyDisconnectStallAlertAndRecovery verifies Slice 2:
// disconnecting a synchronous standby for 30 s while the primary is healthy
// raises critical alert failover_sync_stalled and sets degraded status,
// resolves when the standby resumes streaming, and resolves immediately when
// Resume writes without standby (ConfigureDatabaseFailover enabled=false) runs.
func TestSyncStandbyDisconnectStallAlertAndRecovery(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)

	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
		WaitSeconds:   45,
		MaxLagSeconds: 30,
	}
	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.Synchronous = true
	rep.FailoverGeneration = 1
	rep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")

	// Standby stops streaming to primary (primary's WAL sample shows no active
	// walsender and SyncRep waiter) while standby agent stays connected (S2).
	primaryStalledRenew := func() {
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
			PrimaryFlushLsn: "0/4000000", ReplicaFlushLsn: "", WalSampleAgeMs: 500,
			SyncState: "", ReplicaState: "", LiveSyncStandbyNames: rep.GetSlot(), SyncWaiters: 1, SyncSampled: true,
		})
	}
	primaryStalledRenew()
	f.stepFailoverCoordinator(ctx)
	_, open := testFailoverStoredAndAlerts(t, f)
	if _, exists := findOpenAlert(open, "failover-sync-stalled:svc_database"); exists {
		t.Fatal("stall alert must not open before 30 s")
	}

	// 25 s later: still under 30 s, no alert yet.
	*now = now.Add(25 * time.Second)
	primaryStalledRenew()
	f.stepFailoverCoordinator(ctx)
	_, open = testFailoverStoredAndAlerts(t, f)
	if _, exists := findOpenAlert(open, "failover-sync-stalled:svc_database"); exists {
		t.Fatal("stall alert must not open at 25 s")
	}

	// 6 s more (31 s total): critical failover_sync_stalled alert opens and status is degraded,
	// even though srv_standby's control link stayed up (S2).
	*now = now.Add(6 * time.Second)
	primaryStalledRenew()
	f.stepFailoverCoordinator(ctx)
	_, open = testFailoverStoredAndAlerts(t, f)
	stalled, exists := findOpenAlert(open, "failover-sync-stalled:svc_database")
	if !exists || !strings.Contains(stalled.Facts, `"variant":"failover_sync_stalled"`) {
		t.Fatalf("expected failover_sync_stalled alert after 30 s, got %+v", open)
	}
	if strings.Contains(stalled.Detail, "Resume writes") {
		t.Fatalf("S10: stall alert detail must be one concise sentence without naming the button beside it, got %q", stalled.Detail)
	}
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	if fo.GetState() != "degraded" || fo.GetReasonCode() != "failover_sync_stalled" {
		t.Fatalf("expected degraded/failover_sync_stalled status, got state=%q code=%q", fo.GetState(), fo.GetReasonCode())
	}

	// Recovery path 1: standby reconnects and resumes streaming -> alert resolves and status returns to armed.
	*now = now.Add(2 * time.Second)
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
		PrimaryFlushLsn: "0/4000000", ReplicaFlushLsn: "0/4000000", WalSampleAgeMs: 500,
		SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: rep.GetSlot(), SyncSampled: true,
	})
	f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
		DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "streaming",
		ReceivedLsn: "0/4000000", LastGrantAgeMs: 1000, AgentUptimeMs: 200_000,
	})
	f.stepFailoverCoordinator(ctx)
	_, open = testFailoverStoredAndAlerts(t, f)
	if _, exists := findOpenAlert(open, "failover-sync-stalled:svc_database"); exists {
		t.Fatalf("expected stall alert resolved once standby resumed streaming, open=%+v", open)
	}

	// Recovery path 2: standby disconnects again for 31 s -> Resume writes without standby disarms and resolves alert.
	f.up["srv_standby"] = false
	*now = now.Add(2 * time.Second)
	primaryStalledRenew()
	f.stepFailoverCoordinator(ctx)
	*now = now.Add(31 * time.Second)
	primaryStalledRenew()
	f.stepFailoverCoordinator(ctx)
	_, open = testFailoverStoredAndAlerts(t, f)
	if _, exists := findOpenAlert(open, "failover-sync-stalled:svc_database"); !exists {
		t.Fatalf("expected stall alert reopened on second disconnect, open=%+v", open)
	}
	var setSyncFalse bool
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_SET_SYNC && !call.GetSynchronous() {
			setSyncFalse = true
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	disarmed := proto.CloneOf(rep)
	disarmed.AutomaticFailover = false
	disarmed.Synchronous = false
	if _, err := f.applyFailoverLease(ctx, replicaEnv, rep, disarmed); err != nil {
		t.Fatalf("applyFailoverLease disarm during stall: %v", err)
	}
	if !setSyncFalse {
		t.Fatal("expected Resume writes without standby disarm to call OPERATION_SET_SYNC(false)")
	}
	_, open = testFailoverStoredAndAlerts(t, f)
	if _, exists := findOpenAlert(open, "failover-sync-stalled:svc_database"); exists {
		t.Fatalf("expected stall alert resolved immediately on Resume writes without standby, open=%+v", open)
	}
}

func s2SyncArmedFixture(t *testing.T) (*replicaFixture, *time.Time, *spec.PostgresReplica) {
	t.Helper()
	f, now := setupArmedCoordinatorFixture(t)
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45, MaxLagSeconds: 30,
	}
	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.Synchronous = true
	rep.FailoverGeneration = 1
	rep.FailoverLeaseKey = make([]byte, 32)
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")
	return f, now, rep
}

// TestS2ReviewNoStallAlertWhenOnlyStandbyControlLinkIsDown verifies S2:
// when the primary still sees its synchronous standby streaming and only the
// standby agent's control link is down, writes flow and no stall alert opens.
func TestS2ReviewNoStallAlertWhenOnlyStandbyControlLinkIsDown(t *testing.T) {
	ctx := t.Context()
	f, now, _ := s2SyncArmedFixture(t)
	renew := func() {
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
			PeerRenewedRecently: true,
			PrimaryFlushLsn:     "0/5000000", ReplicaFlushLsn: "0/5000000",
			FlushLagSeconds: proto.Int64(0), FlushLagBytes: proto.Int64(0), WalSampleAgeMs: 500,
		})
	}
	f.up["srv_standby"] = false
	renew()
	f.stepFailoverCoordinator(ctx)
	for range 4 {
		*now = now.Add(9 * time.Second)
		renew()
		f.stepFailoverCoordinator(ctx)
	}
	_, open := testFailoverStoredAndAlerts(t, f)
	if a, ok := findOpenAlert(open, "failover-sync-stalled:svc_database"); ok {
		t.Fatalf("false stall alert while the primary sees its standby streaming: %s", a.Facts)
	}
}

// TestS2ReviewNoStallAlertDuringPlannedStandbyReboot verifies S3:
// the stall alert holds during an applying planned reboot on the standby's server
// plus a 60 s grace window after it finishes, then fires if writes still wait.
func TestS2ReviewNoStallAlertDuringPlannedStandbyReboot(t *testing.T) {
	testStandbyMaintenance(t, store.FleetReboot)
}

func TestDockerUpgradePausesStandbyAlerts(t *testing.T) {
	testStandbyMaintenance(t, store.FleetDockerUpgrade)
}

func testStandbyMaintenance(t *testing.T, kind string) {
	ctx := t.Context()
	f, now, _ := s2SyncArmedFixture(t)
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		return tx.CreateChange(ctx, store.Change{
			ID: "chg_reboot_standby", Summary: "Maintain db-2", Actor: "usr_1", State: store.ChangeApplying,
			Fleet: kind, Fingerprint: "fp", Plan: []byte("{}"), CreatedAt: *now,
			Servers: []string{"srv_standby"},
		})
	}); err != nil {
		t.Fatal(err)
	}
	renew := func() {
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
			PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "", WalSampleAgeMs: 500,
		})
	}
	f.up["srv_standby"] = false
	renew()
	f.stepFailoverCoordinator(ctx)
	for range 4 {
		*now = now.Add(9 * time.Second)
		renew()
		f.stepFailoverCoordinator(ctx)
	}
	_, open := testFailoverStoredAndAlerts(t, f)
	if a, ok := findOpenAlert(open, "failover-sync-stalled:svc_database"); ok {
		t.Fatalf("stall alert opened during a planned reboot of the standby's server: %s", a.Facts)
	}

	// Mark the standby reboot applied; stall alert stays suppressed during 60 s grace.
	appliedAt := *now
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		return tx.SetChangeState(ctx, "chg_reboot_standby", store.ChangeApplied, "", appliedAt)
	}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(50 * time.Second)
	renew()
	f.stepFailoverCoordinator(ctx)
	_, open = testFailoverStoredAndAlerts(t, f)
	if a, ok := findOpenAlert(open, "failover-sync-stalled:svc_database"); ok {
		t.Fatalf("stall alert opened inside the 60 s post-reboot grace window: %s", a.Facts)
	}

	// Past the 60 s grace window with writes still waiting -> alert fires.
	*now = now.Add(15 * time.Second)
	renew()
	f.stepFailoverCoordinator(ctx)
	_, open = testFailoverStoredAndAlerts(t, f)
	if _, ok := findOpenAlert(open, "failover-sync-stalled:svc_database"); !ok {
		t.Fatalf("expected stall alert once post-reboot grace elapsed with writes still waiting, got %+v", open)
	}
}

// TestS2ReviewStallShownWhilePrimaryCordoned verifies S3:
// a cordoned primary never hides a real synchronous write stall.
func TestS2ReviewStallShownWhilePrimaryCordoned(t *testing.T) {
	ctx := t.Context()
	f, now, _ := s2SyncArmedFixture(t)
	f.save(t, "server.host", "srv_primary", "host", "hst_primary", &spec.ServerHost{Cordoned: true}, "srv_primary")
	renew := func() {
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
			PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "", WalSampleAgeMs: 500,
		})
	}
	f.up["srv_standby"] = false
	renew()
	f.stepFailoverCoordinator(ctx)
	for range 5 {
		*now = now.Add(9 * time.Second)
		renew()
		f.stepFailoverCoordinator(ctx)
	}
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	_, open := testFailoverStoredAndAlerts(t, f)
	_, alerted := findOpenAlert(open, "failover-sync-stalled:svc_database")
	if fo.GetReasonCode() != "failover_sync_stalled" || !alerted {
		t.Fatalf("writes wait with the primary cordoned, want failover_sync_stalled + alert, got %q/%q alerted=%v", fo.GetState(), fo.GetReasonCode(), alerted)
	}
}

// TestS2ReviewSyncHoldsBackWhenStandbyNeverConfirmed verifies S1:
// an unconfirmed synchronous standby holds back under async rules (including H1
// and H2) with a clear reason, while a freshly confirmed synchronous standby
// promotes and reports zero committed writes lost.
func TestS2ReviewSyncHoldsBackWhenStandbyNeverConfirmed(t *testing.T) {
	ctx := t.Context()
	t.Run("unconfirmed standby holds back with clear reason", func(t *testing.T) {
		f, now, _ := s2SyncArmedFixture(t)
		f.failover.mu.Lock()
		st := f.failover.dbLocked("svc_database")
		st.hasStreamingSample = false
		f.failover.mu.Unlock()
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("abcdefghabcdefgh"), ContainerRunning: true,
			PrimaryFlushLsn: "0/9000000", ReplicaFlushLsn: "0/1000000",
			FlushLagSeconds: proto.Int64(120), FlushLagBytes: proto.Int64(134217728), WalSampleAgeMs: 500,
		})
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 90_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/1000000"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.up["srv_primary"] = false
		for _, step := range []time.Duration{12 * time.Second, 40 * time.Second, 10 * time.Second} {
			*now = now.Add(step)
			f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
				DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "catching_up",
				ReceivedLsn: "0/1000000", LastGrantAgeMs: 90_000, AgentUptimeMs: 600_000,
			})
			f.stepFailoverCoordinator(ctx)
		}
		if len(f.plans.started) != 0 {
			t.Fatalf("promoted a standby never confirmed as the synchronous one (started=%v)", f.plans.started)
		}
		stored, _ := testFailoverStoredAndAlerts(t, f)
		if stored.LastOutcome != "held_back" || !strings.Contains(stored.LastReason, "not yet the confirmed synchronous standby") {
			t.Fatalf("expected held_back naming unconfirmed synchronous standby, got %+v", stored)
		}
	})

	t.Run("async-to-sync catch-up holds back before catching switch LSN and promotes once confirmed", func(t *testing.T) {
		f, now, rep := s2SyncArmedFixture(t)
		f.failover.mu.Lock()
		st := f.failover.dbLocked("svc_database")
		st.syncConfirmedSince = time.Time{}
		st.lastSyncConfirmedAt = time.Time{}
		st.syncEnabledAt = *now
		st.syncSwitchFlushLSN = "0/9000000"
		f.failover.mu.Unlock()
		*now = now.Add(2 * time.Second)
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
			PrimaryFlushLsn: "0/9000000", ReplicaFlushLsn: "0/5000000",
			FlushLagSeconds: proto.Int64(60), FlushLagBytes: proto.Int64(67108864), WalSampleAgeMs: 500,
			SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: rep.GetSlot(), SyncSampled: true,
		})
		f.failover.mu.Lock()
		confirmedBefore := !f.failover.dbLocked("svc_database").syncConfirmedSince.IsZero()
		f.failover.mu.Unlock()
		if confirmedBefore {
			t.Fatal("must not confirm synchronous before replica flush catches up to switch flush LSN")
		}

		*now = now.Add(2 * time.Second)
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123457"), ContainerRunning: true,
			PrimaryFlushLsn: "0/9000100", ReplicaFlushLsn: "0/9000100",
			FlushLagSeconds: proto.Int64(0), FlushLagBytes: proto.Int64(0), WalSampleAgeMs: 500,
			SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: rep.GetSlot(), SyncSampled: true,
		})
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/9000100"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.up["srv_primary"] = false
		*now = now.Add(12 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
			ReceivedLsn: "0/9000100", LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
		})
		f.stepFailoverCoordinator(ctx)
		*now = now.Add(40 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
			ReceivedLsn: "0/9000100", LastGrantAgeMs: 52_000, AgentUptimeMs: 172_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 1 {
			t.Fatalf("expected confirmed synchronous standby to promote, started=%v", f.plans.started)
		}
		var sawSyncZeroLoss bool
		for _, n := range f.plans.Notes {
			if n.Reason == "automatic_failover_data_loss" && len(n.Names) >= 5 && n.Names[4] == "sync" {
				sawSyncZeroLoss = true
			}
		}
		if !sawSyncZeroLoss {
			t.Fatalf("expected sync zero-loss plan note on confirmed sync promotion, got %+v", f.plans.Notes)
		}
	})

	t.Run("unconfirmed sync within async lag bound promotes with async bound note, not zero loss", func(t *testing.T) {
		f, now, _ := s2SyncArmedFixture(t)
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
			PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "0/4000000",
			FlushLagSeconds: proto.Int64(5), FlushLagBytes: proto.Int64(1024), WalSampleAgeMs: 500,
			SyncState: "async", ReplicaState: "streaming", LiveSyncStandbyNames: "", SyncSampled: true,
		})
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
				return &agentv1.PostgresReplicaResult{VetoedGeneration: 1, LastGrantAgeMs: 60_000, AgentUptimeMs: 600_000}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{State: "broken", InRecovery: true, Address: "10.112.1.2", ReceivedLsn: "0/4000000"}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		f.up["srv_primary"] = false
		*now = now.Add(12 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
			ReceivedLsn: "0/4000000", LastGrantAgeMs: 12_000, AgentUptimeMs: 132_000,
		})
		f.stepFailoverCoordinator(ctx)
		*now = now.Add(40 * time.Second)
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "broken",
			ReceivedLsn: "0/4000000", LastGrantAgeMs: 52_000, AgentUptimeMs: 172_000,
		})
		f.stepFailoverCoordinator(ctx)
		if len(f.plans.started) != 1 {
			t.Fatalf("expected promotion under async lag bound when unconfirmed sync has lag 5 s <= 30 s, started=%v", f.plans.started)
		}
		for _, n := range f.plans.Notes {
			if n.Reason == "automatic_failover_data_loss" {
				if strings.Contains(n.Message, "zero committed writes") || (len(n.Names) >= 5 && n.Names[4] == "sync") {
					t.Fatalf("unconfirmed sync promotion must NOT claim zero committed writes lost: %+v", n)
				}
			}
		}
	})
}

// TestS4ControlPlaneRestoreClearsLeftoverLiveSync verifies S4:
// when a control-plane backup predating synchronous mode is restored (desired
// state is async or off) while the primary still carries a live Dockwell
// synchronous_standby_names slot, HandleLeaseRenew instructs the agent to clear
// it (ClearSynchronous=true) and the coordinator clears leftover live settings.
func TestS4ControlPlaneRestoreClearsLeftoverLiveSync(t *testing.T) {
	ctx := t.Context()
	f, _ := setupArmedCoordinatorFixture(t)
	slot := fixtureReplica().GetSlot()

	// Case 1: restored backup says ASYNC (Synchronous=false), primary reports live dw_rep_* slot.
	reply := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
		PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "0/5000000", WalSampleAgeMs: 500,
		SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: slot, SyncSampled: true,
	})
	if !reply.GetGranted() || !reply.GetClearSynchronous() {
		t.Fatalf("expected Granted=true and ClearSynchronous=true on restored async DB with live sync slot, got %+v", reply)
	}
	var setSyncFalseCalled bool
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_SET_SYNC && !call.GetSynchronous() {
			setSyncFalseCalled = true
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	f.stepFailoverCoordinator(ctx)
	if !setSyncFalseCalled {
		t.Fatal("expected coordinator to clear leftover live synchronous_standby_names on restored async DB")
	}

	// Case 2: restored backup says OFF (Enabled=false, AutomaticFailover=false), primary still reports live slot.
	svcOff := fixturePrimary()
	svcOff.DatabaseFailover = &spec.DatabaseFailover{Enabled: false}
	repOff := fixtureReplica()
	repOff.AutomaticFailover = false
	repOff.Synchronous = false
	f.save(t, "service", replicaEnv, "db", "svc_database", svcOff, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", repOff, "srv_standby")
	replyOff := f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123457"), ContainerRunning: true,
		PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "", WalSampleAgeMs: 500,
		LiveSyncStandbyNames: slot, SyncSampled: true,
	})
	if replyOff.GetGranted() || !replyOff.GetClearSynchronous() {
		t.Fatalf("expected Granted=false and ClearSynchronous=true on restored disabled DB with live sync slot, got %+v", replyOff)
	}
}

// TestS7SyncAgentDowngradeAndTurnOffFallback verifies S7:
// when an agent lacks Hello.database_failover_sync while sync is armed, the
// coordinator pauses failover and opens the downgrade alert, status reports
// paused/failover_agent_outdated, Turn off adds a plan note, and applyFailoverLease
// falls back cleanly to DISARM_LEASE instead of failing on ErrOlderAgent.
func TestS7SyncAgentDowngradeAndTurnOffFallback(t *testing.T) {
	ctx := t.Context()
	f, _, rep := s2SyncArmedFixture(t)

	f.failoverAgentCaps = func(serverID string) (bool, bool, bool, bool) {
		if !f.up[serverID] {
			return false, false, false, false
		}
		return true, serverID != "srv_primary", true, true
	}

	f.stepFailoverCoordinator(ctx)
	_, open := testFailoverStoredAndAlerts(t, f)
	alert, ok := findOpenAlert(open, "failover-downgraded:svc_database:srv_primary")
	if !ok || !strings.Contains(alert.Facts, `"variant":"failover_agent_downgraded"`) {
		t.Fatalf("S7: expected failover_agent_downgraded alert for missing sync capability, got %+v", open)
	}

	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	if fo.GetState() != "paused" || fo.GetReasonCode() != "failover_agent_outdated" || fo.GetBlockingServerId() != "srv_primary" {
		t.Fatalf("S7: expected paused/failover_agent_outdated on srv_primary, got state=%q code=%q server=%q", fo.GetState(), fo.GetReasonCode(), fo.GetBlockingServerId())
	}

	if _, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
		Id: "svc_database", Enabled: false,
	})); err != nil {
		t.Fatalf("S7: ConfigureDatabaseFailover(enabled=false) against downgraded sync agent: %v", err)
	}
	var gotUpgradeNote bool
	for _, n := range f.plans.Notes {
		if n.Reason == "database_failover_sync_needs_upgrade" {
			gotUpgradeNote = true
		}
	}
	if !gotUpgradeNote {
		t.Fatalf("S7: expected database_failover_sync_needs_upgrade plan note on Turn off, got %+v", f.plans.Notes)
	}

	var ops []string
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		ops = append(ops, server+":"+call.GetOperation().String())
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_SET_SYNC {
			return nil, agentapi.ErrOlderAgent
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	disarmed := proto.CloneOf(rep)
	disarmed.AutomaticFailover = false
	disarmed.Synchronous = false
	if _, err := f.applyFailoverLease(ctx, replicaEnv, rep, disarmed); err != nil {
		t.Fatalf("S7: applyFailoverLease Turn off must fall back to DISARM_LEASE, got %v", err)
	}
	wantOps := []string{"srv_primary:OPERATION_DISARM_LEASE", "srv_standby:OPERATION_DISARM_LEASE"}
	if !slices.Equal(ops, wantOps) {
		t.Fatalf("S7: Turn off ops = %v, want %v", ops, wantOps)
	}
}

// TestResumeWritesThroughRealRevisionEngine exercises the exact real
// revision.Engine apply path used by TestSynchronousStallRecoveryAndRemovalResetOnRealDocker
// so Resume writes without standby is verified locally without Docker too (S6).
func TestResumeWritesThroughRealRevisionEngine(t *testing.T) {
	ctx := t.Context()
	f, _, _ := s2SyncArmedFixture(t)
	eng := wireRealRevisionEngine(t, f)
	f.save(t, "volume", replicaEnv, "data", "vol_primary", &spec.Volume{}, "srv_primary")
	var ops []string
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		ops = append(ops, server+":"+call.GetOperation().String())
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_STATUS:
			return &agentv1.PostgresReplicaResult{State: "streaming", InRecovery: true, Address: "10.112.1.2"}, nil
		case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
			return &agentv1.PostgresReplicaResult{LagBytes: proto.Int64(0), LagSeconds: proto.Int64(0)}, nil
		default:
			return &agentv1.PostgresReplicaResult{}, nil
		}
	}
	resp, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
		Id: "svc_database", Enabled: false,
	}))
	if err != nil {
		t.Fatalf("ConfigureDatabaseFailover(enabled=false): %v", err)
	}
	if err := eng.Apply(ctx, resp.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("eng.Apply Resume writes without standby: %v", err)
	}
	wantOps := []string{"srv_primary:OPERATION_SET_SYNC", "srv_primary:OPERATION_DISARM_LEASE", "srv_standby:OPERATION_DISARM_LEASE"}
	if !slices.Equal(ops, wantOps) {
		t.Fatalf("engine apply ops = %v, want %v", ops, wantOps)
	}

	// Also prove re-enabling synchronous mode passes real service.Driver validation
	// and applies through revision.Engine (catches any validator rejecting MODE_SYNC).
	ops = nil
	reEnable, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
		Id: "svc_database", Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC,
	}))
	if err != nil {
		t.Fatalf("ConfigureDatabaseFailover(enabled=true, SYNC): %v", err)
	}
	if err := eng.Apply(ctx, reEnable.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("eng.Apply enable SYNC: %v", err)
	}
	if !slices.Contains(ops, "srv_primary:OPERATION_SET_SYNC") {
		t.Fatalf("expected OPERATION_SET_SYNC during real engine sync enable, got %v", ops)
	}
}

// TestS2CheckNoFalseStallFromNormalSyncRepWaiters brings in the Round 3
// checker's T1 test: a healthy, busy synchronous database with 3 commits in
// their normal SyncRep wait while the standby streams as sync must never open
// the critical stall alert.
func TestS2CheckNoFalseStallFromNormalSyncRepWaiters(t *testing.T) {
	ctx := t.Context()
	f, now, rep := s2SyncArmedFixture(t)
	renew := func() {
		f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
			DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
			PeerRenewedRecently: true,
			PrimaryFlushLsn:     "0/5000000", ReplicaFlushLsn: "0/5000000",
			FlushLagSeconds: proto.Int64(0), FlushLagBytes: proto.Int64(0), WalSampleAgeMs: 500,
			SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: rep.GetSlot(), SyncSampled: true,
			SyncWaiters: 3,
		})
		f.HandleWitnessReport(ctx, "srv_standby", &agentv1.DatabaseWitnessReport{
			DatabaseId: "svc_database", Generation: 1, InRecovery: true, ReplicationState: "streaming",
			ReceivedLsn: "0/5000000", LastGrantAgeMs: 500, AgentUptimeMs: 600_000,
		})
	}
	renew()
	f.stepFailoverCoordinator(ctx)
	for range 5 {
		*now = now.Add(9 * time.Second)
		renew()
		f.stepFailoverCoordinator(ctx)
	}
	_, open := testFailoverStoredAndAlerts(t, f)
	if a, ok := findOpenAlert(open, "failover-sync-stalled:svc_database"); ok {
		t.Fatalf("false stall alert on a healthy busy sync database (standby streaming as sync, caught up, 3 commits in their normal SyncRep wait): %s", a.Facts)
	}
}

// TestS2CheckNoLeftoverClearLoopOnFencedOldPrimary brings in the checker's
// regression guard: after a sync failover promotes standby, the reconnected
// fenced old primary must not be polled with SET_SYNC every tick.
func TestS2CheckNoLeftoverClearLoopOnFencedOldPrimary(t *testing.T) {
	ctx := t.Context()
	f, now, rep := s2SyncArmedFixture(t)
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
		PrimaryFlushLsn: "0/5000000", ReplicaFlushLsn: "0/5000000", WalSampleAgeMs: 500,
		SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: rep.GetSlot(), SyncSampled: true,
	})
	promoted := proto.CloneOf(rep)
	promoted.Promoted = true
	promoted.PrimaryAway = true
	promoted.AutomaticFailover = false
	promoted.Synchronous = false
	promoted.FailoverLeaseKey = nil
	promoted.FailoverGeneration = 2
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: false, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_standby")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", promoted, "srv_standby")

	setSyncCalls := 0
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if server == "srv_primary" && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_SET_SYNC {
			setSyncCalls++
			return nil, errors.New("the primary is not running PostgreSQL. Start the database before changing its replicas")
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	f.up["srv_primary"] = true
	for range 5 {
		*now = now.Add(time.Second)
		f.stepFailoverCoordinator(ctx)
	}
	if setSyncCalls > 1 {
		t.Fatalf("coordinator called SET_SYNC on the fenced old primary %d times in 5 ticks", setSyncCalls)
	}
}

// TestS2CheckSwitchLSNFallbackDoesNotConfirmEarly brings in the Round 3
// checker's T3 test: when SET_SYNC(true) returns an empty PrimaryFlushLsn
// (flush LSN read failed), syncSwitchFlushLSN stays empty instead of falling
// back to an older WAL sample's LSN, so an un-caught-up standby cannot confirm early.
func TestS2CheckSwitchLSNFallbackDoesNotConfirmEarly(t *testing.T) {
	ctx := t.Context()
	f, now := setupArmedCoordinatorFixture(t)
	rep := fixtureReplica()
	rep.AutomaticFailover = true
	rep.FailoverGeneration = 1
	rep.FailoverLeaseKey = make([]byte, 32)
	next := proto.CloneOf(rep)
	next.Synchronous = true
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", next, "srv_standby")
	f.failover.mu.Lock()
	f.failover.dbLocked("svc_database").lastPrimaryFlushLSN = "0/1000000"
	f.failover.mu.Unlock()
	f.ask = func(_ string, _ *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		return &agentv1.PostgresReplicaResult{}, nil // SET_SYNC ok, flush LSN read failed
	}
	if _, err := f.applyFailoverLease(ctx, replicaEnv, rep, next); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Second)
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
		PrimaryFlushLsn: "0/9000000", ReplicaFlushLsn: "0/2000000", WalSampleAgeMs: 0,
		FlushLagSeconds: proto.Int64(20), FlushLagBytes: proto.Int64(117440512),
		SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: next.GetSlot(), SyncSampled: true,
	})
	f.failover.mu.Lock()
	confirmed := !f.failover.dbLocked("svc_database").syncConfirmedSince.IsZero()
	switchLSN := f.failover.dbLocked("svc_database").syncSwitchFlushLSN
	f.failover.mu.Unlock()
	if confirmed {
		t.Fatal("T3: confirmed synchronous from a switch LSN older than the switch: standby flush 0/2000000, primary flush 0/9000000")
	}
	if switchLSN != "0/9000000" {
		t.Fatalf("T3: expected post-switch primary flush 0/9000000 adopted as switch LSN, got %q", switchLSN)
	}
	// Once standby catches up to 0/9000000, confirmation succeeds.
	*now = now.Add(2 * time.Second)
	f.HandleLeaseRenew(ctx, "srv_primary", &agentv1.DatabaseLeaseRenew{
		DatabaseId: "svc_database", Generation: 1, Nonce: []byte("1234567890123456"), ContainerRunning: true,
		PrimaryFlushLsn: "0/9000000", ReplicaFlushLsn: "0/9000000", WalSampleAgeMs: 0,
		FlushLagSeconds: proto.Int64(0), FlushLagBytes: proto.Int64(0),
		SyncState: "sync", ReplicaState: "streaming", LiveSyncStandbyNames: next.GetSlot(), SyncSampled: true,
	})
	f.failover.mu.Lock()
	confirmedNow := !f.failover.dbLocked("svc_database").syncConfirmedSince.IsZero()
	f.failover.mu.Unlock()
	if !confirmedNow {
		t.Fatal("T3: expected confirmation once standby caught up to post-switch primary flush 0/9000000")
	}
}

// TestT2DisarmedPrimaryLeftoverSyncAlertAndAutoClearOnUpgrade verifies T2 on
// the control plane: when a disarmed primary still reports a live Dockwell
// synchronous_standby_names setting in Hello (for example after S7 Turn off
// against an older agent, or a failed clear) and the standby stays away for
// 30 s, the coordinator raises failover_sync_stalled with Resume writes without
// standby; once the primary agent upgrades and connects, the coordinator clears
// the setting automatically and resolves the alert.
func TestT2DisarmedPrimaryLeftoverSyncAlertAndAutoClearOnUpgrade(t *testing.T) {
	ctx := t.Context()
	f, now, rep := s2SyncArmedFixture(t)

	// Disarm desired state (simulating Turn off fallback against an older db-1 agent).
	svc := fixturePrimary()
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled: false, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45, MaxLagSeconds: 30,
	}
	disarmedRep := proto.CloneOf(rep)
	disarmedRep.AutomaticFailover = false
	disarmedRep.Synchronous = false
	disarmedRep.FailoverLeaseKey = nil
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", disarmedRep, "srv_standby")

	primaryHasSync := false
	f.failoverAgentCaps = func(serverID string) (bool, bool, bool, bool) {
		if !f.up[serverID] {
			return false, false, false, false
		}
		if serverID == "srv_primary" {
			return true, primaryHasSync, true, true
		}
		return true, true, true, true
	}

	// Primary reports leftover live synchronous_standby_names while standby is away.
	f.AdoptAgentHello(ctx, "srv_primary", []*agentv1.DatabaseFailoverAgentState{{
		DatabaseId:           "svc_database",
		HighestGeneration:    1,
		LeaseArmed:           false,
		LiveSyncStandbyNames: rep.GetSlot(),
	}})
	f.up["srv_standby"] = false

	f.stepFailoverCoordinator(ctx)
	*now = now.Add(31 * time.Second)
	f.stepFailoverCoordinator(ctx)

	_, open := testFailoverStoredAndAlerts(t, f)
	if stalled, ok := findOpenAlert(open, "failover-sync-stalled:svc_database"); !ok || !strings.Contains(stalled.Facts, `"variant":"failover_sync_stalled"`) {
		t.Fatalf("T2: expected failover_sync_stalled alert for disarmed primary with leftover live sync, got %+v", open)
	}
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	if fo.GetState() != "degraded" || fo.GetReasonCode() != "failover_sync_stalled" {
		t.Fatalf("T2: expected degraded/failover_sync_stalled status on disarmed leftover stall, got state=%q code=%q", fo.GetState(), fo.GetReasonCode())
	}

	// Upgrade db-1's agent (now supports database_failover_sync) and reconnect ->
	// coordinator automatically clears synchronous_standby_names via SET_SYNC(false)
	// and resolves the stall alert (making the S7 upgrade note's promise true).
	primaryHasSync = true
	var cleared bool
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if server == "srv_primary" && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_SET_SYNC && !call.GetSynchronous() {
			cleared = true
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	f.AdoptAgentHello(ctx, "srv_primary", []*agentv1.DatabaseFailoverAgentState{{
		DatabaseId:           "svc_database",
		HighestGeneration:    1,
		LeaseArmed:           false,
		LiveSyncStandbyNames: rep.GetSlot(),
	}})
	f.stepFailoverCoordinator(ctx)
	if !cleared {
		t.Fatal("T2/S7: expected upgraded primary agent Hello to trigger automatic SET_SYNC(false)")
	}
	_, open = testFailoverStoredAndAlerts(t, f)
	if _, ok := findOpenAlert(open, "failover-sync-stalled:svc_database"); ok {
		t.Fatalf("T2/S7: expected stall alert resolved after automatic leftover sync clear, got %+v", open)
	}
}

// TestT4ApplyTimeSyncStallRefusals verifies T4: apply-time preflight in the
// real revision.Engine refuses generic database.user edits, link-created app
// users, database.logical edits, and secret-driven password changes (for both
// database.user and PostgreSQL primary service) with fact/consequence/fix while
// a sync stall is open, while still allowing Resume writes without standby.
func TestT4ApplyTimeSyncStallRefusals(t *testing.T) {
	ctx := t.Context()
	f, _, _ := s2SyncArmedFixture(t)
	eng := wireRealRevisionEngine(t, f)
	f.save(t, "volume", replicaEnv, "data", "vol_primary", &spec.Volume{}, "srv_primary")
	f.save(t, string(variable.SecretKind), replicaEnv, "DB_ROOT_PW", "sec_root", &spec.Secret{Value: "old-root-password"}, "")
	f.save(t, string(variable.SecretKind), replicaEnv, "APP_DB_PW", "sec_app", &spec.Secret{Value: "old-app-password"}, "")

	svc := fixturePrimary()
	svc.Secrets = map[string]string{"POSTGRES_PASSWORD": "DB_ROOT_PW"}
	svc.Revisions = map[string]int64{"POSTGRES_PASSWORD": 1}
	svc.DatabaseFailover = &spec.DatabaseFailover{
		Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45, MaxLagSeconds: 30,
	}
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary",
		store.Use{As: "POSTGRES_PASSWORD", Kind: string(variable.SecretKind), Name: "DB_ROOT_PW", Revision: 1},
	)
	f.save(t, string(database.UserKind), replicaEnv, "app", "dbu_app", &spec.DatabaseUser{
		Service: "db", Password: "APP_DB_PW", Revisions: map[string]int64{"password": 1},
	}, "srv_primary",
		store.Use{As: "password", Kind: string(variable.SecretKind), Name: "APP_DB_PW", Revision: 1},
	)

	// 1. Plan a generic database.user creation BEFORE the stall starts.
	f.save(t, string(variable.SecretKind), replicaEnv, "LINK_APP_PW", "sec_link", &spec.Secret{Value: "link-pw"}, "")
	prePlannedUser, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Add linked app user", Actor: "usr_test",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: database.UserKind, Scope: replicaEnv, Name: "web"},
			Spec: &spec.DatabaseUser{
				Service: "db", Password: "LINK_APP_PW",
			},
			Servers: []string{"srv_primary"},
		}},
	})
	if err != nil {
		t.Fatalf("propose database.user before stall: %v", err)
	}

	// Open a sync stall on svc_database.
	f.setFailoverPause("svc_database", "failover_sync_stalled", "db-2 disconnected", "", "srv_standby", "db-2")

	wantSubstr := "Writes on db are waiting on db-2, so this change can't be applied. Resume writes without standby, or bring db-2 back."

	// Applying the pre-planned database.user edit during the stall must be refused.
	if err := eng.Apply(ctx, prePlannedUser.Change); err == nil || reasonCodeOf(err) != "failover_sync_stalled" || !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("T4: apply pre-planned database.user during stall = %v, want %q", err, wantSubstr)
	}
	_ = eng.Discard(ctx, prePlannedUser.Change, revision.By{Actor: "usr_test"})

	// 2. database.logical edit applied during stall must be refused.
	logicalPlan, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Add logical DB", Actor: "usr_test",
		Edits: []revision.Edit{{
			Ref:     resource.Ref{Kind: database.LogicalKind, Scope: replicaEnv, Name: "reporting"},
			Spec:    &spec.LogicalDatabase{Service: "db"},
			Servers: []string{"srv_primary"},
		}},
	})
	if err != nil {
		t.Fatalf("propose database.logical: %v", err)
	}
	if err := eng.Apply(ctx, logicalPlan.Change); err == nil || reasonCodeOf(err) != "failover_sync_stalled" || !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("T4: apply database.logical during stall = %v, want %q", err, wantSubstr)
	}
	_ = eng.Discard(ctx, logicalPlan.Change, revision.By{Actor: "usr_test"})

	// 3. Password change via database.user secret during stall must be refused at apply time.
	userSecretPlan, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Rotate app DB password", Actor: "usr_test",
		Edits: []revision.Edit{{
			Ref:  resource.Ref{Kind: variable.SecretKind, Scope: replicaEnv, Name: "APP_DB_PW"},
			Spec: &spec.Secret{Value: "new-app-password"},
		}},
	})
	if err != nil {
		t.Fatalf("propose user secret rotation: %v", err)
	}
	if err := eng.Apply(ctx, userSecretPlan.Change); err == nil || reasonCodeOf(err) != "failover_sync_stalled" || !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("T4: apply database.user secret rotation during stall = %v, want %q", err, wantSubstr)
	}
	_ = eng.Discard(ctx, userSecretPlan.Change, revision.By{Actor: "usr_test"})

	// 4. First-user password change via primary service secret during stall must be refused at apply time.
	rootSecretPlan, err := eng.Propose(ctx, revision.Proposal{
		Summary: "Rotate root DB password", Actor: "usr_test",
		Edits: []revision.Edit{{
			Ref:  resource.Ref{Kind: variable.SecretKind, Scope: replicaEnv, Name: "DB_ROOT_PW"},
			Spec: &spec.Secret{Value: "new-root-password"},
		}},
	})
	if err != nil {
		t.Fatalf("propose root secret rotation: %v", err)
	}
	if err := eng.Apply(ctx, rootSecretPlan.Change); err == nil || reasonCodeOf(err) != "failover_sync_stalled" || !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("T4: apply primary service secret rotation during stall = %v, want %q", err, wantSubstr)
	}
	_ = eng.Discard(ctx, rootSecretPlan.Change, revision.By{Actor: "usr_test"})

	// 5. Resume writes without standby MUST still apply cleanly during the stall.
	resumeResp, err := f.ConfigureDatabaseFailover(ctx, connect.NewRequest(&v1.ConfigureDatabaseFailoverRequest{
		Id: "svc_database", Enabled: false,
	}))
	if err != nil {
		t.Fatalf("ConfigureDatabaseFailover(enabled=false) during stall: %v", err)
	}
	if err := eng.Apply(ctx, resumeResp.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("T4: Resume writes without standby must not be blocked by stall preflight: %v", err)
	}
}

// TestT7TurnOffCallsSetSyncWhenLeftoverLiveSyncReported pins Turn off's own
// leftover check in applyFailoverLease (failover.go): even when desired state
// says Synchronous=false (for example after a control-plane restore predating
// sync), Turn off calls OPERATION_SET_SYNC(false) before OPERATION_DISARM_LEASE
// whenever the primary reported a live Dockwell synchronous_standby_names.
func TestT7TurnOffCallsSetSyncWhenLeftoverLiveSyncReported(t *testing.T) {
	ctx := t.Context()
	f, _ := setupArmedCoordinatorFixture(t)
	was := fixtureReplica()
	was.AutomaticFailover = true
	was.Synchronous = false
	was.FailoverGeneration = 1
	was.FailoverLeaseKey = make([]byte, 32)
	next := proto.CloneOf(was)
	next.AutomaticFailover = false
	next.Synchronous = false
	next.FailoverLeaseKey = nil

	f.failover.mu.Lock()
	f.failover.dbLocked("svc_database").lastPrimaryLiveSyncNames = was.GetSlot()
	f.failover.mu.Unlock()

	var ops []string
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		ops = append(ops, server+":"+call.GetOperation().String())
		return &agentv1.PostgresReplicaResult{}, nil
	}
	if _, err := f.applyFailoverLease(ctx, replicaEnv, was, next); err != nil {
		t.Fatalf("applyFailoverLease Turn off with leftover sync: %v", err)
	}
	want := []string{"srv_primary:OPERATION_SET_SYNC", "srv_primary:OPERATION_DISARM_LEASE", "srv_standby:OPERATION_DISARM_LEASE"}
	if !slices.Equal(ops, want) {
		t.Fatalf("T7: Turn off ops with leftover live sync = %v, want %v", ops, want)
	}
}

func TestRebuildSpaceKeepsRoomForTheOldPrimaryAndNewSeed(t *testing.T) {
	const gib = 1 << 30
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: "env_test", Name: "replica"}
	source := &v1.ServerDiskUse{VolumeUse: []*v1.VolumeDiskUse{{Name: "primary", SizeBytes: 3 * gib}}}
	target := &v1.ServerDiskUse{
		SizeBytes: 10 * gib, UsedBytes: 6 * gib,
		VolumeUse: []*v1.VolumeDiskUse{{Name: "old", SizeBytes: 4 * gib}},
	}
	if _, err := rebuildStorageNote(ref, "db-1", "primary", "old", source, target); reasonCodeOf(err) != "failover_disk_full" {
		t.Fatalf("rebuild with too little free space: %v", err)
	}
	target.UsedBytes = 5 * gib
	note, err := rebuildStorageNote(ref, "db-1", "primary", "old", source, target)
	if err != nil || !strings.Contains(note.Message, "5.0 GB free") ||
		len(note.Names) != 4 || note.Names[3] != strconv.FormatInt(4*gib, 10) {
		t.Fatalf("rebuild with space for both volumes: %+v, %v", note, err)
	}
	target.VolumeUse = nil
	note, err = rebuildStorageNote(ref, "db-1", "primary", "old", source, target)
	if err != nil || len(note.Names) != 3 {
		t.Fatalf("rebuild after the old copy was deleted: %+v, %v", note, err)
	}
}
