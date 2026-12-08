// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"errors"
	"fmt"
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
		source     = "other"
		folder     = "entries"
		repair     = "repair-db"
		needs      = "needs-db"
		switched   = "switched-db"
		rolledBack = "rolled-back-db"
		genuine    = "genuine-db"
		identical  = "identical-db"
		repointed  = "repointed-db"
		guarded    = "guarded-db"
		dismissed  = "dismissed-db"
	)
	dir := t.TempDir()
	useCatalogDir(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "blog.yaml"), []byte(blogEntry), 0o600); err != nil {
		t.Fatal(err)
	}
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	e := f.addDockerServer(t)
	pullsAnything(e)
	pg := &pgState{roles: map[string]string{"postgres": ""}, databases: map[string]string{"postgres": "postgres"}}
	e.Registry["postgres:17.11@sha256:"+digest1] = pg.image()
	c, cat := changeClient(b, b.origin), catalogClient(b)
	other := gitfetchtest.New(t)
	setSource := func(name, repository, commit string) {
		t.Helper()
		res, err := cat.SetCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.SetCatalogSourceRequest{
			Name: name, Repository: repository, Path: folder, Commit: commit, Format: resourcev1.CatalogFormat_CATALOG_FORMAT_DOCKWELL,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if done := apply(t, c, res.Msg.GetChange()); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("setting %s: %s", name, done.GetError())
		}
	}
	entryAt := func(release int) string {
		return strings.NewReplacer(
			"release: 5", fmt.Sprintf("release: %d", release),
			"inputs:\n", "web:\n  service: adminer\ninputs:\n",
			"    adminer:\n", fmt.Sprintf("        RELEASE: '%d'\n    adminer:\n", release),
		).Replace(bundledPostgresSourceFixture)
	}
	publish := func(release int) string {
		t.Helper()
		commit := other.Commit(map[string]string{folder + "/postgres.yaml": entryAt(release)})
		setSource(source, other.URL, commit)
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
	applyReviewed := func(ch *dockwellv1.Change) *dockwellv1.Change {
		t.Helper()
		if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()}); err != nil {
			t.Fatalf("applying %s: %v", ch.GetSummary(), err)
		}
		return waitChange(t, c, ch.GetId(), "the reviewed change", func(ch *dockwellv1.Change) bool {
			return ch.GetState() == dockwellv1.ChangeState_CHANGE_STATE_APPLIED || ch.GetState() == dockwellv1.ChangeState_CHANGE_STATE_FAILED
		})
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
	checkShared := func(want bool) string {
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
			return option.GetChoice()
		}
		t.Fatal("missing the installed database in the picker")
		return ""
	}

	first := publish(1)
	asDockwell := &resourcev1.CatalogPin{Catalog: catalogapi.DefaultName, Repository: snapshot.Repository, Path: snapshot.Path, Commit: snapshot.Commit()}
	for _, name := range []string{repair, needs, switched, rolledBack, dismissed} {
		install(source, name)
	}
	for _, alias := range []string{"repoint", "guard"} {
		setSource(alias, other.URL, first)
	}
	install("repoint", repointed)
	install("guard", guarded)
	applyRelabelledPin(t, f, repointed, "", asDockwell)
	applyRelabelledPin(t, f, guarded, "", asDockwell)
	applyRelabelledPin(t, f, dismissed, "", asDockwell)
	replacement := gitfetchtest.New(t)
	replacementCommit := replacement.Commit(map[string]string{folder + "/postgres.yaml": entryAt(1)})
	setSource("repoint", replacement.URL, replacementCommit)
	install(catalogapi.DefaultName, genuine)
	second := publish(2)
	for _, name := range []string{repair, switched, rolledBack} {
		applyRelabelledPin(t, f, name, upgrade(name).GetId(), asDockwell)
	}
	applyRelabelledPin(t, f, needs, "", asDockwell)
	if done := applyReviewed(upgrade(switched)); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("taking Dockwell's release: %s", done.GetError())
	}
	tookDockwell := applyReviewed(upgrade(rolledBack))
	if tookDockwell.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("taking the release to undo: %s", tookDockwell.GetError())
	}
	// The same release exists at both origins. Proving the store match alone
	// is insufficient to determine which catalog should supply future upgrades.
	absolute, err := os.ReadFile(filepath.Join("..", "catalog", "snapshot", "entries", "postgres.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	identicalCommit := other.Commit(map[string]string{folder + "/postgres.yaml": string(absolute)})
	setSource(source, other.URL, identicalCommit)
	install(source, identical)
	applyRelabelledPin(t, f, identical, "", asDockwell)
	third := publish(3)
	before := map[string]*resourcev1.CatalogPin{}
	for _, name := range []string{repair, needs, switched, rolledBack, genuine, identical, repointed, guarded, dismissed} {
		before[name] = installed(name).GetPin()
		if before[name].GetCatalog() != catalogapi.DefaultName {
			t.Fatalf("%s has no Dockwell origin in the fixture: %v", name, before[name])
		}
	}
	sharing := installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: "blog", Project: "sharing-blog", Needs: map[string]string{"db": checkShared(true)}})
	if done := applyReviewed(sharing); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("sharing the relabelled database: %s", done.GetError())
	}

	// The existing control plane has never scanned this history. Restart with no
	// agents connected and let Activity show the proposals while they are still away.
	srv, letIn := f.restart(t, func(*Server) {})
	eventually(t, "the startup pin scan", func() bool {
		res, err := cat.ListCatalogInstalls(t.Context(), connect.NewRequest(&dockwellv1.ListCatalogInstallsRequest{}))
		if err != nil {
			return false
		}
		var count int
		for _, app := range res.Msg.GetInstalls() {
			if app.OriginRepairChange != nil {
				count++
			}
		}
		return count == 7
	})
	for _, name := range []string{switched, rolledBack, identical} {
		if got := installed(name).GetOriginRepairChange(); got != "" {
			t.Fatalf("%s received repair %s for a release Dockwell also supplies", name, got)
		}
	}
	for _, name := range []string{genuine, repointed} {
		if got := installed(name).OriginRepairChange; got != nil {
			t.Fatalf("%s has an unexpected catalog source notice %q", name, *got)
		}
	}
	for name, pin := range before {
		if got := installed(name).GetPin(); !proto.Equal(got, pin) {
			t.Fatalf("the scan changed %s before review: %v", name, got)
		}
	}
	planCount := func(want int) []*dockwellv1.Change {
		t.Helper()
		plans := slices.DeleteFunc(listChanges(t, c), func(ch *dockwellv1.Change) bool {
			return !strings.HasPrefix(ch.GetSummary(), "Restore the catalog source for ") ||
				ch.GetState() != dockwellv1.ChangeState_CHANGE_STATE_PLANNED
		})
		if len(plans) != want {
			t.Fatalf("got %d pending repairs, want %d", len(plans), want)
		}
		return plans
	}
	getPlan := func(id string) *dockwellv1.Change {
		t.Helper()
		res, err := c.GetChange(t.Context(), connect.NewRequest(&dockwellv1.GetChangeRequest{Id: id}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetChange()
	}
	if err := srv.catalogs.PlanPinRepairs(t.Context()); err != nil {
		t.Fatal(err)
	}
	planCount(4)
	stale := installed(repair).GetOriginRepairChange()
	rename := func(project, display string) {
		t.Helper()
		apply(t, c, propose(t, c, "Change the project's display name", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(scope.ProjectKind), Name: project},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{DisplayName: display}}},
		}))
	}
	rename(repair, "Database for apps")
	if install := installed(repair); install.OriginRepairChange != nil || install.OriginRepairCatalog != nil {
		t.Fatal("the app page exposed a stale repair notice")
	}
	dropped := installed(dismissed).GetOriginRepairChange()
	if _, err := c.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: dropped})); err != nil {
		t.Fatal(err)
	}
	// The decision must survive both an edit before the discard is read at
	// startup and a later edit after the startup saved it.
	rename(dismissed, "Dismissed database")
	rename(switched, "Dockwell database")
	if install := installed(switched); install.OriginRepairChange == nil || *install.OriginRepairChange != "" || install.OriginRepairCatalog != nil {
		t.Fatal("the kept state vanished after an unrelated change")
	}
	guard := getPlan(installed(guarded).GetOriginRepairChange())
	setSource("guard", replacement.URL, replacementCommit)
	_, err = c.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: guard.GetId(), Fingerprint: guard.GetPlan().GetFingerprint()}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "Restore the source before reviewing a repair") {
		t.Fatalf("applying a repair after the store was repointed: %v", err)
	}
	if err := srv.catalogs.PlanPinRepairs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := installed(repair).GetOriginRepairChange(); got == "" || got == stale {
		t.Fatalf("a later scan failed to replan stale repair %s: %s", stale, got)
	}
	if getPlan(stale).GetState() != dockwellv1.ChangeState_CHANGE_STATE_DISCARDED || installed(dismissed).OriginRepairChange != nil {
		t.Fatal("a retired plan can still be reviewed from the app page")
	}
	dismissedID := installed(dismissed).GetProjectId()
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		_, err := tx.GetSetting(t.Context(), "catalog.pin-repair-1101/"+dismissedID)
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("discarded repair kept its offer: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rename(dismissed, "Renamed again")
	if err := srv.catalogs.PlanPinRepairs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := installed(dismissed).OriginRepairChange; got != nil {
		t.Fatalf("the dismissed repair came back after an unrelated change: %s", *got)
	}
	plans := planCount(2)
	for _, ch := range plans {
		name := strings.TrimPrefix(ch.GetSummary(), "Restore the catalog source for ")
		commit, ok := map[string]string{repair: second, needs: first}[name]
		if !ok || ch.GetState() != dockwellv1.ChangeState_CHANGE_STATE_PLANNED {
			t.Fatalf("unexpected repair: %v", ch)
		}
		if got := installed(name).GetOriginRepairCatalog(); got != source {
			t.Fatalf("the app page for %s names original source %q, want %q", name, got, source)
		}
		res, err := c.GetChange(t.Context(), connect.NewRequest(&dockwellv1.GetChangeRequest{Id: ch.GetId()}))
		if err != nil {
			t.Fatal(err)
		}
		plan := res.Msg.GetChange()
		notes := notesOf(plan, "catalog_pin_repair")
		if len(notes) != 1 || !strings.Contains(notes[0], commit[:12]) || strings.Contains(notes[0], commit) || !strings.Contains(notes[0], other.URL) || len(plan.GetPlan().GetServers()) != 0 || len(plan.GetPlan().GetResources()) != 1 {
			t.Fatalf("bad review plan for %s: %v", name, plan.GetPlan())
		}
		if name == repair && (!strings.Contains(notes[0], "Connections from sharing-blog stay in place") || !strings.Contains(notes[0], "can change the database they share")) {
			t.Fatalf("the plan does not tell sharing-blog what changes: %v", notes)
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
	if done := applyReviewed(upgrade(repair)); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("upgrading from the repaired source: %s", done.GetError())
	}
	if got := installed(repair).GetPin(); got.GetCatalog() != source || got.GetCommit() != third || got.GetRelease() != 3 {
		t.Fatalf("the next upgrade went to %v", got)
	}
	undo, err := c.UndoChange(t.Context(), connect.NewRequest(&dockwellv1.UndoChangeRequest{Id: tookDockwell.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if done := applyReviewed(undo.Msg.GetChange()); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("undoing Dockwell's release: %s", done.GetError())
	}
	returned := installed(rolledBack)
	if pin := returned.GetPin(); pin.GetRelease() != 2 || pin.GetCatalog() != catalogapi.DefaultName {
		t.Fatalf("undo didn't put back the relabelled release: %v", pin)
	}
	if returned.OriginRepairChange != nil {
		t.Fatal("the kept state survived a change to the pinned release")
	}
	if err := srv.catalogs.PlanPinRepairs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := installed(rolledBack).GetOriginRepairChange(); got == "" {
		t.Fatal("the install that undid Dockwell's release did not get a repair plan")
	}
}

func TestStartupOffersStoreToStorePinRepairs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testStartupOffersStoreToStorePinRepairs)
}

func testStartupOffersStoreToStorePinRepairs(t *testing.T, backend store.Backend) {
	const (
		original = "zeta-store"
		recorded = "alpha-store"
		entry    = "repair-widget"
		matched  = "matching-widget"
		repair   = "repair-me"
		dismiss  = "dismiss-me"
		guarded  = "pending-repoint"
		removed  = "pending-removal"
		repoint  = "previous-repoint"
	)
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	pullsAnything(f.addDockerServer(t))
	c, cat := changeClient(b, b.origin), catalogClient(b)
	a, bRepo, replacement := gitfetchtest.New(t), gitfetchtest.New(t), gitfetchtest.New(t)
	setSource := func(name, repo, commit string) {
		t.Helper()
		res, err := cat.SetCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.SetCatalogSourceRequest{
			Name: name, Repository: repo, Commit: commit,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := apply(t, c, res.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("setting %s: %s", name, got.GetError())
		}
	}
	entryAt := func(id string, release int) string {
		return strings.Replace(sourceEntry(id, release), "        PASSWORD: ${PASSWORD}",
			fmt.Sprintf("        PASSWORD: ${PASSWORD}\n        RELEASE: '%d'", release), 1)
	}
	publish := func(repo *gitfetchtest.Repo, name string, release, matchingRelease int) string {
		t.Helper()
		commit := repo.Commit(map[string]string{
			entry + ".yaml": entryAt(entry, release), matched + ".yaml": entryAt(matched, matchingRelease),
		})
		setSource(name, repo.URL, commit)
		return commit
	}
	publish(a, original, 1, 1)
	wrongCommit := publish(bRepo, recorded, 7, 1)
	setSource("guard-store", bRepo.URL, wrongCommit)
	setSource("removed-store", bRepo.URL, wrongCommit)
	setSource("repointed-store", bRepo.URL, wrongCommit)
	res, err := cat.GetCatalogEntry(t.Context(), connect.NewRequest(&dockwellv1.GetCatalogEntryRequest{Id: entry}))
	if err != nil || !slices.Equal(res.Msg.GetCatalogs(), []string{recorded, "guard-store", "removed-store", "repointed-store", original}) {
		t.Fatalf("the fixture did not list the recorded store first: %v, %v", res, err)
	}
	for _, name := range []string{repair, dismiss, guarded, removed, repoint, matched} {
		id := entry
		if name == matched {
			id = matched
		}
		plan := installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: id, Catalog: original, Project: name})
		if got := apply(t, c, plan); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("installing %s: %s", name, got.GetError())
		}
	}
	upgrade := func(name string) *dockwellv1.Change {
		t.Helper()
		res, err := cat.UpgradeCatalogInstall(t.Context(), connect.NewRequest(&dockwellv1.UpgradeCatalogInstallRequest{Id: name, SkipBackup: true}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetChange()
	}
	wantCommit := publish(a, original, 2, 1)
	as := &resourcev1.CatalogPin{Catalog: recorded, Repository: bRepo.URL, Commit: wrongCommit}
	applyRelabelledPin(t, f, repair, upgrade(repair).GetId(), as)
	applyRelabelledPin(t, f, dismiss, "", as)
	applyRelabelledPin(t, f, matched, "", as)
	for name, source := range map[string]string{guarded: "guard-store", removed: "removed-store", repoint: "repointed-store"} {
		pin := proto.CloneOf(as)
		pin.Catalog = source
		applyRelabelledPin(t, f, name, "", pin)
	}
	// Prove the scan compares against the recorded commit even after it moves on,
	// and uses the original store's commit at the time of the upgrade.
	publish(bRepo, recorded, 8, 8)
	nextCommit := publish(a, original, 3, 3)
	repointedCommit := publish(replacement, "repointed-store", 9, 9)
	installOf := func(name string) *dockwellv1.CatalogInstall {
		t.Helper()
		res, err := cat.ListCatalogInstalls(t.Context(), connect.NewRequest(&dockwellv1.ListCatalogInstallsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, install := range res.Msg.GetInstalls() {
			if install.GetProject() == name {
				return install
			}
		}
		t.Fatalf("missing install %s", name)
		return nil
	}
	before := installOf(repair).GetPin()
	if before.GetCatalog() != recorded || before.GetCommit() != wrongCommit || before.GetRelease() != 2 {
		t.Fatalf("wrong pin in fixture: %v", before)
	}
	srv, letIn := f.restart(t, func(*Server) {})
	eventually(t, "the store-to-store repair plans", func() bool {
		res, err := cat.ListCatalogInstalls(t.Context(), connect.NewRequest(&dockwellv1.ListCatalogInstallsRequest{}))
		if err != nil {
			return false
		}
		waiting := []string{repair, dismiss, guarded, removed}
		var count int
		for _, install := range res.Msg.GetInstalls() {
			if slices.Contains(waiting, install.GetProject()) && install.GetOriginRepairChange() != "" {
				count++
			}
		}
		return count == len(waiting)
	})
	if err := srv.catalogs.PlanPinRepairs(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{matched, repoint} {
		if install := installOf(name); install.OriginRepairChange != nil || install.OriginRepairCatalog != nil {
			t.Fatalf("%s received an unsafe repair notice: %v", name, install)
		}
	}
	pending := installOf(repair)
	if pending.GetOriginRepairCatalog() != original {
		t.Fatalf("app page names original source %q, want %q", pending.GetOriginRepairCatalog(), original)
	}
	stale := pending.GetOriginRepairChange()
	activity := listChanges(t, c)
	if !slices.ContainsFunc(activity, func(ch *dockwellv1.Change) bool { return ch.GetId() == stale }) {
		t.Fatalf("the repair %s is missing from Activity", stale)
	}
	if got := installOf(repair).GetPin(); !proto.Equal(got, before) {
		t.Fatalf("the scan changed the pin before review: %v", got)
	}
	dropped := installOf(dismiss).GetOriginRepairChange()
	if _, err := c.DiscardChange(t.Context(), connect.NewRequest(&dockwellv1.DiscardChangeRequest{Id: dropped})); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{repair, dismiss} {
		apply(t, c, propose(t, c, "Change the project's display name", &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(scope.ProjectKind), Name: name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{DisplayName: "Renamed " + name}}},
		}))
	}
	guard := getChange(t, c, installOf(guarded).GetOriginRepairChange())
	setSource("guard-store", replacement.URL, repointedCommit)
	if _, err := c.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id: guard.GetId(), Fingerprint: guard.GetPlan().GetFingerprint(),
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "the catalog guard-store now reads a different repository or folder, so this repair can no longer be checked. Discard the plan") {
		t.Fatalf("applying a repair after repointing the recorded store: %v", err)
	}
	removedPlan := getChange(t, c, installOf(removed).GetOriginRepairChange())
	removal, err := cat.RemoveCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.RemoveCatalogSourceRequest{Name: "removed-store"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := apply(t, c, removal.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("removing the recorded store: %s", got.GetError())
	}
	if _, err := c.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id: removedPlan.GetId(), Fingerprint: removedPlan.GetPlan().GetFingerprint(),
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "the catalog removed-store was removed, so this repair can no longer be checked. Discard the plan") {
		t.Fatalf("applying a repair after removing the recorded store: %v", err)
	}
	if err := srv.catalogs.PlanPinRepairs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := installOf(dismiss).OriginRepairChange; got != nil {
		t.Fatalf("a dismissed repair returned after a project edit: %s", *got)
	}
	for _, name := range []string{guarded, removed} {
		if install := installOf(name); install.OriginRepairChange != nil || install.OriginRepairCatalog != nil {
			t.Fatalf("a stale repair returned after the recorded store changed: %v", install)
		}
	}
	id := installOf(repair).GetOriginRepairChange()
	if id == "" || id == stale || getChange(t, c, stale).GetState() != dockwellv1.ChangeState_CHANGE_STATE_DISCARDED {
		t.Fatalf("the stale offer %s was not replaced: %s", stale, id)
	}
	plan := getChange(t, c, id)
	notes := notesOf(plan, "catalog_pin_repair")
	if len(notes) != 1 || !strings.Contains(notes[0], "installed from the catalog "+recorded) ||
		!strings.Contains(notes[0], "Applying restores the catalog "+original) ||
		!strings.Contains(notes[0], wantCommit[:12]) || len(plan.GetPlan().GetServers()) != 0 || len(plan.GetPlan().GetResources()) != 1 {
		t.Fatalf("unexpected plan for the store-to-store repair: %v", plan.GetPlan())
	}
	if got := apply(t, c, plan); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("applying the store-to-store repair: %s", got.GetError())
	}
	want := proto.CloneOf(before)
	want.Catalog, want.Repository, want.Commit = original, a.URL, wantCommit
	if got := installOf(repair).GetPin(); !proto.Equal(got, want) {
		t.Fatalf("repaired pin = %v, want %v", got, want)
	}
	letIn()
	waitConnected(t, f, f.lastDocker.id.ServerID, true)
	if got := installOf(repair).GetUpgrade().GetRelease(); got != 3 {
		t.Fatalf("next release = %d, want 3 from the restored store", got)
	}
	if got := apply(t, c, upgrade(repair)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("upgrading from the restored store: %s", got.GetError())
	}
	if got := installOf(repair).GetPin(); got.GetCommit() != nextCommit || got.GetCatalog() != original {
		t.Fatalf("the next upgrade went to %v", got)
	}
}

// applyRelabelledPin replays a real upgrade with the origin the older control
// plane would write. With no upgrade it writes the metadata of a need change,
// which kept its old release and file while it recorded the wrong origin.
func applyRelabelledPin(t *testing.T, f *fullServer, name, upgrade string, as *resourcev1.CatalogPin) {
	t.Helper()
	ctx := t.Context()
	var edits []revision.Edit
	var intent *revision.Intent
	relabel := func(project *resourcev1.Project) {
		pin := project.GetCatalog()
		pin.Catalog, pin.Repository, pin.Path, pin.Commit = as.GetCatalog(), as.GetRepository(), as.GetPath(), as.GetCommit()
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
