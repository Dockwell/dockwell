// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestPostgresReplicaPlanSealsItsPasswordAndRemovesItsVolume(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, fleet, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(pgreplica.Type{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		ctx := t.Context()
		env := production(t, db)
		source := app(env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
		primary := propose(t, e, "Primary", source)
		apply(t, e, primary)
		ref := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
		p := &spec.PostgresReplica{
			Service: source.Ref.Name, DatabaseId: primary.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: source.Spec.(*spec.Service).GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
		}
		var added, removed int
		e.ManagePostgresReplicas(func(_ context.Context, scope string, old, next *spec.PostgresReplica) (string, error) {
			if scope != env {
				t.Fatalf("scope = %s, want %s", scope, env)
			}
			switch {
			case old == nil && next != nil:
				added++
				return "Streaming", nil
			case old != nil && next == nil:
				removed++
				return "Removed", nil
			default:
				t.Fatalf("unexpected replica transition: %v to %v", old != nil, next != nil)
				return "", nil
			}
		}, nil)
		add := propose(t, e, "Add standby", Edit{Ref: ref, Spec: p, Servers: []string{"srv_B"}})
		if add.Destructive() || len(add.Steps()) != 1 || add.Steps()[0].Action != resource.ActionCreate {
			t.Fatalf("add plan = %+v", add)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			c, err := tx.GetChange(ctx, add.Change)
			if err != nil {
				return err
			}
			if len(c.Items) != 1 || !secrets.Sealed(c.Items[0].Spec) ||
				bytes.Contains(c.Items[0].Spec, []byte(p.GetPassword())) || bytes.Contains(c.Plan, []byte(p.GetPassword())) {
				t.Fatal("the replication password isn't sealed")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		apply(t, e, add)
		if added != 1 {
			t.Fatalf("apply ran %d add operations", added)
		}
		if _, err := e.Propose(ctx, Proposal{Edits: []Edit{{Ref: source.Ref}}}); err == nil {
			t.Fatal("removing a primary with a standby was allowed")
		}
		fleet["srv_B"].online.Store(false)
		del := propose(t, e, "Remove standby", Edit{Ref: ref})
		if !del.Destructive() || len(del.Steps()) != 1 || del.Steps()[0].Action != resource.ActionDelete || del.Servers[0].Server != "srv_A" {
			t.Fatalf("remove plan = %+v", del)
		}
		apply(t, e, del)
		if removed != 1 {
			t.Fatalf("apply ran %d remove operations", removed)
		}
		fleet["srv_B"].online.Store(true)
		p.Slot = "dw_rep_2234567890abcdef12345678"
		apply(t, e, propose(t, e, "Add replacement standby", Edit{Ref: ref, Spec: p, Servers: []string{"srv_B"}}))
		fleet["srv_A"].online.Store(false)
		fleet["srv_B"].online.Store(false)
		revoke, err := e.RemoveServer(ctx, RemoveServer{Server: "srv_B", Compromised: true}, By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if len(revoke.Steps()) != 1 || revoke.Steps()[0].Ref != ref {
			t.Fatalf("revoking the standby lost its slot cleanup step: %+v", revoke.Steps())
		}
		apply(t, e, revoke)
		if removed != 2 {
			t.Fatalf("revoking a standby skipped slot cleanup, saw %d removals", removed)
		}
	})
}

func TestPostgresReplicaPromotionCanRetireAnOfflinePlacement(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(pgreplica.Type{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		env := production(t, db)
		source := app(env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
		primary := propose(t, e, "Primary", source)
		apply(t, e, primary)
		serviceID := primary.Resources[0].ID
		ref := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
		p := &spec.PostgresReplica{
			Service: source.Ref.Name, DatabaseId: serviceID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: source.Spec.(*spec.Service).GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-data",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
		}
		promoted := false
		e.ManagePostgresReplicas(func(_ context.Context, _ string, was, next *spec.PostgresReplica) (string, error) {
			if was != nil && next.GetPromoted() {
				if f["srv_B"].docker.Runs > 0 {
					t.Fatal("the new primary ran before the promotion step")
				}
				promoted = true
			}
			return "Streaming", nil
		}, nil)
		add := propose(t, e, "Add standby", Edit{Ref: ref, Spec: p, Servers: []string{"srv_B"}})
		apply(t, e, add)
		f["srv_A"].online.Store(false)
		p.PrimaryAway, p.Promoted = true, true
		source.Servers = []string{"srv_B"}
		promotion := propose(t, e, "Promote standby", Edit{Ref: ref, Spec: p, Servers: []string{"srv_B"}}, source)
		if !promotion.HasPostgresPromotion() || len(promotion.Servers) != 1 || promotion.Servers[0].Server != "srv_B" {
			t.Fatalf("offline promotion plan = %+v", promotion)
		}
		apply(t, e, promotion)
		if !promoted {
			t.Fatal("the standby was never promoted")
		}
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			row, err := tx.GetResourceByID(t.Context(), serviceID)
			if err != nil {
				return err
			}
			on, err := tx.Placement(t.Context(), row.ID, row.Revision)
			if err == nil && !slices.Equal(on, []string{"srv_B"}) {
				t.Fatalf("primary placement = %v", on)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Undo(t.Context(), promotion.Change, By{}); err == nil {
			t.Fatal("ordinary undo could unfence the old primary")
		}
	})
}

func TestPostgresReplicaAbortedDrainRestoresThePrimaryPlacement(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(pgreplica.Type{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		ctx := t.Context()
		env := production(t, db)
		primary := app(env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
		first := propose(t, e, "Primary", primary)
		apply(t, e, first)
		p := &spec.PostgresReplica{
			Service: primary.Ref.Name, DatabaseId: first.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: primary.Spec.(*spec.Service).GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "original",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32), WalLimitMib: 128,
		}
		ref := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
		e.ManagePostgresReplicas(func(_ context.Context, _ string, _, next *spec.PostgresReplica) (string, error) {
			if next.GetPromoted() {
				return "", resource.ErrPostgresDrainAborted
			}
			return "Standby configured", nil
		}, nil)
		apply(t, e, propose(t, e, "Add standby", Edit{Ref: ref, Spec: p, Servers: []string{"srv_B"}}))
		p.Promoted = true
		primary.Servers = []string{"srv_B"}
		promotion := propose(t, e, "Promote standby", Edit{Ref: ref, Spec: p, Servers: []string{"srv_B"}}, primary)
		err := e.Apply(ctx, promotion.Change)
		var failed *FailedError
		if !errors.As(err, &failed) || failed.Rollback == "" || failed.RollbackErr != nil {
			t.Fatalf("a pre-fence abort should restore the old desired state: %v", err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			dbRow, err := tx.GetResourceByID(ctx, p.GetDatabaseId())
			if err != nil {
				return err
			}
			where, err := tx.Placement(ctx, dbRow.ID, dbRow.Revision)
			if err != nil {
				return err
			}
			if !slices.Equal(where, []string{"srv_A"}) {
				t.Errorf("database placement after aborted drain = %v, want the old primary", where)
			}
			row, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
			if err != nil {
				return err
			}
			current, err := e.decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err == nil && current.(*spec.PostgresReplica).GetPromoted() {
				t.Error("a pre-fence abort recorded the standby as promoted")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
