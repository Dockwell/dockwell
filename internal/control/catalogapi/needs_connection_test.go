// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/catalog"
)

func TestCatalogNeedOptionConnectionBlock(t *testing.T) {
	s3 := catalogv1.Kind_KIND_S3
	smtp := catalogv1.Kind_KIND_SMTP
	prefix := &catalogv1.NeedSet{Part: catalogv1.Part_PART_KEY_PREFIX}
	url := &catalogv1.NeedSet{Part: catalogv1.Part_PART_URL}
	secure := &catalogv1.NeedSet{
		Part:  catalogv1.Part_PART_SECURITY,
		Words: []*catalogv1.NeedWord{{Value: "starttls", Word: "false"}, {Value: "tls", Word: "true"}, {Value: "none", Word: "false"}},
	}
	insecure := &catalogv1.NeedSet{
		Part:  catalogv1.Part_PART_SECURITY,
		Words: []*catalogv1.NeedWord{{Value: "starttls", Word: "true"}, {Value: "tls", Word: "true"}, {Value: "none", Word: "false"}},
	}
	for _, tt := range []struct {
		name string
		conn catalog.ConnectionWay
		set  *catalogv1.NeedSet
		code dockwellv1.CatalogConnectionBlock
		why  string
	}{
		{
			"storage reserved for one app",
			catalog.ConnectionWay{Kind: s3, Serves: true, Apart: true},
			prefix,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_NOT_SHARED, "it serves another app already, and isn't shared",
		},
		{
			"mail reserved for one app",
			catalog.ConnectionWay{Kind: smtp, Security: "tls", Serves: true},
			secure,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_NOT_SHARED, "it serves another app already, and isn't shared",
		},
		{
			"app needs whole bucket",
			catalog.ConnectionWay{Kind: s3, Serves: true, Shared: true, Apart: true},
			nil,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_APP_NEEDS_BUCKET_ROOT, "it serves another app already, and this app can't keep to a prefix of the bucket, so their files would mix",
		},
		{
			"unshared bucket with unisolated files",
			catalog.ConnectionWay{Kind: s3, Serves: true},
			prefix,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_BUCKET_PREFIX_NOT_ISOLATED, "another app's link doesn't say which prefix its app keeps to, so nothing keeps their files apart",
		},
		{
			"shared bucket with unisolated files",
			catalog.ConnectionWay{Kind: s3, Serves: true, Shared: true},
			prefix,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_BUCKET_PREFIX_NOT_ISOLATED, "another app's link doesn't say which prefix its app keeps to, so nothing keeps their files apart",
		},
		{
			"app takes a single storage URL",
			catalog.ConnectionWay{Kind: s3, Serves: true},
			url,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_STORAGE_URL_UNSUPPORTED, "the app reads its storage as one URL, which a connection can't give yet",
		},
		{
			"app cannot require STARTTLS",
			catalog.ConnectionWay{Kind: smtp, Security: "starttls", Serves: true},
			secure,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_SMTP_STARTTLS_UNSUPPORTED, "the app can't be told to require STARTTLS",
		},
		{
			"mail URL cannot require STARTTLS",
			catalog.ConnectionWay{Kind: smtp, Security: "starttls"},
			url,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_SMTP_STARTTLS_UNSUPPORTED, "the app can't be told to require STARTTLS",
		},
		{
			"app cannot start with TLS",
			catalog.ConnectionWay{Kind: smtp, Security: "tls"},
			insecure,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_SMTP_IMPLICIT_TLS_UNSUPPORTED, "the app can't be told to use TLS from the start",
		},
		{
			"app cannot use plaintext",
			catalog.ConnectionWay{Kind: smtp, Security: "none"},
			secure,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_SMTP_PLAINTEXT_UNSUPPORTED, "the app can't be told to go without TLS",
		},
		{
			"usable shared storage",
			catalog.ConnectionWay{Kind: s3, Serves: true, Shared: true, Apart: true},
			prefix,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_UNSPECIFIED, "",
		},
		{
			"usable shared mail",
			catalog.ConnectionWay{Kind: smtp, Security: "tls", Serves: true, Shared: true},
			secure,
			dockwellv1.CatalogConnectionBlock_CATALOG_CONNECTION_BLOCK_UNSPECIFIED, "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := &catalogv1.Need{Name: "external", Kind: tt.conn.Kind}
			if tt.set != nil {
				n.Sets = []*catalogv1.NeedSet{tt.set}
			}
			e := &catalogv1.Entry{Needs: []*catalogv1.Need{n}}
			tt.conn.Name = "saved"
			ways := catalog.WithConnections(e, map[string][]catalog.Way{}, []catalog.ConnectionWay{tt.conn})
			options := needOptions(e, ways)
			if len(options) != 1 || options[0].GetConnection() != "saved" ||
				options[0].GetConnectionBlock() != tt.code || options[0].GetWhy() != tt.why {
				t.Fatalf("options = %v, want a saved connection with %s and why %q", options, tt.code, tt.why)
			}
		})
	}
}

// A release that adds storage, met by a connection, says in its plan that the app
// keeps its files on that connection, never that a database of its own meets it
// (the slice 1 review, M2).
func TestNewNeedWordsNameTheConnection(t *testing.T) {
	e := &catalogv1.Entry{Name: "Ghost", Version: "6.73.0", Needs: []*catalogv1.Need{{Name: "storage", Label: "Storage", Kind: catalogv1.Kind_KIND_S3}}}
	w := catalog.Way{Need: e.GetNeeds()[0], Connection: &catalog.ConnectionWay{Name: "uploads", Label: "Uploads"}}
	if got, want := newNeedWords(e, "storage", w), "Ghost 6.73.0 needs storage, which it didn't before, so it keeps its files on the connection Uploads"; got != want {
		t.Errorf("the plan says %q, want %q", got, want)
	}
}

// checksFor stands in for the agent's check of a connection, answering as told and
// keeping what it was asked.
type checksFor struct {
	checked bool
	err     error
	asked   []string
}

func (c *checksFor) CheckBeforeLinking(_ context.Context, name, server, env, app, prefix string, presign bool) (bool, error) {
	c.asked = append(c.asked, fmt.Sprintf("%s %s %s %s %s %v", name, server, env, app, prefix, presign))
	return c.checked, c.err
}

// An install checks the connection it links to from the app's server, under the
// app's prefix, presigning where the need asks: a check that passes plans with no
// note, one that fails refuses, and one nothing can make plans with the note that
// says so (ADR 0099, slice 2).
func TestAnInstallChecksTheConnectionFromTheAppsServer(t *testing.T) {
	need := &catalogv1.Need{
		Name: "storage", Label: "Storage", Kind: catalogv1.Kind_KIND_S3,
		Accepts: []*catalogv1.NeedAccept{{Kind: catalogv1.Kind_KIND_S3, Features: []catalogv1.Feature{catalogv1.Feature_FEATURE_PRESIGNED_URLS}}},
	}
	e := &catalogv1.Entry{Name: "Ghost", Needs: []*catalogv1.Need{need}}
	w := catalog.Way{Need: need, Connection: &catalog.ConnectionWay{Name: "uploads", Label: "Uploads", Prefix: "site/"}}

	passes := &checksFor{checked: true}
	h := &Handler{checks: passes}
	if notes, err := h.checkConnection(t.Context(), e, w, "srv_1", ""); err != nil || len(notes) != 0 {
		t.Errorf("a check that passes plans with %v, %v", notes, err)
	}
	if !slices.Equal(passes.asked, []string{"uploads srv_1   site/ true"}) {
		t.Errorf("the check was asked %v", passes.asked)
	}
	fails := &checksFor{err: errors.New("the bucket refused the check")}
	if _, err := (&Handler{checks: fails}).checkConnection(t.Context(), e, w, "srv_1", ""); err == nil {
		t.Error("a check that fails plans")
	}
	for _, h := range []*Handler{{checks: &checksFor{}}, {}} {
		notes, err := h.checkConnection(t.Context(), e, w, "srv_1", "")
		if err != nil || len(notes) != 1 || notes[0].Reason != ConnectionUncheckedNote {
			t.Errorf("a check nothing can make plans with %v, %v", notes, err)
		}
	}
}
