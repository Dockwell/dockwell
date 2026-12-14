// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestArmsDatabaseFailoverAndHoldPolicy(t *testing.T) {
	t.Parallel()

	off := &spec.DatabaseFailover{Enabled: false, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	onDefault := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	onTighter := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 60, MaxLagSeconds: 20}
	onLooserWait := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 20}
	onLooserLag := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 60, MaxLagSeconds: 45}

	if !armsDatabaseFailover(nil, onDefault) {
		t.Fatal("turning on from nil must require passkey")
	}
	if !armsDatabaseFailover(off, onDefault) {
		t.Fatal("turning on from off must require passkey")
	}
	if armsDatabaseFailover(onDefault, off) {
		t.Fatal("turning off must not require passkey")
	}
	if armsDatabaseFailover(onDefault, onTighter) {
		t.Fatal("tightening wait and lag bounds must not require passkey")
	}
	if !armsDatabaseFailover(onTighter, onLooserWait) {
		t.Fatal("shortening wait time must require passkey")
	}
	if !armsDatabaseFailover(onTighter, onLooserLag) {
		t.Fatal("raising max lag must require passkey")
	}

	onSync := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	onSyncLongerWait := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 60, MaxLagSeconds: 30}
	onSyncShorterWait := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC, WaitSeconds: 45, MaxLagSeconds: 30}

	if !armsDatabaseFailover(off, onSync) {
		t.Fatal("turning on sync mode from off must require passkey")
	}
	if armsDatabaseFailover(onSync, off) {
		t.Fatal("turning off sync mode must not require passkey")
	}
	if armsDatabaseFailover(onDefault, onSync) {
		t.Fatal("switching async -> sync at the same wait must be an ordinary plan (no passkey)")
	}
	if !armsDatabaseFailover(onTighter, onSyncShorterWait) {
		t.Fatal("switching async -> sync while shortening wait time must require passkey")
	}
	if !armsDatabaseFailover(onSync, onDefault) {
		t.Fatal("switching sync -> async loosens write-loss guarantee and must require passkey")
	}
	if armsDatabaseFailover(onSync, onSyncLongerWait) {
		t.Fatal("lengthening wait time in sync mode must not require passkey")
	}
	if !armsDatabaseFailover(onSyncLongerWait, onSyncShorterWait) {
		t.Fatal("shortening wait time in sync mode must require passkey")
	}

	cur := &spec.Service{DatabaseFailover: onDefault}
	desired := &spec.Service{}
	holdDatabaseFailover(cur, desired)
	if !desired.GetDatabaseFailover().GetEnabled() || desired.GetDatabaseFailover().GetWaitSeconds() != 45 {
		t.Fatalf("holdDatabaseFailover did not preserve policy: %+v", desired.GetDatabaseFailover())
	}
}

// TestRemoveLiveArmedPrimaryDisarmsInPlan verifies H7 / M4: removing a live
// server hosting an armed primary database puts disarming failover (both the
// service policy and its active standby replica) into the removal plan instead
// of refusing and asking the operator to turn failover off by hand.
func TestRemoveLiveArmedPrimaryDisarmsInPlan(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, fl, db := setup(t, b, "srv_A", "srv_B", "srv_C")
		e.kinds = e.kinds.With(pgreplica.Type{})
		e.sealer = secretstest.Keeper(db, e.kinds)
		for _, s := range fl {
			s.agent = asServer{Agent: s.agent, kinds: e.kinds}
		}
		ctx := t.Context()
		env := production(t, db)

		image := "postgres:17.4@sha256:" + strings.Repeat("a", 64)
		source := app(env, image, "srv_A")
		svcSpec := proto.CloneOf(source.Spec.(*spec.Service))
		svcSpec.DatabaseFailover = &spec.DatabaseFailover{
			Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
			WaitSeconds: 45, MaxLagSeconds: 30,
		}
		source.Spec = svcSpec
		source.SetsDatabaseFailover = true
		p1 := propose(t, e, "Primary", source)
		apply(t, e, p1)

		repRef := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
		repSpec := &spec.PostgresReplica{
			Service: source.Ref.Name, DatabaseId: p1.Resources[0].ID,
			PrimaryServer: "srv_A", Server: "srv_B",
			Image: image, Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
			AutomaticFailover: true, FailoverGeneration: 2, FailoverLeaseKey: make([]byte, 32),
		}
		e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
			return "Streaming", nil
		}, nil)
		p2 := propose(t, e, "Standby", Edit{Ref: repRef, Spec: repSpec, Servers: []string{"srv_B"}})
		apply(t, e, p2)

		// H4 check: committing p2 atomically adopted generation 2 into database_failover_state.
		var stored store.DatabaseFailoverState
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			stored, err = tx.GetDatabaseFailoverState(ctx, p1.Resources[0].ID)
			return err
		}); err != nil {
			t.Fatalf("expected database_failover_state adopted in commit tx: %v", err)
		}
		if stored.Generation != 2 {
			t.Fatalf("stored generation after commit = %d, want 2", stored.Generation)
		}

		// H7 / C4: removing live server srv_A (moving workloads to srv_C) MUST NOT refuse,
		// puts disarming failover into the plan, and NEVER deletes the standby or its volume.
		rem, err := e.RemoveServer(ctx, RemoveServer{Server: "srv_A", Apps: AppsMove, MoveTo: "srv_C"}, By{Actor: "usr_test"})
		if err != nil {
			t.Fatalf("RemoveServer on live armed primary refused instead of disarming in plan: %v", err)
		}
		if !hasNote(rem, "database_failover_disarmed", "Automatic failover for") || !hasNote(rem, "database_failover_disarmed", "stay untouched") {
			t.Fatalf("expected plan-voice database_failover_disarmed note stating standby stays untouched, got %+v", rem.Notes)
		}
		repIdx := slices.IndexFunc(rem.Resources, func(r ResourcePlan) bool { return r.Ref == repRef })
		if repIdx < 0 {
			t.Fatalf("expected removal plan to disarm standby replica %v, got %+v", repRef, rem.Resources)
		}
		if rem.Resources[repIdx].Action != resource.ActionUpdate {
			t.Fatalf("standby replica action = %v, want update (must never delete standby)", rem.Resources[repIdx].Action)
		}
	})
}

// TestCheckRemovePrimaryDeletesStandby verifies C4: removing the primary's
// server (move, leave, stop, or compromised) disarms automatic failover in the
// plan without EVER deleting database.replica, the standby container, or its
// volume.
func TestCheckRemovePrimaryDeletesStandby(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		req  RemoveServer
	}{
		{name: "move", req: RemoveServer{Server: "srv_A", Apps: AppsMove, MoveTo: "srv_C"}},
		{name: "leave", req: RemoveServer{Server: "srv_A", Apps: AppsLeave}},
		{name: "stop", req: RemoveServer{Server: "srv_A", Apps: AppsStop}},
		{name: "compromised_leave", req: RemoveServer{Server: "srv_A", Apps: AppsLeave, Compromised: true}},
		{name: "compromised_move", req: RemoveServer{Server: "srv_A", Apps: AppsMove, MoveTo: "srv_C", Compromised: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				e, fl, db := setup(t, b, "srv_A", "srv_B", "srv_C")
				e.kinds = e.kinds.With(pgreplica.Type{})
				e.sealer = secretstest.Keeper(db, e.kinds)
				for _, s := range fl {
					s.agent = asServer{Agent: s.agent, kinds: e.kinds}
				}
				ctx := t.Context()
				env := production(t, db)

				image := "postgres:17.4@sha256:" + strings.Repeat("a", 64)
				source := app(env, image, "srv_A")
				svcSpec := proto.CloneOf(source.Spec.(*spec.Service))
				svcSpec.DatabaseFailover = &spec.DatabaseFailover{
					Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
					WaitSeconds: 45, MaxLagSeconds: 30,
				}
				source.Spec = svcSpec
				source.SetsDatabaseFailover = true
				p1 := propose(t, e, "Primary", source)
				apply(t, e, p1)

				repRef := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
				repSpec := &spec.PostgresReplica{
					Service: source.Ref.Name, DatabaseId: p1.Resources[0].ID,
					PrimaryServer: "srv_A", Server: "srv_B",
					Image: image, Major: 17, Port: 5432, FirstUser: "postgres",
					PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2",
					Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
					AutomaticFailover: true, FailoverGeneration: 2, FailoverLeaseKey: make([]byte, 32),
				}
				var sawDelete, sawDisarm bool
				e.ManagePostgresReplicas(func(_ context.Context, _ string, was, next *spec.PostgresReplica) (string, error) {
					if was != nil && next == nil {
						sawDelete = true
					}
					if was != nil && next != nil && was.GetAutomaticFailover() && !next.GetAutomaticFailover() {
						sawDisarm = true
					}
					return "ok", nil
				}, nil)
				apply(t, e, propose(t, e, "Standby", Edit{Ref: repRef, Spec: repSpec, Servers: []string{"srv_B"}}))

				if tc.req.Compromised {
					fl["srv_A"].online.Store(false)
				}
				rem, err := e.RemoveServer(ctx, tc.req, By{Actor: "usr_test"})
				if err != nil {
					t.Fatalf("RemoveServer(%s) failed: %v", tc.name, err)
				}
				if !hasNote(rem, "database_failover_disarmed", "replica and data on srv_B stay untouched") {
					t.Fatalf("expected plan note stating replica and data stay untouched, got %+v", rem.Notes)
				}
				if hasNote(rem, "database_failover_disarmed", "or remove") {
					t.Fatalf("E4: removal note must not suggest removing the replica: %+v", rem.Notes)
				}
				if tc.req.Apps == AppsMove {
					if !hasNote(rem, "database_failover_disarmed", "instead of starting empty on srv_C") {
						t.Fatalf("E5: move removal note should explain database stays unplaced instead of starting empty on srv_C, got %+v", rem.Notes)
					}
					for _, sp := range rem.Servers {
						if sp.Server == "srv_C" && len(sp.Steps) > 0 {
							t.Fatalf("E5: move removal must not start empty primary on srv_C, got steps %+v", sp.Steps)
						}
					}
				}
				var foundStandby bool
				for _, r := range rem.Resources {
					if r.Ref == repRef {
						foundStandby = true
						if r.Action == resource.ActionDelete {
							t.Fatalf("%s: RemoveServer deletes standby replica %v (would destroy its volume)", tc.name, repRef)
						}
						if r.Action != resource.ActionUpdate {
							t.Fatalf("%s: standby replica action = %v, want update", tc.name, r.Action)
						}
					}
					if r.Ref.Kind == "volume" && r.Action == resource.ActionDelete {
						t.Fatalf("%s: RemoveServer deletes volume %v", tc.name, r.Ref)
					}
				}
				if !foundStandby {
					t.Fatalf("%s: expected standby replica %v disarm edit in plan, got %+v", tc.name, repRef, rem.Resources)
				}

				apply(t, e, rem)
				if sawDelete {
					t.Fatalf("%s: apply called delete on standby replica", tc.name)
				}
				if !sawDisarm {
					t.Fatalf("%s: apply did not disarm failover on standby replica", tc.name)
				}
				var after store.Resource
				if err := db.View(ctx, func(tx *store.Tx) error {
					var gerr error
					after, gerr = tx.GetResource(ctx, string(pgreplica.Kind), env, "standby")
					return gerr
				}); err != nil {
					t.Fatalf("%s: standby database.replica disappeared from store after apply: %v", tc.name, err)
				}
				if len(after.Spec) == 0 {
					t.Fatalf("%s: standby database.replica was deleted from store", tc.name)
				}
				var afterSvc store.Resource
				if err := db.View(ctx, func(tx *store.Tx) error {
					var gerr error
					afterSvc, gerr = tx.GetResource(ctx, "service", env, source.Ref.Name)
					return gerr
				}); err != nil || len(afterSvc.Spec) == 0 {
					t.Fatalf("%s: primary service disappeared from store after apply (must stay on panel): spec=%d err=%v", tc.name, len(afterSvc.Spec), err)
				}

				// D1: deleting the disarmed standby after its primary server left
				// must target srv_B (not the revoked srv_A) and invoke delete on srv_B.
				delPlan, err := e.Propose(ctx, Proposal{
					Summary: "Remove standby",
					Actor:   "usr_test",
					Edits:   []Edit{{Ref: repRef, Base: after.Revision}},
				})
				if err != nil {
					t.Fatalf("%s: propose delete standby after primary removal failed: %v", tc.name, err)
				}
				var activeStepServers []string
				for _, sp := range delPlan.Servers {
					if len(sp.Steps) > 0 {
						activeStepServers = append(activeStepServers, sp.Server)
					}
				}
				if !slices.Equal(activeStepServers, []string{"srv_B"}) {
					t.Fatalf("%s: standby delete planned steps on %v, want [srv_B]", tc.name, activeStepServers)
				}
				apply(t, e, delPlan)
				if !sawDelete {
					t.Fatalf("%s: standby delete did not execute on srv_B", tc.name)
				}
			})
		})
	}
}

// TestRemovePrimaryRefusesNeverArmedReplicas verifies D1: removing a primary
// server with a never-armed replica (PostgreSQL, MySQL, or Redis) keeps main's
// refusal behavior across every removal mode.
func TestRemovePrimaryRefusesNeverArmedReplicas(t *testing.T) {
	t.Parallel()

	engines := []struct {
		name   string
		engine spec.ReplicaEngine
		image  string
		major  uint32
		port   uint32
	}{
		{name: "postgres", engine: spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED, image: "postgres:17.4@sha256:" + strings.Repeat("a", 64), major: 17, port: 5432},
		{name: "mysql", engine: spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, image: "mysql:8.4@sha256:" + strings.Repeat("b", 64), major: 8, port: 3306},
		{name: "redis", engine: spec.ReplicaEngine_REPLICA_ENGINE_REDIS, image: "redis:8.0@sha256:" + strings.Repeat("c", 64), major: 8, port: 6379},
	}
	modes := []struct {
		name string
		req  RemoveServer
	}{
		{name: "move", req: RemoveServer{Server: "srv_A", Apps: AppsMove, MoveTo: "srv_C"}},
		{name: "leave", req: RemoveServer{Server: "srv_A", Apps: AppsLeave}},
		{name: "stop", req: RemoveServer{Server: "srv_A", Apps: AppsStop}},
		{name: "compromised_leave", req: RemoveServer{Server: "srv_A", Apps: AppsLeave, Compromised: true}},
		{name: "compromised_move", req: RemoveServer{Server: "srv_A", Apps: AppsMove, MoveTo: "srv_C", Compromised: true}},
	}
	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			for _, tc := range modes {
				t.Run(tc.name, func(t *testing.T) {
					e, fl, db := setup(t, store.SQLite, "srv_A", "srv_B", "srv_C")
					e.kinds = e.kinds.With(pgreplica.Type{})
					e.sealer = secretstest.Keeper(db, e.kinds)
					for _, s := range fl {
						s.agent = asServer{Agent: s.agent, kinds: e.kinds}
					}
					ctx := t.Context()
					env := production(t, db)

					source := app(env, eng.image, "srv_A")
					p1 := propose(t, e, "Primary", source)
					apply(t, e, p1)

					repRef := resource.Ref{Kind: pgreplica.Kind, Scope: env, Name: "standby"}
					repSpec := &spec.PostgresReplica{
						Service: source.Ref.Name, DatabaseId: p1.Resources[0].ID,
						PrimaryServer: "srv_A", Server: "srv_B",
						Engine: eng.engine, Image: eng.image, Major: eng.major, Port: eng.port,
						FirstUser: "postgres", PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2",
						Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
						AutomaticFailover: false,
					}
					e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
						return "Streaming", nil
					}, nil)
					apply(t, e, propose(t, e, "Standby", Edit{Ref: repRef, Spec: repSpec, Servers: []string{"srv_B"}}))

					if tc.req.Compromised {
						fl["srv_A"].online.Store(false)
					}
					if _, err := e.RemoveServer(ctx, tc.req, By{Actor: "usr_test"}); err == nil {
						t.Fatalf("%s/%s: RemoveServer succeeded with a never-armed replica, want refusal matching main", eng.name, tc.name)
					}
				})
			}
		})
	}
}

// TestCheck4MoveRemovalLinkedApp verifies E5: after a move-mode removal keeps
// the armed database unplaced, an app linked to it moves to srv_C and later
// plans (edits of that app or unrelated apps) still propose and apply cleanly
// on both SQLite and Postgres.
func TestCheck4MoveRemovalLinkedApp(t *testing.T) {
	t.Parallel()

	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, fl, db := setup(t, b, "srv_A", "srv_B", "srv_C")
		e.kinds = e.kinds.With(pgreplica.Type{}, link.Type{}, variable.Type{}, variable.SecretType{})
		e.sealer = secretstest.Keeper(db, e.kinds.With(scope.Types()...))
		for _, s := range fl {
			s.agent = asServer{Agent: s.agent, kinds: e.kinds}
		}
		e.SetMeshPeerPath(func(a, b string) bool { return true })
		ctx := t.Context()
		env := production(t, db)
		ref := func(kind resource.Kind, name string) resource.Ref {
			return resource.Ref{Kind: kind, Scope: env, Name: name}
		}
		image := "postgres:17.4@sha256:" + strings.Repeat("a", 64)
		source := app(env, image, "srv_A")
		svcSpec := proto.CloneOf(source.Spec.(*spec.Service))
		svcSpec.DatabaseFailover = &spec.DatabaseFailover{
			Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30,
		}
		source.Spec = svcSpec
		source.SetsDatabaseFailover = true
		dbName := source.Ref.Name
		l := &spec.Link{
			Label: "Database", Service: dbName, Engine: spec.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Accepts:     []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_POSTGRESQL}},
			PrivateName: dbName + ".production.dockwell.internal",
			Sets:        []*spec.LinkSet{{Name: "DB_HOST", Part: spec.LinkPart_LINK_PART_HOST}},
		}
		blog := Edit{Ref: ref(service.Kind, "blog"), Spec: &spec.Service{
			Runs:      &spec.Service_App{App: &spec.Container{Image: "nginx:1.27"}},
			Variables: map[string]string{"DB_HOST": "DB_HOST"},
		}, Servers: []string{"srv_A"}}
		p1 := propose(t, e, "Primary and blog", source, blog,
			Edit{Ref: ref(variable.VariableKind, "DB_HOST"), Spec: &spec.Variable{Value: l.GetPrivateName()}},
			Edit{Ref: ref(link.Kind, "db"), Spec: l},
		)
		apply(t, e, p1)
		var dbID string
		for _, r := range p1.Resources {
			if r.Ref == source.Ref {
				dbID = r.ID
			}
		}
		e.ManagePostgresReplicas(func(context.Context, string, *spec.PostgresReplica, *spec.PostgresReplica) (string, error) {
			return "ok", nil
		}, nil)
		apply(t, e, propose(t, e, "Standby", Edit{Ref: ref(pgreplica.Kind, "standby"), Spec: &spec.PostgresReplica{
			Service: dbName, DatabaseId: dbID, PrimaryServer: "srv_A", Server: "srv_B",
			Image: image, Major: 17, Port: 5432, FirstUser: "postgres",
			PrimaryContainer: "a-primary", PrimaryAddress: "10.112.0.2",
			Slot: "dw_rep_1234567890abcdef12345678", Password: strings.Repeat("p", 32),
			AutomaticFailover: true, FailoverGeneration: 2, FailoverLeaseKey: make([]byte, 32),
		}, Servers: []string{"srv_B"}}))

		rem, err := e.RemoveServer(ctx, RemoveServer{Server: "srv_A", Apps: AppsMove, MoveTo: "srv_C"}, By{Actor: "usr_test"})
		if err != nil {
			t.Fatalf("RemoveServer(move): %v", err)
		}
		apply(t, e, rem)

		var base int
		if err := db.View(ctx, func(tx *store.Tx) error {
			row, err := tx.GetResource(ctx, string(service.Kind), env, "blog")
			if err != nil {
				return err
			}
			base = row.Revision
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		next := &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.28"}}, Variables: map[string]string{"DB_HOST": "DB_HOST"}}
		p, err := e.Propose(ctx, Proposal{Summary: "Update blog", Actor: "usr_test", Edits: []Edit{{Ref: ref(service.Kind, "blog"), Spec: next, Base: base}}})
		if err != nil {
			t.Fatalf("later edit of linked app failed after move removal: %v", err)
		}
		if err := e.Apply(ctx, p.Change); err != nil {
			t.Fatalf("applying later edit of linked app failed: %v", err)
		}
		other := Edit{Ref: ref(service.Kind, "other"), Spec: &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.28"}}}, Servers: []string{"srv_C"}}
		p, err = e.Propose(ctx, Proposal{Summary: "Add other", Actor: "usr_test", Edits: []Edit{other}})
		if err != nil {
			t.Fatalf("unrelated plan failed after move removal: %v", err)
		}
		if err := e.Apply(ctx, p.Change); err != nil {
			t.Fatalf("applying unrelated plan failed: %v", err)
		}
	})
}
