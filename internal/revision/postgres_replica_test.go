// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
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
		var aclRefreshes atomic.Int32
		e.CacheReplicaACLWith(func(_ context.Context, scope, service string) error {
			if scope != env || service != source.Ref.Name {
				return errors.New("a cache user step refreshed the wrong database")
			}
			aclRefreshes.Add(1)
			return nil
		})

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
		if got := aclRefreshes.Load(); got != 1 {
			t.Fatalf("applying the cache user did not refresh the standby ACL: %d refreshes", got)
		}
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
		if got := aclRefreshes.Load(); got != 2 {
			t.Fatalf("deleting the cache user did not refresh the standby ACL: %d refreshes", got)
		}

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
		if undo, err := e.Undo(ctx, del.Change, By{Actor: "usr_test"}); undo != nil || !errors.Is(err, ErrCantUndo) || !strings.Contains(err.Error(), "Add the replica again") {
			t.Fatalf("undo of applied replica removal = %v, %v; want a refusal before apply", undo, err)
		}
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

func TestPostgresPromotionResumesRepointWhileTheOldPrimaryIsAway(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, fleet, db := setup(t, backend, "srv_A", "srv_B")
		ctx := t.Context()
		kinds := e.kinds.With(pgreplica.Type{})
		e.kinds, e.sealer = kinds, secretstest.Keeper(db, kinds)
		env := production(t, db)
		dbEdit := app(env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
		dbEdit.Ref.Name = "db"
		initial := propose(t, e, "Primary", dbEdit)
		apply(t, e, initial)
		reader := app(env, "nginx:1.27", "srv_A", "srv_B")
		reader.Spec.(*spec.Service).GetApp().Env = map[string]string{"DB_HOST": "192.0.2.1"}
		apply(t, e, propose(t, e, "App uses the old primary", reader))
		standby := &spec.PostgresReplica{
			Service: dbEdit.Ref.Name, DatabaseId: initial.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: dbEdit.Spec.(*spec.Service).GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-data",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
		}
		ref := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
		promotions := 0
		e.ManagePostgresReplicas(func(_ context.Context, _ string, _, next *spec.PostgresReplica) (string, error) {
			if next.GetPromoted() {
				promotions++
			}
			return "Replica configured", nil
		}, nil)
		apply(t, e, propose(t, e, "Add standby", Edit{Ref: ref, Spec: standby, Servers: []string{"srv_B"}}))
		fleet["srv_A"].online.Store(false)
		e.PostgresFenceWith(func(context.Context, *spec.PostgresReplica) bool { return false })
		standby.PrimaryAway, standby.Promoted = true, true
		dbEdit.Servers = []string{"srv_B"}
		reader.Spec.(*spec.Service).GetApp().Env["DB_HOST"] = "192.0.2.2"
		plan := propose(t, e, "Promote and repoint", Edit{Ref: ref, Spec: standby, Servers: []string{"srv_B"}}, dbEdit, reader)

		plain := fleet["srv_B"].agent
		repointing := make(chan struct{})
		fleet["srv_B"].agent = hooked{Agent: plain, apply: func(ctx context.Context, step resource.Step, _ proto.Message) error {
			if step.Ref == reader.Ref {
				close(repointing)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}}
		if err := e.Start(ctx, plan.Change, By{Actor: "user:usr_mira", Via: ViaPanel}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-repointing:
		case <-time.After(5 * time.Second):
			t.Fatal("promotion did not reach the application repoint")
		}
		grace, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()
		if err := e.Stop(grace); err != nil {
			t.Fatal(err)
		}
		if c := stored(t, db, plan.Change); c.State != store.ChangeApplying || promotions != 1 {
			t.Fatalf("interrupted promotion has state %s, promoted %d times", c.State, promotions)
		}

		fleet["srv_B"].agent = plain
		restarted := New(db, kinds, fleet, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler))
		restarted.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
			return "", errors.New("promotion already finished")
		}, nil)
		fenced := false
		restarted.PostgresFenceWith(func(context.Context, *spec.PostgresReplica) bool { return fenced })
		if err := restarted.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		restarted.Wait()
		checkRepoint := func(server string) {
			t.Helper()
			if got := deployments(t, db, reader.Ref); !slices.Contains(got, server+"@2=live") {
				t.Fatalf("app on %s still points at the old primary: %v", server, got)
			}
		}
		checkRepoint("srv_B")
		if c := stored(t, db, plan.Change); c.State != store.ChangeApplying {
			t.Fatalf("the app on the old server should wait for its fence, change is %s: %s", c.State, c.Error)
		}
		fenced = true
		fleet["srv_A"].online.Store(true)
		if err := restarted.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		restarted.Wait()
		checkRepoint("srv_A")
		if c := stored(t, db, plan.Change); c.State != store.ChangeApplied {
			t.Fatalf("resumed promotion is %s: %s", c.State, c.Error)
		}
	})
}

func TestSQLPromotionRetriesPendingRelayDrain(t *testing.T) {
	e, fleet, db := setup(t, store.SQLite, "srv_A", "srv_B")
	ctx := t.Context()
	e.kinds = e.kinds.With(pgreplica.Type{})
	e.sealer = secretstest.Keeper(db, e.kinds)
	env := production(t, db)
	primary := app(env, "mysql:8.4.11@sha256:"+strings.Repeat("a", 64), "srv_A")
	primary.Ref.Name = "db"
	initial := propose(t, e, "Primary", primary)
	apply(t, e, initial)
	standby := &spec.PostgresReplica{
		Service: "db", DatabaseId: initial.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
		Image: primary.Spec.(*spec.Service).GetApp().GetImage(), Major: 8, Port: 3306, FirstUser: "root",
		Engine: spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, SourceServerId: 17,
		PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-data",
		Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
		Retention: database.ReplicaBinlogSeconds, BinlogSizeLimit: database.ReplicaBinlogBytes,
	}
	var attempts atomic.Int32
	var ready atomic.Bool
	e.ManagePostgresReplicas(func(_ context.Context, _ string, _, next *spec.PostgresReplica) (string, error) {
		if next.GetPromoted() {
			attempts.Add(1)
			if !ready.Load() {
				return "", resource.ErrReplicaRelayDrainPending
			}
		}
		return "Replica configured", nil
	}, nil)
	edit := Edit{Ref: resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}, Spec: standby, Servers: []string{"srv_B"}}
	apply(t, e, propose(t, e, "Add standby", edit))
	fleet["srv_A"].online.Store(false)
	primary.Servers = []string{"srv_B"}
	standby.Promoted, standby.PrimaryAway = true, true
	plan := propose(t, e, "Promote after an outage", edit, primary)
	if err := e.Start(ctx, plan.Change, By{Actor: "user:usr_mira", Via: ViaPanel}); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	if c := stored(t, db, plan.Change); c.State != store.ChangeApplying || attempts.Load() == 0 {
		t.Fatalf("relay timeout left change %s after %d attempts: %s", c.State, attempts.Load(), c.Error)
	}
	ready.Store(true)
	for until := time.Now().Add(8 * time.Second); time.Now().Before(until); time.Sleep(25 * time.Millisecond) {
		if c := stored(t, db, plan.Change); c.State == store.ChangeApplied && attempts.Load() >= 2 {
			return
		}
	}
	t.Fatalf("promotion did not finish automatically after the relay applied, attempts: %d", attempts.Load())
}

func TestRelayRetryStopsWhenRepointingAppsWaits(t *testing.T) {
	e, _, db := setup(t, store.SQLite, "srv_A", "srv_B")
	ctx := t.Context()
	progress, err := json.Marshal(Progress{Steps: []StepProgress{
		{Ref: resource.Ref{Kind: pgreplica.Kind}, State: StepDone, Message: "Promoted standby"},
		{Ref: resource.Ref{Kind: "service"}, State: StepWaiting, Message: "Waiting for the app server"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const change = "chg_relay_done"
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateChange(ctx, store.Change{
			ID: change, Summary: "Promote standby", State: store.ChangeApplying, Plan: []byte("{}"), CreatedAt: time.Now(),
		}); err != nil {
			return err
		}
		return tx.SetChangeProgress(ctx, change, progress)
	}); err != nil {
		t.Fatal(err)
	}
	if e.retryReplicaDrain(ctx, change) {
		t.Fatal("relay retry survived after the promotion step finished")
	}
}

func TestPostgresPromotionResumesARecordedFailureWithoutRepointing(t *testing.T) {
	for _, tc := range []struct {
		name         string
		outcome      StepState
		drainAborted bool
	}{
		{name: "failed after fencing", outcome: StepFailed},
		{name: "skipped", outcome: StepSkipped},
		{name: "drain aborted", outcome: StepFailed, drainAborted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, backend store.Backend) {
				e, agents, db := setup(t, backend, "srv_A", "srv_B")
				ctx := t.Context()
				kinds := e.kinds.With(pgreplica.Type{})
				e.kinds, e.sealer = kinds, secretstest.Keeper(db, kinds)
				env := production(t, db)
				dbEdit := app(env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
				dbEdit.Ref.Name = "db"
				first := propose(t, e, "Primary", dbEdit)
				apply(t, e, first)
				reader := app(env, "nginx:1.27", "srv_B")
				reader.Spec.(*spec.Service).GetApp().Env = map[string]string{"DB_HOST": "192.0.2.1"}
				apply(t, e, propose(t, e, "Link app to the old primary", reader))
				standby := &spec.PostgresReplica{
					Service: dbEdit.Ref.Name, DatabaseId: first.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
					Image: dbEdit.Spec.(*spec.Service).GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
					PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-data",
					Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
				}
				ref := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
				e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
					return "Replica configured", nil
				}, nil)
				apply(t, e, propose(t, e, "Add standby", Edit{Ref: ref, Spec: standby, Servers: []string{"srv_B"}}))
				standby.Promoted = true
				dbEdit.Servers = []string{"srv_B"}
				reader.Spec.(*spec.Service).GetApp().Env["DB_HOST"] = "192.0.2.2"
				p := propose(t, e, "Promote standby and repoint apps", Edit{Ref: ref, Spec: standby, Servers: []string{"srv_B"}}, dbEdit, reader)

				// Stop at the persistence boundary in run.stop: the step's
				// outcome is on disk, but the change's failure is not.
				committed, err := e.commit(ctx, p.Change, By{Actor: "user:usr_mira", Via: ViaPanel})
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(e.progress(p.Change).Steps, func(s StepProgress) bool { return s.Ref == ref })
				j := slices.IndexFunc(committed.items, func(it item) bool { return it.ref == ref })
				if i < 0 || j < 0 {
					t.Fatal("the committed change omitted promotion")
				}
				message := "the standby did not become writable"
				if tc.outcome == StepFailed {
					cause := errors.New(message)
					if tc.drainAborted {
						cause = errors.Join(cause, resource.ErrPostgresDrainAborted)
						message = cause.Error()
					}
					progress, _ := e.failed(p.Change, i, cause)
					if !e.deployed(ctx, p.Change, &committed.items[j], "srv_B", cause, progress) {
						t.Fatal("could not record the failed promotion step")
					}
				} else {
					message = "Promotion was skipped"
					e.step(p.Change, i, tc.outcome, message)
					if !e.recordProgress(ctx, p.Change) {
						t.Fatal("could not record the skipped promotion step")
					}
				}
				if err := e.Stop(ctx); err != nil {
					t.Fatal(err)
				}
				if c := stored(t, db, p.Change); c.State != store.ChangeApplying {
					t.Fatalf("expected interrupted change, got %s", c.State)
				}

				restarted := New(db, kinds, agents, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler))
				promoteAttempts := 0
				restarted.ManagePostgresReplicas(func(_ context.Context, _ string, _, next *spec.PostgresReplica) (string, error) {
					if next.GetPromoted() {
						promoteAttempts++
						return "", errors.New("the failed promotion ran again")
					}
					return "Standby stays configured", nil
				}, nil)
				var failed *FailedError
				if err := restarted.Resume(ctx); !errors.As(err, &failed) {
					t.Fatalf("resume = %v, want the recorded failure", err)
				}
				if c := stored(t, db, p.Change); c.State != store.ChangeFailed || c.Error != message || promoteAttempts != 0 {
					t.Fatalf("interrupted change became %s (%q), with %d new promotion attempts", c.State, c.Error, promoteAttempts)
				}
				if tc.drainAborted {
					if failed.Rollback == "" || failed.RollbackErr != nil || !errors.Is(failed, resource.ErrPostgresDrainAborted) {
						t.Fatalf("resume lost the safe drain-abort rollback: %+v", failed)
					}
					if err := db.View(ctx, func(tx *store.Tx) error {
						primary, err := tx.GetResourceByID(ctx, standby.GetDatabaseId())
						if err != nil {
							return err
						}
						where, err := tx.Placement(ctx, primary.ID, primary.Revision)
						if err != nil {
							return err
						}
						if !slices.Equal(where, []string{"srv_A"}) {
							t.Errorf("primary placement after rollback = %v", where)
						}
						row, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
						if err != nil {
							return err
						}
						current, err := restarted.decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
						if err == nil && current.(*spec.PostgresReplica).GetPromoted() {
							t.Error("rollback still describes the writable primary as retired")
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return
				}
				if got := deployments(t, db, reader.Ref); !slices.Contains(got, "srv_B@1=live") || slices.Contains(got, "srv_B@2=live") {
					t.Fatalf("the app was repointed without promotion: %v", got)
				}
				if got := deployments(t, db, dbEdit.Ref); !slices.Contains(got, "srv_A@1=live") || slices.Contains(got, "srv_B@2=live") {
					t.Fatalf("resume changed the known primary deployment: %v", got)
				}
			})
		})
	}
}

func TestResumeKeepsOnlyTheRecordedSuccessfulPromotion(t *testing.T) {
	standby := &spec.PostgresReplica{Server: "srv_B"}
	promoted := proto.CloneOf(standby)
	promoted.Promoted = true
	for _, state := range []StepState{StepDone, StepFailed, StepSkipped} {
		it := item{id: "dbr_standby", current: standby, spec: promoted}
		before := Progress{Steps: []StepProgress{{Server: "srv_B", ResourceID: it.id, State: state}}}
		keepCompletedPromotion(&it, before, "srv_B")
		if got := it.current.(*spec.PostgresReplica).GetPromoted(); got != (state == StepDone) {
			t.Errorf("promotion step %s was treated as promoted=%t", state, got)
		}
	}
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

// A primary with a replica doesn't move to another environment: the replica
// follows its address, which the move changes, so the move says what to do
// first, before its plan (the third check's C3).
func TestAPrimaryWithAReplicaDoesntMove(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, _, db := setup(t, backend, "srv_A", "srv_B")
		kinds := e.kinds.With(pgreplica.Type{})
		e.kinds, e.sealer = kinds, secretstest.Keeper(db, kinds)
		env := production(t, db)
		dbEdit := app(env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
		dbEdit.Ref.Name = "db"
		dbEdit.Spec.(*spec.Service).GetApp().PostgresPrimaryAddress = "10.112.0.2"
		initial := propose(t, e, "Primary", dbEdit)
		apply(t, e, initial)
		e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
			return "Replica configured", nil
		}, nil)
		apply(t, e, propose(t, e, "Add standby", Edit{Ref: resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}, Spec: &spec.PostgresReplica{
			Service: "db", DatabaseId: initial.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: dbEdit.Spec.(*spec.Service).GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-data",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
		}, Servers: []string{"srv_B"}}))
		project, _, err := tree(t, db).Resolve("", env)
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, propose(t, e, "Add archive", environment(project.ID, "archive")))
		var archive string
		for _, p := range tree(t, db).Projects {
			for _, en := range p.Environments {
				if en.Name == "archive" {
					archive = en.ID
				}
			}
		}
		edits, report, err := e.PlanAppMove(t.Context(), AppMove{From: env, To: archive, Services: []string{"db"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(edits) != 0 || !slices.ContainsFunc(report.Blocks, func(b MoveBlock) bool {
			// It names db, whose page removes the replica (the fourth check's D6).
			return b.Why == "db has a replica on srv_B, which follows its address, and moving db gives it a new one. Remove the replica, move db, then add it again" &&
				b.Ref == resource.Ref{Kind: serviceKind, Scope: env, Name: "db"}
		}) {
			t.Fatalf("moving db with its replica: %d edits, %+v", len(edits), report.Blocks)
		}
	})
}

type fakeSyncHostBackend struct{}

func (fakeSyncHostBackend) Plan(context.Context, bool, []string) (*resource.Install, error) {
	return &resource.Install{Packages: []resource.InstallPackage{{Name: "openssl"}}}, nil
}

func (fakeSyncHostBackend) Left(context.Context, string, []resource.InstallPackage) ([]resource.InstallPackage, bool, error) {
	return nil, false, nil
}

func (fakeSyncHostBackend) Install(context.Context, string, []resource.InstallPackage, func(string)) error {
	return nil
}

func (fakeSyncHostBackend) Rebooted(context.Context, string) (host.RebootState, error) {
	return host.RebootNone, nil
}
func (fakeSyncHostBackend) Reboot(context.Context, string) error { return nil }

// TestSyncStandbyMaintenanceNotes verifies S3: plans that reboot, install updates
// on, upgrade the agent of, cordon, or drain a server hosting an armed synchronous
// PostgreSQL standby include a plan note warning that primary writes wait until
// the standby is back, while plans on the primary alone or async replicas do not.
func TestSyncStandbyMaintenanceNotes(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		e, fl, db := setup(t, backend, "srv_A", "srv_B")
		kinds := e.kinds.With(pgreplica.Type{}, &host.Driver{})
		e.kinds, e.sealer = kinds, secretstest.Keeper(db, kinds)
		for id, s := range fl {
			local := s.agent.(resource.Local)
			local.Drivers = local.Drivers.With(pgreplica.Type{}, &host.Driver{
				Backend:  fakeSyncHostBackend{},
				Upgrader: fakeUpgrader{server: id, do: &hostsDo{}},
			})
			s.agent = asServer{Agent: local, kinds: kinds}
		}
		env := production(t, db)

		dbEdit := app(env, "postgres:17.11@sha256:"+strings.Repeat("a", 64), "srv_A")
		dbEdit.Ref.Name = "db"
		dbEdit.SetsDatabaseFailover = true
		svc := dbEdit.Spec.(*spec.Service)
		svc.GetApp().PostgresPrimaryAddress = "10.112.0.2"
		svc.DatabaseFailover = &spec.DatabaseFailover{
			Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45, MaxLagSeconds: 30,
		}
		initial := propose(t, e, "Primary", dbEdit)
		apply(t, e, initial)

		e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
			return "Replica configured", nil
		}, nil)
		repSpec := &spec.PostgresReplica{
			Service: "db", DatabaseId: initial.Resources[0].ID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: svc.GetApp().GetImage(), Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-data",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
			AutomaticFailover: true, Synchronous: true, FailoverGeneration: 1, FailoverLeaseKey: make([]byte, 32),
		}
		apply(t, e, propose(t, e, "Add sync standby", Edit{
			Ref: resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}, Spec: repSpec, Servers: []string{"srv_B"},
		}))

		hasNote := func(plan *Plan) bool {
			return slices.ContainsFunc(plan.Notes, func(n Note) bool {
				return n.Reason == "database_failover_sync_standby_maintenance" &&
					strings.Contains(n.Message, "wait until") &&
					strings.Contains(n.Message, "synchronous failover")
			})
		}

		// 1. Reboot on standby srv_B -> note present.
		rebootPlan := propose(t, e, "Reboot srv_B", Edit{Ref: resource.Ref{Kind: "server.host", Scope: "srv_B", Name: "host"}, Reboot: true})
		if !hasNote(rebootPlan) {
			t.Fatalf("expected sync standby note on standby reboot, got %+v", rebootPlan.Notes)
		}
		_ = e.Discard(ctx, rebootPlan.Change, By{Actor: "test"})

		// 2. InstallUpdates on standby srv_B -> note present.
		installPlan := propose(t, e, "Updates srv_B", Edit{
			Ref: resource.Ref{Kind: "server.host", Scope: "srv_B", Name: "host"}, Install: &resource.InstallAsked{All: true},
		})
		if !hasNote(installPlan) {
			t.Fatalf("expected sync standby note on standby InstallUpdates, got %+v", installPlan.Notes)
		}
		_ = e.Discard(ctx, installPlan.Change, By{Actor: "test"})

		// 3. AgentUpgrade on standby srv_B -> note present.
		upgradePlan := propose(t, e, "Upgrade srv_B", Edit{
			Ref: resource.Ref{Kind: "server.host", Scope: "srv_B", Name: "host"}, UpgradeAgent: &resource.AgentUpgradeAsked{Version: "v0.16.0", ScriptSHA256: strings.Repeat("a", 64)},
		})
		if !hasNote(upgradePlan) {
			t.Fatalf("expected sync standby note on standby AgentUpgrade, got %+v", upgradePlan.Notes)
		}
		_ = e.Discard(ctx, upgradePlan.Change, By{Actor: "test"})

		// 4. T5: Cordon on standby srv_B stops nothing -> NO standby maintenance note.
		cordonPlan, err := e.Cordon(ctx, []string{"srv_B"}, true, "Cordon srv_B", By{Actor: "test"})
		if err != nil {
			t.Fatalf("Cordon srv_B: %v", err)
		}
		if hasNote(cordonPlan) {
			t.Fatalf("T5: did not expect sync standby note on standby Cordon, got %+v", cordonPlan.Notes)
		}
		_ = e.Discard(ctx, cordonPlan.Change, By{Actor: "test"})

		// 5. T5: Drain on standby srv_B -> NO standby maintenance note.
		drainPlan, err := e.Drain(ctx, []string{"srv_B"}, "Drain srv_B", By{Actor: "test"})
		if err != nil {
			t.Fatalf("Drain srv_B: %v", err)
		}
		if hasNote(drainPlan) {
			t.Fatalf("T5: did not expect sync standby note on standby Drain, got %+v", drainPlan.Notes)
		}
		_ = e.Discard(ctx, drainPlan.Change, By{Actor: "test"})

		// 6. Reboot on primary srv_A alone -> NO standby maintenance note.
		primaryReboot := propose(t, e, "Reboot srv_A", Edit{Ref: resource.Ref{Kind: "server.host", Scope: "srv_A", Name: "host"}, Reboot: true})
		if hasNote(primaryReboot) {
			t.Fatalf("did not expect sync standby note when only primary srv_A reboots, got %+v", primaryReboot.Notes)
		}
		_ = e.Discard(ctx, primaryReboot.Change, By{Actor: "test"})
	})
}

func TestReviewRemainingFailoverSteps(t *testing.T) {
	for _, scenario := range []string{"resume", "hand fixed", "server removed"} {
		t.Run(scenario, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, backend store.Backend) {
				testReviewRemainingFailoverSteps(t, backend, scenario)
			})
		})
	}
}

func testReviewRemainingFailoverSteps(t *testing.T, backend store.Backend, scenario string) {
	e, fleet, db := setup(t, backend, "srv_A", "srv_B", "srv_C")
	ctx := t.Context()
	users := &database.UserDriver{}
	logical := &database.LogicalDriver{}
	e.kinds = e.kinds.With(pgreplica.Type{}, users, logical)
	local := fleet["srv_A"].agent.(resource.Local)
	local.Drivers = local.Drivers.With(
		fakeKindDriver{Type: users, state: map[resource.Ref]proto.Message{}},
		fakeKindDriver{Type: logical, state: map[resource.Ref]proto.Message{}},
	)
	fleet["srv_A"].agent = local
	e.sealer = secretstest.Keeper(db, e.kinds)
	env := production(t, db)
	image := "postgres:17.11@sha256:" + strings.Repeat("a", 64)
	primary := app(env, image, "srv_A")
	primary.Ref.Name = "db"
	initial := propose(t, e, "Primary", primary)
	apply(t, e, initial)
	databaseID := initial.Resources[0].ID
	replica := &spec.PostgresReplica{
		Service: "db", DatabaseId: databaseID, PrimaryServer: "srv_A", Server: "srv_B",
		Image: image, Major: 17, Port: 5432, FirstUser: "postgres",
		PrimaryContainer: "primary", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-data",
		Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
	}
	user := &spec.DatabaseUser{Service: "db", Password: "READER_PASSWORD"}
	logicalDB := &spec.LogicalDatabase{Service: "db", DatabaseName: "reporting"}
	accounts := []Edit{
		{Ref: resource.Ref{Kind: database.UserKind, Scope: env, Name: "db_reader"}, Spec: user, Servers: []string{"srv_A"}},
		{Ref: resource.Ref{Kind: database.LogicalKind, Scope: env, Name: "reporting"}, Spec: logicalDB, Servers: []string{"srv_A"}},
	}
	apply(t, e, propose(t, e, "Create database accounts",
		append(accounts, secretEdit(env, "READER_PASSWORD", "fixture-reader"))...))
	replica.Accounts = []*spec.PostgresReplicaAccount{
		{Name: accounts[0].Ref.Name, Kind: &spec.PostgresReplicaAccount_User{User: user}},
		{Name: accounts[1].Ref.Name, Kind: &spec.PostgresReplicaAccount_Database{Database: logicalDB}},
	}
	rep := Edit{Ref: resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}, Spec: replica, Servers: []string{"srv_B"}}
	var promoted atomic.Int32
	e.ManagePostgresReplicas(func(_ context.Context, _ string, _, next *spec.PostgresReplica) (string, error) {
		if next.GetPromoted() {
			promoted.Add(1)
		}
		return "Replica configured", nil
	}, nil)
	apply(t, e, propose(t, e, "Add standby", rep))
	reader := app(env, "nginx:1.27", "srv_B")
	if scenario == "server removed" {
		reader.Servers = []string{"srv_B", "srv_C"}
	}
	reader.Ref.Name = "reader"
	reader.Spec.(*spec.Service).GetApp().Env = map[string]string{"DB_HOST": "192.0.2.1"}
	apply(t, e, propose(t, e, "App uses the old primary", reader))
	primary.Servers = []string{"srv_B"}
	replica.Promoted, replica.PrimaryAway = true, true
	fleet["srv_A"].online.Store(false)
	reader.Spec.(*spec.Service).GetApp().Env["DB_HOST"] = "192.0.2.2"
	for i := range accounts {
		accounts[i].Servers = []string{"srv_B"}
	}
	plan := propose(t, e, "Promote and repoint", append([]Edit{rep, primary, reader}, accounts...)...)
	plain := fleet["srv_B"].agent
	fleet["srv_B"].agent = hooked{Agent: plain, apply: func(_ context.Context, step resource.Step, _ proto.Message) error {
		if step.Ref == reader.Ref {
			return errors.New("reader did not start")
		}
		return nil
	}}
	by := By{Actor: "user:usr_mira", Via: ViaPanel}
	if err := e.Start(ctx, plan.Change, by); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	failed := stored(t, db, plan.Change)
	if failed.State != store.ChangeFailed || promoted.Load() != 1 {
		t.Fatalf("original change state = %s, promotions = %d, error = %s", failed.State, promoted.Load(), failed.Error)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
			DatabaseID: databaseID, LastChangeID: plan.Change, LastFromServer: "srv_A",
			LastToServer: "srv_B", LastOutcome: "promoted", UpdatedAt: time.Now(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	fleet["srv_B"].agent = plain
	request := Proposal{Summary: "Finish failover", Actor: by.Actor, Via: by.Via}
	checkAccounts := func(newServer, oldServer string) {
		t.Helper()
		for i := range accounts {
			ref := accounts[i].Ref
			if got := deployments(t, db, ref); !slices.Contains(got, newServer) || !slices.Contains(got, oldServer) {
				t.Fatalf("%s deployments are %v, want %s and %s", ref.Name, got, newServer, oldServer)
			}
		}
	}
	checkAccounts("srv_B@2=pending", "srv_A@1=live")

	if scenario == "hand fixed" {
		reader.Spec.(*spec.Service).GetApp().Env["DB_HOST"] = "current.db"
		apply(t, e, propose(t, e, "Fix the reader", reader))
		remaining, err := e.PlanPromotionRecovery(ctx, databaseID, "", request)
		if err != nil || remaining != nil {
			t.Fatalf("review after fixing the reader = (%+v, %v), want no remaining plan", remaining, err)
		}
		if !PromotionRemainingStepsApplied(stored(t, db, plan.Change)) {
			t.Fatal("the incomplete failover remained after the new deployment went live")
		}
		if got := deployments(t, db, reader.Ref); !slices.Contains(got, "srv_B@3=live") {
			t.Fatalf("the hand-fixed deployment changed: %v", got)
		}
		checkAccounts("srv_B@2=live", "srv_A@1=superseded")
		return
	}
	if scenario == "server removed" {
		fleet["srv_C"].online.Store(false)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.RevokeServer(ctx, "srv_C", time.Now())
		}); err != nil {
			t.Fatal(err)
		}
	}
	remaining, err := e.PlanPromotionRecovery(ctx, databaseID, "", request)
	if err != nil {
		t.Fatal(err)
	}
	var deploymentsPlanned []string
	for i := range remaining.Servers {
		server := &remaining.Servers[i]
		for j := range server.Steps {
			deploymentsPlanned = append(deploymentsPlanned, server.Server+" "+server.Steps[j].Ref.Name)
		}
	}
	if remaining.Revisions != 0 || !slices.Equal(deploymentsPlanned, []string{"srv_B reader"}) {
		t.Fatalf("remaining plan makes %d revisions and takes steps on %v", remaining.Revisions, deploymentsPlanned)
	}
	duplicate, err := e.PlanPromotionRecovery(ctx, databaseID, plan.Change, request)
	if err != nil {
		t.Fatal(err)
	}
	repointing := make(chan struct{})
	fleet["srv_B"].agent = hooked{Agent: plain, apply: func(ctx context.Context, _ resource.Step, _ proto.Message) error {
		close(repointing)
		<-ctx.Done()
		return ctx.Err()
	}}
	if err := e.Start(ctx, remaining.Change, by); err != nil {
		t.Fatal(err)
	}
	select {
	case <-repointing:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery never reached the remaining app deployment")
	}
	grace, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if err := e.Stop(grace); err != nil {
		t.Fatal(err)
	}
	if change := stored(t, db, remaining.Change); change.State != store.ChangeApplying {
		t.Fatalf("interrupted recovery is %s: %s", change.State, change.Error)
	}
	fleet["srv_B"].agent = plain
	e = New(db, e.kinds, fleet, e.sealer, slog.New(slog.DiscardHandler))
	if err := e.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	if change := stored(t, db, remaining.Change); change.State != store.ChangeApplied {
		t.Fatalf("resumed recovery is %s: %s", change.State, change.Error)
	}
	after := stored(t, db, plan.Change)
	if !PromotionRemainingStepsApplied(after) || after.State != store.ChangeFailed || promoted.Load() != 1 {
		t.Fatalf("original change state = %s, linked completion = %v, promotions = %d", after.State, PromotionRemainingStepsApplied(after), promoted.Load())
	}
	if got := deployments(t, db, reader.Ref); !slices.Contains(got, "srv_B@2=live") {
		t.Fatalf("reader deployment = %v, want the promotion's revision live", got)
	}
	checkAccounts("srv_B@2=live", "srv_A@1=superseded")
	if scenario == "server removed" {
		if got := deployments(t, db, reader.Ref); !slices.Contains(got, "srv_C@2=failed") {
			t.Fatalf("removed server deployment was not recorded: %v", got)
		}
	}
	if err := e.Start(ctx, duplicate.Change, by); !errors.Is(err, ErrStale) {
		t.Fatalf("second recovery apply = %v, want stale", err)
	}
}
