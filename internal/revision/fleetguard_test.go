// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// fakeProver is the control plane's side of the fleet guard, as a test sets it:
// what planning reads, and what the commit reads under its leases.
type fakeProver struct {
	mu           sync.Mutex
	plan, commit *FleetOutage
	outages      int
	holds        int
}

func (f *fakeProver) Outage(context.Context, []FleetEdit) (*FleetOutage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outages++
	return f.plan, nil
}

func (f *fakeProver) Hold(ctx context.Context, _ []FleetEdit, commit func(context.Context, func(context.Context, *store.Tx) (*FleetOutage, error)) error) error {
	f.mu.Lock()
	f.holds++
	o := f.commit
	f.mu.Unlock()
	return commit(ctx, func(context.Context, *store.Tx) (*FleetOutage, error) { return o, nil })
}

func gaps(families ...int) *FleetOutage {
	o := &FleetOutage{}
	for _, f := range families {
		o.Gaps = append(o.Gaps, FleetGap{
			Domain: "app.example.com", Family: f, Reason: "not_shown",
			Message: "No other server is shown to serve app.example.com over " + FamilyName(f) + ".",
		})
	}
	return o
}

// servedRoute records a fleet route of domain in env, as a change that applied
// it would: what a refusal of the domain is of. The stand's agents run no
// ingress, so it's written as a revision directly.
func servedRoute(t *testing.T, db *store.DB, env, domain string) {
	t.Helper()
	b, err := resource.Encode(&resourcev1.Route{Domain: domain, Service: "web", Port: 8080, Fleet: &resourcev1.RouteFleet{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		id := "chg_route_" + strings.ReplaceAll(domain, ".", "_")
		if err := tx.CreateChange(ctx, store.Change{ID: id, Summary: "Serve " + domain, Actor: "usr_test", State: store.ChangeApplied, CreatedAt: time.Now(), Plan: []byte("{}")}); err != nil {
			return err
		}
		name := strings.Split(domain, ".")[0]
		rev, err := tx.AddRevision(ctx, store.NewRevision{Kind: string(routeKind), Scope: env, Name: name, ID: "rte_" + name, Spec: b, Change: id, At: time.Now()})
		if err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, rev.ID, rev.Revision, nil, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
}

// Stop serving anyway applies the plan that was reviewed: an exposure that has
// grown since is refused, and one that has shrunk commits, the fingerprint the
// same (ADR 0147).
func TestAGrownOutageIsRefusedAndAShrunkOneCommits(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web", scaled(env, 2, "")))
		prover := &fakeProver{plan: gaps(6), commit: gaps(6)}
		e.SetFleetProver(prover)
		p := propose(t, e, "Scale web down", scaled(env, 1, ""))
		if !p.FleetOutage.Refused() || noteOf(p, "fleet_outage") == "" {
			t.Fatalf("the plan doesn't say what it leaves unserved: %+v", p.FleetOutage)
		}
		if err := e.ApplyBy(t.Context(), p.Change, By{Actor: "usr_test"}); !errors.Is(err, ErrFleetOutage) {
			t.Fatalf("applied without the outage accepted: %v", err)
		}
		prover.commit = gaps(6, 4)
		err := e.ApplyBy(t.Context(), p.Change, By{Actor: "usr_test", AcceptsFleetOutage: true})
		if err == nil || !strings.Contains(err.Error(), "also leaves app.example.com with no server shown to serve it over IPv4") {
			t.Fatalf("an outage that grew since it was reviewed committed: %v", err)
		}
		prover.commit = nil
		if err := e.ApplyBy(t.Context(), p.Change, By{Actor: "usr_test", AcceptsFleetOutage: true}); err != nil {
			t.Fatalf("an outage that shrank since it was reviewed was refused: %v", err)
		}
	})
}

// A change Dockwell proposes on its own never accepts an outage. One the guard
// keeps refusing raises CONDITION_FLEET_UNPROVEN once it has for 30 minutes.
func TestARefusedAutomaticChangeAlertsAfter30Minutes(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, fl, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web", scaled(env, 2, "")))
		servedRoute(t, db, env, "app.example.com")
		now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
		e.SetClock(func() time.Time { return now })
		e.SetFleetProver(&fakeProver{plan: gaps(4), commit: gaps(4)})
		try := func() {
			p, err := e.Propose(t.Context(), Proposal{Summary: "Replace lost replica of web", Actor: SystemActor, Via: ViaAutomatic, Edits: []Edit{scaled(env, 1, "")}})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.ApplyBy(t.Context(), p.Change, system); !errors.Is(err, ErrFleetOutage) {
				t.Fatalf("an automatic change applied with an outage: %v", err)
			}
			_ = e.Discard(t.Context(), p.Change, system)
		}
		for _, at := range []time.Duration{0, 14 * time.Minute, 28 * time.Minute} {
			now = now.Add(at - now.Sub(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)))
			try()
		}
		now = time.Date(2026, 12, 21, 9, 29, 0, 0, time.UTC)
		if got, _ := e.FleetRefusals(t.Context()); len(got) != 0 {
			t.Fatalf("alerted after 29 minutes: %+v", got)
		}
		// The clock survives a restart: an engine started again on the same store
		// reads it.
		again := fleetEngine(db, fl, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
		again.SetClock(func() time.Time { return now })
		again.SetFleetProver(&fakeProver{plan: gaps(4), commit: gaps(4)})
		e = again
		now = time.Date(2026, 12, 21, 9, 31, 0, 0, time.UTC)
		try()
		got, err := e.FleetRefusals(t.Context())
		if err != nil || len(got) != 1 || got[0].Domain != "app.example.com" || got[0].Family != 4 || !got[0].Since.Equal(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)) {
			t.Fatalf("no alert after 31 minutes of refusals, across a restart: %v %+v", err, got)
		}
		// A person's change refused never alerts.
		p := propose(t, e, "Scale web down by hand", scaled(env, 1, ""))
		_ = e.ApplyBy(t.Context(), p.Change, By{Actor: "usr_test"})
		if got, _ := e.FleetRefusals(t.Context()); slices.ContainsFunc(got, func(r FleetRefusal) bool { return r.Summary == "Scale web down by hand" }) {
			t.Errorf("a person's refused change raised the alert: %+v", got)
		}
		// Once the automatic change commits, its clock is gone: the guard read the
		// domain, and passed it.
		e.SetFleetProver(&fakeProver{commit: &FleetOutage{Touched: []string{"app.example.com"}}})
		q, err := e.Propose(t.Context(), Proposal{Summary: "Replace lost replica of web", Actor: SystemActor, Via: ViaAutomatic, Edits: []Edit{scaled(env, 1, "")}})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.ApplyBy(t.Context(), q.Change, system); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.FleetRefusals(t.Context()); len(got) != 0 {
			t.Errorf("a committed change's refusals stayed: %+v", got)
		}
	})
}

// A compromised server comes out at once: its removal is never read by the guard,
// whatever it leaves unserved (ADR 0090, ADR 0147).
func TestACompromisedServerComesOutAtOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web", scaled(env, 2, "")))
		prover := &fakeProver{plan: gaps(4, 6), commit: gaps(4, 6)}
		e.SetFleetProver(prover)
		p, err := e.RemoveServer(t.Context(), RemoveServer{Server: "srv_A", Apps: AppsLeave, Compromised: true}, By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if p.FleetOutage != nil {
			t.Errorf("a compromised server's removal was planned as refused: %+v", p.FleetOutage)
		}
		if err := e.ApplyBy(t.Context(), p.Change, By{Actor: "usr_test"}); err != nil {
			t.Fatalf("a compromised server's removal waited for the guard: %v", err)
		}
		if prover.outages != 0 || prover.holds != 0 {
			t.Errorf("the guard read a compromised server's removal: %d at plan, %d at commit", prover.outages, prover.holds)
		}
		// An ordinary removal is read, and refused.
		q, err := e.RemoveServer(t.Context(), RemoveServer{Server: "srv_B", Apps: AppsLeave}, By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if !q.FleetOutage.Refused() {
			t.Error("an ordinary removal wasn't read by the guard")
		}
	})
}

// Every revision is written through writeRevision, which only a transaction the
// fleet guard has read, or one that keeps every route and placement, may call
// (ADR 0147). This reads every file of the package, outside tests.
func TestOnlyWriteRevisionWritesRevisions(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "AddRevision" && sel.Sel.Name != "PlaceRevision" {
					return true
				}
				found++
				if fn.Name.Name != "writeRevision" || name != "fleetguard.go" {
					t.Errorf("%s: %s calls %s: write revisions through writeRevision, which the fleet guard gates (ADR 0147)", fset.Position(sel.Pos()), fn.Name.Name, sel.Sel.Name)
				}
				return true
			})
		}
	}
	if found == 0 {
		t.Fatal("found no call of AddRevision or PlaceRevision at all; the test is looking in the wrong place")
	}
}

// writeRevision refuses a write the guard hasn't read: one with no gate, a
// route's under a gate that only keeps placement, and a service's that moves it.
func TestWriteRevisionRefusesWhatTheGuardHasntRead(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		_, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8})
		now := time.Now()
		err := db.Revise(t.Context(), func(tx *store.RevisionTx) error {
			if _, err := writeRevision(t.Context(), fleetGate{tx: tx}, store.NewRevision{Kind: "volume", Scope: "x", Name: "v", ID: "vol_1", Spec: []byte{}, At: now}, false, nil, now); err == nil {
				t.Error("a write with no gate went through")
			}
			if _, err := writeRevision(t.Context(), keepsServing(tx), store.NewRevision{Kind: "route", Scope: "x", Name: "www", ID: "rte_1", Spec: []byte{}, At: now}, true, []string{"srv_A"}, now); err == nil {
				t.Error("a route was written under a gate that only keeps placement")
			}
			if _, err := writeRevision(t.Context(), keepsServing(tx), store.NewRevision{Kind: "service", Scope: "x", Name: "web", ID: "svc_1", Spec: []byte{}, At: now}, false, nil, now); err == nil {
				t.Error("a service was written without its placement under a gate that only keeps it")
			}
			return errors.New("roll back")
		})
		if err == nil || err.Error() != "roll back" {
			t.Fatal(err)
		}
	})
}

// GrewFrom compares what's reviewed with what's read now.
func TestFleetOutageGrewFrom(t *testing.T) {
	reviewed := &FleetOutage{Gaps: []FleetGap{{Domain: "app.example.com", Family: 6}}, Leaving: []FleetLeaving{{Domain: "app.example.com", Family: 4, Server: "srv_2", Address: "192.0.2.2", TTL: 60}}}
	for _, c := range []struct {
		name string
		now  *FleetOutage
		grew bool
	}{
		{"same", reviewed, false},
		{"none", nil, false},
		{"a family more", &FleetOutage{Gaps: []FleetGap{{Domain: "app.example.com", Family: 6}, {Domain: "app.example.com", Family: 4}}}, true},
		{"another domain", &FleetOutage{Gaps: []FleetGap{{Domain: "shop.example.com", Family: 6}}}, true},
		{"a longer TTL", &FleetOutage{Leaving: []FleetLeaving{{Domain: "app.example.com", Family: 4, Server: "srv_2", Address: "192.0.2.2", TTL: 300}}}, true},
		{"a record more", &FleetOutage{Leaving: []FleetLeaving{{Domain: "app.example.com", Family: 4, Server: "srv_3", Address: "192.0.2.3", TTL: 60}}}, true},
		{"a shorter TTL", &FleetOutage{Leaving: []FleetLeaving{{Domain: "app.example.com", Family: 4, Server: "srv_2", Address: "192.0.2.2", TTL: 30}}}, false},
	} {
		if got := c.now.GrewFrom(reviewed); got != c.grew {
			t.Errorf("%s: grew %v, want %v", c.name, got, c.grew)
		}
	}
}

func gapsOf(domain string, families ...int) *FleetOutage {
	o := gaps(families...)
	for i := range o.Gaps {
		o.Gaps[i].Domain = domain
		o.Gaps[i].Message = strings.ReplaceAll(o.Gaps[i].Message, "app.example.com", domain)
	}
	return o
}

// The whole exposure is compared, whatever gaps remain: a cache window that
// grew counts though every gap resolved, a family now uncertain counts, and a
// domain at two providers has each of its records matched once (the review's
// verdict findings).
func TestTheVerdictComparesTheWholeExposure(t *testing.T) {
	e := &Engine{}
	reviewed := gaps(6)
	l := FleetLeaving{Domain: "app.example.com", Server: "srv_2", Family: 4, Address: "192.0.2.2", Scope: "cloudflare/zone-1", TTL: 60}
	reviewed.Leaving = []FleetLeaving{l}
	longer := l
	longer.TTL = 300
	if err := e.fleetVerdict(store.Change{}, &FleetOutage{Leaving: []FleetLeaving{longer}}, reviewed, By{AcceptsFleetOutage: true}); err == nil {
		t.Error("a longer cache window committed once every gap resolved")
	}
	uncertain := gaps(6)
	uncertain.Gaps[0].Reason = "uncertain"
	if !uncertain.GrewFrom(reviewed) {
		t.Error("a family that turned uncertain didn't count as growth")
	}
	other := l
	other.Scope = "hetzner/zone-2"
	a, b := gaps(6), gaps(6)
	a.Leaving = []FleetLeaving{l, other}
	b.Leaving = []FleetLeaving{other, l}
	if b.GrewFrom(a) {
		t.Error("the same records at two providers counted as growth")
	}
	twice := gaps(6)
	twice.Leaving = []FleetLeaving{l, l}
	if !twice.GrewFrom(reviewed) {
		t.Error("a record more at the same scope didn't count as growth")
	}
	if err := e.fleetVerdict(store.Change{}, &FleetOutage{Leaving: []FleetLeaving{l}}, reviewed, By{AcceptsFleetOutage: true}); err != nil {
		t.Errorf("the reviewed exposure, its gap resolved, was refused: %v", err)
	}
}

// Stopping every replica, though they stay placed, is read by the guard.
func TestStoppingAServiceIsGuarded(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web", scaled(env, 2, "")))
		f := &fakeProver{plan: gaps(4), commit: gaps(4)}
		e.SetFleetProver(f)
		stop := scaled(env, 2, "")
		resource.Workload(stop.Spec).DesiredRunState = resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED
		if p := propose(t, e, "Stop web", stop); !p.FleetOutage.Refused() {
			t.Errorf("a stop bypassed the guard: %d reads", f.outages)
		}
		f.plan = nil
		deploy := scaled(env, 2, "")
		resource.Workload(deploy.Spec).Image = "web:2"
		propose(t, e, "Deploy web:2", deploy)
		if f.outages != 1 {
			t.Errorf("a deploy that keeps every server running was read: %d reads", f.outages)
		}
	})
}

// A rollback the guard refuses for a domain keeps the join's membership there,
// holds the condition for it at once, names the servers it kept for Traffic
// path, and lets go once a change for the domain commits (the review's
// route-only rollback finding).
func TestARefusedRollbackKeepsTheJoinAndSaysSo(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		const domain = "own.example.org"
		s := newResumeStand(t, b, &resourcev1.Route{Domain: domain, Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{OwnerDns: true}})
		ctx := t.Context()
		s.agents.mu.Lock()
		s.agents.noAnswer["srv_3"] = true
		s.agents.mu.Unlock()
		s.e.SetFleetProver(&fakeProver{plan: gapsOf(domain, 4), commit: gapsOf(domain, 4)})
		if r, err := s.e.prepareResume(ctx, s.change, false); r != nil || err == nil {
			t.Fatalf("resumed as %+v, %v", r, err)
		}
		s.e.Wait()
		if got := s.placed(t); !slices.Equal(got, []string{"srv_1", "srv_2", "srv_3"}) {
			t.Fatalf("the rollback took web-3 off with no server shown to serve the domain: %v", got)
		}
		held, err := s.e.FleetRefusals(ctx)
		if err != nil || len(held) != 1 || !held[0].Kept || held[0].Domain != domain || !slices.Equal(held[0].ServerIDs, []string{"srv_3"}) {
			t.Fatalf("the kept membership isn't held: %v %+v", err, held)
		}
		if r, ok, err := s.e.FleetRefusalOf(ctx, domain); err != nil || !ok || !r.Kept {
			t.Fatalf("Traffic path doesn't see the kept membership: %v %v %+v", err, ok, r)
		}
		// A fresh membership edit that the guard lets through lets it go.
		s.e.SetFleetProver(&fakeProver{commit: &FleetOutage{Touched: []string{domain}}})
		var base int
		if err := s.db.View(ctx, func(tx *store.Tx) error {
			r, err := tx.GetResource(ctx, string(routeKind), s.env, s.name)
			base = r.Revision
			return err
		}); err != nil {
			t.Fatal(err)
		}
		p, err := s.e.Propose(ctx, Proposal{Summary: "Take web-3 off " + domain, Actor: "usr_test", Edits: []Edit{{
			Ref: resource.Ref{Kind: routeKind, Scope: s.env, Name: s.name}, Base: base, Servers: []string{"srv_1", "srv_2"},
			Spec: &resourcev1.Route{Domain: domain, Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{OwnerDns: true}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.e.Apply(ctx, p.Change); err != nil {
			t.Fatal(err)
		}
		if held, _ := s.e.FleetRefusals(ctx); len(held) != 0 {
			t.Errorf("the kept membership stayed held after a change for the domain: %+v", held)
		}
	})
}

// A refusal is known by the routes its domain had: a hostname made again by
// other routes doesn't inherit a rollback's refusal, which went with the routes
// it was of (the re-check's M8).
func TestARecreatedDomainInheritsNoRefusal(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
	ctx := t.Context()
	env := production(t, db)
	servedRoute(t, db, env, "app.example.com")
	c := store.Change{ID: "chg_one", Summary: "Replace lost replica of web"}
	e.keptRefusals(ctx, c, gaps(4), []Note{{Names: []string{"app.example.com"}, ServerIDs: []string{"srv_B"}}})
	if _, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); !ok {
		t.Fatal("the kept rollback wasn't recorded")
	}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_delete", Summary: "Delete the route", Actor: "usr_test", State: store.ChangeApplied, CreatedAt: time.Now(), Plan: []byte("{}")}); err != nil {
			return err
		}
		row, err := tx.GetResource(ctx, string(routeKind), env, "app")
		if err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{Kind: string(routeKind), Scope: env, Name: "app", ID: row.ID, Number: row.Revision + 1, Change: "chg_delete", At: time.Now()}); err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_recreate", Summary: "Recreate route", Actor: "usr_test", State: store.ChangeApplied, CreatedAt: time.Now(), Plan: []byte("{}")}); err != nil {
			return err
		}
		b, err := resource.Encode(&resourcev1.Route{Domain: "app.example.com", Service: "other", Port: 8080, Fleet: &resourcev1.RouteFleet{}})
		if err != nil {
			return err
		}
		rev, err := tx.AddRevision(ctx, store.NewRevision{Kind: string(routeKind), Scope: env, Name: "different", ID: "rte_different", Spec: b, Change: "chg_recreate", At: time.Now()})
		if err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, rev.ID, rev.Revision, nil, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	e.fleetPassed(ctx, nil, "change", nil)
	if got, ok, err := e.FleetRefusalOf(ctx, "app.example.com"); ok || err != nil {
		t.Errorf("a domain made again inherited an old rollback's refusal: %+v, err %v", got, err)
	}
	var kept map[string]FleetRefusal
	if err := db.View(ctx, func(tx *store.Tx) (err error) { kept, err = readRefusals(ctx, tx); return err }); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 0 {
		t.Errorf("the refusal was hidden, not purged: %+v", kept)
	}
}

// A refusal is known by its domain, the kind of change and the servers it takes
// off, not by its summary: a change with the same words for another domain
// leaves its clock alone, and a kept rollback's goes with the domain's last
// route (the re-check's M7).
func TestARefusalIsKnownByWhatItsOf(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
	ctx := t.Context()
	env := production(t, db)
	servedRoute(t, db, env, "app.example.com")
	servedRoute(t, db, env, "elsewhere.example.com")
	c := store.Change{ID: "chg_one", Summary: "Replace lost replica of web", Actor: SystemActor}
	e.fleetRefused(ctx, c, gaps(4), system, "loss", []string{"srv_A"})
	e.fleetPassed(ctx, &FleetOutage{Touched: []string{"elsewhere.example.com"}}, "loss", []string{"srv_A"})
	if _, ok, err := e.FleetRefusalOf(ctx, "app.example.com"); !ok || err != nil {
		t.Errorf("a change for another domain cleared its clock: %v", err)
	}
	e.fleetPassed(ctx, &FleetOutage{Touched: []string{"app.example.com"}}, "loss", []string{"srv_B"})
	if _, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); !ok {
		t.Error("a change taking another server off cleared its clock")
	}
	e.fleetPassed(ctx, &FleetOutage{Touched: []string{"app.example.com"}}, "loss", []string{"srv_A"})
	if got, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); ok {
		t.Errorf("the same recovery committing left its refusal: %+v", got)
	}
	// A rollback kept web-2 on the domain; its route goes, and so does the refusal.
	e.keptRefusals(ctx, c, gaps(4), []Note{{Names: []string{"app.example.com"}, ServerIDs: []string{"srv_B"}}})
	if _, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); !ok {
		t.Fatal("the kept rollback wasn't recorded")
	}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_delete", Summary: "Delete the route", Actor: "usr_test", State: store.ChangeApplied, CreatedAt: time.Now(), Plan: []byte("{}")}); err != nil {
			return err
		}
		row, err := tx.GetResource(ctx, string(routeKind), env, "app")
		if err != nil {
			return err
		}
		_, err = tx.AddRevision(ctx, store.NewRevision{Kind: string(routeKind), Scope: env, Name: "app", ID: row.ID, Number: row.Revision + 1, Change: "chg_delete", At: time.Now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.fleetPassed(ctx, nil, "change", nil)
	e.fleetRefused(ctx, store.Change{Summary: "Something else", Actor: SystemActor}, gapsOf("elsewhere.example.com", 4), system, "change", nil)
	if got, ok, _ := e.FleetRefusalOf(ctx, "app.example.com"); ok {
		t.Errorf("a kept rollback outlived its domain's last route: %+v", got)
	}
}

// A refusal keeps the gap's code for the panel to word, and one stored before it
// was kept still reads back, with its message alone.
func TestARefusalKeepsItsGapsCode(t *testing.T) {
	e, _, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
	ctx := t.Context()
	env := production(t, db)
	servedRoute(t, db, env, "app.example.com")
	out := gaps(4)
	out.Gaps[0].Reason, out.Gaps[0].Address, out.Gaps[0].Until = "dns_cached", "203.0.113.9", 1_700_000_000_000
	e.fleetRefused(ctx, store.Change{ID: "chg_one", Summary: "Drain srv_A", Actor: SystemActor}, out, system, "drain", []string{"srv_A"})
	got, ok, err := e.FleetRefusalOf(ctx, "app.example.com")
	if err != nil || !ok || got.Reason != "dns_cached" || got.Address != "203.0.113.9" || got.Until != 1_700_000_000_000 {
		t.Fatalf("the gap's code was lost: %+v, %v, %v", got, ok, err)
	}
	old := `{"x":{"Summary":"Drain srv_A","Change":"chg_old","Domain":"app.example.com","Family":4,"Message":"No other server is shown.","Since":"2026-01-01T00:00:00Z","Last":"2026-01-01T00:00:00Z","ServerIDs":["srv_A"],"Routes":null}}`
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, fleetRefusalsSetting, []byte(old)) }); err != nil {
		t.Fatal(err)
	}
	var m map[string]FleetRefusal
	if err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = readRefusals(ctx, tx); return }); err != nil {
		t.Fatal(err)
	}
	if r := m["x"]; r.Message != "No other server is shown." || r.Reason != "" || r.Family != 4 {
		t.Errorf("an older refusal read back as %+v", r)
	}
}

// New labels on a server reach the guard, as they decide whether it may be a
// Hetzner entry's target (the re-check's M6).
func TestARelabelReachesTheGuard(t *testing.T) {
	it := item{
		ref:     resource.Ref{Kind: hostKind, Scope: "srv_A", Name: "host"},
		current: &resourcev1.ServerHost{Labels: map[string]string{"pool": "web"}},
		spec:    &resourcev1.ServerHost{Labels: map[string]string{"pool": "other"}},
	}
	if !it.changes() {
		t.Fatal("the relabel isn't a change")
	}
	if len(fleetEdits([]item{it})) == 0 {
		t.Error("taking a server out of a pool never reaches the guard")
	}
}

func TestAcceptedEntryOutageIsScopedToDomainAndIPv4(t *testing.T) {
	const domain = "shop.example.com"
	for _, accepted := range []bool{false, true} {
		b, err := json.Marshal(Progress{AcceptedFleetOutage: accepted})
		if err != nil {
			t.Fatal(err)
		}
		progress, err := decodeProgress(b)
		if err != nil || resumed(progress, &Plan{}, nil, time.Now()).AcceptedFleetOutage != accepted {
			t.Fatal(progress, err)
		}
	}
	for _, out := range []*FleetOutage{nil, {}, {Gaps: []FleetGap{{Domain: domain, Family: 6}, {Domain: "elsewhere.example.com", Family: 4}}}} {
		if out.includesIPv4Gap(domain) {
			t.Fatal("unreviewed IPv4 outage", out)
		}
	}
	if !(&FleetOutage{Gaps: []FleetGap{{Domain: domain, Family: 4}}}).includesIPv4Gap(domain) {
		t.Fatal("reviewed IPv4 outage ignored")
	}
}
