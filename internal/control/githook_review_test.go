// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/gitlab/gltest"
	logapi "github.com/dockwell/dockwell/internal/control/logs"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestGitHookApplyRequiresTheCallersCurrentReview(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		gl := gltest.New()
		t.Cleanup(gl.Close)
		server := httptest.NewServer(gl)
		t.Cleanup(server.Close)
		f := startFullConfig(t, backend, nil, slog.New(slog.DiscardHandler), nil, logapi.Options{}, func(cfg *Config) {
			cfg.GitLab = GitLabConfig{Base: server.URL, Client: server.Client()}
		})
		g := gitBenchOn(t, benchOn(t, f))
		g.repo.Commit("main", "First", map[string]string{"Dockerfile": webDockerfile})
		gl.SetRepo("acme/web", g.repo.BareDir())
		gl.SetProjects([]gltest.Project{{
			PathWithNamespace: "acme/web", WebURL: "https://gitlab.example.com/acme/web", DefaultBranch: "main",
		}})
		connectGitLab := func(prefix string) {
			t.Helper()
			g.done(t, g.propose(t, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: "gitlab.connection", Name: "main-gitlab"},
				Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_GitlabConnection{GitlabConnection: &resourcev1.GitLabConnection{
					InstanceUrl: "https://gitlab.example.com", Token: gltest.TokenAPI, PathPrefix: prefix,
				}}},
			}))
		}
		connectGitLab("acme")
		edit := g.buildEdit("main", nil)
		edit.GetSpec().GetService().GetBuild().GetGit().Url = "https://gitlab.example.com/acme/web"
		g.done(t, g.propose(t, edit))
		service := g.service(t, "", "web").GetId()
		hooks := dockwellv1connect.NewGitHookServiceClient(g.b, g.b.origin, connect.WithProtoJSON())
		assertStale := func(err error) {
			t.Helper()
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != "plan_stale" {
				t.Fatalf("applying an unreviewed or stale hook change returned %v", err)
			}
		}
		applyCreate := func(planID string) (*dockwellv1.CreateGitHookResponse, error) {
			t.Helper()
			result, err := hooks.CreateGitHook(ctx, connect.NewRequest(&dockwellv1.CreateGitHookRequest{
				Id: service, PlanId: planID, Proof: stepUpFor(t, g.b, dockwellv1.StepUpAction_STEP_UP_ACTION_CREATE_GIT_HOOK, service),
			}))
			if err != nil {
				return nil, err
			}
			return result.Msg, nil
		}
		noHook := func() {
			t.Helper()
			if err := f.store.View(ctx, func(tx *store.Tx) error {
				_, err := tx.GitHookOf(ctx, service)
				if !errors.Is(err, store.ErrNotFound) {
					t.Errorf("stale create changed the credential: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if gl.ProjectHooks("acme/web") != 0 {
				t.Fatal("stale create touched GitLab")
			}
		}
		_, err := applyCreate("")
		assertStale(err)
		noHook()

		var app store.Resource
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			var err error
			app, err = tx.GetResourceByID(ctx, service)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		other, err := f.engine.PlanGitHook(ctx, "user:usr_other", app, revision.GitHookEdit{Action: "create", Mode: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = applyCreate(other.Change)
		assertStale(err)
		noHook()

		review := func() string {
			t.Helper()
			result, err := hooks.CreateGitHook(ctx, connect.NewRequest(&dockwellv1.CreateGitHookRequest{Id: service, PlanOnly: true}))
			if err != nil {
				t.Fatal(err)
			}
			if result.Msg.GetPlan().GetConnection() != "main-gitlab" {
				t.Fatalf("review did not name the GitLab connection: %v", result.Msg.GetPlan())
			}
			return result.Msg.GetPlan().GetId()
		}
		stale := review()
		connectGitLab("")
		_, err = applyCreate(stale)
		assertStale(err)
		noHook()

		created, err := applyCreate(review())
		if err != nil || !created.GetHook().GetGitlab().GetRegistered() {
			t.Fatalf("applying the current review: %v, %v", created, err)
		}
		hookID := created.GetHook().GetId()
		var before store.GitHook
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			var err error
			before, err = tx.GetGitHook(ctx, hookID)
			if err != nil {
				return err
			}
			// The staged generation is waiting for GitLab. Leave its retry
			// budget spent so the background worker cannot clear the fixture.
			if err := tx.RenewGitHookRegistration(ctx, hookID, []byte("sealed"), time.Now().Add(time.Minute)); err != nil {
				return err
			}
			reg, err := tx.GitHookRegistration(ctx, hookID)
			if err != nil {
				return err
			}
			reg.Attempts = store.MaxGitHookAttempts - 1
			return tx.FinishGitHookRegistration(ctx, reg, reg.RemoteID, "gitlab_hook_permission", time.Now())
		}); err != nil {
			t.Fatal(err)
		}
		_, err = hooks.RotateGitHookSecret(ctx, connect.NewRequest(&dockwellv1.RotateGitHookSecretRequest{Id: service, PlanOnly: true}))
		assertStale(err)
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			after, err := tx.GetGitHook(ctx, hookID)
			if err == nil && !after.SecretAt.Equal(before.SecretAt) {
				t.Error("a pending rotation changed the credential")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
