// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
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

func (f *fakeProver) Hold(ctx context.Context, _ []FleetEdit, commit func(context.Context, *FleetOutage, func(context.Context, *store.Tx) error) error) error {
	f.mu.Lock()
	f.holds++
	o := f.commit
	f.mu.Unlock()
	return commit(ctx, o, func(context.Context, *store.Tx) error { return nil })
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
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web", scaled(env, 2, "")))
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
		if got := e.FleetRefusals(); len(got) != 0 {
			t.Fatalf("alerted after 29 minutes: %+v", got)
		}
		now = time.Date(2026, 12, 21, 9, 31, 0, 0, time.UTC)
		try()
		got := e.FleetRefusals()
		if len(got) != 1 || got[0].Domain != "app.example.com" || got[0].Family != 4 {
			t.Fatalf("no alert after 31 minutes of refusals: %+v", got)
		}
		// A person's change refused never alerts.
		e.refusals = fleetRefusals{}
		p := propose(t, e, "Scale web down", scaled(env, 1, ""))
		_ = e.ApplyBy(t.Context(), p.Change, By{Actor: "usr_test"})
		now = now.Add(time.Hour)
		if got := e.FleetRefusals(); len(got) != 0 {
			t.Errorf("a person's refused change raised the alert: %+v", got)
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

// fleetRefuses refuses what takes srv_A's replica of web away, and passes the rest,
// as the guard does while srv_A is the only server a domain is served through.
type fleetRefuses struct{ refuse bool }

func (f *fleetRefuses) outage(edits []FleetEdit) *FleetOutage {
	for i := range edits {
		if ed := &edits[i]; f.refuse && slices.Contains(ed.Placed, "srv_A") && !slices.Contains(ed.Servers, "srv_A") {
			return gaps(4)
		}
	}
	return nil
}

func (f *fleetRefuses) Outage(_ context.Context, edits []FleetEdit) (*FleetOutage, error) {
	return f.outage(edits), nil
}

func (f *fleetRefuses) Hold(ctx context.Context, edits []FleetEdit, commit func(context.Context, *FleetOutage, func(context.Context, *store.Tx) error) error) error {
	return commit(ctx, f.outage(edits), func(context.Context, *store.Tx) error { return nil })
}

// A lost replica's recovery that the guard refuses adds its replacement first,
// beside the lost copy, and takes the copy off once the guard lets it (ADR 0147).
func TestARefusedRecoveryAddsItsReplacementFirst(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
		ctx := t.Context()
		env := production(t, db)
		web := scaled(env, 1, "pool:web")
		apply(t, e, propose(t, e, "Pool labels", labelled("srv_A", map[string]string{"pool": "web"}),
			labelled("srv_B", map[string]string{"pool": "web"}), labelled("srv_C", map[string]string{"pool": "web"})))
		apply(t, e, propose(t, e, "Run web", web))
		enable := true
		p, err := e.PlanLossPolicy(ctx, "", "web", &enable, 0, restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, p)
		guard := &fleetRefuses{refuse: true}
		e.SetFleetProver(guard)

		f["srv_A"].online.Store(false)
		now := time.Now()
		seen := map[string]time.Time{"srv_A": now.Add(-10 * time.Minute)}
		useLossClock(e, f, seen, now)
		check := func() {
			t.Helper()
			if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			e.Wait()
		}
		check()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("a refused recovery didn't add its replacement beside the lost copy: %v", got)
		}
		check()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("the lost copy went while the guard refused it: %v", got)
		}
		guard.refuse = false
		check()
		if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Fatalf("the lost copy stayed once the guard let it go: %v", got)
		}
	})
}
