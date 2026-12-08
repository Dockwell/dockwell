// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"errors"
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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
		database := Edit{Ref: ref(service.Kind, "shared-db"), Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}}, Servers: []string{"srv_B"}}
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
		apply(t, e, propose(t, e, "Run blog against shared-db", database, blog,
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
			away, err := ReadersAway(t.Context(), tx, database.Ref, "srv_C", func(a, b string) bool { return paths[[2]string{a, b}] })
			if err != nil {
				return err
			}
			if len(away) != 1 || away[0].Message != "blog on srv_A has no working path to srv_C, so it loses shared-db" {
				t.Errorf("a promotion to srv_C: %+v", away)
			}
			near, err := ReadersAway(t.Context(), tx, database.Ref, "srv_B", func(a, b string) bool { return paths[[2]string{a, b}] })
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
