// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/link"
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
	e, _, db = setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.6, "srv_C": 0.4})
	e.kinds = e.kinds.With(link.Type{})
	e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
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
	env, projectName = production.ID, project.Name
	apply(t, e, propose(t, e, "Add data", environment(project.ID, "data")))
	for _, x := range tree(t, db).Projects {
		for _, en := range x.Environments {
			if en.Name == "data" {
				dataEnv = en.ID
			}
		}
	}
	data := named("db", dataEnv, "postgres:17", "srv_A")
	data.Spec.(*resourcev1.Service).GetApp().Mounts = []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/db"}, Target: "/data"}}
	apply(t, e, propose(t, e, "Run db", data))
	apply(t, e, propose(t, e, "Run web, linked to db in data", linkedWeb(env, 1),
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"}},
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_ADDRESS"}, Spec: &resourcev1.Variable{Value: "db:5432"}},
		Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &resourcev1.Link{
			Label: "Database", Service: "db", MeetsEnvironment: dataEnv, Engine: engine,
			Accepts: []*resourcev1.LinkAccept{{Engine: engine}},
			Sets: []*resourcev1.LinkSet{
				{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST},
				{Name: "DB_ADDRESS", Part: resourcev1.LinkPart_LINK_PART_ADDRESS},
			},
		}},
	))
	return e, db, env, dataEnv, projectName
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
		if got := noteOf(p, "port_path_wait"); got != "web starts on srv_B once the private network holds the path of its link db at both ends" {
			t.Errorf("the plan says %q", got)
		}
		apply(t, e, p)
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

func TestALinkAcrossEnvironmentsTheNetworkDoesntCarryKeepsItsReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, env, _, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_MYSQL, "10.112.16.10")
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "srv_B is away from db, a MySQL in another environment, which only its own server reaches", linkedWeb(env, 2))
		placed := linkedWeb(env, 1)
		placed.Spec.(*resourcev1.Service).Placement = nil
		placed.SetsPlacement, placed.Servers = true, []string{"srv_A", "srv_B"}
		refuseProposal(t, e, "Run web on srv_A and srv_B", ErrInvalid, "web on srv_B couldn't reach db, a MySQL in another environment, which only its own server reaches. Keep web on srv_A", placed)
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
