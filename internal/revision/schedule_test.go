// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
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
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// setupFleet is setup with servers' hosts known, so they take labels and cordons,
// and each server's load as given: its free memory, as a share (ADR 0118).
func setupFleet(t *testing.T, b store.Backend, free map[string]float64) (*Engine, fleet, *store.DB) {
	t.Helper()
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range free {
			if !yield(id) {
				return
			}
		}
	})
	_, f, db, _ := setupAt(t, b, ids...)
	kinds := testKinds().With(&host.Driver{}, &route.Driver{})
	ok := &hostsDo{unit: func(context.Context, string) error { return nil }}
	for id, s := range f {
		local := s.agent.(resource.Local)
		local.Drivers = local.Drivers.With(&host.Driver{Units: fakeUnits{id, ok}})
		s.agent = asServer{Agent: local, kinds: kinds}
	}
	return fleetEngine(db, f, free), f, db
}

// fleetEngine is an engine over the fleet f, reading each server's free memory as
// free says, as a control plane that starts again makes one.
func fleetEngine(db *store.DB, f fleet, free map[string]float64) *Engine {
	kinds := testKinds().With(&host.Driver{}, &route.Driver{})
	e := New(db, kinds, f, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler))
	e.SetLive(func() map[string]Live {
		out := map[string]Live{}
		for id, m := range free {
			out[id] = Live{Connected: true, Known: true, MemoryFree: m, CPUFree: 0.5}
		}
		return out
	})
	return e
}

// stopFirst is an agent whose service replaces stop first, as one that publishes a
// port on its server does, so the gate's stop-first cases reach it (the review's N11).
type stopFirst struct{ resource.Agent }

func (a stopFirst) Plan(ctx context.Context, desired []resource.Desired) ([]resource.Step, error) {
	steps, err := a.Agent.Plan(ctx, desired)
	for i := range steps {
		if steps[i].Ref.Kind == serviceKind && steps[i].Action == resource.ActionReplace {
			r := resource.RolloutPlan{}
			if steps[i].Rollout != nil {
				r = *steps[i].Rollout
			}
			r.Rolling = false
			steps[i].Rollout = &r
		}
	}
	return steps, err
}

// asServer is an agent that's given what its server sees of each spec, as the
// control plane's stream to a real one gives it (agentapi): nothing only the
// control plane keeps, such as a service's placement.
type asServer struct {
	resource.Agent
	kinds *resource.Registry
}

func (a asServer) Plan(ctx context.Context, desired []resource.Desired) ([]resource.Step, error) {
	out := slices.Clone(desired)
	for i := range out {
		out[i].Spec = a.kinds.OnServer(out[i].Ref.Kind, out[i].Spec)
	}
	return a.Agent.Plan(ctx, out)
}

func (a asServer) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	return a.Agent.Apply(ctx, step, a.kinds.OnServer(step.Ref.Kind, desired))
}

// scaled is web in env, asking for replicas where selector says.
func scaled(env string, replicas int32, selector string) Edit {
	ed := app(env, "web:1")
	ed.Spec.(*resourcev1.Service).Placement = &resourcev1.Placement{Replicas: replicas, Selector: selector}
	ed.SetsPlacement = true
	return ed
}

func placedOn(t *testing.T, db *store.DB, ref resource.Ref) []string {
	t.Helper()
	var out []string
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(ref.Kind), ref.Scope, ref.Name)
		if err != nil {
			t.Fatal(err)
		}
		out, err = tx.Placement(t.Context(), r.ID, r.Revision)
		slices.Sort(out)
		return err
	})
	return out
}

func noteOf(p *Plan, reason string) string {
	for i := range p.Notes {
		if n := &p.Notes[i]; n.Reason == reason {
			return n.Message
		}
	}
	return ""
}

func labelled(server string, labels map[string]string) Edit {
	return Edit{Ref: resource.Ref{Kind: host.Kind, Scope: server, Name: host.Name}, Spec: &resourcev1.ServerHost{Labels: labels}}
}

// A placement spreads a service's replicas one to a server, the most free memory
// first, says why for each, keeps them where they run as it scales up, and takes
// the busiest off first as it scales down.
func TestScaleSpreadsAndSaysWhy(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.2, "srv_B": 0.6, "srv_C": 0.41, "srv_D": 0.9})
		env := production(t, db)
		p := propose(t, e, "Run web on 2", scaled(env, 2, ""))
		want := "web runs on srv_D: no replica of web yet, 90% memory free, 50% CPU free; runs on srv_B: no replica of web yet, 60% memory free, 50% CPU free"
		if got := noteOf(p, "placement"); got != want {
			t.Errorf("the plan says\n%q\nwant\n%q", got, want)
		}
		apply(t, e, p)
		ref := scaled(env, 2, "").Ref
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_B", "srv_D"}) {
			t.Fatalf("web runs on %v", got)
		}
		if running(t, f["srv_D"], ref) != "web:1" || running(t, f["srv_A"], ref) != "" {
			t.Error("the replicas don't run where they were placed")
		}

		// Up to 3 keeps both and adds the next.
		p = propose(t, e, "Scale web to 3", scaled(env, 3, ""))
		if got := noteOf(p, "placement"); !strings.HasPrefix(got, "web runs on srv_C: ") || strings.Contains(got, "srv_D") {
			t.Errorf("scaling up says %q", got)
		}
		apply(t, e, p)
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_B", "srv_C", "srv_D"}) {
			t.Fatalf("web runs on %v", got)
		}

		// A deploy that leaves the placement out keeps it, and places nothing.
		p = propose(t, e, "Deploy web:2", app(env, "web:2"))
		if noteOf(p, "placement") != "" {
			t.Errorf("a deploy moved replicas: %+v", p.Notes)
		}
		apply(t, e, p)
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_B", "srv_C", "srv_D"}) {
			t.Fatalf("after a deploy web runs on %v", got)
		}

		// Down to 1 takes the busiest off first.
		p = propose(t, e, "Scale web to 1", scaled(env, 1, ""))
		if got := noteOf(p, "placement"); !strings.Contains(got, "leaves srv_B: fewer replicas asked") || !strings.Contains(got, "leaves srv_C: fewer replicas asked, and it's the busiest: 41% memory free") {
			t.Errorf("scaling down says %q", got)
		}
		apply(t, e, p)
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_D"}) {
			t.Fatalf("web runs on %v", got)
		}
		if running(t, f["srv_C"], ref) != "" {
			t.Error("a replica scaled away still runs")
		}
	})
}

// What the fleet can't hold is refused with what may and what may not, and a service
// that keeps data on its server stays there; a pool keeps to its servers.
func TestScaleRefusalsAndPools(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.5, "srv_B": 0.5, "srv_C": 0.9})
		env := production(t, db)
		refuseProposal(t, e, "Run web on 4", ErrInvalid, "web asks for 4 replicas, one on each server, and 3 servers may take one, so it can't run 4. Ask for 3, or add a server", scaled(env, 4, ""))

		apply(t, e, propose(t, e, "Pool web", labelled("srv_A", map[string]string{"pool": "web"}), labelled("srv_B", map[string]string{"pool": "web"})))
		p := propose(t, e, "Run web in pool:web", scaled(env, 2, "pool:web"))
		apply(t, e, p)
		if got := placedOn(t, db, scaled(env, 1, "").Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("web in pool:web runs on %v", got)
		}
		refuseProposal(t, e, "Run web on 3 in pool:web", ErrInvalid, "(srv_C is not in pool:web)", scaled(env, 3, "pool:web"))

		data := scaled(env, 2, "")
		data.Ref.Name = "db"
		data.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
		refuseProposal(t, e, "Run db on 2", ErrInvalid, "db mounts /srv/db from its server, so it stays where it runs", data)
	})
}

// Cordoning takes a server out of what the scheduler places on, and taking it back
// lets it place there again; each is a change of the host alone.
func TestCordonKeepsWhatRunsAndPlacesNothingNew(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on 1", scaled(env, 1, "")))
		ref := scaled(env, 1, "").Ref
		p, err := e.Cordon(t.Context(), []string{"srv_A"}, true, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if p.Summary != "Cordon srv_A" || len(p.Steps()) != 0 {
			t.Errorf("the cordon plans %q with steps %+v", p.Summary, p.Steps())
		}
		apply(t, e, p)
		if _, err := e.Cordon(t.Context(), []string{"srv_A"}, true, "", By{Actor: "usr_test"}); !errors.Is(err, ErrInvalid) {
			t.Errorf("cordoning it again: %v", err)
		}
		// What runs there stays; what's new goes elsewhere.
		p = propose(t, e, "Scale web to 2", scaled(env, 2, ""))
		apply(t, e, p)
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("with srv_A cordoned, web runs on %v", got)
		}
		p, err = e.Cordon(t.Context(), []string{"srv_A"}, false, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if p.Summary != "Uncordon srv_A" {
			t.Errorf("taking it back is %q", p.Summary)
		}
		apply(t, e, p)
		var cordoned bool
		_ = db.View(t.Context(), func(tx *store.Tx) error {
			hosts, err := e.hostsOf(t.Context(), tx)
			cordoned = hosts["srv_A"].GetCordoned()
			return err
		})
		if cordoned {
			t.Error("srv_A is still cordoned")
		}
	})
}

// Draining moves each replica off the server, the new one first, cordons it, says
// what stays and why, and is undone by moving them back.
func TestDrainMovesReplicasAndLeavesData(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on 2", scaled(env, 2, "")))
		ref := scaled(env, 1, "").Ref
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("web runs on %v", got)
		}
		// A pinned app moves too, and one that keeps data stays.
		pinned := named("api", env, "api:1", "srv_B")
		data := named("db", env, "db:1", "srv_B")
		data.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
		apply(t, e, propose(t, e, "Run api and db", pinned, data))

		p, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if p.Summary != "Drain srv_B" || !slices.Equal(p.Drains, []string{"srv_B"}) {
			t.Errorf("the drain is %q, draining %v", p.Summary, p.Drains)
		}
		if got := noteOf(p, "drain_stays"); !strings.Contains(got, "db mounts /srv/db from its server") {
			t.Errorf("what stays says %q", got)
		}
		if !hasNote(p, "placement", "web runs on srv_C") || !hasNote(p, "placement", "leaves srv_B: draining") {
			t.Errorf("the plan's notes: %+v", p.Notes)
		}
		// The new replicas come first, then the old ones go.
		var order []string
		for _, sp := range p.Servers {
			for _, st := range sp.Steps {
				order = append(order, sp.Server+":"+st.Ref.Name+":"+st.Action.String())
			}
		}
		apply(t, e, p)
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_A", "srv_C"}) {
			t.Errorf("after the drain web runs on %v (steps %v)", got, order)
		}
		if got := placedOn(t, db, pinned.Ref); !slices.Equal(got, []string{"srv_A"}) && !slices.Equal(got, []string{"srv_C"}) {
			t.Errorf("after the drain api runs on %v", got)
		}
		if got := placedOn(t, db, data.Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Errorf("db moved: %v", got)
		}
		if running(t, f["srv_B"], ref) != "" || running(t, f["srv_B"], data.Ref) != "db:1" {
			t.Error("srv_B still runs web, or db stopped")
		}
		// A replica can't go back to a server that's cordoned, and nothing else
		// moves there.
		refuseProposal(t, e, "Run web on 3", ErrInvalid, "srv_B is cordoned", scaled(env, 3, ""))

		undo, err := e.Undo(t.Context(), p.Change, By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, undo)
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Errorf("after undoing the drain web runs on %v", got)
		}
	})
}

// A drain that can't place a replica says what's left and why, and moves the rest.
func TestADrainThatCantFinish(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on 2", scaled(env, 2, "")))
		p, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if got := noteOf(p, "drain_stuck"); !strings.Contains(got, "Left on srv_B: web, as no other server may take it") {
			t.Errorf("what's left says %q", got)
		}
		apply(t, e, p)
		if got := placedOn(t, db, scaled(env, 1, "").Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Errorf("web runs on %v", got)
		}
		if _, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "nothing to drain") {
			t.Errorf("draining it again: %v", err)
		}
	})
}

// A new revision rolls out one replica at a time, and a replica that fails rolls
// every one back to what ran.
func TestReplicasRollOutOneAtATimeAndRollBack(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on 3", scaled(env, 3, "")))
		ref := scaled(env, 1, "").Ref
		f["srv_B"].docker.Broken = map[string]bool{"web:2": true}
		p := propose(t, e, "Deploy web:2", app(env, "web:2"))
		if err := e.Apply(t.Context(), p.Change); err == nil {
			t.Fatal("a deploy whose replica fails applied")
		}
		e.Wait()
		for _, s := range []string{"srv_A", "srv_B", "srv_C"} {
			if got := running(t, f[s], ref); got != "web:1" {
				t.Errorf("after the rollback %s runs %q", s, got)
			}
		}
	})
}

// The gate, in one rule (ADR 0118, the review's H1, H2, M3 and the re-check's N5,
// N6, N10, N11): a step is refused when, after it, no replica would be healthy,
// counting each on its latest observation, heard since the step began, a replica
// this run built while nothing unhealthy is heard of it since, and protecting one
// nobody can say of; never counting one the change deletes.
func TestTheGateProtectsHealthyReplicas(t *testing.T) {
	type sick map[string]bool
	cases := []struct {
		name      string
		on        []string // where web runs first, pinned
		stopFirst bool     // a replace stops first
		sick      sick     // replicas the hub hears unhealthy, while they run web:1
		fixed     string   // an image that runs healthy where web:1 was sick
		unheard   sick     // replicas the hub last heard from before the step
		unknown   sick     // replicas the hub hasn't heard of at all
		edit      func(env string) Edit
		refused   string
		after     map[string]string // what each server runs after
	}{
		{
			name: "a scale down never leaves only the unhealthy replica",
			on:   []string{"srv_A", "srv_B", "srv_C"}, sick: sick{"srv_C": true},
			edit:    func(env string) Edit { return app(env, "web:1", "srv_C") },
			refused: "this takes down a replica of web that may be healthy",
			after:   map[string]string{"srv_A": "web:1", "srv_B": "web:1", "srv_C": "web:1"},
		},
		{
			name:  "deleting the service across servers isn't held",
			on:    []string{"srv_A", "srv_B"},
			edit:  func(env string) Edit { return del(app(env, "web:1").Ref.Kind, env, "web") },
			after: map[string]string{"srv_A": "", "srv_B": ""},
		},
		{
			name: "an app with no healthy replica moves",
			on:   []string{"srv_A", "srv_B"}, sick: sick{"srv_A": true, "srv_B": true},
			edit:  func(env string) Edit { return app(env, "web:1", "srv_A") },
			after: map[string]string{"srv_A": "web:1", "srv_B": ""},
		},
		{
			name: "a replica that isn't healthy goes",
			on:   []string{"srv_A", "srv_B"}, sick: sick{"srv_B": true},
			edit:  func(env string) Edit { return app(env, "web:1", "srv_A") },
			after: map[string]string{"srv_A": "web:1", "srv_B": ""},
		},
		{
			name: "a stop-first deploy over replicas none of which is healthy goes",
			on:   []string{"srv_A", "srv_B"}, stopFirst: true, sick: sick{"srv_A": true, "srv_B": true},
			edit:  func(env string) Edit { return app(env, "web:2", "srv_A", "srv_B") },
			after: map[string]string{"srv_A": "web:2", "srv_B": "web:2"},
		},
		{
			name: "a stop-first deploy over healthy replicas goes one at a time",
			on:   []string{"srv_A", "srv_B"}, stopFirst: true,
			edit:  func(env string) Edit { return app(env, "web:2", "srv_A", "srv_B") },
			after: map[string]string{"srv_A": "web:2", "srv_B": "web:2"},
		},
		{
			name: "a stop-first replace beside a replica deleted after it goes (S3)",
			on:   []string{"srv_A", "srv_B"}, stopFirst: true,
			edit:  func(env string) Edit { return app(env, "web:2", "srv_B") },
			after: map[string]string{"srv_A": "", "srv_B": "web:2"},
		},
		{
			name: "a stop-first fix replaces the broken replica first (S4)",
			on:   []string{"srv_A", "srv_B"}, stopFirst: true, sick: sick{"srv_A": true}, fixed: "web:2",
			edit:  func(env string) Edit { return app(env, "web:2", "srv_A", "srv_B") },
			after: map[string]string{"srv_A": "web:2", "srv_B": "web:2"},
		},
		{
			name:  "a new replica this change built counts once heard healthy since its build",
			on:    []string{"srv_A"},
			edit:  func(env string) Edit { return app(env, "web:1", "srv_B") },
			after: map[string]string{"srv_A": "", "srv_B": "web:1"},
		},
		{
			name: "a new replica whose agent drops after its build doesn't count (N15)",
			on:   []string{"srv_A"}, unknown: sick{"srv_B": true},
			edit:    func(env string) Edit { return app(env, "web:1", "srv_B") },
			refused: "none of those it keeps was heard healthy",
			after:   map[string]string{"srv_A": "web:1", "srv_B": ""},
		},
		{
			name: "a new replica heard unhealthy since its build doesn't count (N5)",
			on:   []string{"srv_A"}, sick: sick{"srv_B": true},
			edit:    func(env string) Edit { return app(env, "web:1", "srv_B") },
			refused: "none of those it keeps was heard healthy",
			after:   map[string]string{"srv_A": "web:1", "srv_B": ""},
		},
		{
			name: "a replica nobody can say of is protected (N6)",
			on:   []string{"srv_A", "srv_C"}, sick: sick{"srv_C": true}, unknown: sick{"srv_A": true},
			edit:    func(env string) Edit { return app(env, "web:1", "srv_C") },
			refused: "this takes down a replica of web that may be healthy",
			after:   map[string]string{"srv_A": "web:1", "srv_C": "web:1"},
		},
		{
			name: "a replica last heard from before the step doesn't count",
			on:   []string{"srv_A", "srv_B"}, unheard: sick{"srv_B": true},
			edit:    func(env string) Edit { return app(env, "web:1", "srv_B") },
			refused: "none of those it keeps was heard healthy",
			after:   map[string]string{"srv_A": "web:1", "srv_B": "web:1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
				e.gateWait = 50 * time.Millisecond
				if tc.stopFirst {
					for _, s := range f {
						s.agent = stopFirst{s.agent}
					}
				}
				env := production(t, db)
				first := app(env, "web:1", tc.on...)
				apply(t, e, propose(t, e, "Run web", first))
				ref := first.Ref
				var asked []string
				var mu sync.Mutex
				e.SetReplicaHealth(func(r resource.Ref, server string) (ReplicaState, time.Time) {
					mu.Lock()
					asked = append(asked, server)
					mu.Unlock()
					// What the hub hears, which lags behind what runs: a deleted replica
					// may still read healthy for a moment, as the review's scratch test had.
					switch {
					case r != ref:
						return ReplicaUnknown, time.Time{}
					case tc.unknown[server]:
						// As the hub reads an agent that dropped: last heard a while ago.
						return ReplicaUnknown, time.Now().Add(-time.Minute)
					case tc.sick[server] && (tc.fixed == "" || running(t, f[server], ref) != tc.fixed):
						return ReplicaUnhealthy, time.Now()
					case tc.unheard[server]:
						return ReplicaHealthy, time.Now().Add(-time.Minute)
					}
					return ReplicaHealthy, time.Now()
				})
				err := e.Apply(t.Context(), propose(t, e, tc.name, tc.edit(env)).Change)
				e.Wait()
				switch {
				case tc.refused == "" && err != nil:
					t.Fatalf("refused: %v", err)
				case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
					t.Fatalf("applied as %v, want refused saying %q", err, tc.refused)
				}
				for s, want := range tc.after {
					if got := running(t, f[s], ref); got != want {
						t.Errorf("%s runs %q, want %q (asked %v)", s, got, want, asked)
					}
				}
				// A stop-first replace reaches the gate, which asks the hub (N11).
				mu.Lock()
				defer mu.Unlock()
				if tc.stopFirst && len(asked) == 0 {
					t.Error("no step asked the gate")
				}
			})
		})
	}
}

// A service whose data is on its server stays there, however it keeps it: a
// database's image without a mount, an image that declares a VOLUME, or an image
// whose config can't be read (the review's H3). A drain lists it, and a scale that
// would add or move a replica of it is refused.
func TestStatefulWithoutAMount(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		e.SetImageVolumes(func(_ context.Context, _ resource.Ref, _ []string, image string) ([]string, bool) {
			switch image {
			case "acme/queue:1":
				return []string{"/var/lib/queue"}, true
			case "private.example.com/app:1":
				return nil, false
			}
			return nil, true
		})
		env := production(t, db)
		pg := named("pg", env, "postgres:17", "srv_B")
		queue := named("queue", env, "acme/queue:1", "srv_B")
		hidden := named("hidden", env, "private.example.com/app:1", "srv_B")
		web := named("web", env, "nginx:1.27", "srv_B")
		apply(t, e, propose(t, e, "Run them", pg, queue, hidden, web))

		p, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		stays := noteOf(p, "drain_stays")
		for _, says := range []string{
			"pg runs PostgreSQL, which keeps its data on its server",
			"queue keeps data at /var/lib/queue, in a volume its image declares, on its server",
			"Dockwell can't tell whether hidden keeps data, as private.example.com/app:1's config couldn't be read",
		} {
			if !strings.Contains(stays, says) {
				t.Errorf("what stays says %q, want %q", stays, says)
			}
		}
		apply(t, e, p)
		for _, ed := range []Edit{pg, queue, hidden} {
			if got := placedOn(t, db, ed.Ref); !slices.Equal(got, []string{"srv_B"}) {
				t.Errorf("%s moved to %v", ed.Ref.Name, got)
			}
		}
		if running(t, f["srv_B"], web.Ref) != "" {
			t.Error("web stayed on the drained server")
		}

		scaled := named("pg", env, "postgres:17")
		scaled.Spec.(*resourcev1.Service).Placement = &resourcev1.Placement{Replicas: 2}
		scaled.SetsPlacement = true
		refuseProposal(t, e, "Scale pg to 2", ErrInvalid, "pg runs PostgreSQL, which keeps its data on its server, so it stays where it runs", scaled)
	})
}

// A plan made before a cordon or another drain can't put a replica there as it
// applies, and two changes that move one service can't both apply (the review's M1).
func TestApplyChecksWhereReplicasGoAgain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on 1", scaled(env, 1, "")))
		ref := scaled(env, 1, "").Ref
		late := propose(t, e, "Scale web to 2", scaled(env, 2, "")) // picks srv_B
		cordon, err := e.Cordon(t.Context(), []string{"srv_B"}, true, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, cordon)
		err = e.Apply(t.Context(), late.Change)
		if !errors.Is(err, ErrStale) || !strings.Contains(err.Error(), "srv_B was cordoned after this was planned, so web can't get a new replica there") {
			t.Fatalf("a scale planned before the cordon applied as %v", err)
		}
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Errorf("web runs on %v", got)
		}

		// Two drains that move web: the second, planned beside the first, says which
		// change holds it.
		apply(t, e, mustCordon(t, e, "srv_B", false))
		apply(t, e, propose(t, e, "Scale web to 2", scaled(env, 2, "")))
		first, err := e.Drain(t.Context(), []string{"srv_A"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		second, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, first)
		err = e.Apply(t.Context(), second.Change)
		if err == nil || !strings.Contains(err.Error(), first.Change) {
			t.Fatalf("the second drain applied as %v, want it to name %s", err, first.Change)
		}
	})
}

func mustCordon(t *testing.T, e *Engine, server string, cordon bool) *Plan {
	t.Helper()
	p, err := e.Cordon(t.Context(), []string{server}, cordon, "", By{Actor: "usr_test"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Draining a server that's away brings its replica up elsewhere, and takes the old
// one off once the server is back, rolling nothing back (the review's L5). A pinned
// service's plan says its pin changes (decision 7).
func TestDrainingAServerThatsAway(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5})
		env := production(t, db)
		web := app(env, "web:1", "srv_B")
		apply(t, e, propose(t, e, "Run web on srv_B", web))
		f["srv_B"].online.Store(false)
		p, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if got := noteOf(p, "pin_changes"); got != "web's pin changes from srv_B to srv_A: it runs there from now on" {
			t.Errorf("the pin note says %q", got)
		}
		// It applies, and waits for srv_B to take web off it.
		if err := e.Apply(t.Context(), p.Change); !errors.Is(err, ErrPending) {
			t.Fatalf("draining a server that's away: %v", err)
		}
		e.Wait()
		if running(t, f["srv_A"], web.Ref) != "web:1" {
			t.Fatal("web didn't come up on srv_A")
		}
		if running(t, f["srv_B"], web.Ref) != "web:1" {
			t.Fatal("web went from a server that's away")
		}
		var state string
		_ = db.View(t.Context(), func(tx *store.Tx) error {
			c, err := tx.GetChange(t.Context(), p.Change)
			state = c.State
			return err
		})
		if state != store.ChangeApplying {
			t.Fatalf("the drain is %s while srv_B is away, want it waiting", state)
		}
		f["srv_B"].online.Store(true)
		if err := e.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		if running(t, f["srv_B"], web.Ref) != "" || running(t, f["srv_A"], web.Ref) != "web:1" {
			t.Errorf("once srv_B is back, srv_B runs %q and srv_A %q", running(t, f["srv_B"], web.Ref), running(t, f["srv_A"], web.Ref))
		}
	})
}

// A reboot that drains first moves only what the scheduler places, without a
// cordon, and leaves a pinned service where it's pinned, saying so (the review's L6).
func TestARebootsDrainKeepsPins(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run them", scaled(env, 2, ""), named("api", env, "api:1", "srv_A")))
		var edits []Edit
		var notes []Note
		if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
			edits, notes, err = e.DrainEdits(t.Context(), tx, []string{"srv_A"}, true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(edits) != 1 || edits[0].Ref.Name != "web" {
			t.Errorf("a reboot's drain edits %+v", edits)
		}
		if !slices.ContainsFunc(notes, func(n Note) bool {
			return n.Reason == "drain_pinned" && strings.HasPrefix(n.Message, "api is pinned to srv_A, so it stays there and is down while that reboots")
		}) {
			t.Errorf("the notes: %+v", notes)
		}
	})
}

// A deploy while a drain waits on a server that's away doesn't strand the old
// replica there: once the server is back, the drain takes off whatever version of
// the service runs there that the latest placement doesn't have (the re-check's N8).
func TestADeployWhileADrainWaits(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5})
		env := production(t, db)
		web := app(env, "web:1", "srv_B")
		apply(t, e, propose(t, e, "Run web on srv_B", web))
		f["srv_B"].online.Store(false)
		drain, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Apply(t.Context(), drain.Change); !errors.Is(err, ErrPending) {
			t.Fatalf("the drain applied as %v", err)
		}
		e.Wait()
		apply(t, e, propose(t, e, "Deploy web:2", app(env, "web:2")))
		if running(t, f["srv_A"], web.Ref) != "web:2" {
			t.Fatal("the deploy didn't reach srv_A")
		}
		f["srv_B"].online.Store(true)
		if err := e.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		if got := running(t, f["srv_B"], web.Ref); got != "" {
			t.Errorf("once srv_B is back it still runs %q", got)
		}
		if c := stored(t, db, drain.Change); c.State != store.ChangeApplied {
			t.Errorf("the drain is %s", c.State)
		}
	})
}

// A drain doesn't apply over a replica placed on its server since it was planned,
// which it would leave on a cordoned server (the re-check's N12).
func TestADrainSeesWhatCameSince(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on srv_A", app(env, "web:1", "srv_A")))
		drain, err := e.Drain(t.Context(), []string{"srv_A"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, propose(t, e, "Run api on srv_A", named("api", env, "api:1", "srv_A")))
		err = e.Apply(t.Context(), drain.Change)
		if !errors.Is(err, ErrStale) || !strings.Contains(err.Error(), "api was placed on srv_A after this drain was planned") {
			t.Fatalf("the drain applied as %v", err)
		}
	})
}

// A control plane that stops partway through a drain resumes it, with the drain's
// own order kept, and the service ends healthy somewhere (the re-check's N9).
func TestADrainResumesAfterARestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		free := map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2}
		e, f, db := setupFleet(t, b, free)
		env := production(t, db)
		web := app(env, "web:1", "srv_C")
		apply(t, e, propose(t, e, "Run web on srv_C", web))
		plain := f["srv_A"].agent
		started := make(chan struct{}, 1)
		f["srv_A"].agent = hooked{Agent: plain, apply: func(ctx context.Context, _ resource.Step, _ proto.Message) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}}
		drain, err := e.Drain(t.Context(), []string{"srv_C"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Start(t.Context(), drain.Change, By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}
		<-started
		grace, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := e.Stop(grace); err != nil {
			t.Fatalf("Stop = %v", err)
		}
		f["srv_A"].agent = plain
		next := fleetEngine(db, f, free)
		if err := next.Resume(t.Context()); err != nil {
			t.Fatalf("Resume = %v", err)
		}
		next.Wait()
		c := stored(t, db, drain.Change)
		if c.State != store.ChangeApplied {
			t.Fatalf("after the resume the drain is %s", c.State)
		}
		if p, err := DecodePlan(c.Plan); err != nil || !slices.Equal(p.Drains, []string{"srv_C"}) {
			t.Errorf("the resumed plan drains %v (%v)", p.Drains, err)
		}
		if running(t, f["srv_A"], web.Ref) != "web:1" || running(t, f["srv_C"], web.Ref) != "" {
			t.Errorf("after the resume srv_A runs %q and srv_C %q", running(t, f["srv_A"], web.Ref), running(t, f["srv_C"], web.Ref))
		}
	})
}

// A control plane that stops partway through a drain before a host step in waves,
// as a reboot's, resumes it with the new replicas' steps and the drain's order, and
// the service ends healthy on servers the waves don't touch (the re-check's N9).
func TestADrainBeforeAHostStepResumesAfterARestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		free := map[string]float64{"srv_A": 0.9, "srv_B": 0.8, "srv_C": 0.5, "srv_D": 0.4}
		e, f, db := setupFleet(t, b, free)
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on srv_A and srv_B", scaled(env, 2, "")))
		ref := scaled(env, 2, "").Ref
		if got := placedOn(t, db, ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("web runs on %v", got)
		}
		var edits []Edit
		var notes []Note
		if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
			edits, notes, err = e.DrainEdits(t.Context(), tx, []string{"srv_A", "srv_B"}, true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		edits = append(edits, restartNginx("srv_A"), restartNginx("srv_B"))
		// The second new replica's build is cut short by the stop.
		plain := f["srv_D"].agent
		started := make(chan struct{}, 1)
		f["srv_D"].agent = hooked{Agent: plain, apply: func(ctx context.Context, _ resource.Step, _ proto.Message) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}}
		p, err := e.Propose(t.Context(), Proposal{
			Summary: "Restart nginx, draining first", Actor: "usr_test", Edits: edits, Notes: notes,
			Rollout: &Rollout{Servers: []string{"srv_A", "srv_B"}, Canary: true, Batch: 1}, Drains: []string{"srv_A", "srv_B"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Start(t.Context(), p.Change, By{Actor: "usr_test"}); err != nil {
			t.Fatal(err)
		}
		<-started
		grace, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := e.Stop(grace); err != nil {
			t.Fatalf("Stop = %v", err)
		}
		f["srv_D"].agent = plain
		next := fleetEngine(db, f, free)
		if err := next.Resume(t.Context()); err != nil {
			t.Fatalf("Resume = %v", err)
		}
		next.Wait()
		if c := stored(t, db, p.Change); c.State != store.ChangeApplied {
			t.Fatalf("after the resume the change is %s: %s", c.State, c.Error)
		}
		for s, want := range map[string]string{"srv_A": "", "srv_B": "", "srv_C": "web:1", "srv_D": "web:1"} {
			if got := running(t, f[s], ref); got != want {
				t.Errorf("after the resume %s runs %q, want %q", s, got, want)
			}
		}
	})
}

// A new service asked for several replicas reads its image as it's planned, outside
// the plan's transaction, and runs on them when it keeps no data; one whose image
// nobody can read stays to one (the re-check's N7 and N14).
func TestANewServiceReadsItsImageOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		var reads atomic.Int32
		e.SetImageVolumes(func(_ context.Context, _ resource.Ref, _ []string, image string) ([]string, bool) {
			reads.Add(1)
			return nil, image != "private.example.com/app:1"
		})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on 3", scaled(env, 3, "")))
		if got := placedOn(t, db, scaled(env, 1, "").Ref); len(got) != 3 {
			t.Errorf("web runs on %v", got)
		}
		if n := reads.Load(); n != 1 {
			t.Errorf("the image was read %d times, want once", n)
		}
		hidden := scaled(env, 3, "")
		hidden.Ref.Name = "hidden"
		hidden.Spec.(*resourcev1.Service).GetApp().Image = "private.example.com/app:1"
		refuseProposal(t, e, "Run hidden on 3", ErrInvalid, "Dockwell can't tell whether hidden keeps data", hidden)
	})
}

// The gate's wait gives way to the engine stopping: the change is left applying, to
// resume, not failed and rolled back (the re-check's N13).
func TestTheGatesWaitHearsStop(t *testing.T) {
	e, f, db := setupFleet(t, store.SQLite, map[string]float64{"srv_A": 0.9, "srv_B": 0.5})
	e.gateWait = time.Minute
	env := production(t, db)
	web := app(env, "web:1", "srv_A", "srv_B")
	apply(t, e, propose(t, e, "Run web on 2", web))
	asked := make(chan struct{}, 1)
	e.SetReplicaHealth(func(_ resource.Ref, server string) (ReplicaState, time.Time) {
		select {
		case asked <- struct{}{}:
		default:
		}
		// srv_A, which stays, was last heard before the step: the gate waits.
		return ReplicaHealthy, time.Now().Add(-time.Hour)
	})
	p := propose(t, e, "Run web on srv_A alone", app(env, "web:1", "srv_A"))
	if err := e.Start(t.Context(), p.Change, By{Actor: "usr_test"}); err != nil {
		t.Fatal(err)
	}
	<-asked
	grace, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := e.Stop(grace); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if c := stored(t, db, p.Change); c.State != store.ChangeApplying {
		t.Errorf("stopped in the gate's wait, the change is %s", c.State)
	}
	if running(t, f["srv_B"], web.Ref) != "web:1" {
		t.Error("the replica went")
	}
}

// A service deleted while a drain waits on its away server is taken off that server
// once it's back, and no deployment there stays live (the re-check's N8).
func TestADeleteWhileADrainWaits(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5})
		env := production(t, db)
		web := app(env, "web:1", "srv_B")
		apply(t, e, propose(t, e, "Run web on srv_B", web))
		f["srv_B"].online.Store(false)
		drain, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Apply(t.Context(), drain.Change); !errors.Is(err, ErrPending) {
			t.Fatalf("the drain applied as %v", err)
		}
		e.Wait()
		deletion := propose(t, e, "Delete web", del(web.Ref.Kind, env, "web"))
		if !slices.Equal(deletion.Defers, []string{"srv_B"}) {
			t.Errorf("the deletion waits on %v, want srv_B", deletion.Defers)
		}
		if err := e.Apply(t.Context(), deletion.Change); err != nil && !errors.Is(err, ErrPending) {
			t.Fatalf("the deletion applied as %v", err)
		}
		e.Wait()
		if running(t, f["srv_A"], web.Ref) != "" {
			t.Error("web still runs on srv_A")
		}
		f["srv_B"].online.Store(true)
		if err := e.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		if got := running(t, f["srv_B"], web.Ref); got != "" {
			t.Errorf("once srv_B is back it still runs %q", got)
		}
		for _, d := range deployments(t, db, web.Ref) {
			if strings.HasSuffix(d, "=live") || strings.HasSuffix(d, "=pending") {
				t.Errorf("web's deployment %s stays", d)
			}
		}
		for _, id := range []string{drain.Change, deletion.Change} {
			if c := stored(t, db, id); c.State != store.ChangeApplied {
				t.Errorf("%s is %s", id, c.State)
			}
		}
	})
}

// The broken-first order moves whole servers: a replica's replace never goes ahead
// of a step its own server takes first (the re-check's N17).
func TestServersUnhealthyFirstKeepsEachServersOrder(t *testing.T) {
	ref := resource.Ref{Kind: serviceKind, Scope: "env", Name: "web"}
	stop := &resource.RolloutPlan{Rolling: false}
	servers := []ServerPlan{
		{Server: "srv_A", Steps: []resource.Step{{Ref: resource.Ref{Kind: "network", Scope: "env", Name: "net"}, Action: resource.ActionCreate}, {Ref: ref, Action: resource.ActionReplace, Rollout: stop}}},
		{Server: "srv_B", Steps: []resource.Step{{Ref: resource.Ref{Kind: "network", Scope: "env", Name: "net"}, Action: resource.ActionCreate}, {Ref: ref, Action: resource.ActionReplace, Rollout: stop}}},
		{Server: "srv_C", Steps: []resource.Step{{Ref: resource.Ref{Kind: "firewall.rule", Scope: "srv_C", Name: "http"}, Action: resource.ActionCreate}}},
	}
	state := func(_ resource.Ref, s string) ReplicaState {
		if s == "srv_B" {
			return ReplicaUnhealthy
		}
		return ReplicaHealthy
	}
	if got := serversUnhealthyFirst(servers, true, state); !slices.Equal(got, []int{1, 0, 2}) {
		t.Errorf("the order is %v, want srv_B's steps, then srv_A's, with srv_C where it was", got)
	}
	if got := serversUnhealthyFirst(servers, false, state); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("in waves the order is %v, want it as planned", got)
	}
}

// A stop-first fix that changes more than the image, here a container of each
// server's own beside it, goes broken server first with each server's steps in their
// order (the re-check's N17).
func TestAFixThatChangesMoreGoesServerByServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5})
		var mu sync.Mutex
		var applied []string
		for id, s := range f {
			s.agent = hooked{Agent: stopFirst{s.agent}, before: func(st resource.Step) {
				mu.Lock()
				defer mu.Unlock()
				applied = append(applied, id+":"+st.Ref.Name)
			}}
		}
		env := production(t, db)
		web := app(env, "web:1", "srv_A", "srv_B")
		apply(t, e, propose(t, e, "Run web", web))
		e.SetReplicaHealth(func(r resource.Ref, server string) (ReplicaState, time.Time) {
			if server == "srv_B" && running(t, f["srv_B"], web.Ref) == "web:1" {
				return ReplicaUnhealthy, time.Now()
			}
			return ReplicaHealthy, time.Now()
		})
		e.gateWait = 50 * time.Millisecond
		helper := func(server string) Edit {
			ed := onA()
			ed.Ref.Scope, ed.Ref.Name = server, "helper"
			return ed
		}
		mu.Lock()
		applied = nil
		mu.Unlock()
		apply(t, e, propose(t, e, "Fix web, with a helper on each server", helper("srv_A"), helper("srv_B"), app(env, "web:2", "srv_A", "srv_B")))
		mu.Lock()
		defer mu.Unlock()
		want := []string{"srv_B:helper", "srv_B:web", "srv_A:helper", "srv_A:web"}
		if !slices.Equal(applied, want) {
			t.Errorf("the steps went %v, want %v", applied, want)
		}
	})
}

// A deploy that leaves its placement out reads nothing for the scheduler, so an
// image nobody can read never refuses it, even as it places a replica again after a
// server left (the re-check's N19).
func TestADeployReadsNoImageForPlacement(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.5, "srv_C": 0.2})
		env := production(t, db)
		apply(t, e, propose(t, e, "Run web on 2", scaled(env, 2, "")))
		var reads atomic.Int32
		e.SetImageVolumes(func(context.Context, resource.Ref, []string, string) ([]string, bool) {
			reads.Add(1)
			return nil, false
		})
		// A server it runs on leaves the fleet, so the next deploy places one again.
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.RevokeServer(t.Context(), "srv_B", time.Now())
		}); err != nil {
			t.Fatal(err)
		}
		apply(t, e, propose(t, e, "Deploy web:2", app(env, "web:2")))
		if got := placedOn(t, db, scaled(env, 1, "").Ref); !slices.Equal(got, []string{"srv_A", "srv_C"}) {
			t.Errorf("web runs on %v", got)
		}
		if n := reads.Load(); n != 0 {
			t.Errorf("a deploy read the image %d times", n)
		}
	})
}
