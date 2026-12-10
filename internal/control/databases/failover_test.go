// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"strings"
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
			hasAsyncNote = true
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
