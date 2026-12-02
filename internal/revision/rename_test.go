// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// renameServer renames a server in the store as RenameServer does, with the event
// that says what it was called before, a moment after anything before it.
func renameServer(t *testing.T, db *store.DB, server, name string) {
	t.Helper()
	time.Sleep(5 * time.Millisecond)
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		was, err := tx.GetServer(t.Context(), server)
		if err != nil {
			return err
		}
		if err := tx.RenameServer(t.Context(), server, name); err != nil {
			return err
		}
		detail, err := json.Marshal(store.ServerRenaming{Name: name, Previous: was.Name})
		if err != nil {
			return err
		}
		return tx.RecordEvent(t.Context(), store.Event{
			ID: id.New(id.Event), At: time.Now(), Actor: "usr_test", Action: store.ActionServerRename,
			Subject: server, Target: server, Surface: store.SurfacePanel, Detail: string(detail),
		})
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
}

// buildServerIn reads the build server a project's or a service's spec names now.
func buildServerIn(t *testing.T, e *Engine, db *store.DB, ref resource.Ref) string {
	t.Helper()
	var named string
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		row, err := tx.GetResource(t.Context(), string(ref.Kind), ref.Scope, ref.Name)
		if err != nil {
			return err
		}
		m, err := e.decode(t.Context(), tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
		if err != nil {
			return err
		}
		named = buildServerOf(m).GetServer()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return named
}

func builderOn(name string) *spec.BuildServer {
	return &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: name}}
}

// Every change keeps a build server by its ID, whatever names it: a name is the
// server that has it now, and one no server has is refused (ADR 0128).
func TestABuildServerIsKeptByItsIDOnBothStores(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, f, db := setupFleet(t, backend, map[string]float64{"srv_A": .9, "srv_B": .6})
		for _, s := range f {
			s.agent = &retainedFleetAgent{fleetBuildAgent: fleetBuildAgent{Agent: s.agent}, images: map[string]string{}}
		}
		fleetBuildInventory(t, db, map[string]string{"srv_A": "amd64", "srv_B": "amd64"})
		renameServer(t, db, "srv_A", "web-a")
		env := production(t, db)
		project := fleetProject(t, db, env)
		registry := &spec.BuildRegistry{Repository: "registry.example.com/team/images", Login: "images"}
		apply(t, e, propose(t, e, "Build on web-a", Edit{Ref: project, Spec: &spec.Project{BuildServer: builderOn("Web-A"), BuildRegistry: registry}}))
		if got := buildServerIn(t, e, db, project); got != "srv_A" {
			t.Errorf("a project saved by name keeps %q", got)
		}
		app := fleetGitApp(env, 2)
		app.Spec.(*spec.Service).Build.BuildServer = builderOn("web-a")
		apply(t, e, propose(t, e, "Build and deploy", app))
		if got := buildServerIn(t, e, db, app.Ref); got != "srv_A" {
			t.Errorf("an app saved by name keeps %q", got)
		}

		// Named again the same way, by its name, it's no change of how the app builds.
		builder := f["srv_A"].agent.(*retainedFleetAgent)
		built := builder.builds
		again := fleetGitApp(env, 2)
		again.Spec.(*spec.Service).Build.BuildServer = builderOn("web-a")
		again.Spec.(*spec.Service).GetApp().Image = running(t, f["srv_B"], app.Ref)
		if _, err := e.Propose(t.Context(), Proposal{Summary: "Same builder", Actor: "usr_test", Edits: []Edit{again}}); err != nil && !strings.Contains(err.Error(), "nothing") {
			t.Fatal(err)
		}
		if builder.builds != built {
			t.Error("naming the same builder by its name built again")
		}

		// After a rename, the old name is no server's, and the new one is the same server.
		renameServer(t, db, "srv_A", "builder-1")
		_, err := e.Propose(t.Context(), Proposal{Summary: "By the old name", Actor: "usr_test", Edits: []Edit{{Ref: project, Spec: &spec.Project{BuildServer: builderOn("web-a"), BuildRegistry: registry}}}})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no server is named web-a") || !strings.Contains(err.Error(), "builder-1") {
			t.Errorf("saving by a name no server has: %v", err)
		}
		_, err = e.Propose(t.Context(), Proposal{Summary: "By no ID", Actor: "usr_test", Edits: []Edit{{Ref: project, Spec: &spec.Project{BuildServer: builderOn("srv_nobody"), BuildRegistry: registry}}}})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no server has the ID srv_nobody") {
			t.Errorf("saving by an ID no server has: %v", err)
		}
		apply(t, e, propose(t, e, "Build on srv_B", Edit{Ref: project, Spec: &spec.Project{BuildServer: builderOn("srv_B"), BuildRegistry: registry}}))
		apply(t, e, propose(t, e, "By the new name", Edit{Ref: project, Spec: &spec.Project{BuildServer: builderOn("builder-1"), BuildRegistry: registry}}))
		if got := buildServerIn(t, e, db, project); got != "srv_A" {
			t.Errorf("saved by its new name, it keeps %q", got)
		}
	})
}

// What an engine before ADR 0128 saved by name is named by its ID as the server is
// renamed, in a change that builds nothing again; and an undo of that change, or a
// roll-back to a revision from before the rename, puts back the server it meant,
// even once another server has its old name.
func TestARenameKeepsBuildSettingsRightThroughAnUndoAndARollBackOnBothStores(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, f, db := setupFleet(t, backend, map[string]float64{"srv_A": .9, "srv_B": .6})
		for _, s := range f {
			s.agent = &retainedFleetAgent{fleetBuildAgent: fleetBuildAgent{Agent: s.agent}, images: map[string]string{}}
		}
		fleetBuildInventory(t, db, map[string]string{"srv_A": "amd64", "srv_B": "amd64"})
		renameServer(t, db, "srv_A", "web-a")
		env := production(t, db)
		project := fleetProject(t, db, env)
		// Saved by name, as the panel and the CLI did before.
		e.namesAsGiven = true
		apply(t, e, propose(t, e, "Set the project builder and registry", Edit{
			Ref:  project,
			Spec: &spec.Project{BuildServer: builderOn("web-a"), BuildRegistry: &spec.BuildRegistry{Repository: "registry.example.com/team/images", Login: "images"}},
		}))
		app := fleetGitApp(env, 2)
		app.Spec.(*spec.Service).Build.BuildServer = builderOn("web-a")
		first := propose(t, e, "Build and deploy", app)
		apply(t, e, first)
		// A later commit, so a roll-back to the first has something to put back.
		next := fleetGitApp(env, 2)
		next.Spec.(*spec.Service).Build.BuildServer = builderOn("web-a")
		next.Spec.(*spec.Service).GetBuild().GetGit().Commit = strings.Repeat("b", 40)
		apply(t, e, propose(t, e, "Build and deploy the next commit", next))
		e.namesAsGiven = false
		appID := first.Resources[0].ID
		if got := buildServerIn(t, e, db, app.Ref); got != "web-a" {
			t.Fatalf("the old engine kept %q", got)
		}
		builder := f["srv_A"].agent.(*retainedFleetAgent)
		built := builder.builds
		image := running(t, f["srv_B"], app.Ref)
		count := func() int {
			t.Helper()
			var n int
			if err := db.View(t.Context(), func(tx *store.Tx) error {
				list, err := tx.ListChanges(t.Context(), store.ChangePage{}, 100)
				n = len(list)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return n
		}
		changes := count()

		// Nothing names srv_B: no change.
		if err := e.KeepServerNamed(t.Context(), "srv_B", "srv_B", "web-b", By{Actor: "usr_test", Via: ViaPanel}); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != changes {
			t.Fatalf("a rename nothing names made %d changes", got-changes)
		}
		if err := e.KeepServerNamed(t.Context(), "srv_A", "web-a", "builder-1", By{Actor: "usr_test", Via: ViaPanel}); err != nil {
			t.Fatal(err)
		}
		renameServer(t, db, "srv_A", "builder-1")
		if got := count(); got != changes+1 {
			t.Fatalf("the rename made %d changes, want one", got-changes)
		}
		var rewrite string
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			list, err := tx.ListChanges(t.Context(), store.ChangePage{}, 1)
			if err == nil && len(list) == 1 {
				rewrite = list[0].ID
				if list[0].Summary != "Build settings name web-a by its ID, for its rename to builder-1" {
					t.Errorf("the change says %q", list[0].Summary)
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, ref := range []resource.Ref{project, app.Ref} {
			if got := buildServerIn(t, e, db, ref); got != "srv_A" {
				t.Errorf("%s names %q after the rename", ref.Name, got)
			}
		}
		var svc spec.Service
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			row, err := tx.GetResource(t.Context(), string(app.Ref.Kind), app.Ref.Scope, app.Ref.Name)
			if err != nil {
				return err
			}
			m, err := e.decode(t.Context(), tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			proto.Merge(&svc, m)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if svc.GetPlacement().GetReplicas() != 2 || builder.builds != built || running(t, f["srv_B"], app.Ref) != image {
			t.Errorf("the rename built %d times and runs %s, want %d and %s", builder.builds, running(t, f["srv_B"], app.Ref), built, image)
		}

		// Another server takes the old name, so a name put back must not mean it.
		renameServer(t, db, "srv_B", "web-a")

		// An undo of the rewrite puts back web-a as it was meant then: srv_A, by its ID.
		undo, err := e.Undo(t.Context(), rewrite, By{Actor: "usr_test", Via: ViaPanel})
		if err != nil {
			t.Fatalf("undoing the rewrite: %v", err)
		}
		apply(t, e, undo)
		for _, ref := range []resource.Ref{project, app.Ref} {
			if got := buildServerIn(t, e, db, ref); got != "srv_A" {
				t.Errorf("after an undo of the rewrite, %s names %q", ref.Name, got)
			}
		}

		// A roll-back to the app's first revision, which named web-a, builds on srv_A too.
		back, err := e.RollBackTo(t.Context(), appID, 1, func(store.Resource, proto.Message) (string, []Note) { return "Roll back web", nil }, By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, back)
		if got := buildServerIn(t, e, db, app.Ref); got != "srv_A" {
			t.Errorf("after a roll-back to before the rename, the app names %q", got)
		}
	})
}

// As the control plane starts, a build setting saved by a server's name before ADR
// 0128 is kept by the ID of the server that had the name then, a removed one too, so
// no server that joins, or is renamed, with the name takes its builds; one that
// meant no server is left as it is, with a "Build server gone" alert, refused on its
// next save, until another is chosen.
func TestBuildServersSavedByNameAreKeptByIDAsTheControlPlaneStartsOnBothStores(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, _, db := setupFleet(t, backend, map[string]float64{"srv_A": .9, "srv_B": .6, "srv_C": .5})
		renameServer(t, db, "srv_A", "web-a")
		renameServer(t, db, "srv_C", "web-c")
		env := production(t, db)
		org := fleetProject(t, db, env).Scope
		project := func(name string) resource.Ref { return resource.Ref{Kind: projectKind, Scope: org, Name: name} }
		save := func(name, builder string) error {
			_, err := e.Propose(t.Context(), Proposal{Summary: "Build " + name + " on " + builder, Actor: "usr_test", Edits: []Edit{{Ref: project(name), Spec: &spec.Project{BuildServer: builderOn(builder)}}}})
			return err
		}
		e.namesAsGiven = true
		for name, builder := range map[string]string{"alpha": "web-a", "charlie": "web-c", "nobody": "web-z"} {
			apply(t, e, propose(t, e, "Make "+name, Edit{Ref: project(name), Spec: &spec.Project{BuildServer: builderOn(builder)}}))
		}
		e.namesAsGiven = false
		time.Sleep(5 * time.Millisecond)
		// web-c leaves the fleet, and another server joins with its name; and another is renamed to web-z.
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			if err := tx.RevokeServer(t.Context(), "srv_C", time.Now()); err != nil {
				return err
			}
			now := time.Now()
			return tx.CreateServer(t.Context(), store.Server{ID: "srv_D", Name: "web-c", CreatedAt: now, CertSerial: "srv_D", CertNotAfter: now})
		}); err != nil {
			t.Fatal(err)
		}
		renameServer(t, db, "srv_B", "web-z")

		if err := e.KeepBuildServersByID(t.Context()); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"alpha": "srv_A", "charlie": "srv_C", "nobody": "web-z"} {
			if got := buildServerIn(t, e, db, project(name)); got != want {
				t.Errorf("%s keeps %q, want %q", name, got, want)
			}
		}
		gone := func() []store.Alert {
			t.Helper()
			var out []store.Alert
			if err := db.View(t.Context(), func(tx *store.Tx) error {
				open, err := tx.OpenAlerts(t.Context())
				for _, a := range open {
					if a.RuleID == store.BuildServerGoneAlertRule {
						out = append(out, a)
					}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return out
		}
		if a := gone(); len(a) != 1 || a[0].SubjectName != "nobody" || a[0].Title != "nobody's build server is gone" || !strings.Contains(a[0].Detail, "web-z") {
			t.Fatalf("the open build-server alerts are %+v", a)
		}
		// Once more, as on the next start: nothing more to do, and no second alert.
		if err := e.KeepBuildServersByID(t.Context()); err != nil {
			t.Fatal(err)
		}
		if a := gone(); len(a) != 1 {
			t.Errorf("a second start opened %d alerts", len(a))
		}

		// The name it held is refused as it's saved again, even now a server has it.
		if err := save("nobody", "web-z"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "nobody's build server web-z is gone") {
			t.Errorf("saving the name that meant no server: %v", err)
		}
		// A removed server is refused, unless the setting held it already.
		if err := save("alpha", "srv_C"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "web-c left the fleet") {
			t.Errorf("choosing a removed server: %v", err)
		}
		if err := save("charlie", "srv_C"); err != nil {
			t.Errorf("a change that keeps the removed server it held: %v", err)
		}
		// Another builder chosen, the alert resolves.
		apply(t, e, propose(t, e, "Build nobody on web-z, by its ID", Edit{Ref: project("nobody"), Spec: &spec.Project{BuildServer: builderOn("srv_B")}}))
		if a := gone(); len(a) != 0 {
			t.Errorf("after another builder was chosen, %d alerts are open", len(a))
		}

		// A roll-back to when alpha named web-a, now that web-a has left the fleet and
		// alpha builds elsewhere, is refused.
		apply(t, e, propose(t, e, "Build alpha on srv_B", Edit{Ref: project("alpha"), Spec: &spec.Project{BuildServer: builderOn("srv_B")}}))
		if err := db.Update(t.Context(), func(tx *store.Tx) error { return tx.RevokeServer(t.Context(), "srv_A", time.Now()) }); err != nil {
			t.Fatal(err)
		}
		var alphaID string
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			r, err := tx.GetResource(t.Context(), string(projectKind), org, "alpha")
			alphaID = r.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_, err := e.RollBackTo(t.Context(), alphaID, 1, func(store.Resource, proto.Message) (string, []Note) { return "Roll back alpha", nil }, By{Actor: "usr_test"})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "web-a left the fleet") {
			t.Errorf("rolling back to a removed builder: %v", err)
		}
	})
}
