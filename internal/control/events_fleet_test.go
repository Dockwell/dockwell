// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/events"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestTheFleetOnTheTimeline(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testTheFleetOnTheTimeline)
}

// Activity's Fleet kind lists a server joining, going down and coming back, and the
// fleet actions, beside nothing else; it counts what it lists, and the total counts
// each event once; a server's outage is told with its times and the server's name;
// someone below an admin sees none of it, as a server's events are the install's;
// and ListChanges keeps the fleet actions alone when asked (#1049, E1 and E2).
func testTheFleetOnTheTimeline(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	ev := eventClient(b, b.origin)
	c := changeClient(b, b.origin)
	s := f.addHostServer(t, &packages{installed: map[string]string{}, boot: "boot-1"})
	apply(t, c, propose(t, c, "Make blog", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "blog"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
	}))
	reboot, _ := planReboot(t, c, s)

	server := s.id.ServerID
	down := time.Now().Add(-20 * time.Minute).Truncate(time.Millisecond)
	back := time.Now().Add(-8 * time.Minute).Truncate(time.Millisecond)
	if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
		for _, o := range []struct {
			action string
			at     time.Time
			told   fleet.Outage
		}{
			{fleet.ActionServerDown, down.Add(time.Minute), fleet.Outage{Down: down}},
			{fleet.ActionServerBack, back.Add(30 * time.Second), fleet.Outage{Down: down, Back: &back}},
		} {
			detail, err := json.Marshal(o.told)
			if err != nil {
				return err
			}
			if err := tx.RecordEvent(t.Context(), store.Event{
				ID: id.New(id.Event), At: o.at, Actor: "system", Action: o.action, Subject: server, Target: server,
				Surface: store.SurfaceAutomatic, Detail: string(detail),
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	fleetKind := []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_FLEET}
	listed := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: fleetKind})
	got := actions(listed)
	for _, want := range []string{"server.join", fleet.ActionServerDown, fleet.ActionServerBack, "change.planned Reboot web-1"} {
		if !slices.Contains(got, want) {
			t.Errorf("Fleet lists %v, without %q", got, want)
		}
	}
	if slices.Contains(got, "change.applied Make blog") {
		t.Errorf("Fleet lists a project's change: %v", got)
	}
	for _, e := range listed {
		if e.GetAction() == fleet.ActionServerBack {
			o := e.GetOutage()
			if e.GetKind() != dockwellv1.EventKind_EVENT_KIND_SERVER || e.GetSubject().GetId() != server || o.GetServerName() != "web-1" ||
				!o.GetDownTime().AsTime().Equal(down) || !o.GetBackTime().AsTime().Equal(back) {
				t.Errorf("back reads %v", e)
			}
		}
	}
	// Under Servers too, as each is a server's event.
	servers := actions(listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_SERVER}}))
	if !slices.Contains(servers, fleet.ActionServerDown) || !slices.Contains(servers, fleet.ActionServerBack) {
		t.Errorf("Servers lists %v, without down and back", servers)
	}

	counted := func(who string) int {
		t.Helper()
		res, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		all := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200})
		if int(res.Msg.GetTotal()) != len(all) {
			t.Errorf("%s: total %d, ListEvents lists %d", who, res.Msg.GetTotal(), len(all))
		}
		for _, k := range res.Msg.GetCounts() {
			if k.GetKind() != dockwellv1.EventKind_EVENT_KIND_FLEET {
				continue
			}
			inFleet := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: fleetKind})
			if int(k.GetCount()) != len(inFleet) {
				t.Errorf("%s: Fleet counted %d, lists %d", who, k.GetCount(), len(inFleet))
			}
			return int(k.GetCount())
		}
		t.Fatalf("%s: no count for Fleet", who)
		return 0
	}
	if n := counted("the owner"); n < 4 {
		t.Errorf("the owner counts %d fleet events, want at least 4", n)
	}

	// The fleet actions, alone.
	res, err := c.ListChanges(t.Context(), connect.NewRequest(&dockwellv1.ListChangesRequest{FleetActions: true}))
	if err != nil {
		t.Fatal(err)
	}
	if cs := res.Msg.GetChanges(); len(cs) != 1 || cs[0].GetId() != reboot.GetId() {
		t.Errorf("fleet actions: %v, want the reboot alone", cs)
	} else {
		// Each with its plan in full: what it did, and on which servers.
		plan := cs[0].GetPlan()
		if !slices.ContainsFunc(plan.GetResources(), func(r *dockwellv1.PlannedResource) bool { return r.GetReboot() != nil }) ||
			!slices.ContainsFunc(plan.GetServers(), func(s *dockwellv1.ServerPlan) bool { return s.GetServerName() == "web-1" }) {
			t.Errorf("a listed fleet action's plan: %v, want the reboot on web-1", plan)
		}
	}
	every, err := c.ListChanges(t.Context(), connect.NewRequest(&dockwellv1.ListChangesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(every.Msg.GetChanges()) < 2 {
		t.Errorf("every change: %d, want the reboot and the project's change", len(every.Msg.GetChanges()))
	}

	// A developer in a project sees no server's events, and counts none.
	hold := aMember(t, f)
	hold(store.Grant{ProjectID: defaultProject(t, f), Role: store.RoleDeveloper})
	if got := actions(listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: fleetKind})); slices.ContainsFunc(got, func(a string) bool {
		return a == fleet.ActionServerDown || a == fleet.ActionServerBack || a == "server.join"
	}) {
		t.Errorf("a developer's Fleet lists %v", got)
	}
	counted("a developer")
	if res, err := c.ListChanges(t.Context(), connect.NewRequest(&dockwellv1.ListChangesRequest{FleetActions: true})); err != nil || len(res.Msg.GetChanges()) != 0 {
		t.Errorf("a developer's fleet actions: %v, %v; want none, as a server's host is the install's", res.Msg.GetChanges(), err)
	}
}

// defaultProject is the ID of the install's default project.
func defaultProject(t *testing.T, f *fullServer) string {
	t.Helper()
	var out string
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		tree, err := scope.Load(t.Context(), tx)
		for _, p := range tree.Projects {
			if p.Name == "default" {
				out = p.ID
			}
		}
		return err
	}); err != nil || out == "" {
		t.Fatalf("the default project: %q, %v", out, err)
	}
	return out
}

func TestFleetPagesSayNothingOfWhatTheCallerCantSee(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testFleetPagesSayNothingOfWhatTheCallerCantSee)
}

// Someone below an admin who may see none of two reboot plans gets an empty page
// and no next one, from the fleet actions and from Fleet's events alike, and a page
// of Fleet holds what they may see beside the install's events, with no next page
// after it (the review's H1).
func testFleetPagesSayNothingOfWhatTheCallerCantSee(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	ev := eventClient(b, b.origin)
	c := changeClient(b, b.origin)
	s := f.addHostServer(t, &packages{installed: map[string]string{}, boot: "boot-1"})
	blog := apply(t, c, propose(t, c, "Make blog", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "blog"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
	}))
	var blogID string
	for _, r := range blog.GetPlan().GetResources() {
		if r.GetResource().GetKind() == "project" {
			blogID = r.GetId()
		}
	}
	planReboot(t, c, s)
	planReboot(t, c, s)
	// One Fleet event the default project's people may see: what fleet ingress did
	// to how one of its apps is reached, about the project here, as it places alike.
	defaultID := defaultProject(t, f)
	if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
		return tx.RecordEvent(t.Context(), store.Event{
			ID: id.New(id.Event), At: time.Now().Add(-time.Hour), Actor: "system", Action: fleetingress.ActionAddressOnlyRetired,
			Subject: defaultID, Target: defaultID, Surface: store.SurfaceAutomatic,
		})
	}); err != nil {
		t.Fatal(err)
	}
	fleetKind := []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_FLEET}
	firstPage := func(who string) ([]*dockwellv1.Event, string, []*dockwellv1.Change, string) {
		t.Helper()
		events, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{PageSize: 1, Kinds: fleetKind}))
		if err != nil {
			t.Fatalf("%s: ListEvents: %v", who, err)
		}
		changes, err := c.ListChanges(t.Context(), connect.NewRequest(&dockwellv1.ListChangesRequest{PageSize: 1, FleetActions: true}))
		if err != nil {
			t.Fatalf("%s: ListChanges: %v", who, err)
		}
		return events.Msg.GetEvents(), events.Msg.GetNextPageToken(), changes.Msg.GetChanges(), changes.Msg.GetNextPageToken()
	}
	if evs, next, cs, more := firstPage("the owner"); len(evs) != 1 || next == "" || len(cs) != 1 || more == "" {
		t.Fatalf("the owner's first pages: %d events, next %q; %d fleet actions, next %q; want one of each and more", len(evs), next, len(cs), more)
	}

	hold := aMember(t, f)
	hold(store.Grant{ProjectID: blogID, Role: store.RoleViewer})
	if evs, next, cs, more := firstPage("a viewer of blog"); len(evs) != 0 || next != "" || len(cs) != 0 || more != "" {
		t.Errorf("a viewer of blog: %v, next %q; %d fleet actions, next %q; want nothing and no next page", actions(evs), next, len(cs), more)
	}
	if w := watchEvents(t, ev, &dockwellv1.WatchEventsRequest{PageSize: 1, Kinds: fleetKind}); len(w.first.GetEvents()) != 0 || w.first.GetNextPageToken() != "" {
		t.Errorf("a viewer of blog's watch begins with %v, next %q", actions(w.first.GetEvents()), w.first.GetNextPageToken())
	}

	hold(store.Grant{ProjectID: defaultID, Role: store.RoleDeveloper})
	evs, next, cs, more := firstPage("a developer in default")
	if len(evs) != 1 || evs[0].GetAction() != fleetingress.ActionAddressOnlyRetired || next != "" {
		t.Errorf("a developer in default: %v, next %q; want the one event about their project and no next page", actions(evs), next)
	}
	if len(cs) != 0 || more != "" {
		t.Errorf("a developer in default: %d fleet actions, next %q; want none", len(cs), more)
	}
}

func TestFleetPagesReachPastWhatTheCallerCantSee(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testFleetPagesReachPastWhatTheCallerCantSee)
}

// Hidden events between two a developer may see, as many as the count's cap, don't
// hide the older one: the first page holds the newer with a way to the next, and
// the next holds the older, from ListEvents and from a watch's first page alike
// (the re-check's N1). CountCap stays at what the control plane runs with.
func testFleetPagesReachPastWhatTheCallerCantSee(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	ev := eventClient(b, b.origin)
	c := changeClient(b, b.origin)
	s := f.addHostServer(t, &packages{installed: map[string]string{}, boot: "boot-1"})
	blog := apply(t, c, propose(t, c, "Make blog", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "blog"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
	}))
	var blogID string
	for _, r := range blog.GetPlan().GetResources() {
		if r.GetResource().GetKind() == "project" {
			blogID = r.GetId()
		}
	}
	defaultID := defaultProject(t, f)
	start := time.Now().Add(-48 * time.Hour)
	retired := func(at time.Time, project string) store.Event {
		return store.Event{
			ID: id.New(id.Event), At: at, Actor: "system", Action: fleetingress.ActionAddressOnlyRetired,
			Subject: project, Target: project, Surface: store.SurfaceAutomatic,
		}
	}
	older, newer := retired(start, defaultID), retired(start.Add(24*time.Hour), defaultID)
	if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
		if err := tx.RecordEvent(t.Context(), older); err != nil {
			return err
		}
		// As many joins of a server as the count reads, which the install alone sees...
		for i := range events.CountCap {
			if err := tx.RecordEvent(t.Context(), store.Event{
				ID: id.New(id.Event), At: start.Add(time.Duration(i+1) * time.Second), Actor: "system", Action: "server.join",
				Subject: s.id.ServerID, Target: s.id.ServerID, Surface: store.SurfaceAutomatic,
			}); err != nil {
				return err
			}
		}
		// ...and the fleet's events about another project, which the developer can't see either.
		for i := range 2000 {
			if err := tx.RecordEvent(t.Context(), retired(start.Add(12*time.Hour+time.Duration(i)*time.Second), blogID)); err != nil {
				return err
			}
		}
		return tx.RecordEvent(t.Context(), newer)
	}); err != nil {
		t.Fatal(err)
	}
	hold := aMember(t, f)
	hold(store.Grant{ProjectID: defaultID, Role: store.RoleDeveloper})

	fleetKind := []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_FLEET}
	first, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{PageSize: 1, Kinds: fleetKind}))
	if err != nil {
		t.Fatal(err)
	}
	if got := first.Msg.GetEvents(); len(got) != 1 || got[0].GetId() != newer.ID || first.Msg.GetNextPageToken() == "" {
		t.Fatalf("the first page: %v, next %q; want the newer event and a next page", actions(got), first.Msg.GetNextPageToken())
	}
	second, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{PageSize: 1, Kinds: fleetKind, PageToken: first.Msg.GetNextPageToken()}))
	if err != nil {
		t.Fatal(err)
	}
	if got := second.Msg.GetEvents(); len(got) != 1 || got[0].GetId() != older.ID || second.Msg.GetNextPageToken() != "" {
		t.Fatalf("the second page: %v, next %q; want the older event and no next page", actions(got), second.Msg.GetNextPageToken())
	}

	w := watchEvents(t, ev, &dockwellv1.WatchEventsRequest{PageSize: 1, Kinds: fleetKind})
	if got := w.first.GetEvents(); len(got) != 1 || got[0].GetId() != newer.ID || w.first.GetNextPageToken() == "" {
		t.Fatalf("the watch begins with %v, next %q; want the newer event and a next page", actions(got), w.first.GetNextPageToken())
	}
	after, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{PageSize: 1, Kinds: fleetKind, PageToken: w.first.GetNextPageToken()}))
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Msg.GetEvents(); len(got) != 1 || got[0].GetId() != older.ID {
		t.Fatalf("the page after the watch's: %v; want the older event", actions(got))
	}
}
