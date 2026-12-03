// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"slices"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Every ingress reaching an app by its fleet addresses alone is written as the
// keeper writes it, and read back as the API gives it: a change about the app, by
// its ID and name, the same live and on a page read again, on the app's own
// Activity, and seen by its project's members alone (ADR 0129).
func TestAnAppReachedByItsFleetAddressesAloneIsAChangeAboutIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		f.addDockerServer(t)
		c := changeClient(b, b.origin)
		ev := eventClient(b, b.origin)
		resourceOf := func(ch *dockwellv1.Change, kind string) string {
			t.Helper()
			for _, r := range ch.GetPlan().GetResources() {
				if r.GetResource().GetKind() == kind {
					return r.GetId()
				}
			}
			t.Fatalf("%s makes no %s", ch.GetSummary(), kind)
			return ""
		}
		web := apply(t, c, propose(t, c, "Run web", runImage("ghcr.io/acme/shop:1.4")))
		webID, production := resourceOf(web, "service"), web.GetPlan().GetResources()[0].GetResource().GetScope()
		blogID := resourceOf(apply(t, c, propose(t, c, "Make blog", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "blog"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
		})), "project")
		staging := resourceOf(apply(t, c, propose(t, c, "Add staging to blog", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "environment", Scope: blogID, Name: "staging"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{}}},
		})), "environment")
		apiID := resourceOf(apply(t, c, propose(t, c, "Run api", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Scope: staging, Name: "api"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
			}}},
		})), "service")

		watch := watchEvents(t, ev, &dockwellv1.WatchEventsRequest{})
		retire := func(env, service string) {
			t.Helper()
			if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
				return fleetingress.RecordAddressOnlyRetired(t.Context(), tx, time.Now(), env, service)
			}); err != nil {
				t.Fatal(err)
			}
		}
		retire(production, "web")
		retire(staging, "api")
		// One written before the keeper named the app by ID: its name alone, about no app.
		if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
			return tx.RecordEvent(t.Context(), store.Event{
				ID: "evt_01kbold0000000000000000000", At: time.Now(), Actor: "system", Action: fleetingress.ActionAddressOnlyRetired,
				Subject: production, Target: "web", Surface: store.SurfaceAutomatic,
			})
		}); err != nil {
			t.Fatal(err)
		}

		about := func(e *dockwellv1.Event) string {
			if e.GetAction() != fleetingress.ActionAddressOnlyRetired {
				return ""
			}
			if e.GetKind() != dockwellv1.EventKind_EVENT_KIND_CHANGE {
				t.Errorf("%s is of kind %v, want a change", e.GetId(), e.GetKind())
			}
			if s := e.GetSubject(); s != nil {
				return s.GetId() + "=" + s.GetName()
			}
			return "none"
		}
		retired := func(evs []*dockwellv1.Event) []string {
			var out []string
			for _, e := range evs {
				if a := about(e); a != "" {
					out = append(out, a)
				}
			}
			slices.Sort(out)
			return out
		}
		want := []string{apiID + "=api", webID + "=web", "none"}
		slices.Sort(want)

		// Live, as the page that's open takes it.
		watch.until("the three show live", func(w *eventWatch) bool {
			var evs []*dockwellv1.Event
			for _, e := range w.latest {
				evs = append(evs, e)
			}
			return slices.Equal(retired(evs), want)
		})
		// And on a page read again: under Changes, and not under Access.
		if got := retired(listEvents(t, ev, &dockwellv1.ListEventsRequest{
			Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_CHANGE},
		})); !slices.Equal(got, want) {
			t.Errorf("under Changes: %v, want %v", got, want)
		}
		if got := retired(listEvents(t, ev, &dockwellv1.ListEventsRequest{
			Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_ACCESS},
		})); len(got) != 0 {
			t.Errorf("under Access: %v, want none", got)
		}
		// On the app's own Activity, and not another's.
		if got := retired(listEvents(t, ev, &dockwellv1.ListEventsRequest{ResourceId: apiID})); !slices.Equal(got, []string{apiID + "=api"}) {
			t.Errorf("on api's Activity: %v, want api's alone", got)
		}

		// A member of blog sees api's, and not web's, nor the one about no app.
		hold := aMember(t, f)
		hold(store.Grant{ProjectID: blogID, Role: store.RoleViewer})
		if got := retired(listEvents(t, ev, &dockwellv1.ListEventsRequest{})); !slices.Equal(got, []string{apiID + "=api"}) {
			t.Errorf("a member of blog sees %v, want api's alone", got)
		}
	})
}
