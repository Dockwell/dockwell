// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/catalogapi"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A need met new beside an app placed on several servers runs on one of them (ADR
// 0134): the one the scheduler ranks first, or the one picked, and the plan says
// why. Every reader on another server takes the database's private name in the
// same plan, its volume, backups and user going with it. On SQLite and Postgres.
func TestANewDatabaseBesideASpreadAppRunsOnOneServer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		dir := t.TempDir()
		useCatalogDir(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "blog.yaml"), []byte(blogEntry), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "wordpress.yaml"), []byte(wordpressWithNeeds(t, 5, "")), 0o600); err != nil {
			t.Fatal(err)
		}
		// Each agent checks its readers within an environment, which a reader away
		// from a new database waits on (the review's M3).
		x := newAcrossServersHello(t, backend, false, func(h *agentv1.Hello) { h.SameEnvironmentPortChecks = true })
		cat := catalogClient(x.b)
		both := []string{x.webID, x.vpsID}
		placedOn := func(ch *dockwellv1.Change, kind, name string) []string {
			for _, r := range ch.GetPlan().GetResources() {
				if r.GetResource().GetKind() == kind && r.GetResource().GetName() == name {
					return r.GetServers()
				}
			}
			t.Fatalf("the plan has no %s %s", kind, name)
			return nil
		}
		valueOf := func(ch *dockwellv1.Change, name string) string {
			for _, r := range ch.GetPlan().GetResources() {
				if r.GetResource().GetKind() != "variable" || r.GetResource().GetName() != name {
					continue
				}
				for _, c := range r.GetChanges() {
					if c.GetPath() == "value" {
						return c.GetTo()
					}
				}
			}
			return ""
		}

		// The scheduler ranks one first: the two servers' loads are this machine's.
		planned := installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: "blog", Project: "blog-ranked", Servers: both})
		on := placedOn(planned, "service", "db")
		if len(on) != 1 || !slices.Contains(both, on[0]) {
			t.Fatalf("the new database runs on %v, want one of the app's servers", on)
		}
		first, other := "vps-2", "web-1"
		if on[0] == x.webID {
			first, other = other, first
		}
		if got := placedOn(planned, "service", "app"); len(got) != 2 {
			t.Fatalf("the app runs on %v, want both servers", got)
		}
		for _, kind := range []string{"volume", "database.user"} {
			for _, r := range planned.GetPlan().GetResources() {
				if r.GetResource().GetKind() == kind && !slices.Equal(r.GetServers(), on) {
					t.Errorf("the database's %s %s runs on %v, not beside it", kind, r.GetResource().GetName(), r.GetServers())
				}
			}
		}
		notes := notesOf(planned, catalogapi.NeedServerNote)
		if len(notes) != 1 || !strings.HasPrefix(notes[0], "db runs on "+first+" alone: ") || !strings.HasSuffix(notes[0], ". Blog on "+other+" reaches it by its private name") {
			t.Fatalf("the plan says %q", notes)
		}
		name := fleet.DNSName("db", "production")
		if got := valueOf(planned, "PANEL_DB_HOST"); got != name {
			t.Errorf("PANEL_DB_HOST is %q, want the private name %s", got, name)
		}
		if got := notesOf(planned, "link_apart"); len(got) != 1 || !strings.Contains(got[0], "takes db's private name, "+name) {
			t.Errorf("the plan doesn't say the link takes the private name: %q", got)
		}
		// The app on the other server starts only once DNS there answers the new
		// database's name, so it's never told the name doesn't exist (M3).
		waits := func(ch *dockwellv1.Change, server string) bool {
			for _, sp := range ch.GetPlan().GetServers() {
				for _, st := range sp.GetSteps() {
					if sp.GetServerId() == server && st.GetResource().GetKind() == "service" && st.GetResource().GetName() == "app" && len(st.GetPortPaths()) > 0 {
						return true
					}
				}
			}
			return false
		}
		otherID := x.webID
		if on[0] == x.webID {
			otherID = x.vpsID
		}
		if !waits(planned, otherID) || waits(planned, on[0]) || len(notesOf(planned, "environment_link_wait")) != 1 {
			t.Errorf("the app away from its new database doesn't wait for its name: %q", notesOf(planned, "environment_link_wait"))
		}

		// Picked: web-1, where the readers on vps-2 reach it by its private name.
		planned = installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{
			Id: "blog", Project: "blog-picked", Servers: both, NeedServers: map[string]string{"db": x.webID},
		})
		if got := placedOn(planned, "service", "db"); !slices.Equal(got, []string{x.webID}) {
			t.Fatalf("the picked database runs on %v, want web-1", got)
		}
		if notes := notesOf(planned, catalogapi.NeedServerNote); len(notes) != 1 || notes[0] != "db runs on web-1 alone, as picked. Blog on vps-2 reaches it by its private name" {
			t.Fatalf("the plan says %q", notes)
		}

		// A server the app isn't on, or a need no new database meets, is refused.
		for _, req := range []*dockwellv1.InstallCatalogEntryRequest{
			{Id: "blog", Project: "blog-elsewhere", Servers: []string{x.webID}, NeedServers: map[string]string{"db": x.vpsID}},
			{Id: "blog", Project: "blog-cache", Servers: both, NeedServers: map[string]string{"cache": x.webID}},
		} {
			_, err := cat.InstallCatalogEntry(t.Context(), connect.NewRequest(req))
			if connect.CodeOf(err) != connect.CodeInvalidArgument || strings.Contains(err.Error(), "srv_") {
				t.Errorf("%v: %v", req.GetNeedServers(), err)
			}
		}

		// MariaDB, whose readers are checked within the environment too, has no
		// address to pin before it first runs: its readers on the other server are
		// checked at the address its server reports once it serves.
		planned = installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{
			Id: "wordpress", Project: "wordpress-spread", Servers: both, NeedServers: map[string]string{"db": x.vpsID},
		})
		if got := placedOn(planned, "service", "db"); !slices.Equal(got, []string{x.vpsID}) {
			t.Fatalf("the new MariaDB runs on %v, want vps-2", got)
		}
		if got := valueOf(planned, "DB_ADDRESS"); got != fleet.DNSName("db", "production")+":3306" {
			t.Errorf("WordPress's DB_ADDRESS is %q, want the private name", got)
		}
		if len(notesOf(planned, "environment_link_wait")) != 1 {
			t.Errorf("WordPress away from its new MariaDB doesn't wait for its name")
		}

		// On one server, nothing moves and nothing is said.
		planned = installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{Id: "blog", Project: "blog-one", Servers: []string{x.webID}})
		if got := placedOn(planned, "service", "db"); !slices.Equal(got, []string{x.webID}) || len(notesOf(planned, catalogapi.NeedServerNote)) != 0 {
			t.Fatalf("on one server the database runs on %v, with %q", got, notesOf(planned, catalogapi.NeedServerNote))
		}
	})
}

// A new PostgreSQL beside an app on several servers, where the agent of a server
// away from it is too old to check readers within an environment: the reader
// there starts without waiting for its name, as before ADR 0134's checks, and the
// plan says so with its way to update the agent. MariaDB, whose readers within an
// environment are checked, is refused there (the check's C4). On SQLite and
// Postgres.
func TestANewPostgreSQLBesideASpreadAppGoesAheadWithAnOldReader(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		dir := t.TempDir()
		useCatalogDir(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "blog.yaml"), []byte(blogEntry), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "wordpress.yaml"), []byte(wordpressWithNeeds(t, 5, "")), 0o600); err != nil {
			t.Fatal(err)
		}
		// Neither agent checks its readers within an environment.
		x := newAcrossServersHello(t, backend, false, nil)
		cat := catalogClient(x.b)
		both := []string{x.webID, x.vpsID}
		planned := installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{
			Id: "blog", Project: "blog-old-reader", Servers: both, NeedServers: map[string]string{"db": x.webID},
		})
		want := "The agent on vps-2 is too old to check whether app reaches db, so app starts there without waiting for db's name. Update the agent on vps-2"
		if got := notesOf(planned, "link_unchecked_agent"); len(got) != 1 || got[0] != want {
			t.Fatalf("the plan says %q", got)
		}
		for _, n := range planned.GetPlan().GetNotes() {
			if n.GetReason() == "link_unchecked_agent" && !slices.Equal(n.GetNames(), []string{"app", "vps-2", "db", x.vpsID}) {
				t.Errorf("the note names %v", n.GetNames())
			}
		}
		for _, sp := range planned.GetPlan().GetServers() {
			for _, st := range sp.GetSteps() {
				if len(st.GetPortPaths()) > 0 {
					t.Errorf("%s waits on %v on %s", st.GetResource().GetName(), st.GetPortPaths(), sp.GetServerId())
				}
			}
		}
		if got := notesOf(planned, "environment_link_wait"); len(got) != 0 {
			t.Errorf("the plan says a reader waits: %q", got)
		}
		_, err := cat.InstallCatalogEntry(t.Context(), connect.NewRequest(&dockwellv1.InstallCatalogEntryRequest{
			Id: "wordpress", Project: "wordpress-old-reader", Servers: both, NeedServers: map[string]string{"db": x.webID},
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "the agent on vps-2 can't check whether") {
			t.Fatalf("WordPress with a new MariaDB and an old reader on vps-2: %v", err)
		}
	})
}
