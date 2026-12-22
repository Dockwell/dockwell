// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A lost create and a server left behind hold from times the store keeps, so a
// control plane that restarts counts the rule's hour from the same moment, and
// a server that's ready holds nothing (ADR 0146).
func TestACloudServerNeedingReviewHoldsFromTheStoresTime(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		attempted := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
		// Made a week ago; its delete failed today. The hour counts from the failure.
		expired := attempted.Add(-7 * 24 * time.Hour)
		failed := attempted.Add(30 * time.Minute)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, a := range []store.CloudAsset{
				{ResourceID: "fen_unsure", Kind: "fleet.entry", Name: "shop.example.com", Provider: "digitalocean", AttemptedAt: attempted, State: "unsure"},
				{ResourceID: "fen_switch", Kind: "fleet.entry", Name: "cutover.example.com", Provider: "digitalocean", State: "review", IPv4: "203.0.113.10", ExpiresAt: failed, FailedAt: failed},
				{ResourceID: "fen_cleanup", Kind: "fleet.entry", Name: "app.example.com", Provider: "digitalocean", FailedAt: failed, State: "cleanup"},
				{ResourceID: "fen_retired/2", Kind: "fleet.entry", Name: "old.example.com", Provider: "digitalocean", ExpiresAt: time.Now().Add(-time.Hour), State: "retired"},
				{ResourceID: "fen_old/2", Kind: "fleet.entry", Name: "expired.example.com", Provider: "digitalocean", ExpiresAt: time.Now().Add(-8 * 24 * time.Hour), State: "retired"},
				{ResourceID: "csv_lost", ChangeID: "chg_1", Marker: "dw-1", Kind: "cloud.server", Name: "web-4", Location: "fra1", Provider: "digitalocean", AttemptedAt: attempted, State: "unsure"},
				{ResourceID: "csv_left", ChangeID: "chg_2", Marker: "dw-2", Kind: "cloud.server", Name: "web-5", Location: "fra1", Provider: "digitalocean", ProviderKey: "502", ProviderClaim: "502", ExpiresAt: expired, FailedAt: failed, State: "cleanup"},
				{ResourceID: "csv_retired", ChangeID: "chg_5", Marker: "dw-5", Kind: "cloud.server", Name: "web-8", Location: "fra", Provider: "vultr", ExpiresAt: time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond), State: "retired"},
				{ResourceID: "csv_old_retired", ChangeID: "chg_6", Marker: "dw-6", Kind: "cloud.server", Name: "web-9", Location: "fra", Provider: "vultr", ExpiresAt: time.Now().Add(-8 * 24 * time.Hour), State: "retired"},
				{ResourceID: "csv_deleting", ChangeID: "chg_4", Marker: "dw-4", Kind: "cloud.server", Name: "web-7", Location: "fra1", Provider: "digitalocean", AttemptedAt: attempted, PendingDelete: "504", FailedAt: failed, State: "deleting"},
				{ResourceID: "csv_ok", ChangeID: "chg_3", Marker: "dw-3", Kind: "cloud.server", Name: "web-6", Location: "fra1", Provider: "digitalocean", ProviderKey: "503", ProviderClaim: "503", State: "ready"},
			} {
				if err := tx.PutCloudAsset(ctx, a); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for restart := range 2 {
			got, err := (&signals{e: &Evaluator{DB: db}}).cloudNeedsReview(ctx)
			if err != nil || len(got) != 8 {
				t.Fatalf("findings after %d restarts: %+v, %v", restart, got, err)
			}
			byThing := map[string]finding{}
			for _, f := range got {
				byThing[f.thing] = f
			}
			if f := byThing["cloud:fen_unsure"]; !f.since.Equal(attempted) || !strings.Contains(f.title, "reserved IP") {
				t.Errorf("lost reserved IP: %+v", f)
			}
			e := &Evaluator{pending: map[string]time.Time{}, clearing: map[string]time.Time{}}
			opened, _ := e.judge(rule{id: "cloud", spec: &spec.AlertRule{Duration: "1h"}}, []finding{byThing["cloud:fen_switch"], byThing["cloud:fen_cleanup"]}, nil, failed, false)
			if len(opened) != 1 || opened[0].SubjectID != "fen_switch" {
				t.Fatalf("only an interrupted switch should alert immediately: %+v", opened)
			}
			if f := byThing["cloud:fen_cleanup"]; !f.since.Equal(failed) || f.path != "/servers" {
				t.Errorf("reserved IP cleanup: %+v", f)
			}
			if f := byThing["cloud:fen_retired/2"]; !strings.Contains(f.detail, "billed") {
				t.Errorf("retirement: %+v", f)
			}
			if f := byThing["cloud:csv_lost"]; f.verdict != holds || !f.since.Equal(attempted) || f.title != "DigitalOcean didn't say whether it created web-4" || f.path != "/servers" {
				t.Errorf("the lost create: %+v", f)
			}
			if f := byThing["cloud:csv_left"]; f.verdict != holds || !f.since.Equal(failed) || f.title != "web-5 is still at DigitalOcean" {
				t.Errorf("the server left behind: %+v", f)
			}
			if f := byThing["cloud:csv_retired"]; f.verdict != holds || f.title != "web-8 was retired at Vultr" || !strings.Contains(f.detail, "may still exist there and be billed") {
				t.Errorf("a retired receipt: %+v", f)
			}
			if f := byThing["cloud:csv_deleting"]; f.verdict != holds || !f.since.Equal(failed) || f.title != "DigitalOcean didn't confirm deleting web-7's servers" {
				t.Errorf("an unconfirmed deletion: %+v", f)
			}
		}
	})
}

// The rule reaches an install that had its first rules before it, once: one
// someone deletes stays deleted.
func TestTheCloudReviewRuleReachesAnUpgradedInstallOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		logger := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(ctx, db, logger); err != nil {
			t.Fatal(err)
		}
		kinds := resource.NewRegistry(alert.Rule{})
		keeper := secretstest.Keeper(db, kinds)
		engine := revision.New(db, kinds, nil, keeper, logger)
		e := &Evaluator{DB: db, Engine: engine, Keeper: keeper, Logger: logger}
		// An install from before: its first rules made, this one never.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutSetting(ctx, settingDefaults, []byte("made")); err != nil {
				return err
			}
			for name, setting := range later {
				if name != "cloud-needs-review" {
					if err := tx.PutSetting(ctx, setting, []byte("made")); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		has := func() (bool, int) {
			var rows []store.Resource
			if err := db.View(ctx, func(tx *store.Tx) (err error) {
				rows, err = tx.ListKind(ctx, string(alert.RuleKind))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.Name == "cloud-needs-review" {
					return len(r.Spec) > 0, r.Revision
				}
			}
			return false, 0
		}
		if err := e.MakeDefaults(ctx); err != nil {
			t.Fatal(err)
		}
		made, revisionMade := has()
		if !made {
			t.Fatal("the upgraded install didn't get the cloud review rule")
		}
		var rows []store.Resource
		if err := db.View(ctx, func(tx *store.Tx) (err error) {
			rows, err = tx.ListKind(ctx, string(alert.RuleKind))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("an upgraded install got %d rules, want only the new one", len(rows))
		}
		plan, err := engine.Propose(ctx, revision.Proposal{
			Summary: "Delete the rule", Actor: "cli:test", Via: store.SurfaceCLI,
			Edits: []revision.Edit{{Ref: resource.Ref{Kind: alert.RuleKind, Scope: rows[0].Scope, Name: "cloud-needs-review"}, Base: revisionMade}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Apply(ctx, plan.Change); err != nil {
			t.Fatal(err)
		}
		if err := e.MakeDefaults(ctx); err != nil {
			t.Fatal(err)
		}
		if again, _ := has(); again {
			t.Fatal("a deleted cloud review rule came back")
		}
	})
}
