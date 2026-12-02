// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestAServerIsRenamedThroughTheAPI(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testAServerIsRenamedThroughTheAPI)
}

func testAServerIsRenamedThroughTheAPI(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	first := f.addNamedServer(t, "oci-1", false)
	second := f.addNamedServer(t, "oci-2", false)
	servers := dockwellv1connect.NewServerServiceClient(b, b.origin)
	rename := func(c dockwellv1connect.ServerServiceClient, id, name string) (*dockwellv1.Server, error) {
		t.Helper()
		res, err := c.RenameServer(t.Context(), connect.NewRequest(&dockwellv1.RenameServerRequest{Id: id, Name: name}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetServer(), nil
	}

	// The project's builder, named by its name, as the panel used to save it.
	changes := changeClient(b, b.origin)
	apply(t, changes, propose(t, changes, "Build on oci-1", builderEdit("oci-1")))

	// Each rule a joining server's name follows, with what's wrong said.
	for _, bad := range []struct{ name, says string }{
		{"", "name the server"},
		{"   ", "name the server"},
		{"web_1", "only letters, digits and hyphens"},
		{"web.example.com", "only letters, digits and hyphens"},
		{"wéb", "only letters, digits and hyphens"},
		{"-web", "starts or ends with a hyphen"},
		{"web-", "starts or ends with a hyphen"},
		{"web--1", "two hyphens in a row"},
		{strings.Repeat("a", 64), "at most 63"},
	} {
		_, err := rename(servers, first.id.ServerID, bad.name)
		if reasonOf(err) != "invalid" || !strings.Contains(err.Error(), bad.says) {
			t.Errorf("renaming to %q: %v, want it to say %q", bad.name, err, bad.says)
		}
	}
	if _, err := rename(servers, "srv_nobody", "web-1"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("an unknown server: %v", err)
	}
	if _, err := rename(servers, first.id.ServerID, "oci-2"); reasonOf(err) != "invalid" || !strings.Contains(err.Error(), "another server is named oci-2") {
		t.Errorf("a name another server has: %v", err)
	}

	// Trimmed and made lowercase, as a name given at join is; 63 characters fit.
	got, err := rename(servers, first.id.ServerID, "  Web-1 ")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetName() != "web-1" || got.GetId() != first.id.ServerID {
		t.Errorf("it reads %v", got)
	}
	if _, err := rename(servers, second.id.ServerID, "WEB-1"); reasonOf(err) != "invalid" || !strings.Contains(err.Error(), "another server is named web-1") {
		t.Errorf("a name another server has, in capitals: %v", err)
	}
	if got, err := rename(servers, second.id.ServerID, strings.Repeat("b", 63)); err != nil || got.GetName() != strings.Repeat("b", 63) {
		t.Errorf("63 characters: %v, %v", got, err)
	}
	// The name it had is free again.
	if got, err := rename(servers, second.id.ServerID, "oci-1"); err != nil || got.GetName() != "oci-1" {
		t.Errorf("taking the name another server had: %v, %v", got, err)
	}

	// Everything that reads the fleet reads the new name at once.
	one, err := servers.GetServer(t.Context(), connect.NewRequest(&dockwellv1.GetServerRequest{Id: first.id.ServerID}))
	if err != nil || one.Msg.GetServer().GetName() != "web-1" {
		t.Errorf("GetServer: %v, %v", one, err)
	}
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		s, err := tx.GetServer(t.Context(), first.id.ServerID)
		if err != nil {
			return err
		}
		if s.Name != "web-1" {
			t.Errorf("the store has %s", s.Name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The project's build server was kept by its ID as it was saved by name, so a
	// rename has nothing to rewrite, and the other server, now named oci-1, isn't it.
	if got := projectBuilder(t, f); got != first.id.ServerID {
		t.Errorf("the project's build server reads %q, want %s", got, first.id.ServerID)
	}
	list, err := changes.ListChanges(t.Context(), connect.NewRequest(&dockwellv1.ListChangesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(list.Msg.GetChanges(), func(c *dockwellv1.Change) bool { return strings.HasPrefix(c.GetSummary(), "Build settings name") }) {
		t.Errorf("a rename rewrote what was kept by ID: %v", list.Msg.GetChanges())
	}

	// Saved by name after the rename, the new name is the same server, and the old
	// one, which no server has now, is refused.
	saveBuilder := func(named string) error {
		_, err := changes.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Build on " + named, Edits: []*dockwellv1.Edit{builderEdit(named)}}))
		return err
	}
	if err := saveBuilder("web-9"); reasonOf(err) != "invalid" || !strings.Contains(err.Error(), "no server is named web-9") {
		t.Errorf("saving a build server by a name no server has: %v", err)
	}
	apply(t, changes, propose(t, changes, "Build on web-1", builderEdit("web-1")))
	if got := projectBuilder(t, f); got != first.id.ServerID {
		t.Errorf("saved by its new name, the project's build server reads %q", got)
	}

	// The server is named by its name as well as its ID.
	if got, err := rename(servers, "WEB-1", "web-1"); err != nil || got.GetId() != first.id.ServerID {
		t.Errorf("renaming by name: %v, %v", got, err)
	}
	if _, err := rename(servers, "web-9", "web-10"); connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "Choose ") {
		t.Errorf("renaming a server by a name none has: %v", err)
	}

	// The activity log has it, with what it replaced; a rename to the same name
	// isn't one.
	if _, err := rename(servers, first.id.ServerID, "web-1"); err != nil {
		t.Fatal(err)
	}
	events := listEvents(t, dockwellv1connect.NewEventServiceClient(b, b.origin), &dockwellv1.ListEventsRequest{
		Kinds: []dockwellv1.EventKind{dockwellv1.EventKind_EVENT_KIND_SERVER},
	})
	var renames []*dockwellv1.Event
	for _, e := range events {
		if e.GetAction() == "server.rename" && e.GetSubject().GetId() == first.id.ServerID {
			renames = append(renames, e)
		}
	}
	if len(renames) != 1 || renames[0].GetSetting().GetPrevious() != "oci-1" || renames[0].GetSetting().GetValue() != "web-1" ||
		renames[0].GetSetting().GetSetting() != "server.name" || renames[0].GetSubject().GetName() != "web-1" {
		t.Errorf("the timeline's renames are %v", renames)
	}

	// A token can only read a server's name, unless it's made to change things.
	reader := dockwellv1connect.NewServerServiceClient(bearer{token: createToken(t, b, dockwellv1.TokenScope_TOKEN_SCOPE_READ_ONLY), rt: b.client.Transport}, b.origin)
	if _, err := rename(reader, first.id.ServerID, "web-9"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a read-only token: %v", err)
	}

	// REST takes the same path, as a client of its own would.
	code, _, body := callREST(t, b, http.MethodPost, "/v1/servers/"+first.id.ServerID+":rename", nil, `{"name":"web-3"}`)
	if code != http.StatusOK || !strings.Contains(body, "web-3") {
		t.Errorf("POST: %d %s", code, body)
	}
}

// builderEdit sets the default project's build server, by name or ID.
func builderEdit(named string) *dockwellv1.Edit {
	return &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "project", Name: "default"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{
			BuildServer: &resourcev1.BuildServer{Selection: &resourcev1.BuildServer_Server{Server: named}},
		}}},
	}
}

// projectBuilder is the build server the default project keeps.
func projectBuilder(t *testing.T, f *fullServer) string {
	t.Helper()
	var named string
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		org, err := tx.Organization(t.Context())
		if err != nil {
			return err
		}
		row, err := tx.GetResource(t.Context(), "project", org.ID, "default")
		if err != nil {
			return err
		}
		p := &resourcev1.Project{}
		if err := proto.Unmarshal(row.Spec, p); err != nil {
			return err
		}
		named = p.GetBuildServer().GetServer()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return named
}

// A build server saved by name while its server is renamed is kept by the ID of
// the server that had the name as it was saved, or refused once none has it:
// never by a name, and never as another server (ADR 0128).
func TestABuildServerSavedDuringARenameIsKeptRight(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		first := f.addNamedServer(t, "web-1", false)
		f.addNamedServer(t, "web-2", false)
		servers := dockwellv1connect.NewServerServiceClient(b, b.origin)
		changes := changeClient(b, b.origin)
		var wg sync.WaitGroup
		wg.Go(func() {
			for _, to := range []string{"web-x", "web-1", "web-x", "web-1", "web-x", "web-1"} {
				if _, err := servers.RenameServer(t.Context(), connect.NewRequest(&dockwellv1.RenameServerRequest{Id: first.id.ServerID, Name: to})); err != nil {
					t.Errorf("renaming to %s: %v", to, err)
				}
			}
		})
		saved := 0
		wg.Go(func() {
			for range 6 {
				res, err := changes.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Build on web-1", Edits: []*dockwellv1.Edit{builderEdit("web-1")}}))
				if reasonOf(err) == "invalid" && strings.Contains(err.Error(), "no server is named web-1") {
					continue // renamed away as it was saved
				}
				if err != nil {
					t.Errorf("saving by name: %v", err)
					return
				}
				if _, err := changes.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: res.Msg.GetChange().GetId(), Fingerprint: res.Msg.GetChange().GetPlan().GetFingerprint()})); err != nil && connect.CodeOf(err) != connect.CodeAborted && connect.CodeOf(err) != connect.CodeFailedPrecondition {
					t.Errorf("applying: %v", err)
				}
				saved++
			}
		})
		wg.Wait()
		if got := projectBuilder(t, f); saved > 0 && got != first.id.ServerID || saved == 0 && got != "" {
			t.Errorf("after %d saves the project's build server reads %q, want %s", saved, got, first.id.ServerID)
		}
	})
}

// Renaming a server is an admin's: a member of the install who isn't one is refused.
func TestOnlyAnAdminRenamesAServer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		s := newInviteStand(t, backend)
		server := s.srv.addNamedServer(t, "web-1", false)
		for role, name := range map[dockwellv1.Role]string{dockwellv1.Role_ROLE_DEVELOPER: "Ada Lovelace", dockwellv1.Role_ROLE_VIEWER: "Sam Park"} {
			who, _ := s.joins(t, strings.ToLower(role.String())+"@example.com", name, role)
			_, err := dockwellv1connect.NewServerServiceClient(who, s.origin).RenameServer(t.Context(), connect.NewRequest(&dockwellv1.RenameServerRequest{Id: server.id.ServerID, Name: "web-2"}))
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("a %s renaming a server: %v", role, err)
			}
		}
		if _, err := dockwellv1connect.NewServerServiceClient(s.owner, s.origin).RenameServer(t.Context(), connect.NewRequest(&dockwellv1.RenameServerRequest{Id: server.id.ServerID, Name: "web-2"})); err != nil {
			t.Errorf("the owner renaming a server: %v", err)
		}
	})
}
