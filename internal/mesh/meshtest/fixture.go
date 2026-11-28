// SPDX-License-Identifier: AGPL-3.0-only

// Package meshtest makes store-backed environment IDs for mesh tests.
package meshtest

import (
	"fmt"
	"log/slog"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// Environments returns environments from the store, creating extras as needed.
func Environments(t *testing.T, db *store.DB, count int) []string {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(t.Context(), db, log); err != nil {
		t.Fatal(err)
	}
	var tree scope.Tree
	read := func() {
		t.Helper()
		if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
			tree, err = scope.Load(t.Context(), tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	read()
	project := tree.Projects[0]
	if len(project.Environments) < count {
		engine := revision.New(db, resource.NewRegistry(), nil, nil, log)
		var edits []revision.Edit
		for i := len(project.Environments); i < count; i++ {
			edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: project.ID, Name: fmt.Sprintf("stage-%d", i)}, Spec: &spec.Environment{}})
		}
		p, err := engine.Propose(t.Context(), revision.Proposal{
			Summary: "Add test environments", Actor: revision.SystemActor, Via: revision.ViaAutomatic, Edits: edits,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Apply(t.Context(), p.Change); err != nil {
			t.Fatal(err)
		}
		read()
	}
	envs := make([]string, 0, count)
	for _, e := range tree.Projects[0].Environments[:count] {
		envs = append(envs, e.ID)
	}
	return envs
}
