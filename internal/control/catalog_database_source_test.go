// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/catalog/snapshot"
	"github.com/dockwell/dockwell/internal/control/catalogapi"
	"github.com/dockwell/dockwell/internal/gitfetch/gitfetchtest"
	"github.com/dockwell/dockwell/internal/store"
)

const postgresSourceFixture = `id: postgres
name: PostgreSQL
summary: Relational database
category: databases
version: "17.11"
release: 5
license: AGPL-3.0-only
appLicense: PostgreSQL
appSource: https://github.com/postgres/postgres
source:
  repository: https://github.com/Dockwell/catalog
  path: entries/postgres.yaml
inputs:
  - name: POSTGRES_PASSWORD
    label: Database password
    type: INPUT_TYPE_SECRET
    generate: 32
compose: |
  services:
    db:
      image: postgres:17.11@sha256:` + digest1 + `
      environment:
        POSTGRES_PASSWORD: ${POSTGRES_PASSWORD}
`

const bundledPostgresSourceFixture = postgresSourceFixture + `    adminer:
      image: adminer:6.2.0@sha256:` + digest2 + `
`

func TestAStandaloneDatabaseComesFromDockwellsCatalog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	useCatalogDir(t, dir)
	for name, entry := range map[string]string{"postgres.yaml": bundledPostgresSourceFixture, "blog.yaml": blogEntry} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(entry), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	pullsAnything(f.addDockerServer(t))
	c, cat := changeClient(b, b.origin), catalogClient(b)
	removeSource := func(name string) {
		t.Helper()
		res, err := cat.RemoveCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.RemoveCatalogSourceRequest{Name: name}))
		if err != nil {
			t.Fatal(err)
		}
		apply(t, c, res.Msg.GetChange())
	}
	setSource := func(name, repository, path, commit string) {
		t.Helper()
		res, err := cat.SetCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.SetCatalogSourceRequest{
			Name: name, Repository: repository, Path: path, Commit: commit, Format: resourcev1.CatalogFormat_CATALOG_FORMAT_DOCKWELL,
		}))
		if err != nil {
			t.Fatal(err)
		}
		apply(t, c, res.Msg.GetChange())
	}
	install := func(source, project string) {
		t.Helper()
		planned := installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: "postgres", Catalog: source, Project: project})
		if done := apply(t, c, planned); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("installing %s ended %v: %s", project, done.GetState(), done.GetError())
		}
	}
	// The official source has a different name. Its install remembers where it came
	// from after the source is removed.
	removeSource(catalogapi.DefaultName)
	setSource("official", snapshot.Repository, snapshot.Path, snapshot.Commit())
	install("official", "official-db")
	removeSource("official")
	install("", "built-in-db")
	if err := os.Remove(filepath.Join(dir, "postgres.yaml")); err != nil {
		t.Fatal(err)
	}

	// The other source takes the usual name and publishes a verbatim copy of the
	// entry, including its source field.
	other := gitfetchtest.New(t)
	setSource(catalogapi.DefaultName, other.URL, "", other.Commit(map[string]string{"postgres.yaml": bundledPostgresSourceFixture}))
	install(catalogapi.DefaultName, "bundled-db")
	setSource(catalogapi.DefaultName, other.URL, "", other.Commit(map[string]string{"postgres.yaml": postgresSourceFixture}))
	install(catalogapi.DefaultName, "single-db")

	res, err := cat.GetCatalogEntry(t.Context(), connect.NewRequest(&dockwellv1.GetCatalogEntryRequest{Id: "blog"}))
	if err != nil {
		t.Fatal(err)
	}
	options := map[string]*dockwellv1.CatalogNeedOption{}
	for _, option := range res.Msg.GetNeeds() {
		if option.GetService() == "db" {
			options[option.GetProject()] = option
		}
	}
	const bundled = "Part of postgres's install, whose upgrades would change it"
	label := "dockwell (" + strings.TrimPrefix(strings.TrimSuffix(other.URL, "/.git"), "https://") + ")"
	single := "Upgrades from the catalog " + label + " can change this database"
	for project, want := range map[string]string{"official-db": "", "built-in-db": "", "bundled-db": bundled, "single-db": single} {
		if option := options[project]; option == nil || option.GetWhy() != want {
			t.Errorf("%s: listed = %t, reason = %q, want %q", project, option != nil, option.GetWhy(), want)
		}
	}
	if got := options["single-db"].GetBlockingCatalog(); got != label {
		t.Errorf("the single-service database's blocking catalog is %q, want %q", got, label)
	}
	if option := options["single-db"]; option.GetDatabaseBlock() != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_THIRD_PARTY_CATALOG {
		t.Errorf("the single-service database's structured reason is %v", option)
	}
	if option := options["bundled-db"]; option.GetDatabaseBlock() != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_OWNED_BY_INSTALL ||
		option.GetBlockingApp() != "postgres" || option.GetBlockingRelease() != 0 {
		t.Errorf("the bundled database's structured reason is %v", option)
	}
	for _, project := range []string{"official-db", "built-in-db"} {
		if !options[project].GetOwnCatalogDatabase() {
			t.Errorf("%s did not get marked as a database from Dockwell's own catalog", project)
		}
	}
	for _, project := range []string{"bundled-db", "single-db"} {
		if options[project].GetOwnCatalogDatabase() {
			t.Errorf("%s was marked as a database from Dockwell's own catalog", project)
		}
	}
}

func TestAnAlternateInstallKeepsItsOriginWhenNeedsChange(t *testing.T) {
	t.Parallel()
	// Use the existing optional-storage need with the Blog fixture's PostgreSQL need.
	storageFixture, err := os.ReadFile(filepath.Join("testdata", "ghost-storage.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	_, storage, ok := strings.Cut(string(storageFixture), "  - name: storage\n")
	storage, _, found := strings.Cut(storage, "\ncompose:")
	if !ok || !found {
		t.Fatal("the Ghost fixture is missing its storage need")
	}
	entry := strings.Replace(blogEntry, "compose:", "  - name: storage\n"+storage+"\ncompose:", 1)
	entry = strings.Replace(entry, "      ports:", `        STORAGE_DRIVER: ${STORAGE_DRIVER}
        S3_ENDPOINT: ${S3_ENDPOINT}
        S3_REGION: ${S3_REGION}
        S3_BUCKET: ${S3_BUCKET}
        S3_ACCESS_KEY_ID: ${S3_ACCESS_KEY_ID}
        S3_SECRET_ACCESS_KEY: ${S3_SECRET_ACCESS_KEY}
      ports:`, 1)
	dir := t.TempDir()
	useCatalogDir(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "blog.yaml"), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	e := f.addDockerServer(t)
	pullsAnything(e)
	pgEntry, err := os.ReadFile(filepath.Join("..", "catalog", "snapshot", "entries", "postgres.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pgImage := regexp.MustCompile(`image: (postgres:\S+)`).FindSubmatch(pgEntry)[1]
	own := &pgState{roles: map[string]string{"postgres": ""}, databases: map[string]string{"postgres": "postgres"}}
	shared := &pgState{roles: map[string]string{"postgres": ""}, databases: map[string]string{"postgres": "postgres"}}
	e.Registry[string(pgImage)] = own.image()
	e.Registry["postgres:17"] = shared.image()
	c, cat := changeClient(b, b.origin), catalogClient(b)
	compose := dockwellv1connect.NewComposeServiceClient(b, b.origin, connect.WithProtoJSON())
	apply(t, c, importCompose(t, compose, databaseStack, map[string]string{"DB_PASSWORD": "the-administrators"}, false))
	apply(t, c, propose(t, c, "Add uploads", connectionEdit("uploads", &resourcev1.ConnectionSpec{
		Kind: resourcev1.LinkKind_LINK_KIND_S3, Reach: resourcev1.ConnectionReach_CONNECTION_REACH_EVERY,
		S3: &resourcev1.ConnectionS3{Endpoint: "https://s3.example.com", Region: "eu-1", Bucket: "uploads", AccessKeyId: "AKIDEXAMPLE", SecretKey: connectionSecret},
	})))

	other := gitfetchtest.New(t)
	const source, project = "other", "store-blog"
	publish := func(content string) string {
		t.Helper()
		commit := other.Commit(map[string]string{"entries/blog.yaml": content})
		res, err := cat.SetCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.SetCatalogSourceRequest{
			Name: source, Repository: other.URL, Path: "entries", Commit: commit, Format: resourcev1.CatalogFormat_CATALOG_FORMAT_DOCKWELL,
		}))
		if err != nil {
			t.Fatal(err)
		}
		apply(t, c, res.Msg.GetChange())
		return commit
	}
	commit := publish(entry)
	if done := apply(t, c, installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: "blog", Catalog: source, Project: project})); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("install ended %v: %s", done.GetState(), done.GetError())
	}
	newer := strings.NewReplacer("release: 1", "release: 2", "      ports:", "        RELEASE: 2\n      ports:").Replace(entry)
	publish(newer)
	res, err := cat.GetCatalogEntry(t.Context(), connect.NewRequest(&dockwellv1.GetCatalogEntryRequest{Id: "blog", Catalog: source}))
	if err != nil {
		t.Fatal(err)
	}
	var database string
	for _, option := range res.Msg.GetNeeds() {
		if option.GetNeed() == "db" && option.GetProject() != project && option.GetService() == "db" && option.GetWhy() == "" {
			database = option.GetChoice()
			break
		}
	}
	if database == "" {
		t.Fatal("the shared database is missing")
	}
	for _, change := range []struct {
		name, choice string
		startEmpty   bool
	}{
		{name: "db", choice: database},
		{name: "storage", choice: "connection:uploads", startEmpty: true},
	} {
		set, err := cat.SetCatalogNeed(t.Context(), connect.NewRequest(&dockwellv1.SetCatalogNeedRequest{
			Id: project, Need: change.name, Choice: change.choice, StartEmpty: change.startEmpty,
		}))
		if err != nil {
			t.Fatalf("changing %s: %v", change.name, err)
		}
		if done := apply(t, c, set.Msg.GetChange()); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("changing %s ended %v: %s", change.name, done.GetState(), done.GetError())
		}
		list, err := cat.ListCatalogInstalls(t.Context(), connect.NewRequest(&dockwellv1.ListCatalogInstallsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Msg.GetInstalls()) != 1 || list.Msg.GetInstalls()[0].GetProject() != project {
			t.Fatalf("the %s install is missing", project)
		}
		app := list.Msg.GetInstalls()[0]
		pin := app.GetPin()
		if pin.GetCatalog() != source || pin.GetRepository() != other.URL || pin.GetPath() != "entries" || pin.GetCommit() != commit || pin.GetRelease() != 1 {
			t.Fatalf("changing %s rewrote the installed origin or release: %v", change.name, pin)
		}
		if got := app.GetUpgrade().GetRelease(); got != 2 {
			t.Errorf("after changing %s, offered release %d, want release 2 from %s", change.name, got, source)
		}
	}
}

func TestAnAlternateDatabaseInstallUpgradesFromItsOwnSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	useCatalogDir(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "blog.yaml"), []byte(blogEntry), 0o600); err != nil {
		t.Fatal(err)
	}
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	pullsAnything(f.addDockerServer(t))
	c, cat := changeClient(b, b.origin), catalogClient(b)
	other := gitfetchtest.New(t)
	const source, project = "other", "store-db"
	publish := func(release uint32) string {
		t.Helper()
		// The same ID, name and web image make this an alternative to Dockwell's entry.
		version := strconv.FormatUint(uint64(release), 10)
		entry := strings.NewReplacer(
			"release: 5", "release: "+version,
			"inputs:\n", "web:\n  service: adminer\ninputs:\n",
			"    adminer:\n", "        RELEASE: "+strconv.Quote(version)+"\n    adminer:\n",
		).Replace(bundledPostgresSourceFixture)
		commit := other.Commit(map[string]string{"entries/postgres.yaml": entry})
		res, err := cat.SetCatalogSource(t.Context(), connect.NewRequest(&dockwellv1.SetCatalogSourceRequest{
			Name: source, Repository: other.URL, Path: "entries", Commit: commit, Format: resourcev1.CatalogFormat_CATALOG_FORMAT_DOCKWELL,
		}))
		if err != nil {
			t.Fatal(err)
		}
		apply(t, c, res.Msg.GetChange())
		return commit
	}
	installed := func() *dockwellv1.CatalogInstall {
		t.Helper()
		res, err := cat.ListCatalogInstalls(t.Context(), connect.NewRequest(&dockwellv1.ListCatalogInstallsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, app := range res.Msg.GetInstalls() {
			if app.GetProject() == project {
				return app
			}
		}
		t.Fatal("the database install is missing")
		return nil
	}
	check := func(release uint32, commit string) {
		t.Helper()
		pin := installed().GetPin()
		if pin.GetCatalog() != source || pin.GetRepository() != other.URL || pin.GetPath() != "entries" || pin.GetCommit() != commit || pin.GetRelease() != release {
			t.Errorf("release %d: pin is %v", release, pin)
		}
		res, err := cat.GetCatalogEntry(t.Context(), connect.NewRequest(&dockwellv1.GetCatalogEntryRequest{Id: "blog"}))
		if err != nil {
			t.Fatal(err)
		}
		for _, option := range res.Msg.GetNeeds() {
			if option.GetProject() == project && option.GetService() == "db" {
				if why := option.GetWhy(); why != "Part of postgres's install, whose upgrades would change it" {
					t.Errorf("release %d: the database's sharing reason is %q", release, why)
				}
				return
			}
		}
		t.Errorf("release %d: the disabled database choice is missing", release)
	}
	commit := publish(1)
	planned := installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: "postgres", Catalog: source, Project: project})
	if done := apply(t, c, planned); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("install ended %v: %s", done.GetState(), done.GetError())
	}
	check(1, commit)
	for _, release := range []uint32{2, 3} {
		commit = publish(release)
		if got := installed().GetUpgrade().GetRelease(); got != release {
			t.Fatalf("offered release %d, want release %d from the %s catalog", got, release, source)
		}
		res, err := cat.UpgradeCatalogInstall(t.Context(), connect.NewRequest(&dockwellv1.UpgradeCatalogInstallRequest{Id: project, SkipBackup: true}))
		if err != nil {
			t.Fatal(err)
		}
		if done := apply(t, c, res.Msg.GetChange()); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("upgrade to release %d ended %v: %s", release, done.GetState(), done.GetError())
		}
		check(release, commit)
	}
}
