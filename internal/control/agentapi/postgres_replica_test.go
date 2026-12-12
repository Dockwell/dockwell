// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"errors"
	"log/slog"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestReplicaCallDecodesPendingRelayDrain(t *testing.T) {
	a := NewAgents(nil, slog.New(slog.DiscardHandler))
	var s *Session
	s = a.open("srv_1", "standby", &agentv1.Hello{PostgresReplicas: true}, func(msg *agentv1.ConnectResponse) error {
		if call := msg.GetCall(); call != nil {
			s.deliver(&agentv1.CallResult{Id: call.GetId(), Result: &agentv1.CallResult_PostgresReplica{
				PostgresReplica: &agentv1.PostgresReplicaResult{Error: "waiting for relay logs", RelayDrainPending: true},
			}})
		}
		return nil
	})
	defer s.close()
	_, err := s.PostgresReplica(t.Context(), &agentv1.PostgresReplicaCall{Operation: agentv1.PostgresReplicaCall_OPERATION_PROMOTE})
	if !errors.Is(err, resource.ErrReplicaRelayDrainPending) {
		t.Fatalf("got %v, want pending relay drain", err)
	}
}
