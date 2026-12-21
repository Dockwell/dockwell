// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// An automatic change the fleet guard has refused for 30 minutes holds, from when
// it was first refused, naming the domain and the family (ADR 0147).
func TestAFleetRefusalHoldsFromItsFirstRefusal(t *testing.T) {
	since := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	s := &signals{e: &Evaluator{FleetRefusals: func(context.Context) ([]revision.FleetRefusal, error) {
		return []revision.FleetRefusal{{
			Summary: "Replace lost replica of shop", Domain: "app.example.com", Family: 6, Since: since, Last: since.Add(31 * time.Minute),
			Message: "Dockwell can't check IPv6 from the control server, so no server is shown to serve app.example.com over IPv6.",
		}}, nil
	}}}
	got, err := s.of(t.Context(), rule{spec: &resourcev1.AlertRule{Condition: resourcev1.AlertRule_CONDITION_FLEET_UNPROVEN}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].verdict != holds || !got[0].since.Equal(since) || got[0].subjectID != "app.example.com" ||
		!strings.Contains(got[0].title, "over IPv6") || got[0].path != trafficPathOf("app.example.com") {
		t.Fatalf("the refusal's finding: %+v", got)
	}
}

// The rule reaches an install upgraded from before it once, and one someone
// deleted stays deleted.
func TestTheFleetUnprovenRuleReachesAnUpgradedInstallOnce(t *testing.T) {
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
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutSetting(ctx, settingDefaults, []byte("made")); err != nil {
				return err
			}
			for name, setting := range later {
				if name != "fleet-unproven" {
					if err := tx.PutSetting(ctx, setting, []byte("made")); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		rules := func() []store.Resource {
			var rows []store.Resource
			if err := db.View(ctx, func(tx *store.Tx) (err error) {
				rows, err = tx.ListKind(ctx, string(alert.RuleKind))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return rows
		}
		if err := e.MakeDefaults(ctx); err != nil {
			t.Fatal(err)
		}
		rows := rules()
		if len(rows) != 1 || rows[0].Name != "fleet-unproven" || len(rows[0].Spec) == 0 {
			t.Fatalf("an upgraded install got %+v, want only the fleet-unproven rule", rows)
		}
		plan, err := engine.Propose(ctx, revision.Proposal{
			Summary: "Delete the rule", Actor: "cli:test", Via: store.SurfaceCLI,
			Edits: []revision.Edit{{Ref: resource.Ref{Kind: alert.RuleKind, Scope: rows[0].Scope, Name: "fleet-unproven"}, Base: rows[0].Revision}},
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
		for _, r := range rules() {
			if r.Name == "fleet-unproven" && len(r.Spec) > 0 {
				t.Fatal("a deleted fleet-unproven rule came back")
			}
		}
	})
}
