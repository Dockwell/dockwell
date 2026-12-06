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

func TestSameNamedAppsInDifferentProjectsGetDifferentTestAddresses(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	f.addServerWith(t, func() []resource.Type {
		return []resource.Type{&route.Driver{Ingress: &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}}}
	})
	c := changeClient(b, b.origin)
	domains := dockwellv1connect.NewDomainServiceClient(b, b.origin)
	services := dockwellv1connect.NewServiceServiceClient(b, b.origin)
	servers := dockwellv1connect.NewServerServiceClient(b, b.origin)
	serverID := f.lastDocker.id.ServerID
	if _, err := servers.SetServerPublicAddress(t.Context(), connect.NewRequest(&dockwellv1.SetServerPublicAddressRequest{
		Id: serverID, Address: "203.0.113.10",
	})); err != nil {
		t.Fatal(err)
	}
	want := make(map[string]bool)
	for _, project := range []string{"shop", "blog"} {
		apply(t, c, propose(t, c, "Create the project", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "project", Name: project},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
		}))
		deploy := runImage("ghcr.io/acme/shop:1.4")
		deploy.Project = project
		deploy.Servers = []string{serverID}
		if done := apply(t, c, propose(t, c, "Deploy web", deploy)); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("deploy web in %s: %v", project, done)
		}
		listed, err := services.ListServices(t.Context(), connect.NewRequest(&dockwellv1.ListServicesRequest{Project: project}))
		if err != nil || len(listed.Msg.GetServices()) != 1 {
			t.Fatalf("services in project %s = %v, %v", project, listed, err)
		}
		id := listed.Msg.GetServices()[0].GetId()
		preview, err := domains.PreviewTestAddress(t.Context(), connect.NewRequest(&dockwellv1.PreviewTestAddressRequest{
			Id: id, ServerId: serverID,
		}))
		if err != nil {
			t.Fatal(err)
		}
		hostname := preview.Msg.GetAddress()
		if !strings.HasPrefix(hostname, "web-") || !strings.HasSuffix(hostname, ".203-0-113-10.sslip.io") || want[hostname] {
			t.Fatalf("unexpected or repeated test address for project %s: %s", project, hostname)
		}
		want[hostname] = true
		f.names.set(hostname, "203.0.113.10")
		ask := &dockwellv1.PlanTestAddressRequest{
			Id: id, ServerId: serverID, Port: 80, Unwatched: true, ExpectedAddress: "old.203-0-113-10.sslip.io",
		}
		if _, err := domains.PlanTestAddress(t.Context(), connect.NewRequest(ask)); reasonOf(err) != "test_address_changed" {
			t.Fatalf("a changed preview address was accepted: %v", err)
		}
		ask.ExpectedAddress = hostname
		planned, err := domains.PlanTestAddress(t.Context(), connect.NewRequest(ask))
		if err != nil {
			t.Fatal(err)
		}
		if done := apply(t, c, planned.Msg.GetChange()); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("apply the test address for %s: %v", project, done)
		}
	}

	listed, err := domains.ListDomains(t.Context(), connect.NewRequest(&dockwellv1.ListDomainsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, domain := range listed.Msg.GetDomains() {
		delete(want, strings.TrimPrefix(domain.GetUrl(), "https://"))
	}
	if len(want) != 0 {
		t.Fatalf("the applied routes are missing test addresses: %v", want)
	}
}
