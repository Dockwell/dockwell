// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestPreviewsAndProvenanceStore(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		expSoon := t0.Add(24 * time.Hour)
		expLater := t0.Add(7 * 24 * time.Hour)

		p1 := store.Preview{
			ID:                  "prv_01",
			ProjectID:           "prj_1",
			SourceEnvironmentID: "env_src",
			EnvironmentID:       "env_prv1",
			EnvironmentName:     "branch-login",
			RepositoryID:        "https://github.com/acme/web",
			Branch:              "feature/login",
			Commit:              "1111111111111111111111111111111111111111",
			Generation:          1,
			State:               store.PreviewActive,
			URLs:                []string{"https://login.preview.example.com"},
			ChangeID:            "chg_1",
			CreatedAt:           t0,
			DeployedAt:          &t0,
			ExpiresAt:           &expSoon,
		}
		p2 := store.Preview{
			ID:                  "prv_02",
			ProjectID:           "prj_1",
			SourceEnvironmentID: "env_src",
			EnvironmentID:       "env_prv2",
			EnvironmentName:     "branch-billing",
			RepositoryID:        "https://github.com/acme/web",
			Branch:              "feature/billing",
			Commit:              "2222222222222222222222222222222222222222",
			Generation:          1,
			State:               store.PreviewWaiting,
			WaitingReason:       "limit reached",
			CreatedAt:           t0.Add(time.Minute),
			ExpiresAt:           &expLater,
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.CreatePreview(ctx, p1); err != nil {
				return err
			}
			return tx.CreatePreview(ctx, p2)
		}); err != nil {
			t.Fatal(err)
		}

		// Read back by ID and by environment ID.
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetPreview(ctx, "prv_01")
			if err != nil {
				return err
			}
			if got.Commit != p1.Commit || got.Generation != 1 || len(got.URLs) != 1 || got.URLs[0] != p1.URLs[0] {
				t.Errorf("GetPreview = %+v, want %+v", got, p1)
			}
			byEnv, err := tx.GetPreviewByEnvironment(ctx, "env_prv1")
			if err != nil {
				return err
			}
			if byEnv.ID != "prv_01" {
				t.Errorf("GetPreviewByEnvironment = %s, want prv_01", byEnv.ID)
			}
			active, err := tx.CountActivePreviews(ctx, "prj_1")
			if err != nil {
				return err
			}
			if active != 2 {
				t.Errorf("CountActivePreviews = %d, want 2", active)
			}
			gen, err := tx.LatestPreviewGeneration(ctx, "env_src", "feature/login", 0)
			if err != nil {
				return err
			}
			if gen != 1 {
				t.Errorf("LatestPreviewGeneration = %d, want 1", gen)
			}
			expired, err := tx.ListExpiredPreviews(ctx, t0.Add(25*time.Hour))
			if err != nil {
				return err
			}
			if len(expired) != 1 || expired[0].ID != "prv_01" {
				t.Errorf("ListExpiredPreviews = %+v, want [prv_01]", expired)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Close p1 as a tombstone and verify listing + counts + reopen generation.
		closedAt := t0.Add(2 * time.Hour)
		p1.State = store.PreviewClosed
		p1.CloseReason = "closed"
		p1.ClosedAt = &closedAt
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpdatePreview(ctx, p1)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			active, err := tx.CountActivePreviews(ctx, "prj_1")
			if err != nil {
				return err
			}
			if active != 1 {
				t.Errorf("CountActivePreviews after close = %d, want 1", active)
			}
			openList, err := tx.ListPreviews(ctx, store.PreviewFilter{ProjectID: "prj_1"})
			if err != nil {
				return err
			}
			if len(openList) != 1 || openList[0].ID != "prv_02" {
				t.Errorf("ListPreviews(open) = %+v, want [prv_02]", openList)
			}
			allList, err := tx.ListPreviews(ctx, store.PreviewFilter{ProjectID: "prj_1", IncludeClosed: true})
			if err != nil {
				return err
			}
			if len(allList) != 2 {
				t.Errorf("ListPreviews(includeClosed) = %d, want 2", len(allList))
			}
			gen, err := tx.LatestPreviewGeneration(ctx, "env_src", "feature/login", 0)
			if err != nil {
				return err
			}
			if gen != 1 {
				t.Errorf("LatestPreviewGeneration after tombstone = %d, want 1", gen)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// L8: UpdatePreviewIf rejects stale state or change_id updates without overwriting.
		// M2: PreviewTeardownBlocked is excluded from ListExpiredPreviews.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			stale := p2
			stale.State = store.PreviewActive
			ok, err := tx.UpdatePreviewIf(ctx, stale, store.PreviewActive, p2.ChangeID)
			if err != nil {
				return err
			}
			if ok {
				t.Errorf("UpdatePreviewIf succeeded with mismatched state")
			}
			ok, err = tx.UpdatePreviewIf(ctx, stale, p2.State, "chg_wrong")
			if err != nil {
				return err
			}
			if ok {
				t.Errorf("UpdatePreviewIf succeeded with mismatched change_id")
			}
			blocked := p2
			blocked.State = store.PreviewTeardownBlocked
			blocked.ChangeID = "chg_td"
			blocked.CloseReason = "expired"
			blocked.WaitingReason = "blocked by hand-added volume"
			ok, err = tx.UpdatePreviewIf(ctx, blocked, p2.State, p2.ChangeID)
			if err != nil {
				return err
			}
			if !ok {
				t.Errorf("UpdatePreviewIf failed with matching (state, change_id)")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetPreview(ctx, "prv_02")
			if err != nil {
				return err
			}
			if got.State != store.PreviewTeardownBlocked || got.ChangeID != "chg_td" {
				t.Errorf("GetPreview after UpdatePreviewIf = %+v", got)
			}
			expired, err := tx.ListExpiredPreviews(ctx, t0.Add(30*24*time.Hour))
			if err != nil {
				return err
			}
			if len(expired) != 0 {
				t.Errorf("ListExpiredPreviews included teardown_blocked preview: %+v", expired)
			}
			active, err := tx.CountActivePreviews(ctx, "prj_1")
			if err != nil {
				return err
			}
			if active != 1 {
				t.Errorf("CountActivePreviews with teardown_blocked = %d, want 1", active)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Record provenance through RevisionTx and read back.
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.RecordPreviewResource(ctx, store.PreviewResource{
				ResourceID:      "vol_01",
				EnvironmentID:   "env_prv1",
				Generation:      1,
				ChangeID:        "chg_1",
				StorageIdentity: "env_prv1:1:vol_01",
				Kind:            "volume",
				Name:            "db-data",
			}); err != nil {
				return err
			}
			// Re-recording the same resource_id is idempotent and does not overwrite original provenance.
			return tx.RecordPreviewResource(ctx, store.PreviewResource{
				ResourceID:      "vol_01",
				EnvironmentID:   "env_prv1",
				Generation:      99,
				ChangeID:        "chg_2",
				StorageIdentity: "forged",
				Kind:            "volume",
				Name:            "db-data",
			})
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			row, err := tx.GetPreviewResource(ctx, "vol_01")
			if err != nil {
				return err
			}
			if row.Generation != 1 || row.ChangeID != "chg_1" || row.StorageIdentity != "env_prv1:1:vol_01" {
				t.Errorf("provenance was overwritten: %+v", row)
			}
			rows, err := tx.ListPreviewResources(ctx, "env_prv1", 1)
			if err != nil {
				return err
			}
			if len(rows) != 1 || rows[0].ResourceID != "vol_01" {
				t.Errorf("ListPreviewResources = %+v, want [vol_01]", rows)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// A failed strip on a live preview retries without replacing its
		// existing waiting reason. A successful revoke retires only that row.
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.RecordPreviewResource(ctx, store.PreviewResource{
				ResourceID: "lnk_1", EnvironmentID: p2.EnvironmentID, Generation: 1, Kind: "link", Name: "alias",
				ConnectionName: "assets", CredentialRef: "cred", ChangeID: "chg_2",
			}); err != nil {
				return err
			}
			return tx.MarkPreviewCredentialPending(ctx, "lnk_1")
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			pending, err := tx.ListPreviewsPendingRevocation(ctx)
			if err != nil {
				return err
			}
			if len(pending) != 1 || pending[0].ID != p2.ID {
				t.Fatalf("pending revocations: %v", pending)
			}
			row, err := tx.GetPreviewResource(ctx, "lnk_1")
			if err != nil {
				return err
			}
			if !row.RevokePending || row.ConnectionName != "assets" {
				t.Fatalf("credential provenance: %+v", row)
			}
			if err := tx.ClearPreviewResourceCredential(ctx, row.ResourceID); err != nil {
				return err
			}
			pending, err = tx.ListPreviewsPendingRevocation(ctx)
			if err != nil {
				return err
			}
			if len(pending) != 0 {
				t.Fatal("revoked credential still pending")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestBackupOwnershipMetadataTriState(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		tr := true
		fa := false

		cases := []struct {
			id   string
			prot *bool
			excl *bool
		}{
			{"bkp_legacy", nil, nil},
			{"bkp_open_excl", &fa, &tr},
			{"bkp_prot_shared", &tr, &fa},
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, tc := range cases {
				if err := tx.CreateBackup(ctx, store.Backup{
					ID:                   tc.id,
					EnvironmentID:        "env_1",
					Volume:               "data",
					VolumeID:             "vol_1",
					ServerID:             "srv_1",
					State:                store.BackupDone,
					StartedAt:            now,
					EnvironmentProtected: tc.prot,
					ExclusiveOwner:       tc.excl,
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.View(ctx, func(tx *store.Tx) error {
			for _, tc := range cases {
				got, err := tx.GetBackup(ctx, tc.id)
				if err != nil {
					return err
				}
				if !sameBoolPtr(got.EnvironmentProtected, tc.prot) || !sameBoolPtr(got.ExclusiveOwner, tc.excl) {
					t.Errorf("%s: got prot=%v excl=%v, want prot=%v excl=%v", tc.id, got.EnvironmentProtected, got.ExclusiveOwner, tc.prot, tc.excl)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func sameBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestPreviewPlacementsAcrossDeployAndFailure(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		servers(t, db, "srv_A", "srv_B")
		now := time.Now().UTC()
		p := store.Preview{ID: "prv_1", ProjectID: "prj_1", EnvironmentID: "env_1", SourceEnvironmentID: "env_src", EnvironmentName: "branch", Generation: 1, Branch: "branch", State: store.PreviewActive, CreatedAt: now}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreatePreview(ctx, p) }); err != nil {
			t.Fatal(err)
		}
		revise(t, db, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_1", Summary: "open", Actor: "dockwell", State: store.ChangeApplying, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: now, Items: []store.ChangeItem{{Kind: "service", Scope: p.EnvironmentID, Name: "web", Spec: []byte{1}, Servers: []string{"srv_A", "srv_B"}}}}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{Kind: "service", Scope: p.EnvironmentID, Name: "web", ID: "svc_1", Spec: []byte{1}, Change: "chg_1", At: now}); err != nil {
				return err
			}
			if err := tx.PlaceRevision(ctx, "svc_1", 1, []string{"srv_A", "srv_B"}, now); err != nil {
				return err
			}
			return tx.SetDeploymentState(ctx, store.Deployment{ResourceID: "svc_1", Revision: 1, Server: "srv_B", State: store.DeploymentLive, UpdatedAt: now})
		})
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, state := range []string{store.PreviewActive, store.PreviewDeploying, store.PreviewWaiting} {
				p.State = state
				if err := tx.UpdatePreview(ctx, p); err != nil {
					return err
				}
				rows, err := tx.PreviewPlacements(ctx)
				if err != nil || len(rows) != 2 || rows[0].Server != "srv_A" || rows[1] != (store.PreviewPlacement{Server: "srv_B", Environment: p.EnvironmentID, Source: p.SourceEnvironmentID, Project: p.ProjectID}) {
					t.Fatalf("%s placements: %+v, %v", state, rows, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		revise(t, db, func(tx *store.RevisionTx) error {
			if _, err := tx.AddRevision(ctx, store.NewRevision{Kind: "service", Scope: p.EnvironmentID, Name: "web", ID: "svc_1", Spec: []byte{2}, Change: "chg_1", At: now}); err != nil {
				return err
			}
			if err := tx.PlaceRevision(ctx, "svc_1", 2, []string{"srv_A"}, now); err != nil {
				return err
			}
			return tx.SetDeploymentState(ctx, store.Deployment{ResourceID: "svc_1", Revision: 2, Server: "srv_A", State: store.DeploymentFailed, UpdatedAt: now})
		})
		if err := db.Update(ctx, func(tx *store.Tx) error {
			rows, err := tx.PreviewPlacements(ctx)
			if err != nil || len(rows) != 2 || rows[1].Server != "srv_B" {
				t.Fatalf("lost earlier live placement after failure: %+v, %v", rows, err)
			}
			p.State = store.PreviewClosed
			if err := tx.UpdatePreview(ctx, p); err != nil {
				return err
			}
			rows, err = tx.PreviewPlacements(ctx)
			if len(rows) != 0 {
				t.Fatal("closed preview still allocated")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
