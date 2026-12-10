// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/signinprovider"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestRestoreLostRouteSignInOnAReconnectingIngress(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		e, prod, _, proxies := setupRoutes(t, b, "srv_A", "srv_B")
		addRepairTestProvider(t, e)
		policy := &resourcev1.RouteSignIn{Provider: "ours", Emails: []string{"mira@example.com"}}
		deployed := privateIn(prod, "private", "private.example.com", "/app", &resourcev1.RouteAccess{SignIn: policy})
		deployed.Servers = []string{"srv_A"}
		other := privateIn(prod, "other", "other.example.com", "/app", &resourcev1.RouteAccess{SignIn: policy})
		other.Servers = []string{"srv_A"}
		original := propose(t, e, "Add private routes", deployed, other)
		apply(t, e, original)
		a, peer := proxies["srv_A"], proxies["srv_B"]
		saved := proto.CloneOf(a.routes[deployed.Ref])

		// Record the existing applied fleet deployment directly. This test
		// starts after both ingresses already have their certificates.
		key, fp, err := route.NewSignInKey()
		if err != nil {
			t.Fatal(err)
		}
		saved.Fleet = &resourcev1.RouteFleet{SignInKey: key, SignInKeyFingerprint: fp, AddressSlot: 7}
		encoded, err := resource.Encode(saved)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
			r, err := tx.GetResource(ctx, string(deployed.Ref.Kind), deployed.Ref.Scope, deployed.Ref.Name)
			if err != nil {
				return err
			}
			rev := r.Revision + 1
			it := item{ref: deployed.Ref, sealed: true, spec: saved, encoded: encoded}
			sealed, err := e.stored(ctx, tx.Tx, &it, store.InRevision(r.ID, r.Kind, rev))
			if err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				Kind: r.Kind, Scope: r.Scope, Name: r.Name, ID: r.ID, Number: rev, Spec: sealed, At: e.now(), Change: original.Change, Position: 0,
			}); err != nil {
				return err
			}
			servers := []string{"srv_A", "srv_B"}
			if err := tx.PlaceRevision(ctx, r.ID, rev, servers, e.now()); err != nil {
				return err
			}
			for _, server := range servers {
				if err := tx.SetDeploymentState(ctx, store.Deployment{
					ResourceID: r.ID, Revision: rev, Server: server, State: store.DeploymentLive, UpdatedAt: e.now(),
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		observed := proto.CloneOf(saved)
		observed.Fleet.SignInKey, observed.Fleet.AddressSlot = "", 0
		observed.Access.SignIn = &resourcev1.RouteSignIn{}
		a.routes[deployed.Ref] = observed
		peer.routes[deployed.Ref] = proto.CloneOf(observed)
		a.routes[other.Ref].Access.SignIn = &resourcev1.RouteSignIn{}
		a.routes[other.Ref].Port++
		agents, ok := e.agents.(onDocker)
		if !ok {
			t.Fatal("expected test agents")
		}
		offline := agents["srv_B"]
		delete(agents, "srv_B")

		repair := func(server string) string {
			t.Helper()
			if err := e.RestoreRouteSignIns(ctx, server); err != nil {
				t.Fatal(err)
			}
			var changeID string
			if err := e.db.View(ctx, func(tx *store.Tx) error {
				changes, err := tx.ListChanges(ctx, store.ChangePage{}, 1)
				if err != nil {
					return err
				}
				c, err := tx.GetChange(ctx, changes[0].ID)
				if err != nil {
					return err
				}
				changeID = c.ID
				plan, err := DecodePlan(c.Plan)
				if err != nil {
					return err
				}
				if c.Actor != SystemActor || c.State != store.ChangeApplied || c.Summary != "Restore sign-in for private on "+server ||
					plan.HostAccess() || len(plan.Servers) != 1 || plan.Servers[0].Server != server {
					t.Fatalf("automatic repair recorded %+v", plan)
				}
				step := plan.step(server, deployed.Ref)
				if step == nil || step.Ingress == nil || step.Ingress.Change != resource.IngressRestoresSignIn {
					t.Fatalf("repair step = %+v", step)
				}
				if len(c.Items) != 1 || c.Items[0].Spec != nil || c.Items[0].BaseRevision != plan.Resources[0].Base {
					t.Fatal("a sign-in repair must reference the applied revision without a spec to replay")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return changeID
		}
		repair("srv_A")
		if !proto.Equal(a.routes[deployed.Ref], saved) {
			t.Fatal("the repair did not install the last applied policy")
		}
		if !proto.Equal(a.routes[other.Ref].GetAccess().GetSignIn(), &resourcev1.RouteSignIn{}) {
			t.Fatal("the repair touched a route with a different upstream port")
		}
		if !proto.Equal(peer.routes[deployed.Ref], observed) {
			t.Fatal("the repair touched the offline ingress")
		}
		agents["srv_B"] = offline
		repaired := repair("srv_B")
		if !proto.Equal(peer.routes[deployed.Ref], saved) {
			t.Fatal("the reconnecting peer did not restore its policy")
		}
		// A control restart can leave the repair applying on record. Resume
		// uses the same applied revision and touches only the recorded ingress.
		if err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.SetChangeState(ctx, repaired, store.ChangeApplying, "", time.Time{})
		}); err != nil {
			t.Fatal(err)
		}
		peer.routes[deployed.Ref] = proto.CloneOf(observed)
		a.routes[deployed.Ref] = proto.CloneOf(observed)
		if err := e.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(peer.routes[deployed.Ref], saved) || !proto.Equal(a.routes[deployed.Ref], observed) {
			t.Fatal("the resumed repair did not restore only the affected ingress")
		}
	})
}

func addRepairTestProvider(t *testing.T, e *Engine) {
	t.Helper()
	e.kinds = e.kinds.With(signinprovider.Type{})
	e.sealer = secretstest.Keeper(e.db, e.kinds)
	apply(t, e, propose(t, e, "Add sign-in provider", Edit{
		Ref:  resource.Ref{Kind: signinprovider.Kind, Scope: tree(t, e.db).Organization.ID, Name: "ours"},
		Spec: &resourcev1.SigninProvider{Issuer: "https://auth.example.com", ClientId: "app"},
	}))
}

type failingVerifierAgent struct {
	resource.Agent
	connected time.Time
	attempts  int
	reads     [][]resource.Ref
	full      bool
}

func (a *failingVerifierAgent) Opened() time.Time { return a.connected }

func (a *failingVerifierAgent) Observe(ctx context.Context, refs []resource.Ref) ([]proto.Message, error) {
	a.reads = append(a.reads, append([]resource.Ref(nil), refs...))
	return a.Agent.Observe(ctx, refs)
}

func (a *failingVerifierAgent) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if step.Ingress != nil && step.Ingress.Change == resource.IngressRestoresSignIn {
		a.attempts++
		if a.full {
			return resource.Plainly("The agent's disk is full. Free space in the agent's data directory.", syscall.ENOSPC)
		}
	}
	return a.Agent.Apply(ctx, step, desired)
}

func TestSignInRepairBacksOffAndKeepsOneFailureInActivity(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		const server = "srv_A"
		ctx := t.Context()
		e, prod, _, proxies := setupRoutes(t, backend, server)
		addRepairTestProvider(t, e)
		policy := &resourcev1.RouteSignIn{Provider: "ours", Emails: []string{"mira@example.com"}}
		missing := privateIn(prod, "private", "private.example.com", "/app", &resourcev1.RouteAccess{SignIn: policy})
		healthy := privateIn(prod, "healthy", "healthy.example.com", "/app", &resourcev1.RouteAccess{SignIn: policy})
		apply(t, e, propose(t, e, "Add private routes", missing, healthy))
		routes := proxies[server].routes
		routes[missing.Ref].Access.SignIn = &resourcev1.RouteSignIn{}
		now := time.Now().Add(time.Hour)
		e.SetClock(func() time.Time { return now })
		agents := e.agents.(onDocker)
		agent := &failingVerifierAgent{Agent: agents[server], connected: now, full: true}
		agents[server] = agent

		if err := e.RestoreRouteSignIns(ctx, server); err != nil {
			t.Fatal(err)
		}
		if agent.attempts != 1 || len(agent.reads) != 1 || !slices.Equal(agent.reads[0], []resource.Ref{healthy.Ref, missing.Ref}) {
			t.Fatalf("initial scan made %d attempts and read %v", agent.attempts, agent.reads)
		}
		// Docker readiness and other callbacks also invoke the connect hook.
		if err := e.RestoreRouteSignIns(ctx, server); err != nil || len(agent.reads) != 1 {
			t.Fatalf("same stream repeated its scan: %v, %v", agent.reads, err)
		}
		changes := func(wantState string) store.Change {
			t.Helper()
			var repairs []store.Change
			if err := e.db.View(ctx, func(tx *store.Tx) error {
				rows, err := tx.ListChanges(ctx, store.ChangePage{}, 20)
				for _, c := range rows {
					if strings.HasPrefix(c.Summary, "Restore sign-in for ") {
						repairs = append(repairs, c)
					}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(repairs) != 1 || repairs[0].State != wantState {
				t.Fatalf("wanted one %s repair, got %+v", wantState, repairs)
			}
			return repairs[0]
		}
		failed := changes(store.ChangeFailed)
		if !strings.Contains(failed.Error, "Free space") || !strings.Contains(failed.Error, "Dockwell retries automatically") {
			t.Fatalf("the failure does not describe the cause and fix: %q", failed.Error)
		}
		for i, minutes := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
			now = now.Add(time.Duration(minutes)*time.Minute - time.Second)
			if err := e.RetryRouteSignIns(ctx, server); err != nil || len(agent.reads) != i+1 {
				t.Fatalf("backoff attempt %d checked too early: %v, %v", i+1, agent.reads, err)
			}
			now = now.Add(time.Second)
			if err := e.RetryRouteSignIns(ctx, server); err != nil {
				t.Fatal(err)
			}
			if agent.attempts != i+2 || len(agent.reads) != i+2 || !slices.Equal(agent.reads[i+1], []resource.Ref{missing.Ref}) {
				t.Fatalf("retry %d made %d attempts, scans %v", i+1, agent.attempts, agent.reads)
			}
		}
		changes(store.ChangeFailed)
		agent.full = false
		now = now.Add(time.Hour)
		if err := e.RetryRouteSignIns(ctx, server); err != nil {
			t.Fatal(err)
		}
		if restored := changes(store.ChangeApplied); restored.ID != failed.ID || routes[missing.Ref].Access.SignIn.GetProvider() != "ours" {
			t.Fatal("recovery did not complete the original plan")
		}
		now = now.Add(time.Hour)
		if err := e.RetryRouteSignIns(ctx, server); err != nil || len(agent.reads) != 10 {
			t.Fatalf("continued reading after repair finished: %v, %v", agent.reads, err)
		}
	})
}
