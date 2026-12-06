// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/cli/apicli"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/events"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func eventClient(c connect.HTTPClient, origin string) dockwellv1connect.EventServiceClient {
	return dockwellv1connect.NewEventServiceClient(c, origin, connect.WithProtoJSON())
}

// listEvents reads every event a filter keeps, a page at a time.
func listEvents(t *testing.T, c dockwellv1connect.EventServiceClient, req *dockwellv1.ListEventsRequest) []*dockwellv1.Event {
	t.Helper()
	var out []*dockwellv1.Event
	for range 50 {
		res, err := c.ListEvents(t.Context(), connect.NewRequest(req))
		if err != nil {
			t.Fatalf("ListEvents %v: %v", req, err)
		}
		out = append(out, res.Msg.GetEvents()...)
		if req.PageToken = res.Msg.GetNextPageToken(); req.PageToken == "" {
			return out
		}
	}
	t.Fatal("ListEvents never reached its last page")
	return nil
}

func actions(evs []*dockwellv1.Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.GetAction()
		if c := e.GetChange(); c != nil {
			out[i] += " " + c.GetSummary()
		}
	}
	return out
}

// eventWatch follows a watch of the timeline: each event as last sent, and
// what it removed.
type eventWatch struct {
	t       *testing.T
	msgs    chan *dockwellv1.WatchEventsResponse
	latest  map[string]*dockwellv1.Event
	removed map[string]bool
	first   *dockwellv1.WatchEventsResponse
}

func watchEvents(t *testing.T, c dockwellv1connect.EventServiceClient, req *dockwellv1.WatchEventsRequest) *eventWatch {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := c.WatchEvents(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if !stream.Receive() {
		t.Fatalf("WatchEvents sent nothing: %v", stream.Err())
	}
	w := &eventWatch{
		t: t, msgs: make(chan *dockwellv1.WatchEventsResponse, 64), latest: map[string]*dockwellv1.Event{},
		removed: map[string]bool{}, first: stream.Msg(),
	}
	w.take(stream.Msg())
	go func() {
		defer close(w.msgs)
		for stream.Receive() {
			w.msgs <- stream.Msg()
		}
	}()
	return w
}

func (w *eventWatch) take(m *dockwellv1.WatchEventsResponse) {
	for _, e := range m.GetEvents() {
		w.latest[e.GetId()] = e
		delete(w.removed, e.GetId())
	}
	for _, r := range m.GetRemoved() {
		w.removed[r] = true
		delete(w.latest, r)
	}
}

// until reads the watch until ok holds, or fails after a few seconds.
func (w *eventWatch) until(what string, ok func(*eventWatch) bool) {
	w.t.Helper()
	deadline := time.After(10 * time.Second)
	for !ok(w) {
		select {
		case m, open := <-w.msgs:
			if !open {
				w.t.Fatalf("the watch ended waiting until %s", what)
			}
			if m.GetSnapshot() {
				w.t.Errorf("a later message was marked as the snapshot: %v", m)
			}
			w.take(m)
		case <-deadline:
			if len(w.latest) > 20 {
				w.t.Fatalf("timed out waiting until %s; the watch has %d events", what, len(w.latest))
			}
			w.t.Fatalf("timed out waiting until %s; the watch has %v", what, w.latest)
		}
	}
}

// The timeline end to end: changes, rollbacks and undos as they move on,
// beside servers joining and sign-ins, with who and from where; filters
// and pages; a watch that follows it all, events from another process
// included; and no secret anywhere.
func TestTheTimelineThroughTheAPI(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testTheTimelineThroughTheAPI)
}

// ownCatalog is what the change that gives an install Dockwell's own catalog says.
const ownCatalog = "Add Dockwell's own catalog, following main"

func testTheTimelineThroughTheAPI(t *testing.T, backend store.Backend) {
	// No alert evaluator runs: the control plane's own, on the clock, fires for the
	// failed change below whenever it ticks, which puts an alert among what Dockwell
	// did on a loaded machine and not on a quiet one.
	f := startFreshFullConfig(t, backend, nil)
	b := signedIn(t, f)
	seen := &recorder{next: b}
	ev := eventClient(seen, b.origin)
	c := changeClient(b, b.origin)
	watch := watchEvents(t, eventClient(newBrowserLike(b), b.origin), &dockwellv1.WatchEventsRequest{})
	if !watch.first.GetSnapshot() || watch.first.GetNextPageToken() != "" {
		t.Errorf("the first message = %v, want the whole snapshot", watch.first)
	}
	// Claiming signed the owner in with a passkey; the setup change isn't
	// on the timeline, and Dockwell's own catalog, which changes what can be
	// installed, is (ADR 0077).
	if got := actions(watch.first.GetEvents()); !slices.Equal(got, []string{"auth.sign_in", "passkey.add", "owner.claim", "change.applied " + ownCatalog, "claim_link.create"}) {
		t.Errorf("the snapshot holds %v, want the claim's events newest first", got)
	}
	signIn := watch.first.GetEvents()[0]
	if signIn.GetKind() != dockwellv1.EventKind_EVENT_KIND_ACCESS || signIn.GetActor().GetName() != "Mira Chen" ||
		signIn.GetSurface() != dockwellv1.Surface_SURFACE_PANEL {
		t.Errorf("the sign-in = %v, want Mira Chen's access from the panel", signIn)
	}

	hz1 := f.addServer(t, true)
	watch.until("hz-1 joins", func(w *eventWatch) bool {
		for _, e := range w.latest {
			if e.GetAction() == "server.join" {
				return e.GetKind() == dockwellv1.EventKind_EVENT_KIND_SERVER && e.GetSubject().GetName() == "hz-1" &&
					e.GetSubject().GetId() == hz1.id.ServerID
			}
		}
		return false
	})

	// A change is one event, which moves on as the change does.
	run := propose(t, c, "Run web", webEdit("nginx:1.27", map[string]string{"API_KEY": "s3cret-value"}))
	watch.until("the change is planned", func(w *eventWatch) bool {
		e := w.latest[run.GetId()]
		return e.GetAction() == "change.planned" && e.GetChange().GetState() == dockwellv1.ChangeState_CHANGE_STATE_PLANNED &&
			e.GetKind() == dockwellv1.EventKind_EVENT_KIND_CHANGE && e.GetActor().GetName() == "Mira Chen"
	})
	apply(t, c, run)
	watch.until("the change is applied", func(w *eventWatch) bool {
		e := w.latest[run.GetId()]
		steps := e.GetChange().GetSteps()
		return e.GetAction() == "change.applied" && len(steps) == 1 && steps[0].GetState() == dockwellv1.StepState_STEP_STATE_DONE &&
			e.GetChange().GetUndoDeadline() != nil && e.GetChange().GetPlan().GetSummary().GetCreate() == 1
	})
	if got := watch.latest[run.GetId()].GetTime().AsTime(); !got.Equal(watch.latest[run.GetId()].GetChange().GetApplyTime().AsTime()) {
		t.Errorf("an applied change is timed %v, want when it started applying", got)
	}

	// A discarded plan leaves the timeline.
	dropped := propose(t, c, "Run web twice", webEdit("nginx:1.27", nil))
	watch.until("the plan shows", func(w *eventWatch) bool { return w.latest[dropped.GetId()] != nil })
	if _, err := c.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: dropped.GetId()})); err != nil {
		t.Fatal(err)
	}
	watch.until("the discarded plan leaves", func(w *eventWatch) bool { return w.removed[dropped.GetId()] })

	// Undoing is a change too; once it applies, the change it undid says
	// so, and the watch sends that change again.
	undoRes, err := c.UndoChange(t.Context(), connect.NewRequest(&dockwellv1.UndoChangeRequest{Id: run.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	undo := undoRes.Msg.GetChange()
	apply(t, c, undo)
	watch.until("the undone change says so", func(w *eventWatch) bool {
		return w.latest[run.GetId()].GetChange().GetUndoneBy() == undo.GetId() && w.latest[undo.GetId()].GetAction() == "change.applied"
	})

	// A failure is rolled back by a change of Dockwell's own, which shows
	// beside it.
	hz1.docker.Broken["nginx:broken"] = true
	broken := propose(t, c, "Break web", webEdit("nginx:broken", nil))
	apply(t, c, broken)
	var rollback string
	watch.until("the failure and its rollback show", func(w *eventWatch) bool {
		failed := w.latest[broken.GetId()]
		rollback = failed.GetChange().GetRolledBackBy()
		rb := w.latest[rollback]
		return failed.GetAction() == "change.failed" && rb.GetAction() == "change.applied" &&
			rb.GetActor().GetKind() == dockwellv1.ActorKind_ACTOR_KIND_DOCKWELL && rb.GetSurface() == dockwellv1.Surface_SURFACE_AUTOMATIC &&
			rb.GetChange().GetRollback() && rb.GetChange().GetReverts() == broken.GetId()
	})

	// An API token's change is the token's, from the API.
	token := createToken(t, b, dockwellv1.TokenScope_TOKEN_SCOPE_READ_WRITE)
	script := changeClient(bearer{token: token, rt: b.client.Transport}, b.origin)
	// A token may apply this: a firewall rule takes a person (ADR 0052).
	byToken := propose(t, script, "Run cache", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Name: "cache"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Container{Container: &resourcev1.Container{Image: "redis:7"}}},
	})
	watch.until("the token's change shows", func(w *eventWatch) bool {
		e := w.latest[byToken.GetId()]
		return e.GetActor().GetKind() == dockwellv1.ActorKind_ACTOR_KIND_TOKEN && e.GetSurface() == dockwellv1.Surface_SURFACE_API
	})
	var tokenCreated *dockwellv1.Event
	for _, e := range watch.latest {
		if e.GetAction() == "token.create" {
			tokenCreated = e
		}
	}
	if tokenCreated.GetSubject().GetName() != "CI TOKEN_SCOPE_READ_WRITE" || !strings.HasPrefix(tokenCreated.GetSubject().GetId(), "tok_") {
		t.Errorf("the token's creation = %v, want it to name the token", tokenCreated)
	}

	// Another process sharing the store, such as dockwell recover beside
	// the control plane, is read again within a few seconds.
	other, err := store.Open(t.Context(), f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var userID string
	_ = f.store.View(t.Context(), func(tx *store.Tx) error {
		kept, _ := tx.ListEvents(t.Context(), 100)
		for i := range kept {
			if kept[i].Action == "owner.claim" {
				userID = kept[i].Subject
			}
		}
		return nil
	})
	linkEvent := id.New(id.Event)
	if err := other.Update(t.Context(), func(tx *store.Tx) error {
		return tx.RecordEvent(t.Context(), store.Event{
			ID: linkEvent, At: time.Now(), Actor: "cli:mira@hz-1", Action: "sign_in_link.create", Subject: userID, Detail: "lnk_x expires soon",
			Surface: store.SurfaceCLI, Target: userID,
		})
	}); err != nil {
		t.Fatal(err)
	}
	watch.until("the other process's event shows", func(w *eventWatch) bool {
		e := w.latest[linkEvent]
		return e.GetActor().GetKind() == dockwellv1.ActorKind_ACTOR_KIND_SHELL && e.GetActor().GetName() == "mira@hz-1" &&
			e.GetSurface() == dockwellv1.Surface_SURFACE_CLI && e.GetSubject().GetName() == "Mira Chen"
	})

	// Listing: newest first, a page at a time, the same as the watch has.
	all := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 3})
	for i, e := range all {
		if i > 0 && e.GetTime().AsTime().After(all[i-1].GetTime().AsTime()) {
			t.Errorf("event %d (%s) is newer than the one before it", i, e.GetAction())
		}
		if w := watch.latest[e.GetId()]; w == nil {
			t.Errorf("ListEvents has %s %s, which the watch never sent", e.GetId(), e.GetAction())
		}
		if e.GetId() == dropped.GetId() {
			t.Error("ListEvents has the discarded plan")
		}
	}
	if len(all) != len(watch.latest) {
		t.Errorf("ListEvents has %d events, the watch %d: %v", len(all), len(watch.latest), actions(all))
	}
	if all[0].GetId() != linkEvent {
		t.Errorf("the newest event is %s, want the sign-in link", all[0].GetAction())
	}

	// Filters.
	onlyChanges := listEvents(t, ev, &dockwellv1.ListEventsRequest{Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_CHANGE}})
	if got := actions(onlyChanges); !slices.Equal(got, []string{
		"change.planned Run cache", "change.applied Roll back Break web", "change.failed Break web", "change.applied Undo: Run web",
		"change.applied Run web", "change.applied " + ownCatalog,
	}) {
		t.Errorf("the changes are %v", got)
	}
	onHz1 := listEvents(t, ev, &dockwellv1.ListEventsRequest{ServerId: hz1.id.ServerID})
	if got := actions(onHz1); len(got) != 6 || got[len(got)-1] != "server.join" {
		t.Errorf("hz-1's events are %v, want its five changes and its join", got)
	}
	web := run.GetPlan().GetResources()[0].GetId()
	if got := actions(listEvents(t, ev, &dockwellv1.ListEventsRequest{ResourceId: web})); !slices.Equal(got, []string{
		"change.applied Roll back Break web", "change.failed Break web", "change.applied Undo: Run web", "change.applied Run web",
	}) {
		t.Errorf("web's events are %v", got)
	}
	mira := signIn.GetActor().GetId()
	for _, e := range listEvents(t, ev, &dockwellv1.ListEventsRequest{ActorId: mira}) {
		if e.GetActor().GetId() != mira && e.GetChange().GetProposedBy().GetId() != mira {
			t.Errorf("Mira's events have %s by %v", e.GetAction(), e.GetActor())
		}
	}
	byDockwell := listEvents(t, ev, &dockwellv1.ListEventsRequest{ActorKind: dockwellv1.ActorKind_ACTOR_KIND_DOCKWELL})
	// The test enrolls hz-1 as the control server, which Dockwell joins
	// itself.
	if got := actions(byDockwell); !slices.Equal(got, []string{"change.applied Roll back Break web", "server.join", "change.applied " + ownCatalog}) {
		t.Errorf("what Dockwell did is %v, want the rollback, hz-1 joining and Dockwell's own catalog", got)
	}
	byShell := listEvents(t, ev, &dockwellv1.ListEventsRequest{ActorId: "mira@hz-1"})
	if len(byShell) != 1 || byShell[0].GetId() != linkEvent {
		t.Errorf("mira@hz-1's events are %v", actions(byShell))
	}
	if _, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{ActorId: "Mira Chen"})); reasonOf(err) != "invalid" {
		t.Errorf("an actor named by name = %v, want invalid", err)
	}
	if _, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{PageToken: "nonsense"})); reasonOf(err) != "invalid" {
		t.Errorf("a made-up page token = %v, want invalid", err)
	}

	// A filtered watch sends only what passes.
	changesOnly := watchEvents(t, ev, &dockwellv1.WatchEventsRequest{Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_CHANGE}, PageSize: 2})
	if n := changesOnly.first.GetNextPageToken(); n == "" || len(changesOnly.first.GetEvents()) != 2 {
		t.Errorf("a watch's snapshot of 2 = %v, want 2 events and a token for more", changesOnly.first)
	}
	rest := listEvents(t, ev, &dockwellv1.ListEventsRequest{
		Kinds:     []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_CHANGE},
		PageToken: changesOnly.first.GetNextPageToken(),
	})
	if len(rest) != 4 {
		t.Errorf("after the snapshot ListEvents has %v, want the four older changes", actions(rest))
	}
	apply(t, script, byToken)
	changesOnly.until("the token's change applies", func(w *eventWatch) bool {
		return w.latest[byToken.GetId()].GetAction() == "change.applied"
	})
	for _, e := range changesOnly.latest {
		if e.GetKind() != dockwellv1.EventKind_EVENT_KIND_CHANGE {
			t.Errorf("a watch of changes sent %s", e.GetAction())
		}
	}

	// No secret, in any response.
	if strings.Contains(seen.String(), "s3cret-value") {
		t.Error("a response carried the secret")
	}
}

// Activity narrowed to an incident's time lists and counts what happened then,
// and nothing either side (#979).
func TestEventsWithinATime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		ev := eventClient(b, b.origin)
		c := changeClient(b, b.origin)
		f.addServer(t, true)
		for _, image := range []string{"nginx:1.25", "nginx:1.26", "nginx:1.27", "nginx:1.28"} {
			apply(t, c, propose(t, c, "Run web "+image, webEdit(image, nil)))
			time.Sleep(5 * time.Millisecond) // each at a time of its own
		}
		// A server joining is of the Fleet kind: one before the window, and one after.
		time.Sleep(5 * time.Millisecond)
		f.addNamedServer(t, "hz-2", false)
		all := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200})
		if len(all) < 4 {
			t.Fatalf("timeline = %d events, want at least 4", len(all))
		}
		// Newest first: from the third newest to the second.
		since, until := all[2].GetTime(), all[1].GetTime()
		var want []string
		for _, e := range all {
			if at := e.GetTime().AsTime(); !at.Before(since.AsTime()) && !at.After(until.AsTime()) {
				want = append(want, e.GetId())
			}
		}
		var got []string
		for _, e := range listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 1, Since: since, Until: until}) {
			got = append(got, e.GetId())
		}
		if !slices.Equal(got, want) || len(got) == 0 || len(got) == len(all) {
			t.Errorf("events from %v to %v = %v, want %v of %d", since.AsTime(), until.AsTime(), got, want, len(all))
		}
		counted, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{Since: since, Until: until}))
		if err != nil || int(counted.Msg.GetTotal()) != len(want) {
			t.Fatalf("counted %v, %v; want %d", counted.Msg.GetTotal(), err, len(want))
		}
		// Each kind's count, the Fleet's among them, is what its list holds within the time.
		fleet := len(listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_FLEET}}))
		for _, k := range counted.Msg.GetCounts() {
			listed := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: []dockwellv1.EventKind{k.GetKind()}, Since: since, Until: until})
			if int(k.GetCount()) != len(listed) {
				t.Errorf("%v within the time: counted %d, listed %d", k.GetKind(), k.GetCount(), len(listed))
			}
			if k.GetKind() == dockwellv1.EventKind_EVENT_KIND_FLEET && (fleet < 2 || len(listed) >= fleet) {
				t.Errorf("the Fleet kind lists %d within the time of %d in all, want fewer, and at least 2 in all", len(listed), fleet)
			}
		}
		if _, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{Since: until, Until: since})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("until before since: %v, want invalid argument", err)
		}
	})
}

// Someone below an admin counts, within a time, only what their ListEvents
// lists within it, kind by kind and in total (#979's review, M1).
func TestEventsWithinATimeForMembers(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		f.addDockerServer(t)
		c := changeClient(b, b.origin)
		ev := eventClient(b, b.origin)
		apply(t, c, propose(t, c, "Run web", runImage("ghcr.io/acme/shop:1.4")))
		apply(t, c, propose(t, c, "Run web 1.5", runImage("ghcr.io/acme/shop:1.5")))
		project := func(name string) *dockwellv1.Change {
			return apply(t, c, propose(t, c, "Make "+name, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: "project", Name: name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
			}))
		}
		project("tools")
		blog := project("blog")
		var blogID, defaultID string
		for _, r := range blog.GetPlan().GetResources() {
			if r.GetResource().GetKind() == "project" {
				blogID = r.GetId()
			}
		}
		if err := f.store.View(t.Context(), func(tx *store.Tx) error {
			tree, err := scope.Load(t.Context(), tx)
			if err != nil {
				return err
			}
			for _, p := range tree.Projects {
				if p.Name == "default" {
					defaultID = p.ID
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		all := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200})
		since, until := all[len(all)/2].GetTime(), all[1].GetTime()
		counted := func(who string) int {
			t.Helper()
			res, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{Since: since, Until: until}))
			if err != nil {
				t.Fatalf("%s: %v", who, err)
			}
			for _, k := range res.Msg.GetCounts() {
				listed := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: []dockwellv1.EventKind{k.GetKind()}, Since: since, Until: until})
				if int(k.GetCount()) != len(listed) {
					t.Errorf("%s, %v within the time: counted %d, listed %d", who, k.GetKind(), k.GetCount(), len(listed))
				}
			}
			listed := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Since: since, Until: until})
			if int(res.Msg.GetTotal()) != len(listed) {
				t.Errorf("%s within the time: total %d, listed %d", who, res.Msg.GetTotal(), len(listed))
			}
			return len(listed)
		}
		owner := counted("the owner")
		if owner == 0 || owner >= len(all) {
			t.Fatalf("owner lists %d of %d within the time", owner, len(all))
		}
		hold := aMember(t, f)
		hold(store.Grant{ProjectID: blogID, Role: store.RoleDeveloper})
		developer := counted("a developer in blog")
		hold(store.Grant{ProjectID: defaultID, Role: store.RoleViewer})
		viewer := counted("a viewer of default")
		if developer >= owner || viewer >= owner {
			t.Errorf("within the time: owner %d, developer %d, viewer %d", owner, developer, viewer)
		}
	})
}

// A project's events include its environments', and resources list by
// name with their display names, never their specs.
func TestEventsAreCountedByKind(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testEventsAreCountedByKind)
}

// Each kind's count is what ListEvents lists of it, under the same filters, and
// what a list leaves out, such as a discarded plan, isn't counted (#639).
func testEventsAreCountedByKind(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	ev := eventClient(b, b.origin)
	c := changeClient(b, b.origin)
	hz1 := f.addServer(t, true)
	apply(t, c, propose(t, c, "Run web", webEdit("nginx:1.27", nil)))
	dropped := propose(t, c, "Run web twice", webEdit("nginx:1.28", nil))
	if _, err := c.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: dropped.GetId()})); err != nil {
		t.Fatal(err)
	}
	for _, server := range []string{"", hz1.id.ServerID} {
		res, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{ServerId: server}))
		if err != nil {
			t.Fatal(err)
		}
		sum := 0
		for _, k := range res.Msg.GetCounts() {
			listed := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: []dockwellv1.EventKind{k.GetKind()}, ServerId: server})
			if int(k.GetCount()) != len(listed) {
				t.Errorf("server %q, %v: counted %d, ListEvents lists %d", server, k.GetKind(), k.GetCount(), len(listed))
			}
			if k.GetKind() != dockwellv1.EventKind_EVENT_KIND_FLEET { // a view across the others
				sum += int(k.GetCount())
			}
		}
		all := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, ServerId: server})
		if int(res.Msg.GetTotal()) != len(all) || sum != len(all) {
			t.Errorf("server %q: total %d, kinds sum to %d, ListEvents lists %d", server, res.Msg.GetTotal(), sum, len(all))
		}
		if server == "" && len(res.Msg.GetCounts()) != len(dockwellv1.EventKind_name)-1 {
			t.Errorf("counts for %d kinds, want every kind, none included", len(res.Msg.GetCounts()))
		}
	}
	// A filter it can't read is refused, as ListEvents refuses it.
	if _, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{ActorId: "nobody"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an actor ID that isn't one: %v, want invalid argument", err)
	}
}

func TestEventCountsKeepToWhatTheCallerMayList(t *testing.T) {
	storetest.Each(t, testEventCountsKeepToWhatTheCallerMayList)
}

// Someone below an admin counts only the events their ListEvents lists: another
// project's changes and the install's access stay out of every count and of the
// total, as they do out of the list (#639's review, H1).
func testEventCountsKeepToWhatTheCallerMayList(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	f.addDockerServer(t)
	c := changeClient(b, b.origin)
	ev := eventClient(b, b.origin)
	apply(t, c, propose(t, c, "Run web", runImage("ghcr.io/acme/shop:1.4")))
	blog := apply(t, c, propose(t, c, "Make blog", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "blog"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
	}))
	var blogID, defaultID string
	for _, r := range blog.GetPlan().GetResources() {
		if r.GetResource().GetKind() == "project" {
			blogID = r.GetId()
		}
	}
	_ = f.store.View(t.Context(), func(tx *store.Tx) error {
		tree, err := scope.Load(t.Context(), tx)
		if err != nil {
			return err
		}
		for _, p := range tree.Projects {
			if p.Name == "default" {
				defaultID = p.ID
			}
		}
		return nil
	})
	if blogID == "" || defaultID == "" {
		t.Fatalf("projects blog %q and default %q", blogID, defaultID)
	}

	counted := func(who string) int {
		t.Helper()
		res, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{}))
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		sum := 0
		for _, k := range res.Msg.GetCounts() {
			listed := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200, Kinds: []dockwellv1.EventKind{k.GetKind()}})
			if int(k.GetCount()) != len(listed) {
				t.Errorf("%s, %v: counted %d, ListEvents lists %d", who, k.GetKind(), k.GetCount(), len(listed))
			}
			if k.GetKind() != dockwellv1.EventKind_EVENT_KIND_FLEET { // a view across the others
				sum += int(k.GetCount())
			}
		}
		all := listEvents(t, ev, &dockwellv1.ListEventsRequest{PageSize: 200})
		if int(res.Msg.GetTotal()) != len(all) || sum != len(all) {
			t.Errorf("%s: total %d, kinds sum to %d, ListEvents lists %d", who, res.Msg.GetTotal(), sum, len(all))
		}
		if len(res.Msg.GetCounts()) != len(dockwellv1.EventKind_name)-1 {
			t.Errorf("%s: counts for %d kinds, want every kind", who, len(res.Msg.GetCounts()))
		}
		return int(res.Msg.GetTotal())
	}
	owner := counted("the owner")

	hold := aMember(t, f)
	hold(store.Grant{ProjectID: blogID, Role: store.RoleDeveloper})
	developer := counted("a developer in blog")
	hold(store.Grant{ProjectID: defaultID, Role: store.RoleViewer})
	viewer := counted("a viewer of default")
	if developer == 0 || viewer == 0 || developer >= owner || viewer >= owner {
		t.Errorf("totals: owner %d, developer %d, viewer %d; want each member's own, fewer than the owner's", owner, developer, viewer)
	}
	res, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range res.Msg.GetCounts() {
		if k.GetKind() == dockwellv1.EventKind_EVENT_KIND_ACCESS && k.GetCount() != 0 {
			t.Errorf("a viewer of default counts %d access events, which are the install's", k.GetCount())
		}
	}
	if res.Msg.GetCapped() {
		t.Error("a short history counted for a viewer says it stopped short")
	}

	// A long history is counted for them only as far as its newest entries, and says so (#642's review, N1).
	was := events.CountCap
	events.CountCap = 2
	t.Cleanup(func() { events.CountCap = was })
	short, err := ev.CountEvents(t.Context(), connect.NewRequest(&dockwellv1.CountEventsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !short.Msg.GetCapped() || short.Msg.GetTotal() > 2 {
		t.Errorf("counted past the cap: total %d, capped %v; want 2 at most, capped", short.Msg.GetTotal(), short.Msg.GetCapped())
	}
}

func TestProjectEventsAndResources(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testProjectEventsAndResources)
}

func testProjectEventsAndResources(t *testing.T, backend store.Backend) {
	f := startFreshFullConfig(t, backend, nil)
	b := signedIn(t, f)
	c := changeClient(b, b.origin)
	ev := eventClient(b, b.origin)
	rs := dockwellv1connect.NewResourceServiceClient(b, b.origin, connect.WithProtoJSON())

	shop := apply(t, c, propose(t, c, "Add the shop", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Name: "shop"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{DisplayName: "Shop"}}},
	}))
	staging := apply(t, c, propose(t, c, "Add staging to the shop", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Scope: "shop", Name: "staging"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{DisplayName: "Staging"}}},
	}))
	apply(t, c, propose(t, c, "Add qa to the default project", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Scope: "default", Name: "qa"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{}}},
	}))

	projectID := shop.GetPlan().GetResources()[0].GetId()
	got := listEvents(t, ev, &dockwellv1.ListEventsRequest{ResourceId: projectID})
	if ids := []string{got[0].GetId(), got[len(got)-1].GetId()}; len(got) != 2 || ids[0] != staging.GetId() || ids[1] != shop.GetId() {
		t.Errorf("the shop's events are %v, want its staging environment and itself", actions(got))
	}

	res, err := rs.ListResources(t.Context(), connect.NewRequest(&dockwellv1.ListResourcesRequest{Kind: "project"}))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range res.Msg.GetResources() {
		names = append(names, r.GetResource().GetName()+"="+r.GetDisplayName())
	}
	if !slices.Equal(names, []string{"default=", "shop=Shop"}) {
		t.Errorf("the projects are %v", names)
	}
	inShop, err := rs.ListResources(t.Context(), connect.NewRequest(&dockwellv1.ListResourcesRequest{Kind: "environment", Scope: projectID, PageSize: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if r := inShop.Msg.GetResources(); len(r) != 1 || r[0].GetResource().GetName() != "production" || inShop.Msg.GetNextPageToken() == "" ||
		r[0].GetRevision() != 1 || r[0].GetUpdateTime() == nil {
		t.Errorf("the shop's first environment = %v, want production and a next page", inShop.Msg)
	}
	next, err := rs.ListResources(t.Context(), connect.NewRequest(&dockwellv1.ListResourcesRequest{
		Kind: "environment", Scope: projectID, PageSize: 1, PageToken: inShop.Msg.GetNextPageToken(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if r := next.Msg.GetResources(); len(r) != 1 || r[0].GetDisplayName() != "Staging" || next.Msg.GetNextPageToken() != "" {
		t.Errorf("the shop's second environment = %v, want staging on the last page", next.Msg)
	}
	all, err := rs.ListResources(t.Context(), connect.NewRequest(&dockwellv1.ListResourcesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	// Oldest first, whatever their kinds: each project before the
	// environments made in it, not every environment first.
	var made []string
	for _, r := range all.Msg.GetResources() {
		made = append(made, r.GetResource().GetKind()+" "+r.GetResource().GetName())
	}
	// An install starts with its alert rules too, after its default project, then
	// Dockwell's own catalog (ADR 0077).
	var rules []string
	for _, d := range alert.Defaults() {
		rules = append(rules, "alert.rule "+d.Name)
	}
	if !slices.Equal(made, slices.Concat([]string{"project default", "environment production"}, rules, []string{
		"catalog.source dockwell", "project shop", "environment production", "environment staging", "environment qa",
	})) {
		t.Errorf("every resource, oldest first, is %v", made)
	}
	var paged []string
	token := ""
	for range 10 {
		res, err := rs.ListResources(t.Context(), connect.NewRequest(&dockwellv1.ListResourcesRequest{PageSize: 4, PageToken: token}))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res.Msg.GetResources() {
			paged = append(paged, r.GetResource().GetKind()+" "+r.GetResource().GetName())
		}
		if token = res.Msg.GetNextPageToken(); token == "" {
			break
		}
	}
	if !slices.Equal(paged, made) {
		t.Errorf("every resource, in pages of 4, is %v", paged)
	}
}

// The CLI's local access on the control server is on the timeline as one
// notion: the shell account that ran dockwell makes the token, and what
// the CLI does with it is the token's, from the CLI. Its changes and every
// audit event its calls cause record the CLI the same way.
func TestTheCLIOnTheTimeline(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testTheCLIOnTheTimeline)
}

func testTheCLIOnTheTimeline(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	ev := eventClient(b, b.origin)

	// As dockwell does with no token on the control server.
	const shell = "cli:mira@hz-1"
	local, err := f.auth.CreateLocalToken(t.Context(), shell, "Local access on hz-1, read-write", store.ScopeReadWrite, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	cli := &apicli.Client{HTTP: apicli.NewHTTPClient(), URL: "http://" + f.api, Token: local.Secret, Local: true, Version: "v0.4.0"}
	added := apply(t, cli.Changes(), propose(t, cli.Changes(), "Add the shop", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Name: "shop"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
	}))

	listed := listEvents(t, ev, &dockwellv1.ListEventsRequest{})
	var made, change *dockwellv1.Event
	for _, e := range listed {
		switch {
		case e.GetAction() == "token.create" && e.GetSubject().GetId() == local.Token.ID:
			made = e
		case e.GetId() == added.GetId():
			change = e
		}
	}
	if made.GetActor().GetKind() != dockwellv1.ActorKind_ACTOR_KIND_SHELL || made.GetActor().GetName() != "mira@hz-1" ||
		made.GetSurface() != dockwellv1.Surface_SURFACE_CLI || made.GetSubject().GetName() != "Local access on hz-1, read-write" {
		t.Errorf("local access's token on the timeline = %v, want mira@hz-1 making it from the CLI", made)
	}
	for _, by := range []*dockwellv1.Actor{change.GetChange().GetProposedBy(), change.GetChange().GetAppliedBy(), change.GetActor()} {
		if by.GetKind() != dockwellv1.ActorKind_ACTOR_KIND_TOKEN || by.GetId() != local.Token.ID || by.GetName() != "Local access on hz-1, read-write" {
			t.Errorf("the CLI's change is by %v, want local access's token", by)
		}
	}
	if c := change.GetChange(); change.GetSurface() != dockwellv1.Surface_SURFACE_CLI ||
		c.GetProposedVia() != dockwellv1.Surface_SURFACE_CLI || c.GetAppliedVia() != dockwellv1.Surface_SURFACE_CLI {
		t.Errorf("the CLI's change came from %v, proposed from %v and applied from %v, want the CLI each time",
			change.GetSurface(), c.GetProposedVia(), c.GetAppliedVia())
	}

	// The audit log behind it: the change's events, and the token's first
	// use, which stays off the timeline, all from the CLI.
	if _, err := f.auth.RevokeLocalToken(t.Context(), shell, local.Token.ID); err != nil {
		t.Fatal(err)
	}
	from := map[string]string{}
	_ = f.store.View(t.Context(), func(tx *store.Tx) error {
		all, err := tx.ListEvents(t.Context(), 100)
		for i := range all {
			if strings.HasPrefix(all[i].Action, "change.") || strings.HasPrefix(all[i].Action, "token.") {
				from[all[i].Action+" "+all[i].Actor] = all[i].Surface
			}
		}
		return err
	})
	tokenActor := "token:" + local.Token.ID
	for _, what := range []string{
		"token.create " + shell, "token.use " + tokenActor, "change.planned " + tokenActor, "change.applied " + tokenActor, "token.revoke " + shell,
	} {
		if from[what] != store.SurfaceCLI {
			t.Errorf("the audit log has %s from %q, want the CLI", what, from[what])
		}
	}
}

// A burst of events, more than a watch reads the store for at a time, all
// within the moments it reads again, reaches the watch in full: it pages
// forward through them rather than stalling on the first page.
func TestAWatchKeepsUpWithABurst(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testAWatchKeepsUpWithABurst)
}

func testAWatchKeepsUpWithABurst(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	kinds := []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_SERVER}
	watch := watchEvents(t, eventClient(b, b.origin), &dockwellv1.WatchEventsRequest{Kinds: kinds})
	const burst = 1200
	write := func(from, to int) {
		t.Helper()
		if err := f.store.Update(t.Context(), func(tx *store.Tx) error {
			for i := from; i < to; i++ {
				if err := tx.RecordEvent(t.Context(), store.Event{
					ID: id.New(id.Event), At: time.Now(), Actor: "server:srv_burst", Action: "server.renew",
					Subject: "srv_burst", Detail: strconv.Itoa(i), Surface: store.SurfaceAutomatic, Target: "srv_burst",
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	write(0, burst)
	renewals := func(w *eventWatch) int {
		n := 0
		for _, e := range w.latest {
			if e.GetAction() == "server.renew" {
				n++
			}
		}
		return n
	}
	watch.until("the whole burst arrives", func(w *eventWatch) bool { return renewals(w) == burst })
	// And what comes after it, while the burst is still within the moments
	// the watch reads again.
	write(burst, burst+1)
	watch.until("the event after the burst arrives", func(w *eventWatch) bool { return renewals(w) == burst+1 })
}

// A discarded plan leaves every watch that keeps it, whether the watch
// sent it or the client read it with ListEvents, and whichever process
// discarded it.
func TestAWatchSaysWhatWasDiscarded(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testAWatchSaysWhatWasDiscarded)
}

func testAWatchSaysWhatWasDiscarded(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	c := changeClient(b, b.origin)
	ev := eventClient(b, b.origin)
	project := func(name string) *dockwellv1.Edit {
		return &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Name: name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
		}
	}
	older := propose(t, c, "Add the shop", project("shop"))
	propose(t, c, "Add the blog", project("blog"))

	changesOnly := []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_CHANGE}
	watch := watchEvents(t, ev, &dockwellv1.WatchEventsRequest{Kinds: changesOnly, PageSize: 1})
	if got := watch.first.GetEvents(); len(got) != 1 || got[0].GetId() == older.GetId() {
		t.Fatalf("the snapshot = %v, want the newer plan alone", actions(got))
	}
	// The client reads the older plan as an earlier page, as the panel's
	// "Show earlier events" does.
	earlier := listEvents(t, ev, &dockwellv1.ListEventsRequest{Kinds: changesOnly, PageToken: watch.first.GetNextPageToken()})
	if len(earlier) == 0 || earlier[0].GetId() != older.GetId() {
		t.Fatalf("the page after the snapshot = %v, want the older plan", actions(earlier))
	}
	access := watchEvents(t, ev, &dockwellv1.WatchEventsRequest{Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_ACCESS}})

	if _, err := c.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: older.GetId()})); err != nil {
		t.Fatal(err)
	}
	watch.until("the plan read with ListEvents leaves", func(w *eventWatch) bool { return w.removed[older.GetId()] })

	// Another process, such as a second control plane on the same Postgres,
	// discards a plan this one never hears of from its engine.
	sent := propose(t, c, "Add the docs", project("docs"))
	watch.until("the new plan shows", func(w *eventWatch) bool { return w.latest[sent.GetId()] != nil })
	other, err := store.Open(t.Context(), f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	kinds := resource.NewRegistry(&container.Driver{}, &firewall.Driver{}, &service.Driver{})
	elsewhere := revision.New(other, kinds, agentapi.NewAgents(kinds, slog.New(slog.DiscardHandler)), secretstest.Keeper(other, kinds),
		slog.New(slog.DiscardHandler))
	if err := elsewhere.Discard(t.Context(), sent.GetId(), revision.By{Actor: "cli:mira@hz-1", Via: store.SurfaceCLI}); err != nil {
		t.Fatal(err)
	}
	watch.until("the plan discarded elsewhere leaves", func(w *eventWatch) bool { return w.removed[sent.GetId()] })

	// A watch of access events never held a change, so it hears of none.
	select {
	case m := <-access.msgs:
		if len(m.GetRemoved()) > 0 {
			t.Errorf("a watch of access events was told %v left", m.GetRemoved())
		}
	case <-time.After(500 * time.Millisecond):
	}
}

// What the timeline says of a change that failed is when it failed, and not when it
// began, which can be minutes before, for one that waited on a health check.
func TestTheTimelineSaysWhenAChangeFailed(t *testing.T) {
	t.Parallel()
	b := newBench(t, store.SQLite)
	ev := dockwellv1connect.NewEventServiceClient(b.b, b.b.origin, connect.WithProtoJSON())
	b.e.Registry["ghcr.io/acme/shop:bad"] = dockertest.Image{Exits: true, Config: docker.Config{Cmd: []string{"shop"}}}
	const took = 200 * time.Millisecond
	first := b.run(t, &dockwellv1.ImportComposeRequest{Compose: shopFile})
	_ = first
	web := b.service(t, "shop", "web")
	b.e.Intercept(func(r *http.Request) error {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start") {
			time.Sleep(took)
		}
		return nil
	})
	defer b.e.Intercept(nil)
	got := applied(t, b.c, b.deploy(t, web.GetId(), "ghcr.io/acme/shop:bad"))
	if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED {
		t.Fatalf("the deploy ended %v", got.GetState())
	}
	for _, e := range listEvents(t, ev, &dockwellv1.ListEventsRequest{}) {
		if e.GetId() != got.GetId() {
			continue
		}
		if at, began := e.GetTime().AsTime(), got.GetApplyTime().AsTime(); at.Before(began.Add(took)) {
			t.Errorf("the timeline says it failed at %s, and it began at %s, and took at least %s", at, began, took)
		}
		return
	}
	t.Errorf("the timeline has no event of %s", got.GetId())
}
