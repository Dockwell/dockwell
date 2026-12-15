// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"encoding/json"
	"testing"

	"github.com/dockwell/dockwell/internal/ingress"
)

func TestPreviewRouteHeadersRoundTripWithoutDrift(t *testing.T) {
	r := ingress.Route{
		ID:        "dockwell.env_prv1.web",
		Domain:    "branch-login.preview.example.com",
		Upstreams: []string{"172.30.0.2:8080"},
		Preview:   true,
	}
	b, err := json.Marshal(routeJSON(r))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := readRoute(b)
	if !ok {
		t.Fatalf("preview route did not read back as Dockwell's: %s", b)
	}
	if got.Edited {
		t.Fatalf("preview route read back as hand-edited: %+v", got)
	}
	if !got.Preview {
		t.Fatalf("preview route read back with Preview=false: %+v", got)
	}

	normal := r
	normal.Preview = false
	nb, err := json.Marshal(routeJSON(normal))
	if err != nil {
		t.Fatal(err)
	}
	ngot, ok := readRoute(nb)
	if !ok || ngot.Edited || ngot.Preview {
		t.Fatalf("non-preview route read back as %+v (ok=%t), want Preview=false Edited=false", ngot, ok)
	}
}
