// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"encoding/json"
	"testing"

	"github.com/dockwell/dockwell/internal/ingress"
)

func TestRefreshChangesOnlyManagedVisitorChecks(t *testing.T) {
	const socket = "unix//run/dockwell/signin.sock"
	r := ingress.Route{
		ID: "dockwell.shop.private", Domain: "app.example.com", Path: "/a", Upstreams: []string{"192.0.2.14:80"},
		SignIn: socket, RateLimit: &ingress.RateLimit{RequestsPerMinute: 30, Dial: socket},
		Users: []ingress.User{{Name: "ci", Hash: "test hash"}},
	}
	marshal := func(r route) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	old := routeWithAgentRetries(r, false)
	current, changed := upgradeAgentChecks(marshal(old))
	if !changed || !sameJSON(current, marshal(routeJSON(r))) {
		t.Fatalf("upgrading visitor checks produced %s", current)
	}
	if _, changed := upgradeAgentChecks(current); changed {
		t.Fatal("updated Caddy's visitor checks again")
	}
	// An unrecognized transport is a hand edit even when the route still
	// contains an otherwise recognizable legacy visitor check.
	old.Handle[len(old.Handle)-1].Transport.ResponseHeaderTimeout = "5s"
	if _, changed := upgradeAgentChecks(marshal(old)); changed {
		t.Fatal("updated a route that was edited by hand")
	}
}
