// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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
	var f fleet
	e, f, db = setupFleet(t, b, map[string]float64{"srv_A": 0.9, "srv_B": 0.6, "srv_C": 0.4})
	e.kinds = e.kinds.With(link.Type{}, &network.Driver{})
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
		if got := noteOf(p, "port_path_wait"); got != "web starts on srv_B once the private network holds the path of its link db at both ends. One that doesn't reach its database within 30 s of starting fails its step, and the change rolls back" {
			t.Errorf("the plan says %q", got)
		}
		// Beside db, on srv_A, web joins the link network made there, where db
		// answers to the same private name (the review's H2).
		if got := noteOf(p, "link_together"); got != "web runs on srv_A beside db, so it reaches db there on the link network db-link, by the same private name" {
			t.Errorf("the plan says %q", got)
		}
		apply(t, e, p)
		nw, on := networkOf(t, db, env, "db-link")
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

func TestALinkAcrossEnvironmentsTheNetworkDoesntCarryKeepsItsReader(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, env, _, _ := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_MYSQL, "10.112.16.10")
		refuseProposal(t, e, "Run web on 2", ErrInvalid, "srv_B is away from db, a MySQL in another environment, which only its own server reaches", linkedWeb(env, 2))
		placed := linkedWeb(env, 1)
		placed.Spec.(*resourcev1.Service).Placement = nil
		placed.SetsPlacement, placed.Servers = true, []string{"srv_A", "srv_B"}
		refuseProposal(t, e, "Run web on srv_A and srv_B", ErrInvalid, "web on srv_B couldn't reach db, a MySQL in another environment, which only its own server reaches. Keep web on srv_A", placed)
		// A drain of their server leaves web beside db, with a note of its own, not
		// one that asks for more servers (the review's L5).
		p, err := e.Drain(t.Context(), []string{"srv_A"}, "", By{Actor: "usr_test"})
		if err != nil {
			t.Fatal(err)
		}
		if got := noteOf(p, "drain_beside"); !strings.Contains(got, "Left on srv_A") || !strings.Contains(got, "Keep web on srv_A") || noteOf(p, "drain_stuck") != "" {
			t.Errorf("the drain says %+v", p.Notes)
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
			if err := e.readersReach(t.Context(), tx, &row, l, "srv_B", "db"); !errors.Is(err, ErrInvalid) ||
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
func networkOf(t *testing.T, db *store.DB, env, name string) (*resourcev1.Network, []string) {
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
		if nw, _ := networkOf(t, db, env, "db-link"); nw != nil {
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
		nw, on := networkOf(t, db, env, "db-link")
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
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, db, env, dataEnv, projectName := acrossFleet(t, b, resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, "10.112.16.10")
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
		edits, report, err := e.PlanAppMove(t.Context(), AppMove{From: dataEnv, To: archive, Services: []string{"db"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Blocks) > 0 {
			t.Fatalf("blocked: %+v", report.Blocks)
		}
		apply(t, e, propose(t, e, "Move db", edits...))
		private := mesh.LinkedDNSName("db", "archive", projectName)
		if name, host, address := valuesOf(t, db, env); name != private || host != private || address != private+":5432" {
			t.Errorf("after the move the link holds %q with %q and %q", name, host, address)
		}
	})
}
