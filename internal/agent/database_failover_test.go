// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestFailoverSenderAdaptsToOlderControlPlanes(t *testing.T) {
	renew := &agentv1.DatabaseLeaseRenew{
		DatabaseId: "db", Generation: 2, PrimaryGtids: new("gtids"), EngineSampleAgeMs: 50,
		CachePendingBytes: new(int64(1)), CacheAckAgeSeconds: new(int64(2)), CacheBacklogBytes: 10,
		CacheReplId: "current", CachePrimaryOffset: new(int64(3)), PrimaryStopPending: true,
	}
	witness := &agentv1.DatabaseWitnessReport{DatabaseId: "db", Generation: 2, ReceivedGtids: new("gtids"), CacheReplId: "current", StatusAgeMs: new(int64(10))}
	var got *agentv1.ConnectRequest
	send := databaseFailoverSender(func(req *agentv1.ConnectRequest) error {
		got = req
		return nil
	}, false)
	if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_DatabaseLeaseRenew{DatabaseLeaseRenew: proto.CloneOf(renew)}}); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got.GetDatabaseLeaseRenew(), &agentv1.DatabaseLeaseRenew{DatabaseId: "db", Generation: 2}) {
		t.Fatalf("the older control plane received new renewal fields: %v", got)
	}
	if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_DatabaseWitnessReport{DatabaseWitnessReport: proto.CloneOf(witness)}}); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got.GetDatabaseWitnessReport(), &agentv1.DatabaseWitnessReport{DatabaseId: "db", Generation: 2}) {
		t.Fatalf("the older control plane received new witness fields: %v", got)
	}
	result := &agentv1.PostgresReplicaResult{State: "broken", ReceivedGtids: new("gtids"), CacheReplId: "current", RelayDrainPending: true}
	if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Result{Result: &agentv1.CallResult{
		Result: &agentv1.CallResult_PostgresReplica{PostgresReplica: result},
	}}}); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got.GetResult().GetPostgresReplica(), &agentv1.PostgresReplicaResult{State: "broken"}) {
		t.Fatalf("the older control plane received new replica result fields: %v", got)
	}
}

type drainingReplica struct{}

func (drainingReplica) Call(context.Context, *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	return nil, resource.ErrReplicaRelayDrainPending
}

func TestReplicaCallSerializesPendingRelayDrain(t *testing.T) {
	c := &calls{cfg: Config{PostgresReplicas: drainingReplica{}}}
	res := c.run(t.Context(), &agentv1.Call{
		Call: &agentv1.Call_PostgresReplica{PostgresReplica: &agentv1.PostgresReplicaCall{
			Operation: agentv1.PostgresReplicaCall_OPERATION_PROMOTE,
		}},
	}).GetPostgresReplica()
	if res.GetError() == "" || !res.GetRelayDrainPending() {
		t.Fatalf("pending relay drain was lost in the replica result: %v", res)
	}
}
