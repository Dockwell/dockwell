// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestCacheReplicaUserReferencesItsStandby(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(pgreplica.Type{}, &database.UserDriver{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		ctx := t.Context()
		env := production(t, db)
		image := "redis:8.10.2@sha256:" + strings.Repeat("a", 64)
		source := app(env, image, "srv_A")
		primary := propose(t, e, "Primary", source)
		apply(t, e, primary)
		ref := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
		p := &spec.PostgresReplica{
			Engine:  spec.ReplicaEngine_REPLICA_ENGINE_REDIS,
			Service: source.Ref.Name, DatabaseId: primary.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: image, Major: 8, Port: 6379, FirstUser: "default", Retention: database.ReplicaBacklogBytes,
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
		}
		e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
			return "Streaming", nil
		}, nil)
		apply(t, e, propose(t, e, "Add standby", Edit{Ref: ref, Spec: p, Servers: []string{"srv_B"}}))

		user := &spec.DatabaseUser{
			Service: p.GetService(), Password: "CACHE_PASSWORD", Shared: true, KeyPrefix: "a:",
			CacheReadOnly: true, CacheReplicaSlot: p.GetSlot(),
		}
		linkUser := resource.Ref{Kind: database.UserKind, Scope: env, Name: "reader"}
		check := func(server string) error {
			return db.View(ctx, func(tx *store.Tx) error {
				return e.checkReferences(ctx, tx, []item{{ref: linkUser, spec: user, servers: []string{server}}})
			})
		}
		if err := check("srv_B"); err != nil {
			t.Fatalf("refused link user on the standby: %v", err)
		}
		if err := check("srv_A"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted link user on the wrong server: %v", err)
		}
		user.CacheReplicaSlot = "dw_rep_2234567890abcdef12345678"
		if err := check("srv_B"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted link user on a different replica: %v", err)
		}
	})
}

func TestCacheReplicaReadLinksAndScopedSharesCannotOverlap(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, fleet, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(pgreplica.Type{}, link.Type{}, &database.UserDriver{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		for _, srv := range fleet {
			local := srv.agent.(resource.Local)
			local.Drivers = local.Drivers.With(fakeKindDriver{Type: &database.UserDriver{}, state: map[resource.Ref]proto.Message{}})
			srv.agent = local
		}
		ctx, env := t.Context(), production(t, db)
		image := "redis:8.10.2@sha256:" + strings.Repeat("a", 64)
		source := app(env, image, "srv_A")
		primary := propose(t, e, "Primary", source)
		apply(t, e, primary)
		replica := &spec.PostgresReplica{
			Engine: spec.ReplicaEngine_REPLICA_ENGINE_REDIS, Service: source.Ref.Name, DatabaseId: primary.Resources[0].ID,
			PrimaryServer: "srv_A", Server: "srv_B", Image: image, Major: 8, Port: 6379, FirstUser: "default",
			Retention: database.ReplicaBacklogBytes, PrimaryContainer: "primary", PrimaryAddress: "10.112.0.2",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
		}
		e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
			return "Streaming", nil
		}, nil)
		apply(t, e, propose(t, e, "Add standby",
			Edit{Ref: resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}, Spec: replica, Servers: []string{"srv_B"}},
			secretEdit(env, "READ_PASSWORD", "fixture-reader"),
			secretEdit(env, "OTHER_PASSWORD", "fixture-other"),
			secretEdit(env, "SHARE_PASSWORD", "fixture-share")))

		readLink := func(name, password string) []Edit {
			return []Edit{
				{Ref: resource.Ref{Kind: database.UserKind, Scope: env, Name: name}, Servers: []string{"srv_B"}, Spec: &spec.DatabaseUser{
					Service: source.Ref.Name, Password: password, Shared: true, CacheReadOnly: true, CacheReplicaSlot: replica.GetSlot(),
				}},
				{Ref: resource.Ref{Kind: linkKind, Scope: env, Name: name}, Spec: &spec.Link{
					Label: "Read cache", Service: source.Ref.Name, Engine: spec.LinkEngine_LINK_ENGINE_REDIS, Version: "8",
					User: name, ReplicaServer: "srv_B", Accepts: []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_REDIS}},
					Sets: []*spec.LinkSet{{Name: password, Part: spec.LinkPart_LINK_PART_PASSWORD}},
				}},
			}
		}
		reader := readLink("reader", "READ_PASSWORD")
		other := readLink("other", "OTHER_PASSWORD")
		share := Edit{Ref: resource.Ref{Kind: database.UserKind, Scope: env, Name: "shop"}, Servers: []string{"srv_A"}, Spec: &spec.DatabaseUser{
			Service: source.Ref.Name, Password: "SHARE_PASSWORD", Shared: true, KeyPrefix: "shop:", KeepsApart: true,
		}}
		staleShare := propose(t, e, "Share cache with a prefix", share)
		staleLink := propose(t, e, "Open another unscoped read link", other...)
		apply(t, e, propose(t, e, "Open unscoped read link", reader...))
		const removeReader = "Disconnect its app and remove that user in an earlier change"
		refuseProposal(t, e, "Share beside an unscoped read link", ErrInvalid, removeReader, share)
		if err := e.Apply(ctx, staleShare.Change); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), removeReader) {
			t.Fatalf("a stale scoped share could apply beside the reader: %v", err)
		}
		prefixed := share
		prefixed.Spec = proto.CloneOf(share.Spec.(*spec.DatabaseUser))
		prefixed.Spec.(*spec.DatabaseUser).KeepsApart = false
		refuseProposal(t, e, "Add a prefix without promising isolation", ErrInvalid, removeReader, prefixed)
		remove := []Edit{{Ref: reader[1].Ref}, {Ref: reader[0].Ref}}
		refuseProposal(t, e, "Delete the reader and share in the same change", ErrInvalid, removeReader, append(remove, share)...)

		// Desired state drops the user before the agent has revoked its credential.
		func() {
			started, release := make(chan struct{}), make(chan struct{})
			defer func() {
				close(release)
				e.Wait()
			}()
			fleet["srv_B"].agent = hooked{Agent: fleet["srv_B"].agent, before: func(step resource.Step) {
				if step.Ref == reader[0].Ref {
					close(started)
					<-release
				}
			}}
			plan := propose(t, e, "Disconnect and remove the read-only user", remove...)
			if err := e.Start(ctx, plan.Change, By{}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the standby user deletion did not start")
			}
			refuseProposal(t, e, "Share while the old ACL still exists", ErrInvalid, removeReader, share)
		}()

		apply(t, e, propose(t, e, "Share after removing the reader", share))
		refuseProposal(t, e, "Open an unscoped link after scoped sharing", ErrInvalid, "has scoped users", other...)
		if err := e.Apply(ctx, staleLink.Change); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "has scoped users") {
			t.Fatalf("a stale unscoped reader could apply beside the scoped share: %v", err)
		}
	})
}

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
