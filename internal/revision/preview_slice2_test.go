// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

func previewVolumesWithPrefix(d *dockertest.Engine, prefix string) []string {
	var found []string
	for _, name := range d.VolumeNames() {
		v := d.Volume(name)
		if v != nil && strings.HasPrefix(v.Labels[docker.LabelPreviewStorageIdentity], prefix) {
			found = append(found, name)
		}
	}
	return found
}

// Deferred Low #2:
//  1. A failed open that rolls back attaches storage identities so built-service
//     image volumes are removed immediately instead of left behind.
//  2. A built service that a redeploy drops attaches its storage identity on the
//     delete step so its image volumes are removed too.
func TestPreviewDeferredLow2ImageVolumesRemovedOnRollbackAndDroppedService(t *testing.T) {
	ctx := t.Context()
	const repoURL = "https://github.com/acme/web.git"
	const commit1 = "1111111111111111111111111111111111111111"

	seedBuiltWorker := func(t *testing.T, f *previewFixture, name string) {
		t.Helper()
		now := time.Now().UTC()
		if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
			raw, err := proto.Marshal(&resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{}},
				Build: &resourcev1.ImageBuild{
					Source: &resourcev1.ImageBuild_Git{Git: &resourcev1.GitSource{Url: repoURL, Ref: "main"}},
				},
			})
			if err != nil {
				return err
			}
			svcID := "svc_" + name
			sealed, err := f.e.sealer.Seal(ctx, tx.Tx, store.InRevision(svcID, string(service.Kind), 1), raw)
			if err != nil {
				return err
			}
			chID := "chg_" + name
			if err := tx.CreateChange(ctx, store.Change{ID: chID, Summary: "seed " + name, Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{ID: svcID, Kind: string(service.Kind), Scope: f.staging, Name: name, Spec: sealed, Change: chID, Position: 1, At: now}); err != nil {
				return err
			}
			return tx.PlaceRevision(ctx, svcID, 1, []string{"srv_A"}, now)
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("failed open rollback removes built-service image volumes via storage identity", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		f.e.SetSources(&fakePreviewSources{commits: map[string]string{"feature/rollback-imgvol": commit1}})
		f.builders["srv_A"].volumes = []string{"/cache"}

		seedBuiltWorker(t, f, "a-worker")
		apply(t, f.e, propose(t, f.e, "Seed staging z-web",
			Edit{
				Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "z-web"},
				Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image: "nginx:1.27",
				}}},
				Servers: []string{"srv_A"},
			},
		))

		// Wrap srv_A's agent so z-web's Apply fails AFTER a-worker builds & creates its preview image volume,
		// forcing rollBack() to undo a-worker with storage identity attached.
		baseAgent := f.agents["srv_A"]
		f.agents["srv_A"] = &failApplyServiceAgent{Agent: baseAgent, failName: "z-web"}

		p, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
			ProjectID:           f.projID,
			SourceEnvironmentID: f.staging,
			Branch:              "feature/rollback-imgvol",
			Generation:          1,
			By:                  By{Actor: "alice", Via: "cli"},
		})
		if err != nil {
			t.Fatalf("PlanPreviewOpen: %v", err)
		}
		if err := f.e.Apply(ctx, p.Change); err == nil {
			t.Fatal("expected preview open to fail when z-web apply fails")
		}

		// After rollback, no preview image volume carrying the preview's storage identity may remain.
		if left := previewVolumesWithPrefix(f.docker["srv_A"], res.EnvironmentID+":1:"); len(left) > 0 {
			t.Fatalf("preview image volumes survived failed-open rollback: %v", left)
		}
	})

	t.Run("redeploy that drops a built service removes its image volumes via storage identity", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		f.e.SetSources(&fakePreviewSources{commits: map[string]string{"feature/drop-svc": commit1}})
		f.builders["srv_A"].volumes = []string{"/cache"}

		apply(t, f.e, propose(t, f.e, "Seed staging web",
			Edit{
				Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
				Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image: "nginx:1.27",
				}}},
				Servers: []string{"srv_A"},
			},
		))
		seedBuiltWorker(t, f, "worker")

		res := openSimplePreview(t, f, "feature/drop-svc")

		// Confirm worker created an image volume with the preview's storage identity.
		if got := previewVolumesWithPrefix(f.docker["srv_A"], res.EnvironmentID+":1:"); len(got) == 0 {
			t.Fatal("expected built worker image volume to be tagged with preview storage identity after open")
		}

		// Drop worker from staging (Spec == nil deletes it), then redeploy the preview.
		apply(t, f.e, propose(t, f.e, "Drop staging worker",
			Edit{Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "worker"}},
		))
		rp, _, err := f.e.PlanPreviewRedeploy(ctx, PreviewRedeployRequest{
			PreviewEnvID: res.EnvironmentID,
			By:           By{Actor: "alice", Via: "cli"},
		})
		if err != nil {
			t.Fatalf("PlanPreviewRedeploy: %v", err)
		}
		apply(t, f.e, rp)

		// The dropped built worker's image volume must be gone (not left behind in Docker or kept ledger).
		if left := previewVolumesWithPrefix(f.docker["srv_A"], res.EnvironmentID+":1:"); len(left) > 0 {
			t.Fatalf("dropped built service image volumes survived redeploy: %v", left)
		}
	})
}

func TestPreviewPolicyEditorStampingAndForgeryRefusal(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")

	now := time.Now().UTC()
	edGrant := store.Grant{UserID: "usr_ed", ProjectID: store.Install, Role: store.RoleAdmin, CreatedAt: now}
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateUser(ctx, store.User{ID: "usr_ed", Email: "ed@example.com", Name: "Ed", Role: store.RoleAdmin, WebAuthnHandle: []byte("ed"), CreatedAt: now}); err != nil {
			return err
		}
		return tx.SetGrant(ctx, edGrant)
	}); err != nil {
		t.Fatal(err)
	}

	// Forging editor_user_id on a policy edit is refused.
	_, err := f.e.Propose(ctx, Proposal{
		Summary: "Forge preview editor",
		Actor:   "mallory",
		Edits: []Edit{{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
			Spec: &resourcev1.Environment{
				Previews: &resourcev1.PreviewPolicy{
					Enabled:      true,
					Server:       "srv_A",
					Zone:         "preview.example.com",
					DnsProvider:  "cf",
					EditorUserId: "usr_ed",
				},
			},
		}},
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("forged editor_user_id = %v, want ErrInvalid", err)
	}

	// Engine stamps editor_user_id and editor_grants from place.Caller on legitimate policy edits.
	edCtx := place.WithCaller(ctx, place.Caller{UserID: "usr_ed", Grants: []store.Grant{edGrant}})
	p, err := f.e.Propose(edCtx, Proposal{
		Summary: "Configure preview rules on staging (preview.example.com)",
		Actor:   "ed",
		Edits: []Edit{{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
			Spec: &resourcev1.Environment{
				Previews: &resourcev1.PreviewPolicy{
					Enabled:     true,
					Server:      "srv_A",
					Zone:        "preview.example.com",
					DnsProvider: "cf",
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("legitimate policy Propose: %v", err)
	}
	apply(t, f.e, p)

	var envSpec resourcev1.Environment
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		rec, err := tx.GetResourceByID(ctx, f.staging)
		if err != nil {
			return err
		}
		return proto.Unmarshal(rec.Spec, &envSpec)
	}); err != nil {
		t.Fatal(err)
	}
	pol := envSpec.GetPreviews()
	if pol.GetEditorUserId() != "usr_ed" {
		t.Fatalf("stamped EditorUserId = %q, want usr_ed", pol.GetEditorUserId())
	}
	if len(pol.GetEditorGrants()) != 1 || pol.GetEditorGrants()[0].GetRole() != store.RoleAdmin {
		t.Fatalf("stamped EditorGrants = %+v, want [admin@install]", pol.GetEditorGrants())
	}
}

func TestPreviewPinnedCommitAndTransactionalGuardRechecks(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")

	now := time.Now().UTC()
	edGrant := store.Grant{UserID: "usr_ed", ProjectID: store.Install, Role: store.RoleAdmin, CreatedAt: now}
	authGrant := store.Grant{UserID: "usr_auth", ProjectID: f.projID, Role: store.RoleDeveloper, CreatedAt: now}
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		for _, u := range []store.User{
			{ID: "usr_ed", Email: "ed@example.com", Name: "Ed", Role: store.RoleAdmin, WebAuthnHandle: []byte("ed"), CreatedAt: now},
			{ID: "usr_auth", Email: "auth@example.com", Name: "Auth", WebAuthnHandle: []byte("auth"), CreatedAt: now},
		} {
			if err := tx.CreateUser(ctx, u); err != nil {
				return err
			}
		}
		if err := tx.SetGrant(ctx, edGrant); err != nil {
			return err
		}
		return tx.SetGrant(ctx, authGrant)
	}); err != nil {
		t.Fatal(err)
	}

	edCtx := place.WithCaller(ctx, place.Caller{UserID: "usr_ed", Grants: []store.Grant{edGrant}})
	pSetup, err := f.e.Propose(edCtx, Proposal{
		Summary: "Configure preview rules on staging (preview.example.com)",
		Actor:   "ed",
		Edits: []Edit{
			{
				Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
				Spec: &resourcev1.Environment{
					Previews: &resourcev1.PreviewPolicy{
						Enabled:      true,
						Server:       "srv_A",
						Zone:         "preview.example.com",
						DnsProvider:  "cf",
						RepositoryId: 77,
					},
				},
			},
			{
				Ref:     resource.Ref{Kind: volume.Kind, Scope: f.staging, Name: "data"},
				Spec:    &resourcev1.Volume{},
				Servers: []string{"srv_A"},
			},
			{
				Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
				Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image:  "nginx:1.27",
					Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/data"}},
				}}},
				Servers: []string{"srv_A"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, pSetup)

	var stagingRev int
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		rec, err := tx.GetResourceByID(ctx, f.staging)
		if err != nil {
			return err
		}
		stagingRev = rec.Revision
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	pinnedCommit := "0123456789abcdef0123456789abcdef01234567"
	exp := now.Add(7 * 24 * time.Hour)
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreatePreview(ctx, store.Preview{
			ID:                  "pvw_1",
			ProjectID:           f.projID,
			SourceEnvironmentID: f.staging,
			EnvironmentID:       "env_pr12_g1",
			EnvironmentName:     "staging-pr-12-g1",
			Branch:              "feat/pinned",
			PullRequest:         12,
			Generation:          1,
			BaseRepositoryID:    77,
			HeadRepositoryID:    77,
			HeadCommit:          pinnedCommit,
			Capabilities:        "deploy",
			State:               store.PreviewWaiting,
			CreatedAt:           now,
			ExpiresAt:           &exp,
		}); err != nil {
			return err
		}
		return tx.CreatePreviewAuthorization(ctx, store.PreviewAuthorization{
			ID:                  "pva_1",
			PreviewID:           "pvw_1",
			ProjectID:           f.projID,
			SourceEnvironmentID: f.staging,
			BaseRepositoryID:    77,
			HeadRepositoryID:    77,
			PullRequest:         12,
			Generation:          1,
			Commit:              pinnedCommit,
			PolicyRevision:      stagingRev,
			Capabilities:        "deploy",
			AuthorizerUserID:    "usr_auth",
			AuthorizerActor:     "Auth",
			CreatedAt:           now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	guard := &PreviewDeployGuard{
		PreviewID:           "pvw_1",
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		SourceRevision:      stagingRev,
		SourceProtected:     false,
		PolicyRevision:      stagingRev,
		PullRequest:         12,
		Generation:          1,
		BaseRepositoryID:    77,
		HeadRepositoryID:    77,
		Commit:              pinnedCommit,
		Capabilities:        []string{"deploy"},
		AuthorizationID:     "pva_1",
		AuthorizerUserID:    "usr_auth",
		EditorUserID:        "usr_ed",
	}

	// 1. Plan succeeds when all grants & unprotected source hold.
	plan1, res1, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feat/pinned",
		PullRequest:         12,
		PinnedCommit:        pinnedCommit,
		Generation:          1,
		BaseRepositoryID:    77,
		HeadRepositoryID:    77,
		Capabilities:        []string{"deploy"},
		DeployGuard:         guard,
		By:                  By{Actor: "preview-deploy", Via: "automatic"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen with valid guard: %v", err)
	}
	if res1.Commit != pinnedCommit {
		t.Fatalf("res1.Commit = %q, want pinned %q", res1.Commit, pinnedCommit)
	}

	// 2. Make source environment protected BEFORE committing plan1 -> transactional commitOwned MUST refuse!
	pProt, err := f.e.Propose(edCtx, Proposal{
		Summary: "Protect staging",
		Actor:   "ed",
		Edits: []Edit{{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
			Spec: &resourcev1.Environment{
				Protection: resourcev1.Protection_PROTECTION_PROTECTED,
				Previews: &resourcev1.PreviewPolicy{
					Enabled:      true,
					Server:       "srv_A",
					Zone:         "preview.example.com",
					DnsProvider:  "cf",
					RepositoryId: 77,
				},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, pProt)

	err = f.e.Apply(ctx, plan1.Change)
	var blockErr *PreviewBlockError
	if !errors.As(err, &blockErr) || blockErr.Code != PreviewReasonSourceProtected {
		t.Fatalf("Apply after source env became protected = %v, want PreviewBlockError(%s)", err, PreviewReasonSourceProtected)
	}

	// 3. Unprotect staging, narrow authorizer to viewer -> PlanPreviewOpen MUST be blocked with authorizer_grants_lost.
	pUnprot, err := f.e.Propose(edCtx, Proposal{
		Summary: "Unprotect staging",
		Actor:   "ed",
		Edits: []Edit{{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
			Spec: &resourcev1.Environment{
				Protection: resourcev1.Protection_PROTECTION_OPEN,
				Previews: &resourcev1.PreviewPolicy{
					Enabled:      true,
					Server:       "srv_A",
					Zone:         "preview.example.com",
					DnsProvider:  "cf",
					RepositoryId: 77,
				},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, pUnprot)

	if err := f.db.View(ctx, func(tx *store.Tx) error {
		rec, err := tx.GetResourceByID(ctx, f.staging)
		if err != nil {
			return err
		}
		guard.SourceRevision = rec.Revision
		guard.PolicyRevision = rec.Revision
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return tx.SetGrant(ctx, store.Grant{UserID: "usr_auth", ProjectID: f.projID, Role: store.RoleViewer, CreatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return tx.CreatePreviewAuthorization(ctx, store.PreviewAuthorization{
			ID:                  "pva_2",
			PreviewID:           "pvw_1",
			ProjectID:           f.projID,
			SourceEnvironmentID: f.staging,
			BaseRepositoryID:    77,
			HeadRepositoryID:    77,
			PullRequest:         12,
			Generation:          1,
			Commit:              pinnedCommit,
			PolicyRevision:      guard.PolicyRevision,
			Capabilities:        "deploy",
			AuthorizerUserID:    "usr_auth",
			AuthorizerActor:     "Auth",
			CreatedAt:           now.Add(time.Second),
		})
	}); err != nil {
		t.Fatal(err)
	}
	guard.AuthorizationID = "pva_2"
	_, _, err = f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feat/pinned",
		PullRequest:         12,
		PinnedCommit:        pinnedCommit,
		Generation:          1,
		BaseRepositoryID:    77,
		HeadRepositoryID:    77,
		Capabilities:        []string{"deploy"},
		DeployGuard:         guard,
		By:                  By{Actor: "preview-deploy", Via: "automatic"},
	})
	if !errors.As(err, &blockErr) || blockErr.Code != PreviewReasonAuthorizerGrantsLost {
		t.Fatalf("PlanPreviewOpen after authorizer narrowed to viewer = %v, want PreviewBlockError(%s)", err, PreviewReasonAuthorizerGrantsLost)
	}

	// 4. Restore authorizer, narrow editor to viewer -> blocked with editor_grants_lost.
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.SetGrant(ctx, authGrant); err != nil {
			return err
		}
		return tx.SetGrant(ctx, store.Grant{UserID: "usr_ed", ProjectID: store.Install, Role: store.RoleViewer, CreatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feat/pinned",
		PullRequest:         12,
		PinnedCommit:        pinnedCommit,
		Generation:          1,
		BaseRepositoryID:    77,
		HeadRepositoryID:    77,
		Capabilities:        []string{"deploy"},
		DeployGuard:         guard,
		By:                  By{Actor: "preview-deploy", Via: "automatic"},
	})
	if !errors.As(err, &blockErr) || blockErr.Code != PreviewReasonEditorGrantsLost {
		t.Fatalf("PlanPreviewOpen after editor narrowed to viewer = %v, want PreviewBlockError(%s)", err, PreviewReasonEditorGrantsLost)
	}

	// 5. ScopedPreviewCaller is strictly scoped to projectID at developer rights.
	caller := ScopedPreviewCaller(f.projID, "usr_auth")
	if len(caller.Grants) != 1 || caller.Grants[0].Role != store.RoleDeveloper || caller.Grants[0].ProjectID != f.projID || !caller.TokenInProjects {
		t.Fatalf("ScopedPreviewCaller = %+v, want [developer@%s, TokenInProjects=true]", caller, f.projID)
	}
}

type failApplyServiceAgent struct {
	resource.Agent
	failName string
}

func (a *failApplyServiceAgent) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if step.Ref.Kind == service.Kind && step.Ref.Name == a.failName && desired != nil {
		return errors.New("simulated apply failure for " + a.failName)
	}
	return a.Agent.Apply(ctx, step, desired)
}
