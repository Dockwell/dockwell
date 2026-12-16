// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Deferred item 5: ListOpenPreviewsForPR returns every non-closed generation
// for (sourceEnv, PR) newest generation first, excluding tombstones and other PRs.
func TestListOpenPreviewsForPR(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		srcA := id.New(id.Environment)
		srcB := id.New(id.Environment)
		proj := id.New(id.Project)

		rows := []store.Preview{
			{ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: srcA, EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-42", PullRequest: 42, Generation: 1, State: store.PreviewClosed, CreatedAt: now},
			{ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: srcA, EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-42-2", PullRequest: 42, Generation: 2, State: store.PreviewExpired, CreatedAt: now.Add(time.Second)},
			{ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: srcA, EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-42-3", PullRequest: 42, Generation: 3, State: store.PreviewActive, CreatedAt: now.Add(2 * time.Second)},
			{ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: srcA, EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-42-4", PullRequest: 42, Generation: 4, State: store.PreviewWaiting, CreatedAt: now.Add(3 * time.Second)},
			{ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: srcA, EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-99", PullRequest: 99, Generation: 1, State: store.PreviewActive, CreatedAt: now.Add(4 * time.Second)},
			{ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: srcB, EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-42-b", PullRequest: 42, Generation: 1, State: store.PreviewActive, CreatedAt: now.Add(5 * time.Second)},
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, p := range rows {
				if err := tx.CreatePreview(ctx, p); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed previews: %v", err)
		}

		var got []store.Preview
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			got, err = tx.ListOpenPreviewsForPR(ctx, srcA, 42)
			return err
		}); err != nil {
			t.Fatalf("ListOpenPreviewsForPR: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d open previews for PR #42, want 2", len(got))
		}
		if got[0].Generation != 4 || got[1].Generation != 3 {
			t.Errorf("generations = [%d, %d], want [4, 3]", got[0].Generation, got[1].Generation)
		}
	})
}

// Deferred item 5: LockPreviewProject serializes two concurrent transactions
// competing for a project's last preview slot across both SQLite and Postgres.
func TestLockPreviewProjectConcurrentTransactions(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		proj := id.New(id.Project)
		src := id.New(id.Environment)
		now := time.Now().UTC().Truncate(time.Millisecond)
		commit := strings.Repeat("a", 40)

		tx1Entered := make(chan struct{})
		releaseTx1 := make(chan struct{})
		tx2EnteredLock := make(chan struct{})

		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			succeeded int
			limited   int
			tx2Done   bool
		)

		wg.Add(2)
		go func() {
			defer wg.Done()
			err := db.Update(ctx, func(tx *store.Tx) error {
				if err := tx.LockPreviewProject(ctx, proj); err != nil {
					return err
				}
				close(tx1Entered)
				<-releaseTx1
				_, cerr := tx.CreatePreviewWithLimit(ctx, store.Preview{
					ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: src,
					EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-1",
					PullRequest: 1, Generation: 1, Commit: commit, State: store.PreviewDeploying, CreatedAt: now,
				}, 1)
				return cerr
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, store.ErrPreviewLimitReached):
				limited++
			default:
				t.Errorf("tx1 unexpected error: %v", err)
			}
		}()

		<-tx1Entered
		go func() {
			defer wg.Done()
			close(tx2EnteredLock)
			err := db.Update(ctx, func(tx *store.Tx) error {
				_, cerr := tx.CreatePreviewWithLimit(ctx, store.Preview{
					ID: id.New(id.Preview), ProjectID: proj, SourceEnvironmentID: src,
					EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-2",
					PullRequest: 2, Generation: 1, Commit: commit, State: store.PreviewDeploying, CreatedAt: now,
				}, 1)
				return cerr
			})
			mu.Lock()
			defer mu.Unlock()
			tx2Done = true
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, store.ErrPreviewLimitReached):
				limited++
			default:
				t.Errorf("tx2 unexpected error: %v", err)
			}
		}()

		<-tx2EnteredLock
		// Give tx2 a moment to block on LockPreviewProject (Postgres advisory lock
		// or SQLite write lock) before releasing tx1.
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		finishedEarly := tx2Done
		mu.Unlock()
		if finishedEarly {
			t.Error("tx2 finished before tx1 released LockPreviewProject")
		}
		close(releaseTx1)
		wg.Wait()

		if succeeded != 1 || limited != 1 {
			t.Errorf("got succeeded=%d limited=%d, want 1 and 1", succeeded, limited)
		}
	})
}

func TestPreviewSharedValuesAndGitHubIdentities(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		proj := id.New(id.Project)
		src := id.New(id.Environment)

		vOpen := store.PreviewSharedValue{
			ID:                  id.New(id.PreviewSharedValue),
			ProjectID:           proj,
			SourceEnvironmentID: src,
			SourceProtected:     false,
			SealedRecord:        []byte{1, 2, 3, 4},
			CreatedBy:           "usr_admin",
			CreatedAt:           now,
		}
		vProt := store.PreviewSharedValue{
			ID:                  id.New(id.PreviewSharedValue),
			ProjectID:           proj,
			SourceEnvironmentID: src,
			SourceProtected:     true,
			SealedRecord:        []byte{5, 6, 7, 8},
			CreatedBy:           "usr_admin",
			CreatedAt:           now.Add(time.Second),
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.CreatePreviewSharedValue(ctx, vOpen); err != nil {
				return err
			}
			return tx.CreatePreviewSharedValue(ctx, vProt)
		}); err != nil {
			t.Fatalf("CreatePreviewSharedValue: %v", err)
		}

		// Read back and verify opaque sealed bytes stay intact.
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetPreviewSharedValue(ctx, vOpen.ID)
			if err != nil {
				return err
			}
			if !bytes.Equal(got.SealedRecord, vOpen.SealedRecord) || got.SourceProtected {
				t.Errorf("unexpected shared value: %+v", got)
			}
			list, err := tx.ListPreviewSharedValues(ctx, src, false)
			if err != nil {
				return err
			}
			if len(list) != 2 {
				t.Errorf("got %d active shared values, want 2", len(list))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// RevokeOpenPreviewSharedValues revokes only source_protected = 0 marks.
		var revoked int64
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			revoked, err = tx.RevokeOpenPreviewSharedValues(ctx, src, "system:source_protected", now.Add(2*time.Second))
			return err
		}); err != nil {
			t.Fatalf("RevokeOpenPreviewSharedValues: %v", err)
		}
		if revoked != 1 {
			t.Fatalf("revoked = %d, want 1", revoked)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			list, err := tx.ListPreviewSharedValues(ctx, src, false)
			if err != nil {
				return err
			}
			if len(list) != 1 || list[0].ID != vProt.ID {
				t.Errorf("active after protection revocation = %+v, want only %s", list, vProt.ID)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// GitHubIdentity: unique numeric github_user_id enforced across Dockwell users.
		u1, u2 := id.New(id.User), id.New(id.User)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.SetGitHubIdentity(ctx, store.GitHubIdentity{
				UserID: u1, GitHubUserID: 777, GitHubLogin: "alice", AppID: "gha_1", LinkedAt: now, UpdatedAt: now,
			})
		}); err != nil {
			t.Fatalf("SetGitHubIdentity u1: %v", err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.SetGitHubIdentity(ctx, store.GitHubIdentity{
				UserID: u2, GitHubUserID: 777, GitHubLogin: "alice", AppID: "gha_1", LinkedAt: now, UpdatedAt: now,
			})
		}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("linking same GitHub ID to u2: got %v, want ErrConflict", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			g, err := tx.GetGitHubIdentityByGitHubID(ctx, 777)
			if err != nil {
				return err
			}
			if g.UserID != u1 || g.GitHubLogin != "alice" {
				t.Errorf("got %+v, want user %s", g, u1)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			deleted, err := tx.DeleteGitHubIdentity(ctx, u1)
			if err != nil {
				return err
			}
			if !deleted {
				t.Error("expected DeleteGitHubIdentity to return true")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Now u2 can link GitHub user 777 after u1 unlinked.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.SetGitHubIdentity(ctx, store.GitHubIdentity{
				UserID: u2, GitHubUserID: 777, GitHubLogin: "alice", AppID: "gha_1", LinkedAt: now, UpdatedAt: now,
			})
		}); err != nil {
			t.Fatalf("SetGitHubIdentity u2 after unlink: %v", err)
		}
	})
}

func TestStaleReservedPreviewsAndCommentUpdate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Millisecond)
		old := now.Add(-5 * time.Minute)
		fresh := now.Add(-10 * time.Second)
		commit := strings.Repeat("c", 40)

		stalePrev := store.Preview{
			ID: id.New(id.Preview), ProjectID: "prj_1", SourceEnvironmentID: "env_src",
			EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-10",
			PullRequest: 10, Generation: 1, Commit: commit, State: store.PreviewDeploying,
			CreatedAt: old, SlotReservedAt: &old,
		}
		freshPrev := store.Preview{
			ID: id.New(id.Preview), ProjectID: "prj_1", SourceEnvironmentID: "env_src",
			EnvironmentID: id.New(id.Environment), EnvironmentName: "pr-11",
			PullRequest: 11, Generation: 1, Commit: commit, State: store.PreviewDeploying,
			CreatedAt: fresh, SlotReservedAt: &fresh,
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.CreatePreview(ctx, stalePrev); err != nil {
				return err
			}
			if err := tx.CreatePreview(ctx, freshPrev); err != nil {
				return err
			}
			return tx.UpdatePreviewComment(ctx, stalePrev.ID, 12345, "https://github.com/acme/web/pull/10#issuecomment-12345")
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.View(ctx, func(tx *store.Tx) error {
			stale, err := tx.ListStaleReservedPreviews(ctx, now.Add(-2*time.Minute))
			if err != nil {
				return err
			}
			if len(stale) != 1 || stale[0].ID != stalePrev.ID {
				t.Errorf("stale = %+v, want only %s", stale, stalePrev.ID)
			}
			got, err := tx.GetPreview(ctx, stalePrev.ID)
			if err != nil {
				return err
			}
			if got.CommentID != 12345 || got.CommentURL != "https://github.com/acme/web/pull/10#issuecomment-12345" {
				t.Errorf("comment = (%d, %q), want (12345, ...)", got.CommentID, got.CommentURL)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// L8: a later labeled/edited/periodic reconcile row MUST NOT cancel a pending
		// signed author authorization (why/sender_id/sender_commit) for the same PR.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
				ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
				RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 55,
				Why: "synchronize", SenderID: 7777, SenderLogin: "alice", SenderCommit: commit,
				NextAttemptAt: now, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			return tx.UpsertPreviewReconcile(ctx, store.PreviewReconcile{
				ID: id.New(id.PreviewReconcile), AppID: "gha_1", InstallationID: 7,
				RepositoryID: 100, RepositoryFullName: "acme/web", PullRequest: 55,
				Why:           "labeled",
				NextAttemptAt: now, CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second),
			})
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			due, err := tx.ListDuePreviewReconciles(ctx, now.Add(time.Minute), 10)
			if err != nil {
				return err
			}
			if len(due) != 1 || due[0].Why != "synchronize" || due[0].SenderID != 7777 || due[0].SenderCommit != commit {
				t.Fatalf("after labeled upsert, reconcile row = %+v, want preserved synchronize/7777/%s", due, commit)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// L7: RemoveUser deletes the removed user's github_identities row so another user can link that GitHub ID.
		ownerID := id.New(id.User)
		devID := id.New(id.User)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.CreateUser(ctx, store.User{ID: ownerID, Email: "owner@example.com", Name: "Owner", Role: store.RoleOwner, WebAuthnHandle: []byte("h1"), CreatedAt: now}); err != nil {
				return err
			}
			if err := tx.CreateUser(ctx, store.User{ID: devID, Email: "dev@example.com", Name: "Dev", Role: store.RoleDeveloper, WebAuthnHandle: []byte("h2"), CreatedAt: now}); err != nil {
				return err
			}
			if err := tx.SetGitHubIdentity(ctx, store.GitHubIdentity{UserID: devID, GitHubUserID: 424242, GitHubLogin: "dev-gh", AppID: "gha_1", LinkedAt: now, UpdatedAt: now}); err != nil {
				return err
			}
			_, err := tx.RemoveUser(ctx, devID, "owner@example.com", now.Add(time.Second))
			return err
		}); err != nil {
			t.Fatalf("RemoveUser with GitHub identity: %v", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			if _, err := tx.GetGitHubIdentityByGitHubID(ctx, 424242); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("expected removed user's GitHub identity deleted, got err=%v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
