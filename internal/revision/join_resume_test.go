// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// joinAgent applies anything: what a join's checks read is the plan and the store.
// It says whether it answers HTTP-01 challenges.
type joinAgent struct{ answers bool }

func (joinAgent) Plan(_ context.Context, desired []resource.Desired) ([]resource.Step, error) {
	out := make([]resource.Step, len(desired))
	for i := range desired {
		out[i] = resource.Step{Ref: desired[i].Ref, Decision: resource.Decision{Action: resource.ActionUpdate}}
		if desired[i].Spec == nil {
			out[i].Action = resource.ActionDelete
		}
	}
	return out, nil
}
func (joinAgent) Apply(context.Context, resource.Step, proto.Message) error        { return nil }
func (joinAgent) Observe(context.Context, []resource.Ref) ([]proto.Message, error) { return nil, nil }

func (a joinAgent) AnswersChallenges() bool { return a.answers }

// joinAgents are connected, and answer challenges but for those a test stops.
type joinAgents struct {
	mu       sync.Mutex
	noAnswer map[string]bool
}

func (a *joinAgents) Agent(id string) (resource.Agent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return joinAgent{answers: !a.noAnswer[id]}, true
}

// resumePublisher plans a fleet route's records as main's publisher does as its
// servers change: a create of each new server's, a delete of each leaving server's
// receipt, by its ID. Once dirty, it also deletes web-1's old record, as an address
// that moved meanwhile would have it. It keeps every step it was asked to take.
type resumePublisher struct {
	dirty   atomic.Bool
	mu      sync.Mutex
	applied []resource.ProviderStep
}

func (p *resumePublisher) Plan(_ context.Context, _ string, routes []PublishRoute, _ []PublishProvider) (map[resource.Ref][]resource.Step, error) {
	out := map[resource.Ref][]resource.Step{}
	for i := range routes {
		r := &routes[i]
		d := r.After.GetDomain()
		var steps []resource.Step
		for _, srv := range r.Servers {
			if slices.Contains(r.PreviousServers, srv) {
				continue
			}
			steps = append(steps, resource.Step{Ref: r.Ref, Decision: resource.Decision{Action: resource.ActionCreate, Provider: &resource.ProviderStep{
				Provider: "cf", Action: resource.ProviderCreateRecord, Name: d,
				Record: &resource.ProviderRecord{Type: "A", Name: d, Content: "192.0.2.3", TTL: 60, Server: srv},
			}}})
		}
		for _, srv := range r.PreviousServers {
			if slices.Contains(r.Servers, srv) {
				continue
			}
			steps = append(steps, resource.Step{Ref: r.Ref, Decision: resource.Decision{Action: resource.ActionDelete, Provider: &resource.ProviderStep{
				Provider: "cf", Action: resource.ProviderDeleteRecord, Name: d,
				Record: &resource.ProviderRecord{ID: "rcpt_" + srv, Type: "A", Name: d, Content: "192.0.2.3", TTL: 60},
			}}})
		}
		if p.dirty.Load() {
			steps = append(steps, resource.Step{Ref: r.Ref, Decision: resource.Decision{Action: resource.ActionDelete, Provider: &resource.ProviderStep{
				Provider: "cf", Action: resource.ProviderDeleteRecord, Name: d,
				Record: &resource.ProviderRecord{ID: "rec_old", Type: "A", Name: d, Content: "192.0.2.1", TTL: 60, Server: "srv_1"},
			}}})
		}
		out[r.Ref] = steps
	}
	return out, nil
}

func (p *resumePublisher) Apply(_ context.Context, _ string, _ PublishRoute, s resource.ProviderStep) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.applied = append(p.applied, s)
	return "", nil
}

// resumeStand is three servers, a service on each, and a fleet route on web-1 and
// web-2 that a join adds web-3 to, committed and then cut short by a restart.
type resumeStand struct {
	e      *Engine
	db     *store.DB
	pub    *resumePublisher
	agents *joinAgents
	env    string
	name   string
	change string
}

func newResumeStand(t *testing.T, b store.Backend, spec *resourcev1.Route) *resumeStand {
	t.Helper()
	ctx := t.Context()
	db, _ := storetest.Open(t, b)
	logger := slog.New(slog.DiscardHandler)
	if _, err := Setup(ctx, db, logger); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := db.Update(ctx, func(tx *store.Tx) error {
		for _, id := range []string{"srv_1", "srv_2", "srv_3"} {
			if err := tx.CreateServer(ctx, store.Server{ID: id, Name: strings.Replace(id, "srv_", "web-", 1), CreatedAt: now, CertSerial: id, CertNotAfter: now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(&dnsprovider.Type{}, &service.Driver{}, &route.Driver{}, certificate.Type{})
	s := &resumeStand{db: db, pub: &resumePublisher{}, agents: &joinAgents{noAnswer: map[string]bool{}}, name: "r-join"}
	s.e = New(db, kinds, s.agents, secretstest.Keeper(db, kinds), logger)
	s.e.SetPublisher(s.pub)
	var tree scope.Tree
	if err := db.View(ctx, func(tx *store.Tx) (err error) { tree, err = scope.Load(ctx, tx); return err }); err != nil {
		t.Fatal(err)
	}
	org, project := tree.Organization.ID, tree.Projects[0].ID
	s.env = tree.Projects[0].Environments[0].ID
	apply := func(edits ...Edit) {
		t.Helper()
		p, err := s.e.Propose(ctx, Proposal{Summary: "stand", Actor: "usr_test", Edits: edits})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.e.Apply(ctx, p.Change); err != nil {
			t.Fatal(err)
		}
	}
	ref := resource.Ref{Kind: routeKind, Scope: s.env, Name: s.name}
	apply(
		Edit{Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: org, Name: "cf"}, Spec: &resourcev1.DnsProvider{
			Provider: "cloudflare", ApiToken: "tok_test_1234567890", Zones: []string{"example.com"}, Projects: []string{project},
		}},
		Edit{Ref: resource.Ref{Kind: service.Kind, Scope: s.env, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: []string{"srv_1", "srv_2", "srv_3"}},
		Edit{Ref: ref, Spec: proto.CloneOf(spec), Servers: []string{"srv_1", "srv_2"}},
	)
	holder := certificate.FleetHolder(spec.GetDomain())
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := ConfirmKeys(ctx, tx, map[string][]string{"srv_1": {holder}, "srv_2": {holder}, "srv_3": {holder}}); err != nil {
			return err
		}
		// What web-3's own record would be once it serves: its held receipt.
		return tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
			ID: "rcpt_srv_3", Provider: "cf", ProviderKind: "cloudflare", Zone: "example.com", Name: spec.GetDomain(),
			Type: "A", Content: "192.0.2.3", TTL: 60, State: store.CloudflareWithdrawn, Fleet: true, ServerID: "srv_3", CreatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	var base int
	if err := db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResource(ctx, string(routeKind), s.env, s.name)
		base = r.Revision
		return err
	}); err != nil {
		t.Fatal(err)
	}
	joined, err := s.e.Propose(ctx, Proposal{
		Summary: "Add web-3 to " + spec.GetDomain(), Actor: "usr_test", Join: "srv_3",
		Edits: []Edit{{Ref: ref, Spec: proto.CloneOf(spec), Base: base, Servers: []string{"srv_1", "srv_2", "srv_3"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.change = joined.Change
	// It commits, and the control plane stops before any of its steps run.
	if _, err := s.e.commit(ctx, s.change, By{Actor: "usr_test"}); err != nil {
		t.Fatal(err)
	}
	s.e.letGo(ctx, s.change)
	if got := s.placed(t); !slices.Equal(got, []string{"srv_1", "srv_2", "srv_3"}) {
		t.Fatalf("committed on %v", got)
	}
	return s
}

func (s *resumeStand) placed(t *testing.T) []string {
	t.Helper()
	var out []string
	if err := s.db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(routeKind), s.env, s.name)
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

// refusedAndBack resumes the join, which is refused with words, then checks the
// join failed, its route is back where it was, and nothing for a server but web-3
// reached the provider, rollback included.
func (s *resumeStand) refusedAndBack(t *testing.T, words string) {
	t.Helper()
	ctx := t.Context()
	s.pub.mu.Lock()
	s.pub.applied = nil
	s.pub.mu.Unlock()
	r, err := s.e.prepareResume(ctx, s.change, false)
	if r != nil || err == nil || !strings.Contains(err.Error(), words) {
		t.Fatalf("resumed as %+v, %v", r, err)
	}
	s.e.Wait()
	var state string
	if err := s.db.View(ctx, func(tx *store.Tx) error {
		c, err := tx.GetChange(ctx, s.change)
		state = c.State
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if state != store.ChangeFailed {
		t.Fatalf("the join is %s", state)
	}
	if got := s.placed(t); !slices.Equal(got, []string{"srv_1", "srv_2"}) {
		t.Fatalf("after the refused resume the domain runs on %v", got)
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	for i := range s.pub.applied {
		st := &s.pub.applied[i]
		if st.Record == nil || st.Record.Server != "srv_3" && st.Record.ID != "rcpt_srv_3" {
			t.Errorf("the refused join or its rollback took %v for another server at the provider: %+v", st.Action, st.Record)
		}
	}
}

// A join that a restart cut short is planned again as it resumes, and held to a
// join's own steps there too: one that would now delete another server's record
// fails, in its own words, before any step it has left runs. Its rollback undoes
// the join alone: it puts the route back and takes web-3's own receipt off, and
// leaves web-1's record as it is, though planning the rollback whole would delete
// it too (ADR 0145, the review's H1 and the re-check's high).
func TestAJoinResumedAfterARestartHoldsOnlyItsOwnSteps(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newResumeStand(t, b, &resourcev1.Route{
			Domain: "pub.example.com", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: "cf", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		})
		// Back up, web-1's address has changed, so planning it again would delete
		// web-1's old record: not a join's own step, nor its rollback's.
		s.pub.dirty.Store(true)
		s.refusedAndBack(t, "adding web-3 would now change more than its own records at pub.example.com, so it stops here and what it changed goes back")
		s.pub.mu.Lock()
		defer s.pub.mu.Unlock()
		if !slices.ContainsFunc(s.pub.applied, func(st resource.ProviderStep) bool { return st.Record != nil && st.Record.ID == "rcpt_srv_3" }) {
			t.Errorf("the rollback left web-3's own receipt: %+v", s.pub.applied)
		}
	})
}

// An owner-kept join whose server stopped answering challenges across the restart
// can't be planned again, which is a refusal that stands: the join fails and goes
// back, as one that holds more than its own steps does, rather than staying applying
// on every server (ADR 0145, the re-check's M2).
func TestAnOwnerKeptJoinResumedWithoutAnsweringGoesBack(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newResumeStand(t, b, &resourcev1.Route{
			Domain: "own.example.org", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{OwnerDns: true},
		})
		s.agents.mu.Lock()
		s.agents.noAnswer["srv_3"] = true
		s.agents.mu.Unlock()
		s.refusedAndBack(t, "Update the agent on web-3")
	})
}
