// SPDX-License-Identifier: AGPL-3.0-only

package githooks

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/gitlab"
	"github.com/dockwell/dockwell/internal/control/gitlab/gltest"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type fakeGitLabConnections struct{ token string }

func (fakeGitLabConnections) GitLabPushTarget(context.Context, string, string) (string, *store.GitHookRegistration, error) {
	return "", nil, nil
}

func (f fakeGitLabConnections) GitLabPushToken(context.Context, store.GitHookRegistration) (string, error) {
	return f.token, nil
}

func TestGitLabHookConvergesAfterAControlPlaneRestart(t *testing.T) {
	ctx := t.Context()
	db, location := storetest.Open(t, store.SQLite)
	fake := gltest.New()
	t.Cleanup(fake.Close)
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	key, err := seal.FromBytes(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	newHandler := func(db *store.DB, token string) *Handler {
		t.Helper()
		login, err := auth.New(auth.Config{DB: db, Key: key, Logger: slog.Default()})
		if err != nil {
			t.Fatal(err)
		}
		h := New(Config{
			Auth: login, Logger: slog.Default(), DB: db, GitLab: &gitlab.Client{HTTP: server.Client(), TestBase: server.URL},
			GitLabConnections: fakeGitLabConnections{token},
		})
		t.Cleanup(h.Stop)
		return h
	}
	reg := store.GitHookRegistration{
		HookID: "ghk_1", ServiceID: "svc_1", ConnectionID: "glc_1", ConnectionRevision: 1,
		InstanceURL: "https://gitlab.example.com", ProjectPath: "acme/web", URL: "https://panel.example.com/hooks/git/ghk_1",
		Generation: 1,
	}
	now := time.Now()
	hook := store.GitHook{
		ID: reg.HookID, ResourceID: reg.ServiceID, UserID: "usr_1", Secret: key.Seal("git-hook:"+reg.HookID, []byte("first")),
		Via: store.ViaGitLab, CreatedAt: now, SecretAt: now,
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateGitHook(ctx, hook); err != nil {
			return err
		}
		return tx.AddGitHookRegistration(ctx, reg)
	}); err != nil {
		t.Fatal(err)
	}
	first := newHandler(db, gltest.TokenAPI)
	id, reason := first.syncGitLab(ctx, reg, hook)
	if reason != "" || id == 0 || fake.ProjectHooks(reg.ProjectPath) != 1 {
		t.Fatalf("GitLab create got ID %d and reason %q", id, reason)
	}

	// GitLab committed the create. The first control plane never got to
	// record its ID or generation.
	first.Stop()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	after := newHandler(reopened, gltest.TokenAPI)
	read := func() store.GitHookRegistration {
		t.Helper()
		var r store.GitHookRegistration
		if err := reopened.View(ctx, func(tx *store.Tx) error {
			var err error
			r, err = tx.GitHookRegistration(ctx, reg.HookID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	after.attemptGitLab(ctx, reg.HookID)
	if r := read(); r.RemoteID != id || r.SyncedGeneration != 1 || fake.ProjectHooks(reg.ProjectPath) != 1 {
		t.Fatalf("restart didn't reuse the hook: %+v", r)
	}

	if err := reopened.Update(ctx, func(tx *store.Tx) error {
		if err := tx.SetGitHookSecret(ctx, hook.ID, hook.UserID, nil, key.Seal("git-hook:"+hook.ID, []byte("second")), now.Add(time.Second)); err != nil {
			return err
		}
		return tx.RenewGitHookRegistration(ctx, hook.ID, nil, time.Unix(0, 0))
	}); err != nil {
		t.Fatal(err)
	}
	after.attemptGitLab(ctx, reg.HookID)
	if r := read(); r.RemoteID != id || r.SyncedGeneration != 2 || fake.ProjectHooks(reg.ProjectPath) != 1 {
		t.Fatalf("rotation didn't use the existing hook: %+v", r)
	}

	if err := reopened.Update(ctx, func(tx *store.Tx) error { return tx.DeleteGitHook(ctx, hook.ID) }); err != nil {
		t.Fatal(err)
	}
	if r := read(); !r.Removing {
		t.Fatal("disabling lost the remote removal intent")
	}
	after.attemptGitLab(ctx, reg.HookID)
	after.attemptGitLab(ctx, reg.HookID)
	if n := fake.ProjectHooks(reg.ProjectPath); n != 0 {
		t.Fatalf("GitLab kept %d project hooks", n)
	}
	if err := reopened.View(ctx, func(tx *store.Tx) error {
		_, err := tx.GitHookRegistration(ctx, reg.HookID)
		return err
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("finished removal stayed pending: %v", err)
	}

	fake.DenyHooks(reg.ProjectPath)
	if _, reason := after.syncGitLab(ctx, reg, hook); reason != noHookPermission {
		t.Fatalf("refused permission exposed the wrong reason: %q", reason)
	}
	readOnly := newHandler(reopened, gltest.TokenReadRepo)
	if _, reason := readOnly.syncGitLab(ctx, reg, hook); reason != GitLabHookScopeMissing {
		t.Fatalf("a read-only token got %q", reason)
	}
}
