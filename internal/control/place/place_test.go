// SPDX-License-Identifier: AGPL-3.0-only

package place_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/resource/gitdeploykey"
	"github.com/dockwell/dockwell/internal/resource/githubapp"
	"github.com/dockwell/dockwell/internal/resource/gitlabconnection"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/registrylogin"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/signinprovider"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
	"github.com/dockwell/dockwell/internal/task"
)

// Every kind of resource the control plane runs can be placed by its ID, so a
// list of a project's objects of that kind isn't emptied for a project role,
// and a call naming one isn't refused as unknown. The kinds are those of
// controlKinds in internal/cli/run_control.go, with projects and environments.
func TestEveryKindOfResourceCanBePlaced(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	kinds := []resource.Type{
		&container.Driver{}, &firewall.Driver{}, &service.Driver{}, &volume.Driver{}, &network.Driver{}, &route.Driver{},
		variable.Type{},
		variable.SecretType{},
		backuppolicy.Type{},
		backuppolicy.Destination{},
		registrylogin.Type{},
		connection.Type{},
		signinprovider.Type{},
		githubapp.Type{},
		gitlabconnection.Type{},
		gitdeploykey.Type{},
		scope.ProjectType{},
		scope.EnvironmentType{},
		&task.Driver{},
		&database.UserDriver{},
		&database.LogicalDriver{},
		alert.Rule{},
		alert.Channel{},
		alert.Check{},
	}
	err := db.View(t.Context(), func(tx *store.Tx) error {
		for _, k := range kinds {
			prefix := id.Resource
			if p, ok := k.(resource.IDPrefixer); ok {
				prefix = p.IDPrefix()
			}
			// One that isn't there is not found, which a known kind can be.
			if _, err := place.Of(t.Context(), tx, prefix+"_01JD6Z3R8M9QF2K7T4XW5BNCAA"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("a %s's ID, %s_…: %v, want not found, as a kind the resolver knows", k.Kind(), prefix, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGitLabHookCleanupMovesToInstallAfterTheAppIsRemoved(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, backend)
		project, app, hook := id.New(id.Project), id.New(id.Service), id.New(id.GitHook)
		change, now := id.New(id.Change), time.Now()
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: change, State: store.ChangeApplied, CreatedAt: now, Plan: []byte(`{}`)}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: app, Scope: project, Name: "web", Kind: "service", Spec: []byte{1}, Change: change, At: now,
			}); err != nil {
				return err
			}
			return tx.AddGitHookRegistration(ctx, store.GitHookRegistration{HookID: hook, ServiceID: app})
		}); err != nil {
			t.Fatal(err)
		}
		check := func(want place.Place) {
			t.Helper()
			if err := db.View(ctx, func(tx *store.Tx) error {
				got, err := place.Of(ctx, tx, hook)
				if !slices.Equal(got, []place.Place{want}) {
					t.Errorf("webhook place = %v, want %v", got, want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		check(place.Place{Project: project})
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			_, err := tx.AddRevision(ctx, store.NewRevision{ID: app, Scope: project, Name: "web", Kind: "service", Change: change, At: now})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		check(place.Install)
	})
}
