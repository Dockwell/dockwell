// SPDX-License-Identifier: AGPL-3.0-only

package githooks

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/gitlab"
	"github.com/dockwell/dockwell/internal/control/gitlab/gltest"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestRestoreHoldsGitLabWorkUntilTheResumePlansApply(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		now := time.Now().UTC()
		raw := bytes.Repeat([]byte{0x42}, 32)
		key, err := seal.FromBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		phrase := controlbackup.GeneratePhrase()
		recovery := controlbackup.NewRecovery(phrase, now)
		changeID := id.New(id.Change)
		operations := []string{"create", "rotate", "remove"}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.PutSetting(ctx, "install.id", []byte(id.New("ins"))); err != nil {
				return err
			}
			if err := tx.InitControlBackup(ctx, id.New("gen"), recovery.ID, []byte("sealed")); err != nil {
				return err
			}
			if err := tx.CreateChange(ctx, store.Change{
				ID: changeID, Actor: "user:owner", State: store.ChangeApplied,
				CreatedAt: now, Summary: "Fixture", Plan: []byte(`{}`),
			}); err != nil {
				return err
			}
			for _, op := range operations {
				serviceID, hookID := "svc_"+op, "ghk_"+op
				if _, err := tx.AddRevision(ctx, store.NewRevision{ID: serviceID, Kind: "service", Name: op, Scope: "env_fixture", Change: changeID, At: now, Spec: []byte{1}}); err != nil {
					return err
				}
				if err := tx.CreateGitHook(ctx, store.GitHook{
					ID: hookID, ResourceID: serviceID, UserID: "usr_fixture", Via: store.ViaGitLab, CreatedAt: now, SecretAt: now,
					Secret: key.Seal("git-hook:"+hookID, []byte("first")),
				}); err != nil {
					return err
				}
				reg := store.GitHookRegistration{
					HookID: hookID, ServiceID: serviceID, ConnectionID: "glc_fixture", ConnectionRevision: 1,
					InstanceURL: "https://gitlab.example.com", ProjectPath: "acme/" + op, URL: "https://panel.example.com/hooks/git/" + hookID,
				}
				if err := tx.AddGitHookRegistration(ctx, reg); err != nil {
					return err
				}
				switch op {
				case "rotate":
					if err := tx.RenewGitHookRegistration(ctx, hookID, key.Seal("git-hook:"+hookID, []byte("second")), now.Add(time.Hour)); err != nil {
						return err
					}
				case "remove":
					if err := tx.DeleteGitHook(ctx, hookID); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		dir := t.TempDir()
		file := filepath.Join(dir, "snapshot.db")
		snap, err := db.SnapshotControl(ctx, file)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var bundle bytes.Buffer
		if err := controlbackup.SealBundle(&bundle, bytes.NewReader(snapshot), int64(len(snapshot)), raw, controlbackup.Header{
			Install: snap.Install, Bundle: id.New("cbk"), Generation: snap.Backup.Generation,
			GenerationID: snap.Backup.GenerationID, Schema: snap.Schema, Version: "v1.0.0", Taken: now,
		}, recovery); err != nil {
			t.Fatal(err)
		}
		restoredDir := filepath.Join(dir, "restored")
		if _, err := controlbackup.Extract(ctx, &bundle, phrase, restoredDir); err != nil {
			t.Fatal(err)
		}
		restored, err := store.Open(ctx, filepath.Join(restoredDir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer restored.Close()

		fake := gltest.New()
		defer fake.Close()
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			fake.ServeHTTP(w, r)
		}))
		defer server.Close()
		api := &gitlab.Client{HTTP: server.Client(), TestBase: server.URL}
		for _, op := range []string{"rotate", "remove"} {
			if _, err := api.SaveProjectHook(ctx, "https://gitlab.example.com", gltest.TokenAPI, "acme/"+op,
				"https://panel.example.com/hooks/git/ghk_"+op, "first", 0); err != nil {
				t.Fatal(err)
			}
		}
		calls.Store(0)
		login, err := auth.New(auth.Config{DB: restored, Key: key, Logger: slog.Default()})
		if err != nil {
			t.Fatal(err)
		}
		engine := revision.New(restored, resource.NewRegistry(), nil, nil, slog.Default())
		h := New(Config{
			Auth: login, DB: restored, Engine: engine, GitLab: api,
			GitLabConnections: fakeGitLabConnections{gltest.TokenAPI}, Logger: slog.Default(),
		})
		defer h.Stop()
		if err := restored.View(ctx, func(tx *store.Tx) error {
			work, err := tx.PendingGitHookRegistrations(ctx, now.Add(time.Hour))
			if len(work) != 0 {
				t.Errorf("recovery leaked pending work: %v", work)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		plans := make(map[string]*revision.Plan, len(operations))
		for _, op := range operations {
			hookID := "ghk_" + op
			h.attemptGitLab(ctx, hookID)
			var app store.Resource
			if err := restored.View(ctx, func(tx *store.Tx) error {
				var err error
				app, err = tx.GetResourceByID(ctx, "svc_"+op)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			plan, err := engine.PlanGitHook(ctx, "user:owner", app, revision.GitHookEdit{Action: "resume", HookID: hookID})
			if err != nil {
				t.Fatal(err)
			}
			plans[op] = plan
			h.attemptGitLab(ctx, hookID)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("provider saw %d calls before applying the reviews", n)
		}
		for _, op := range operations {
			hookID := "ghk_" + op
			apply := revision.WithGitHookPlan(ctx, plans[op].Change)
			if err := engine.RecordGitHookChange(apply, "user:owner", "svc_"+op, "resume", "", 0, func(tx *store.Tx) error {
				return tx.ResumeGitHookRegistration(ctx, hookID, now.Add(time.Hour))
			}); err != nil {
				t.Fatal(err)
			}
			before := calls.Load()
			h.attemptGitLab(ctx, hookID)
			if calls.Load() == before {
				t.Fatalf("GitLab got no call for the resumed %s", op)
			}
		}
		if fake.ProjectHooks("acme/create") != 1 || fake.ProjectHooks("acme/rotate") != 1 || fake.ProjectHooks("acme/remove") != 0 {
			t.Fatal("GitLab did not reconcile the three resumed operations")
		}
	})
}
