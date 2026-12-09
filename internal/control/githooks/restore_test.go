// SPDX-License-Identifier: AGPL-3.0-only

package githooks

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func TestRestoreHoldsGitLabWorkUntilTheResumePlanApplies(t *testing.T) {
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
		operations := []string{"create", "rotate", "remove", "keep"}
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
				case "keep", "rotate":
					reg, err := tx.GitHookRegistration(ctx, hookID)
					if err != nil {
						return err
					}
					if err := tx.FinishGitHookRegistration(ctx, reg, 17, "", now); err != nil {
						return err
					}
					if op == "rotate" {
						if err := tx.RenewGitHookRegistration(ctx, hookID, key.Seal("git-hook:"+hookID, []byte("second")), now.Add(time.Hour)); err != nil {
							return err
						}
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
		for _, op := range []string{"rotate", "remove", "keep"} {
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
		// Even a future overlap recorded on a held row cannot expose a staged secret.
		if err := restored.Update(ctx, func(tx *store.Tx) error {
			return tx.RenewGitHookRegistration(ctx, "ghk_rotate", key.Seal("git-hook:ghk_rotate", []byte("second")), now.Add(time.Hour))
		}); err != nil {
			t.Fatal(err)
		}
		if err := restored.View(ctx, func(tx *store.Tx) error {
			rotation, err := tx.GitHookRegistration(ctx, "ghk_rotate")
			if err != nil {
				return err
			}
			if hook := GitLabHookStatus(rotation, nil); !hook.Held || !hook.Rotating || hook.InSync || !hook.ConfirmedSecretActive {
				t.Errorf("held rotation status: %v", hook)
			}
			staged, _, err := tx.GitHookPendingSecret(ctx, "ghk_rotate")
			if err != nil || len(staged) != 0 {
				t.Fatalf("held registration exposed a staged credential: %v", err)
			}
			work, err := tx.PendingGitHookRegistrations(ctx, now.Add(time.Hour))
			if len(work) != 0 {
				t.Errorf("recovery leaked pending work: %v", work)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, op := range operations {
			h.attemptGitLab(ctx, "ghk_"+op)
		}
		plan, err := engine.PlanGitHookResumes(ctx, "user:owner")
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"acme/create": "register", "acme/rotate": "rotate", "acme/remove": "remove", "acme/keep": "keep"}
		if len(plan.GitHook.Resumes) != len(want) {
			t.Fatalf("reviewed work: %+v", plan.GitHook.Resumes)
		}
		for _, resume := range plan.GitHook.Resumes {
			if want[resume.Project] != resume.Action {
				t.Errorf("review for %s says %s, want %s", resume.Project, resume.Action, want[resume.Project])
			}
			name := strings.TrimPrefix(resume.Project, "acme/")
			if resume.ServiceID != "svc_"+name || resume.ServiceName != name || resume.ServiceRemoved {
				t.Errorf("review lost the app reference: %+v", resume)
			}
			h.attemptGitLab(ctx, resume.HookID)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("provider saw %d calls before applying the review", n)
		}
		if err := restored.Update(ctx, func(tx *store.Tx) error {
			return tx.RenewGitHookRegistration(ctx, "ghk_rotate", key.Seal("git-hook:ghk_rotate", []byte("third")), now.Add(time.Hour))
		}); err != nil {
			t.Fatal(err)
		}
		if err := engine.ApplyGitHookResumes(ctx, "user:owner", plan.Change, now.Add(time.Hour)); !errors.Is(err, revision.ErrStale) {
			t.Fatalf("applying a review with a changed webhook: %v", err)
		}
		plan, err = engine.PlanGitHookResumes(ctx, "user:owner")
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.GitHook.Resumes) != len(want) {
			t.Fatalf("stale review released part of the held work: %+v", plan.GitHook.Resumes)
		}
		if err := engine.ApplyGitHookResumes(ctx, "user:owner", plan.Change, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := restored.View(ctx, func(tx *store.Tx) error {
			held, err := tx.HeldGitHookRegistrations(ctx)
			if len(held) != 0 {
				t.Errorf("hooks still held after one apply: %v", held)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, op := range operations {
			before := calls.Load()
			h.attemptGitLab(ctx, "ghk_"+op)
			if op == "keep" && calls.Load() != before {
				t.Fatal("GitLab got a call for a hook already in sync")
			}
			if op != "keep" && calls.Load() == before {
				t.Fatalf("GitLab got no call for the resumed %s", op)
			}
		}
		if fake.ProjectHooks("acme/create") != 1 || fake.ProjectHooks("acme/rotate") != 1 || fake.ProjectHooks("acme/remove") != 0 {
			t.Fatal("GitLab did not reconcile the three resumed operations")
		}
	})
}
