// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// joinPublisher plans a fleet route's records as main's publisher does for a
// server added to it: a create of each new server's own record, held until it
// serves. A test can have it refuse a domain, or add a step a join mustn't hold
// from a given call on.
type joinPublisher struct {
	mu     sync.Mutex
	calls  map[string]int
	refuse map[string]error
	// dirtyFrom is, by domain, the call from which the plan also replaces another
	// server's record; 0 never.
	dirtyFrom map[string]int
	// onCall runs, by domain, as each call plans it, with its count.
	onCall map[string]func(call int)
}

func (p *joinPublisher) Plan(_ context.Context, _ string, routes []revision.PublishRoute, _ []revision.PublishProvider) (map[resource.Ref][]resource.Step, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[resource.Ref][]resource.Step{}
	for i := range routes {
		r := &routes[i]
		d := r.After.GetDomain()
		p.calls[d]++
		if f := p.onCall[d]; f != nil {
			f(p.calls[d])
		}
		if err := p.refuse[d]; err != nil {
			return nil, err
		}
		var steps []resource.Step
		for _, srv := range r.Servers {
			if slices.Contains(r.PreviousServers, srv) {
				continue
			}
			steps = append(steps, resource.Step{Ref: r.Ref, Decision: resource.Decision{Action: resource.ActionCreate, Provider: &resource.ProviderStep{
				Provider: "cf", ProviderKind: "cloudflare", Action: resource.ProviderCreateRecord, Target: "example.com", Name: d,
				Record: &resource.ProviderRecord{Type: "A", Name: d, Content: "192.0.2.9", TTL: 60, Server: srv},
			}}})
		}
		if from := p.dirtyFrom[d]; from > 0 && p.calls[d] >= from {
			steps = append(steps, resource.Step{Ref: r.Ref, Decision: resource.Decision{Action: resource.ActionUpdate, Provider: &resource.ProviderStep{
				Provider: "cf", ProviderKind: "cloudflare", Action: resource.ProviderReplaceRecord, Target: "example.com", Name: d,
				Record: &resource.ProviderRecord{ID: "rec_1", Type: "A", Name: d, Content: "192.0.2.1", TTL: 300, Server: "srv_1"},
			}}})
		}
		out[r.Ref] = steps
	}
	return out, nil
}

func (p *joinPublisher) Apply(context.Context, string, revision.PublishRoute, resource.ProviderStep) (string, error) {
	return "", nil
}

// newJoinStand is the trace stand with web-3 joined, running the shop's app so it
// reaches its replicas without the private network, and two more fleet domains of
// the shop: pub.example.com, whose records Cloudflare keeps, and own.example.org,
// whose records you keep.
func newJoinStand(t *testing.T, b store.Backend) (*traceStand, *joinPublisher) {
	t.Helper()
	s := newTraceStand(t, b)
	pub := &joinPublisher{calls: map[string]int{}, refuse: map[string]error{}, dirtyFrom: map[string]int{}, onCall: map[string]func(int){}}
	s.eng.SetPublisher(pub)
	s.h.Changes = changes.New(s.eng, nil, s.db, slog.New(slog.DiscardHandler))
	s.h.Fleet.AnswersChallenges = func(string) bool { return true }
	// The shop's environment isn't protected, so who applies a join is the key's to
	// say, not the environment's.
	s.unprotect(t, s.projA, s.envA)
	web := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}
	s.apply(
		revision.Edit{Ref: resource.Ref{Kind: service.Kind, Scope: s.envA, Name: "web"}, Spec: web, Servers: []string{"srv_1", "srv_2", "srv_3"}},
		revision.Edit{Ref: resource.Ref{Kind: route.Kind, Scope: s.envA, Name: "r-pub"}, Servers: []string{"srv_1", "srv_2"}, Spec: &resourcev1.Route{
			Domain: "pub.example.com", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cf", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}},
		revision.Edit{Ref: resource.Ref{Kind: route.Kind, Scope: s.envA, Name: "r-own"}, Servers: []string{"srv_1", "srv_2"}, Spec: &resourcev1.Route{
			Domain: "own.example.org", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{OwnerDns: true},
		}},
	)
	// An admin let web-1 and web-2 have both domains' keys as they were planned.
	for _, d := range []string{"pub.example.com", "own.example.org"} {
		s.holdCertificate(t, certificate.FleetHolder(d), []string{d}, s.now().Add(60*24*time.Hour), []string{"srv_1", "srv_2"}, []string{"srv_1", "srv_2"})
	}
	return s, pub
}

// unprotect makes an environment one a developer applies changes in.
func (s *traceStand) unprotect(t *testing.T, project, env string) {
	t.Helper()
	var name string
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		tree, err := scope.Load(t.Context(), tx)
		if err != nil {
			return err
		}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				if e.ID == env {
					name = e.Name
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.apply(revision.Edit{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: project, Name: name}, Spec: &resourcev1.Environment{Protection: resourcev1.Protection_PROTECTION_OPEN}})
}

// joinAs is a signed-in caller with one grant: an install admin, or a role in a
// project.
func joinAs(role, project string) context.Context {
	user := "usr_" + role + strings.TrimPrefix(project, "prj_")
	ctx := authapi.As(context.Background(), auth.Client{}, auth.Principal{User: store.User{ID: user, Email: user + "@example.com"}})
	g := store.Grant{UserID: user, Role: role, ProjectID: project}
	return place.WithCaller(ctx, place.Caller{UserID: user, Grants: []store.Grant{g}})
}

func (s *traceStand) join(t *testing.T, ctx context.Context, domains ...string) *dockwellv1.PlanIngressJoinResponse { //nolint:revive // a test helper
	t.Helper()
	res, err := s.h.PlanIngressJoin(ctx, connect.NewRequest(&dockwellv1.PlanIngressJoinRequest{ServerId: "srv_3", Domains: domains}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func joinLine(res *dockwellv1.PlanIngressJoinResponse, domain string) *dockwellv1.IngressJoinDomain {
	for _, l := range res.GetDomains() {
		if l.GetDomain() == domain {
			return l
		}
	}
	return nil
}

func (s *traceStand) plan(t *testing.T, change string) *revision.Plan {
	t.Helper()
	rec, err := s.eng.Change(t.Context(), change)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Plan
}

func (s *traceStand) placed(t *testing.T, env, name string) []string {
	t.Helper()
	var out []string
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(route.Kind), env, name)
		if err != nil {
			return err
		}
		out, err = tx.Placement(t.Context(), r.ID, r.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// web-3 joined: it's offered for the shop's three fleet domains to the shop's
// developer, as its own row that isn't counted among the ingress servers, and for
// the other project's alone to that project's developer. Each plans only their
// own, and nothing is added by joining alone (ADR 0145).
func TestAJoinIsOfferedAndPlannedOverTheCallersDomainsAlone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		s.otherFleet()
		docs := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}
		s.apply(revision.Edit{Ref: resource.Ref{Kind: service.Kind, Scope: s.envB, Name: "docs"}, Spec: docs, Servers: []string{"srv_1", "srv_3"}})
		devA, devB := joinAs(store.RoleDeveloper, s.projA), joinAs(store.RoleDeveloper, s.projB)

		res := s.ingress(t, devA)
		row := ingressRow(res, "srv_3")
		if row.GetState() != dockwellv1.IngressState_INGRESS_STATE_NOT_INGRESS || row.GetOffered() != 3 || row.GetNeed().GetKind() != dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_ADD {
			t.Fatalf("web-3 for the shop's developer: %v", row)
		}
		if res.GetSummary().GetTotal() != 2 {
			t.Fatalf("the summary counts web-3 among the ingress servers: %v", res.GetSummary())
		}
		if got := ingressRow(s.ingress(t, devB), "srv_3").GetOffered(); got != 1 {
			t.Fatalf("web-3 is offered for %d domains to the other project's developer, want 1", got)
		}
		viewer := s.ingress(t, joinAs(store.RoleViewer, s.projA))
		if ingressRow(viewer, "srv_3") != nil {
			t.Fatal("a viewer is offered a server to add")
		}

		plan := s.join(t, devA)
		for _, l := range plan.GetDomains() {
			if l.GetEnvironmentId() != s.envA || l.GetDomain() == "other.example.com" {
				t.Fatalf("the shop's developer got a line of another project: %v", l)
			}
		}
		if len(plan.GetDomains()) != 3 || plan.GetChange() == nil {
			t.Fatalf("the shop's join: %v", plan)
		}
		for _, r := range s.plan(t, plan.GetChange().GetId()).Resources {
			if r.Ref.Scope != s.envA {
				t.Fatalf("the shop's join changes %v", r.Ref)
			}
		}
		if got := s.placed(t, s.envA, "r-shop"); slices.Contains(got, "srv_3") {
			t.Fatal("web-3 was added by planning alone")
		}
	})
}

// A domain of another project and one that doesn't exist refuse alike, so a
// developer learns nothing of another project's domains through a refusal.
func TestAJoinRefusesAnotherProjectsDomainAsOneThatDoesntExist(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		s.otherFleet()
		devA := joinAs(store.RoleDeveloper, s.projA)
		_, other := s.h.PlanIngressJoin(devA, connect.NewRequest(&dockwellv1.PlanIngressJoinRequest{ServerId: "srv_3", Domains: []string{"other.example.com"}}))
		_, none := s.h.PlanIngressJoin(devA, connect.NewRequest(&dockwellv1.PlanIngressJoinRequest{ServerId: "srv_3", Domains: []string{"none.example.com"}}))
		if connect.CodeOf(other) != connect.CodeNotFound || connect.CodeOf(none) != connect.CodeNotFound {
			t.Fatalf("refusals: %v and %v", other, none)
		}
		if a, b := strings.ReplaceAll(other.Error(), "other.example.com", "X"), strings.ReplaceAll(none.Error(), "none.example.com", "X"); a != b {
			t.Fatalf("the two refusals differ: %q and %q", a, b)
		}
	})
}

// A join's keys go as a plain fleet plan's do: a first key at a domain whose
// records Dockwell keeps is in the plan, and only an install admin applies it; an
// owner-kept domain sends none and the server waits, with no records to copy; a
// server already approved gets no key step.
func TestAJoinSendsKeysAsAPlainFleetPlanDoes(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		dev, admin := joinAs(store.RoleDeveloper, s.projA), joinAs(store.RoleAdmin, "")

		pub := s.join(t, dev, "pub.example.com")
		line := joinLine(pub, "pub.example.com")
		if !line.GetAdded() || !line.GetSendsKey() {
			t.Fatalf("pub.example.com's line: %v", line)
		}
		joined := s.plan(t, pub.GetChange().GetId())
		if !slices.Contains(joined.KeyPairs()["srv_3"], certificate.FleetHolder("pub.example.com")) {
			t.Fatalf("the join's keys: %v", joined.KeyPairs())
		}
		if err := s.eng.CheckApply(dev, joined.Change); err == nil || !strings.Contains(err.Error(), "first time") {
			t.Fatalf("a developer may apply a join that sends a first key: %v", err)
		}
		if err := s.eng.CheckApply(admin, joined.Change); err != nil {
			t.Fatalf("an install admin may not apply it: %v", err)
		}
		// The same server added by a plain fleet plan carries the same key, no more.
		fleet, err := s.h.PlanFleetDomain(admin, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{Domain: "pub.example.com", Fleet: true, ServerIds: []string{"srv_1", "srv_2", "srv_3"}}))
		if err != nil {
			t.Fatal(err)
		}
		if plain := s.plan(t, fleet.Msg.GetChange().GetId()).KeyPairs()["srv_3"]; !slices.Equal(plain, joined.KeyPairs()["srv_3"]) {
			t.Fatalf("a join sends %v, a fleet plan %v", joined.KeyPairs()["srv_3"], plain)
		}
		for _, id := range []string{joined.Change, fleet.Msg.GetChange().GetId()} {
			if err := s.eng.Discard(t.Context(), id, revision.By{Actor: "usr_test"}); err != nil {
				t.Fatal(err)
			}
		}

		own := s.join(t, dev, "own.example.org")
		line = joinLine(own, "own.example.org")
		if !line.GetAdded() || line.GetSendsKey() || strings.Contains(line.GetMessage(), "192.0.2.3") || !strings.Contains(line.GetMessage(), "waits for own.example.org's certificate") {
			t.Fatalf("own.example.org's line: %v", line)
		}
		ownPlan := s.plan(t, own.GetChange().GetId())
		if len(ownPlan.KeyPairs()["srv_3"]) != 0 || slices.ContainsFunc(ownPlan.Notes, func(n revision.Note) bool { return strings.Contains(n.Message, "192.0.2.3") }) {
			t.Fatalf("an owner-kept join sends a key or records: %v %v", ownPlan.KeyPairs(), ownPlan.Notes)
		}
		if err := s.eng.CheckApply(dev, ownPlan.Change); err != nil {
			t.Fatalf("a developer may not apply an owner-kept join: %v", err)
		}
		if err := s.eng.Discard(t.Context(), ownPlan.Change, revision.By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}

		s.holdCertificate(t, certificate.FleetHolder("pub.example.com"), []string{"pub.example.com"}, s.now().Add(60*24*time.Hour), []string{"srv_3"}, nil)
		if line := joinLine(s.join(t, dev, "pub.example.com"), "pub.example.com"); !line.GetAdded() || line.GetSendsKey() {
			t.Fatalf("an approved server's line: %v", line)
		}
	})
}

// Each domain is planned on its own first: one the provider refuses, and one held
// after a restore, are left out with their words, and the others go on.
func TestAJoinLeavesOutADomainThatRefusesAndKeepsTheRest(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, pub := newJoinStand(t, b)
		dev := joinAs(store.RoleDeveloper, s.projA)
		pub.refuse["pub.example.com"] = errors.New("pub.example.com already has an A record at deSEC that Dockwell didn't make")
		res := s.join(t, dev)
		if l := joinLine(res, "pub.example.com"); l.GetAdded() || !strings.Contains(l.GetMessage(), "that Dockwell didn't make") {
			t.Fatalf("a refusing domain's line: %v", l)
		}
		if l := joinLine(res, "shop.example.com"); !l.GetAdded() {
			t.Fatalf("a refusal held up shop.example.com: %v", l)
		}
		if err := s.eng.Discard(t.Context(), res.GetChange().GetId(), revision.By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}

		delete(pub.refuse, "pub.example.com")
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutSetting(t.Context(), "dns_guarded_held", []byte("1"))
		}); err != nil {
			t.Fatal(err)
		}
		before := pub.calls["pub.example.com"]
		res = s.join(t, dev)
		if l := joinLine(res, "pub.example.com"); l.GetAdded() || !strings.Contains(l.GetMessage(), "paused after the restore") {
			t.Fatalf("a held domain's line: %v", l)
		}
		if pub.calls["pub.example.com"] != before {
			t.Fatal("a held domain was planned at its provider")
		}
		if l := joinLine(res, "own.example.org"); !l.GetAdded() {
			t.Fatalf("the hold held up an owner-kept domain: %v", l)
		}
	})
}

// A join's plan holds only a join's own steps: a domain whose plan would replace
// another server's record is left out at preflight; one that gains such a step in
// the combined plan is dropped and the rest proposed again; and one that gains it
// between planning and its commit changes nothing.
func TestAJoinHoldsOnlyItsOwnSteps(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, pub := newJoinStand(t, b)
		dev, admin := joinAs(store.RoleDeveloper, s.projA), joinAs(store.RoleAdmin, "")

		pub.dirtyFrom["pub.example.com"] = 1
		res := s.join(t, dev, "pub.example.com", "shop.example.com")
		if l := joinLine(res, "pub.example.com"); l.GetAdded() || !strings.Contains(l.GetMessage(), "would change more than its own records") {
			t.Fatalf("at preflight: %v", l)
		}
		if err := s.eng.Discard(t.Context(), res.GetChange().GetId(), revision.By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}

		// Clean on its own, dirty once proposed with the others.
		pub.dirtyFrom["pub.example.com"] = pub.calls["pub.example.com"] + 2
		res = s.join(t, dev, "pub.example.com", "shop.example.com")
		if l := joinLine(res, "pub.example.com"); l.GetAdded() || l.GetSendsKey() || !strings.Contains(l.GetMessage(), "would change more than its own records") {
			t.Fatalf("on the combined plan: %v", l)
		}
		if l := joinLine(res, "shop.example.com"); !l.GetAdded() {
			t.Fatalf("shop.example.com after the retry: %v", l)
		}
		if err := s.eng.Discard(t.Context(), res.GetChange().GetId(), revision.By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}

		// Clean as planned, dirty as it commits.
		pub.dirtyFrom["pub.example.com"] = 0
		res = s.join(t, admin, "pub.example.com")
		pub.dirtyFrom["pub.example.com"] = pub.calls["pub.example.com"] + 1
		err := s.eng.Apply(t.Context(), res.GetChange().GetId())
		if err == nil || !strings.Contains(err.Error(), "would now change more than its own records at pub.example.com, so nothing changed") {
			t.Fatalf("at commit: %v", err)
		}
		if got := s.placed(t, s.envA, "r-pub"); slices.Contains(got, "srv_3") {
			t.Fatalf("a refused join changed pub.example.com's servers: %v", got)
		}
	})
}

// An owner-kept join commits only on positive evidence the server answers
// challenges: its agent gone with no report, or a report that says no, refuses
// it as it commits, and nothing changes.
func TestAnOwnerKeptJoinNeedsEvidenceItAnswersChallenges(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		dev := joinAs(store.RoleDeveloper, s.projA)
		res := s.join(t, dev, "own.example.org")
		s.agents.mu.Lock()
		s.agents.offline["srv_3"] = true
		s.agents.mu.Unlock()
		err := s.eng.Apply(t.Context(), res.GetChange().GetId())
		if err == nil || !strings.Contains(err.Error(), "can't tell whether srv_3 answers certificate checks") || !strings.Contains(err.Error(), "Bring srv_3 back") {
			t.Fatalf("with no report: %v", err)
		}
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.SaveServerReport(t.Context(), "srv_3", store.ServerReport{AgentBuild: []byte("{}"), AnswersChallenges: false}, s.now())
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.eng.Apply(t.Context(), res.GetChange().GetId()); err == nil {
			t.Fatal("a report that says no let it commit")
		}
		if got := s.placed(t, s.envA, "r-own"); slices.Contains(got, "srv_3") {
			t.Fatalf("a refused join changed own.example.org's servers: %v", got)
		}
		// Back, its agent says it answers: the join commits.
		s.agents.mu.Lock()
		s.agents.offline["srv_3"] = false
		s.agents.mu.Unlock()
		if err := s.eng.Apply(t.Context(), res.GetChange().GetId()); err != nil {
			t.Fatalf("an agent that says it answers: %v", err)
		}
		if got := s.placed(t, s.envA, "r-own"); !slices.Contains(got, "srv_3") {
			t.Fatalf("own.example.org runs on %v", got)
		}
	})
}

// A server cordoned after a join was planned isn't added as it commits.
func TestAJoinChecksTheServerAgainAsItCommits(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		res := s.join(t, joinAs(store.RoleAdmin, ""), "shop.example.com")
		cordon, err := s.eng.Cordon(t.Context(), []string{"srv_3"}, true, "", revision.By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.eng.Apply(t.Context(), cordon.Change); err != nil {
			t.Fatal(err)
		}
		err = s.eng.Apply(t.Context(), res.GetChange().GetId())
		if err == nil || !strings.Contains(err.Error(), "srv_3 was cordoned after this was planned") {
			t.Fatalf("a cordoned server's join: %v", err)
		}
		if got := s.placed(t, s.envA, "r-shop"); slices.Contains(got, "srv_3") {
			t.Fatalf("shop.example.com runs on %v", got)
		}
	})
}

// A domain behind a Hetzner load balancer, in any state, is never offered or
// added; nor is a server the private network can't take there, nor one whose
// agent can't answer for an owner-kept domain.
func TestAJoinLeavesOutWhatCantTakeTheServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		dev := joinAs(store.RoleDeveloper, s.projA)
		for _, state := range []string{"ready", "creating"} {
			if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
				return tx.PutCloudAsset(t.Context(), store.CloudAsset{ResourceID: "ce_pub", Kind: string(cloud.EntryKind), Name: "pub.example.com", State: state})
			}); err != nil {
				t.Fatal(err)
			}
			if got := ingressRow(s.ingress(t, dev), "srv_3").GetOffered(); got != 2 {
				t.Fatalf("with an entry %s, web-3 is offered for %d domains, want 2", state, got)
			}
			res := s.join(t, dev, "pub.example.com")
			if l := joinLine(res, "pub.example.com"); l.GetAdded() || !strings.Contains(l.GetMessage(), "served through a Hetzner load balancer") || res.GetChange() != nil {
				t.Fatalf("with an entry %s: %v", state, res)
			}
		}
		s.h.Fleet.AnswersChallenges = func(string) bool { return false }
		if l := joinLine(s.join(t, dev, "own.example.org"), "own.example.org"); l.GetAdded() || !strings.Contains(l.GetMessage(), "Update the agent on web-3") {
			t.Fatalf("an agent that can't answer: %v", l)
		}
	})
}

// certificateKeys are the certificate keys a change's plan says it sends, by
// resource and by step.
func certificateKeys(c *dockwellv1.Change) []*dockwellv1.HostAccess {
	var out []*dockwellv1.HostAccess
	keep := func(list []*dockwellv1.HostAccess) {
		for _, a := range list {
			if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CERTIFICATE_KEY {
				out = append(out, a)
			}
		}
	}
	for _, r := range c.GetPlan().GetResources() {
		keep(r.GetHostAccess())
	}
	for _, sp := range c.GetPlan().GetServers() {
		for _, st := range sp.GetSteps() {
			keep(st.GetHostAccess())
		}
	}
	return out
}

// A shared certificate that names another project's domain is read back, in a
// join's plan and a plain fleet plan alike, with the caller's own domains alone,
// and the certificate itself is named to an install admin alone (ADR 0145, the
// review's H2, as ADR 0144's trace has it).
func TestAPlanNamesOnlyTheCallersDomainsOfACertificate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		dev, admin := joinAs(store.RoleDeveloper, s.projA), joinAs(store.RoleAdmin, "")
		s.apply(revision.Edit{Ref: resource.Ref{Kind: certificate.Kind, Scope: s.org, Name: "shared"}, Spec: &resourcev1.DnsCertificate{
			Domains: []string{"pub.example.com", "docs.example.com"}, DnsProvider: "cf", Projects: []string{s.projA, s.projB},
		}})
		var holder string
		if err := s.db.View(t.Context(), func(tx *store.Tx) error {
			r, err := tx.GetResource(t.Context(), string(certificate.Kind), s.org, "shared")
			holder = r.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		s.holdCertificate(t, holder, []string{"pub.example.com", "docs.example.com"}, s.now().Add(60*24*time.Hour), []string{"srv_1", "srv_2"}, []string{"srv_1", "srv_2"})

		read := func(c *dockwellv1.Change) []*dockwellv1.HostAccess {
			t.Helper()
			keys := certificateKeys(c)
			if len(keys) == 0 {
				t.Fatalf("the plan sends no key: %v", c.GetPlan())
			}
			return keys
		}
		joined := s.join(t, dev, "pub.example.com")
		for _, a := range read(joined.GetChange()) {
			if a.GetDetail() != "pub.example.com" || a.GetAddress() != "" {
				t.Fatalf("a developer of the shop reads the key as %v", a)
			}
		}
		if err := s.eng.Discard(t.Context(), joined.GetChange().GetId(), revision.By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}
		fleet, err := s.h.PlanFleetDomain(dev, connect.NewRequest(&dockwellv1.PlanFleetDomainRequest{Domain: "pub.example.com", Fleet: true, ServerIds: []string{"srv_1", "srv_2", "srv_3"}}))
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range read(fleet.Msg.GetChange()) {
			if strings.Contains(a.GetDetail(), "docs.example.com") || a.GetAddress() != "" {
				t.Fatalf("a developer of the shop reads a fleet plan's key as %v", a)
			}
		}
		if err := s.eng.Discard(t.Context(), fleet.Msg.GetChange().GetId(), revision.By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}
		for _, a := range read(s.join(t, admin, "pub.example.com").GetChange()) {
			if !strings.Contains(a.GetDetail(), "docs.example.com") || a.GetAddress() != holder {
				t.Fatalf("an install admin reads the key as %v", a)
			}
		}
	})
}

// A join reviewed as sending no key doesn't commit once it would send one, as a
// shared certificate made meanwhile, or an approval withdrawn, makes it: that's a
// new review, perhaps an admin's (ADR 0145, the review's M3).
func TestAJoinThatWouldNowSendAKeyDoesntCommit(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		holder := certificate.FleetHolder("pub.example.com")
		s.holdCertificate(t, holder, []string{"pub.example.com"}, s.now().Add(60*24*time.Hour), []string{"srv_1", "srv_2", "srv_3"}, []string{"srv_1", "srv_2"})
		res := s.join(t, joinAs(store.RoleDeveloper, s.projA), "pub.example.com")
		if l := joinLine(res, "pub.example.com"); !l.GetAdded() || l.GetSendsKey() {
			t.Fatalf("an approved server's line: %v", l)
		}
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return revision.ForgetKeyPairs(t.Context(), tx, map[string][]string{"srv_3": {holder}})
		}); err != nil {
			t.Fatal(err)
		}
		err := s.eng.Apply(t.Context(), res.GetChange().GetId())
		if err == nil || !strings.Contains(err.Error(), "srv_3 would now be sent a certificate's key that the plan you reviewed didn't send it, so nothing changed") {
			t.Fatalf("a join that now sends a key: %v", err)
		}
		if got := s.placed(t, s.envA, "r-pub"); slices.Contains(got, "srv_3") {
			t.Fatalf("pub.example.com runs on %v", got)
		}
	})
}

// Whether a line sends a key is the proposed change's to say: an approval
// withdrawn between a domain's preflight and the change that holds it makes the
// line say so (ADR 0145, the review's M4).
func TestAJoinsLineSaysTheKeyThePlanSends(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, pub := newJoinStand(t, b)
		holder := certificate.FleetHolder("pub.example.com")
		s.holdCertificate(t, holder, []string{"pub.example.com"}, s.now().Add(60*24*time.Hour), []string{"srv_1", "srv_2", "srv_3"}, []string{"srv_1", "srv_2"})
		// Each planning asks the provider twice: the preflight is the first two calls.
		pub.onCall["pub.example.com"] = func(call int) {
			if call != 3 {
				return
			}
			if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
				return revision.ForgetKeyPairs(t.Context(), tx, map[string][]string{"srv_3": {holder}})
			}); err != nil {
				t.Error(err)
			}
		}
		res := s.join(t, joinAs(store.RoleAdmin, ""), "pub.example.com")
		if l := joinLine(res, "pub.example.com"); !l.GetAdded() || !l.GetSendsKey() {
			t.Fatalf("a key the change sends, unsaid: %v", l)
		}
	})
}

// A name with a record Dockwell can't tell it made, of any type, takes no server
// in a join: an IPv6-only server's AAAA would go beside an A no one can vouch for
// (ADR 0145, the review's M5).
func TestAJoinLeavesOutANameWithARecordNoOneCanVouchFor(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		s.servers[2].Network = &dockwellv1.ServerNetwork{Ipv6: &dockwellv1.PublicAddress{Address: "2001:db8::3"}}
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
				ID: "rfc2136:zone:pub.example.com:A:x", Provider: "cf", ProviderKind: "rfc2136", Zone: "example.com", Name: "pub.example.com",
				Type: "A", Content: "192.0.2.11", TTL: 60, State: store.DNSUnsure, Fleet: true, ServerID: "srv_2", CreatedAt: s.now(),
			})
		}); err != nil {
			t.Fatal(err)
		}
		res := s.join(t, joinAs(store.RoleDeveloper, s.projA))
		if l := joinLine(res, "pub.example.com"); l.GetAdded() || !strings.Contains(l.GetMessage(), "Dockwell can't tell whether it made the A record for 192.0.2.11 at pub.example.com") {
			t.Fatalf("pub.example.com's line: %v", l)
		}
		if l := joinLine(res, "shop.example.com"); !l.GetAdded() {
			t.Fatalf("shop.example.com's line: %v", l)
		}
	})
}

// A record at the name that became one Dockwell can't tell it made after the join
// was planned stops it as it commits, whatever type the server adds: an IPv6-only
// web-3 isn't added beside an A no one can vouch for (ADR 0145, the re-check's M3).
func TestAJoinChecksTheNameAgainAsItCommits(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s, _ := newJoinStand(t, b)
		s.servers[2].Network = &dockwellv1.ServerNetwork{Ipv6: &dockwellv1.PublicAddress{Address: "2001:db8::3"}}
		res := s.join(t, joinAs(store.RoleAdmin, ""), "pub.example.com")
		if l := joinLine(res, "pub.example.com"); !l.GetAdded() {
			t.Fatalf("pub.example.com's line: %v", l)
		}
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutCloudflareRecord(t.Context(), store.CloudflareRecord{
				ID: "rfc2136:zone:pub.example.com:A:y", Provider: "cf", ProviderKind: "rfc2136", Zone: "example.com", Name: "pub.example.com",
				Type: "A", Content: "192.0.2.11", TTL: 60, State: store.DNSUnsure, Fleet: true, ServerID: "srv_2", CreatedAt: s.now(),
			})
		}); err != nil {
			t.Fatal(err)
		}
		err := s.eng.Apply(t.Context(), res.GetChange().GetId())
		if err == nil || !strings.Contains(err.Error(), "Dockwell can't tell whether it made the A record for 192.0.2.11 at pub.example.com, so srv_3 isn't added to it, and nothing changed") {
			t.Fatalf("a join beside a record no one can vouch for: %v", err)
		}
		if got := s.placed(t, s.envA, "r-pub"); slices.Contains(got, "srv_3") {
			t.Fatalf("pub.example.com runs on %v", got)
		}
	})
}
