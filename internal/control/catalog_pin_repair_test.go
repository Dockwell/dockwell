// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/catalog/snapshot"
	"github.com/dockwell/dockwell/internal/control/catalogapi"
	"github.com/dockwell/dockwell/internal/gitfetch/gitfetchtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestStartupOffersCatalogPinRepairs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testStartupOffersCatalogPinRepairs)
}

func testStartupOffersCatalogPinRepairs(t *testing.T, backend store.Backend) {
	const (
		source   = "other"
		folder   = "entries"
		repair   = "repair-db"
		needs    = "needs-db"
		switched = "switched-db"
		genuine  = "genuine-db"
		setting  = "catalog.pin-repair-1101"
	)
	dir := t.TempDir()
	useCatalogDir(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "blog.yaml"), []byte(blogEntry), 0o600); err != nil {
		t.Fatal(err)
	}
	logged := &syncBuffer{}
	f := startFullLogging(t, backend, nil, slog.New(slog.NewTextHandler(logged, nil)))
	b := signedIn(t, f)
	pullsAnything(f.addDockerServer(t))
	c, cat := changeClient(b, b.origin), catalogClient(b)
	other := gitfetchtest.New(t)
	publish := func(release int) string {
		t.Helper()
		entry := strings.NewReplacer(
			"release: 5", fmt.Sprintf("release: %d", release),
			"inputs:\n", "web:\n  service: adminer\ninputs:\n",
			"    adminer:\n", fmt.Sprintf("        RELEASE: '%d'\n    adminer:\n", release),
		).Replace(bundledPostgresSourceFixture)
		commit := other.Commit(map[string]string{folder + "/postgres.yaml": entry})
		res, err := cat.SetCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.SetCatalogSourceRequest{
			Name: source, Repository: other.URL, Path: folder, Commit: commit, Format: resourcev1.CatalogFormat_CATALOG_FORMAT_DOCKWELL,
		}))
		if err != nil {
			t.Fatal(err)
		}
		apply(t, c, res.Msg.GetChange())
		return commit
	}
	install := func(from, project string) {
		t.Helper()
		if got := apply(t, c, installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: "postgres", Catalog: from, Project: project})); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("installing %s: %s", project, got.GetError())
		}
	}
	upgrade := func(project string) *dockwellv1.Change {
		t.Helper()
		res, err := cat.UpgradeCatalogInstall(t.Context(), connect.NewRequest(&dockwellv1.UpgradeCatalogInstallRequest{Id: project, SkipBackup: true}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetChange()
	}
	installed := func(name string) *dockwellv1.CatalogInstall {
		t.Helper()
		res, err := cat.ListCatalogInstalls(t.Context(), connect.NewRequest(&dockwellv1.ListCatalogInstallsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, app := range res.Msg.GetInstalls() {
			if app.GetProject() == name {
				return app
			}
		}
		t.Fatalf("missing %s", name)
		return nil
	}
	checkShared := func(want bool) {
		t.Helper()
		res, err := cat.GetCatalogEntry(t.Context(), connect.NewRequest(&dockwellv1.GetCatalogEntryRequest{Id: "blog"}))
		if err != nil {
			t.Fatal(err)
		}
		for _, option := range res.Msg.GetNeeds() {
			if option.GetProject() != repair || option.GetService() != "db" {
				continue
			}
			if offered := option.GetWhy() == "" && option.GetOwnCatalogDatabase(); offered != want {
				t.Fatalf("sharing offered = %v, want %v: %v", offered, want, option)
			}
			return
		}
		t.Fatal("missing the installed database in the picker")
	}

	first := publish(1)
	for _, name := range []string{repair, needs, switched} {
		install(source, name)
	}
	install(catalogapi.DefaultName, genuine)
	second := publish(2)
	for _, name := range []string{repair, switched} {
		applyRelabelledPin(t, f, name, upgrade(name).GetId())
	}
	applyRelabelledPin(t, f, needs, "")
	if done := apply(t, c, upgrade(switched)); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("taking Dockwell's release: %s", done.GetError())
	}
	third := publish(3)
	before := map[string]*resourcev1.CatalogPin{}
	for _, name := range []string{repair, needs, switched, genuine} {
		before[name] = installed(name).GetPin()
		if before[name].GetCatalog() != catalogapi.DefaultName {
			t.Fatalf("%s has no Dockwell origin in the fixture: %v", name, before[name])
		}
	}
	checkShared(true)

	// The existing control plane has never scanned this history. Restart with no
	// agents connected and let Activity show the proposals while they are still away.
	if err := f.stop(); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Update(t.Context(), func(tx *store.Tx) error { return tx.DeleteSetting(t.Context(), setting) }); err != nil {
		t.Fatal(err)
	}
	srv, letIn := f.restart(t, func(*Server) {})
	eventually(t, "the startup pin scan", func() bool {
		var done bool
		if err := f.store.View(t.Context(), func(tx *store.Tx) error {
			_, err := tx.GetSetting(t.Context(), setting)
			done = err == nil
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return done
	})
	if !strings.Contains(logged.String(), "its release changed while it followed Dockwell's catalog\" project="+switched) {
		t.Error("the scan did not report why the install that took Dockwell's release kept its pin")
	}
	// Simulate a stop after the proposals committed but before the pass marked done.
	if err := f.store.Update(t.Context(), func(tx *store.Tx) error { return tx.DeleteSetting(t.Context(), setting) }); err != nil {
		t.Fatal(err)
	}
	if err := srv.catalogs.PlanPinRepairs(t.Context()); err != nil {
		t.Fatal(err)
	}
	plans := slices.DeleteFunc(listChanges(t, c), func(ch *dockwellv1.Change) bool {
		return !strings.HasPrefix(ch.GetSummary(), "Restore the catalog source for ")
	})
	if len(plans) != 2 {
		t.Fatalf("got %d repair plans, want one each for %s and %s", len(plans), repair, needs)
	}
	for _, name := range []string{repair, needs, switched, genuine} {
		if got := installed(name).GetPin(); !proto.Equal(got, before[name]) {
			t.Fatalf("the scan changed %s before review: %v", name, got)
		}
	}
	for _, ch := range plans {
		name := strings.TrimPrefix(ch.GetSummary(), "Restore the catalog source for ")
		commit, ok := map[string]string{repair: second, needs: first}[name]
		if !ok || ch.GetState() != dockwellv1.ChangeState_CHANGE_STATE_PLANNED {
			t.Fatalf("unexpected repair: %v", ch)
		}
		res, err := c.GetChange(t.Context(), connect.NewRequest(&dockwellv1.GetChangeRequest{Id: ch.GetId()}))
		if err != nil {
			t.Fatal(err)
		}
		plan := res.Msg.GetChange()
		notes := notesOf(plan, "catalog_pin_repair")
		if len(notes) != 1 || !strings.Contains(notes[0], commit) || !strings.Contains(notes[0], other.URL) || len(plan.GetPlan().GetServers()) != 0 || len(plan.GetPlan().GetResources()) != 1 {
			t.Fatalf("bad review plan for %s: %v", name, plan.GetPlan())
		}
		if done := apply(t, c, plan); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("applying the pin repair: %s", done.GetError())
		}
		want := proto.CloneOf(before[name])
		want.Catalog, want.Repository, want.Path, want.Commit = source, other.URL, folder, commit
		if got := installed(name).GetPin(); !proto.Equal(got, want) {
			t.Fatalf("repaired %s: %v, want %v", name, got, want)
		}
	}
	letIn()
	waitConnected(t, f, f.lastDocker.id.ServerID, true)
	checkShared(false)
	if got := installed(repair).GetUpgrade().GetRelease(); got != 3 {
		t.Fatalf("next offered release = %d, want 3 from the repaired source", got)
	}
	if done := apply(t, c, upgrade(repair)); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("upgrading from the repaired source: %s", done.GetError())
	}
	if got := installed(repair).GetPin(); got.GetCatalog() != source || got.GetCommit() != third || got.GetRelease() != 3 {
		t.Fatalf("the next upgrade went to %v", got)
	}
}

// applyRelabelledPin replays a real upgrade with the origin the older control
// plane would write. With no upgrade it writes the metadata of a need change,
// which kept its old release and file while it recorded the wrong origin.
func applyRelabelledPin(t *testing.T, f *fullServer, name, upgrade string) {
	t.Helper()
	ctx := t.Context()
	var edits []revision.Edit
	var intent *revision.Intent
	relabel := func(project *resourcev1.Project) {
		pin := project.GetCatalog()
		pin.Catalog, pin.Repository, pin.Path, pin.Commit = catalogapi.DefaultName, snapshot.Repository, snapshot.Path, snapshot.Commit()
	}
	if err := f.store.View(ctx, func(tx *store.Tx) error {
		if upgrade == "" {
			tree, err := scope.Load(ctx, tx)
			if err != nil {
				return err
			}
			r, err := tx.GetResource(ctx, string(scope.ProjectKind), tree.Organization.ID, name)
			if err != nil {
				return err
			}
			decoded, err := f.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			project := decoded.(*resourcev1.Project)
			relabel(project)
			edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: scope.ProjectKind, Scope: r.Scope, Name: name}, Base: r.Revision, Spec: project, Pin: true})
			return nil
		}
		change, err := tx.GetChange(ctx, upgrade)
		if err != nil {
			return err
		}
		plan, err := revision.DecodePlan(change.Plan)
		if err != nil {
			return err
		}
		intent = plan.Intent
		for i := range change.Items {
			item := &change.Items[i]
			spec, err := f.keeper.Decode(ctx, tx, store.InChange(item.ResourceID, item.Kind, upgrade, i), item.Spec)
			if err != nil {
				return err
			}
			project, pin := spec.(*resourcev1.Project)
			if pin {
				relabel(project)
			}
			edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: resource.Kind(item.Kind), Scope: item.Scope, Name: item.Name}, Base: item.BaseRevision, Spec: spec, Pin: pin})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := f.engine.Propose(ctx, revision.Proposal{Summary: "Replay the relabelled pin for " + name, Actor: revision.SystemActor, Edits: edits, Intent: intent})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Apply(context.WithoutCancel(ctx), plan.Change); err != nil {
		t.Fatal(err)
	}
}
