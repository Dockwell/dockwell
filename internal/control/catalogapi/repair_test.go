// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"context"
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
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, recorded := range []string{DefaultName, "other-store"} {
			t.Run(recorded, func(t *testing.T) {
				h, p, location := pinHistoryFixture(t, backend, "", "store", "store", "store", recorded)
				hist, err := h.pinHistory(t.Context(), p)
				if err != nil || hist.original == nil {
					t.Fatalf("the intact history did not identify the store: %v", err)
				}
				// The revision just before the relabelling is still present.
				drop := "DROP TRIGGER revisions_are_kept"
				if backend == store.Postgres {
					drop += " ON revisions"
				}
				storetest.Exec(t, location, drop)
				storetest.Exec(t, location, "DELETE FROM revisions WHERE resource_id = 'prj_pin' AND number = 2")
				hist, err = h.pinHistory(t.Context(), p)
				if err != nil || hist.original != nil {
					t.Fatalf("a gap left evidence for a repair: %v, %v", hist.original, err)
				}
			})
		}
	})
}

func TestPinRepairChecksTheRelabellingChange(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, recorded := range []string{DefaultName, "other-store"} {
			for _, change := range []string{"ordinary", "revert", "release-without-upgrade"} {
				t.Run(recorded+"/"+change, func(t *testing.T) {
					h, p, _ := pinHistoryFixture(t, backend, change, "store", "store", "store", recorded)
					hist, err := h.pinHistory(t.Context(), p)
					if err != nil || hist.original == nil {
						t.Fatalf("the fixture did not reach the relabelling check: %v", err)
					}
					source, err := h.repairSource(t.Context(), p, hist)
					if err != nil || (source != nil) != (change == "ordinary") {
						t.Fatalf("repair source = %v, error = %v", source, err)
					}
				})
			}
		}
	})
}

func TestPinRepairRejectsOtherSourceTransitions(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, catalogs := range [][]string{
			{DefaultName, "other-store"},
			{"store", DefaultName, "other-store"},
			{"store", "other-store", DefaultName},
		} {
			t.Run(strings.Join(catalogs, "-to-"), func(t *testing.T) {
				h, p, _ := pinHistoryFixture(t, backend, "", catalogs...)
				hist, err := h.pinHistory(t.Context(), p)
				if err != nil || hist.project == nil || hist.original != nil {
					t.Fatalf("unexpected evidence for a repair: %v, %v", hist.original, err)
				}
			})
		}
	})
}

func TestDockwellPinRepairUsesTheSourceHistoryAtRelabelling(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, change := range []string{"repoint-and-return", "later-format", "earlier-pin-without-file"} {
			t.Run(change, func(t *testing.T) {
				h, p, _ := pinHistoryFixture(t, backend, change, "store", "store", DefaultName)
				hist, err := h.pinHistory(t.Context(), p)
				if err != nil || hist.original == nil {
					t.Fatalf("the history did not identify the original store: %v", err)
				}
				source, err := h.repairSource(t.Context(), p, hist)
				if err != nil || source.GetCommit() != hist.original.GetCommit() ||
					source.GetFormat() != resourcev1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED {
					t.Fatalf("repair source = %v, error = %v", source, err)
				}
			})
		}
	})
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
				project: &resourcev1.Project{Catalog: &resourcev1.CatalogPin{Entry: "db", Catalog: DefaultName, Repository: snapshot.Repository, Path: snapshot.Path}}, change: tc.change,
				original: &resourcev1.CatalogPin{Catalog: "store", Repository: tc.repository, Path: "apps"},
				recorded: []origin{{catalog: DefaultName, repository: snapshot.Repository, path: snapshot.Path, commit: "old"}},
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
func pinHistoryFixture(t *testing.T, backend store.Backend, changeKind string, catalogs ...string) (*Handler, store.Resource, string) {
	t.Helper()
	db, location := storetest.Open(t, backend)
	h := &Handler{db: db, keeper: secretstest.Keeper(db, resource.NewRegistry(catalogsource.Type{}))}
	ctx := t.Context()
	if _, err := revision.Setup(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	original := &resourcev1.CatalogSource{Repository: "https://example.com/store", Path: "entries", Commit: strings.Repeat("a", 40)}
	var p store.Resource
	err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		organization, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		at := time.Now()
		addSource := func(id string, source *resourcev1.CatalogSource) error {
			at = at.Add(time.Second)
			if err := tx.CreateChange(ctx, store.Change{ID: id, State: store.ChangeApplied, CreatedAt: at, Plan: []byte("{}")}); err != nil {
				return err
			}
			body, err := resource.Encode(source)
			if err != nil {
				return err
			}
			_, err = tx.AddRevision(ctx, store.NewRevision{
				ID: "cat_store", Kind: string(catalogsource.Kind), Scope: organization.ID, Name: "store", Spec: body, Change: id, At: at,
			})
			return err
		}
		if err := addSource("chg_source", original); err != nil {
			return err
		}
		for i, name := range catalogs {
			pin := &resourcev1.CatalogPin{
				Entry: "postgres", Version: "16", Release: 1, File: []byte("services: {}"),
				Catalog: name, Repository: "https://example.com/" + name, Path: "entries", Commit: original.GetCommit(),
			}
			if name == DefaultName {
				pin.Repository, pin.Path, pin.Commit = snapshot.Repository, snapshot.Path, snapshot.Commit()
			}
			if i == 0 && changeKind == "earlier-pin-without-file" {
				pin.File = nil
			}
			at = at.Add(time.Second)
			change := store.Change{ID: fmt.Sprintf("chg_pin_%d", i), State: store.ChangeApplied, CreatedAt: at, Plan: []byte("{}")}
			if i == len(catalogs)-1 {
				switch changeKind {
				case "revert":
					change.Reverts = fmt.Sprintf("chg_pin_%d", i-1)
				case "release-without-upgrade":
					pin.Release++
				}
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
		switch changeKind {
		case "repoint-and-return":
			away := proto.CloneOf(original)
			away.Repository = "https://example.com/repointed"
			if err := addSource("chg_repoint", away); err != nil {
				return err
			}
			return addSource("chg_return", original)
		case "later-format":
			newer := proto.CloneOf(original)
			newer.Format = resourcev1.CatalogFormat_CATALOG_FORMAT_COOLIFY
			return addSource("chg_format", newer)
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
	hist := pinHistory{
		project:  &resourcev1.Project{Catalog: &resourcev1.CatalogPin{Entry: "db", Catalog: DefaultName, Repository: snapshot.Repository, Path: snapshot.Path}},
		recorded: []origin{{catalog: DefaultName, repository: snapshot.Repository, path: snapshot.Path, commit: "old"}},
	}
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
