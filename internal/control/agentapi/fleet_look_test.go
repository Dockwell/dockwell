// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"errors"
	"log/slog"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

// A look is asked again of each stream it would go to: a call that moves to
// the server's newer stream, whose agent doesn't look, isn't sent there, and
// says the agent is older (ADR 0147).
func TestALookIsNeverSentToAnAgentThatDoesntLook(t *testing.T) {
	a := NewAgents(resource.NewRegistry(), slog.New(slog.DiscardHandler))
	first := a.open("srv_1", "hz-1", &agentv1.Hello{LooksFleet: true}, func(*agentv1.ConnectResponse) error { return nil })
	defer first.close()
	first.drain()
	sent := false
	last := a.open("srv_1", "hz-1", &agentv1.Hello{}, func(msg *agentv1.ConnectResponse) error {
		if msg.GetCall().GetFleetLook() != nil {
			sent = true
		}
		return errors.New("this agent takes no look")
	})
	defer last.close()
	_, _, err := first.FleetLook(t.Context(), "app.example.com", "2001:db8::1", nil)
	if sent || !errors.Is(err, ErrOlderAgent) {
		t.Errorf("a look went to an agent that doesn't look: sent %v, %v", sent, err)
	}
}
