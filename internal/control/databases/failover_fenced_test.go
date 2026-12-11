// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
)

// TestFencedPrimaryPromotesWithoutFailover: a database that never had
// automatic failover (generation 0) whose online primary is stopped and Layer 3
// fenced (for example a planned promotion fenced it and then its promote step
// failed). The status and Promote replica take the away path; the apply-time
// check must agree, or every Promote plan fails with "the old primary's
// connection changed".
func TestFencedPrimaryPromotesWithoutFailover(t *testing.T) {
	ctx := t.Context()
	f := setupFailoverFixture(t, false)
	svc := fixturePrimary()
	svc.DatabaseFailover = nil
	f.save(t, "service", replicaEnv, "db", "svc_database", svc, "srv_primary")
	rep := fixtureReplica()
	rep.AutomaticFailover = false
	rep.FailoverGeneration = 0
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", rep, "srv_standby")
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if server == "srv_primary" && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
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
	canPromote := len(listed.Msg.GetReplicas()) == 1 && listed.Msg.GetReplicas()[0].GetCanPromote()
	t.Logf("status: state=%q code=%q reason=%q canPromote=%v", fo.GetState(), fo.GetReasonCode(), fo.GetReason(), canPromote)
	if _, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{
		Id: "svc_database", Server: "srv_standby",
	})); err != nil {
		t.Fatalf("Promote refused at plan time: %v", err)
	}
	var promoted *spec.PostgresReplica
	for _, ed := range f.plans.Edits {
		if r, ok := ed.Spec.(*spec.PostgresReplica); ok {
			promoted = r
		}
	}
	if promoted == nil {
		t.Fatal("no replica edit in the plan")
	}
	t.Logf("plan: PrimaryAway=%v FailoverGeneration=%d", promoted.GetPrimaryAway(), promoted.GetFailoverGeneration())
	if err := f.checkPromotion(ctx, replicaEnv, promoted); err != nil {
		t.Fatalf("plan offered and planned with the away path, but the apply check refuses it: %v", err)
	}
}

// TestFencedPrimaryDoesNotHideAutomaticPromotion: the automatic change fenced
// db-1 when it came back (tryReturningPrimaryFence) and is still promoting
// db-2. The status should still say "promoting" with the change, not offer a
// second, manual Promote replica.
func TestFencedPrimaryDoesNotHideAutomaticPromotion(t *testing.T) {
	ctx := t.Context()
	f, _ := setupArmedCoordinatorFixture(t)
	f.failover.mu.Lock()
	st := f.failover.dbLocked("svc_database")
	st.promoting = true
	st.promotingGen = 1
	st.activeChangeID = "chg_auto"
	f.failover.mu.Unlock()
	inner := f.ask
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if server == "srv_primary" && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
			return &agentv1.PostgresReplicaResult{State: database.PrimaryFencedState}, nil
		}
		return inner(server, call)
	}
	listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "svc_database"}))
	if err != nil {
		t.Fatal(err)
	}
	fo := listed.Msg.GetFailover()
	canPromote := len(listed.Msg.GetReplicas()) == 1 && listed.Msg.GetReplicas()[0].GetCanPromote()
	t.Logf("status during automatic promotion: state=%q code=%q change=%q reason=%q canPromote=%v", fo.GetState(), fo.GetReasonCode(), fo.GetActiveChangeId(), fo.GetReason(), canPromote)
	if fo.GetState() != "promoting" {
		t.Fatalf("an automatic promotion in progress shows as %q (%s)", fo.GetState(), fo.GetReasonCode())
	}
	if fo.GetActiveChangeId() != "chg_auto" {
		t.Fatalf("the automatic promotion's change is hidden: active change %q", fo.GetActiveChangeId())
	}
}
