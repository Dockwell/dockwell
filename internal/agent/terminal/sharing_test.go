// SPDX-License-Identifier: AGPL-3.0-only

package terminal

import (
	"context"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestTerminalAgentFencesWritersAndResizes(t *testing.T) {
	m := shellManager(t, Options{})
	open(t, m, "trm_1")
	owner := attach(t, m, 0)
	view := attachParticipant(t, m, 0, "viewer", true)
	join := attachParticipant(t, m, 0, "joiner", false)
	set := func(who string, generation uint64) error {
		t.Helper()
		return m.SetWriter(t.Context(), &agentv1.SetTerminalWriterCall{Id: "trm_1", Participant: who, Generation: generation})
	}
	ack := func(s *session, down *agentv1.TerminalResponse) *agentv1.TerminalRequest {
		t.Helper()
		s.conn.downs <- down
		for {
			if got := s.recv(); got.GetTaken() {
				return got
			}
		}
	}
	for _, check := range []struct {
		name    string
		from    *session
		request *agentv1.TerminalResponse
	}{
		{name: "viewer write and resize", from: view, request: &agentv1.TerminalResponse{Data: []byte(":\n"), Columns: 29, Rows: 8}},
		{name: "viewer interrupt", from: view, request: &agentv1.TerminalResponse{Data: []byte{3}}},
	} {
		if got := ack(check.from, check.request); !got.GetRefused() {
			t.Errorf("%s was accepted: %v", check.name, got)
		}
	}
	owner.typed("stty size\n")
	owner.waitFor("24 80\r\n")
	if err := set("viewer", 1); err == nil {
		t.Fatal("a viewer became writer")
	}
	if err := set("joiner", 2); err != nil {
		t.Fatal(err)
	}
	if err := set("", 1); err == nil {
		t.Fatal("a delayed handoff replaced the current writer")
	}
	if err := set("joiner", 2); err != nil {
		t.Fatal("an identical handoff wasn't idempotent")
	}
	if got := ack(join, &agentv1.TerminalResponse{Generation: 1, Data: []byte(":\n")}); !got.GetRefused() {
		t.Fatal("a stale generation wrote")
	}
	data := &agentv1.TerminalResponse{Generation: 2, Data: []byte("echo replay-$((2*3))\n")}
	first := ack(join, data)
	replay := ack(join, data)
	if first.GetRefused() || replay.GetRefused() || first.GetInputOffset() == 0 || first.GetInputOffset() != replay.GetInputOffset() {
		t.Fatalf("first write %v, replay %v", first, replay)
	}

	term, err := m.get("trm_1")
	if err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	superseded := term.attachments["joiner"]
	term.mu.Unlock()
	moved := attachParticipant(t, m, 0, "joiner", false)
	if _, ok := term.accept(superseded, 2, first.GetInputOffset(), []byte(":\n")); ok {
		t.Fatal("an attachment replaced in another window wrote")
	}
	if got := ack(moved, &agentv1.TerminalResponse{
		Generation: 2, Offset: first.GetInputOffset(), Data: []byte("echo fence-marker-$((2*7))\n"),
		Columns: 61, Rows: 19,
	}); got.GetRefused() {
		t.Fatal("the current writer could not type")
	}
	view.waitFor("fence-marker-14\r\n")
	if strings.Count(view.out.String(), "replay-6\r\n") != 1 {
		t.Fatalf("replaying produced output %q", view.out.String())
	}
	term.mu.Lock()
	defer term.mu.Unlock()
	if term.columns != 61 || term.rows != 19 {
		t.Fatalf("writer resize left geometry %d × %d", term.columns, term.rows)
	}
}

type blockedTerminalViewer struct{ *fakeConn }

func (c blockedTerminalViewer) Send(frame *agentv1.TerminalRequest) error {
	if frame.GetStream() != 0 {
		return c.fakeConn.Send(frame)
	}
	<-c.ctx.Done()
	return c.ctx.Err()
}

func TestTerminalAgentSlowViewerDoesNotHoldWriter(t *testing.T) {
	m := shellManager(t, Options{})
	open(t, m, "trm_1")
	owner := attach(t, m, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	view := blockedTerminalViewer{newConn(ctx)}
	go func() {
		_, _ = m.Attach(ctx, &agentv1.AttachTerminalCall{Id: "trm_1", Stream: 8, Participant: "viewer", ReadOnly: true}, view)
	}()
	select {
	case <-view.ups:
	case <-time.After(5 * time.Second):
		t.Fatal("the viewer did not attach")
	}
	owner.typed("seq 1 70000; echo done-$((3*7))\n")
	owner.waitFor("done-21\r\n")
}

func TestTerminalAgentExpiresWithOwnerAwayAndViewerAttached(t *testing.T) {
	m := shellManager(t, Options{DetachedFor: 500 * time.Millisecond})
	open(t, m, "trm_1")
	owner := attach(t, m, 0)
	view := attachParticipant(t, m, 0, "viewer", true)
	owner.cancel()
	for {
		if end := view.recv().GetEnd(); end != nil {
			if end.GetReason() != dockwellv1.TerminalEndReason_TERMINAL_END_REASON_DETACHED {
				t.Fatalf("owner away closed the terminal as %v", end)
			}
			break
		}
	}
}
