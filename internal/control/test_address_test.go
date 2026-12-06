// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"strings"
	"testing"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
)

func TestFreeTestAddressPlansAnIndependentHTTPSRoute(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	f.addServerWith(t, func() []resource.Type {
		return []resource.Type{&route.Driver{Ingress: &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}}}
	})
	stand := &bench{f: f, b: b, c: changeClient(b, b.origin), s: dockwellv1connect.NewServiceServiceClient(b, b.origin)}
	id := f.lastDocker.id.ServerID
	app := stand.done(t, propose(t, stand.c, "Run web", runImage("ghcr.io/acme/shop:1.4")))
	services, err := stand.s.ListServices(t.Context(), connect.NewRequest(&dockwellv1.ListServicesRequest{}))
	if err != nil || len(services.Msg.GetServices()) != 1 || app.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("app fixture = %v, %v", services, err)
	}
	domains := dockwellv1connect.NewDomainServiceClient(stand.b, stand.b.origin)
	ask := &dockwellv1.PlanTestAddressRequest{Id: services.Msg.GetServices()[0].GetId(), ServerId: id, Port: 80, Unwatched: true}
	if _, err := domains.PlanTestAddress(t.Context(), connect.NewRequest(ask)); reasonOf(err) != "public_address_unknown" {
		t.Fatalf("unknown public address = %v", err)
	}
	servers := dockwellv1connect.NewServerServiceClient(stand.b, stand.b.origin)
	if _, err := servers.SetServerPublicAddress(t.Context(), connect.NewRequest(&dockwellv1.SetServerPublicAddressRequest{
		Id: id, Address: "203.0.113.10",
	})); err != nil {
		t.Fatal(err)
	}
	const hostname = "web.203-0-113-10.sslip.io"
	stand.f.names.set(hostname, "203.0.113.10")
	res, err := domains.PlanTestAddress(t.Context(), connect.NewRequest(ask))
	if err != nil {
		t.Fatal(err)
	}
	plan := res.Msg.GetChange()
	if plan.GetState() != dockwellv1.ChangeState_CHANGE_STATE_PLANNED || !strings.Contains(plan.GetPlan().String(), hostname) {
		t.Fatalf("the test address didn't produce a reviewable plan: %v", plan)
	}
	stand.done(t, plan)
	listed, err := domains.ListDomains(t.Context(), connect.NewRequest(&dockwellv1.ListDomainsRequest{}))
	if err != nil || len(listed.Msg.GetDomains()) != 1 || listed.Msg.GetDomains()[0].GetUrl() != "https://"+hostname {
		t.Fatalf("an applied plan did not create the HTTPS domain: %v, %v", listed, err)
	}
	place := services.Msg.GetServices()[0].GetResource().GetScope()
	custom := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "route", Scope: place, Name: "real-domain"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: "shop.example.com", Service: "web", Port: 80, Unwatched: true,
		}}},
	}
	stand.done(t, propose(t, stand.c, "Add the custom domain", custom))
	listed, err = domains.ListDomains(t.Context(), connect.NewRequest(&dockwellv1.ListDomainsRequest{}))
	if err != nil || len(listed.Msg.GetDomains()) != 2 {
		t.Fatalf("a custom domain should coexist with the test address: %v, %v", listed, err)
	}
}
