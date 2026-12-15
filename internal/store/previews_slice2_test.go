// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// EnqueuePreviewCIStatus writes preview check run rows keyed by
// preview:<envID>:<gen>:<commit> with no foreign key to changes(id), proves
// migration 0084 dropped ci_status_outbox_change_id_fkey on Postgres and
// rebuilt the table on SQLite, and enforces the CHECK constraint tying
// preview_id != ” to change_id LIKE 'preview:%'.
func TestPreviewCIStatusOutboxMigration0084AndCheckConstraint(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, location := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		prevID := id.New(id.Preview)
		envID := id.New(id.Environment)
		commit := strings.Repeat("a", 40)

		var enqueued bool
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			enqueued, err = tx.EnqueuePreviewCIStatus(ctx, store.PreviewCIStatusOrigin{
				PreviewID:      prevID,
				EnvironmentID:  envID,
				Generation:     1,
				ProjectID:      "prj_1",
				SourceEnvID:    "env_src",
				SourceEnvName:  "staging",
				RepositoryID:   9001,
				Repository:     "https://github.com/acme/web",
				InstallationID: 42,
				Commit:         commit,
				State:          store.CIStatusQueued,
				Summary:        "Waiting for approval.",
			}, 1, now)
			return err
		}); err != nil {
			t.Fatalf("EnqueuePreviewCIStatus: %v", err)
		}
		if !enqueued {
			t.Fatal("expected first preview status transition to enqueue")
		}

		// Duplicate identical transition is skipped; new state advances transition.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			dup, err := tx.EnqueuePreviewCIStatus(ctx, store.PreviewCIStatusOrigin{
				PreviewID:     prevID,
				EnvironmentID: envID,
				Generation:    1,
				ProjectID:     "prj_1",
				SourceEnvID:   "env_src",
				SourceEnvName: "staging",
				RepositoryID:  9001,
				Repository:    "https://github.com/acme/web",
				Commit:        commit,
				State:         store.CIStatusQueued,
				Summary:       "Waiting for approval.",
			}, 1, now.Add(time.Second))
			if err != nil {
				return err
			}
			if dup {
				t.Error("identical preview status transition should not enqueue again")
			}
			ok, err := tx.EnqueuePreviewCIStatus(ctx, store.PreviewCIStatusOrigin{
				PreviewID:     prevID,
				EnvironmentID: envID,
				Generation:    1,
				ProjectID:     "prj_1",
				SourceEnvID:   "env_src",
				SourceEnvName: "staging",
				RepositoryID:  9001,
				Repository:    "https://github.com/acme/web",
				Commit:        commit,
				State:         store.CIStatusHealthy,
				Summary:       "Preview ready.",
				PreviewURL:    "https://pr-1.preview.example.com",
			}, 1, now.Add(2*time.Second))
			if err != nil {
				return err
			}
			if !ok {
				t.Error("new preview status state should enqueue")
			}
			return nil
		}); err != nil {
			t.Fatalf("second preview status enqueue: %v", err)
		}

		groupKey := store.PreviewCIStatusExternalID(envID, 1, commit)
		var entries []store.CIStatusEntry
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			entries, err = tx.CIStatusAllForChange(ctx, groupKey)
			return err
		}); err != nil {
			t.Fatalf("CIStatusAllForChange: %v", err)
		}
		if len(entries) != 2 {
			t.Fatalf("got %d entries, want 2", len(entries))
		}
		newest := entries[len(entries)-1]
		if newest.PreviewID != prevID || newest.PreviewRepositoryID != 9001 || newest.PreviewURL != "https://pr-1.preview.example.com" {
			t.Errorf("unexpected newest preview outbox entry: %+v", newest)
		}

		// L1 CHECK constraint: preview_id != '' requires change_id LIKE 'preview:%',
		// and preview_id == '' forbids change_id LIKE 'preview:%'.
		driver := "sqlite"
		badPreviewQuery := `INSERT INTO ci_status_outbox (
			id, change_id, transition, state, service_id, provider, repository,
			commit_sha, ref, run_url, digest, idempotency_key, delivery_state,
			created_at, updated_at, preview_id
		) VALUES (?, ?, 1, 'queued', 'svc_1', 1, 'acme/web', ?, 'main', '', '', ?, 'pending', ?, ?, ?)`
		if backend == store.Postgres {
			driver = "pgx"
			badPreviewQuery = `INSERT INTO ci_status_outbox (
				id, change_id, transition, state, service_id, provider, repository,
				commit_sha, ref, run_url, digest, idempotency_key, delivery_state,
				created_at, updated_at, preview_id
			) VALUES ($1, $2, 1, 'queued', 'svc_1', 1, 'acme/web', $3, 'main', '', '', $4, 'pending', $5, $6, $7)`
		}
		rawDB, err := sql.Open(driver, location)
		if err != nil {
			t.Fatal(err)
		}
		defer rawDB.Close()
		if _, err := rawDB.ExecContext(ctx, badPreviewQuery, id.New(id.CIStatus), "chg_not_preview", commit, "bad_1", now.UnixMilli(), now.UnixMilli(), prevID); err == nil {
			t.Fatal("expected CHECK constraint to reject preview_id != '' with non-preview change_id")
		}
		if _, err := rawDB.ExecContext(ctx, badPreviewQuery, id.New(id.CIStatus), "preview:env_1:1:"+commit, commit, "bad_2", now.UnixMilli(), now.UnixMilli(), ""); err == nil {
			t.Fatal("expected CHECK constraint to reject empty preview_id with preview:% change_id")
		}
	})
}

// UpsertPreviewReconcile inserts once and merges conflicting hints on
// (repository_id, pull_request), supports due listing, retry backoff, and
// conditional deletion.
func TestUpsertPreviewReconcileConflictPath(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		t0 := time.Now().UTC().Truncate(time.Millisecond)
		t1 := t0.Add(5 * time.Second)

		first := store.PreviewReconcile{
			ID:                 id.New(id.PreviewReconcile),
			AppID:              "gh_1",
			InstallationID:     10,
			RepositoryID:       777,
			RepositoryFullName: "acme/web",
			PullRequest:        42,
			Why:                "opened",
			SenderID:           100,
			SenderLogin:        "alice",
			NextAttemptAt:      t0,
			CreatedAt:          t0,
			UpdatedAt:          t0,
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpsertPreviewReconcile(ctx, first)
		}); err != nil {
			t.Fatalf("first UpsertPreviewReconcile: %v", err)
		}

		// Conflicting upsert on (repository_id, pull_request) updates why, sender,
		// updated_at, and pulls next_attempt_at forward when earlier.
		conflict := store.PreviewReconcile{
			ID:                 id.New(id.PreviewReconcile),
			AppID:              "gh_1",
			InstallationID:     10,
			RepositoryID:       777,
			RepositoryFullName: "acme/web",
			PullRequest:        42,
			Why:                "synchronize",
			SenderID:           200,
			SenderLogin:        "bob",
			NextAttemptAt:      t0.Add(-time.Second),
			CreatedAt:          t1,
			UpdatedAt:          t1,
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpsertPreviewReconcile(ctx, conflict)
		}); err != nil {
			t.Fatalf("conflict UpsertPreviewReconcile: %v", err)
		}

		var due []store.PreviewReconcile
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			due, err = tx.ListDuePreviewReconciles(ctx, t1, 10)
			return err
		}); err != nil {
			t.Fatalf("ListDuePreviewReconcile: %v", err)
		}
		if len(due) != 1 {
			t.Fatalf("got %d reconcile rows, want 1", len(due))
		}
		if due[0].Why != "synchronize" || due[0].SenderLogin != "bob" || !due[0].UpdatedAt.Equal(t1) {
			t.Fatalf("conflict upsert did not merge fields: %+v", due[0])
		}

		// Delete with stale updated_at keeps the row; retry bumps attempts; delete with current updated_at removes it.
		retryAt := t1.Add(30 * time.Second)
		retryNow := t1.Add(time.Second)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.DeletePreviewReconcileIfUnchanged(ctx, 777, 42, t0); err != nil {
				return err
			}
			return tx.RetryPreviewReconcile(ctx, 777, 42, "502 bad gateway", retryAt, retryNow)
		}); err != nil {
			t.Fatalf("stale delete / retry: %v", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			due, err = tx.ListDuePreviewReconciles(ctx, retryAt, 10)
			return err
		}); err != nil {
			t.Fatalf("ListDuePreviewReconcile after retry: %v", err)
		}
		if len(due) != 1 || due[0].Attempts != 1 || due[0].LastError != "502 bad gateway" {
			t.Fatalf("unexpected row after retry: %+v", due)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.DeletePreviewReconcileIfUnchanged(ctx, 777, 42, retryNow)
		}); err != nil {
			t.Fatalf("delete with current updated_at: %v", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			due, err = tx.ListDuePreviewReconciles(ctx, retryAt.Add(time.Hour), 10)
			return err
		}); err != nil {
			t.Fatalf("ListDuePreviewReconcile after delete: %v", err)
		}
		if len(due) != 0 {
			t.Fatalf("expected 0 rows after delete, got %d", len(due))
		}
	})
}

// Preview authorizations persist all bound fields including GitHub timestamps,
// look up latest by commit or generation, and revoke cleanly.
func TestPreviewAuthorizationsStoreLifecycle(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		ghUpdated := now.Add(-5 * time.Minute)
		ghClosed := now.Add(-10 * time.Minute)
		prevID := id.New(id.Preview)
		commitA := strings.Repeat("1", 40)
		commitB := strings.Repeat("2", 40)

		authA := store.PreviewAuthorization{
			ID:                  id.New(id.PreviewAuth),
			PreviewID:           prevID,
			ProjectID:           "prj_1",
			SourceEnvironmentID: "env_stg",
			BaseRepositoryID:    100,
			HeadRepositoryID:    200,
			PullRequest:         7,
			Generation:          1,
			Commit:              commitA,
			PolicyRevision:      3,
			Capabilities:        "deploy",
			AuthorizerUserID:    "usr_1",
			AuthorizerActor:     "Mira",
			ForkPasskeyVerified: true,
			GithubClosedAt:      &ghClosed,
			GithubUpdatedAt:     &ghUpdated,
			CreatedAt:           now,
		}
		authB := store.PreviewAuthorization{
			ID:                  id.New(id.PreviewAuth),
			PreviewID:           prevID,
			ProjectID:           "prj_1",
			SourceEnvironmentID: "env_stg",
			BaseRepositoryID:    100,
			HeadRepositoryID:    200,
			PullRequest:         7,
			Generation:          1,
			Commit:              commitB,
			PolicyRevision:      3,
			Capabilities:        "deploy",
			AuthorizerUserID:    "usr_2",
			AuthorizerActor:     "Sam",
			ForkPasskeyVerified: true,
			GithubUpdatedAt:     &ghUpdated,
			CreatedAt:           now.Add(time.Second),
		}

		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.CreatePreviewAuthorization(ctx, authA); err != nil {
				return err
			}
			return tx.CreatePreviewAuthorization(ctx, authB)
		}); err != nil {
			t.Fatalf("CreatePreviewAuthorization: %v", err)
		}

		if err := db.View(ctx, func(tx *store.Tx) error {
			gotA, err := tx.GetPreviewAuthorization(ctx, authA.ID)
			if err != nil {
				return err
			}
			if !gotA.ForkPasskeyVerified || gotA.AuthorizerActor != "Mira" || gotA.GithubClosedAt == nil || !gotA.GithubClosedAt.Equal(ghClosed) || gotA.GithubUpdatedAt == nil || !gotA.GithubUpdatedAt.Equal(ghUpdated) {
				t.Errorf("round-trip mismatch on authA: %+v", gotA)
			}
			latestForA, err := tx.LatestPreviewAuthorization(ctx, prevID, 1, commitA)
			if err != nil {
				return err
			}
			if latestForA.ID != authA.ID {
				t.Errorf("LatestPreviewAuthorization(commitA) = %s, want %s", latestForA.ID, authA.ID)
			}
			latestGen, err := tx.LatestPreviewAuthorization(ctx, prevID, 1, "")
			if err != nil {
				return err
			}
			if latestGen.ID != authB.ID {
				t.Errorf("LatestPreviewAuthorization('') = %s, want %s", latestGen.ID, authB.ID)
			}
			return nil
		}); err != nil {
			t.Fatalf("read authorizations: %v", err)
		}

		revAt := now.Add(2 * time.Second)
		var revoked int64
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			revoked, err = tx.RevokePreviewAuthorizations(ctx, prevID, 1, commitA, "user:usr_1", revAt)
			return err
		}); err != nil {
			t.Fatalf("RevokePreviewAuthorizations: %v", err)
		}
		if revoked != 1 {
			t.Fatalf("revoked = %d, want 1", revoked)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			gotA, err := tx.GetPreviewAuthorization(ctx, authA.ID)
			if err != nil {
				return err
			}
			if gotA.RevokedAt == nil || !gotA.RevokedAt.Equal(revAt) || gotA.RevokedBy != "user:usr_1" {
				t.Errorf("authA not revoked cleanly: %+v", gotA)
			}
			gotB, err := tx.GetPreviewAuthorization(ctx, authB.ID)
			if err != nil {
				return err
			}
			if gotB.RevokedAt != nil {
				t.Errorf("authB should remain active, got revoked_at=%v", gotB.RevokedAt)
			}
			return nil
		}); err != nil {
			t.Fatalf("verify revoke: %v", err)
		}
	})
}

// LatestPreviewForPR returns the highest generation per (source_environment_id, pull_request),
// and CountActivePreviews excludes closed, expired, and undeployed waiting rows while
// counting deploying, active, closing, teardown_blocked, and slot-holding waiting rows.
func TestLatestPreviewForPRAndCountActivePreviewsFilter(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		sha := strings.Repeat("c", 40)

		makeRow := func(gen uint32, pr uint32, state, commit, changeID, reasonCode string, at time.Time) store.Preview {
			return store.Preview{
				ID:                  id.New(id.Preview),
				ProjectID:           "prj_1",
				SourceEnvironmentID: "env_stg",
				EnvironmentID:       id.New(id.Environment),
				EnvironmentName:     "pr-" + id.New(id.Preview),
				RepositoryID:        "https://github.com/acme/web",
				BaseRepositoryID:    100,
				HeadRepositoryID:    100,
				PullRequest:         pr,
				Branch:              "feat/x",
				Commit:              commit,
				HeadCommit:          sha,
				Generation:          gen,
				State:               state,
				Capabilities:        "deploy",
				ChangeID:            changeID,
				WaitingReasonCode:   reasonCode,
				CreatedAt:           at,
			}
		}

		pGen1Closed := makeRow(1, 10, store.PreviewClosed, sha, "chg_1", "", now)
		pGen2Active := makeRow(2, 10, store.PreviewActive, sha, "chg_2", "", now.Add(time.Second))
		pExpired := makeRow(1, 11, store.PreviewExpired, sha, "chg_3", "", now.Add(2*time.Second))
		pWaitingUnapproved := makeRow(1, 12, store.PreviewWaiting, "", "", "needs_approval", now.Add(3*time.Second))
		pWaitingLimitOlder := makeRow(1, 13, store.PreviewWaiting, "", "", "limit_reached", now.Add(4*time.Second))
		pWaitingLimitNewer := makeRow(1, 14, store.PreviewWaiting, "", "", "limit_reached", now.Add(5*time.Second))
		pDeploying := makeRow(1, 15, store.PreviewDeploying, sha, "", "", now.Add(6*time.Second))
		pClosing := makeRow(1, 16, store.PreviewClosing, sha, "chg_6", "", now.Add(7*time.Second))
		pBlocked := makeRow(1, 17, store.PreviewTeardownBlocked, sha, "chg_7", "teardown_blocked", now.Add(8*time.Second))

		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, r := range []store.Preview{
				pGen1Closed, pGen2Active, pExpired, pWaitingUnapproved,
				pWaitingLimitOlder, pWaitingLimitNewer, pDeploying, pClosing, pBlocked,
			} {
				if err := tx.CreatePreview(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed previews: %v", err)
		}

		if err := db.View(ctx, func(tx *store.Tx) error {
			latest, err := tx.LatestPreviewForPR(ctx, "env_stg", 10)
			if err != nil {
				return err
			}
			if latest.ID != pGen2Active.ID || latest.Generation != 2 {
				t.Errorf("LatestPreviewForPR(10) = (%s, g%d), want (%s, g2)", latest.ID, latest.Generation, pGen2Active.ID)
			}
			if _, err := tx.LatestPreviewForPR(ctx, "env_stg", 999); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("LatestPreviewForPR(999) err = %v, want ErrNotFound", err)
			}
			// Active slots: pGen2Active + pDeploying + pClosing + pBlocked = 4.
			// Excluded: pGen1Closed, pExpired, pWaitingUnapproved, pWaitingLimitOlder, pWaitingLimitNewer.
			count, err := tx.CountActivePreviews(ctx, "prj_1")
			if err != nil {
				return err
			}
			if count != 4 {
				t.Errorf("CountActivePreviews = %d, want 4", count)
			}
			waiting, err := tx.ListWaitingPreviewsByReason(ctx, "prj_1", "limit_reached")
			if err != nil {
				return err
			}
			if len(waiting) != 2 || waiting[0].ID != pWaitingLimitOlder.ID || waiting[1].ID != pWaitingLimitNewer.ID {
				t.Errorf("ListWaitingPreviewsByReason = %v, want [%s, %s]", waiting, pWaitingLimitOlder.ID, pWaitingLimitNewer.ID)
			}
			return nil
		}); err != nil {
			t.Fatalf("verify queries: %v", err)
		}

		// CreatePreviewWithLimit enforces limit atomically using LockPreviewProject.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			n, err := tx.CreatePreviewWithLimit(ctx, makeRow(1, 18, store.PreviewWaiting, sha, "chg_8", "", now.Add(9*time.Second)), 4)
			if !errors.Is(err, store.ErrPreviewLimitReached) || n != 4 {
				t.Errorf("CreatePreviewWithLimit at max = (%d, %v), want (4, ErrPreviewLimitReached)", n, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("CreatePreviewWithLimit: %v", err)
		}
	})
}
