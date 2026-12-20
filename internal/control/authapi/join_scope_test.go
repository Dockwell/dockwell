// SPDX-License-Identifier: AGPL-3.0-only

package authapi

import (
	"log/slog"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type noAgents struct{}

func (noAgents) Agent(string) (resource.Agent, bool) { return nil, false }

// A join's answer has a line per domain, each placed by its environment, so the
// filter narrows a developer of one project to that project's lines, rather than
// dropping every line it can't place (ADR 0145, the re-check's M3).
func TestAJoinsLinesAreNarrowedToTheCallersProjects(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		i, ada, db := gatedOn(t, b, "")
		logger := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(t.Context(), db, logger); err != nil {
			t.Fatal(err)
		}
		kinds := resource.NewRegistry()
		e := revision.New(db, kinds, noAgents{}, secretstest.Keeper(db, kinds), logger)
		tree := func() scope.Tree {
			var tr scope.Tree
			if err := db.View(t.Context(), func(tx *store.Tx) (err error) {
				tr, err = scope.Load(t.Context(), tx)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return tr
		}
		apply := func(ed revision.Edit) {
			t.Helper()
			p, err := e.Propose(t.Context(), revision.Proposal{Summary: "stand", Actor: "usr_test", Edits: []revision.Edit{ed}})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Apply(t.Context(), p.Change); err != nil {
				t.Fatal(err)
			}
		}
		apply(revision.Edit{Ref: resource.Ref{Kind: scope.ProjectKind, Scope: tree().Organization.ID, Name: "other"}, Spec: &resourcev1.Project{}})
		var projA, envA, projB, envB string
		for _, p := range tree().Projects {
			if p.Name == "other" {
				projB = p.ID
			} else {
				projA, envA = p.ID, p.Environments[0].ID
			}
		}
		apply(revision.Edit{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: projB, Name: "prod"}, Spec: &resourcev1.Environment{}})
		for _, p := range tree().Projects {
			if p.ID == projB {
				envB = p.Environments[0].ID
			}
		}

		ctx := place.WithCaller(t.Context(), place.Caller{UserID: ada.User.ID, Grants: []store.Grant{{UserID: ada.User.ID, ProjectID: projA, Role: store.RoleDeveloper}}})
		// The request names a server, seen by name, and domains the handler resolves
		// within the caller's projects itself, so the scope check passes it on.
		req := &dockwellv1.PlanIngressJoinRequest{ServerId: "srv_01JD6Z3R8M9QF2K7T4XW5BNCA1", Domains: []string{"docs.example.com"}}
		if err := i.checkScope(ctx, dockwellv1connect.DomainServicePlanIngressJoinProcedure, req); err != nil {
			t.Fatalf("the scope check refused a join: %v", err)
		}
		res := &dockwellv1.PlanIngressJoinResponse{Domains: []*dockwellv1.IngressJoinDomain{
			{Domain: "shop.example.com", EnvironmentId: envA, Added: true},
			{Domain: "docs.example.com", EnvironmentId: envB, Message: "Left out."},
		}}
		if _, err := i.filter(ctx, dockwellv1connect.DomainServicePlanIngressJoinProcedure, res); err != nil {
			t.Fatal(err)
		}
		if len(res.GetDomains()) != 1 || res.GetDomains()[0].GetDomain() != "shop.example.com" {
			t.Fatalf("a developer of %s reads %v", projA, res.GetDomains())
		}
	})
}
