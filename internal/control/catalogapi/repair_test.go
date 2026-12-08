// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/catalog/snapshot"
	"github.com/dockwell/dockwell/internal/gitfetch"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/catalogsource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestPinRepairRejectsAGapBeforeTheStorePin(t *testing.T) {
	t.Parallel()
	h, p, location := pinHistoryFixture(t, false)
	hist, err := h.pinHistory(t.Context(), p)
	if err != nil || hist.foreign == nil {
		t.Fatalf("the intact history did not identify the store: %v", err)
	}
	// Simulate an incomplete store backup. The revision just before the
	// relabelling is present, so only checking that revision would still match.
	raw, err := sql.Open("sqlite", location)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.ExecContext(t.Context(), "DROP TRIGGER revisions_are_kept"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(t.Context(), "DELETE FROM revisions WHERE resource_id = ? AND number = 2", p.ID); err != nil {
		t.Fatal(err)
	}
	hist, err = h.pinHistory(t.Context(), p)
	if err != nil || hist.foreign != nil {
		t.Fatalf("a gap left evidence for a repair: %v, %v", hist.foreign, err)
	}
}

func TestPinRepairRejectsARevertAsTheRelabellingChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		reverts bool
	}{
		{name: "ordinary change"},
		{name: "revert", reverts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, p, _ := pinHistoryFixture(t, tc.reverts)
			hist, err := h.pinHistory(t.Context(), p)
			if err != nil || hist.foreign == nil {
				t.Fatalf("the fixture did not reach the relabelling check: %v", err)
			}
			source, err := h.repairSource(t.Context(), p, hist)
			if err != nil || (source != nil) == tc.reverts {
				t.Fatalf("repair source = %v, error = %v", source, err)
			}
		})
	}
}

func TestPinRepairDismissalAppliesToOneRelabellingAndSource(t *testing.T) {
	t.Parallel()
	reads := 0
	h := &Handler{logger: slog.New(slog.DiscardHandler), sources: &Sources{
		Fetch: func(context.Context, *http.Client, string, string, string, gitfetch.Limits) (map[string][]byte, error) {
			reads++
			return nil, errors.New("the historical release is unavailable")
		},
	}}
	f := &Follower{h: h}
	p := store.Resource{ID: "prj_db", Scope: "org_test", Name: "db", Revision: 8}
	dismissed := revision.CatalogOrigin{
		Source:     resource.Ref{Kind: catalogsource.Kind, Scope: p.Scope, Name: "store"},
		Repository: "https://example.com/store", Path: "apps", RelabelledBy: "chg_relabel",
	}
	for _, tc := range []struct {
		name, change, repository string
		recheck                  bool
	}{
		{name: "same evidence", change: dismissed.RelabelledBy, repository: dismissed.Repository},
		{name: "later relabelling", change: "chg_later", repository: dismissed.Repository, recheck: true},
		{name: "other repository", change: dismissed.RelabelledBy, repository: "https://example.com/other", recheck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads = 0
			hist := pinHistory{
				project: &resourcev1.Project{Catalog: &resourcev1.CatalogPin{Entry: "db"}}, change: tc.change,
				foreign: &resourcev1.CatalogPin{Catalog: "store", Repository: tc.repository, Path: "apps"},
				own:     []origin{{catalog: "dockwell", repository: snapshot.Repository, path: snapshot.Path, commit: "old"}},
			}
			check := pinRepairCheck{Dismissed: &dismissed}
			offered, err := f.assessPinRepair(t.Context(), p, hist, &check)
			if err != nil || offered || (reads == 1) != tc.recheck || (check.Dismissed == nil) != tc.recheck {
				t.Fatalf("offered = %v, reads = %d, dismissal = %v, error = %v", offered, reads, check.Dismissed, err)
			}
		})
	}
}

// pinHistoryFixture writes the minimum revision records needed to check the
// historical evidence independently of the catalog's normal write paths.
func pinHistoryFixture(t *testing.T, reverts bool) (*Handler, store.Resource, string) {
	t.Helper()
	db, location := storetest.Open(t, store.SQLite)
	h := &Handler{db: db, keeper: secretstest.Keeper(db, resource.NewRegistry(catalogsource.Type{}))}
	ctx := t.Context()
	if _, err := revision.Setup(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	foreign := &resourcev1.CatalogPin{
		Entry: "postgres", Version: "16", Release: 1, File: []byte("services: {}"),
		Catalog: "store", Repository: "https://example.com/store", Path: "entries", Commit: strings.Repeat("a", 40),
	}
	own := proto.CloneOf(foreign)
	own.Catalog, own.Repository, own.Path, own.Commit = DefaultName, snapshot.Repository, snapshot.Path, snapshot.Commit()
	var p store.Resource
	err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		organization, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		at := time.Now()
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_source", State: store.ChangeApplied, CreatedAt: at, Plan: []byte("{}")}); err != nil {
			return err
		}
		source, err := resource.Encode(&resourcev1.CatalogSource{Repository: foreign.GetRepository(), Path: foreign.GetPath(), Commit: foreign.GetCommit()})
		if err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{
			ID: "cat_store", Kind: string(catalogsource.Kind), Scope: organization.ID, Name: "store", Spec: source, Change: "chg_source", At: at,
		}); err != nil {
			return err
		}
		for i, pin := range []*resourcev1.CatalogPin{foreign, foreign, foreign, own} {
			at = at.Add(time.Second)
			change := store.Change{ID: fmt.Sprintf("chg_pin_%d", i), State: store.ChangeApplied, CreatedAt: at, Plan: []byte("{}")}
			if i == 3 && reverts {
				change.Reverts = "chg_pin_2"
			}
			if err := tx.CreateChange(ctx, change); err != nil {
				return err
			}
			spec, err := resource.Encode(&resourcev1.Project{Catalog: pin})
			if err != nil {
				return err
			}
			r, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "prj_pin", Kind: string(scope.ProjectKind), Scope: organization.ID, Name: "db", Spec: spec, Change: change.ID, At: at,
			})
			if err != nil {
				return err
			}
			p = r.Resource
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, p, location
}

func TestRepairReadsHistoricalStoreEntriesWithPlainImageTags(t *testing.T) {
	t.Parallel()
	file, err := fs.ReadFile(snapshot.Entries(), "postgres.yaml")
	if err != nil {
		t.Fatal(err)
	}
	installed, err := catalog.Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	pin := pinTo(installed, origin{}, &catalog.Filled{}, nil)
	for image, digest := range catalog.PinnedDigests(installed.GetCompose()) {
		file = []byte(strings.ReplaceAll(string(file), image+"@"+digest, image))
	}
	h := &Handler{sources: &Sources{Fetch: func(context.Context, *http.Client, string, string, string, gitfetch.Limits) (map[string][]byte, error) {
		return map[string][]byte{"postgres.yaml": file}, nil
	}}}
	source := &resourcev1.CatalogSource{Repository: "https://example.com/store", Format: resourcev1.CatalogFormat_CATALOG_FORMAT_DOCKWELL}
	entry, err := h.repairStoreRelease(t.Context(), "store", source, pin)
	if err != nil || entry == nil {
		t.Fatalf("could not match the historical store's tags to the pinned file: %v", err)
	}
}

func TestUnreadHistoricalCatalogWaitsBeforeAnotherRepairScan(t *testing.T) {
	t.Parallel()
	db, _ := storetest.Open(t, store.SQLite)
	now := time.Now()
	reads := 0
	h := &Handler{db: db, logger: slog.New(slog.DiscardHandler), sources: &Sources{
		Now: func() time.Time { return now },
		Fetch: func(context.Context, *http.Client, string, string, string, gitfetch.Limits) (map[string][]byte, error) {
			reads++
			return nil, errors.New("the repository is unavailable")
		},
	}}
	f := &Follower{h: h}
	p := store.Resource{ID: "prj_db", Name: "db", Revision: 2}
	hist := pinHistory{project: &resourcev1.Project{Catalog: &resourcev1.CatalogPin{Entry: "db"}}, own: []origin{{catalog: "dockwell", repository: snapshot.Repository, path: snapshot.Path, commit: "old"}}}
	checked := pinRepairCheck{Revision: p.Revision}
	if offered, err := f.assessPinRepair(t.Context(), p, hist, &checked); err != nil || offered || reads != 1 {
		t.Fatalf("unread release: offered = %v, reads = %d, error = %v", offered, reads, err)
	}
	if err := db.Update(t.Context(), func(tx *store.Tx) error { return writePinRepairCheck(t.Context(), tx, pinRepairKey(p.ID), checked) }); err != nil {
		t.Fatal(err)
	}
	if _, skip, err := f.checkPinRepair(t.Context(), p); err != nil || !skip {
		t.Fatalf("restart retried an unread release immediately: skip = %v, error = %v", skip, err)
	}
	now = now.Add(25 * time.Hour)
	if _, skip, err := f.checkPinRepair(t.Context(), p); err != nil || skip {
		t.Fatalf("restart did not retry the release after backoff: skip = %v, error = %v", skip, err)
	}
}

func TestRepairComparesTheReleaseAsTheInstallPinnedIt(t *testing.T) {
	t.Parallel()
	e := &catalogv1.Entry{
		Id: "app", Version: "1.27", Release: 3,
		Compose: "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - '8080:80'\n",
	}
	installed := proto.CloneOf(e)
	installed.Compose = catalog.Pin(e.GetCompose(), map[string]string{"nginx:1.27": goodDigest("")})
	pin := pinTo(installed, origin{}, &catalog.Filled{}, nil)
	if !matchesPinnedRelease(pin, e, true) {
		t.Fatal("the converted entry lost its match after digest pinning and port normalization")
	}
	other := proto.CloneOf(installed)
	other.Compose = strings.Replace(other.Compose, goodDigest(""), "sha256:"+strings.Repeat("8", 64), 1)
	if matchesPinnedRelease(pin, other, false) {
		t.Error("a catalog that declares another digest matched the installed release")
	}
	other.Compose = strings.Replace(e.GetCompose(), "8080:80", "8081:80", 1)
	if matchesPinnedRelease(pin, other, true) {
		t.Error("a converted entry with different Compose matched the installed release")
	}
}
