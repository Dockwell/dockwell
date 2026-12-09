// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestFleetMoveReviewsLinkedAppEndpointAndRestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, x := fleetMoveFixture(t, b)
		e.kinds = e.kinds.With(link.Type{}, variable.Type{}, variable.SecretType{})
		keeper := secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
		e.sealer = keeper
		agents, ok := e.agents.(*fleetMoveAgents)
		if !ok {
			t.Fatal("expected fleet test agents")
		}
		for server, a := range agents.onDocker {
			f, ok := a.(fleetMoveFake)
			if !ok {
				t.Fatal("expected test volume calls")
			}
			local, ok := f.Agent.(resource.Local)
			if !ok {
				t.Fatal("expected a local agent")
			}
			d, err := local.Drivers.Driver(service.Kind)
			if err != nil {
				t.Fatal(err)
			}
			svc, ok := d.(*service.Driver)
			if !ok {
				t.Fatal("expected a service driver")
			}
			dockerRuntime, ok := svc.Containers.Runtime.(*container.Docker)
			if !ok {
				t.Fatal("expected a Docker service driver")
			}
			const bridge = "test-mesh"
			if _, err := dockerRuntime.Client.CreateNetwork(t.Context(), &docker.NetworkCreate{Name: bridge, Driver: "bridge"}); err != nil {
				t.Fatal(err)
			}
			dockerRuntime.MeshBridge = func(context.Context, string) (string, error) { return bridge, nil }
			local.Values, local.Server = keeper, server
			f.Agent = local
			agents.onDocker[server] = f
		}
		env := x.service.Scope
		client := app(env, "nginx:1.27", "srv_A")
		client.Ref.Name = "client"
		draft, ok := client.Spec.(*spec.Service)
		if !ok {
			t.Fatal("expected a service fixture")
		}
		draft.Variables = map[string]string{"DB_HOST": "DB_HOST", "DB_ADDRESS": "DB_ADDRESS", "DB_URL": "DB_URL"}
		ref := func(kind resource.Kind, name string) resource.Ref {
			return resource.Ref{Kind: kind, Scope: env, Name: name}
		}
		target := ref(variable.VariableKind, "DB_HOST")
		address := ref(variable.VariableKind, "DB_ADDRESS")
		url := ref(variable.VariableKind, "DB_URL")
		application := &spec.Link{
			Label: "Database", Service: x.service.Name, Engine: spec.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Accepts: []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_POSTGRESQL}},
			Sets: []*spec.LinkSet{
				{Name: target.Name, Part: spec.LinkPart_LINK_PART_HOST},
				{Name: address.Name, Part: spec.LinkPart_LINK_PART_ADDRESS},
				{Name: url.Name, Part: spec.LinkPart_LINK_PART_URL, Template: "postgres://{address}/app"},
			},
		}
		apply(t, e, propose(t, e, "Link client", client,
			Edit{Ref: target, Spec: &spec.Variable{Value: x.service.Name}},
			Edit{Ref: address, Spec: &spec.Variable{Value: x.service.Name + ":5432"}},
			Edit{Ref: url, Spec: &spec.Variable{From: &spec.ValueFrom{Source: &spec.ValueFrom_Template{Template: &spec.ValueTemplate{
				Text: "postgres://${DB_ADDRESS}/app", Names: []*spec.TemplateName{{Name: address.Name}},
			}}}}},
			Edit{Ref: ref(link.Kind, "db"), Spec: application},
		))
		p, err := e.PlanFleetMove(t.Context(), x.service, "srv_B", "", restoreBy())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(noteOf(p, "fleet_move_links"), "client") {
			t.Fatalf("link cutover not reviewed: %+v", p.Notes)
		}
		if p.step("srv_A", client.Ref) == nil {
			t.Fatal("the dependent client has no rollout step")
		}
		x.linked = client.Ref
		x.setFault("linked restart")
		if err := e.Apply(t.Context(), p.Change); !errors.Is(err, ErrPending) {
			t.Fatalf("the linked app failure did not leave cleanup pending: %v", err)
		}
		checkCutover := func() {
			t.Helper()
			if x.running(t.Context(), "srv_A") || !x.running(t.Context(), "srv_B") {
				t.Fatal("the moved service left its healthy destination")
			}
			if data, err := os.ReadFile(x.data("srv_B")); err != nil || string(data) != "accepted before linked restart" {
				t.Fatalf("writes after cutover: %q, %v", data, err)
			}
		}
		checkCutover()
		x.setFault("")
		if err := e.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkCutover()
		got := map[string]string{}
		err = e.db.View(t.Context(), func(tx *store.Tx) error {
			for _, ref := range []resource.Ref{target, address} {
				r, err := tx.GetResource(t.Context(), string(ref.Kind), ref.Scope, ref.Name)
				if err != nil {
					return err
				}
				m, err := e.decode(t.Context(), tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				v, ok := m.(*spec.Variable)
				if !ok {
					t.Fatalf("%s was stored as %T", ref.Name, m)
				}
				got[ref.Name] = v.GetValue()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// A link that held the need's name takes the database's private name, which
		// a later move keeps (ADR 0134).
		name := x.service.Name + ".production.dockwell.internal"
		if got[target.Name] != name || got[address.Name] != name+":5432" {
			t.Fatalf("endpoint edits: %v", got)
		}
		err = e.db.View(t.Context(), func(tx *store.Tx) error {
			r, err := tx.GetResource(t.Context(), string(link.Kind), env, "db")
			if err != nil {
				return err
			}
			m, err := e.decode(t.Context(), tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			if l, ok := m.(*spec.Link); !ok || l.GetPrivateName() != name {
				t.Fatalf("the link holds %v", m)
			}
			// A second move keeps the name, and restarts nothing for it.
			edits, notes, err := RepointServiceLinks(t.Context(), tx, x.service, "10.112.16.62", "10.112.32.7", 0, "", e.decode)
			if err != nil || len(edits) != 0 || len(notes) != 0 {
				t.Fatalf("a link with its private name was repointed: %v %v %v", edits, notes, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// A move or promotion repoints only the name that fills a URL's host, not a user or
// database name that holds the service's name too, as an imported app's postgres
// does (the re-check's R3, the third check's C4).
func TestARepointChangesOnlyAURLsHost(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A", "srv_B")
		e.kinds = e.kinds.With(link.Type{})
		e.sealer = secretstest.Keeper(e.db, e.kinds.With(scope.Types()...))
		env := production(t, db)
		value := func(name, v string) Edit {
			return Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: name}, Spec: &spec.Variable{Value: v}}
		}
		web := app(env, "nginx:1.27", "srv_A")
		web.Spec.(*spec.Service).Variables = map[string]string{"DATABASE_URL": "DB_URL"}
		apply(t, e, propose(t, e, "Run postgres and web, linked by a URL", named("postgres", env, "postgres:17", "srv_A"), web,
			value("DB_HOST", "postgres"), value("DB_USER", "postgres"), value("DB_NAME", "postgres"),
			Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: env, Name: "DB_URL"}, Spec: &spec.Variable{From: &spec.ValueFrom{
				Source: &spec.ValueFrom_Template{Template: &spec.ValueTemplate{
					Text:  "postgres://${DB_USER}@${DB_HOST}:5432/${DB_NAME}",
					Names: []*spec.TemplateName{{Name: "DB_USER"}, {Name: "DB_HOST"}, {Name: "DB_NAME"}},
				}},
			}}},
			Edit{Ref: resource.Ref{Kind: link.Kind, Scope: env, Name: "db"}, Spec: &spec.Link{
				Label: "Database", Service: "postgres", Engine: spec.LinkEngine_LINK_ENGINE_POSTGRESQL,
				Accepts: []*spec.LinkAccept{{Engine: spec.LinkEngine_LINK_ENGINE_POSTGRESQL}},
				Sets:    []*spec.LinkSet{{Name: "DB_URL", Part: spec.LinkPart_LINK_PART_URL, Template: "postgres://{user}@{host}:5432/{database}"}},
			}},
		))
		err := db.View(t.Context(), func(tx *store.Tx) error {
			edits, _, err := RepointServiceLinks(t.Context(), tx, resource.Ref{Kind: service.Kind, Scope: env, Name: "postgres"}, "", "", 0, "", e.decode)
			if err != nil {
				return err
			}
			got := map[string]string{}
			for _, ed := range edits {
				if v, ok := ed.Spec.(*spec.Variable); ok && ed.Ref.Kind == variable.VariableKind {
					got[ed.Ref.Name] = v.GetValue()
				}
			}
			if got["DB_HOST"] != "postgres.production.dockwell.internal" || len(got) != 1 {
				t.Errorf("the repoint writes %v", got)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
