// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"slices"
	"strings"
	"testing"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
)

// Serving a domain from every server takes the connected ones, and says of each
// other one why it doesn't serve: down, or waiting for its agent, as the server
// list says them, naming the domain, the server and its ID in that order, which
// the panel reads its words and its way to the server from (ADR 0120).
func TestConnectedServersAreIngressAndTheRestAreSaid(t *testing.T) {
	ref := resource.Ref{Kind: route.Kind, Scope: "env_01", Name: "www"}
	chosen, notes := connectedIngress("app.example.com", ref, []*dockwellv1.Server{
		{Id: "srv_1", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_CONNECTED},
		{Id: "srv_2", Name: "web-2", Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE},
		{Id: "srv_3", Name: "cache-1", Connection: dockwellv1.Connection_CONNECTION_PENDING},
		{Id: "srv_4", Name: "web-4", Connection: dockwellv1.Connection_CONNECTION_CONNECTED},
	})
	if !slices.Equal(chosen, []string{"srv_1", "srv_4"}) {
		t.Errorf("ingress is %v, want the connected servers", chosen)
	}
	if len(notes) != 2 {
		t.Fatalf("notes %v, want one for each server left out", notes)
	}
	for i, want := range []struct{ reason, server, id, says string }{
		{"fleet_ingress_away", "web-2", "srv_2", "web-2 is down, so it isn't ingress for app.example.com"},
		{"fleet_ingress_waiting", "cache-1", "srv_3", "cache-1 is waiting for its agent, so it isn't ingress for app.example.com"},
	} {
		n := notes[i]
		if n.Reason != want.reason || !slices.Equal(n.Names, []string{"app.example.com", want.server, want.id}) || n.Ref != ref {
			t.Errorf("note %d is %+v, want %s naming the domain, %s and %s", i, n, want.reason, want.server, want.id)
		}
		if !strings.HasPrefix(n.Message, want.says) {
			t.Errorf("note %d says %q, want it to start %q", i, n.Message, want.says)
		}
	}
}
