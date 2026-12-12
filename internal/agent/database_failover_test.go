// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

func TestFailoverSenderAdaptsToOlderControlPlanes(t *testing.T) {
	renew := &agentv1.DatabaseLeaseRenew{
		DatabaseId: "db", Generation: 2, PrimaryGtids: new("gtids"), EngineSampleAgeMs: 50,
		CachePendingBytes: new(int64(1)), CacheAckAgeSeconds: new(int64(2)), CacheBacklogBytes: 10,
		CacheReplId: "current", CachePrimaryOffset: new(int64(3)),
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
