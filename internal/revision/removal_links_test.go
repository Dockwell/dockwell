// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A removal that touches a link across servers (ADR 0134): one that cuts it says
// so, a move of the apps to a server with no working path to the database is
// refused, and marking the app's server compromised names a link whose app keeps
// the password it installed with, which a new password would cut off.
func TestARemovalSaysWhatItDoesToLinksAcrossServers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A", "srv_B", "srv_C")
		e.kinds = e.kinds.With(link.Type{}, variable.Type{}, variable.SecretType{})
		e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
		paths := map[[2]string]bool{{"srv_A", "srv_B"}: true, {"srv_B", "srv_A"}: true}
		e.SetMeshPeerPath(func(a, b string) bool { return paths[[2]string{a, b}] })
		env := production(t, db)
		ref := func(kind resource.Kind, name string) resource.Ref {
			return resource.Ref{Kind: kind, Scope: env, Name: name}
		}
		sharedDB := Edit{Ref: ref(service.Kind, "shared-db"), Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}}, Servers: []string{"srv_B"}}
		blog := Edit{Ref: ref(service.Kind, "blog"), Spec: &resourcev1.Service{
			Runs:      &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}},
			Variables: map[string]string{"DB_HOST": "DB_HOST"},
		}, Servers: []string{"srv_A"}}
		db1 := &resourcev1.Link{
			Label: "Database", Service: "shared-db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, User: "blog", SetOnce: true,
			Accepts:     []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
			PrivateName: "shared-db.production.dockwell.internal",
			Sets:        []*resourcev1.LinkSet{{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST}},
		}
		apply(t, e, propose(t, e, "Run blog against shared-db", sharedDB, blog,
			Edit{Ref: ref(variable.VariableKind, "DB_HOST"), Spec: &resourcev1.Variable{Value: db1.GetPrivateName()}},
			Edit{Ref: ref(link.Kind, "db"), Spec: db1},
		))

		p := removeServer(t, e, RemoveServer{Server: "srv_B"})
		if !hasNote(p, "link_cut", "Removing srv_B cuts the link of blog to shared-db, which runs there") {
			t.Errorf("removing the database's server: %+v", p.Notes)
		}
		if !p.Destructive() {
			t.Error("a removal that cuts a link plans without its typed code")
		}
		p = removeServer(t, e, RemoveServer{Server: "srv_A"})
		if !hasNote(p, "link_cut", "Removing srv_A cuts the link of blog on it to shared-db") {
			t.Errorf("removing the app's server: %+v", p.Notes)
		}
		if _, err := e.RemoveServer(t.Context(), RemoveServer{Server: "srv_A", Apps: AppsMove, MoveTo: "srv_C"}, By{Actor: "usr_test"}); !errors.Is(err, ErrInvalid) ||
			!strings.Contains(err.Error(), "srv_C has no working path to srv_B, so blog would lose shared-db") {
			t.Errorf("moving the app to a server with no path: %v", err)
		}
		// A promotion to a server a reader can't reach warns, never refuses.
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			away, err := ReadersAway(t.Context(), tx, sharedDB.Ref, "", "srv_C", func(a, b string) bool { return paths[[2]string{a, b}] }, nil, false)
			if err != nil {
				return err
			}
			if len(away) != 1 || away[0].Message != "blog on srv_A has no working path to srv_C, so it loses shared-db" {
				t.Errorf("a promotion to srv_C: %+v", away)
			}
			near, err := ReadersAway(t.Context(), tx, sharedDB.Ref, "", "srv_B", func(a, b string) bool { return paths[[2]string{a, b}] }, nil, false)
			if err != nil || len(near) != 0 {
				t.Errorf("a promotion to srv_B: %+v %v", near, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		p = removeServer(t, e, RemoveServer{Server: "srv_A", Compromised: true})
		if !hasNote(p, "link_set_once", "blog keeps the password it installed with, so its old password still signs in to shared-db") {
			t.Errorf("a compromised app server: %+v", p.Notes)
		}
	})
}

// Marking an app's server compromised says what a new password does on each
// engine (the review's M5): PostgreSQL ends the sessions the old one opened,
// MySQL keeps them until they close, and a user an imported app brought with it
// keeps its password, which the person changes in the app.
func TestACompromisedServerSaysWhatANewPasswordEnds(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db := setup(t, b, "srv_A", "srv_B")
		users := fakeKindDriver{Type: &database.UserDriver{}, state: map[resource.Ref]proto.Message{}}
		e.kinds = e.kinds.With(link.Type{}, variable.Type{}, variable.SecretType{}, users)
		e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
		loc := f["srv_B"].agent.(resource.Local)
		loc.Drivers = loc.Drivers.With(users)
		f["srv_B"].agent = loc
		e.SetMeshPeerPath(func(a, b string) bool { return true })
		env := production(t, db)
		ref := func(kind resource.Kind, name string) resource.Ref {
			return resource.Ref{Kind: kind, Scope: env, Name: name}
		}
		app := func(name, image, server, variable string) Edit {
			spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: image}}}
			if variable != "" {
				spec.Variables = map[string]string{variable: variable}
			}
			return Edit{Ref: ref(service.Kind, name), Spec: spec, Servers: []string{server}}
		}
		linkTo := func(service string, engine resourcev1.LinkEngine, user, variable string) *resourcev1.Link {
			return &resourcev1.Link{
				Label: "Database", Service: service, Engine: engine, User: user,
				Accepts:     []*resourcev1.LinkAccept{{Engine: engine}},
				PrivateName: service + ".production.dockwell.internal",
				Sets:        []*resourcev1.LinkSet{{Name: variable, Part: resourcev1.LinkPart_LINK_PART_HOST}},
			}
		}
		pg := linkTo("pg", resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "blog", "PG_HOST")
		my := linkTo("maria", resourcev1.LinkEngine_LINK_ENGINE_MYSQL, "shop", "MY_HOST")
		maria := app("maria", "mysql:8.4", "srv_B", "")
		maria.Spec.(*resourcev1.Service).GetApp().PostgresPrimaryAddress = "10.112.16.10"
		apply(t, e, propose(t, e, "Run blog and shop against databases on srv_B",
			app("pg", "postgres:17", "srv_B", ""),
			maria,
			app("blog", "nginx:1.27", "srv_A", "PG_HOST"),
			app("shop", "nginx:1.27", "srv_A", "MY_HOST"),
			Edit{Ref: ref(variable.VariableKind, "PG_HOST"), Spec: &resourcev1.Variable{Value: pg.GetPrivateName()}},
			Edit{Ref: ref(variable.VariableKind, "MY_HOST"), Spec: &resourcev1.Variable{Value: my.GetPrivateName()}},
			secretEdit(env, "BLOG_PASSWORD", "blog-pw"),
			secretEdit(env, "SHOP_PASSWORD", "shop-pw"),
			Edit{Ref: ref(database.UserKind, "blog"), Spec: &resourcev1.DatabaseUser{Service: "pg", Password: "BLOG_PASSWORD", TakenOn: true}, Servers: []string{"srv_B"}},
			Edit{Ref: ref(database.UserKind, "shop"), Spec: &resourcev1.DatabaseUser{Service: "maria", Password: "SHOP_PASSWORD"}, Servers: []string{"srv_B"}},
			Edit{Ref: ref(link.Kind, "pg-link"), Spec: pg},
			Edit{Ref: ref(link.Kind, "my-link"), Spec: my},
		))

		p := removeServer(t, e, RemoveServer{Server: "srv_A", Compromised: true})
		if !hasNote(p, "link_taken_on", "srv_A held the password blog signs in to pg with, which blog brought with it, so Dockwell doesn't change it. Change it in blog, then in its secret") {
			t.Errorf("a user an app brought: %+v", p.Notes)
		}
		for _, n := range p.Notes {
			if n.Reason == "link_taken_on" && (len(n.Names) != 5 || n.Names[4] != serviceID(t, db, ref(service.Kind, "blog"))) {
				t.Errorf("the note doesn't name blog's ID for its way to the secret: %+v", n.Names)
			}
		}
		if !hasNote(p, "link_new_password", "the sessions it has open keep running until they close, which restarting maria ends") {
			t.Errorf("a MySQL user: %+v", p.Notes)
		}
		for _, n := range p.Notes {
			if n.Reason == "link_new_password" && (len(n.Names) != 5 || n.Names[4] != "stays") {
				t.Errorf("a MySQL user's names: %+v", n.Names)
			}
		}
		changes := func(r resource.Ref) bool {
			return slices.ContainsFunc(p.Resources, func(rp ResourcePlan) bool { return rp.Ref == r })
		}
		if changes(ref(variable.SecretKind, "BLOG_PASSWORD")) {
			t.Error("a compromise sets a new password on a user an app brought")
		}
		if !changes(ref(variable.SecretKind, "SHOP_PASSWORD")) {
			t.Error("a compromise keeps the MySQL user's password")
		}
	})
}

func TestCompromisedCacheReaderRotatesOnTheDatabaseServer(t *testing.T) {
	for _, engine := range []resourcev1.LinkEngine{resourcev1.LinkEngine_LINK_ENGINE_REDIS, resourcev1.LinkEngine_LINK_ENGINE_VALKEY} {
		t.Run(engineName(engine), func(t *testing.T) {
			x := acrossServers(t, store.SQLite, engine, "10.112.16.10")
			apply(t, x.e, propose(t, x.e, "Scale the cache reader across servers", linkedWeb(x.env, 2)))
			secret := resource.Ref{Kind: variable.SecretKind, Scope: x.dataEnv, Name: "WEB_DATABASE_PASSWORD"}
			user := resource.Ref{Kind: database.UserKind, Scope: x.dataEnv, Name: "web"}
			for _, supported := range []bool{true, false} {
				x.e.SetCacheSessionRevocation(func(string) bool { return supported })
				p := removeServer(t, x.e, RemoveServer{Server: "srv_B", Compromised: true})
				want := "every session it has open ends"
				if !supported {
					want = "the sessions it has open keep running until they close"
				}
				rotates := slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool {
					return r.Ref == user && slices.Equal(r.Servers, []string{"srv_A"}) &&
						slices.ContainsFunc(r.Changes, func(c resource.Change) bool { return c.Path == "ends_sessions" && c.To == "true" })
				})
				if !hasNote(p, "link_new_password", want) || !plans(p, secret) || !rotates {
					t.Fatalf("the compromised reader didn't plan a password rotation at the cache: %+v", p.Notes)
				}
			}
		})
	}
}
