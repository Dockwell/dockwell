// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A backup's alert is named by what the backup is of, its subject as well as its
// title, so the Alerts page, its cards and Activity say what the mail says: two
// databases' volumes, each called data, read apart (#1206 audit's re-check, N1).
func TestABackupsAlertNamesWhatItsOf(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		at := t0.Add(-time.Hour)
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateOrganization(ctx, store.Organization{ID: "org_1", Name: "acme", CreatedAt: at}); err != nil {
				return err
			}
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_1", State: store.ChangePlanned, Summary: "Install", Actor: "cli:planner", CreatedAt: at, Plan: []byte("{}")}); err != nil {
				return err
			}
			for _, r := range []store.NewRevision{
				{Kind: "project", Scope: "org_1", Name: "shop-data", ID: "prj_shop"},
				{Kind: "environment", Scope: "prj_shop", Name: "production", ID: "env_shop"},
				{Kind: "project", Scope: "org_1", Name: "shop-data-restored", ID: "prj_again"},
				{Kind: "environment", Scope: "prj_again", Name: "production", ID: "env_again"},
				{Kind: "volume", Scope: "env_shop", Name: "data", ID: "vol_shop"},
				{Kind: "volume", Scope: "env_again", Name: "data", ID: "vol_again"},
			} {
				r.Spec, r.Change, r.At = []byte{}, "chg_1", at
				if _, err := tx.AddRevision(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, b := range []store.Backup{
				{ID: "bkp_shop", EnvironmentID: "env_shop", Volume: "data", VolumeID: "vol_shop", ServerID: "srv_1", State: store.BackupRunning, StartedAt: at},
				{ID: "bkp_again", EnvironmentID: "env_again", Volume: "data", VolumeID: "vol_again", ServerID: "srv_1", State: store.BackupRunning, StartedAt: at},
			} {
				if err := tx.CreateBackup(ctx, b); err != nil {
					return err
				}
				done := at.Add(time.Minute)
				b.State, b.Error, b.FinishedAt = store.BackupFailed, "the disk is full", &done
				if err := tx.FinishBackup(ctx, b); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		now := t0
		s := &signals{e: &Evaluator{DB: db, Now: func() time.Time { return now }}, now: now}
		found, err := s.backupsFailed(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]finding{}
		for _, f := range found {
			got[f.subjectID] = f
		}
		for volume, want := range map[string]string{"vol_shop": "shop-data · data", "vol_again": "shop-data-restored · data"} {
			if f := got[volume]; f.subjectName != want || f.title != "The backup of "+want+" failed" {
				t.Errorf("%s's alert is about %q, titled %q; want %q", volume, f.subjectName, f.title, want)
			}
		}
	})
}

// A late schedule's alert is named by its volume's owner too, or by its own name
// where it has no volume, as one of an app's database alone has none.
func TestALateScheduleIsNamedByWhatItBacksUp(t *testing.T) {
	tree := scope.Tree{Projects: []scope.Project{{ID: "prj_shop", Name: "shop-data", Environments: []scope.Environment{{ID: "env_shop", Name: "production"}}}}}
	if got := lateName(tree, "env_shop", "db-daily", &resourcev1.BackupPolicy{Volume: "data"}); got != "shop-data · data" {
		t.Errorf("a late schedule of a volume is about %q", got)
	}
	if got := lateName(tree, "env_shop", "orders-db", &resourcev1.BackupPolicy{Link: "orders"}); got != "orders-db" {
		t.Errorf("a late schedule of a link is about %q", got)
	}
}
