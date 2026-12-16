// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"database/sql"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Recreate the empty columns a v0.22.0 preview gets on upgrade.
func legacyPreviewCredentials(t *testing.T, f *previewFixture, env string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+f.dbFile+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(t.Context(), `UPDATE preview_resources SET generated_password = 0, connection_name = '', credentials_checked = 0 WHERE environment_id = ?`, env); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyPreviewDatabasePassword(t *testing.T) {
	ctx := t.Context()
	f := previewWithDatabase(t)
	by := By{Actor: "alice", Via: ViaPanel}
	open, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "feature/real-db", Generation: 1,
		BaseRepositoryID: 100, HeadRepositoryID: 100, Capabilities: []string{"deploy", "shared-values"}, By: by,
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, open)
	env := res.EnvironmentID
	verify := func() {
		t.Helper()
		if err := f.db.View(ctx, func(tx *store.Tx) error {
			r, err := tx.GetResource(ctx, string(variable.SecretKind), env, "DB_PASSWORD")
			if err != nil {
				return err
			}
			row, err := tx.GetPreviewResource(ctx, r.ID)
			if err != nil {
				return err
			}
			if r.Spec == nil || !row.GeneratedPassword || row.ChangeID != r.ChangeID {
				t.Fatal("database password was removed or its generation proof was lost")
			}
			if gen, err := tx.UncheckedPreviewCredentials(ctx, env); err != nil || gen != 0 {
				t.Fatalf("backfill still pending for generation %d: %v", gen, err)
			}
			w, err := tx.GetResource(ctx, string(service.Kind), env, "web")
			if err != nil {
				return err
			}
			dec, err := f.e.decode(ctx, tx, store.InRevision(w.ID, w.Kind, w.Revision), w.Spec)
			if err != nil {
				return err
			}
			if dec.(*resourcev1.Service).GetSecrets()["DB_PASSWORD"] != "DB_PASSWORD" {
				t.Fatal("the preview lost its own link password binding")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	legacyPreviewCredentials(t, f, env)
	redeploy, _, err := f.e.PlanPreviewRedeploy(ctx, PreviewRedeployRequest{PreviewEnvID: env, By: by})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, redeploy)
	verify()

	// A strip can also be the first operation after an upgrade.
	legacyPreviewCredentials(t, f, env)
	strip, err := f.e.PlanPreviewStripSharedValues(ctx, PreviewStripSharedValuesRequest{PreviewEnvID: env})
	if err != nil {
		t.Fatal(err)
	}
	if strip.Empty() {
		t.Fatal("strip did not remove the shared-values capability")
	}
	apply(t, f.e, strip)
	verify()
	if live, shared := f.e.PreviewHoldsSourceSharedValues(ctx, env, f.staging); !live || shared {
		t.Fatal("the preview's own database was classified as shared")
	}
}

func TestLegacyPreviewRootPassword(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		const env = "env_preview"
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			for _, change := range []string{"chg_open", "chg_replace"} {
				if err := tx.CreateChange(ctx, store.Change{ID: change, Summary: "Seed preview", Actor: "test", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: time.Now()}); err != nil {
					return err
				}
			}
			record := func(id, kind, name string) error {
				return tx.RecordPreviewResource(ctx, store.PreviewResource{ResourceID: id, EnvironmentID: env, Generation: 1, ChangeID: "chg_open", Kind: kind, Name: name})
			}
			if err := record(env, "environment", "preview"); err != nil {
				return err
			}
			for i, svc := range []string{"db", "replaced"} {
				if err := record("svc_"+svc, string(service.Kind), svc); err != nil {
					return err
				}
				secret := store.NewRevision{ID: "sec_" + svc, Kind: string(variable.SecretKind), Scope: env, Name: previewRootSecret(env, svc), Change: "chg_open", Position: i + 1, Spec: []byte("sealed"), At: time.Now()}
				if err := record(secret.ID, secret.Kind, secret.Name); err != nil {
					return err
				}
				if _, err := tx.AddRevision(ctx, secret); err != nil {
					return err
				}
				if svc == "replaced" {
					secret.Change = "chg_replace"
					if _, err := tx.AddRevision(ctx, secret); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e := &Engine{db: db}
		if err := e.backfillPreviewCredentials(ctx, env); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := previewGeneratedPasswords(ctx, tx, env, 1)
			if err == nil && (len(got) != 1 || got["sec_db"] != "chg_open") {
				t.Errorf("expected only the unchanged root password, got %v", got)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// A legacy link revision that can't be read proves nothing: the backfill leaves
// its passwords unowned and finishes, rather than failing every teardown,
// redeploy, strip and revocation of the preview for good.
func TestLegacyPreviewUndecodableLinkDoesNotBlockBackfill(t *testing.T) {
	ctx := t.Context()
	f := previewWithDatabase(t)
	by := By{Actor: "alice", Via: ViaPanel}
	open, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "feature/corrupt-link", Generation: 1,
		BaseRepositoryID: 100, HeadRepositoryID: 100, Capabilities: []string{"deploy"}, By: by,
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, open)
	env := res.EnvironmentID
	legacyPreviewCredentials(t, f, env)
	raw, err := sql.Open("sqlite", "file:"+f.dbFile+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Revisions never change in use; damage on disk or a lost sealing key is how
	// one stops decoding. Lift the guard in this test database only.
	if _, err := raw.ExecContext(ctx, `DROP TRIGGER revisions_never_change`); err != nil {
		t.Fatal(err)
	}
	got, err := raw.ExecContext(ctx, `UPDATE revisions SET spec = X'00FF00FF' WHERE number = 1 AND resource_id IN (SELECT id FROM resources WHERE kind = 'link' AND scope = ?)`, env)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := got.RowsAffected(); n == 0 {
		t.Fatal("the preview has no link to corrupt")
	}
	if err := f.e.backfillPreviewCredentials(ctx, env); err != nil {
		t.Fatalf("an undecodable legacy link failed the backfill: %v", err)
	}
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		gen, err := tx.UncheckedPreviewCredentials(ctx, env)
		if err != nil {
			return err
		}
		if gen != 0 {
			t.Fatalf("backfill still pending for generation %d", gen)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
