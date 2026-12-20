// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// A join's plan holds only a join's own steps (ADR 0145): its routes as they are,
// placed where they were and on the server joining, that server's own records held
// until it serves, and that server's key. Anything else refuses it, at plan and,
// worded as nothing changed, at commit.
func TestAJoinHoldsOnlyAJoinsOwnSteps(t *testing.T) {
	ref := resource.Ref{Kind: routeKind, Scope: "env_1", Name: "r-shop"}
	stand := func() ([]item, *Plan) {
		rt := &resourcev1.Route{Domain: "shop.example.com", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{}}
		items := []item{{ref: ref, spec: proto.CloneOf(rt), current: proto.CloneOf(rt), placed: []string{"srv_1", "srv_2"}, servers: []string{"srv_1", "srv_2", "srv_3"}}}
		create := resource.Step{Ref: ref, Decision: resource.Decision{Action: resource.ActionCreate, Provider: &resource.ProviderStep{
			Provider: "cf", Action: resource.ProviderCreateRecord, Name: "shop.example.com",
			Record: &resource.ProviderRecord{Type: "A", Name: "shop.example.com", Content: "192.0.2.3", TTL: 60, Server: "srv_3"},
		}}}
		key := resource.Step{Ref: ref, Decision: resource.Decision{Action: resource.ActionCreate, HostAccess: []resource.Access{{Kind: resource.AccessCertificateKey, Path: "shop.example.com", Address: "fleet.shop.example.com"}}}}
		touch := resource.Step{Ref: ref, Decision: resource.Decision{Action: resource.ActionUpdate}}
		return items, &Plan{Servers: []ServerPlan{
			{Server: "srv_1", Name: "web-1", Steps: []resource.Step{touch}},
			{Server: "srv_3", Name: "web-3", Steps: []resource.Step{key, create}},
		}}
	}
	items, plan := stand()
	if err := checkJoin("srv_3", plan, items, joinProposed); err != nil {
		t.Fatalf("a join's own steps: %v", err)
	}
	provider := func(p *Plan) *resource.ProviderStep { return p.Servers[1].Steps[1].Provider }
	for name, change := range map[string]func([]item, *Plan){
		"the route's spec changes":    func(it []item, _ *Plan) { it[0].spec.(*resourcev1.Route).Port = 81 },
		"a server leaves the route":   func(it []item, _ *Plan) { it[0].servers = []string{"srv_1", "srv_3"} },
		"the server is on it already": func(it []item, _ *Plan) { it[0].placed = []string{"srv_1", "srv_3"} },
		"a route not served by the fleet": func(it []item, _ *Plan) {
			it[0].spec.(*resourcev1.Route).Fleet = nil
			it[0].current.(*resourcev1.Route).Fleet = nil
		},
		"another resource":         func(it []item, _ *Plan) { it[0].ref.Kind = "service" },
		"a record replaced":        func(_ []item, p *Plan) { provider(p).Action = resource.ProviderReplaceRecord },
		"a record deleted":         func(_ []item, p *Plan) { provider(p).Action = resource.ProviderDeleteRecord },
		"a record taken on":        func(_ []item, p *Plan) { provider(p).Action = resource.ProviderTakeOnRecord },
		"another server's record":  func(_ []item, p *Plan) { provider(p).Record.Server = "srv_1" },
		"a receipt reused":         func(_ []item, p *Plan) { provider(p).Record.ID = "rec_1" },
		"a receipt handed over":    func(_ []item, p *Plan) { provider(p).HandOverTo = "rte_other" },
		"a record taken over":      func(_ []item, p *Plan) { provider(p).Takeover = true },
		"a record written at once": func(_ []item, p *Plan) { provider(p).Mode = "live" },
		"a TXT record":             func(_ []item, p *Plan) { provider(p).Record.Type = "TXT" },
		"a key for another server": func(_ []item, p *Plan) {
			p.Servers[0].Steps[0].HostAccess = []resource.Access{{Kind: resource.AccessCertificateKey, Address: "fleet.shop.example.com"}}
		},
		"a takeover's access": func(_ []item, p *Plan) {
			p.Servers[1].Steps[0].HostAccess = append(p.Servers[1].Steps[0].HostAccess, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: "shop.example.com"})
		},
		"a server removed": func(_ []item, p *Plan) { p.Removes = &Removal{Server: "srv_2"} },
		"a drain":          func(_ []item, p *Plan) { p.Drains = []string{"srv_2"} },
	} {
		items, plan := stand()
		change(items, plan)
		err := checkJoin("srv_3", plan, items, joinProposed)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "would change more than its own records, so it isn't added") {
			t.Errorf("%s: %v", name, err)
		}
		err = checkJoin("srv_3", plan, items, joinCommits)
		if !errors.Is(err, ErrStale) || !strings.Contains(err.Error(), "so nothing changed") {
			t.Errorf("%s, at commit: %v", name, err)
		}
	}
}
