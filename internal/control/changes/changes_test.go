// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/place"
	dwid "github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A client that went away while an agent planned is a cancelled call, not
// an agent that failed; an agent that ran out of time is a timeout.
func TestACancelledCallIsntAnAgentFailure(t *testing.T) {
	h := &Handler{logger: slog.New(slog.DiscardHandler)}
	err := h.rpcError(t.Context(), &revision.AgentError{Server: "hz-1", Doing: "plan", Err: context.Canceled})
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("a plan its client cancelled = %v, want canceled", err)
	}
	err = h.rpcError(t.Context(), &revision.AgentError{
		Server: "hz-1", Doing: "plan",
		Err: fmt.Errorf("hz-1's agent didn't answer within 1 minute: %w", context.DeadlineExceeded),
	})
	var cerr *connect.Error
	if connect.CodeOf(err) != connect.CodeDeadlineExceeded || !asConnect(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "agent_timeout" {
		t.Errorf("a plan an agent didn't answer in time = %v, want agent_timeout", err)
	}
}

func asConnect(err error, target **connect.Error) bool {
	c, ok := err.(*connect.Error) //nolint:errorlint // rpcError returns it unwrapped
	*target = c
	return ok
}

// A project is resolved as scope.Tree resolves it: with none, there's no
// choice to make, only nothing to find.
func TestAProjectResolvesAsTheScopeTreeDoes(t *testing.T) {
	_, err := resolve(t.Context(), nil, &scope.Tree{}, resource.LevelProject, "", "")
	if !errors.Is(err, scope.ErrNotFound) {
		t.Errorf("the only project of none = %v, want scope.ErrNotFound", err)
	}
	tree := &scope.Tree{Projects: []scope.Project{{ID: "prj_1", Name: "default"}, {ID: "prj_2", Name: "shop"}}}
	if id, err := resolve(t.Context(), nil, tree, resource.LevelProject, "", "shop"); err != nil || id != "prj_2" {
		t.Errorf("project shop = %s, %v", id, err)
	}
	var choice *scope.ChoiceError
	if _, err := resolve(t.Context(), nil, tree, resource.LevelProject, "", ""); !errors.As(err, &choice) {
		t.Errorf("the only project of two = %v, want a choice", err)
	}
}

// What a server did with a confirmation reaches whoever sent it: kept is no
// error; a change whose time ran out first rolled back, and says so; nothing
// waiting is said apart.
func TestAConfirmationSaysWhatTheServerDid(t *testing.T) {
	if err := verdictError("chg_1", resource.AccessKept); err != nil {
		t.Errorf("kept: %v", err)
	}
	for v, want := range map[resource.AccessVerdict]string{
		resource.AccessRolledBack: "rolled_back",
		resource.AccessNotWaiting: "not_waiting",
		0:                         "not_waiting",
	} {
		err := verdictError("chg_1", v)
		var cerr *connect.Error
		if !errors.As(err, &cerr) || cerr.Code() != connect.CodeFailedPrecondition || cerr.Meta().Get(authapi.ReasonKey) != want {
			t.Errorf("verdict %v: %v, want %s", v, err, want)
		}
	}
}

func TestAServerToRunOnIsNamedByNameOrID(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		h, _, _, db := engineWith(t, b, 0)
		now := time.Now()
		// web-1 was removed, and a server of the same name joined after it.
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			for _, s := range []store.Server{
				{ID: "srv_old", Name: "web-1", CreatedAt: now, CertSerial: "old", CertNotAfter: now},
				{ID: "srv_web1", Name: "web-1", CreatedAt: now, CertSerial: "web1", CertNotAfter: now},
				{ID: "srv_web2", Name: "web-2", CreatedAt: now, CertSerial: "web2", CertNotAfter: now},
			} {
				if err := tx.CreateServer(t.Context(), s); err != nil {
					return err
				}
				if s.ID == "srv_old" {
					if err := tx.RevokeServer(t.Context(), s.ID, now); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		app := &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}}}
		on := func(servers ...string) ([]string, error) {
			out, err := h.edits(t.Context(), []*dockwellv1.Edit{{Resource: &dockwellv1.ResourceRef{Scope: "production", Name: "web"}, Spec: app, Servers: servers}})
			if err != nil {
				return nil, err
			}
			return out[0].Servers, nil
		}
		for _, c := range []struct {
			given []string
			want  []string
		}{
			{[]string{"web-1"}, []string{"srv_web1"}},
			{[]string{"srv_web2", "web-1"}, []string{"srv_web2", "srv_web1"}},
			// An ID goes as it is, so planning says its server was removed.
			{[]string{"srv_old"}, []string{"srv_old"}},
			{nil, nil},
		} {
			if got, err := on(c.given...); err != nil || !slices.Equal(got, c.want) {
				t.Errorf("--on %v = %v, %v, want %v", c.given, got, err, c.want)
			}
		}
		_, err := on("web-9")
		if !errors.Is(err, scope.ErrNotFound) || err.Error() != "there's no server web-9 in the fleet. Choose web-1 or web-2, by name or ID" {
			t.Errorf("--on web-9 = %v, want no server web-9, with web-1 or web-2 to choose", err)
		}
	})
}

type stubServiceAgent struct{}

func (stubServiceAgent) Plan(_ context.Context, desired []resource.Desired) ([]resource.Step, error) {
	steps := make([]resource.Step, len(desired))
	for i := range desired {
		steps[i] = resource.Step{Ref: desired[i].Ref, Action: resource.ActionCreate}
	}
	return steps, nil
}

func (stubServiceAgent) Apply(context.Context, resource.Step, proto.Message) error { return nil }

func (stubServiceAgent) Observe(_ context.Context, refs []resource.Ref) ([]proto.Message, error) {
	return make([]proto.Message, len(refs)), nil
}

// TestApplyRefusesAPITokenAndDemandsPasskeyToArmDatabaseFailover kills the
// passkey-gate mutations in changes.go: API tokens must never apply a plan
// that arms automatic database failover, and a browser session must supply
// both the reviewed plan fingerprint and a passkey step-up proof (ADR 0137 M9).
func TestApplyRefusesAPITokenAndDemandsPasskeyToArmDatabaseFailover(t *testing.T) {
	h, e, fl, db := engineWith(t, store.SQLite, 1)
	fl["srv_1"].agent = stubServiceAgent{}
	ctx := t.Context()

	key, err := seal.LoadOrCreate(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	authSvc, err := auth.New(auth.Config{DB: db, Key: key, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	h.auth = authSvc

	var envID string
	if err := db.View(ctx, func(tx *store.Tx) error {
		envs, err := tx.ListKind(ctx, "environment")
		if err != nil {
			return err
		}
		if len(envs) > 0 {
			envID = envs[0].ID
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if envID == "" {
		t.Fatal("default environment not found")
	}

	// Propose a plan that arms automatic failover on a database service.
	plan, err := e.Propose(ctx, revision.Proposal{
		Summary: "Turn on automatic failover for db",
		Actor:   "user:usr_admin",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: service.Kind, Scope: envID, Name: "db"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}},
				DatabaseFailover: &resourcev1.DatabaseFailover{
					Enabled: true, Mode: resourcev1.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
					WaitSeconds: 45, MaxLagSeconds: 30,
				},
			},
			Servers:              []string{"srv_1"},
			SetsDatabaseFailover: true,
		}},
	})
	if err != nil {
		t.Fatalf("Propose arm plan: %v", err)
	}
	if !plan.HasDatabaseFailoverArm() {
		t.Fatal("expected HasDatabaseFailoverArm on arming plan")
	}

	admin := store.User{ID: "usr_admin", Role: store.RoleOwner}

	// 1. API token MUST be refused with PermissionDenied + needs_session.
	tokenCtx := authapi.As(ctx, auth.Client{}, auth.Principal{
		User:  admin,
		Token: &store.APIToken{ID: "tok_1", UserID: admin.ID},
	})
	_, err = h.ApplyChange(tokenCtx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id:          plan.Change,
		Fingerprint: plan.Fingerprint,
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodePermissionDenied || cerr.Meta().Get(authapi.ReasonKey) != authapi.ReasonNeedsSession {
		t.Fatalf("ApplyChange with API token = %v, want PermissionDenied/%s", err, authapi.ReasonNeedsSession)
	}

	// 2. Browser session without fingerprint MUST be refused with needs_confirmation.
	sessionCtx := authapi.As(ctx, auth.Client{}, auth.Principal{
		User:    admin,
		Session: store.Session{ID: "ses_1", UserID: admin.ID},
	})
	_, err = h.ApplyChange(sessionCtx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id: plan.Change,
	}))
	if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "needs_confirmation" {
		t.Fatalf("ApplyChange without fingerprint = %v, want needs_confirmation", err)
	}

	// 3. Browser session with fingerprint but without passkey step-up proof MUST demand step-up.
	_, err = h.ApplyChange(sessionCtx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id:          plan.Change,
		Fingerprint: plan.Fingerprint,
	}))
	if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != authapi.ReasonNeedsStepUp {
		t.Fatalf("ApplyChange without passkey proof = %v, want %s", err, authapi.ReasonNeedsStepUp)
	}
}

func TestOldPrimaryCopyDeletionRequiresReviewAndPasskey(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		h, e, _, db := engineWith(t, backend, 0)
		ctx := t.Context()
		key, err := seal.LoadOrCreate(filepath.Join(t.TempDir(), "key"))
		if err != nil {
			t.Fatal(err)
		}
		h.auth, err = auth.New(auth.Config{DB: db, Key: key, Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		var env store.Resource
		keeper := secretstest.Keeper(db, resource.NewRegistry(&volume.Driver{}))
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			envs, err := tx.ListKind(ctx, "environment")
			if err != nil {
				return err
			}
			env = envs[0]
			const change, volumeID = "chg_old_primary", "vol_old_primary"
			now := time.Now()
			if err := tx.CreateChange(ctx, store.Change{ID: change, State: store.ChangeApplied, CreatedAt: now, Plan: []byte("{}")}); err != nil {
				return err
			}
			raw, err := proto.Marshal(&resourcev1.Volume{Driver: "local"})
			if err != nil {
				return err
			}
			sealed, err := keeper.Seal(ctx, tx.Tx, store.InRevision(volumeID, string(volume.Kind), 1), raw)
			if err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				Kind: string(volume.Kind), Scope: env.ID, Name: "orders-data", ID: volumeID, Number: 1, Change: change, Spec: sealed, At: now,
			}); err != nil {
				return err
			}
			return tx.KeepDatabaseRetiredCopy(ctx, store.DatabaseRetiredCopy{
				VolumeID: volumeID, DatabaseID: "svc_orders", DatabaseName: "orders", ServerID: "srv_old", ServerName: "db-1", Slot: "dw_rep_old",
			})
		}); err != nil {
			t.Fatal(err)
		}
		user := store.User{ID: "usr_admin", Role: store.RoleOwner}
		session := authapi.As(ctx, auth.Client{}, auth.Principal{User: user, Session: store.Session{ID: "ses_1", UserID: user.ID}})
		for _, edit := range []revision.Edit{
			{Ref: resource.Ref{Kind: volume.Kind, Scope: env.ID, Name: "orders-data"}},
			{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: env.Scope, Name: env.Name}, WithContents: true},
		} {
			edits := []revision.Edit{edit}
			if edit.Ref.Kind == scope.EnvironmentKind {
				edits = append(edits, revision.Edit{
					Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: env.Scope, Name: "staging"}, Spec: &resourcev1.Environment{},
				})
			}
			plan, err := e.Propose(ctx, revision.Proposal{Summary: "Delete old primary data", Actor: "user:usr_admin", Edits: edits})
			if err != nil {
				t.Fatal(err)
			}
			if !plan.DeletesDatabaseRetiredCopy() || !plan.Destructive() {
				t.Fatalf("delete %s has no old-primary warning: %+v", edit.Ref.Kind, plan.Notes)
			}
			for _, check := range []struct{ fingerprint, reason string }{{"", "needs_confirmation"}, {plan.Fingerprint, authapi.ReasonNeedsStepUp}} {
				_, err := h.ApplyChange(session, connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: plan.Change, Fingerprint: check.fingerprint}))
				var got *connect.Error
				if !errors.As(err, &got) || got.Meta().Get(authapi.ReasonKey) != check.reason {
					t.Fatalf("apply %s: %v, want %s", edit.Ref.Kind, err, check.reason)
				}
			}
		}
	})
}

// TestLastCopyReplicaRemovalRequiresPasskey verifies E4: removing the last
// reachable replica of a database whose primary server was removed requires a
// browser session, plan fingerprint, and passkey step-up proof.
func TestLastCopyReplicaRemovalRequiresPasskey(t *testing.T) {
	h, e, fl, db := engineWith(t, store.SQLite, 1)
	fl["srv_1"].agent = stubServiceAgent{}
	ctx := t.Context()

	key, err := seal.LoadOrCreate(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	authSvc, err := auth.New(auth.Config{DB: db, Key: key, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	h.auth = authSvc

	var envID string
	if err := db.View(ctx, func(tx *store.Tx) error {
		envs, err := tx.ListKind(ctx, "environment")
		if err != nil {
			return err
		}
		if len(envs) > 0 {
			envID = envs[0].ID
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	plan, err := e.Propose(ctx, revision.Proposal{
		Summary: "Remove the PostgreSQL replica on db-2",
		Actor:   "user:usr_admin",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: service.Kind, Scope: envID, Name: "db"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}},
			},
			Servers: []string{"srv_1"},
		}},
		Notes: []revision.Note{{
			Reason:  "database_replica_remove_last_copy",
			Ref:     resource.Ref{Kind: service.Kind, Scope: envID, Name: "db"},
			Message: "db-2 holds the only reachable copy of db's data. Removing this replica deletes that data permanently. Applying this takes a person and their passkey.",
		}},
	})
	if err != nil {
		t.Fatalf("Propose last-copy plan: %v", err)
	}
	if !plan.HasLastCopyReplicaRemoval() {
		t.Fatal("expected HasLastCopyReplicaRemoval on plan")
	}

	admin := store.User{ID: "usr_admin", Role: store.RoleOwner}

	tokenCtx := authapi.As(ctx, auth.Client{}, auth.Principal{
		User:  admin,
		Token: &store.APIToken{ID: "tok_1", UserID: admin.ID},
	})
	_, err = h.ApplyChange(tokenCtx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id:          plan.Change,
		Fingerprint: plan.Fingerprint,
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodePermissionDenied || cerr.Meta().Get(authapi.ReasonKey) != authapi.ReasonNeedsSession {
		t.Fatalf("ApplyChange with API token = %v, want PermissionDenied/%s", err, authapi.ReasonNeedsSession)
	}

	sessionCtx := authapi.As(ctx, auth.Client{}, auth.Principal{
		User:    admin,
		Session: store.Session{ID: "ses_1", UserID: admin.ID},
	})
	_, err = h.ApplyChange(sessionCtx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id: plan.Change,
	}))
	if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != "needs_confirmation" {
		t.Fatalf("ApplyChange without fingerprint = %v, want needs_confirmation", err)
	}

	_, err = h.ApplyChange(sessionCtx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id:          plan.Change,
		Fingerprint: plan.Fingerprint,
	}))
	if !errors.As(err, &cerr) || cerr.Meta().Get(authapi.ReasonKey) != authapi.ReasonNeedsStepUp {
		t.Fatalf("ApplyChange without passkey proof = %v, want %s", err, authapi.ReasonNeedsStepUp)
	}

	// F4 / E4: an ordinary replica removal plan (healthy primary, no
	// database_replica_remove_last_copy note) must NOT require a passkey or session.
	ordinaryPlan, err := e.Propose(ctx, revision.Proposal{
		Summary: "Remove the PostgreSQL replica on db-2",
		Actor:   "user:usr_admin",
		Edits: []revision.Edit{{
			Ref: resource.Ref{Kind: service.Kind, Scope: envID, Name: "db-ordinary"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}},
			},
			Servers: []string{"srv_1"},
		}},
		Notes: []revision.Note{{
			Reason:  "database_replica_remove",
			Ref:     resource.Ref{Kind: service.Kind, Scope: envID, Name: "db-ordinary"},
			Message: "Drop the WAL slot and replication login from the primary first. Stop the replica and delete its volume when its agent is available",
		}},
	})
	if err != nil {
		t.Fatalf("Propose ordinary replica removal plan: %v", err)
	}
	if ordinaryPlan.HasLastCopyReplicaRemoval() {
		t.Fatal("ordinary replica removal must not set HasLastCopyReplicaRemoval")
	}
	if _, err := h.ApplyChange(tokenCtx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id:          ordinaryPlan.Change,
		Fingerprint: ordinaryPlan.Fingerprint,
	})); err != nil {
		t.Fatalf("F4/E4: ordinary replica removal must not require a passkey or session, got %v", err)
	}
}

// TestNarrowKeepsUnanchoredAndProjectNotesWhileStrippingOrgCertNotes verifies U1
// and W1 together on both Narrow branches (hidden == 0 and hidden > 0):
//   - A project developer reading their own change sees unanchored notes (empty
//     ResourceRef such as known_password, and server-scoped refs with empty Kind)
//     plus notes on their own project's resources, while org-level certificate
//     notes are stripped.
//   - On a cross-project change (hidden > 0), a developer holding an edit sees
//     unanchored notes and notes on held resources (not hidden-project or org
//     certificate notes), while a reader holding no edits sees none of them.
func TestNarrowKeepsUnanchoredAndProjectNotesWhileStrippingOrgCertNotes(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		h, e, fl, db := engineWith(t, b, 1)
		fl["srv_1"].agent = stubServiceAgent{}
		ctx := t.Context()

		var orgID, projID, envID string
		otherProjID := dwid.New(dwid.Project)
		otherEnvID := dwid.New(dwid.Environment)
		if err := db.View(ctx, func(tx *store.Tx) error {
			tree, err := scope.Load(ctx, tx)
			if err != nil {
				return err
			}
			orgID = tree.Organization.ID
			projID = tree.Projects[0].ID
			envID = tree.Projects[0].Environments[0].ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		projSpec, err := resource.Encode(&resourcev1.Project{})
		if err != nil {
			t.Fatal(err)
		}
		envSpec, err := resource.Encode(&resourcev1.Environment{Protection: scope.DefaultProtection(scope.DefaultEnvironment)})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			seedChange := dwid.New(dwid.Change)
			now := time.Now()
			if err := tx.CreateChange(ctx, store.Change{
				ID: seedChange, Summary: "Seed second project", Actor: "test", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now, AppliedAt: now,
			}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: otherProjID, Kind: string(scope.ProjectKind), Scope: orgID, Name: "other", Change: seedChange, At: now, Spec: projSpec,
			}); err != nil {
				return err
			}
			_, err := tx.AddRevision(ctx, store.NewRevision{
				ID: otherEnvID, Kind: string(scope.EnvironmentKind), Scope: otherProjID, Name: "production", Change: seedChange, At: now, Spec: envSpec,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		svcSpec := &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}},
		}
		noteReasons := func(ch *dockwellv1.Change) []string {
			out := make([]string, 0, len(ch.GetPlan().GetNotes()))
			for _, n := range ch.GetPlan().GetNotes() {
				out = append(out, n.GetReason())
			}
			slices.Sort(out)
			return out
		}

		// 1. hidden == 0: developer holds every edit in the change.
		ownPlan, err := e.Propose(ctx, revision.Proposal{
			Summary: "Deploy web",
			Actor:   "user:usr_dev",
			Edits: []revision.Edit{{
				Ref:     resource.Ref{Kind: service.Kind, Scope: envID, Name: "web"},
				Spec:    svcSpec,
				Servers: []string{"srv_1"},
			}},
			Notes: []revision.Note{
				{Reason: "known_password", Message: "It signs in as admin with a password everyone knows."},
				{Reason: "server_note", Ref: resource.Ref{Scope: "srv_1"}, Message: "Uses server storage."},
				{Reason: "project_edited", Ref: resource.Ref{Kind: service.Kind, Scope: envID, Name: "web"}, Message: "Web note."},
				{Reason: "project_unedited", Ref: resource.Ref{Kind: service.Kind, Scope: envID, Name: "db"}, Message: "Primary db note."},
				{Reason: "dns_move_wildcard_start", Ref: resource.Ref{Kind: "certificate", Scope: orgID, Name: "secret-wild"}, Message: "Shared certificate secret-wild moves with example.com."},
			},
		})
		if err != nil {
			t.Fatalf("Propose ownPlan: %v", err)
		}
		devCtx := place.WithCaller(ctx, place.Caller{
			UserID: "usr_dev",
			Grants: []store.Grant{{ProjectID: projID, Role: store.RoleDeveloper}},
		})
		gotOwn, err := h.change(devCtx, ownPlan.Change)
		if err != nil {
			t.Fatalf("h.change(ownPlan): %v", err)
		}
		wantOwn := []string{"known_password", "project_edited", "project_unedited", "server_note"}
		if got := noteReasons(gotOwn); !slices.Equal(got, wantOwn) {
			t.Fatalf("hidden==0 developer notes = %v, want %v", got, wantOwn)
		}

		// 2. hidden > 0: change edits resources in both projID and otherProjID.
		crossPlan, err := e.Propose(ctx, revision.Proposal{
			Summary: "Cross-project deploy",
			Actor:   "user:usr_admin",
			Edits: []revision.Edit{
				{
					Ref:     resource.Ref{Kind: service.Kind, Scope: envID, Name: "web2"},
					Spec:    svcSpec,
					Servers: []string{"srv_1"},
				},
				{
					Ref:     resource.Ref{Kind: service.Kind, Scope: otherEnvID, Name: "secret-svc"},
					Spec:    svcSpec,
					Servers: []string{"srv_1"},
				},
			},
			Notes: []revision.Note{
				{Reason: "known_password", Message: "It signs in as admin with a password everyone knows."},
				{Reason: "server_note", Ref: resource.Ref{Scope: "srv_1"}, Message: "Uses server storage."},
				{Reason: "project_edited", Ref: resource.Ref{Kind: service.Kind, Scope: envID, Name: "web2"}, Message: "Visible project note."},
				{Reason: "other_project", Ref: resource.Ref{Kind: service.Kind, Scope: otherEnvID, Name: "secret-svc"}, Message: "Hidden project note."},
				{Reason: "dns_move_wildcard_finish", Ref: resource.Ref{Kind: "certificate", Scope: orgID, Name: "secret-wild"}, Message: "Shared certificate secret-wild switches."},
			},
		})
		if err != nil {
			t.Fatalf("Propose crossPlan: %v", err)
		}
		gotCrossDev, err := h.change(devCtx, crossPlan.Change)
		if err != nil {
			t.Fatalf("h.change(crossPlan, dev): %v", err)
		}
		wantCrossDev := []string{"known_password", "project_edited", "server_note"}
		if got := noteReasons(gotCrossDev); !slices.Equal(got, wantCrossDev) {
			t.Fatalf("hidden>0 editor notes = %v, want %v", got, wantCrossDev)
		}

		// A reader who holds no edits (anEdit == false) sees no unanchored or hidden notes.
		outsiderCtx := place.WithCaller(ctx, place.Caller{
			UserID: "usr_outsider",
			Grants: []store.Grant{{ProjectID: "prj_unrelated", Role: store.RoleViewer}},
		})
		gotCrossOut, err := h.change(outsiderCtx, crossPlan.Change)
		if err != nil {
			t.Fatalf("h.change(crossPlan, outsider): %v", err)
		}
		if got := noteReasons(gotCrossOut); len(got) != 0 {
			t.Fatalf("hidden>0 non-editor notes = %v, want empty", got)
		}
	})
}
