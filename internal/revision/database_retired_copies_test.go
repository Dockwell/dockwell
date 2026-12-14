// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestStatelessLossKeepsTheRetiredDatabaseCopy(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		f := promotedCopyFixture(t, backend)
		e, fleet, db, old := f.engine, f.fleet, f.db, f.old
		env, databaseID := old.Scope, f.replica.GetDatabaseId()
		fleet["srv_A"].online.Store(true)
		apply(t, e, propose(t, e, "Make the app pool", labelled("srv_A", map[string]string{"pool": "web"}),
			labelled("srv_B", map[string]string{"pool": "web"}), labelled("srv_C", map[string]string{"pool": "web"})))
		web := scaled(env, 1, "pool:web")
		apply(t, e, propose(t, e, "Run the stateless app", web))
		enable := true
		policy, err := e.PlanLossPolicy(ctx, "", "web", &enable, 120, restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, policy)
		fleet["srv_A"].online.Store(false)

		now := time.Now()
		useLossClock(e, fleet, map[string]time.Time{"srv_A": now.Add(-3 * time.Minute)}, now)
		if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		for _, check := range []struct {
			ref    resource.Ref
			server string
		}{{web.Ref, "srv_B"}, {f.primary, "srv_B"}, {old, "srv_A"}} {
			if got := placedOn(t, db, check.ref); !slices.Equal(got, []string{check.server}) {
				t.Fatalf("%s placement = %v, want %s", check.ref.Name, got, check.server)
			}
		}

		for _, apps := range []string{AppsLeave, AppsStop, AppsMove} {
			removal := removeServer(t, e, RemoveServer{Server: "srv_A", Apps: apps, MoveTo: "srv_C"})
			if !hasNote(removal, "database_retired_copy_kept", old.Name) || slices.ContainsFunc(removal.Steps(), func(step resource.Step) bool { return step.Ref == old }) {
				t.Fatalf("server removal %s did not preserve the old copy: %+v", apps, removal)
			}
			if apps == AppsMove {
				apply(t, e, removal)
			}
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			row, err := tx.GetResourceByID(ctx, "vol_old")
			if err != nil {
				return err
			}
			retired, err := tx.DatabaseRetiredCopy(ctx, row.ID)
			if err != nil {
				return err
			}
			if row.Spec == nil || retired.DatabaseID != databaseID || retired.ServerID != "srv_A" || retired.Slot != f.replica.GetSlot() {
				t.Fatalf("removed server lost its stopped-copy record: %+v, %+v", row, retired)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := placedOn(t, db, old); len(got) != 0 {
			t.Fatalf("old data was placed on a new server: %v", got)
		}
	})
}

type promotedCopy struct {
	engine                   *Engine
	fleet                    fleet
	db                       *store.DB
	old, primary, replicaRef resource.Ref
	replica                  *spec.PostgresReplica
}

func promotedCopyFixture(t *testing.T, backend store.Backend) promotedCopy {
	t.Helper()
	ctx := t.Context()
	e, fleet, db := setupFleet(t, backend, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
	e.kinds = e.kinds.With(pgreplica.Type{}, &volume.Driver{})
	e.sealer = secretstest.Keeper(db, e.kinds)
	env := production(t, db)
	old := resource.Ref{Kind: volume.Kind, Scope: env, Name: "database-data"}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		const change = "chg_old_volume"
		now := time.Now()
		if err := tx.CreateChange(ctx, store.Change{ID: change, State: store.ChangeApplied, CreatedAt: now, Plan: []byte(`{}`)}); err != nil {
			return err
		}
		raw, err := proto.Marshal(&spec.Volume{Driver: "local"})
		if err != nil {
			return err
		}
		sealed, err := e.sealer.Seal(ctx, tx.Tx, store.InRevision("vol_old", string(old.Kind), 1), raw)
		if err != nil {
			return err
		}
		_, err = tx.AddRevision(ctx, store.NewRevision{Kind: string(old.Kind), Scope: env, Name: old.Name, ID: "vol_old", Number: 1, Change: change, Spec: sealed, At: now})
		if err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, "vol_old", 1, []string{"srv_A"}, now)
	}); err != nil {
		t.Fatal(err)
	}
	primary := named("database", env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
	p := propose(t, e, "Run PostgreSQL", primary)
	apply(t, e, p)
	databaseID := p.Resources[0].ID
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
	replica := &spec.PostgresReplica{
		Service: primary.Ref.Name, DatabaseId: databaseID, PrimaryServer: "srv_A", Server: "srv_B",
		Image: primary.Spec.(*spec.Service).GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
		PrimaryContainer: "old-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: volume.TargetOf(old).Name,
		PrimaryVolumeCreated: "2026-12-01T00:00:00Z",
		Slot:                 "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
	}
	e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
		return "The standby is ready", nil
	}, nil)
	apply(t, e, propose(t, e, "Add standby", Edit{Ref: ref, Spec: replica, Servers: []string{"srv_B"}}))
	fleet["srv_A"].online.Store(false)
	replica.PrimaryAway, replica.Promoted = true, true
	primary.Servers = []string{"srv_B"}
	apply(t, e, propose(t, e, "Promote standby", Edit{Ref: ref, Spec: replica, Servers: []string{"srv_B"}}, primary))
	return promotedCopy{engine: e, fleet: fleet, db: db, old: old, primary: primary.Ref, replicaRef: ref, replica: replica}
}

func TestBackfillKeepsTheOldPrimaryAfterItsPromotedRowIsDeleted(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := promotedCopyFixture(t, backend)
		e, db := f.engine, f.db
		ctx := t.Context()
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.ForgetDatabaseRetiredCopy(ctx, "vol_old")
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.BackfillDatabaseRetiredCopies(ctx); err != nil {
			t.Fatal(err)
		}
		check := func() {
			t.Helper()
			if err := db.View(ctx, func(tx *store.Tx) error {
				got, err := tx.DatabaseRetiredCopy(ctx, "vol_old")
				if err == nil && (got.Slot != f.replica.GetSlot() || got.ServerID != "srv_A" || got.Image != f.replica.GetImage()) {
					t.Fatalf("backfilled copy = %+v", got)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		check()
		apply(t, e, propose(t, e, "Delete the old promotion record", Edit{Ref: f.replicaRef}))
		check()
	})
}

func TestMovingTheOldPrimaryVolumeRequiresFencingAndWarnsOfDataLoss(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := promotedCopyFixture(t, backend)
		ctx := t.Context()
		for _, server := range []string{"srv_A", "srv_C"} {
			runtime := &volume.Docker{Client: dockertest.New(t).Client(), Kept: &volume.Kept{}}
			f.fleet[server].agent = resource.Local{Drivers: resource.NewRegistry(&volume.Driver{Runtime: runtime})}
			f.fleet[server].online.Store(true)
			if server == "srv_A" {
				if err := runtime.Create(ctx, volume.TargetOf(f.old), &spec.Volume{Driver: "local"}, false); err != nil {
					t.Fatal(err)
				}
			}
		}
		asked := Proposal{Summary: "Move the old primary volume", Edits: []Edit{
			{Ref: f.old, Spec: &spec.Volume{Driver: "local"}, Servers: []string{"srv_C"}},
		}}
		_, err := f.engine.Propose(ctx, asked)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "before moving database-data") ||
			!strings.Contains(err.Error(), "remove the server from the fleet") {
			t.Fatalf("moving the unfenced copy = %v", err)
		}
		if err := f.db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutSetting(ctx, store.DatabaseReplicaFenceKey(f.replica.GetDatabaseId(), f.replica.GetSlot()), []byte("fenced"))
		}); err != nil {
			t.Fatal(err)
		}
		plan := propose(t, f.engine, asked.Summary, asked.Edits...)
		if !plan.Destructive() || !hasNote(plan, retiredCopyDelete, "writes missing from the new primary") {
			t.Fatalf("moving the fenced copy = %+v", plan.Notes)
		}
		apply(t, f.engine, plan)
		if got := placedOn(t, f.db, f.old); !slices.Equal(got, []string{"srv_C"}) {
			t.Fatalf("volume placement after moving = %v", got)
		}
	})
}

type retiredCopyExportAgent struct{ resource.Agent }

func (retiredCopyExportAgent) RetiredDatabaseExport() bool { return true }

func TestOldPrimaryCloudDeleteOffersExportOnlyFromItsConnectedServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := promotedCopyFixture(t, backend)
		ctx := t.Context()
		server := f.fleet["srv_A"]
		server.agent = retiredCopyExportAgent{server.agent}
		asset := store.CloudAsset{ResourceID: "csv_old", Kind: string(cloud.ServerKind), ServerID: "srv_A", Name: "db-1"}
		if err := f.db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutCloudAsset(ctx, asset); err != nil {
				return err
			}
			return tx.PutSetting(ctx, store.DatabaseReplicaFenceKey(f.replica.GetDatabaseId(), f.replica.GetSlot()), []byte("fenced"))
		}); err != nil {
			t.Fatal(err)
		}
		items := []item{{id: asset.ResourceID, ref: resource.Ref{Kind: cloud.ServerKind, Name: asset.Name}}}
		for _, connected := range []bool{false, true} {
			server.online.Store(connected)
			if err := f.db.View(ctx, func(tx *store.Tx) error {
				notes, err := f.engine.retiredCopyDeleteNotes(ctx, tx, items, &Removal{Server: asset.ServerID})
				if err != nil {
					return err
				}
				if len(notes) != 1 || strings.Contains(notes[0].Message, "Export it off the server") != connected ||
					(len(notes[0].Names) == 3) != connected {
					t.Fatalf("connected = %t, notes = %+v", connected, notes)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
