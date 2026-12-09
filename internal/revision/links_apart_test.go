// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// linkedFleet is three servers with db on srv_A, keeping its data there, and web
// beside it, reading db through a link that holds the need's name, as one made on
// one server does.
func linkedFleet(t *testing.T, b store.Backend) (*Engine, *store.DB, string) {
	t.Helper()
	e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.6, "srv_C": 0.4})
	e.kinds = e.kinds.With(link.Type{})
	e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
	env := production(t, db)
	data := named("db", env, "postgres:17", "srv_A")
	data.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
	web := linkedWeb(env, 1)
	apply(t, e, propose(t, e, "Run db and web, linked", data, web,
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"}},
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_ADDRESS"}, Spec: &resourcev1.Variable{Value: "db:5432"}},
		Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
			Label: "Database", Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Accepts: []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
			Sets: []*resourcev1.LinkSet{
				{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST},
				{Name: "DB_ADDRESS", Part: resourcev1.LinkPart_LINK_PART_ADDRESS},
			},
		}},
	))
	if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A"}) {
		t.Fatalf("web runs on %v, not beside db", got)
	}
	return e, db, env
}

// valuesOf are the link's private name and the values it sets.
func valuesOf(t *testing.T, db *store.DB, env string) (name, host, address string) {
	t.Helper()
	read := func(tx *store.Tx, kind resource.Kind, n string, into proto.Message) {
		r, err := tx.GetResource(t.Context(), string(kind), env, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := proto.Unmarshal(r.Spec, into); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		l, h, a := &resourcev1.Link{}, &resourcev1.Variable{}, &resourcev1.Variable{}
		read(tx, link.Kind, "db", l)
		read(tx, variable.VariableKind, "DB_HOST", h)
		read(tx, variable.VariableKind, "DB_ADDRESS", a)
		name, host, address = l.GetPrivateName(), h.GetValue(), a.GetValue()
		return nil
	})
	return name, host, address
}

// Ends that come apart (ADR 0134): a scale that puts a replica of web where db
// doesn't run gives the link db's private name in the same plan, writes its values
// again and restarts web, and says why; once it has the name, a scale back keeps
// it and changes nothing of the link. On SQLite and Postgres.
func TestAScaleThatPartsALinkGivesItThePrivateName(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env := linkedFleet(t, b)
		const private = "db.production.dockwell.internal"
		p := propose(t, e, "Run web on 2", linkedWeb(env, 2))
		want := "web runs on srv_B, where db doesn't, so its link db takes db's private name, " + private + ", and web restarts with it"
		if got := noteOf(p, "link_apart"); got != want {
			t.Errorf("the plan says\n%q\nwant\n%q", got, want)
		}
		if !plans(p, resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}) || !plans(p, resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}) {
			t.Fatalf("the plan doesn't write the link again: %+v", p.Resources)
		}
		if st := p.step("srv_A", scaled(env, 1, "").Ref); st == nil || st.Action != resource.ActionReplace {
			t.Errorf("web beside db doesn't restart with its new values: %+v", st)
		}
		apply(t, e, p)
		if name, host, address := valuesOf(t, db, env); name != private || host != private || address != private+":5432" {
			t.Fatalf("after the scale the link holds %q, %q and %q", name, host, address)
		}

		// Back to one, and up again: the link keeps the name, and no plan writes it.
		for _, n := range []int32{1, 2} {
			p := propose(t, e, "Scale web", linkedWeb(env, n))
			if noteOf(p, "link_apart") != "" || plans(p, resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}) {
				t.Errorf("scaling to %d writes the link again: %+v", n, p.Notes)
			}
			apply(t, e, p)
		}
		if name, host, _ := valuesOf(t, db, env); name != private || host != private {
			t.Errorf("the link lost its name: %q, %q", name, host)
		}
	})
}

// A drain that moves web off db's server gives the link the private name in the
// drain's own plan, and the undo that brings web back keeps it.
func TestADrainThatPartsALinkGivesItThePrivateName(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env := linkedFleet(t, b)
		const private = "db.production.dockwell.internal"
		p, err := e.Drain(t.Context(), []string{"srv_A"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if got := noteOf(p, "link_apart"); !strings.HasPrefix(got, "web runs on srv_B, where db doesn't, so its link db takes db's private name") {
			t.Errorf("the drain says %q (%+v)", got, p.Notes)
		}
		apply(t, e, p)
		if got := placedOn(t, db, scaled(env, 1, "").Ref); !slices.Equal(got, []string{"srv_B"}) {
			t.Fatalf("after the drain web runs on %v", got)
		}
		if name, host, address := valuesOf(t, db, env); name != private || host != private || address != private+":5432" {
			t.Fatalf("after the drain the link holds %q, %q and %q", name, host, address)
		}

		// The undo puts web back beside db and the link as it was, which reaches
		// db there by the need's name, as before the drain.
		undo, err := e.Undo(t.Context(), p.Change, By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, undo)
		if got := placedOn(t, db, scaled(env, 1, "").Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Fatalf("after the undo web runs on %v", got)
		}
		if name, host, _ := valuesOf(t, db, env); name != "" || host != "db" {
			t.Errorf("after the undo the link holds %q with %q", name, host)
		}
	})
}

// A link whose values hold something other than the need's name, such as an
// address a person wrote, is left as it is.
func TestAPartedLinkWithAnAddressIsLeftAlone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env := linkedFleet(t, b)
		apply(t, e, propose(t, e, "Point DB_HOST at an address", Edit{
			Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "10.0.0.5"},
		}))
		p := propose(t, e, "Run web on 2", linkedWeb(env, 2))
		if noteOf(p, "link_apart") != "" || plans(p, resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}) {
			t.Errorf("a link holding an address was rewritten: %+v", p.Notes)
		}
		if name, host, _ := valuesOf(t, db, env); name != "" || host != "10.0.0.5" {
			t.Errorf("the link holds %q with %q", name, host)
		}
	})
}

// plans says the plan changes ref.
func plans(p *Plan, ref resource.Ref) bool {
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.Ref == ref && r.Action != resource.ActionNone })
}

// linkedWeb is web asking for replicas, with the values it reads through the link.
func linkedWeb(env string, replicas int32) Edit {
	ed := scaled(env, replicas, "")
	ed.Spec.(*resourcev1.Service).Variables = map[string]string{"DB_HOST": "DB_HOST", "DB_ADDRESS": "DB_ADDRESS"}
	return ed
}

// acrossFleet is linkedFleet with db in another environment, data, of the same
// project, and the link meeting it there, of engine.
func acrossFleet(t *testing.T, b store.Backend, engine resourcev1.LinkEngine, address string) (e *Engine, db *store.DB, env, dataEnv, projectName string) {
	t.Helper()
	a := acrossServers(t, b, engine, address)
	return a.e, a.db, a.env, a.dataEnv, a.projectName
}

// across is acrossFleet's install, with its servers, to take one offline.
type across struct {
	e                         *Engine
	f                         fleet
	db                        *store.DB
	env, dataEnv, projectName string
}

func acrossServers(t *testing.T, b store.Backend, engine resourcev1.LinkEngine, address string) across {
	t.Helper()
	e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.6, "srv_C": 0.4})
	e.kinds = e.kinds.With(link.Type{}, &network.Driver{}, &database.UserDriver{})
	e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
	withNetworks(f)
	e.SetMeshPeerPath(func(string, string) bool { return true })
	e.SetMeshAddress(func(server, _, service string) string {
		if server == "srv_A" && service == "db" {
			return address
		}
		return ""
	})
	project, production, err := tree(t, db).Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	env, projectName, dataEnv := production.ID, project.Name, ""
	apply(t, e, propose(t, e, "Add data", environment(project.ID, "data")))
	for _, x := range tree(t, db).Projects {
		for _, en := range x.Environments {
			if en.Name == "data" {
				dataEnv = en.ID
			}
		}
	}
	var image string
	switch engine {
	case resourcev1.LinkEngine_LINK_ENGINE_MYSQL:
		image = "mysql:8.4"
	case resourcev1.LinkEngine_LINK_ENGINE_MONGODB:
		image = "mongo:8"
	case resourcev1.LinkEngine_LINK_ENGINE_REDIS:
		image = "redis:6.2"
	case resourcev1.LinkEngine_LINK_ENGINE_VALKEY:
		image = "valkey/valkey:9"
	default:
		image = "postgres:17"
	}
	data := named("db", dataEnv, image, "srv_A")
	data.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
	dedicated := engine == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE
	var user string
	edits := []Edit{data}
	if dedicated || database.CacheLink(engine) {
		agent := f["srv_A"].agent.(asServer)
		local := agent.Agent.(resource.Local)
		userDriver := fakeKindDriver{Type: &database.UserDriver{}, state: map[resource.Ref]proto.Message{}}
		local.Drivers = local.Drivers.With(userDriver)
		agent.Agent = local
		agent.kinds = agent.kinds.With(userDriver)
		f["srv_A"].agent = agent
		app := data.Spec.(*resourcev1.Service)
		if dedicated {
			app.GetApp().Image = "clickhouse:25.8"
			app.Secrets = map[string]string{"CLICKHOUSE_PASSWORD": "CLICKHOUSE_ROOT_PASSWORD"}
			edits = append(edits, Edit{Ref: resource.Ref{Kind: variable.SecretKind, Scope: dataEnv, Name: "CLICKHOUSE_ROOT_PASSWORD"}, Spec: &resourcev1.Secret{Value: "admin-password"}})
		} else {
			app.GetApp().Command = []string{"--requirepass", "admin-password", "--port", "6380"}
		}
		user = "web"
		account := &resourcev1.DatabaseUser{Service: "db", Password: "WEB_DATABASE_PASSWORD"}
		if database.CacheLink(engine) {
			account.Shared, account.KeyPrefix = true, "web:"
		}
		edits = append(edits,
			Edit{Ref: resource.Ref{Kind: variable.SecretKind, Scope: dataEnv, Name: "WEB_DATABASE_PASSWORD"}, Spec: &resourcev1.Secret{Value: "password"}},
			Edit{Ref: resource.Ref{Kind: database.UserKind, Scope: dataEnv, Name: user}, Spec: account, Servers: []string{"srv_A"}},
		)
	}
	apply(t, e, propose(t, e, "Run db", edits...))
	port := "5432"
	if database.CacheLink(engine) {
		port = "6380"
	}
	apply(t, e, propose(t, e, "Run web, linked to db in data", linkedWeb(env, 1),
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"}},
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_ADDRESS"}, Spec: &resourcev1.Variable{Value: "db:" + port}},
		Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
			Label: "Database", Service: "db", MeetsEnvironment: dataEnv, Engine: engine,
			DedicatedUser: dedicated, User: user, DatabaseName: user,
			Accepts: []*resourcev1.LinkAccept{{Engine: engine}},
			Sets: []*resourcev1.LinkSet{
				{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST},
				{Name: "DB_ADDRESS", Part: resourcev1.LinkPart_LINK_PART_ADDRESS},
			},
		}},
	))
	return across{e: e, f: f, db: db, env: env, dataEnv: dataEnv, projectName: projectName}
}

// Across environments, the plan that parts a PostgreSQL link pins the database at
// the address its server reports it serving at, which the path follows, and gives
// the link the name that reaches it from another environment. One the private
// network doesn't carry, or whose address isn't known yet, keeps the reader beside
// it, and says why; a person placing the app themselves is refused the same.
func TestALinkAcrossEnvironmentsThatPartsIsPinnedAndNamed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env, dataEnv, projectName := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "10.112.16.10")
		private := mesh.LinkedDNSName("db", "data", projectName)
		p := propose(t, e, "Run web on 2", linkedWeb(env, 2))
		if got := noteOf(p, "link_apart"); !strings.Contains(got, "takes db's private name, "+private) {
			t.Errorf("the plan says %q", got)
		}
		dbRef := resource.Ref{Kind: serviceKind, Scope: dataEnv, Name: "db"}
		if !plans(p, dbRef) {
			t.Errorf("the plan doesn't pin db: %+v", p.Resources)
		}
		// web's step on srv_B starts it only once the path is held at both ends;
		// beside db, on srv_A, it reaches db on the link network, and waits for
		// nothing (ADR 0134).
		webRef := linkedWeb(env, 1).Ref
		if st := p.step("srv_B", webRef); st == nil || !slices.Equal(st.PortPaths, []string{env + "/db"}) {
			t.Errorf("web's step on srv_B waits for %+v", st)
		}
		if st := p.step("srv_A", webRef); st == nil || len(st.PortPaths) != 0 {
			t.Errorf("web's step beside db waits for %+v", st)
		}
		if got := noteOf(p, "port_path_wait"); got != "web starts on srv_B once the private network holds the path of its link db at both ends. One that doesn't reach its database within 30 s of starting fails its step, and the change rolls back" {
			t.Errorf("the plan says %q", got)
		}
		// Beside db, on srv_A, web joins the link network made there, where db
		// answers to the same private name (the review's H2).
		if got := noteOf(p, "link_together"); got != "web runs on srv_A beside db, so it reaches db there on the link network db-link, by the same private name" {
			t.Errorf("the plan says %q", got)
		}
		apply(t, e, p)
		nw, on := networkOf(t, db, env)
		if nw == nil || !slices.Equal(on, []string{"srv_A"}) || len(nw.GetMembers()) != 1 || nw.GetMembers()[0].GetAlias() != private || !nw.GetInternal() {
			t.Errorf("the link network: %v on %v", nw, on)
		}
		if name, host, _ := valuesOf(t, db, env); name != private || host != private {
			t.Errorf("the link holds %q with %q", name, host)
		}
		_ = db.View(t.Context(), func(tx *store.Tx) error {
			r, err := tx.GetResource(t.Context(), string(serviceKind), dataEnv, "db")
			if err != nil {
				t.Fatal(err)
			}
			msg, err := e.decode(t.Context(), tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				t.Fatal(err)
			}
			if got := msg.(*resourcev1.Service).GetApp().GetPostgresPrimaryAddress(); got != "10.112.16.10" {
				t.Errorf("db is pinned at %q", got)
			}
			return nil
		})
	})
}

func TestSliceTwoScaleWaitsForTheDatabasePorts(t *testing.T) {
	for _, tc := range []struct {
		engine resourcev1.LinkEngine
		image  string
		ports  []string
	}{
		{resourcev1.LinkEngine_LINK_ENGINE_MYSQL, "mysql:8.4", []string{"db"}},
		{resourcev1.LinkEngine_LINK_ENGINE_MARIADB, "mariadb:11.4", []string{"db"}},
		{resourcev1.LinkEngine_LINK_ENGINE_MONGODB, "mongo:8.0", []string{"db"}},
		{resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE, "clickhouse:25.8", []string{"db", "db:9000"}},
	} {
		t.Run(tc.engine.String(), func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				x := acrossServers(t, b, tc.engine, "10.112.16.10")
				if tc.engine != resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE {
					db := named("db", x.dataEnv, tc.image, "srv_A")
					db.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
					apply(t, x.e, propose(t, x.e, "Run the database engine", db))
				}
				web := linkedWeb(x.env, 2)
				plan := propose(t, x.e, "Scale the reader", web)
				want := make([]string, len(tc.ports))
				for i, port := range tc.ports {
					want[i] = x.env + "/" + port
				}
				if st := plan.step("srv_B", web.Ref); st == nil || !slices.Equal(st.PortPaths, want) {
					t.Fatalf("reader waits for %+v, want %v", st, want)
				}
				if tc.engine == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE {
					apply(t, x.e, plan)
					beside := linkedWeb(x.env, 1)
					beside.Spec = webSpec(t, x.e, x.db, x.env)
					beside.Spec.(*resourcev1.Service).Placement = nil
					beside.SetsPlacement, beside.Servers = true, []string{"srv_A"}
					apply(t, x.e, propose(t, x.e, "Run web beside db", beside))
					parted := propose(t, x.e, "Scale the reader away again", web)
					if noteOf(parted, "clickhouse_link_password") == "" {
						t.Fatal("the existing dedicated link should disclose how ClickHouse sends the password again")
					}
				}
			})
		})
	}
}

func TestALinkAcrossEnvironmentsTheNetworkDoesntCarryKeepsItsReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env, data, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_REDIS, "10.112.16.10")
		service := webSpecOf(t, e, db, data, "db")
		service.GetApp().Command = append(service.GetApp().GetCommand(), "--cluster-enabled", "yes")
		ref := resource.Ref{Kind: serviceKind, Scope: data, Name: "db"}
		apply(t, e, propose(t, e, "Enable cache cluster mode before placing its reader", Edit{Ref: ref, Spec: service}))
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "srv_B is away from db, whose cache link can't be placed here", linkedWeb(env, 2))
		placed := linkedWeb(env, 1)
		placed.Spec.(*resourcev1.Service).Placement = nil
		placed.SetsPlacement, placed.Servers = true, []string{"srv_A", "srv_B"}
		refuseProposal(t, e, "Run web on srv_A and srv_B", ErrInvalid, "db uses cluster discovery. Choose a standalone Redis or Valkey", placed)
		// A drain of their server leaves web beside db, with a note of its own, not
		// one that asks for more servers (the review's L5).
		p, err := e.Drain(t.Context(), []string{"srv_A"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if got := noteOf(p, "drain_beside"); !strings.Contains(got, "Left on srv_A") || !strings.Contains(got, "Choose a standalone Redis or Valkey") || noteOf(p, "drain_stuck") != "" {
			t.Errorf("the drain says %+v", p.Notes)
		}
	})
}

func TestCacheLinksCheckTheReaderWhenTheyPartAgain(t *testing.T) {
	for _, engine := range []resourcev1.LinkEngine{resourcev1.LinkEngine_LINK_ENGINE_REDIS, resourcev1.LinkEngine_LINK_ENGINE_VALKEY} {
		t.Run(engineName(engine), func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				x := acrossServers(t, b, engine, "10.112.16.10")
				web := linkedWeb(x.env, 2)
				x.e.SetCacheSessionRevocation(func(s string) bool { return s != "srv_A" })
				refuseProposal(t, x.e, "Scale before updating the database agent", ErrInvalid, "The agent on srv_A can't end sessions", web)
				x.e.SetCacheSessionRevocation(func(s string) bool { return s == "srv_A" })
				for _, part := range []string{"first parting", "second parting"} {
					p := propose(t, x.e, part, web)
					st := p.step("srv_B", web.Ref)
					if st == nil || !slices.Equal(st.PortPaths, []string{x.env + "/db"}) || noteOf(p, "cache_link_password") == "" {
						t.Fatalf("%s doesn't check the cache port and disclose authentication: %+v, %+v", part, st, p.Notes)
					}
					apply(t, x.e, p)
					name, host, address := valuesOf(t, x.db, x.env)
					if want := mesh.LinkedDNSName("db", "data", x.projectName); name != want || host != want || address != want+":6380" {
						t.Fatalf("rewritten values: %q, %q, %q", name, host, address)
					}
					db := webSpecOf(t, x.e, x.db, x.dataEnv, "db")
					db.GetApp().Command = []string{"--sentinel"}
					ref := resource.Ref{Kind: serviceKind, Scope: x.dataEnv, Name: "db"}
					refuseProposal(t, x.e, "Enable Sentinel with a remote reader", ErrInvalid, "Run web beside db or disconnect it", Edit{Ref: ref, Spec: db})
					beside := linkedWeb(x.env, 1)
					beside.Spec = webSpec(t, x.e, x.db, x.env)
					beside.Spec.(*resourcev1.Service).Placement = nil
					beside.SetsPlacement, beside.Servers = true, []string{"srv_A"}
					apply(t, x.e, propose(t, x.e, "Bring both ends together", beside))
				}
			})
		})
	}
}

func TestRemoteCacheLinkLoginEditsAcrossEnvironments(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		const engine = resourcev1.LinkEngine_LINK_ENGINE_REDIS
		x := acrossServers(t, b, engine, "10.112.16.10")
		for _, u := range []struct{ name, prefix string }{{"wide", ""}, {"other", "other:"}} {
			apply(t, x.e, propose(t, x.e, "Make another cache login",
				secretEdit(x.dataEnv, "OTHER_PASSWORD", "another-password"), Edit{
					Ref: resource.Ref{Kind: database.UserKind, Scope: x.dataEnv, Name: u.name}, Servers: []string{"srv_A"},
					Spec: &resourcev1.DatabaseUser{Service: "db", Password: "OTHER_PASSWORD", Shared: u.prefix != "", KeyPrefix: u.prefix},
				},
			))
		}
		apply(t, x.e, propose(t, x.e, "Run web on two servers", linkedWeb(x.env, 2)))
		ref := resource.Ref{Kind: link.Kind, Scope: x.env, Name: "db"}
		var current *resourcev1.Link
		if err := x.db.View(t.Context(), func(tx *store.Tx) error {
			got, err := x.e.specAfter(t.Context(), tx, nil, ref)
			current, _ = got.(*resourcev1.Link)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, user string
			engine     resourcev1.LinkEngine
		}{
			{"wide user", "wide", engine},
			{"implicit default", "", engine},
			{"explicit default", "default", engine},
			{"default with a different declared engine", "", resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL},
		} {
			t.Run(tc.name, func(t *testing.T) {
				edit := proto.CloneOf(current)
				edit.User, edit.Engine = tc.user, tc.engine
				edit.Accepts[0].Engine = tc.engine
				refuseProposal(t, x.e, "Change the cache login", ErrInvalid, "Reconnect the app with its own prefixed user", Edit{Ref: ref, Spec: edit})
			})
		}
		login := proto.CloneOf(current)
		login.User = "other"
		p := propose(t, x.e, "Switch to a different scoped login", Edit{Ref: ref, Spec: login})
		if !hasNote(p, "cache_link_password", "clear text") {
			t.Fatalf("the link edit did not disclose the app password: %+v", p.Notes)
		}
		apply(t, x.e, p)
	})
}

func TestCacheReaderPlacementWithinOneEnvironment(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, image := range []string{"redis:7", "valkey/valkey:8"} {
			t.Run(image, func(t *testing.T) {
				e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.6, "srv_C": 0.4})
				e.kinds = e.kinds.With(link.Type{})
				e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
				e.SetMeshPeerPath(func(string, string) bool { return true })
				e.SetMeshAddress(func(string, string, string) string { return "10.112.0.10" })
				e.SetCacheSessionRevocation(func(string) bool { return false })
				env := production(t, db)
				cache := named("db", env, image, "srv_A")
				cache.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
				engine := resourcev1.LinkEngine(database.Recognise(image).Kind)
				web := linkedWeb(env, 2)
				ref := resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}
				apply(t, e, propose(t, e, "Start web beside its own cache", cache, linkedWeb(env, 1),
					Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"}},
					Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_ADDRESS"}, Spec: &resourcev1.Variable{Value: "db:6379"}},
					Edit{Ref: ref, Spec: &resourcev1.Link{
						Label: "Cache", Service: "db", Engine: engine,
						Accepts: []*resourcev1.LinkAccept{{Engine: engine}},
						Sets:    []*resourcev1.LinkSet{{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST}},
					}},
				))
				p := propose(t, e, "Scale web to two", web)
				if noteOf(p, "link_apart") == "" || !hasNote(p, "cache_admin_link_password", "administrator password for db") {
					t.Fatalf("the scale did not rename and disclose the link: %+v", p.Notes)
				}
				apply(t, e, p)
				var login *resourcev1.Link
				if err := db.View(t.Context(), func(tx *store.Tx) error {
					got, err := e.specAfter(t.Context(), tx, nil, ref)
					login, _ = got.(*resourcev1.Link)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				namedLogin := proto.CloneOf(login)
				namedLogin.User = "reader"
				namedPlan := propose(t, e, "Switch to the reader's cache login", Edit{Ref: ref, Spec: namedLogin})
				if !hasNote(namedPlan, "cache_link_password", "clear text") {
					t.Fatalf("the link edit did not disclose the reader's password: %+v", namedPlan.Notes)
				}
				apply(t, e, namedPlan)
				login.User = "default"
				edit := propose(t, e, "Switch to the default cache login", Edit{Ref: ref, Spec: login})
				if !hasNote(edit, "cache_admin_link_password", "administrator password for db crosses each server's bridge in clear text") {
					t.Fatalf("the link edit did not disclose the cache administrator password: %+v", edit.Notes)
				}
				apply(t, e, edit)
				removal := removeServer(t, e, RemoveServer{Server: "srv_B", Compromised: true})
				if !hasNote(removal, "cache_admin_password_stays", "administrator password for db") {
					t.Fatalf("the compromise did not disclose the unchanged password: %+v", removal.Notes)
				}
				e.SetSameEnvironmentPortChecks(func(string) bool { return false })
				p, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
				if err != nil {
					t.Fatal(err)
				}
				if p.step("srv_C", web.Ref) == nil || !hasNote(p, "cache_admin_link_password", "administrator password for db") {
					t.Fatalf("the drain did not place the previously remote reader: %+v", p.Notes)
				}
				enabled := true
				policy, err := e.PlanLossPolicy(t.Context(), serviceID(t, db, web.Ref), "", &enabled, 0, restoreBy())
				if err != nil {
					t.Fatal(err)
				}
				apply(t, e, policy)
				f["srv_B"].online.Store(false)
				now := time.Now()
				useLossClock(e, f, map[string]time.Time{"srv_B": now.Add(-10 * time.Minute)}, now)
				for range 3 {
					if err := e.checkFleetLoss(t.Context(), now.Add(-time.Hour)); err != nil {
						t.Fatal(err)
					}
					e.Wait()
				}
				if got := placedOn(t, db, web.Ref); !slices.Equal(got, []string{"srv_A", "srv_C"}) {
					t.Fatalf("the recovery placed web on %v", got)
				}
			})
		}
	})
}

func TestCacheReaderAcrossEnvironmentsNeedsAManagedPrefix(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		x := acrossServers(t, b, resourcev1.LinkEngine_LINK_ENGINE_REDIS, "10.112.16.10")
		ref := resource.Ref{Kind: database.UserKind, Scope: x.dataEnv, Name: "web"}
		for _, user := range []*resourcev1.DatabaseUser{
			{Service: "db", Password: "WEB_DATABASE_PASSWORD", Shared: true, EndsApart: true},
			{Service: "db", Password: "WEB_DATABASE_PASSWORD", TakenOn: true},
		} {
			ed := Edit{Ref: ref, Spec: user, Servers: []string{"srv_A"}}
			refuseProposal(t, x.e, "Scale with an unscoped or taken-on cache user", ErrInvalid, "needs a dedicated cache user limited to a key prefix", ed, linkedWeb(x.env, 2))
		}
	})
}

// A server whose agent can't keep a port path takes no reader of a link across
// environments, at either end (the review's H4): the scheduler leaves it out with
// its own reason and fix, and a placement that names it is refused with Connect's
// words, so no step ever waits on a path such an agent would never hold.
func TestAnAgentThatCantKeepAPathTakesNoReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env, _, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "10.112.16.10")
		e.SetPortPathSupport(func(server string) bool { return server == "srv_A" })
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "srv_B is away from db, and the agent on srv_B can't keep a port path", linkedWeb(env, 2))
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "Update the agent on srv_B and srv_C", linkedWeb(env, 2))
		placed := linkedWeb(env, 1)
		placed.Spec.(*resourcev1.Service).Placement = nil
		placed.SetsPlacement, placed.Servers = true, []string{"srv_A", "srv_B"}
		refuseProposal(t, e, "Run web on srv_A and srv_B", ErrInvalid, "srv_B's agent can't keep this link's path, so web would lose db. Update the agent on srv_B, or run web beside db", placed)
		// The database's own agent: no server away from it takes a reader.
		e.SetPortPathSupport(func(server string) bool { return server != "srv_A" })
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "srv_B is away from db, and the agent on srv_A can't keep a port path", linkedWeb(env, 2))
		// A move of the database to a server whose agent can't keep the path its
		// reader then needs is refused the same way.
		e.SetPortPathSupport(func(server string) bool { return server != "srv_B" })
		_ = db.View(t.Context(), func(tx *store.Tx) error {
			row, err := tx.GetResource(t.Context(), string(linkKind), env, "db")
			if err != nil {
				t.Fatal(err)
			}
			l := &resourcev1.Link{}
			if err := proto.Unmarshal(row.Spec, l); err != nil {
				t.Fatal(err)
			}
			readers, err := remoteLinkReaders(t.Context(), tx, &row, l, "srv_B", "")
			if err != nil {
				return err
			}
			if err := e.readersReach(t.Context(), tx, l, readers, "srv_B", "db", true); !errors.Is(err, ErrInvalid) ||
				!strings.Contains(err.Error(), "srv_B's agent can't keep this link's path, so web would lose db. Update the agent on srv_B") {
				t.Errorf("moving db to srv_B: %v", err)
			}
			return nil
		})
		// With both agents current, the reader goes.
		e.SetPortPathSupport(nil)
		if p := propose(t, e, "Run web on 2", linkedWeb(env, 2)); noteOf(p, "port_path_wait") == "" {
			t.Errorf("with agents that keep paths, the plan says %+v", p.Notes)
		}
	})
}

// Within one environment too, a reader goes away from its database only where the
// mesh answers the database's private name, which its server reports as it serves
// on the environment's bridge: one deployed before the private network, or on
// networks of its own, isn't answered elsewhere (the review's L7).
func TestALinkWithinAnEnvironmentWaitsForItsDatabasesAddress(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, env := linkedFleet(t, b)
		e.SetMeshPeerPath(func(string, string) bool { return true })
		e.SetMeshAddress(func(string, string, string) string { return "" })
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "srv_B is away from db, whose address srv_A hasn't reported yet", linkedWeb(env, 2))
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "Try again in a minute, or open the private network to repair its paths", linkedWeb(env, 2))
		e.SetMeshAddress(func(server, _, service string) string {
			if server == "srv_A" && service == "db" {
				return "10.112.0.10"
			}
			return ""
		})
		if p := propose(t, e, "Run web on 2", linkedWeb(env, 2)); noteOf(p, "link_apart") == "" {
			t.Errorf("with db's address known, the plan says %+v", p.Notes)
		}
	})
}

func TestALinkAcrossEnvironmentsWithNoAddressYetKeepsItsReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, env, _, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "")
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "srv_B is away from db, whose address srv_A hasn't reported yet", linkedWeb(env, 2))
	})
}

// The link network on the database's own server answers to the private name once
// the link takes it, so a reader there reaches it by the same name.
func TestTheLinkNetworkTakesThePrivateName(t *testing.T) {
	nw := &resourcev1.Network{Internal: true, Members: []*resourcev1.NetworkMember{
		{Environment: "env_DATA", Service: "db", Alias: "db"},
		{Environment: "env_DATA", Service: "cache", Alias: "cache"},
	}}
	next, changed := aliasAs(nw, resource.Ref{Kind: serviceKind, Scope: "env_DATA", Name: "db"}, "db.production.data.dockwell.internal")
	if !changed || next.GetMembers()[0].GetAlias() != "db.production.data.dockwell.internal" || next.GetMembers()[1].GetAlias() != "cache" || nw.GetMembers()[0].GetAlias() != "db" {
		t.Fatalf("the network: %v, from %v", next, nw)
	}
	if _, changed := aliasAs(next, resource.Ref{Kind: serviceKind, Scope: "env_DATA", Name: "db"}, "db.production.data.dockwell.internal"); changed {
		t.Error("a network answering to the name already changes again")
	}
}

// urlFleet is linkedFleet with a link that sets only a URL, made from DB_HOST, as a
// catalog need that asks for a URL alone makes it (the review's H1): web reads the
// URL, never DB_HOST itself.
func urlFleet(t *testing.T, b store.Backend) (*Engine, fleet, *store.DB, string) {
	t.Helper()
	e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
	e.kinds = e.kinds.With(link.Type{})
	e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
	env := production(t, db)
	data := named("db", env, "postgres:17", "srv_A")
	data.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
	apply(t, e, propose(t, e, "Run db and web, linked by a URL", data, urlWeb(env, 1),
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"}},
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"}, Spec: &resourcev1.Variable{From: &resourcev1.ValueFrom{
			Source: &resourcev1.ValueFrom_Template{Template: &resourcev1.ValueTemplate{
				Text: "postgres://${DB_HOST}:5432/app", Names: []*resourcev1.TemplateName{{Name: "DB_HOST"}},
			}},
		}}},
		Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
			Label: "Database", Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Accepts: []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
			Sets:    []*resourcev1.LinkSet{{Name: "DB_URL", Part: resourcev1.LinkPart_LINK_PART_URL, Template: "postgres://{host}:5432/app"}},
		}},
	))
	return e, f, db, env
}

// urlWeb is web asking for replicas, reading the link's URL alone.
func urlWeb(env string, replicas int32) Edit {
	ed := scaled(env, replicas, "")
	ed.Spec.(*resourcev1.Service).Variables = map[string]string{"DATABASE_URL": "DB_URL"}
	return ed
}

// hostOf is what DB_HOST and the link hold now.
func hostOf(t *testing.T, db *store.DB, env string) (name, host string) {
	t.Helper()
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		for _, x := range []struct {
			kind resource.Kind
			n    string
			into proto.Message
		}{{link.Kind, "db", &resourcev1.Link{}}, {variable.VariableKind, "DB_HOST", &resourcev1.Variable{}}} {
			r, err := tx.GetResource(t.Context(), string(x.kind), env, x.n)
			if err != nil {
				t.Fatal(err)
			}
			if err := proto.Unmarshal(r.Spec, x.into); err != nil {
				t.Fatal(err)
			}
			switch v := x.into.(type) {
			case *resourcev1.Link:
				name = v.GetPrivateName()
			case *resourcev1.Variable:
				host = v.GetValue()
			}
		}
		return nil
	})
	return name, host
}

// A URL's user and database name keep what they hold when its ends part, though
// they hold the database service's name, as an imported app's postgres does: only
// the host takes the private name, wherever the URL writes it (the re-check's R3,
// the third check's C2).
func TestAPartedURLChangesOnlyItsHost(t *testing.T) {
	for _, c := range []struct {
		name, set, text string
	}{
		{"in_its_authority", "postgres://{user}@{host}:5432/{database}", "postgres://${DB_USER}@${DB_HOST}:5432/${DB_NAME}"},
		{"as_a_host_parameter", "postgresql:///{database}?user={user}&host={host}", "postgresql:///${DB_NAME}?user=${DB_USER}&host=${DB_HOST}"},
		{"as_a_host_parameter_the_set_doesnt_place", "", "postgresql:///${DB_NAME}?user=${DB_USER}&host=${DB_HOST}"},
		// Only the set's template places the host in a string a URL's shape doesn't
		// read (the fourth check's D4).
		{"postgres_pdo", "", "pgsql:host=${DB_HOST};dbname=${DB_NAME};user=${DB_USER}"},
		{"connector_net", "", "Data Source=${DB_HOST};Initial Catalog=${DB_NAME};User ID=${DB_USER}"},
		{"where_the_set_places_it", "Server={host};Database={database};User Id={user}", "Server=${DB_HOST};Database=${DB_NAME};User Id=${DB_USER}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				e, db, env := postgresByURL(t, b, c.set, c.text)
				apply(t, e, propose(t, e, "Run web on 2", urlWeb(env, 2)))
				for name, want := range map[string]string{"DB_HOST": "postgres.production.dockwell.internal", "DB_USER": "postgres", "DB_NAME": "postgres"} {
					if got := variableOf(t, db, env, name); got != want {
						t.Errorf("%s holds %q, want %q", name, got, want)
					}
				}
			})
		})
	}
}

// A URL whose template writes its host itself has no name to give the private
// name: its reader stays beside its database, with why, and nothing in it is
// rewritten (the fourth check's D3).
func TestAURLWithItsHostInItsTemplateKeepsItsReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env := postgresByURL(t, b, "", "postgres://postgres:5432/${DB_NAME}")
		refuseProposal(t, e, "Run web on 2", ErrInvalid,
			"web on srv_B couldn't reach postgres: its link db writes its host into the template of DB_URL, not from its parts, which only srv_A answers. Keep web on srv_A", urlWeb(env, 2))
		if got := variableOf(t, db, env, "DB_NAME"); got != "postgres" {
			t.Errorf("DB_NAME holds %q", got)
		}
	})
}

// postgresByURL is web on srv_A reading postgres, beside it, through a link that
// sets DB_URL from text, its user, database and host each named postgres.
func postgresByURL(t *testing.T, b store.Backend, set, text string) (*Engine, *store.DB, string) {
	t.Helper()
	return databaseByURL(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "postgres:17", set, text)
}

func databaseByURL(t *testing.T, b store.Backend, engine resourcev1.LinkEngine, image, set, text string) (*Engine, *store.DB, string) {
	t.Helper()
	e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.8, "srv_B": 0.5, "srv_C": 0.2})
	e.kinds = e.kinds.With(link.Type{})
	e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
	env := production(t, db)
	e.SetMeshAddress(func(server, _, service string) string {
		if server == "srv_A" && service == "postgres" {
			return "10.112.16.10"
		}
		return ""
	})
	data := named("postgres", env, image, "srv_A")
	data.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
	value := func(name, v string) Edit {
		return Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: name}, Spec: &resourcev1.Variable{Value: v}}
	}
	var names []*resourcev1.TemplateName
	for _, n := range []string{"DB_USER", "DB_HOST", "DB_NAME"} {
		if strings.Contains(text, "${"+n+"}") {
			names = append(names, &resourcev1.TemplateName{Name: n})
		}
	}
	apply(t, e, propose(t, e, "Run postgres and web, linked by a URL", data, urlWeb(env, 1),
		value("DB_HOST", "postgres"), value("DB_USER", "postgres"), value("DB_NAME", "postgres"),
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"}, Spec: &resourcev1.Variable{From: &resourcev1.ValueFrom{
			Source: &resourcev1.ValueFrom_Template{Template: &resourcev1.ValueTemplate{Text: text, Names: names}},
		}}},
		Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
			Label: "Database", Service: "postgres", Engine: engine,
			Accepts: []*resourcev1.LinkAccept{{Engine: engine}},
			Sets:    []*resourcev1.LinkSet{{Name: "DB_URL", Part: resourcev1.LinkPart_LINK_PART_URL, Template: set}},
		}},
	))
	return e, db, env
}

// variableOf is what a variable holds now.
func variableOf(t *testing.T, db *store.DB, env, name string) string {
	t.Helper()
	v := &resourcev1.Variable{}
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(variable.VariableKind), env, name)
		if err != nil {
			t.Fatal(err)
		}
		return proto.Unmarshal(r.Spec, v)
	})
	return v.GetValue()
}

func TestURLHostNames(t *testing.T) {
	for text, want := range map[string][]string{
		"postgres://${DB_USER}:${DB_PASSWORD}@${DB_HOST}:5432/${DB_NAME}": {"DB_HOST"},
		"postgres://${DB_USER}@${DB_ADDRESS}/${DB_NAME}?sslmode=disable":  {"DB_ADDRESS"},
		"mysql://app@${HOST}.${DOMAIN}:3306/app":                          {"HOST", "DOMAIN"},
		"postgres://u$$@[${V6}]:5432/db":                                  {"V6"},
		"${DB_HOST}:${DB_PORT}":                                           {"DB_HOST"},
		"postgres://db:5432/${DB_NAME}":                                   nil,
		"postgresql:///app?host=${DB_HOST}&port=5432":                     {"DB_HOST"},
		"postgresql:///${DB_NAME}?hostaddr=${DB_IP}&user=${DB_USER}":      {"DB_IP"},
		"host=${DB_HOST} port=5432 dbname=${DB_NAME}":                     {"DB_HOST"},
	} {
		if got := urlHostNames(text); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", text, got, want)
		}
	}
	// The link set's template, where it lines up, says which name is the host;
	// text a URL's shape can't place gives every name.
	names := []*resourcev1.TemplateName{{Name: "DB_USER"}, {Name: "DB_PASSWORD", Secret: true}, {Name: "DB_HOST"}, {Name: "DB_NAME"}}
	for _, c := range []struct {
		set, text string
		want      []string
	}{
		{"postgres://{user}:{password}@{host}:5432/{database}", "postgres://${DB_USER}:${DB_PASSWORD}@${DB_HOST}:5432/${DB_NAME}", []string{"DB_HOST"}},
		{"jdbc:postgresql://{host}/{database}?user={user}&password={password}", "jdbc:postgresql://${DB_HOST}/${DB_NAME}?user=${DB_USER}&password=${DB_PASSWORD}", []string{"DB_HOST"}},
		{"", "db=${DB_NAME} as ${DB_USER} at ${DB_HOST} with ${DB_PASSWORD}", nil},
		// {address} is the host and the port, as a need writes it (the fourth check's D4).
		{"postgres://{user}@{address}/{database}", "postgres://${DB_USER}@${DB_HOST}:${DB_PORT}/${DB_NAME}", []string{"DB_HOST"}},
		{"Server={host};Database={database};User Id={user}", "Server=${DB_HOST};Database=${DB_NAME};User Id=${DB_USER}", []string{"DB_HOST"}},
		// A host written into the template: no name holds it (D3).
		{"", "postgres://postgres:5432/${DB_NAME}", nil},
	} {
		if got := hostNamesOf(c.set, &resourcev1.ValueTemplate{Text: c.text, Names: names}); !slices.Equal(got, c.want) {
			t.Errorf("%q, %q: %v, want %v", c.set, c.text, got, c.want)
		}
	}
}

// A link that sets only a URL takes the private name too, in the host the URL is
// made from, on a scale, a drain and a recovery that part it (the review's H1).
func TestALinkThatSetsOnlyAURLTakesThePrivateName(t *testing.T) {
	const private = "db.production.dockwell.internal"
	t.Run("scale", func(t *testing.T) {
		storetest.Each(t, func(t *testing.T, b store.Backend) {
			e, _, db, env := urlFleet(t, b)
			p := propose(t, e, "Run web on 2", urlWeb(env, 2))
			if !strings.Contains(noteOf(p, "link_apart"), "takes db's private name, "+private) {
				t.Errorf("the plan says %q", noteOf(p, "link_apart"))
			}
			apply(t, e, p)
			if name, host := hostOf(t, db, env); name != private || host != private {
				t.Errorf("after the scale the link holds %q, DB_HOST %q", name, host)
			}
		})
	})
	t.Run("drain", func(t *testing.T) {
		storetest.Each(t, func(t *testing.T, b store.Backend) {
			e, _, db, env := urlFleet(t, b)
			p, err := e.Drain(t.Context(), []string{"srv_A"}, "", By{Actor: "usr_test"})
			if err != nil {
				t.Fatal(err)
			}
			apply(t, e, p)
			if name, host := hostOf(t, db, env); name != private || host != private {
				t.Errorf("after the drain the link holds %q, DB_HOST %q", name, host)
			}
		})
	})
	t.Run("recovery", func(t *testing.T) {
		storetest.Each(t, func(t *testing.T, b store.Backend) {
			e, f, db, env := urlFleet(t, b)
			ctx := t.Context()
			// web on srv_A and srv_B, from before its link was made: a recovery of
			// srv_B's replica puts it on srv_C, away from db.
			placed := urlWeb(env, 2)
			apply(t, e, propose(t, e, "Run web on 2", placed))
			apply(t, e, propose(t, e, "The link as made before", Edit{
				Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"},
			}, Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
				Label: "Database", Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
				Accepts: []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
				Sets:    []*resourcev1.LinkSet{{Name: "DB_URL", Part: resourcev1.LinkPart_LINK_PART_URL, Template: "postgres://{host}:5432/app"}},
			}}))
			if got := placedOn(t, db, placed.Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
				t.Fatalf("web runs on %v", got)
			}
			enable := true
			lp, err := e.PlanLossPolicy(ctx, "", "", &enable, 0, restoreBy())
			if err != nil {
				lp, err = e.PlanLossPolicy(ctx, serviceID(t, db, placed.Ref), "", &enable, 0, restoreBy())
			}
			if err != nil {
				t.Fatal(err)
			}
			apply(t, e, lp)
			f["srv_B"].online.Store(false)
			now := time.Now()
			seen := map[string]time.Time{"srv_B": now.Add(-10 * time.Minute)}
			useLossClock(e, f, seen, now)
			for range 3 {
				if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
				e.Wait()
			}
			if got := placedOn(t, db, placed.Ref); !slices.Contains(got, "srv_C") {
				t.Fatalf("the recovery put web on %v", got)
			}
			if name, host := hostOf(t, db, env); name != private || host != private {
				t.Errorf("after the recovery the link holds %q, DB_HOST %q", name, host)
			}
		})
	})
}

// Across environments a URL-only link takes the name that reaches the database
// from another environment, and the database's pin; a URL written whole, not from
// its parts, can't take it, so its reader stays beside the database, with why.
func TestALinkAcrossEnvironmentsThatSetsOnlyAURL(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env, dataEnv, projectName := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "10.112.16.10")
		private := mesh.LinkedDNSName("db", "data", projectName)
		apply(t, e, propose(t, e, "Link db by a URL alone", urlWeb(env, 1),
			Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"}, Spec: &resourcev1.Variable{From: &resourcev1.ValueFrom{
				Source: &resourcev1.ValueFrom_Template{Template: &resourcev1.ValueTemplate{
					Text: "postgres://${DB_HOST}:5432/app", Names: []*resourcev1.TemplateName{{Name: "DB_HOST"}},
				}},
			}}},
			Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
				Label: "Database", Service: "db", MeetsEnvironment: dataEnv, Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
				Accepts: []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
				Sets:    []*resourcev1.LinkSet{{Name: "DB_URL", Part: resourcev1.LinkPart_LINK_PART_URL, Template: "postgres://{host}:5432/app"}},
			}},
		))
		p := propose(t, e, "Run web on 2", urlWeb(env, 2))
		if !plans(p, resource.Ref{Kind: serviceKind, Scope: dataEnv, Name: "db"}) {
			t.Errorf("the plan doesn't pin db: %+v", p.Resources)
		}
		apply(t, e, p)
		if name, host := hostOf(t, db, env); name != private || host != private {
			t.Errorf("the link holds %q, DB_HOST %q", name, host)
		}
	})
}

// A URL written whole, not made from its parts, can't take the private name, so
// its reader stays beside its database across environments, with why.
func TestALinkAcrossEnvironmentsWithAURLWrittenWholeKeepsItsReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, env, dataEnv, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "10.112.16.10")
		apply(t, e, propose(t, e, "Link db by a URL written whole", urlWeb(env, 1),
			Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"}, Spec: &resourcev1.Variable{Value: "postgres://db:5432/app"}},
			Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
				Label: "Database", Service: "db", MeetsEnvironment: dataEnv, Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
				Accepts: []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
				Sets:    []*resourcev1.LinkSet{{Name: "DB_URL", Part: resourcev1.LinkPart_LINK_PART_URL, Template: "postgres://{host}:5432/app"}},
			}},
		))
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "web on srv_B couldn't reach db: its link db sets DB_URL as written, not from its parts, which only srv_A answers. Keep web on srv_A", urlWeb(env, 2))
	})
}

// Within one environment too, a URL a person wrote whole that names the database
// by its service's name has no answer on another server, so its reader stays; one
// that names an address stands, as the environment's traffic crosses servers (the
// re-check's R5).
func TestALinkWithinAnEnvironmentWithAURLWrittenWholeKeepsItsReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, _, env := urlFleet(t, b)
		written := func(url string) Edit {
			return Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"}, Spec: &resourcev1.Variable{Value: url}}
		}
		apply(t, e, propose(t, e, "Write DB_URL whole", written("postgres://db:5432/app")))
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "web on srv_B couldn't reach db: its link db sets DB_URL as written, not from its parts, which only srv_A answers. Keep web on srv_A", urlWeb(env, 2))
		apply(t, e, propose(t, e, "Write DB_URL with an address", written("postgres://10.112.0.9:5432/app")))
		if p := propose(t, e, "Run web on 2", urlWeb(env, 2)); noteOf(p, "link_apart") != "" {
			t.Errorf("a URL with an address changed: %+v", p.Notes)
		}
	})
}

// A replica of an app that already runs away from its database, with a URL
// written whole, is recovered to another server: nothing that worked breaks (the
// third check's C6).
func TestARecoveryOfAnAppAlreadyApartGoesAhead(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, f, db, env := urlFleet(t, b)
		ctx := t.Context()
		placed := urlWeb(env, 2)
		apply(t, e, propose(t, e, "Run web on 2", placed))
		// The link as made before this slice, or added later: no private name, and
		// DB_URL written whole.
		apply(t, e, propose(t, e, "The link as written before", Edit{
			Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"}, Spec: &resourcev1.Variable{Value: "postgres://db:5432/app"},
		}, Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
			Label: "Database", Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Accepts: []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
			Sets:    []*resourcev1.LinkSet{{Name: "DB_URL", Part: resourcev1.LinkPart_LINK_PART_URL, Template: "postgres://{host}:5432/app"}},
		}}))
		if got := placedOn(t, db, placed.Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("web runs on %v", got)
		}
		enable := true
		lp, err := e.PlanLossPolicy(ctx, serviceID(t, db, placed.Ref), "", &enable, 0, restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, lp)
		f["srv_B"].online.Store(false)
		now := time.Now()
		useLossClock(e, f, map[string]time.Time{"srv_B": now.Add(-10 * time.Minute)}, now)
		for range 3 {
			if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			e.Wait()
		}
		if got := placedOn(t, db, placed.Ref); !slices.Equal(got, []string{"srv_A", "srv_C"}) {
			t.Fatalf("the recovery put web on %v", got)
		}
	})
}

// serviceID is a service's ID.
func serviceID(t *testing.T, db *store.DB, ref resource.Ref) string {
	t.Helper()
	var id string
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(ref.Kind), ref.Scope, ref.Name)
		if err != nil {
			t.Fatal(err)
		}
		id = r.ID
		return nil
	})
	return id
}

// networksInMemory makes networks as a record alone, for a test server whose
// fake runs no Docker networks.
type networksInMemory struct {
	network.Driver
	mu   sync.Mutex
	made map[resource.Ref]proto.Message
}

func (n *networksInMemory) Observe(_ context.Context, ref resource.Ref) (proto.Message, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.made[ref], nil
}

func (n *networksInMemory) Apply(_ context.Context, step resource.Step, desired proto.Message) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if desired == nil {
		delete(n.made, step.Ref)
	} else {
		n.made[step.Ref] = proto.Clone(desired)
	}
	return nil
}

func (*networksInMemory) Ready(context.Context) error { return nil }
func (n *networksInMemory) ReadyKey() any             { return n }

// withNetworks has each of the fleet's agents make networks in memory.
func withNetworks(f fleet) {
	for _, s := range f {
		a := s.agent
		if as, ok := a.(asServer); ok {
			local := as.Agent.(resource.Local)
			local.Drivers = local.Drivers.With(&networksInMemory{made: map[resource.Ref]proto.Message{}})
			as.Agent = local
			as.kinds = as.kinds.With(&network.Driver{})
			s.agent = as
		}
	}
}

// networkOf is a network of env as stored, and where it's placed, or nil.
func networkOf(t *testing.T, db *store.DB, env string) (*resourcev1.Network, []string) {
	const name = "db-link"
	t.Helper()
	var nw *resourcev1.Network
	var on []string
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(network.Kind), env, name)
		if errors.Is(err, store.ErrNotFound) || err == nil && r.Spec == nil {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		nw = &resourcev1.Network{}
		if err := proto.Unmarshal(r.Spec, nw); err != nil {
			t.Fatal(err)
		}
		on, err = tx.Placement(t.Context(), r.ID, r.Revision)
		slices.Sort(on)
		return err
	})
	return nw, on
}

// Ends that come together (the review's H2): a reader of a link across
// environments that has parted from its database, and so holds its private name
// with no link network, comes back beside it in a drain; the drain's own plan
// makes the link network on the database's server, answering to the private name,
// and has the reader join it.
func TestADrainThatBringsAReaderBesideItsDatabaseJoinsItsLinkNetwork(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env, _, projectName := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "10.112.16.10")
		private := mesh.LinkedDNSName("db", "data", projectName)
		// Apart: web on srv_B alone, as a link made across servers has it.
		away := linkedWeb(env, 1)
		away.Spec.(*resourcev1.Service).Placement = nil
		away.Servers = []string{"srv_B"}
		apply(t, e, propose(t, e, "Run web on srv_B", away))
		if nw, _ := networkOf(t, db, env); nw != nil {
			t.Fatalf("web apart from db has a link network: %v", nw)
		}
		if name, host, _ := valuesOf(t, db, env); name != private || host != private {
			t.Fatalf("apart, the link holds %q with %q", name, host)
		}
		// Together: a drain of srv_B puts web on srv_A, beside db.
		p, err := e.Drain(t.Context(), []string{"srv_B"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if got := noteOf(p, "link_together"); got != "web runs on srv_A beside db, so it reaches db there on the link network db-link, by the same private name" {
			t.Errorf("the drain says %q (%+v)", got, p.Notes)
		}
		apply(t, e, p)
		if got := placedOn(t, db, linkedWeb(env, 1).Ref); !slices.Equal(got, []string{"srv_A"}) {
			t.Fatalf("after the drain web runs on %v", got)
		}
		nw, on := networkOf(t, db, env)
		if nw == nil || !slices.Equal(on, []string{"srv_A"}) || nw.GetMembers()[0].GetAlias() != private {
			t.Fatalf("the link network after the drain: %v on %v", nw, on)
		}
		_ = db.View(t.Context(), func(tx *store.Tx) error {
			r, err := tx.GetResource(t.Context(), string(serviceKind), env, "web")
			if err != nil {
				t.Fatal(err)
			}
			msg, err := e.decode(t.Context(), tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(msg.(*resourcev1.Service).GetApp().GetNetworks(), "db-link") {
				t.Errorf("web doesn't join db-link beside db: %v", msg)
			}
			return nil
		})
		// The values keep the private name, which the link network answers too.
		if name, host, _ := valuesOf(t, db, env); name != private || host != private {
			t.Errorf("together, the link holds %q with %q", name, host)
		}
		// A scale-out from there puts a replica where the link network isn't,
		// which reaches db by its port path (the re-check's R1).
		out := webSpec(t, e, db, env)
		out.Placement = &resourcev1.Placement{Replicas: 2}
		apply(t, e, propose(t, e, "Run web on 2", Edit{Ref: linkedWeb(env, 1).Ref, Spec: out, SetsPlacement: true}))
		if got := placedOn(t, db, linkedWeb(env, 1).Ref); len(got) != 2 || !slices.Contains(got, "srv_A") {
			t.Fatalf("after the scale-out web runs on %v", got)
		}
	})
}

// webSpec is web's spec as stored, for an edit that changes one thing of it, as
// the panel sends.
func webSpec(t *testing.T, e *Engine, db *store.DB, env string) *resourcev1.Service {
	t.Helper()
	return webSpecOf(t, e, db, env, "web")
}

// webSpecOf is a service's spec as stored.
func webSpecOf(t *testing.T, e *Engine, db *store.DB, env, name string) *resourcev1.Service {
	t.Helper()
	var svc *resourcev1.Service
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(serviceKind), env, name)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := e.decode(t.Context(), tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			t.Fatal(err)
		}
		svc = proto.CloneOf(msg.(*resourcev1.Service))
		return nil
	})
	return svc
}

// A reader that runs where its link network isn't, as a link across servers
// parts it, can still be changed: a new image, its loss policy, and the recovery
// of a lost replica, which places it on another server away from its database
// (the re-check's R1). The placement check reads the link network as stored.
func TestAPartedReaderCanStillChange(t *testing.T) {
	// parted is web on srv_A beside db, which joins the link network there, and
	// on srv_B, where it reaches db by its port path.
	parted := func(t *testing.T, b store.Backend) (*Engine, fleet, *store.DB, string) {
		t.Helper()
		a := acrossServers(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "10.112.16.10")
		e, f, db, env := a.e, a.f, a.db, a.env
		apply(t, e, propose(t, e, "Run web on 2", linkedWeb(env, 2)))
		if got := placedOn(t, db, linkedWeb(env, 1).Ref); !slices.Equal(got, []string{"srv_A", "srv_B"}) {
			t.Fatalf("web runs on %v", got)
		}
		if nw, on := networkOf(t, db, env); nw == nil || !slices.Equal(on, []string{"srv_A"}) {
			t.Fatalf("the link network: %v on %v", nw, on)
		}
		return e, f, db, env
	}
	t.Run("a_new_image", func(t *testing.T) {
		storetest.Each(t, func(t *testing.T, b store.Backend) {
			e, _, db, env := parted(t, b)
			next := webSpec(t, e, db, env)
			next.GetApp().Image = "web:2"
			apply(t, e, propose(t, e, "Update web", Edit{Ref: linkedWeb(env, 1).Ref, Spec: next}))
			if got := webSpec(t, e, db, env).GetApp().GetImage(); got != "web:2" {
				t.Errorf("web runs %s", got)
			}
		})
	})
	t.Run("the_recovery_of_a_lost_replica", func(t *testing.T) {
		storetest.Each(t, func(t *testing.T, b store.Backend) {
			e, f, db, env := parted(t, b)
			ctx := t.Context()
			webRef := linkedWeb(env, 1).Ref
			enable := true
			lp, err := e.PlanLossPolicy(ctx, serviceID(t, db, webRef), "", &enable, 0, restoreBy())
			if err != nil {
				t.Fatal(err)
			}
			apply(t, e, lp)
			// srv_B is lost: the recovery puts its replica on srv_C, away from db,
			// as srv_B's was.
			f["srv_B"].online.Store(false)
			now := time.Now()
			useLossClock(e, f, map[string]time.Time{"srv_B": now.Add(-10 * time.Minute)}, now)
			for range 3 {
				if err := e.checkFleetLoss(ctx, now.Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
				e.Wait()
			}
			if got := placedOn(t, db, webRef); !slices.Equal(got, []string{"srv_A", "srv_C"}) {
				t.Fatalf("the recovery put web on %v", got)
			}
		})
	})
}

// A move to another environment changes the private name a link holds, which
// names its database's environment: web and db moved to staging, after a scale
// gave their link db.production's name, take db.staging's, in the move's own
// change, with the values made from it (the review's H3).
func TestAMoveToAnotherEnvironmentRenamesItsLink(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env := linkedFleet(t, b)
		apply(t, e, propose(t, e, "Run web on 2", linkedWeb(env, 2)))
		if name, host, _ := valuesOf(t, db, env); name != "db.production.dockwell.internal" || host != name {
			t.Fatalf("before the move the link holds %q with %q", name, host)
		}
		project, _, err := tree(t, db).Resolve("", env)
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, propose(t, e, "Add staging", environment(project.ID, "staging")))
		var staging string
		for _, p := range tree(t, db).Projects {
			for _, en := range p.Environments {
				if en.Name == "staging" {
					staging = en.ID
				}
			}
		}
		edits, report, err := e.PlanAppMove(t.Context(), AppMove{From: env, To: staging, Services: []string{"web", "db"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Blocks) > 0 {
			t.Fatalf("blocked: %+v", report.Blocks)
		}
		apply(t, e, propose(t, e, "Move web and db", edits...))
		const private = "db.staging.dockwell.internal"
		if name, host, address := valuesOf(t, db, staging); name != private || host != private || address != private+":5432" {
			t.Errorf("after the move the link holds %q with %q and %q", name, host, address)
		}
	})
}

// Moving the database alone to another environment leaves its readers where they
// are, and their link, which follows it, takes the name it has there, with the
// values the readers' environment holds (the review's H3).
func TestMovingTheDatabaseAloneRenamesTheLinksThatFollowIt(t *testing.T) {
	for _, engine := range []resourcev1.LinkEngine{
		resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, resourcev1.LinkEngine_LINK_ENGINE_MYSQL,
		resourcev1.LinkEngine_LINK_ENGINE_REDIS, resourcev1.LinkEngine_LINK_ENGINE_VALKEY,
	} {
		t.Run(engineName(engine), func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				testMovingAndRepartingDatabase(t, b, engine)
			})
		})
	}
}

func testMovingAndRepartingDatabase(t *testing.T, b store.Backend, engine resourcev1.LinkEngine) {
	t.Helper()
	e, db, env, dataEnv, projectName := acrossFleet(t, b, engine, "10.112.16.10")
	apply(t, e, propose(t, e, "Run web on 2", linkedWeb(env, 2)))
	if name, _, _ := valuesOf(t, db, env); name != mesh.LinkedDNSName("db", "data", projectName) {
		t.Fatalf("before the move the link holds %q", name)
	}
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
	// With web on srv_B, away from db, db can't move: its pinned address is
	// data's, and it has none in archive until it runs there. The move is held
	// back by web, whose placement is a step away (the re-check's R2, the third
	// check's C9). So is a move of admin, beside db in data, which takes db
	// along with it (C1).
	apply(t, e, propose(t, e, "Run admin beside db, linked to it", named("admin", dataEnv, "admin:1", "srv_A"),
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: dataEnv, Name: "ADMIN_DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"}},
		Edit{Ref: resource.Ref{Kind: link.Kind, Scope: dataEnv, Name: "admin-db"}, Spec: &resourcev1.Link{
			Label: "Database", Service: "db", Engine: engine,
			Accepts: []*resourcev1.LinkAccept{{Engine: engine}},
			Sets:    []*resourcev1.LinkSet{{Name: "ADMIN_DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST}},
		}},
	))
	admin := webSpecOf(t, e, db, dataEnv, "admin")
	admin.Variables = map[string]string{"ADMIN_DB_HOST": "ADMIN_DB_HOST"}
	apply(t, e, propose(t, e, "admin reads its link", Edit{Ref: resource.Ref{Kind: serviceKind, Scope: dataEnv, Name: "admin"}, Spec: admin}))
	held := func(to string) string {
		return "web on srv_B reads db over the private network, and moving db to " + to + " gives it a new address, which web can't reach from srv_B. Run web beside db first, then move db"
	}
	for _, c := range []struct {
		moving []string
		to     string
	}{
		{[]string{"db"}, archive},
		{[]string{"admin"}, archive},
		// Into web's own environment too (the fourth check's D5).
		{[]string{"db"}, env},
	} {
		edits, report, err := e.PlanAppMove(t.Context(), AppMove{From: dataEnv, To: c.to, Services: c.moving})
		if err != nil {
			t.Fatalf("moving %v: %v", c.moving, err)
		}
		if c.moving[0] == "admin" && !slices.Contains(report.Moves, resource.Ref{Kind: serviceKind, Scope: dataEnv, Name: "db"}) {
			t.Fatalf("moving admin doesn't take db along: %+v", report.Moves)
		}
		to := "archive"
		if c.to == env {
			to = "production"
		}
		if len(edits) != 0 || len(report.Blocks) != 1 || report.Blocks[0].Why != held(to) ||
			report.Blocks[0].Ref != (resource.Ref{Kind: serviceKind, Scope: env, Name: "web"}) {
			t.Errorf("moving %v to %s with web apart: %d edits, %+v", c.moving, to, len(edits), report.Blocks)
		}
	}
	// With web beside db, admin moves, taking db along, and the link takes
	// archive's private name.
	beside := linkedWeb(env, 1)
	beside.Spec = webSpec(t, e, db, env)
	beside.Spec.(*resourcev1.Service).Placement = nil
	beside.SetsPlacement, beside.Servers = true, []string{"srv_A"}
	apply(t, e, propose(t, e, "Run web beside db", beside))
	edits, report, err := e.PlanAppMove(t.Context(), AppMove{From: dataEnv, To: archive, Services: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Blocks) > 0 {
		t.Fatalf("blocked: %+v", report.Blocks)
	}
	apply(t, e, propose(t, e, "Move admin", edits...))
	private := mesh.LinkedDNSName("db", "archive", projectName)
	port := "5432"
	if database.CacheLink(engine) {
		port = "6380"
	}
	if name, host, address := valuesOf(t, db, env); name != private || host != private || address != private+":"+port {
		t.Errorf("after the move the link holds %q with %q and %q", name, host, address)
	}
	// Its pin was data's, so it takes an address in archive.
	_ = db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(serviceKind), archive, "db")
		if err != nil {
			t.Fatal(err)
		}
		msg, err := e.decode(t.Context(), tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			t.Fatal(err)
		}
		if pin := msg.(*resourcev1.Service).GetApp().GetPostgresPrimaryAddress(); pin != "" {
			t.Errorf("db in archive keeps data's pin %s", pin)
		}
		return nil
	})
	if nw, on := networkOf(t, db, env); nw == nil || !slices.Equal(on, []string{"srv_A"}) ||
		nw.GetMembers()[0].GetEnvironment() != archive || nw.GetMembers()[0].GetAlias() != private {
		t.Errorf("the link network after the move: %v on %v", nw, on)
	}
	// The database reports a new address after it starts in archive. The
	// private name already points there, and the scale must pin that address.
	const newAddress = "10.112.16.21"
	e.SetMeshAddress(func(server, env, service string) string {
		if server == "srv_A" && env == archive && service == "db" {
			return newAddress
		}
		return ""
	})
	p := propose(t, e, "Run web on 2 again", linkedWeb(env, 2))
	dbRef := resource.Ref{Kind: serviceKind, Scope: archive, Name: "db"}
	if !plans(p, dbRef) || noteOf(p, "link_apart_again") == "" {
		t.Fatalf("the scale doesn't pin db or say why: %+v", p.Notes)
	}
	if database.CacheLink(engine) && noteOf(p, "cache_link_password") == "" {
		t.Fatal("re-parting the cache link didn't disclose how the password crosses the bridges")
	}
	st := p.step("srv_B", linkedWeb(env, 2).Ref)
	if st == nil || !slices.Equal(st.PortPaths, []string{env + "/db"}) {
		t.Fatalf("the new replica doesn't wait for its link: %+v", st)
	}
	apply(t, e, p)
	if got := webSpecOf(t, e, db, archive, "db").GetApp().GetPostgresPrimaryAddress(); got != newAddress {
		t.Fatalf("the scale pinned %q, want %s", got, newAddress)
	}
}

func TestSliceTwoURLHosts(t *testing.T) {
	for _, tc := range []struct{ url, host string }{
		{"mysql://${DB_USER}:${DB_PASSWORD}@${DB_HOST}:3306/${DB_NAME}", "DB_HOST"},
		{"${DB_USER}:${DB_PASSWORD}@tcp(${DB_HOST}:3306)/${DB_NAME}", "DB_HOST"},
		{"mongodb://${DB_USER}:${DB_PASSWORD}@${DB_HOST}:27017/${DB_NAME}", "DB_HOST"},
		{"mongodb+srv://${DB_USER}:${DB_PASSWORD}@${DB_HOST}/${DB_NAME}", "DB_HOST"},
		{"http://${DB_USER}:${DB_PASSWORD}@${DB_HOST}:8123/${DB_NAME}", "DB_HOST"},
		{"clickhouse://${DB_USER}:${DB_PASSWORD}@${DB_HOST}:9000/${DB_NAME}", "DB_HOST"},
		{"host='${DB_HOST}' port=3306 dbname=${DB_NAME} user=${DB_USER}", "DB_HOST"},
		{"Server=${DB_HOST};Database=${DB_NAME};User Id=${DB_USER}", "DB_HOST"},
		{"Data Source=${DB_HOST};Initial Catalog=${DB_NAME};User Id=${DB_USER}", "DB_HOST"},
		{"pgsql:host=${DB_HOST};dbname=${DB_NAME}", "DB_HOST"},
		{"mysql:host=${DB_HOST};dbname=${DB_NAME}", "DB_HOST"},
		{"mysql://${DB_HOST}/${DB_NAME}?server=${DB_NAME}", "DB_HOST"},
		{"mysql:password='a host=${DB_PASSWORD}';host=${DB_HOST};dbname=${DB_NAME}", "DB_HOST"},
		{"mysql:dbname=x host=${DB_NAME};host=${DB_HOST}", "DB_HOST"},
		{"mysql:password='a;host=${DB_PASSWORD}';host=${DB_HOST}", "DB_HOST"},
	} {
		if got := hostNamesOf("", &resourcev1.ValueTemplate{Text: tc.url}); !slices.Equal(got, []string{tc.host}) {
			t.Errorf("%q: got %v, want %s", tc.url, got, tc.host)
		}
	}
	if got := hostNamesOf("", &resourcev1.ValueTemplate{Text: "mongodb://${USER}@${H1}:27017,[${H2}]:27018/${DB}"}); !slices.Equal(got, []string{"H1", "H2"}) {
		t.Fatalf("MongoDB seed list: %v", got)
	}
	if got := hostNamesOf("", &resourcev1.ValueTemplate{Text: "mysql://db:3306/${DB_NAME}"}); len(got) > 0 {
		t.Fatalf("literal host rewrote %v", got)
	}
}

func TestAClickHouseAdministratorLinkAlreadyApartCanScaleAndRecover(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, recovery := range []bool{false, true} {
			e, f, db := setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.6, "srv_C": 0.4})
			e.kinds = e.kinds.With(link.Type{})
			e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
			e.SetMeshPeerPath(func(string, string) bool { return true })
			e.SetSameEnvironmentPortChecks(func(string) bool { return false })
			env := production(t, db)
			data := named("db", env, "clickhouse:26.3", "srv_A")
			web := linkedWeb(env, 2)
			apply(t, e, propose(t, e, "Run web and ClickHouse", data, web,
				Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db.production.dockwell.internal"}},
				Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_ADDRESS"}, Spec: &resourcev1.Variable{Value: "db.production.dockwell.internal:8123"}},
			))
			apply(t, e, propose(t, e, "Record the existing administrator link", Edit{
				Ref: resource.Ref{Kind: linkKind, Scope: env, Name: "db"},
				Spec: &resourcev1.Link{
					Label: "Database", Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE,
					PrivateName: "db.production.dockwell.internal",
					Accepts:     []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE}},
					Sets:        []*resourcev1.LinkSet{{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST}},
				},
			}))
			want := []string{"srv_A", "srv_B", "srv_C"}
			e.SetMeshAddress(func(string, string, string) string { return "" })
			refuseProposal(t, e, "Run web on 3 before db reports its address", ErrInvalid, "whose address srv_A hasn't reported yet", linkedWeb(env, 3))
			e.SetMeshAddress(func(string, string, string) string { return "10.112.0.10" })
			if recovery {
				enable := true
				lp, err := e.PlanLossPolicy(t.Context(), serviceID(t, db, web.Ref), "", &enable, 0, restoreBy())
				if err != nil {
					t.Fatal(err)
				}
				apply(t, e, lp)
				f["srv_B"].online.Store(false)
				now := time.Now()
				useLossClock(e, f, map[string]time.Time{"srv_B": now.Add(-10 * time.Minute)}, now)
				for range 3 {
					if err := e.checkFleetLoss(t.Context(), now.Add(-time.Hour)); err != nil {
						t.Fatal(err)
					}
					e.Wait()
				}
				want = []string{"srv_A", "srv_C"}
			} else {
				p := propose(t, e, "Run web on 3", linkedWeb(env, 3))
				if step := p.step("srv_C", web.Ref); step == nil || len(step.PortPaths) != 0 {
					t.Fatalf("the legacy link should use the ordinary environment network: %+v", step)
				}
				if noteOf(p, "clickhouse_link_password") == "" {
					t.Fatal("placing another reader away must repeat the ClickHouse password note")
				}
				apply(t, e, p)
			}
			if got := placedOn(t, db, web.Ref); !slices.Equal(got, want) {
				t.Fatalf("web is on %v, want %v", got, want)
			}
		}
	})
}

func TestMongoDBDiscoveryRefusesToPartAndCannotStrandAnExistingLink(t *testing.T) {
	for _, knownFrom := range []string{"command", "reading"} {
		t.Run(knownFrom, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				e, db, env, dataEnv, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_MONGODB, "10.112.16.10")
				ref := resource.Ref{Kind: serviceKind, Scope: dataEnv, Name: "db"}
				mongo := webSpecOf(t, e, db, dataEnv, "db")
				mongo.GetApp().Command = []string{"mongod", "--replSet", "rs0"}
				topology := Edit{Ref: ref, Spec: mongo}
				if knownFrom == "command" {
					apply(t, e, propose(t, e, "Enable discovery beside the reader", topology))
				} else {
					wrapped := proto.CloneOf(mongo)
					wrapped.GetApp().Command = []string{"bash", "-c", "mongod --replSet rs0"}
					apply(t, e, propose(t, e, "Start MongoDB through a shell", Edit{Ref: ref, Spec: wrapped}))
					refuseProposal(t, e, "Scale before reading MongoDB", ErrInvalid, "MongoDB with unverified topology", linkedWeb(env, 2))
					keepMongoTopology(t, db, ref, true, time.Now())
				}
				refuseProposal(t, e, "Scale the MongoDB reader", ErrInvalid, "MongoDB with service discovery", linkedWeb(env, 2))
				direct := linkedWeb(env, 2)
				direct.Spec.(*resourcev1.Service).Placement = nil
				direct.Servers, direct.SetsPlacement = []string{"srv_A", "srv_B"}, true
				refuseProposal(t, e, "Place the MongoDB reader", ErrInvalid, "uses MongoDB discovery", direct)

				standalone := proto.CloneOf(mongo)
				standalone.GetApp().Command = nil
				apply(t, e, propose(t, e, "Use a standalone MongoDB", Edit{Ref: ref, Spec: standalone}))
				if knownFrom == "reading" {
					keepMongoTopology(t, db, ref, false, time.Now())
				}
				apply(t, e, propose(t, e, "Scale the MongoDB reader", linkedWeb(env, 2)))
				refuseProposal(t, e, "Enable discovery while web is away", ErrInvalid, "Run web beside db or disconnect it before enabling discovery", topology)
			})
		})
	}
}

func keepMongoTopology(t *testing.T, db *store.DB, ref resource.Ref, replicaSet bool, readAt time.Time) {
	t.Helper()
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(ref.Kind), ref.Scope, ref.Name)
		if err != nil {
			return err
		}
		return tx.KeepMongoTopology(t.Context(), r.ID, store.MongoTopology{ReplicaSet: replicaSet, Revision: r.Revision, ReadAt: readAt})
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTheSliceTwoURLRewritesFollowOnlyTheirHosts(t *testing.T) {
	for i, tc := range []struct {
		engine         resourcev1.LinkEngine
		template, text string
	}{
		{resourcev1.LinkEngine_LINK_ENGINE_MYSQL, "mysql:host={host};dbname={database}", "mysql:host=${DB_HOST};dbname=${DB_NAME}"},
		{resourcev1.LinkEngine_LINK_ENGINE_MARIADB, "", "mysql:host=${DB_HOST};dbname=${DB_NAME}"},
		{resourcev1.LinkEngine_LINK_ENGINE_MONGODB, "", "mongodb://${DB_USER}@${DB_HOST}/${DB_NAME}?authSource=${DB_NAME}"},
		{resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE, "", "http://${DB_USER}@${DB_HOST}:8123/?database=${DB_NAME}"},
		{resourcev1.LinkEngine_LINK_ENGINE_REDIS, "", "redis://${DB_USER}@${DB_HOST}:6380/${DB_NAME}"},
		{resourcev1.LinkEngine_LINK_ENGINE_REDIS, "", "rediss://${DB_USER}@${DB_HOST}:6380/${DB_NAME}"},
		{resourcev1.LinkEngine_LINK_ENGINE_VALKEY, "", "valkey://${DB_USER}@${DB_HOST}:6380/${DB_NAME}"},
		{resourcev1.LinkEngine_LINK_ENGINE_VALKEY, "", "${DB_HOST}:6380"},
		{resourcev1.LinkEngine_LINK_ENGINE_VALKEY, "", "host=${DB_HOST};password='${DB_USER}';database=${DB_NAME}"},
	} {
		t.Run(fmt.Sprintf("%s_%d", engineName(tc.engine), i), func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, b store.Backend) {
				e, db, env, dataEnv, project := acrossFleet(t, b, tc.engine, "10.112.16.10")
				linkRef := resource.Ref{Kind: linkKind, Scope: env, Name: "db"}
				l := &resourcev1.Link{}
				if err := db.View(t.Context(), func(tx *store.Tx) error {
					row, err := tx.GetResource(t.Context(), string(linkKind), env, "db")
					if err != nil {
						return err
					}
					return proto.Unmarshal(row.Spec, l)
				}); err != nil {
					t.Fatal(err)
				}
				l.Sets = []*resourcev1.LinkSet{{Name: "DB_URL", Part: resourcev1.LinkPart_LINK_PART_URL, Template: tc.template}}
				values := []Edit{urlWeb(env, 1), {Ref: linkRef, Spec: l}}
				var names []*resourcev1.TemplateName
				for _, name := range []string{"DB_HOST", "DB_NAME", "DB_USER"} {
					values = append(values, Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: name}, Spec: &resourcev1.Variable{Value: "db"}})
					if strings.Contains(tc.text, "${"+name+"}") {
						names = append(names, &resourcev1.TemplateName{Name: name})
					}
				}
				values = append(values, Edit{
					Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"},
					Spec: &resourcev1.Variable{From: &resourcev1.ValueFrom{Source: &resourcev1.ValueFrom_Template{
						Template: &resourcev1.ValueTemplate{Text: tc.text, Names: names},
					}}},
				})
				apply(t, e, propose(t, e, "Read db through a URL", values...))
				apply(t, e, propose(t, e, "Scale the URL reader", urlWeb(env, 2)))
				for name, want := range map[string]string{"DB_HOST": mesh.LinkedDNSName("db", "data", project), "DB_NAME": "db", "DB_USER": "db"} {
					if got := variableOf(t, db, env, name); got != want {
						t.Errorf("%s is %q, want %q", name, got, want)
					}
				}
				if pin := webSpecOf(t, e, db, dataEnv, "db").GetApp().GetPostgresPrimaryAddress(); pin == "" {
					t.Error("the URL's database wasn't pinned")
				}
			})
		})
	}
}

func TestAnEnvironmentLinkOnlyNeedsItsReaderToCheckReach(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env := databaseByURL(t, b, resourcev1.LinkEngine_LINK_ENGINE_MYSQL, "mysql:8.4", "", "mysql:host=${DB_HOST};dbname=${DB_NAME}")
		e.SetPortPathSupport(func(string) bool { return false })
		e.SetSameEnvironmentPortChecks(func(server string) bool { return server != "srv_B" })
		e.SetMeshPeerPath(func(string, string) bool { return true })
		direct := urlWeb(env, 2)
		direct.Spec.(*resourcev1.Service).Placement = nil
		direct.Servers, direct.SetsPlacement = []string{"srv_A", "srv_B"}, true
		refuseProposal(t, e, "Place web on the outdated reader", ErrInvalid, "the agent on srv_B can't check whether web reaches postgres", direct)
		e.SetSameEnvironmentPortChecks(func(server string) bool { return server == "srv_A" })
		refuseProposal(t, e, "Scale web to an outdated reader", ErrInvalid, "the agent on srv_B can't check whether the app reaches it", urlWeb(env, 2))
		e.SetSameEnvironmentPortChecks(func(server string) bool { return server != "srv_A" })
		p := propose(t, e, "Scale web to a current reader", urlWeb(env, 2))
		st := p.step("srv_B", direct.Ref)
		if st == nil || !slices.Equal(st.PortPaths, []string{env + "/db"}) || noteOf(p, "port_path_wait") != "" ||
			!strings.Contains(noteOf(p, "environment_link_wait"), "once DNS answers") {
			t.Fatalf("the plan should wait for environment DNS, then check the link: %+v, %+v", st, p.Notes)
		}
		apply(t, e, p)
		if pin := webSpecOf(t, e, db, env, "postgres").GetApp().GetPostgresPrimaryAddress(); pin != "10.112.16.10" {
			t.Fatalf("the database was pinned at %q", pin)
		}
	})
}

func TestAMongoDatabaseMovedAwayNeedsOneReachableAddress(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, _, dataEnv, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_MONGODB, "10.112.16.10")
		ref := resource.Ref{Kind: serviceKind, Scope: dataEnv, Name: "db"}
		mongoLink := &resourcev1.Link{Engine: resourcev1.LinkEngine_LINK_ENGINE_MONGODB, Service: ref.Name}
		svc := webSpecOf(t, e, db, dataEnv, "db")
		for _, c := range []struct {
			cmd      []string
			observed bool
			holds    bool
		}{
			{cmd: []string{"mongod", "--replSet=rs0"}, holds: true},
			{cmd: []string{"bash", "-c", "mongod --replSet rs0"}, observed: true, holds: true},
			{cmd: []string{"/usr/bin/mongos", "--config", "/etc/router.conf"}},
		} {
			svc.GetApp().Command = c.cmd
			if c.observed {
				keepMongoTopology(t, db, ref, true, time.Now())
			}
			if err := db.View(t.Context(), func(tx *store.Tx) error {
				edits, err := e.pinForMove(t.Context(), tx, AppMove{To: "env_archive"}, []Edit{{Ref: ref, Spec: svc}}, mongoLink, ref, "db")
				if c.holds {
					if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "uses MongoDB discovery") {
						t.Errorf("%v, live topology %t: %v", c.cmd, c.observed, err)
					}
				} else if err != nil || len(edits) != 0 {
					t.Errorf("router move: %v %v", edits, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
