// SPDX-License-Identifier: AGPL-3.0-only

package route

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
)

type snapshotProxy struct {
	ingress.Proxy
	routes []ingress.Route
	reads  int
}

func (p *snapshotProxy) Routes(context.Context) ([]ingress.Route, error) {
	p.reads++
	return p.routes, nil
}

func TestOneIngressSnapshotObservesTwoHundredSignedInRoutes(t *testing.T) {
	proxy := &snapshotProxy{}
	local := resource.Local{Drivers: resource.NewRegistry(&Driver{Ingress: &ingress.Manager{Dir: t.TempDir(), Proxy: proxy}})}
	refs := make([]resource.Ref, 200)
	for i := range refs {
		refs[i] = resource.Ref{Kind: Kind, Scope: "env_a", Name: fmt.Sprintf("route-%d", i)}
		proxy.routes = append(proxy.routes, ingress.Route{
			ID: ingress.RouteID(refs[i]), Domain: fmt.Sprintf("site-%d.example.com", i), SignIn: "unix//run/dockwell/signin.sock",
		})
	}
	got, err := local.Observe(t.Context(), refs)
	if err != nil {
		t.Fatal(err)
	}
	if proxy.reads != 1 || len(got) != len(refs) {
		t.Fatalf("got %d observations from %d proxy reads", len(got), proxy.reads)
	}
	for i, observed := range got {
		route, _ := observed.(*resourcev1.Route)
		if route.GetDomain() != fmt.Sprintf("site-%d.example.com", i) ||
			!proto.Equal(route.GetAccess().GetSignIn(), &resourcev1.RouteSignIn{}) {
			t.Fatalf("route %s read as %+v", refs[i].Name, route)
		}
	}
}
