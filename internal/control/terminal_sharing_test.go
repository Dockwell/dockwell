// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/agent/terminal"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/terminals"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestSharedTerminalFencesInputAndAccess(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testSharedTerminalFencesInputAndAccess)
}

func testSharedTerminalFencesInputAndAccess(t *testing.T, backend store.Backend) {
	s := newInviteStand(t, backend)
	invite, err := s.invite(t, "ada@example.com", dockwellv1.Role_ROLE_ADMIN, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ada := s.newcomer()
	joined, err := accept(t, ada, secretOf(t, invite.GetLink()), "Ada Park")
	if err != nil {
		t.Fatal(err)
	}
	user := joined.GetUser().GetId()
	host := s.srv.addServer(t, false)
	host.stop()
	started, release := make(chan struct{}, 1), make(chan struct{})
	host.terms = terminal.New(terminal.Options{
		Shell: []string{"/bin/sh"}, Home: t.TempDir(),
		BeforeSetWriter: func(ctx context.Context, call *agentv1.SetTerminalWriterCall) {
			if call.GetParticipant() != "" {
				started <- struct{}{}
				select {
				case <-ctx.Done():
				case <-release:
				}
			}
		},
	})
	host.connect(t, s.srv)
	server := host.id.ServerID
	term := openTerminal(t, s.owner, server).GetId()
	owner := attachTo(t, s.owner, term, 0)
	guest := terminalClient(ada, ada.origin)
	view := dockwellv1.TerminalShareMode_TERMINAL_SHARE_MODE_VIEW
	join := dockwellv1.TerminalShareMode_TERMINAL_SHARE_MODE_JOIN

	share := func(mode dockwellv1.TerminalShareMode, proof string) error {
		t.Helper()
		_, err := owner.c.InviteTerminal(t.Context(), connect.NewRequest(&dockwellv1.InviteTerminalRequest{
			TerminalId: term, UserId: user, Mode: mode, Proof: proof,
		}))
		return err
	}
	acceptShare := func(mode dockwellv1.TerminalShareMode) *attachment {
		t.Helper()
		list, err := guest.ListTerminals(t.Context(), connect.NewRequest(&dockwellv1.ListTerminalsRequest{ServerId: server}))
		if err != nil || len(list.Msg.GetInvitations()) != 1 || len(list.Msg.GetTerminals()) != 0 {
			t.Fatalf("unaccepted share = %v, %v", list, err)
		}
		offer := list.Msg.GetInvitations()[0]
		if offer.GetMode() != mode || offer.GetTerminalId() != term || offer.GetExpireTime() == nil {
			t.Fatalf("wrong invitation: %v", offer)
		}
		acceptance := &dockwellv1.AcceptTerminalRequest{TerminalId: term, InvitationId: offer.GetInvitationId()}
		if mode == join {
			stolen := s.newcomer()
			stolen.auth = ada.auth
			stolen.signIn(t)
			stolenClient := terminalClient(stolen, stolen.origin)
			if _, err := stolenClient.AcceptTerminal(t.Context(), connect.NewRequest(acceptance)); reasonOf(err) != authapi.ReasonNeedsStepUp {
				t.Fatalf("stolen join session with no passkey: %v", err)
			}
			target := term + ":" + offer.GetInvitationId()
			action := dockwellv1.StepUpAction_STEP_UP_ACTION_ACCEPT_TERMINAL_JOIN
			acceptance.Proof = stepUpFor(t, ada, action, term+":different-invitation")
			if _, err := guest.AcceptTerminal(t.Context(), connect.NewRequest(acceptance)); reasonOf(err) != authapi.ReasonNeedsStepUp {
				t.Fatalf("a proof accepted the wrong grant: %v", err)
			}
			acceptance.Proof = stepUpFor(t, ada, action, target)
			if _, err := stolenClient.AcceptTerminal(t.Context(), connect.NewRequest(acceptance)); reasonOf(err) != authapi.ReasonNeedsStepUp {
				t.Fatalf("a proof worked in a second sign-in: %v", err)
			}
			acceptance.Proof = stepUpFor(t, ada, action, target)
		}
		accepted, err := guest.AcceptTerminal(t.Context(), connect.NewRequest(acceptance))
		if err != nil || accepted.Msg.GetTerminal().GetShareMode() != mode {
			t.Fatalf("accepting the share: %v, %v", accepted, err)
		}
		if _, err := guest.AcceptTerminal(t.Context(), connect.NewRequest(acceptance)); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("accepting again: %v", err)
		}
		return attachTo(t, ada, term, 0)
	}
	owner.write("echo shared-history-$((2*5))\n")
	owner.waitFor("shared-history-10")
	if err := share(view, ""); err != nil {
		t.Fatal(err)
	}
	watcher := acceptShare(view)
	watcher.waitFor("shared-history-10")
	if watcher.first.GetControl().GetCanWrite() {
		t.Fatal("viewer announced as writer")
	}
	if err := writeShared(t, watcher, watcher.first.GetControl(), "echo viewer-should-never-type\n"); reasonOf(err) != "no_control" {
		t.Fatalf("viewer write with its real attachment and generation: %v", err)
	}
	if _, err := guest.CloseTerminal(t.Context(), connect.NewRequest(&dockwellv1.CloseTerminalRequest{TerminalId: term})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("viewer closing someone else's terminal: %v", err)
	}
	revoke := func() {
		t.Helper()
		if _, err := owner.c.RevokeTerminalShare(t.Context(), connect.NewRequest(&dockwellv1.RevokeTerminalShareRequest{
			TerminalId: term, UserId: user,
		})); err != nil {
			t.Fatal(err)
		}
	}
	revoke()
	waitShareDisconnected(t, watcher)
	if err := share(join, ""); reasonOf(err) != authapi.ReasonNeedsStepUp {
		t.Fatalf("join invite without a fresh proof: %v", err)
	}
	inviteAction := dockwellv1.StepUpAction_STEP_UP_ACTION_INVITE_TERMINAL_JOIN
	for _, target := range []string{term + ":another-user", "trm_another:" + user} {
		if err := share(join, stepUpFor(t, s.owner, inviteAction, target)); reasonOf(err) != authapi.ReasonNeedsStepUp {
			t.Fatalf("mismatched invite proof: %v", err)
		}
	}
	proof := stepUpFor(t, s.owner, inviteAction, term+":"+user)
	if err := share(join, proof); err != nil {
		t.Fatal(err)
	}
	joiner := acceptShare(join)
	update := func(a *attachment, action dockwellv1.TerminalControlAction, who string) error {
		t.Helper()
		_, err := a.c.UpdateTerminalControl(t.Context(), connect.NewRequest(&dockwellv1.UpdateTerminalControlRequest{
			TerminalId: term, Action: action, UserId: who,
		}))
		return err
	}
	handoff := dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_HAND_OFF
	if err := update(owner, handoff, user); reasonOf(err) != "no_control_request" {
		t.Fatalf("handoff before request: %v", err)
	}
	if err := update(joiner, dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_REQUEST, ""); err != nil {
		t.Fatal(err)
	}
	actionDone := make(chan error, 1)
	go func() { actionDone <- update(owner, handoff, user) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent didn't receive the handoff")
	}
	old := owner.first.GetControl()
	if _, err := owner.c.WriteTerminal(t.Context(), connect.NewRequest(&dockwellv1.WriteTerminalRequest{
		TerminalId: term, AttachmentId: old.GetAttachmentId(), Generation: old.GetGeneration(), Offset: owner.typed,
		Data: []byte("echo during-handoff-$((3*7))\n"),
	})); err != nil {
		t.Fatalf("a slow handoff paused the owner's write: %v", err)
	}
	owner.waitFor("during-handoff-21")
	joiner.waitFor("during-handoff-21")
	close(release)
	if err := <-actionDone; err != nil {
		t.Fatal(err)
	}
	lease := waitForWriter(t, joiner, true)
	if err := writeShared(t, owner, owner.first.GetControl(), "echo stale-owner-should-never-type\n"); reasonOf(err) != "no_control" {
		t.Fatalf("previous writer: %v", err)
	}
	if err := writeShared(t, joiner, lease, "echo shared-joiner-$((4*5))\n"); err != nil {
		t.Fatal(err)
	}
	owner.waitFor("shared-joiner-20")

	joiner.cancel()
	waitShareDisconnected(t, joiner)
	resumed := attachTo(t, ada, term, 0)
	if c := resumed.first.GetControl(); !c.GetCanWrite() || c.GetGeneration() != lease.GetGeneration() {
		t.Fatalf("joiner resumed without current control: %v", c)
	}
	secondWindow := attachTo(t, s.owner, term, 0)
	if !owner.ended().GetMoved() || secondWindow.first.GetControl().GetCanWrite() {
		t.Fatal("opening another owner window replaced the joiner's control")
	}
	secondWindow.cancel()
	waitShareDisconnected(t, secondWindow)
	returned := attachTo(t, s.owner, term, 0)
	newControl := returned.first.GetControl()
	if newControl.GetCanWrite() || newControl.GetGeneration() != lease.GetGeneration() {
		t.Fatalf("returning owner took back control without asking: %v", newControl)
	}
	if err := update(returned, dockwellv1.TerminalControlAction_TERMINAL_CONTROL_ACTION_TAKE_BACK, ""); err != nil {
		t.Fatal(err)
	}
	waitForWriter(t, returned, true)
	waitForWriter(t, resumed, false)
	if err := writeShared(t, resumed, lease, "echo stale-joiner-should-never-type\n"); reasonOf(err) != "not_attached" {
		t.Fatalf("superseded attachment: %v", err)
	}
	proof = stepUpFor(t, s.owner, dockwellv1.StepUpAction_STEP_UP_ACTION_CHANGE_ROLE, auth.RoleTarget(user, store.RoleViewer, store.Install))
	if _, err := s.members.SetMemberRole(t.Context(), connect.NewRequest(&dockwellv1.SetMemberRoleRequest{
		UserId: user, Role: dockwellv1.Role_ROLE_VIEWER, Proof: proof,
	})); err != nil {
		t.Fatal(err)
	}
	waitShareDisconnected(t, resumed)
	if err := share(view, ""); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a viewer could be invited to the terminal: %v", err)
	}
	if _, err := owner.c.CloseTerminal(t.Context(), connect.NewRequest(&dockwellv1.CloseTerminalRequest{TerminalId: term})); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{terminals.EventInvite, terminals.EventAccept, terminals.EventControl, terminals.EventRevoke, terminals.EventClose} {
		event := waitForTerminalEvent(t, s.owner, server, action)
		if event.GetActor().GetKind() == dockwellv1.ActorKind_ACTOR_KIND_UNSPECIFIED || event.GetTime() == nil || event.GetTerminal().GetId() != term {
			t.Errorf("share activity entry is missing metadata: %v", event)
		}
	}
	c := dockwellv1connect.NewAuditServiceClient(s.owner, s.origin, connect.WithProtoJSON())
	audit, err := c.ListAuditEvents(t.Context(), connect.NewRequest(&dockwellv1.ListAuditEventsRequest{Query: terminals.EventInvite}))
	if err != nil || !slices.ContainsFunc(audit.Msg.GetEvents(), func(e *dockwellv1.AuditEvent) bool {
		actual := e.GetEvent().GetTerminal()
		return e.GetAction() == terminals.EventInvite && actual.GetId() == term &&
			actual.GetParticipant().GetId() == user && actual.GetShareMode() == join
	}) {
		t.Fatalf("the audit list lost the invite's member or mode: %v, %v", audit, err)
	}
	if slices.ContainsFunc(terminalEvents(t, s.srv), func(e store.Event) bool {
		return strings.Contains(e.Detail, "shared-history") || strings.Contains(e.Detail, "shared-joiner") || strings.Contains(e.Detail, "should-never-type")
	}) {
		t.Fatal("terminal contents reached the audit log")
	}
}

func TestTerminalShareLeaveSessionLossLimitAndProofReplay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		s := newInviteStand(t, backend)
		invite, err := s.invite(t, "ada@example.com", dockwellv1.Role_ROLE_ADMIN, "", "")
		if err != nil {
			t.Fatal(err)
		}
		ada := s.newcomer()
		join, err := accept(t, ada, secretOf(t, invite.GetLink()), "Ada Park")
		if err != nil {
			t.Fatal(err)
		}
		second := s.newcomer()
		second.auth = ada.auth
		second.signIn(t)
		user := join.GetUser().GetId()
		server := s.srv.addServer(t, false).id.ServerID
		term := openTerminal(t, s.owner, server).GetId()
		owner := attachTo(t, s.owner, term, 0)
		g := terminalClient(ada, ada.origin)
		list := func() *dockwellv1.TerminalInvitation {
			t.Helper()
			offers, err := g.ListTerminals(t.Context(), connect.NewRequest(&dockwellv1.ListTerminalsRequest{ServerId: server}))
			if err != nil || len(offers.Msg.GetInvitations()) != 1 {
				t.Fatalf("listing invitation: %v, %v", offers, err)
			}
			return offers.Msg.GetInvitations()[0]
		}
		offer := func(userID string, mode dockwellv1.TerminalShareMode, proof string) error {
			t.Helper()
			_, err := owner.c.InviteTerminal(t.Context(), connect.NewRequest(&dockwellv1.InviteTerminalRequest{
				TerminalId: term, UserId: userID, Mode: mode, Proof: proof,
			}))
			return err
		}
		view := dockwellv1.TerminalShareMode_TERMINAL_SHARE_MODE_VIEW
		acceptView := func() *attachment {
			t.Helper()
			if err := offer(user, view, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := g.AcceptTerminal(t.Context(), connect.NewRequest(&dockwellv1.AcceptTerminalRequest{
				TerminalId: term, InvitationId: list().GetInvitationId(),
			})); err != nil {
				t.Fatal(err)
			}
			return attachTo(t, ada, term, 0)
		}
		shared := acceptView()
		if _, err := terminalClient(second, second.origin).RevokeTerminalShare(t.Context(), connect.NewRequest(&dockwellv1.RevokeTerminalShareRequest{TerminalId: term})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("another sign-in could leave the share: %v", err)
		}
		if _, err := g.RevokeTerminalShare(t.Context(), connect.NewRequest(&dockwellv1.RevokeTerminalShareRequest{TerminalId: term})); err != nil {
			t.Fatal(err)
		}
		waitShareDisconnected(t, shared)
		shared = acceptView()
		state, err := ada.authClient().GetAuthState(t.Context(), connect.NewRequest(&dockwellv1.GetAuthStateRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := second.authClient().RevokeSession(t.Context(), connect.NewRequest(&dockwellv1.RevokeSessionRequest{Id: state.Msg.GetSessionId()})); err != nil {
			t.Fatal(err)
		}
		waitShareDisconnected(t, shared)
		ada.signIn(t)
		shared = acceptView()
		if _, err := ada.authClient().SignOut(t.Context(), connect.NewRequest(&dockwellv1.SignOutRequest{})); err != nil {
			t.Fatal(err)
		}
		waitShareDisconnected(t, shared)
		ada.signIn(t)

		mode := dockwellv1.TerminalShareMode_TERMINAL_SHARE_MODE_JOIN
		proof := stepUpFor(t, s.owner, dockwellv1.StepUpAction_STEP_UP_ACTION_INVITE_TERMINAL_JOIN, term+":"+user)
		if err := offer(user, mode, proof); err != nil {
			t.Fatal(err)
		}
		inv := list()
		if _, err := g.RevokeTerminalShare(t.Context(), connect.NewRequest(&dockwellv1.RevokeTerminalShareRequest{
			TerminalId: term, InvitationId: inv.GetInvitationId(),
		})); err != nil {
			t.Fatal(err)
		}
		if err := offer(user, mode, proof); reasonOf(err) != authapi.ReasonNeedsStepUp {
			t.Fatalf("a spent proof invited the same person again: %v", err)
		}
		shared = acceptView()
		end := "echo last-$((3*9)); exit 7\n"
		if err := writeShared(t, owner, owner.first.GetControl(), end); err != nil && reasonOf(err) != "not_attached" {
			t.Fatal(err)
		}
		shared.waitFor("last-27")
		if got := shared.ended().GetEnd(); got.GetExitCode() != 7 {
			t.Fatalf("the viewer's end reason was %v", got)
		}

		term = openTerminal(t, s.owner, server).GetId()
		users := make([]string, 9)
		err = s.srv.store.Update(t.Context(), func(tx *store.Tx) error {
			for i := range users {
				user := fmt.Sprintf("usr_share_limit_%d", i)
				users[i] = user
				if err := tx.CreateUser(t.Context(), store.User{
					ID: user, Email: fmt.Sprintf("person-%d@example.com", i),
					Name: user, Role: store.RoleAdmin, WebAuthnHandle: []byte(user), CreatedAt: time.Now(),
				}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, user := range users[:8] {
			if err := offer(user, view, ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := offer(users[8], view, ""); reasonOf(err) != "too_many_shares" {
			t.Fatalf("ninth share: %v", err)
		}
	})
}

func writeShared(t *testing.T, a *attachment, control *dockwellv1.TerminalControl, line string) error {
	t.Helper()
	_, err := a.c.WriteTerminal(t.Context(), connect.NewRequest(&dockwellv1.WriteTerminalRequest{
		TerminalId: a.id, AttachmentId: control.GetAttachmentId(), Generation: control.GetGeneration(), Data: []byte(line),
	}))
	return err
}

func waitForWriter(t *testing.T, a *attachment, writable bool) *dockwellv1.TerminalControl {
	t.Helper()
	for msg := a.next(); msg != nil; msg = a.next() {
		if control := msg.GetControl(); control != nil && control.GetCanWrite() == writable {
			return control
		}
	}
	t.Fatal("the attachment ended without the expected control state")
	return nil
}

func waitShareDisconnected(t *testing.T, a *attachment) {
	t.Helper()
	select {
	case err := <-a.errs:
		t.Logf("attachment ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the attachment remained open")
	}
}
