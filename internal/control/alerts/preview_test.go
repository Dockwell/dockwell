// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Default alert rules skip preview environments so crashing or short-lived
// preview containers never page operators (ADR 0139, section 2).
func TestDefaultAlertsSkipPreviewEnvironments(t *testing.T) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	now := time.Now().UTC()
	mustMarshal := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateOrganization(ctx, store.Organization{ID: "org_1", Name: "org", CreatedAt: now}); err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_seed", Summary: "seed", Actor: "test", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{ID: "prj_1", Kind: string(scope.ProjectKind), Scope: "org_1", Name: "shop", Spec: mustMarshal(&resourcev1.Project{}), Change: "chg_seed", Position: 1, At: now}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{ID: "env_stg", Kind: string(scope.EnvironmentKind), Scope: "prj_1", Name: "staging", Spec: mustMarshal(&resourcev1.Environment{}), Change: "chg_seed", Position: 2, At: now}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{
			ID: "env_prv", Kind: string(scope.EnvironmentKind), Scope: "prj_1", Name: "branch-login",
			Spec: mustMarshal(&resourcev1.Environment{Preview: &resourcev1.PreviewSource{
				SourceEnvironmentId: "env_stg",
				Branch:              "feature/login",
				Generation:          1,
			}}),
			Change: "chg_seed", Position: 3, At: now,
		}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s := &signals{e: &Evaluator{DB: db}}
	previews := s.loadPreviewEnvs(ctx)
	if !previews["env_prv"] {
		t.Fatal("loadPreviewEnvs did not mark env_prv")
	}
	if previews["env_stg"] {
		t.Fatal("loadPreviewEnvs marked non-preview env_stg")
	}
}
