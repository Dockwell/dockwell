// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"fmt"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// What a route proven by DNS takes to its server: the first key of the server's own,
// or of a shared certificate, for an admin to confirm; nothing where the server has
// it; and a note, asking no one, where no key goes (ADR 0088).
func TestWhichKeyARouteTakes(t *testing.T) {
	e := &Engine{controlServer: "srv_control"}
	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "www"}
	fresh := func() *keyContext {
		return &keyContext{
			confirmed: map[string]map[string]bool{"srv_1": {"srv_1": true}},
			providers: map[string]*resourcev1.DnsProvider{"cloudflare": {Zones: []string{"example.com"}, Projects: []string{"prj_shop"}}},
			projects:  map[string]string{"env_1": "prj_shop", "env_2": "prj_blog"},
			own:       map[string]map[string]bool{},
			ownRead:   true,
			shared: []certificate.Shared{{ID: "crt_wild", Name: "wild", Spec: &resourcev1.DnsCertificate{
				Domains: []string{"*.shop.example.com", "shop.example.com"}, DnsProvider: "cloudflare", Projects: []string{"prj_shop"},
			}}},
		}
	}
	route := func(domain string) *resourcev1.Route { return &resourcev1.Route{Domain: domain, Proof: "dns"} }

	if a, n, err := e.keyFor(t.Context(), fresh(), route("app.example.com"), ref, "srv_1"); a != nil || n != nil || err != nil {
		t.Errorf("a server with its own key: %v, %v, %v", a, n, err)
	}
	a, n, _ := e.keyFor(t.Context(), fresh(), route("app.example.com"), ref, "srv_2")
	if n != nil || a == nil || a.Kind != resource.AccessCertificateKey || a.Address != "srv_2" || a.Path != "app.example.com" || a.Detail != "" {
		t.Errorf("a server's first key: %+v, %v", a, n)
	}
	a, n, _ = e.keyFor(t.Context(), fresh(), route("api.shop.example.com"), ref, "srv_1")
	if n != nil || a == nil || a.Address != "crt_wild" || a.Detail != "*.shop.example.com, shop.example.com" {
		t.Errorf("a shared certificate's first key to a server with its own: %+v, %v", a, n)
	}
	blog := resource.Ref{Kind: "route", Scope: "env_2", Name: "www"}
	if _, _, err := e.keyFor(t.Context(), fresh(), route("blog.example.com"), blog, "srv_2"); err == nil || !strings.Contains(err.Error(), "no DNS provider proves it") {
		t.Errorf("a name no provider proves for its project: %v", err)
	}

	k := fresh()
	k.own["srv_2"] = map[string]bool{}
	for i := range certificate.MaxNames {
		k.own["srv_2"][fmt.Sprintf("n%d.example.com", i)] = true
	}
	if a, n, _ := e.keyFor(t.Context(), k, route("n7.example.com"), ref, "srv_2"); a == nil || n != nil {
		t.Errorf("a name the server's certificate holds already: %+v, %+v", a, n)
	}
	if a, n, _ := e.keyFor(t.Context(), k, route("more.example.com"), ref, "srv_2"); a != nil || n == nil || n.Reason != "too_many_dns_names" {
		t.Errorf("a name past 100: %+v, %+v", a, n)
	}
}

// A route left automatic is proven by DNS where HTTP can't reach its server and a
// provider proves its name for its project, and by HTTP otherwise (ADR 0088).
func TestHowARouteLeftAutomaticIsProven(t *testing.T) {
	e := &Engine{}
	k := &keyContext{
		providers: map[string]*resourcev1.DnsProvider{"cloudflare": {Zones: []string{"example.com"}, Projects: []string{"prj_shop"}}},
		projects:  map[string]string{"env_1": "prj_shop", "env_2": "prj_blog"},
	}
	shop := resource.Ref{Kind: "route", Scope: "env_1", Name: "www"}
	blog := resource.Ref{Kind: "route", Scope: "env_2", Name: "www"}
	for _, c := range []struct {
		what   string
		ref    resource.Ref
		domain string
		check  *resource.DomainCheck
		want   string
	}{
		{"no record", shop, "app.example.com", &resource.DomainCheck{State: resource.DomainNoRecord}, "dns"},
		{"behind a tunnel", shop, "app.example.com", &resource.DomainCheck{State: resource.DomainElsewhere}, "dns"},
		{"private addresses alone", shop, "app.example.com", &resource.DomainCheck{State: resource.DomainCantTell}, "dns"},
		{"carrier-grade NAT", shop, "app.example.com", &resource.DomainCheck{State: resource.DomainHere, Carrier: true}, "dns"},
		{"pointing here", shop, "app.example.com", &resource.DomainCheck{State: resource.DomainHere}, "http"},
		{"DNS that didn't answer", shop, "app.example.com", &resource.DomainCheck{State: resource.DomainUnknown}, "http"},
		{"no check", shop, "app.example.com", nil, "http"},
		{"a zone no provider holds", shop, "app.example.org", &resource.DomainCheck{State: resource.DomainNoRecord}, "http"},
		{"a project no provider names", blog, "blog.example.com", &resource.DomainCheck{State: resource.DomainNoRecord}, "http"},
	} {
		proof, note := e.autoProof(t.Context(), k, &resourcev1.Route{Domain: c.domain}, c.ref, c.check)
		if proof != c.want || (note != nil) != (c.want == "dns") {
			t.Errorf("%s: %s, %v", c.what, proof, note)
		}
	}
	if _, note := e.autoProof(t.Context(), &keyContext{}, &resourcev1.Route{Domain: "app.example.com"}, shop, &resource.DomainCheck{State: resource.DomainNoRecord}); note != nil {
		t.Error("with no provider at all, it notes proof by DNS")
	}
}

// A shared certificate names nothing outside its provider's zones, counting a
// provider in the same change as it will be (ADR 0088).
func TestASharedCertificateStaysInItsProvidersZones(t *testing.T) {
	cert := func(names ...string) item {
		return item{ref: resource.Ref{Kind: certificate.Kind, Name: "wild"}, spec: &resourcev1.DnsCertificate{Domains: names, DnsProvider: "second"}}
	}
	provider := item{ref: resource.Ref{Kind: "dns_provider", Name: "second"}, spec: &resourcev1.DnsProvider{Zones: []string{"example.org"}}}
	e, _, _ := setup(t, store.SQLite)
	if err := e.checkCertificates(t.Context(), []item{provider, cert("*.example.org", "example.org")}); err != nil {
		t.Errorf("names in the provider's zone: %v", err)
	}
	if err := e.checkCertificates(t.Context(), []item{provider, cert("*.example.org", "app.example.net")}); err == nil {
		t.Error("a name outside the provider's zones was taken")
	}
}

// A fleet route's certificate is its domain's own, given to every server that
// serves it: the first key to each is an admin's to confirm, and a name no provider
// proves for its project refuses the plan (ADR 0120).
func TestAFleetRoutesKeyIsItsDomainsOwn(t *testing.T) {
	e := &Engine{controlServer: "srv_control"}
	ref := resource.Ref{Kind: "route", Scope: "env_1", Name: "www"}
	holder := certificate.FleetHolder("app.example.com")
	k := &keyContext{
		confirmed: map[string]map[string]bool{"srv_1": {holder: true}},
		providers: map[string]*resourcev1.DnsProvider{"cloudflare": {Zones: []string{"example.com"}, Projects: []string{"prj_shop"}}},
		projects:  map[string]string{"env_1": "prj_shop", "env_2": "prj_blog"},
		own:       map[string]map[string]bool{}, ownRead: true,
	}
	fleet := &resourcev1.Route{Domain: "app.example.com", Fleet: &resourcev1.RouteFleet{}}
	if a, n, err := e.keyFor(t.Context(), k, fleet, ref, "srv_1"); a != nil || n != nil || err != nil {
		t.Errorf("a server that has the domain's key: %v, %v, %v", a, n, err)
	}
	a, n, err := e.keyFor(t.Context(), k, fleet, ref, "srv_2")
	if err != nil || n != nil || a == nil || a.Kind != resource.AccessCertificateKey || a.Address != holder || a.Path != "app.example.com" {
		t.Errorf("the domain's first key to another server: %+v, %v, %v", a, n, err)
	}
	if len(k.own["srv_2"]) != 0 {
		t.Errorf("a fleet route counted toward its server's own certificate: %v", k.own)
	}
	blog := resource.Ref{Kind: "route", Scope: "env_2", Name: "www"}
	if _, _, err := e.keyFor(t.Context(), k, &resourcev1.Route{Domain: "blog.example.com", Fleet: &resourcev1.RouteFleet{}}, blog, "srv_1"); err == nil || !strings.Contains(err.Error(), "served from every server") {
		t.Errorf("a fleet route no provider proves: %v", err)
	}
}

type challengeAgent struct {
	resource.Agent
	answers bool
}

func (a challengeAgent) AnswersChallenges() bool { return a.answers }

type challengeFleet map[string]bool

func (f challengeFleet) Agent(id string) (resource.Agent, bool) {
	answers, ok := f[id]
	return challengeAgent{answers: answers}, ok
}

func TestFleetProofMatrix(t *testing.T) {
	for _, tt := range []struct {
		name                           string
		provider, owner, wildcard, old bool
		refusal                        string
	}{
		{"provider", true, false, false, true, ""},
		{"owner", false, true, false, false, ""},
		{"unproven", false, false, false, false, "no DNS provider"},
		{"connected", true, true, false, false, "connected zone"},
		{"wildcard", false, true, true, false, "needs a connected DNS provider"},
		{"old agent", false, true, false, true, "Update the agent on web-2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := &Engine{agents: challengeFleet{"web-1": true, "web-2": !tt.old}}
			k := &keyContext{}
			if tt.provider {
				k.providers = map[string]*resourcev1.DnsProvider{"cf": {Zones: []string{"example.com"}, Projects: []string{"shop"}}}
			}
			domain := "app.example.com"
			if tt.wildcard {
				domain = "*.example.com"
			}
			r := &PublishRoute{Servers: []string{"web-1", "web-2"}, After: &resourcev1.Route{Domain: domain, Fleet: &resourcev1.RouteFleet{OwnerDns: tt.owner}}}
			err := e.checkFleetProof(t.Context(), k, r, "shop", nil)
			if tt.refusal == "" && err != nil || tt.refusal != "" && (err == nil || !strings.Contains(err.Error(), tt.refusal)) {
				t.Fatalf("want %q, got %v", tt.refusal, err)
			}
		})
	}
}

func TestOwnerDNSRefusesDeletedPublication(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		e, prod, _, _ := setupRoutes(t, backend, "srv_A")
		const domain = "published.example.com"
		ed := routeIn(prod, "old", domain, "/", "srv_A")
		original := propose(t, e, "Route", ed)
		apply(t, e, original)
		// Model a published revision followed by deletion, with no current
		// provider or receipt left to identify the name.
		ed.Spec.(*resourcev1.Route).Publish = &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, Provider: "gone"}
		raw, err := resource.Encode(ed.Spec)
		if err != nil {
			t.Fatal(err)
		}
		err = e.db.Revise(ctx, func(tx *store.RevisionTx) error {
			r, err := tx.GetResource(ctx, "route", prod, "old")
			if err != nil {
				return err
			}
			n := store.NewRevision{Kind: r.Kind, Scope: prod, Name: r.Name, ID: r.ID, Number: r.Revision + 1, At: e.now(), Change: original.Change}
			it := item{ref: ed.Ref, sealed: true, spec: ed.Spec, encoded: raw}
			n.Spec, err = e.stored(ctx, tx.Tx, &it, store.InRevision(r.ID, r.Kind, n.Number))
			if err != nil {
				return err
			}
			if _, err = tx.AddRevision(ctx, n); err != nil {
				return err
			}
			n.Spec = nil
			n.Number++
			_, err = tx.AddRevision(ctx, n)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.checkOwnerHistory(ctx, "other.example.com"); err != nil {
			t.Fatal(err)
		}
		if err := e.checkOwnerHistory(ctx, domain); err == nil || !strings.Contains(err.Error(), "was published") {
			t.Fatalf("reused a published name: %v", err)
		}
	})
}

func TestOwnerDNSRemovalEndsWait(t *testing.T) {
	rt := &resourcev1.Route{Fleet: &resourcev1.RouteFleet{OwnerDns: true, Leaving: []*resourcev1.RouteFleetLeaving{{ServerId: "leaving"}, {ServerId: "other"}}}}
	ed := removalEdit(item{current: rt, placed: []string{"leaving", "other", "live"}}, "leaving", AppsStop, "", false)
	left := ed.Spec.(*resourcev1.Route).GetFleet().GetLeaving()
	if len(left) != 1 || left[0].GetServerId() != "other" || len(rt.Fleet.Leaving) != 2 {
		t.Fatalf("removal changed the wrong departure: %v", ed.Spec)
	}
}

func TestOwnerDNSProofOnlyChecksAdditions(t *testing.T) {
	owner := &resourcev1.Route{Domain: "shop.example.com", Fleet: &resourcev1.RouteFleet{OwnerDns: true}}
	e := &Engine{agents: challengeFleet{"web-1": true, "old": false}}
	r := &PublishRoute{Before: owner, After: owner, PreviousServers: []string{"web-1"}, Servers: []string{"web-1", "web-3"}}
	if err := e.checkFleetProof(t.Context(), &keyContext{}, r, "shop", nil); err != nil {
		t.Fatalf("disconnected addition has no current capabilities: %v", err)
	}
	r.Servers = append(r.Servers, "old")
	if err := e.checkFleetProof(t.Context(), &keyContext{}, r, "shop", nil); err == nil || !strings.Contains(err.Error(), "Update the agent on old, then plan this again") {
		t.Fatalf("old addition: %v", err)
	}
	r.PreviousServers = r.Servers
	if err := e.checkFleetProof(t.Context(), &keyContext{}, r, "shop", nil); err != nil {
		t.Fatalf("retained server: %v", err)
	}
}

func TestOwnerDNSProofRespectsProviderProjects(t *testing.T) {
	e := &Engine{agents: challengeFleet{"web-1": true}}
	r := &PublishRoute{After: &resourcev1.Route{Domain: "shop.example.com", Fleet: &resourcev1.RouteFleet{OwnerDns: true}}, Servers: []string{"web-1"}}
	k := &keyContext{providers: map[string]*resourcev1.DnsProvider{"cf": {Projects: []string{"marketing"}, Zones: []string{"example.com"}}}}
	if err := e.checkFleetProof(t.Context(), k, r, "shop", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.checkFleetProof(t.Context(), k, r, "marketing", nil); err == nil {
		t.Fatal("ignored this project's provider")
	}
}

func TestOwnerDNSOfflineAdditionChecksLastHello(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		now := time.Now()
		// Its ID isn't its name: what a person reads names it (ADR 0145's review).
		const id = "srv_3"
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.CreateServer(ctx, store.Server{ID: id, Name: "web-3", CreatedAt: now, CertSerial: "3", CertNotAfter: now.Add(time.Hour)})
		}); err != nil {
			t.Fatal(err)
		}
		agents := challengeFleet{}
		e := &Engine{db: db, agents: agents}
		owner := &resourcev1.Route{Domain: "shop.example.com", Fleet: &resourcev1.RouteFleet{OwnerDns: true}}
		r := &PublishRoute{Before: owner, After: owner, Servers: []string{id}}
		check := func(allowed bool, words ...string) {
			t.Helper()
			said := "Update the agent on web-3, then plan this again"
			if len(words) > 0 {
				said = words[0]
			}
			err := e.checkFleetProof(ctx, &keyContext{}, r, "shop", nil)
			if (err == nil) != allowed || err != nil && !strings.Contains(err.Error(), said) {
				t.Fatalf("allowed %t, got %v", allowed, err)
			}
		}
		report := func(answers bool) {
			t.Helper()
			if err := db.Update(ctx, func(tx *store.Tx) error {
				return tx.SaveServerReport(ctx, id, store.ServerReport{Inventory: []byte{}, AnswersChallenges: answers}, now)
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Never reported: no evidence it answers, so not added (ADR 0145).
		check(false, "Dockwell can't tell whether web-3 answers certificate checks. Bring web-3 back, then plan this again")
		report(false)
		check(false)
		r.PreviousServers = r.Servers
		check(true) // Retaining an ingress is safe even with an old report.
		r.PreviousServers = nil
		agents[id] = true
		check(true) // A newer live Hello takes precedence.
		delete(agents, id)
		report(true)
		check(true)
		report(false)
		check(false)
	})
}
