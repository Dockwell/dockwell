// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"errors"
	"log/slog"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestReplicaCallDecodesRelayDrainResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
		reason  string
	}{
		{name: "pending", pending: true},
		{name: "failed", reason: resource.ReasonReplicaApplierFailed},
		{name: "stalled", reason: resource.ReasonReplicaApplierStalled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewAgents(nil, slog.New(slog.DiscardHandler))
			var s *Session
			s = a.open("srv_1", "standby", &agentv1.Hello{PostgresReplicas: true}, func(msg *agentv1.ConnectResponse) error {
				if call := msg.GetCall(); call != nil {
					s.deliver(&agentv1.CallResult{Id: call.GetId(), Result: &agentv1.CallResult_PostgresReplica{
						PostgresReplica: &agentv1.PostgresReplicaResult{
							Error: "applying relay logs", RelayDrainPending: tc.pending, RelayDrainFailure: tc.reason,
						},
					}})
				}
				return nil
			})
			defer s.close()
			_, err := s.PostgresReplica(t.Context(), &agentv1.PostgresReplicaCall{Operation: agentv1.PostgresReplicaCall_OPERATION_PROMOTE})
			if err == nil || errors.Is(err, resource.ErrReplicaRelayDrainPending) != tc.pending || resource.ReasonOf(err) != tc.reason {
				t.Fatalf("unexpected relay outcome: %v, reason %q", err, resource.ReasonOf(err))
			}
		})
	}
}
