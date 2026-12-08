// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"context"
	"errors"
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
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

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
	if skip, err := f.checkPinRepair(t.Context(), p); err != nil || !skip {
		t.Fatalf("restart retried an unread release immediately: skip = %v, error = %v", skip, err)
	}
	now = now.Add(25 * time.Hour)
	if skip, err := f.checkPinRepair(t.Context(), p); err != nil || skip {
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
