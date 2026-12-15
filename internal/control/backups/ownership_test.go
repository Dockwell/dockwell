// SPDX-License-Identifier: AGPL-3.0-only

package backups

import (
	"log/slog"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestCaptureOwnershipRecordsProtectionAndExclusivity(t *testing.T) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	if _, err := revision.Setup(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(&service.Driver{}, &volume.Driver{})
	keeper := secretstest.Keeper(db, kinds)
	eng := revision.New(db, kinds, nil, keeper, slog.New(slog.DiscardHandler))
	h := &Handler{db: db, engine: eng, keeper: keeper, logger: slog.New(slog.DiscardHandler)}

	mustMarshal := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	now := time.Now().UTC()

	// Seed an open staging env, a protected production env, and a third app env.
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_seed", Summary: "seed", Actor: "test", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		pos := 0
		writeRes := func(id, kind, sc, name string, spec proto.Message) error {
			pos++
			raw := mustMarshal(spec)
			if kind == string(service.Kind) {
				var err error
				raw, err = keeper.Seal(ctx, tx.Tx, store.InRevision(id, kind, 1), raw)
				if err != nil {
					return err
				}
			}
			_, err := tx.AddRevision(ctx, store.NewRevision{
				ID: id, Kind: kind, Scope: sc, Name: name, Spec: raw, Change: "chg_seed", Position: pos, At: now,
			})
			return err
		}
		if err := writeRes("prj_1", string(scope.ProjectKind), org.ID, "shop", &resourcev1.Project{}); err != nil {
			return err
		}
		if err := writeRes("env_stg", string(scope.EnvironmentKind), "prj_1", "staging", &resourcev1.Environment{}); err != nil {
			return err
		}
		if err := writeRes("env_prod", string(scope.EnvironmentKind), "prj_1", "production", &resourcev1.Environment{}); err != nil {
			return err
		}
		if err := writeRes("env_other", string(scope.EnvironmentKind), "prj_1", "other", &resourcev1.Environment{}); err != nil {
			return err
		}
		dbSvc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:  "postgres:17",
			Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "pg-data"}, Target: "/var/lib/postgresql/data"}},
		}}}
		if err := writeRes("svc_stg_db", string(service.Kind), "env_stg", "db", dbSvc); err != nil {
			return err
		}
		if err := writeRes("svc_prod_db", string(service.Kind), "env_prod", "db", dbSvc); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Open environment, exclusively owned volume -> protected=false, exclusive=true.
	if err := db.View(ctx, func(tx *store.Tx) error {
		prot, excl := h.captureOwnership(ctx, tx, "env_stg", "pg-data", "")
		if prot == nil || *prot || excl == nil || !*excl {
			t.Fatalf("open exclusive: got prot=%v excl=%v, want false, true", ptrVal(prot), ptrVal(excl))
		}
		// 2. Protected environment ("production"), exclusively owned volume -> protected=true, exclusive=true.
		prot, excl = h.captureOwnership(ctx, tx, "env_prod", "pg-data", "")
		if prot == nil || !*prot || excl == nil || !*excl {
			t.Fatalf("protected exclusive: got prot=%v excl=%v, want true, true", ptrVal(prot), ptrVal(excl))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Add a shared database.user in staging -> exclusive becomes false.
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		_, err := tx.AddRevision(ctx, store.NewRevision{
			ID: "dbu_shared", Kind: "database.user", Scope: "env_stg", Name: "shared",
			Spec: mustMarshal(&resourcev1.DatabaseUser{Service: "db", Password: "PW", Shared: true}), Change: "chg_seed", Position: 99, At: now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(ctx, func(tx *store.Tx) error {
		prot, excl := h.captureOwnership(ctx, tx, "env_stg", "pg-data", "")
		if prot == nil || *prot || excl == nil || *excl {
			t.Fatalf("shared database.user: got prot=%v excl=%v, want false, false", ptrVal(prot), ptrVal(excl))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Add a cross-environment link pointing into production's db -> exclusive becomes false.
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		_, err := tx.AddRevision(ctx, store.NewRevision{
			ID: "lnk_cross", Kind: "link", Scope: "env_other", Name: "cross",
			Spec: mustMarshal(&resourcev1.Link{Service: "db", MeetsEnvironment: "env_prod"}), Change: "chg_seed", Position: 100, At: now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(ctx, func(tx *store.Tx) error {
		prot, excl := h.captureOwnership(ctx, tx, "env_prod", "pg-data", "")
		if prot == nil || !*prot || excl == nil || *excl {
			t.Fatalf("cross-env link: got prot=%v excl=%v, want true, false", ptrVal(prot), ptrVal(excl))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func ptrVal(p *bool) any {
	if p == nil {
		return nil
	}
	return *p
}
